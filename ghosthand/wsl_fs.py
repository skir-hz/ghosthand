"""Standalone Python 3.9+ persistent file agent executed inside WSL over stdio."""

from __future__ import annotations

import base64
import ctypes
import errno
import json
import os
import posixpath
import re
import stat
import struct
import sys
from contextlib import suppress
from typing import Any, BinaryIO

try:
    import grp
except ImportError:  # Windows unit tests invoke this script locally.
    grp = None

try:
    import pwd
except ImportError:  # Windows unit tests invoke this script locally.
    pwd = None

# Mirror AsyncSSH SFTP FILEXFER_TYPE_* constants without importing asyncssh inside WSL.
_TYPE_REGULAR = 1
_TYPE_DIRECTORY = 2
_TYPE_SYMLINK = 3
_TYPE_UNKNOWN = 5
# Wire frame: [u32be meta_len][utf8 json meta][u32be payload_len][raw payload].
_HEADER = struct.Struct(">I")
_DEFAULT_LINUX_PATH = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
# Linux libc renameat2(2) constants used when hardlinks are unsupported on DrvFs/9p.
_AT_FDCWD = -100
_RENAME_NOREPLACE = 1
_LINK_UNSUPPORTED = {
    errno.EOPNOTSUPP,
    errno.ENOSYS,
    errno.EXDEV,
    errno.EINVAL,
}


def _read_exact(stream: BinaryIO, count: int) -> bytes:
    if count == 0:
        return b""
    chunks: list[bytes] = []
    remaining = count
    while remaining > 0:
        chunk = stream.read(remaining)
        if not chunk:
            if not chunks:
                return b""
            raise EOFError("Truncated frame")
        chunks.append(chunk)
        remaining -= len(chunk)
    return b"".join(chunks)


def _read_frame(stream: BinaryIO) -> tuple[dict[str, Any], bytes] | None:
    raw_meta_len = _read_exact(stream, 4)
    if not raw_meta_len:
        return None
    (meta_len,) = _HEADER.unpack(raw_meta_len)
    raw_meta = _read_exact(stream, meta_len)
    if len(raw_meta) != meta_len:
        raise EOFError("Truncated metadata")
    raw_payload_len = _read_exact(stream, 4)
    if len(raw_payload_len) != 4:
        raise EOFError("Truncated payload length")
    (payload_len,) = _HEADER.unpack(raw_payload_len)
    payload = _read_exact(stream, payload_len)
    if len(payload) != payload_len:
        raise EOFError("Truncated payload")
    meta = json.loads(raw_meta.decode("utf-8"))
    if not isinstance(meta, dict):
        raise TypeError("Frame metadata must be a JSON object")
    return meta, payload


def _write_frame(stream: BinaryIO, meta: dict[str, Any], payload: bytes = b"") -> None:
    raw_meta = json.dumps(meta, separators=(",", ":")).encode("utf-8")
    stream.write(_HEADER.pack(len(raw_meta)))
    stream.write(raw_meta)
    stream.write(_HEADER.pack(len(payload)))
    if payload:
        stream.write(payload)
    stream.flush()


def _read_drvfs_mounts() -> list[str]:
    # Parse /proc/mounts (with octal unescaping) to locate Windows interop 9p/drvfs mounts.
    mounts: list[str] = []
    try:
        with open("/proc/mounts", encoding="utf-8", errors="surrogateescape") as fh:
            for line in fh:
                parts = line.split()
                if len(parts) >= 3 and parts[2] in ("9p", "drvfs"):
                    mount = re.sub(
                        r"\\([0-7]{3})",
                        lambda match: chr(int(match.group(1), 8)),
                        parts[1],
                    )
                    mounts.append(mount.rstrip("/") or "/")
    except OSError:
        pass
    return mounts


def _under_mounts(path: str, mounts: list[str]) -> bool:
    norm = posixpath.normpath(path)
    for mount in mounts:
        if mount == "/" or norm == mount or norm.startswith(mount + "/"):
            return True
    return False


def _build_clean_path(mounts: list[str]) -> str:
    # Drop Windows interop dirs from PATH so Linux helpers (rg, git, ps, python3) never resolve to .exe shims.
    kept = [
        entry
        for entry in os.environ.get("PATH", "").split(":")
        if entry and not _under_mounts(entry, mounts)
    ]
    return ":".join(kept) or _DEFAULT_LINUX_PATH


def _resolve_identity() -> tuple[str, int]:
    if pwd is not None and hasattr(os, "getuid"):
        uid = os.getuid()
        try:
            return pwd.getpwuid(uid).pw_name, uid
        except KeyError:
            return os.environ.get("USER") or str(uid), uid
    return os.environ.get("USERNAME", "local"), -1


def _stat_info(st: os.stat_result, *, include_names: bool = True) -> dict[str, Any]:
    mode = st.st_mode
    if stat.S_ISREG(mode):
        kind = _TYPE_REGULAR
    elif stat.S_ISDIR(mode):
        kind = _TYPE_DIRECTORY
    elif stat.S_ISLNK(mode):
        kind = _TYPE_SYMLINK
    else:
        kind = _TYPE_UNKNOWN
    info: dict[str, Any] = {
        "type": kind,
        "size": st.st_size,
        "permissions": stat.S_IMODE(mode),
    }
    mtime = getattr(st, "st_mtime", None)
    if mtime is not None:
        info["mtime"] = mtime
    if os.name != "nt":
        uid = st.st_uid
        gid = st.st_gid
        info["uid"] = uid
        info["gid"] = gid
        if include_names:
            user: str | None = None
            if pwd is not None:
                with suppress(KeyError, OverflowError):
                    user = pwd.getpwuid(uid).pw_name or None
            group: str | None = None
            if grp is not None:
                with suppress(KeyError, OverflowError):
                    group = grp.getgrgid(gid).gr_name or None
            info["user"] = user
            info["group"] = group
    return info


def _load_renameat2() -> Any:
    if sys.platform != "linux":
        return None
    try:
        libc = ctypes.CDLL("libc.so.6", use_errno=True)
        fn = libc.renameat2
    except (OSError, AttributeError):
        return None
    fn.argtypes = [
        ctypes.c_int,
        ctypes.c_char_p,
        ctypes.c_int,
        ctypes.c_char_p,
        ctypes.c_uint,
    ]
    fn.restype = ctypes.c_int
    return fn


def _map_os_error(exc: OSError) -> dict[str, Any]:
    code = exc.errno
    if code == errno.ENOENT:
        kind = "not_found"
    elif code == errno.ENOTDIR:
        kind = "not_dir"
    elif code == errno.EEXIST:
        kind = "exists"
    elif code == errno.ENOTEMPTY:
        kind = "not_empty"
    elif code == errno.EBUSY:
        kind = "io"
    elif code in (errno.EACCES, errno.EPERM):
        kind = "permission"
    else:
        kind = "io"
    return {"error": kind, "message": exc.strerror or str(exc), "errno": code}


def _link_unsupported(exc: OSError, dst: str, mounts: list[str]) -> bool:
    # DrvFs/9p reports EPERM (not EOPNOTSUPP) for unsupported hardlinks; scope EPERM fallback to DrvFs mounts.
    return exc.errno in _LINK_UNSUPPORTED or (
        exc.errno == errno.EPERM and _under_mounts(os.path.realpath(dst), mounts)
    )


def _rename_noreplace(src: str, dst: str, renameat2: Any, mounts: list[str]) -> None:
    # SFTP v3 rename must not overwrite: prefer hardlink+unlink, fall back to renameat2(RENAME_NOREPLACE) on DrvFs.
    try:
        os.link(src, dst)
    except OSError as exc:
        if not _link_unsupported(exc, dst, mounts):
            raise
    else:
        os.unlink(src)
        return
    if renameat2 is None:
        raise NotImplementedError("Non-overwriting rename is not supported")
    ctypes.set_errno(0)
    rc = renameat2(
        _AT_FDCWD, os.fsencode(src), _AT_FDCWD, os.fsencode(dst), _RENAME_NOREPLACE
    )
    if rc == 0:
        return
    err = ctypes.get_errno()
    if err in _LINK_UNSUPPORTED:
        raise NotImplementedError("Non-overwriting rename is not supported")
    raise OSError(err, os.strerror(err))


def _is_valid_entry_name(raw_name: bytes) -> bool:
    if not raw_name or any(c in raw_name for c in b"/\\\0"):
        return False
    try:
        raw_name.decode("utf-8")
    except UnicodeDecodeError:
        return False
    return True


def _scandir_entries(
    raw_path: bytes, max_entries: int | None = None
) -> tuple[list[dict[str, Any]], int]:
    entries: list[dict[str, Any]] = []
    skipped = 0
    # Collect up to max_entries + 1 valid UTF-8 non-dot entries so the caller can detect truncation without exceeding frame limits.
    limit = None if max_entries is None else max_entries + 1
    # Keep raw bytes on POSIX so non-UTF-8 filenames survive as base64 without UnicodeError.
    if os.name == "nt":
        target: str | bytes = raw_path.decode("utf-8")
    else:
        target = raw_path
    with os.scandir(target) as it:
        for entry in it:
            raw_name = (
                entry.name
                if isinstance(entry.name, bytes)
                else entry.name.encode("utf-8")
            )
            if raw_name in (b".", b".."):
                continue
            if limit is not None:
                if not _is_valid_entry_name(raw_name):
                    skipped += 1
                    continue
                if len(entries) >= limit:
                    break
            try:
                st = entry.stat(follow_symlinks=False)
            except FileNotFoundError:
                continue
            info = _stat_info(st, include_names=False)
            info["name_b64"] = base64.b64encode(raw_name).decode("ascii")
            entries.append(info)
            if limit is not None and len(entries) >= limit:
                break
    return entries, skipped


def main() -> None:
    stdin = sys.stdin.buffer
    stdout = sys.stdout.buffer
    mounts = _read_drvfs_mounts()
    clean_path = _build_clean_path(mounts)
    renameat2 = _load_renameat2()
    handles: dict[int, int] = {}
    handle_paths: dict[int, str] = {}
    next_fh = 1
    # Required when Windows unit tests invoke wsl_fs.py directly without CRLF translation.
    binary_flag = getattr(os, "O_BINARY", 0)

    try:
        while True:
            frame = _read_frame(stdin)
            if frame is None:
                break
            req, payload = frame
            op = req.get("op")
            try:
                if op == "hello":
                    user, uid = _resolve_identity()
                    real_root = os.path.realpath(req["root"])
                    _write_frame(
                        stdout,
                        {
                            "ok": True,
                            "distro": os.environ.get("WSL_DISTRO_NAME", ""),
                            "user": user,
                            "uid": uid,
                            "root": real_root,
                            "root_isdir": os.path.isdir(real_root),
                            "drvfs_mounts": mounts,
                            "clean_path": clean_path,
                        },
                    )
                elif op == "realpath":
                    path = req["path"]
                    # Match OpenSSH SFTP realpath semantics: missing paths fail with ENOENT before canonicalization.
                    os.lstat(path)
                    _write_frame(
                        stdout, {"ok": True, "path": os.path.realpath(path)}
                    )
                elif op == "isdir":
                    _write_frame(
                        stdout, {"ok": True, "value": os.path.isdir(req["path"])}
                    )
                elif op == "isfile":
                    _write_frame(
                        stdout, {"ok": True, "value": os.path.isfile(req["path"])}
                    )
                elif op == "stat":
                    _write_frame(
                        stdout, {"ok": True, **_stat_info(os.stat(req["path"]))}
                    )
                elif op == "lstat":
                    _write_frame(
                        stdout, {"ok": True, **_stat_info(os.lstat(req["path"]))}
                    )
                elif op == "readlink":
                    _write_frame(
                        stdout, {"ok": True, "target": os.readlink(req["path"])}
                    )
                elif op == "mkdir":
                    os.mkdir(req["path"])
                    _write_frame(stdout, {"ok": True})
                elif op == "rmdir":
                    os.rmdir(req["path"])
                    _write_frame(stdout, {"ok": True})
                elif op == "scandir":
                    raw_max = req.get("max_entries")
                    max_entries: int | None = None
                    if raw_max is not None:
                        if isinstance(raw_max, bool):
                            raise ValueError("max_entries must be an integer >= 0")
                        max_entries = int(raw_max)
                        if max_entries < 0:
                            raise ValueError("max_entries must be >= 0")
                    entries, skipped = _scandir_entries(payload, max_entries)
                    _write_frame(
                        stdout,
                        {
                            "ok": True,
                            "entries": entries,
                            "skipped_entries": skipped,
                        },
                    )
                elif op == "open":
                    mode = req["mode"]
                    if mode == "rb":
                        fd = os.open(req["path"], os.O_RDONLY | binary_flag)
                    elif mode == "xb":
                        perms = int(req.get("permissions", 0o600))
                        fd = os.open(
                            req["path"],
                            os.O_WRONLY | os.O_CREAT | os.O_EXCL | binary_flag,
                            perms,
                        )
                    else:
                        raise ValueError(f"Unsupported open mode: {mode}")
                    fh = next_fh
                    next_fh += 1
                    handles[fh] = fd
                    handle_paths[fh] = req["path"]
                    _write_frame(stdout, {"ok": True, "fh": fh})
                elif op == "read":
                    fd = handles[int(req["fh"])]
                    offset = req.get("offset")
                    if offset is not None:
                        os.lseek(fd, int(offset), os.SEEK_SET)
                    size = int(req.get("size", -1))
                    if size < 0:
                        chunks: list[bytes] = []
                        while chunk := os.read(fd, 65536):
                            chunks.append(chunk)
                        data = b"".join(chunks)
                    else:
                        chunks = []
                        remaining = size
                        while remaining > 0:
                            chunk = os.read(fd, remaining)
                            if not chunk:
                                break
                            chunks.append(chunk)
                            remaining -= len(chunk)
                        data = b"".join(chunks)
                    _write_frame(stdout, {"ok": True}, data)
                elif op == "write":
                    fd = handles[int(req["fh"])]
                    view = memoryview(payload)
                    written = 0
                    while written < len(view):
                        step = os.write(fd, view[written:])
                        if step <= 0:
                            raise OSError(errno.EIO, "Short write")
                        written += step
                    _write_frame(stdout, {"ok": True, "written": written})
                elif op == "close_fh":
                    fh = int(req["fh"])
                    fd = handles.pop(fh, None)
                    handle_paths.pop(fh, None)
                    if fd is not None:
                        os.close(fd)
                    _write_frame(stdout, {"ok": True})
                elif op == "fchmod":
                    fchmod_fn = getattr(os, "fchmod", None)
                    if fchmod_fn is None:
                        raise NotImplementedError("fchmod is not supported")
                    raw_mode = req["mode"]
                    if isinstance(raw_mode, bool):
                        raise ValueError("mode must be an integer")
                    fh = int(req["fh"])
                    fd = handles[fh]
                    try:
                        fchmod_fn(fd, int(raw_mode))
                    except OSError as exc:
                        handle_path = handle_paths.get(fh)
                        if exc.errno in (errno.EOPNOTSUPP, errno.ENOSYS) or (
                            exc.errno == errno.EPERM
                            and handle_path is not None
                            and _under_mounts(os.path.realpath(handle_path), mounts)
                        ):
                            raise NotImplementedError("fchmod unsupported") from exc
                        raise
                    _write_frame(stdout, {"ok": True})
                elif op == "fchown":
                    fchown_fn = getattr(os, "fchown", None)
                    if fchown_fn is None:
                        raise NotImplementedError("fchown is not supported")
                    raw_uid = req.get("uid")
                    raw_gid = req.get("gid")
                    if isinstance(raw_uid, bool) or isinstance(raw_gid, bool):
                        raise ValueError("uid and gid must be integers or null")
                    uid = -1 if raw_uid is None else int(raw_uid)
                    gid = -1 if raw_gid is None else int(raw_gid)
                    fh = int(req["fh"])
                    fd = handles[fh]
                    try:
                        fchown_fn(fd, uid, gid)
                    except OSError as exc:
                        handle_path = handle_paths.get(fh)
                        if exc.errno in (errno.EOPNOTSUPP, errno.ENOSYS) or (
                            exc.errno == errno.EPERM
                            and handle_path is not None
                            and _under_mounts(os.path.realpath(handle_path), mounts)
                        ):
                            raise NotImplementedError("fchown unsupported") from exc
                        raise
                    _write_frame(stdout, {"ok": True})
                elif op == "chmod":
                    path = req["path"]
                    try:
                        os.chmod(path, int(req["mode"]))
                    except OSError as exc:
                        # DrvFs without metadata returns EPERM on chmod; map to unsupported so callers degrade like SFTP.
                        if exc.errno in (errno.EOPNOTSUPP, errno.ENOSYS) or (
                            exc.errno == errno.EPERM
                            and _under_mounts(os.path.realpath(path), mounts)
                        ):
                            raise NotImplementedError("chmod unsupported") from exc
                        raise
                    _write_frame(stdout, {"ok": True})
                elif op == "chown":
                    chown_fn = getattr(os, "chown", None)
                    if chown_fn is None:
                        raise NotImplementedError("chown is not supported")
                    raw_uid = req.get("uid")
                    raw_gid = req.get("gid")
                    if isinstance(raw_uid, bool) or isinstance(raw_gid, bool):
                        raise ValueError("uid and gid must be integers or null")
                    uid = -1 if raw_uid is None else int(raw_uid)
                    gid = -1 if raw_gid is None else int(raw_gid)
                    path = req["path"]
                    try:
                        chown_fn(path, uid, gid)
                    except OSError as exc:
                        if exc.errno in (errno.EOPNOTSUPP, errno.ENOSYS) or (
                            exc.errno == errno.EPERM
                            and _under_mounts(os.path.realpath(path), mounts)
                        ):
                            raise NotImplementedError("chown unsupported") from exc
                        raise
                    _write_frame(stdout, {"ok": True})
                elif op == "link":
                    dst = req["dst"]
                    try:
                        os.link(req["src"], dst)
                    except OSError as exc:
                        if _link_unsupported(exc, dst, mounts):
                            raise NotImplementedError("hardlink unsupported") from exc
                        raise
                    _write_frame(stdout, {"ok": True})
                elif op == "rename":
                    _rename_noreplace(req["src"], req["dst"], renameat2, mounts)
                    _write_frame(stdout, {"ok": True})
                elif op == "posix_rename":
                    # os.replace gives atomic overwrite matching SFTP posix-rename@openssh.com.
                    os.replace(req["src"], req["dst"])
                    _write_frame(stdout, {"ok": True})
                elif op == "remove":
                    os.unlink(req["path"])
                    _write_frame(stdout, {"ok": True})
                else:
                    _write_frame(
                        stdout, {"error": "io", "message": f"Unknown op: {op}"}
                    )
            except NotImplementedError as exc:
                _write_frame(stdout, {"error": "unsupported", "message": str(exc)})
            except OSError as exc:
                _write_frame(stdout, _map_os_error(exc))
            except (ValueError, KeyError, TypeError) as exc:
                _write_frame(stdout, {"error": "io", "message": str(exc)})
    finally:
        for fd in handles.values():
            with suppress(OSError):
                os.close(fd)
        handles.clear()
        handle_paths.clear()


if __name__ == "__main__":
    main()
