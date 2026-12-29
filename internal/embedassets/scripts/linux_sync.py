"""Standalone Python 3.9+ streaming receiver executed on remote Linux SSH hosts for `ghosthand sync`.

Invoked via compressed Base64 source over `ssh exec` (matching the standalone helper pattern of
`linux_job.py` and `wsl_fs.py`):
  argv[2]: absolute target directory
  argv[3]: optional chown spec (USER, USER:GROUP, USER:, :GROUP, or empty)
  argv[4]: optional decimal file mode (or empty)

Wire protocol:
  stdout -> "READY\\n" once preflight passes (or "ERR {...}\\n" before any mutation)
  stdin  -> repeated frames: [u32be header_len][utf8 json header][raw file bytes if file frame],
            terminated by [u32be 0]
  stdout -> "OK {rel, bytes}\\n" per committed file, then "DONE {files}\\n" (or "ERR {...}\\n")
"""

from __future__ import annotations

import ctypes
import errno
import json
import os
import stat
import struct
import sys
import uuid
from typing import Any, BinaryIO

_AT_FDCWD = -100
_RENAME_NOREPLACE = 1


class _SyncErr(Exception):
    def __init__(self, code: str, message: str) -> None:
        super().__init__(message)
        self.code = code
        self.message = message


def _emit(prefix: str, payload: dict[str, Any] | None = None) -> None:
    if payload is None:
        line = prefix.encode("ascii") + b"\n"
    else:
        body = json.dumps(payload, ensure_ascii=True, separators=(",", ":")).encode(
            "ascii"
        )
        line = prefix.encode("ascii") + b" " + body + b"\n"
    sys.stdout.buffer.write(line)
    sys.stdout.buffer.flush()


def _is_safe_rel(rel: object) -> bool:
    if (
        not isinstance(rel, str)
        or not rel
        or rel.startswith("/")
        or "\\" in rel
        or "\0" in rel
    ):
        return False
    return all(part not in ("", ".", "..") for part in rel.split("/"))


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


def _parse_chown(spec: str) -> tuple[int, int] | None:
    if not spec:
        return None
    try:
        import grp
        import pwd
    except ImportError:
        raise _SyncErr(
            "IO_ERROR", f"chown {spec} failed: pwd/grp unavailable on remote host"
        ) from None
    if ":" in spec:
        user_part, group_part = spec.split(":", 1)
        has_colon = True
    else:
        user_part, group_part = spec, ""
        has_colon = False
    uid = -1
    gid = -1
    login_gid: int | None = None
    if user_part:
        try:
            pw = pwd.getpwnam(user_part)
            uid = pw.pw_uid
            login_gid = pw.pw_gid
        except KeyError:
            if user_part.isascii() and user_part.isdigit():
                uid = int(user_part)
                if has_colon and not group_part:
                    try:
                        login_gid = pwd.getpwuid(uid).pw_gid
                    except KeyError:
                        raise _SyncErr(
                            "INVALID_ARGUMENT",
                            f"chown {spec} failed: unknown user {user_part}",
                        ) from None
            else:
                raise _SyncErr(
                    "INVALID_ARGUMENT", f"chown {spec} failed: unknown user {user_part}"
                ) from None
    if has_colon:
        if group_part:
            try:
                gid = grp.getgrnam(group_part).gr_gid
            except KeyError:
                if group_part.isascii() and group_part.isdigit():
                    gid = int(group_part)
                else:
                    raise _SyncErr(
                        "INVALID_ARGUMENT",
                        f"chown {spec} failed: unknown group {group_part}",
                    ) from None
        elif user_part:
            if login_gid is None:
                raise _SyncErr(
                    "INVALID_ARGUMENT",
                    f"chown {spec} failed: cannot determine login group for {user_part}",
                )
            gid = login_gid
    return (uid, gid)


def _validate_target(target_dir: str) -> None:
    if not target_dir or "\0" in target_dir or not os.path.isabs(target_dir):
        raise _SyncErr(
            "INVALID_ARGUMENT", "Remote sync destination must be an absolute path"
        )
    cur = target_dir
    depth = 0
    while True:
        try:
            st = os.lstat(cur)
        except FileNotFoundError:
            parent = os.path.dirname(cur)
            if parent == cur:
                raise _SyncErr(
                    "PATH_NOT_FOUND", "Remote sync parent directory does not exist"
                ) from None
            cur = parent
            depth += 1
            continue
        if stat.S_ISLNK(st.st_mode) and depth == 0:
            raise _SyncErr(
                "INVALID_ARGUMENT", "Remote sync destination must not be a symlink"
            )
        if not stat.S_ISDIR(st.st_mode):
            raise _SyncErr(
                "NOT_A_DIRECTORY",
                "Remote sync destination or parent is not a directory",
            )
        break


_DIR_OPEN_FLAGS = (
    os.O_RDONLY
    | getattr(os, "O_DIRECTORY", 0)
    | getattr(os, "O_NOFOLLOW", 0)
    | getattr(os, "O_CLOEXEC", 0)
)
_USE_DIR_FD = (
    os.name != "nt"
    and hasattr(os, "O_DIRECTORY")
    and hasattr(os, "O_NOFOLLOW")
    and os.open in os.supports_dir_fd
    and os.lstat in os.supports_dir_fd
    and os.mkdir in os.supports_dir_fd
    and os.unlink in os.supports_dir_fd
    and os.replace in os.supports_dir_fd
    and os.link in os.supports_dir_fd
)


def _open_dir_nofollow(
    path: str, *, dir_fd: int | None = None, label: str | None = None
) -> int:
    shown = label or path
    try:
        if dir_fd is None:
            return os.open(path, _DIR_OPEN_FLAGS)
        return os.open(path, _DIR_OPEN_FLAGS, dir_fd=dir_fd)
    except FileNotFoundError:
        raise _SyncErr(
            "PATH_NOT_FOUND", f"Remote parent directory does not exist: {shown}"
        ) from None
    except OSError as exc:
        if exc.errno == errno.ELOOP:
            raise _SyncErr(
                "INVALID_ARGUMENT",
                f"Remote path segment is a symlink, not a directory: {shown}",
            ) from None
        if exc.errno == errno.ENOTDIR:
            raise _SyncErr(
                "INVALID_ARGUMENT",
                f"Remote path segment is not a directory: {shown}",
            ) from None
        raise


def _ensure_target_root(target_dir: str, created_dirs: list[str]) -> int | None:
    missing: list[str] = []
    cur = target_dir
    while True:
        try:
            st = os.lstat(cur)
        except FileNotFoundError:
            parent = os.path.dirname(cur)
            if parent == cur:
                raise _SyncErr(
                    "PATH_NOT_FOUND", "Remote sync parent directory does not exist"
                ) from None
            missing.append(cur)
            cur = parent
            continue
        if stat.S_ISLNK(st.st_mode) and not missing:
            raise _SyncErr(
                "INVALID_ARGUMENT", "Remote sync destination must not be a symlink"
            )
        if not stat.S_ISDIR(st.st_mode):
            raise _SyncErr(
                "NOT_A_DIRECTORY",
                "Remote sync destination or parent is not a directory",
            )
        break
    for directory in reversed(missing):
        try:
            os.mkdir(directory)
            created_dirs.append(directory)
        except FileExistsError:
            st = os.lstat(directory)
            if stat.S_ISLNK(st.st_mode) or not stat.S_ISDIR(st.st_mode):
                raise _SyncErr(
                    "NOT_A_DIRECTORY", "Remote sync destination is not a directory"
                ) from None
    if _USE_DIR_FD:
        try:
            return os.open(target_dir, _DIR_OPEN_FLAGS)
        except OSError as exc:
            if exc.errno == errno.ELOOP:
                raise _SyncErr(
                    "INVALID_ARGUMENT", "Remote sync destination must not be a symlink"
                ) from None
            if exc.errno == errno.ENOTDIR:
                raise _SyncErr(
                    "NOT_A_DIRECTORY", "Remote sync destination is not a directory"
                ) from None
            raise
    return None


def _ensure_dir_no_symlinks(
    target_dir: str,
    root_fd: int | None,
    rel_dir: str,
    created_dirs: list[str],
    created_rel_dirs: list[str],
) -> None:
    if not _is_safe_rel(rel_dir):
        raise _SyncErr("INVALID_ARGUMENT", f"Unsafe relative directory path: {rel_dir}")
    if _USE_DIR_FD and root_fd is not None:
        cur_fd = os.dup(root_fd)
        rel_acc = ""
        try:
            for part in rel_dir.split("/"):
                rel_acc = f"{rel_acc}/{part}" if rel_acc else part
                nxt_path = os.path.join(target_dir, rel_acc)
                try:
                    nxt_fd = os.open(part, _DIR_OPEN_FLAGS, dir_fd=cur_fd)
                except FileNotFoundError:
                    try:
                        os.mkdir(part, dir_fd=cur_fd)
                        created_dirs.append(nxt_path)
                        created_rel_dirs.append(rel_acc)
                    except FileExistsError:
                        pass
                    nxt_fd = _open_dir_nofollow(part, dir_fd=cur_fd, label=nxt_path)
                except OSError as exc:
                    if exc.errno == errno.ELOOP:
                        raise _SyncErr(
                            "INVALID_ARGUMENT",
                            f"Remote path segment is a symlink, not a directory: {nxt_path}",
                        ) from None
                    if exc.errno == errno.ENOTDIR:
                        raise _SyncErr(
                            "INVALID_ARGUMENT",
                            f"Remote path segment is not a directory: {nxt_path}",
                        ) from None
                    raise
                os.close(cur_fd)
                cur_fd = nxt_fd
        finally:
            os.close(cur_fd)
        return

    cur = target_dir
    rel_acc = ""
    for part in rel_dir.split("/"):
        rel_acc = f"{rel_acc}/{part}" if rel_acc else part
        nxt = os.path.join(cur, part)
        try:
            st = os.lstat(nxt)
        except FileNotFoundError:
            try:
                os.mkdir(nxt)
                created_dirs.append(nxt)
                created_rel_dirs.append(rel_acc)
            except FileExistsError:
                st = os.lstat(nxt)
                if not stat.S_ISDIR(st.st_mode):
                    raise _SyncErr(
                        "INVALID_ARGUMENT",
                        f"Remote path segment is not a directory: {nxt}",
                    ) from None
        else:
            if stat.S_ISLNK(st.st_mode):
                raise _SyncErr(
                    "INVALID_ARGUMENT",
                    f"Remote path segment is a symlink, not a directory: {nxt}",
                )
            if not stat.S_ISDIR(st.st_mode):
                raise _SyncErr(
                    "INVALID_ARGUMENT",
                    f"Remote path segment is not a directory: {nxt}",
                )
        cur = nxt


def _open_parent_dir_fd(target_dir: str, root_fd: int, parts: list[str]) -> int:
    cur_fd = os.dup(root_fd)
    rel_acc = ""
    try:
        for part in parts:
            rel_acc = f"{rel_acc}/{part}" if rel_acc else part
            nxt_fd = _open_dir_nofollow(
                part, dir_fd=cur_fd, label=os.path.join(target_dir, rel_acc)
            )
            os.close(cur_fd)
            cur_fd = nxt_fd
        return cur_fd
    except BaseException:
        os.close(cur_fd)
        raise


def _verify_parent_no_symlinks(target_dir: str, parts: list[str]) -> str:
    cur = target_dir
    for part in parts:
        cur = os.path.join(cur, part)
        try:
            st = os.lstat(cur)
        except FileNotFoundError:
            raise _SyncErr(
                "PATH_NOT_FOUND", f"Remote parent directory does not exist: {cur}"
            ) from None
        if stat.S_ISLNK(st.st_mode):
            raise _SyncErr(
                "INVALID_ARGUMENT",
                f"Remote path segment is a symlink, not a directory: {cur}",
            )
        if not stat.S_ISDIR(st.st_mode):
            raise _SyncErr(
                "INVALID_ARGUMENT",
                f"Remote path segment is not a directory: {cur}",
            )
    return cur


def _read_exact(stdin: BinaryIO, n: int) -> bytes:
    buf = bytearray()
    while len(buf) < n:
        chunk = stdin.read(n - len(buf))
        if not chunk:
            raise EOFError("Unexpected EOF in sync stream")
        buf.extend(chunk)
    return bytes(buf)


def _write_all(fd: int, data: bytes) -> None:
    view = memoryview(data)
    written = 0
    while written < len(view):
        step = os.write(fd, view[written:])
        if step <= 0:
            raise OSError("Incomplete write to temporary file")
        written += step


def _commit_new_atomic(
    tmp_ref: str,
    dest_ref: str,
    *,
    pfd: int | None,
    renameat2: Any,
    unsupported_errnos: set[int],
    rel: str,
) -> None:
    try:
        if pfd is not None:
            os.link(tmp_ref, dest_ref, src_dir_fd=pfd, dst_dir_fd=pfd)
        else:
            os.link(tmp_ref, dest_ref)
    except FileExistsError:
        raise _SyncErr("TARGET_EXISTS", f"Destination already exists: {rel}") from None
    except OSError as exc:
        if exc.errno not in unsupported_errnos:
            raise
    else:
        if pfd is not None:
            os.unlink(tmp_ref, dir_fd=pfd)
        else:
            os.unlink(tmp_ref)
        return
    if renameat2 is None:
        raise _SyncErr(
            "ATOMIC_UNSUPPORTED",
            "Server does not support atomic non-overwriting file creation",
        )
    dir_arg = _AT_FDCWD if pfd is None else pfd
    ctypes.set_errno(0)
    rc = renameat2(
        dir_arg,
        os.fsencode(tmp_ref),
        dir_arg,
        os.fsencode(dest_ref),
        _RENAME_NOREPLACE,
    )
    if rc == 0:
        return
    err = ctypes.get_errno()
    if err == errno.EEXIST:
        raise _SyncErr("TARGET_EXISTS", f"Destination already exists: {rel}")
    if err in unsupported_errnos or err == errno.EINVAL:
        raise _SyncErr(
            "ATOMIC_UNSUPPORTED",
            "Server does not support atomic non-overwriting file creation",
        )
    raise OSError(err, os.strerror(err))


def _main() -> None:
    target_dir = sys.argv[2]
    chown_spec = sys.argv[3]
    mode_arg = sys.argv[4]
    explicit_mode = int(mode_arg) if mode_arg else None
    chown_ids = _parse_chown(chown_spec)
    _validate_target(target_dir)
    renameat2 = _load_renameat2()
    _emit("READY")

    stdin = sys.stdin.buffer
    created_dirs: list[str] = []
    created_rel_dirs: list[str] = []
    target_ensured = False
    root_fd: int | None = None
    committed = 0
    open_flags = (
        os.O_WRONLY
        | os.O_CREAT
        | os.O_EXCL
        | getattr(os, "O_BINARY", 0)
        | getattr(os, "O_NOFOLLOW", 0)
    )
    enotsup = getattr(errno, "ENOTSUP", errno.EOPNOTSUPP)
    unsupported_errnos = {
        errno.EPERM,
        errno.EOPNOTSUPP,
        enotsup,
        errno.ENOSYS,
        errno.EXDEV,
        errno.EMLINK,
    }
    chown_ignore_errnos = {
        errno.EPERM,
        errno.EOPNOTSUPP,
        enotsup,
        errno.EINVAL,
        errno.ENOSYS,
    }
    chmod_ignore_errnos = {errno.EOPNOTSUPP, enotsup, errno.ENOSYS}
    fchown_fn: Any = getattr(os, "fchown", None)
    fchmod_fn: Any = getattr(os, "fchmod", None)
    lchown_fn: Any = getattr(os, "lchown", None)

    try:
        while True:
            raw_len = _read_exact(stdin, 4)
            (header_len,) = struct.unpack(">I", raw_len)
            if header_len == 0:
                break
            if header_len > 64 * 1024 * 1024:
                raise _SyncErr(
                    "INVALID_ARGUMENT", "Sync frame header exceeds size limit"
                )
            header = json.loads(_read_exact(stdin, header_len).decode("utf-8"))
            if header.get("op") == "dirs":
                if not target_ensured:
                    root_fd = _ensure_target_root(target_dir, created_dirs)
                    target_ensured = True
                for rel_dir in header.get("dirs") or []:
                    _ensure_dir_no_symlinks(
                        target_dir, root_fd, rel_dir, created_dirs, created_rel_dirs
                    )
                continue

            if not target_ensured:
                root_fd = _ensure_target_root(target_dir, created_dirs)
                target_ensured = True

            rel = header.get("rel")
            size = header.get("size")
            is_new = bool(header.get("is_new"))
            is_exec = bool(header.get("is_exec"))
            if (
                not _is_safe_rel(rel)
                or isinstance(size, bool)
                or not isinstance(size, int)
                or size < 0
            ):
                raise _SyncErr(
                    "INVALID_ARGUMENT", f"Invalid sync file frame header for {rel!r}"
                )
            assert isinstance(rel, str)

            parts = rel.split("/")
            leaf = parts[-1]
            pfd: int | None = None
            try:
                if _USE_DIR_FD and root_fd is not None:
                    pfd = _open_parent_dir_fd(target_dir, root_fd, parts[:-1])
                    dest_ref = leaf
                    tmp_ref = f".ssh-mcp-{uuid.uuid4().hex}.tmp"
                else:
                    parent_dir = _verify_parent_no_symlinks(target_dir, parts[:-1])
                    dest_ref = os.path.join(parent_dir, leaf)
                    tmp_ref = os.path.join(
                        parent_dir, f".ssh-mcp-{uuid.uuid4().hex}.tmp"
                    )

                existing: os.stat_result | None = None
                try:
                    existing = (
                        os.lstat(dest_ref, dir_fd=pfd)
                        if pfd is not None
                        else os.lstat(dest_ref)
                    )
                except FileNotFoundError:
                    existing = None

                if is_new and existing is not None:
                    raise _SyncErr("TARGET_EXISTS", f"Destination already exists: {rel}")
                if existing is not None and not stat.S_ISREG(existing.st_mode):
                    raise _SyncErr(
                        "INVALID_ARGUMENT",
                        f"Existing remote destination must be a regular file: {rel}",
                    )

                fd: int | None = None
                temp_created = False
                try:
                    fd = (
                        os.open(tmp_ref, open_flags, 0o600, dir_fd=pfd)
                        if pfd is not None
                        else os.open(tmp_ref, open_flags, 0o600)
                    )
                    temp_created = True
                    remaining = size
                    while remaining > 0:
                        chunk = stdin.read(min(remaining, 262144))
                        if not chunk:
                            raise EOFError("Unexpected EOF in sync stream")
                        _write_all(fd, chunk)
                        remaining -= len(chunk)

                    preserve_chown_ok = True
                    owner_changed = False
                    if chown_ids is not None:
                        req_uid, req_gid = chown_ids
                        if fchown_fn is None:
                            raise _SyncErr(
                                "IO_ERROR",
                                f"chown {chown_spec} failed: fchown unsupported",
                            )
                        if existing is not None and (req_uid == -1 or req_gid == -1):
                            eff_uid = existing.st_uid if req_uid == -1 else req_uid
                            eff_gid = existing.st_gid if req_gid == -1 else req_gid
                            try:
                                fchown_fn(fd, eff_uid, eff_gid)
                            except OSError as exc:
                                if exc.errno not in chown_ignore_errnos:
                                    raise
                                preserve_chown_ok = False
                                owner_changed = True
                                try:
                                    fchown_fn(fd, req_uid, req_gid)
                                except PermissionError as pexc:
                                    raise _SyncErr(
                                        "PERMISSION_DENIED",
                                        f"chown {chown_spec} failed: {pexc}",
                                    ) from None
                                except OSError as oexc:
                                    raise _SyncErr(
                                        "IO_ERROR",
                                        f"chown {chown_spec} failed: {oexc}",
                                    ) from None
                            else:
                                if (
                                    eff_uid != existing.st_uid
                                    or eff_gid != existing.st_gid
                                ):
                                    owner_changed = True
                        else:
                            try:
                                fchown_fn(fd, req_uid, req_gid)
                            except PermissionError as exc:
                                raise _SyncErr(
                                    "PERMISSION_DENIED",
                                    f"chown {chown_spec} failed: {exc}",
                                ) from None
                            except OSError as exc:
                                raise _SyncErr(
                                    "IO_ERROR", f"chown {chown_spec} failed: {exc}"
                                ) from None
                            if existing is not None:
                                final_uid = (
                                    existing.st_uid if req_uid == -1 else req_uid
                                )
                                final_gid = (
                                    existing.st_gid if req_gid == -1 else req_gid
                                )
                                if (
                                    final_uid != existing.st_uid
                                    or final_gid != existing.st_gid
                                ):
                                    owner_changed = True
                    elif existing is not None:
                        if fchown_fn is not None:
                            try:
                                fchown_fn(fd, existing.st_uid, existing.st_gid)
                            except OSError as exc:
                                if exc.errno in chown_ignore_errnos:
                                    preserve_chown_ok = False
                                else:
                                    raise
                        else:
                            preserve_chown_ok = False

                    if explicit_mode is not None:
                        target_mode = explicit_mode & 0o7777
                    elif existing is not None:
                        target_mode = stat.S_IMODE(existing.st_mode)
                        # Mirror POSIX chown(2): never reinstate inherited setuid/setgid after ownership changes.
                        if owner_changed:
                            target_mode &= ~(stat.S_ISUID | stat.S_ISGID)
                    else:
                        target_mode = 0o755 if is_exec else 0o644

                    if existing is not None and not preserve_chown_ok:
                        target_mode &= ~(stat.S_ISUID | stat.S_ISGID)

                    if fchmod_fn is not None:
                        try:
                            fchmod_fn(fd, target_mode)
                        except OSError as exc:
                            if exc.errno not in chmod_ignore_errnos:
                                raise
                        os.close(fd)
                        fd = None
                    else:
                        os.close(fd)
                        fd = None
                        try:
                            os.chmod(tmp_ref, target_mode)
                        except OSError:
                            pass

                    if is_new:
                        _commit_new_atomic(
                            tmp_ref,
                            dest_ref,
                            pfd=pfd,
                            renameat2=renameat2,
                            unsupported_errnos=unsupported_errnos,
                            rel=rel,
                        )
                        temp_created = False
                    else:
                        if pfd is not None:
                            os.replace(tmp_ref, dest_ref, src_dir_fd=pfd, dst_dir_fd=pfd)
                        else:
                            os.replace(tmp_ref, dest_ref)
                        temp_created = False
                finally:
                    if fd is not None:
                        try:
                            os.close(fd)
                        except OSError:
                            pass
                    if temp_created:
                        try:
                            if pfd is not None:
                                os.unlink(tmp_ref, dir_fd=pfd)
                            else:
                                os.unlink(tmp_ref)
                        except OSError:
                            pass
            finally:
                if pfd is not None:
                    os.close(pfd)

            committed += 1
            _emit("OK", {"rel": rel, "bytes": size})

        if chown_ids is not None:
            req_uid, req_gid = chown_ids
            if _USE_DIR_FD and root_fd is not None and fchown_fn is not None:
                try:
                    fchown_fn(root_fd, req_uid, req_gid)
                except PermissionError as exc:
                    raise _SyncErr(
                        "PERMISSION_DENIED", f"chown {chown_spec} failed: {exc}"
                    ) from None
                except OSError as exc:
                    raise _SyncErr(
                        "IO_ERROR", f"chown {chown_spec} failed: {exc}"
                    ) from None
                seen_rel: set[str] = set()
                for rel_dir in created_rel_dirs:
                    if rel_dir in seen_rel:
                        continue
                    seen_rel.add(rel_dir)
                    dfd = _open_parent_dir_fd(target_dir, root_fd, rel_dir.split("/"))
                    try:
                        fchown_fn(dfd, req_uid, req_gid)
                    except PermissionError as exc:
                        raise _SyncErr(
                            "PERMISSION_DENIED", f"chown {chown_spec} failed: {exc}"
                        ) from None
                    except OSError as exc:
                        raise _SyncErr(
                            "IO_ERROR", f"chown {chown_spec} failed: {exc}"
                        ) from None
                    finally:
                        os.close(dfd)
            else:
                if lchown_fn is None:
                    raise _SyncErr(
                        "IO_ERROR", f"chown {chown_spec} failed: lchown unsupported"
                    )
                seen: set[str] = set()
                for path in [target_dir, *created_dirs]:
                    if path in seen:
                        continue
                    seen.add(path)
                    try:
                        lchown_fn(path, req_uid, req_gid)
                    except PermissionError as exc:
                        raise _SyncErr(
                            "PERMISSION_DENIED", f"chown {chown_spec} failed: {exc}"
                        ) from None
                    except OSError as exc:
                        raise _SyncErr(
                            "IO_ERROR", f"chown {chown_spec} failed: {exc}"
                        ) from None
    finally:
        if root_fd is not None:
            try:
                os.close(root_fd)
            except OSError:
                pass

    _emit("DONE", {"files": committed})


def main() -> None:
    try:
        _main()
    except _SyncErr as exc:
        _emit("ERR", {"code": exc.code, "message": exc.message})
        sys.exit(2)
    except PermissionError as exc:
        _emit("ERR", {"code": "PERMISSION_DENIED", "message": str(exc)})
        sys.exit(2)
    except Exception as exc:  # noqa: BLE001
        _emit("ERR", {"code": "IO_ERROR", "message": f"{type(exc).__name__}: {exc}"})
        sys.exit(2)


if __name__ == "__main__":
    main()
