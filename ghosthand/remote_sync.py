"""One-way incremental local-to-remote directory sync with SHA-256 diffing and atomic replacement."""

from __future__ import annotations

import asyncio
import base64
import errno
import fnmatch
import json
import os
import re
import shlex
import stat
import threading
from collections.abc import AsyncGenerator, Awaitable, Callable, Sequence
from contextlib import aclosing, suppress
from dataclasses import dataclass
from hashlib import sha256
from pathlib import Path, PurePosixPath
from time import monotonic
from typing import Any, TypeVar, cast
from uuid import uuid4

import anyio
import anyio.to_thread
import asyncssh
from asyncssh.constants import (
    FILEXFER_TYPE_DIRECTORY,
    FILEXFER_TYPE_REGULAR,
    FILEXFER_TYPE_SYMLINK,
)

from . import events
from .backend import (
    DirEntry,
    ProjectContext,
    RemoteConnection,
    RemoteFileSystem,
)
from .errors import (
    EXISTS_ERRORS,
    FS_ERRORS,
    MISSING_PATH,
    NOT_A_DIRECTORY,
    RECONNECT_ERRORS,
    UNSUPPORTED_ERRORS,
    GhosthandError,
)
from .exec_output import drain_stream
from .remote_files import (
    _SFTP_READ_SIZE,
    _apply_staged_metadata,
    _canonicalize_roots,
    _commit_staged_file,
    _match_writable_anchor,
    parse_write_path,
    resolve_cwd_path,
)
from .sync_stream import (
    _BUNDLE_CLOSE_TIMEOUT,
    _BUNDLE_HANDSHAKE_TIMEOUT,
    _BUNDLE_IDLE_TIMEOUT,
)
from .sync_stream import SyncLocalEntry as _LocalEntry
from .sync_stream import close_process as _close_process
from .sync_stream import stream_upload_bundle as _stream_upload_bundle

_PROGRESS_CHUNK_INTERVAL = 1.5
_PROGRESS_FILE_INTERVAL = 1.0
_DEFAULT_SYNC_CONCURRENCY = 4
_MAX_SYNC_CONCURRENCY = 16
_CHOWN_RE = re.compile(r"^(?:[A-Za-z0-9_.-]+(?::[A-Za-z0-9_.-]*)?|:[A-Za-z0-9_.-]+)$")

_T = TypeVar("_T")
_R = TypeVar("_R")

_REMOTE_MANIFEST_PY = """
import hashlib, json, os, stat, sys
root = sys.argv[2]
raw_in = sys.stdin.read().strip()
expected = json.loads(raw_in) if raw_in else None
files = {}
dirs = []
def _raise_err(err):
    raise err
for cur, dirnames, filenames in os.walk(root, topdown=True, followlinks=False, onerror=_raise_err):
    rel_cur = os.path.relpath(cur, root)
    rel_cur = "" if rel_cur == "." else rel_cur.replace(os.sep, "/")
    keep_dirs = []
    for d in dirnames:
        full = os.path.join(cur, d)
        rel = f"{rel_cur}/{d}" if rel_cur else d
        st = os.lstat(full)
        if stat.S_ISLNK(st.st_mode):
            files[rel] = {"type": "symlink", "size": st.st_size, "sha256": None}
        else:
            dirs.append(rel)
            keep_dirs.append(d)
    dirnames[:] = keep_dirs
    for fn in filenames:
        full = os.path.join(cur, fn)
        rel = f"{rel_cur}/{fn}" if rel_cur else fn
        st = os.lstat(full)
        if stat.S_ISLNK(st.st_mode):
            files[rel] = {"type": "symlink", "size": st.st_size, "sha256": None}
        elif stat.S_ISREG(st.st_mode):
            digest = None
            if expected is None or expected.get(rel) == st.st_size:
                h = hashlib.sha256()
                with open(full, "rb") as fh:
                    while True:
                        chunk = fh.read(262144)
                        if not chunk:
                            break
                        h.update(chunk)
                digest = h.hexdigest()
            files[rel] = {"type": "file", "size": st.st_size, "sha256": digest}
        else:
            files[rel] = {"type": "other", "size": st.st_size, "sha256": None}
print(json.dumps({"files": files, "dirs": dirs}, ensure_ascii=True))
""".strip()
_REMOTE_MANIFEST_B64 = base64.b64encode(_REMOTE_MANIFEST_PY.encode("utf-8")).decode(
    "ascii"
)
_REMOTE_MANIFEST_SH = (
    'command -v python3 >/dev/null 2>&1 || exit 127; '
    'exec python3 -c "import base64,sys; exec(base64.b64decode(sys.argv[1]))" "$1" "$2"'
)

_REMOTE_CHOWN_PY = """
import subprocess, sys
owner = sys.argv[2]
paths = [p for p in sys.stdin.buffer.read().split(b"\\0") if p]
batch = []
batch_bytes = 0
for p in paths:
    if batch and (len(batch) >= 500 or batch_bytes + len(p) + 1 > 32768):
        rc = subprocess.call(["chown", "-h", "--", owner, *batch])
        if rc != 0:
            sys.exit(rc)
        batch = []
        batch_bytes = 0
    batch.append(p)
    batch_bytes += len(p) + 1
if batch:
    rc = subprocess.call(["chown", "-h", "--", owner, *batch])
    if rc != 0:
        sys.exit(rc)
""".strip()
_REMOTE_CHOWN_B64 = base64.b64encode(_REMOTE_CHOWN_PY.encode("utf-8")).decode("ascii")
_REMOTE_CHOWN_SH = (
    'if command -v python3 >/dev/null 2>&1; then '
    'exec python3 -c "import base64,sys; exec(base64.b64decode(sys.argv[1]))" "$1" "$2"; '
    'elif command -v xargs >/dev/null 2>&1; then '
    'exec xargs -0 chown -h -- "$2"; '
    "else exit 127; fi"
)


@dataclass(frozen=True)
class _RemoteEntry:
    type: str
    size: int | None
    sha256: str | None


def _glob_match_parts(path_parts: list[str], pat_parts: list[str]) -> bool:
    """Match POSIX path segments against glob segments with '**' multi-segment support."""
    n, m = len(path_parts), len(pat_parts)
    dp = [[False] * (m + 1) for _ in range(n + 1)]
    dp[0][0] = True
    for j in range(1, m + 1):
        if pat_parts[j - 1] == "**":
            dp[0][j] = dp[0][j - 1]
    for i in range(1, n + 1):
        for j in range(1, m + 1):
            if pat_parts[j - 1] == "**":
                dp[i][j] = dp[i][j - 1] or dp[i - 1][j]
            elif fnmatch.fnmatchcase(path_parts[i - 1], pat_parts[j - 1]):
                dp[i][j] = dp[i - 1][j - 1]
    return dp[n][m]


def _matches_exclude(rel_posix: str, is_dir: bool, patterns: list[str]) -> bool:
    """Return True if a relative POSIX path (or any ancestor directory) matches an exclude glob."""
    if not patterns:
        return False
    parts = rel_posix.split("/")
    for raw in patterns:
        pat = raw.replace("\\", "/").lstrip("/").removeprefix("./")
        dir_only = pat.endswith("/")
        pat = pat.rstrip("/")
        if not pat:
            continue
        if "/" not in pat:
            if dir_only:
                if (is_dir and fnmatch.fnmatchcase(parts[-1], pat)) or any(
                    fnmatch.fnmatchcase(seg, pat) for seg in parts[:-1]
                ):
                    return True
            elif any(fnmatch.fnmatchcase(seg, pat) for seg in parts):
                return True
            continue
        pat_parts = pat.split("/")
        if dir_only:
            upper = len(parts) if is_dir else len(parts) - 1
            for end in range(1, upper + 1):
                if _glob_match_parts(parts[:end], pat_parts):
                    return True
        else:
            for end in range(1, len(parts) + 1):
                if _glob_match_parts(parts[:end], pat_parts):
                    return True
    return False


class _ScanCancelled(Exception):
    """Internal signal that a local sync scan was cooperatively cancelled."""


def _hash_local_file(
    path: Path, *, cancel_event: threading.Event | None = None
) -> str:
    digest = sha256()
    with path.open("rb") as fh:
        while chunk := fh.read(_SFTP_READ_SIZE):
            if cancel_event is not None and cancel_event.is_set():
                raise _ScanCancelled
            digest.update(chunk)
    return digest.hexdigest()


def _is_safe_rel_path(rel: str) -> bool:
    """Validate that a manifest entry is a normalized relative POSIX path with no traversal segments."""
    if not rel or rel.startswith("/") or "\\" in rel or "\0" in rel:
        return False
    parts = rel.split("/")
    return all(part not in ("", ".", "..") for part in parts)


def _is_reparse_or_symlink(
    entry: os.DirEntry[str], st: os.stat_result | None = None
) -> bool:
    if entry.is_symlink():
        return True
    if os.name == "nt":
        isjunction = getattr(os.path, "isjunction", None)
        if callable(isjunction) and isjunction(entry.path):
            return True
        if st is not None:
            reparse_flag = getattr(stat, "FILE_ATTRIBUTE_REPARSE_POINT", 0x400)
            attrs = getattr(st, "st_file_attributes", 0)
            if attrs & reparse_flag:
                return True
    return False


def _scan_local_dir(
    src_root: Path,
    excludes: list[str],
    cancel_event: threading.Event | None = None,
) -> tuple[dict[str, _LocalEntry], set[str], int]:
    """Walk src_root without following symlinks/junctions and hash every included regular file."""
    files: dict[str, _LocalEntry] = {}
    dirs: set[str] = set()
    skipped_symlinks = 0

    def _walk(current: Path, rel_prefix: str) -> None:
        nonlocal skipped_symlinks
        if cancel_event is not None and cancel_event.is_set():
            raise _ScanCancelled
        try:
            with os.scandir(current) as it:
                entries = sorted(it, key=lambda e: e.name)
        except PermissionError as exc:
            raise GhosthandError(
                "PERMISSION_DENIED", f"Local directory access denied: {current}"
            ) from exc
        except OSError as exc:
            raise GhosthandError(
                "IO_ERROR", f"Cannot scan local directory {current}: {exc}"
            ) from exc
        for entry in entries:
            if cancel_event is not None and cancel_event.is_set():
                raise _ScanCancelled
            name = entry.name
            rel = f"{rel_prefix}/{name}" if rel_prefix else name
            if _is_reparse_or_symlink(entry):
                if not _matches_exclude(rel, False, excludes):
                    skipped_symlinks += 1
                continue
            try:
                st = entry.stat(follow_symlinks=False)
            except FileNotFoundError:
                continue
            except PermissionError as exc:
                raise GhosthandError(
                    "PERMISSION_DENIED", f"Local file access denied: {entry.path}"
                ) from exc
            except OSError as exc:
                raise GhosthandError(
                    "IO_ERROR", f"Cannot stat local path {entry.path}: {exc}"
                ) from exc
            if _is_reparse_or_symlink(entry, st):
                if not _matches_exclude(rel, False, excludes):
                    skipped_symlinks += 1
                continue
            if stat.S_ISDIR(st.st_mode):
                if _matches_exclude(rel, True, excludes):
                    continue
                dirs.add(rel)
                _walk(Path(entry.path), rel)
            elif stat.S_ISREG(st.st_mode):
                if _matches_exclude(rel, False, excludes):
                    continue
                entry_path = Path(entry.path)
                try:
                    file_hash = _hash_local_file(entry_path, cancel_event=cancel_event)
                except _ScanCancelled:
                    raise
                except PermissionError as exc:
                    raise GhosthandError(
                        "PERMISSION_DENIED", f"Local file access denied: {entry_path}"
                    ) from exc
                except OSError as exc:
                    raise GhosthandError(
                        "IO_ERROR", f"Cannot read local file {entry_path}: {exc}"
                    ) from exc
                is_exec = False if os.name == "nt" else bool(st.st_mode & 0o111)
                files[rel] = _LocalEntry(
                    rel_path=rel,
                    local_path=entry_path,
                    size=st.st_size,
                    sha256=file_hash,
                    is_executable=is_exec,
                )

    _walk(src_root, "")
    return files, dirs, skipped_symlinks


async def _validate_missing_relative_target(
    sftp: RemoteFileSystem,
    root: PurePosixPath,
    rel_target: PurePosixPath,
) -> tuple[PurePosixPath, bool]:
    """Validate every existing prefix of a relative target path without creating directories."""
    current = root
    parts = [p for p in rel_target.parts if p not in ("", ".")]
    for index, part in enumerate(parts):
        next_path = current / part
        try:
            attrs = await sftp.lstat(str(next_path))
        except MISSING_PATH:
            remaining = PurePosixPath(*parts[index:])
            return current / remaining, False
        if attrs.type == FILEXFER_TYPE_SYMLINK:
            if index == len(parts) - 1:
                raise GhosthandError(
                    "INVALID_ARGUMENT",
                    "Remote sync destination must not be a symlink",
                )
            try:
                target = PurePosixPath(await sftp.realpath(str(next_path)))
            except MISSING_PATH:
                raise GhosthandError(
                    "NOT_A_DIRECTORY",
                    "Remote sync parent path component is not a directory",
                ) from None
            if not target.is_relative_to(root) or ".." in target.parts:
                raise GhosthandError(
                    "PATH_OUTSIDE_ROOT", "Path resolves outside allowed root"
                )
            try:
                target_attrs = await sftp.stat(str(target))
            except MISSING_PATH:
                raise GhosthandError(
                    "NOT_A_DIRECTORY",
                    "Remote sync parent path component is not a directory",
                ) from None
            if target_attrs.type != FILEXFER_TYPE_DIRECTORY:
                raise GhosthandError(
                    "NOT_A_DIRECTORY",
                    "Remote sync parent path component is not a directory",
                )
            current = target
            continue
        if attrs.type != FILEXFER_TYPE_DIRECTORY:
            if index == len(parts) - 1:
                raise GhosthandError(
                    "NOT_A_DIRECTORY",
                    "Remote sync destination is not a directory",
                )
            raise GhosthandError(
                "NOT_A_DIRECTORY",
                "Remote sync parent path component is not a directory",
            )
        current = next_path
    return current, True


async def _resolve_sync_target(
    sftp: RemoteFileSystem,
    root: PurePosixPath,
    parsed: PurePosixPath,
    writable_roots: tuple[PurePosixPath, ...],
    *,
    restrict: bool,
) -> tuple[PurePosixPath, bool]:
    """Validate remote sync destination without mutating remote state; return (target_dir, exists)."""
    if parsed in (PurePosixPath("."), PurePosixPath("/")) or not parsed.name:
        resolved, _ = await resolve_cwd_path(
            sftp, root, writable_roots, str(parsed), restrict=restrict
        )
        attrs = await sftp.stat(str(resolved))
        if attrs.type != FILEXFER_TYPE_DIRECTORY:
            raise GhosthandError(
                "NOT_A_DIRECTORY", "Remote sync destination is not a directory"
            )
        return resolved, True

    if not parsed.is_absolute():
        return await _validate_missing_relative_target(sftp, root, parsed)

    if not restrict:
        try:
            parent = PurePosixPath(await sftp.realpath(str(parsed.parent)))
            if not parent.is_absolute() or ".." in parent.parts:
                raise GhosthandError(
                    "PATH_OUTSIDE_ROOT", "Path resolved to an invalid target"
                )
            parent_attrs = await sftp.stat(str(parent))
        except NOT_A_DIRECTORY:
            raise GhosthandError(
                "NOT_A_DIRECTORY",
                "Remote sync parent path component is not a directory",
            ) from None
        except MISSING_PATH:
            # OpenSSH SFTP realpath may succeed for a single missing trailing component, so both
            # realpath() and stat() MISSING_PATH fall back to walking up to the longest existing ancestor.
            for ancestor in parsed.parents:
                try:
                    cand = PurePosixPath(await sftp.realpath(str(ancestor)))
                    attrs = await sftp.stat(str(cand))
                except MISSING_PATH:
                    continue
                except NOT_A_DIRECTORY:
                    raise GhosthandError(
                        "NOT_A_DIRECTORY",
                        "Remote sync parent path component is not a directory",
                    ) from None
                if not cand.is_absolute() or ".." in cand.parts:
                    raise GhosthandError(
                        "PATH_OUTSIDE_ROOT", "Path resolved to an invalid target"
                    )
                if attrs.type != FILEXFER_TYPE_DIRECTORY:
                    raise GhosthandError(
                        "NOT_A_DIRECTORY",
                        "Remote sync parent path component is not a directory",
                    )
                return cand / parsed.relative_to(ancestor), False
            raise GhosthandError(
                "PATH_NOT_FOUND", "Parent directory does not exist"
            ) from None

        if parent_attrs.type != FILEXFER_TYPE_DIRECTORY:
            raise GhosthandError(
                "NOT_A_DIRECTORY",
                "Remote sync parent path component is not a directory",
            )
        candidate = parent / parsed.name
        try:
            attrs = await sftp.lstat(str(candidate))
        except MISSING_PATH:
            return candidate, False
        if attrs.type == FILEXFER_TYPE_SYMLINK:
            raise GhosthandError(
                "INVALID_ARGUMENT", "Remote sync destination must not be a symlink"
            )
        if attrs.type != FILEXFER_TYPE_DIRECTORY:
            raise GhosthandError(
                "NOT_A_DIRECTORY", "Remote sync destination is not a directory"
            )
        return candidate, True

    # Absolute path with restrict=True: allow configured writable roots and descendants.
    canonical_roots = await _canonicalize_roots(sftp, writable_roots)
    # Direct match on a configured writable root (reject arbitrary terminal symlinks inside a writable root pointing back to the root).
    is_configured_root = parsed in writable_roots
    if not is_configured_root:
        with suppress(*MISSING_PATH, *NOT_A_DIRECTORY):
            self_lstat = await sftp.lstat(str(parsed))
            if self_lstat.type == FILEXFER_TYPE_SYMLINK:
                raise GhosthandError(
                    "INVALID_ARGUMENT", "Remote sync destination must not be a symlink"
                )
    try:
        resolved_self = PurePosixPath(await sftp.realpath(str(parsed)))
    except MISSING_PATH + NOT_A_DIRECTORY:
        resolved_self = None
    if resolved_self is not None and any(
        resolved_self == canonical for canonical in canonical_roots
    ):
        attrs = await sftp.stat(str(resolved_self))
        if attrs.type != FILEXFER_TYPE_DIRECTORY:
            raise GhosthandError(
                "NOT_A_DIRECTORY", "Remote sync destination is not a directory"
            )
        return resolved_self, True

    matched = await _match_writable_anchor(sftp, parsed, canonical_roots)
    if matched is None:
        raise GhosthandError(
            "PATH_OUTSIDE_ROOT",
            "Path resolves outside REMOTE_PROJECT_ROOT and SSH_WRITABLE_ROOTS",
        )
    anchor, rel_target = matched
    return await _validate_missing_relative_target(sftp, anchor, rel_target)


async def _ensure_dir_no_symlinks(
    sftp: RemoteFileSystem,
    base: PurePosixPath,
    rel_dir: str,
    created_dirs: list[str],
) -> None:
    """Ensure base / rel_dir exists, creating missing segments while rejecting any symlink segment."""
    current = base
    for part in PurePosixPath(rel_dir).parts:
        if part in ("", "."):
            continue
        next_path = current / part
        next_str = str(next_path)
        try:
            attrs = await sftp.lstat(next_str)
            if attrs.type == FILEXFER_TYPE_SYMLINK:
                raise GhosthandError(
                    "INVALID_ARGUMENT",
                    f"Remote path segment is a symlink, not a directory: {next_str}",
                )
            if attrs.type != FILEXFER_TYPE_DIRECTORY:
                raise GhosthandError(
                    "INVALID_ARGUMENT",
                    f"Remote path segment is not a directory: {next_str}",
                )
        except MISSING_PATH:
            try:
                await sftp.mkdir(next_str)
                created_dirs.append(next_str)
            except EXISTS_ERRORS + (asyncssh.SFTPFailure,):
                attrs = await sftp.lstat(next_str)
                if attrs.type != FILEXFER_TYPE_DIRECTORY:
                    raise GhosthandError(
                        "INVALID_ARGUMENT",
                        f"Remote path segment is not a directory: {next_str}",
                    ) from None
        current = next_path


async def _ensure_target_root(
    sftp: RemoteFileSystem,
    target_dir: PurePosixPath,
    created_dirs: list[str],
) -> None:
    """Create missing trailing segments of target_dir from its longest existing ancestor."""
    missing: list[PurePosixPath] = []
    cur = target_dir
    while True:
        try:
            attrs = await sftp.lstat(str(cur))
        except MISSING_PATH:
            if cur == cur.parent:
                raise GhosthandError(
                    "PATH_NOT_FOUND", "Remote sync parent directory does not exist"
                ) from None
            missing.append(cur)
            cur = cur.parent
            continue
        if attrs.type == FILEXFER_TYPE_SYMLINK and not missing:
            raise GhosthandError(
                "INVALID_ARGUMENT", "Remote sync destination must not be a symlink"
            )
        if attrs.type != FILEXFER_TYPE_DIRECTORY:
            raise GhosthandError(
                "NOT_A_DIRECTORY",
                "Remote sync destination or parent is not a directory",
            )
        break
    for directory in reversed(missing):
        dir_str = str(directory)
        try:
            await sftp.mkdir(dir_str)
            created_dirs.append(dir_str)
        except EXISTS_ERRORS + (asyncssh.SFTPFailure,):
            attrs = await sftp.lstat(dir_str)
            if attrs.type != FILEXFER_TYPE_DIRECTORY:
                raise GhosthandError(
                    "NOT_A_DIRECTORY",
                    "Remote sync destination is not a directory",
                ) from None


async def _probe_remote_manifest(
    connection: RemoteConnection,
    sftp: RemoteFileSystem,
    target_dir: str,
    local_files: dict[str, _LocalEntry],
) -> tuple[dict[str, _RemoteEntry], set[str]]:
    """Collect remote file types/sizes/hashes and directory set in one round-trip, falling back to SFTP."""
    run_fn: Any = getattr(connection, "run", None)
    if run_fn is not None:
        clean_path = getattr(connection, "clean_path", None)
        path_prefix = (
            f"PATH={shlex.quote(clean_path)} "
            if isinstance(clean_path, str) and clean_path
            else ""
        )
        cmd = (
            f"{path_prefix}/bin/sh -c {shlex.quote(_REMOTE_MANIFEST_SH)} "
            f"_ {shlex.quote(_REMOTE_MANIFEST_B64)} {shlex.quote(target_dir)}"
        )
        expected_sizes = json.dumps(
            {rel: entry.size for rel, entry in local_files.items()},
            separators=(",", ":"),
        )
        try:
            if isinstance(connection, asyncssh.SSHClientConnection):
                # Manage real AsyncSSH manifest processes explicitly so dry-run cancellation closes the channel.
                proc = await connection.create_process(
                    cmd, request_pty=False, encoding="utf-8", errors="replace"
                )
                try:
                    proc.stdin.write(expected_sizes)
                    await drain_stream(proc.stdin)
                    proc.stdin.write_eof()
                    stdout_text, _ = await proc.communicate()
                    completed: Any = type(
                        "_ManifestCompleted",
                        (),
                        {"exit_status": proc.exit_status, "stdout": stdout_text},
                    )()
                finally:
                    await _close_process(proc)
            else:
                completed = await run_fn(cmd, input=expected_sizes, encoding="utf-8")
        except RECONNECT_ERRORS:
            raise
        except (
            GhosthandError,
            asyncssh.Error,
            OSError,
            asyncio.TimeoutError,
            TypeError,
            ValueError,
        ):
            completed = None
        if completed is not None and getattr(completed, "exit_status", None) == 0:
            raw_out = getattr(completed, "stdout", None)
            if isinstance(raw_out, bytes):
                text = raw_out.decode("utf-8", errors="replace")
            elif isinstance(raw_out, str):
                text = raw_out
            else:
                text = ""
            try:
                data = json.loads(text)
            except ValueError:
                data = None
            if (
                isinstance(data, dict)
                and isinstance(data.get("files"), dict)
                and isinstance(data.get("dirs"), list)
            ):
                remote_files: dict[str, _RemoteEntry] = {}
                valid = True
                for rel, meta in data["files"].items():
                    if (
                        not isinstance(rel, str)
                        or not _is_safe_rel_path(rel)
                        or not isinstance(meta, dict)
                    ):
                        valid = False
                        break
                    kind = meta.get("type")
                    size = meta.get("size")
                    digest = meta.get("sha256")
                    if not isinstance(kind, str):
                        valid = False
                        break
                    remote_files[rel] = _RemoteEntry(
                        type=kind,
                        size=size if isinstance(size, int) else None,
                        sha256=digest.lower() if isinstance(digest, str) else None,
                    )
                if valid and all(
                    isinstance(d, str) and _is_safe_rel_path(d) for d in data["dirs"]
                ):
                    return remote_files, set(data["dirs"])

    # Fallback: recursive SFTP scandir + streaming SHA-256 (only hashing candidate matching-size files).
    remote_files = {}
    remote_dirs: set[str] = set()

    async def _scan(abs_dir: str, rel_prefix: str) -> None:
        scan = cast(
            AsyncGenerator[DirEntry, None],
            sftp.scandir(abs_dir.encode("utf-8")),
        )
        entries: list[tuple[str, int, int | None]] = []
        async with aclosing(scan) as listing:
            async for entry in listing:
                raw_name = (
                    entry.filename
                    if isinstance(entry.filename, bytes)
                    else entry.filename.encode("utf-8")
                )
                if raw_name in (b".", b"..") or not raw_name or any(
                    c in raw_name for c in b"/\\\0"
                ):
                    continue
                try:
                    name = raw_name.decode("utf-8")
                except UnicodeDecodeError:
                    continue
                entries.append((name, entry.attrs.type, entry.attrs.size))
        for name, kind, size in entries:
            rel = f"{rel_prefix}/{name}" if rel_prefix else name
            full = f"{abs_dir}/{name}"
            if kind == FILEXFER_TYPE_DIRECTORY:
                remote_dirs.add(rel)
                await _scan(full, rel)
            elif kind == FILEXFER_TYPE_SYMLINK:
                remote_files[rel] = _RemoteEntry("symlink", size, None)
            elif kind == FILEXFER_TYPE_REGULAR:
                loc = local_files.get(rel)
                file_hash: str | None = None
                if loc is not None and (size is None or size == loc.size):
                    digest = sha256()
                    async with sftp.open(full, "rb") as fh:
                        while chunk := await fh.read(_SFTP_READ_SIZE):
                            digest.update(bytes(chunk))
                    file_hash = digest.hexdigest()
                remote_files[rel] = _RemoteEntry("file", size, file_hash)
            else:
                remote_files[rel] = _RemoteEntry("other", size, None)

    await _scan(target_dir, "")
    return remote_files, remote_dirs


async def _run_remote_chown(
    connection: RemoteConnection, owner: str, paths: list[str]
) -> None:
    if not paths:
        return
    run_fn: Any = getattr(connection, "run", None)
    if run_fn is None:
        raise GhosthandError(
            "IO_ERROR", "Remote command execution is unavailable for chown"
        )
    clean_path = getattr(connection, "clean_path", None)
    path_prefix = (
        f"PATH={shlex.quote(clean_path)} "
        if isinstance(clean_path, str) and clean_path
        else ""
    )
    cmd = (
        f"{path_prefix}/bin/sh -c {shlex.quote(_REMOTE_CHOWN_SH)} "
        f"_ {shlex.quote(_REMOTE_CHOWN_B64)} {shlex.quote(owner)}"
    )
    payload = "\0".join(paths) + "\0"
    completed = await run_fn(cmd, input=payload, encoding="utf-8")
    exit_status = getattr(completed, "exit_status", None)
    if exit_status != 0:
        raw_err = getattr(completed, "stderr", None) or ""
        if isinstance(raw_err, bytes):
            err_text = raw_err.decode("utf-8", errors="replace").strip()
        else:
            err_text = str(raw_err).strip()
        lower = err_text.lower()
        if "operation not permitted" in lower or "permission denied" in lower:
            raise GhosthandError(
                "PERMISSION_DENIED",
                f"chown {owner} failed: {err_text or f'exit status {exit_status}'}",
            )
        raise GhosthandError(
            "IO_ERROR",
            f"chown {owner} failed: {err_text or f'exit status {exit_status}'}",
        )


async def _run_bounded(
    items: Sequence[_T],
    concurrency: int,
    worker: Callable[[_T], Awaitable[_R]],
) -> list[_R]:
    """Run worker over items with bounded concurrency, cancelling siblings on any failure."""
    if not items:
        return []
    if concurrency <= 1 or len(items) == 1:
        return [await worker(item) for item in items]
    sem = asyncio.Semaphore(concurrency)

    async def _bounded(item: _T) -> _R:
        async with sem:
            return await worker(item)

    tasks = [asyncio.create_task(_bounded(item)) for item in items]
    try:
        return await asyncio.gather(*tasks)
    except BaseException:
        for task in tasks:
            if not task.done():
                task.cancel()
        await asyncio.gather(*tasks, return_exceptions=True)
        raise


async def sync_directory(
    project: ProjectContext,
    details: dict[str, Any],
    local_dir: str,
    rel_path: str,
    *,
    delete: bool = False,
    dry_run: bool = False,
    excludes: list[str] | None = None,
    chown: str | None = None,
    mode: int | None = None,
    concurrency: int = _DEFAULT_SYNC_CONCURRENCY,
) -> dict[str, Any]:
    """Incrementally sync a local directory to a remote directory with SHA-256 comparison."""
    started = monotonic()
    restrict = project.settings.effective_restrict_to_root
    writable_roots = project.settings.writable_roots
    parsed = parse_write_path(rel_path, writable_roots, restrict=restrict)
    details["path"] = str(
        parsed if parsed.is_absolute() else project.settings.root / parsed
    )

    if (
        isinstance(concurrency, bool)
        or not isinstance(concurrency, int)
        or not 1 <= concurrency <= _MAX_SYNC_CONCURRENCY
    ):
        raise GhosthandError(
            "INVALID_ARGUMENT",
            f"concurrency must be an integer between 1 and {_MAX_SYNC_CONCURRENCY}",
        )
    if mode is not None and (
        isinstance(mode, bool) or not isinstance(mode, int) or not 0 <= mode <= 0o7777
    ):
        raise GhosthandError(
            "INVALID_ARGUMENT", "mode must be an integer between 0 and 0o7777"
        )
    if chown is not None and (
        not isinstance(chown, str)
        or not _CHOWN_RE.fullmatch(chown)
        or chown.startswith("-")
    ):
        raise GhosthandError(
            "INVALID_ARGUMENT",
            "chown must match USER, USER:GROUP, USER:, or :GROUP",
        )
    normalized_excludes: list[str] = []
    if excludes is not None:
        if not isinstance(excludes, list) or not all(
            isinstance(item, str) and item and "\0" not in item for item in excludes
        ):
            raise GhosthandError(
                "INVALID_ARGUMENT",
                "excludes must be a list of non-empty glob strings without NUL",
            )
        normalized_excludes = list(excludes)

    if not local_dir or "\0" in local_dir or not Path(local_dir).is_absolute():
        raise GhosthandError(
            "INVALID_ARGUMENT", "local_dir must be an absolute local path"
        )
    raw_src = Path(local_dir)
    try:
        src_stat = raw_src.stat()
    except FileNotFoundError as exc:
        raise GhosthandError(
            "PATH_NOT_FOUND", f"Local source directory does not exist: {raw_src}"
        ) from exc
    except PermissionError as exc:
        raise GhosthandError(
            "PERMISSION_DENIED", f"Local directory access denied: {raw_src}"
        ) from exc
    except OSError as exc:
        raise GhosthandError(
            "IO_ERROR", f"Cannot access local source directory {raw_src}: {exc}"
        ) from exc
    if not stat.S_ISDIR(src_stat.st_mode):
        raise GhosthandError(
            "INVALID_ARGUMENT", f"Local source must be a directory: {raw_src}"
        )
    src_root = raw_src.resolve()

    cancel_scan = threading.Event()
    try:
        local_files, scanned_dirs, skipped_symlinks = await anyio.to_thread.run_sync(
            _scan_local_dir, src_root, normalized_excludes, cancel_scan
        )
    except _ScanCancelled:
        raise asyncio.CancelledError from None
    finally:
        cancel_scan.set()
    local_dirs: set[str] = set(scanned_dirs)
    for rel in local_files:
        parts = rel.split("/")
        for depth in range(1, len(parts)):
            local_dirs.add("/".join(parts[:depth]))

    def _plan(
        remote_files: dict[str, _RemoteEntry],
        remote_dirs: set[str],
    ) -> tuple[list[str], list[str], list[str], int, list[str]]:
        for local_dir_rel in sorted(local_dirs):
            if local_dir_rel in remote_files:
                raise GhosthandError(
                    "INVALID_ARGUMENT",
                    f"Remote non-directory conflicts with local directory: {local_dir_rel}",
                )
        created: list[str] = []
        updated: list[str] = []
        unchanged_count = 0
        for rel in sorted(local_files):
            if rel in remote_dirs:
                raise GhosthandError(
                    "INVALID_ARGUMENT",
                    f"Remote directory conflicts with local file: {rel}",
                )
            rem = remote_files.get(rel)
            if rem is None:
                created.append(rel)
            elif rem.type != "file":
                raise GhosthandError(
                    "INVALID_ARGUMENT",
                    f"Remote {rem.type} conflicts with local file: {rel}",
                )
            elif rem.size == local_files[rel].size and rem.sha256 == local_files[rel].sha256:
                unchanged_count += 1
            else:
                updated.append(rel)

        deleted: list[str] = []
        prunable_dirs: list[str] = []
        if delete:
            deleted_set: set[str] = set()
            for rel in sorted(remote_files):
                if (
                    rel not in local_files
                    and not _matches_exclude(rel, False, normalized_excludes)
                    and remote_files[rel].type in ("file", "symlink")
                ):
                    deleted.append(rel)
                    deleted_set.add(rel)
            # Determine which non-local directories will have no remaining non-deleted entries beneath them.
            kept_entries = set(local_files) | (set(remote_files) - deleted_set)
            kept_excluded_dirs = {
                d
                for d in remote_dirs
                if _matches_exclude(d, True, normalized_excludes)
            }
            for d in sorted(
                remote_dirs, key=lambda item: (-item.count("/"), item)
            ):
                if d in local_dirs or d in kept_excluded_dirs:
                    continue
                prefix = d + "/"
                if any(
                    entry.startswith(prefix) for entry in kept_entries
                ) or any(
                    ex_dir.startswith(prefix) for ex_dir in kept_excluded_dirs
                ):
                    continue
                prunable_dirs.append(d)
        return created, updated, deleted, unchanged_count, prunable_dirs

    if dry_run:
        async def _dry_op(
            connection: RemoteConnection,
            sftp: RemoteFileSystem,
            root: PurePosixPath,
        ) -> dict[str, Any]:
            details["path"] = str(parsed if parsed.is_absolute() else root / parsed)
            target_dir, target_exists = await _resolve_sync_target(
                sftp, root, parsed, writable_roots, restrict=restrict
            )
            details["path"] = str(target_dir)
            if target_exists:
                remote_files, remote_dirs = await _probe_remote_manifest(
                    connection, sftp, str(target_dir), local_files
                )
            else:
                remote_files, remote_dirs = {}, set()
            created, updated, deleted, unchanged_count, prunable_dirs = _plan(
                remote_files, remote_dirs
            )
            return {
                **details,
                "path": str(target_dir),
                "local_dir": str(src_root),
                "dry_run": True,
                "delete": delete,
                "created": created,
                "updated": updated,
                "deleted": deleted,
                "deleted_dirs": prunable_dirs,
                "unchanged_count": unchanged_count,
                "skipped_symlinks": skipped_symlinks,
                "bytes_transferred": 0,
                "files_transferred": 0,
                "transfer_mode": "none",
                "duration_ms": round((monotonic() - started) * 1000),
            }

        return await project._run_idempotent(_dry_op)

    async with project._write_lock, project._session() as (connection, sftp, root):
        details["path"] = str(parsed if parsed.is_absolute() else root / parsed)
        target_dir, target_exists = await _resolve_sync_target(
            sftp, root, parsed, writable_roots, restrict=restrict
        )
        target_str = str(target_dir)
        details["path"] = target_str
        if target_exists:
            remote_files, remote_dirs = await _probe_remote_manifest(
                connection, sftp, target_str, local_files
            )
        else:
            remote_files, remote_dirs = {}, set()

        created, updated, deleted, unchanged_count, prunable_dirs = _plan(
            remote_files, remote_dirs
        )

        # On case-insensitive filesystems (e.g. WSL DrvFs), delete case-colliding obsolete remote files
        # before uploading their differently-cased replacements so post-upload deletion cannot remove the new file.
        all_uploads = [*created, *updated]
        pre_delete: list[str] = []
        post_delete: list[str] = list(deleted)
        if delete and deleted and all_uploads:
            upload_folded = {rel.casefold() for rel in all_uploads}
            pre_delete = [rel for rel in deleted if rel.casefold() in upload_folded]
            if pre_delete:
                pre_set = set(pre_delete)
                post_delete = [rel for rel in deleted if rel not in pre_set]
                for rel in pre_delete:
                    with suppress(*MISSING_PATH):
                        await sftp.remove(str(target_dir / rel))

        missing_dirs = sorted(local_dirs - remote_dirs)
        all_local_dirs = sorted(local_dirs)
        # WSLFileClient shares a single local stdio RPC pipe; serialize fallback ops on WSL so
        # sibling cancellation can never tear down an in-flight RPC on the shared pipe.
        effective_concurrency = 1 if project.settings.is_wsl else concurrency
        total_transfer_bytes = sum(local_files[rel].size for rel in all_uploads)
        files_total = len(all_uploads)
        files_done = 0
        bytes_transferred = 0
        last_progress = started
        created_dirs: list[str] = []
        uploaded_abs_paths: list[str] = []
        used_stream = False

        # Fast path: stream dirs + Phase 1 (created) + Phase 2 (updated) + chown over a single SSH exec channel.
        if (
            not project.settings.is_wsl
            and files_total >= 2
            and callable(getattr(connection, "create_process", None))
        ):
            used_stream, bytes_transferred, files_done = await _stream_upload_bundle(
                connection,
                target_str,
                target_exists,
                missing_dirs,
                created,
                updated,
                local_files,
                chown=chown,
                mode=mode,
                total_transfer_bytes=total_transfer_bytes,
                started=started,
                handshake_timeout=_BUNDLE_HANDSHAKE_TIMEOUT,
                idle_timeout=_BUNDLE_IDLE_TIMEOUT,
                close_timeout=_BUNDLE_CLOSE_TIMEOUT,
                progress_chunk_interval=_PROGRESS_CHUNK_INTERVAL,
                progress_file_interval=_PROGRESS_FILE_INTERVAL,
            )

        if not used_stream:
            # Phase 1 setup: ensure target root and verify/create ALL local subdirectories by depth level
            # without symlink traversal (checking existing remote_dirs as well prevents post-manifest substitution).
            if not target_exists:
                await _ensure_target_root(sftp, target_dir, created_dirs)
            if all_local_dirs:
                dirs_by_depth: dict[int, list[str]] = {}
                for rel_subdir in all_local_dirs:
                    dirs_by_depth.setdefault(rel_subdir.count("/"), []).append(
                        rel_subdir
                    )

                async def _ensure_one_dir(rel_subdir: str) -> list[str]:
                    local_created: list[str] = []
                    await _ensure_dir_no_symlinks(
                        sftp, target_dir, rel_subdir, local_created
                    )
                    return local_created

                seen_created_dirs: set[str] = set(created_dirs)
                for depth in sorted(dirs_by_depth):
                    depth_results = await _run_bounded(
                        dirs_by_depth[depth], effective_concurrency, _ensure_one_dir
                    )
                    for batch in depth_results:
                        for dir_path in batch:
                            if dir_path not in seen_created_dirs:
                                seen_created_dirs.add(dir_path)
                                created_dirs.append(dir_path)

            async def _upload_one(rel: str, *, is_new: bool) -> str:
                nonlocal bytes_transferred, files_done, last_progress
                loc = local_files[rel]
                dest_path = target_dir / rel
                dest_str = str(dest_path)
                existing = None
                if not is_new:
                    with suppress(*MISSING_PATH):
                        existing = await sftp.lstat(dest_str)
                    if existing is not None and existing.type != FILEXFER_TYPE_REGULAR:
                        raise GhosthandError(
                            "INVALID_ARGUMENT",
                            f"Existing remote destination must be a regular file: {rel}",
                        )

                try:
                    local_fh = await anyio.open_file(loc.local_path, "rb")
                except FileNotFoundError as exc:
                    raise GhosthandError(
                        "PATH_NOT_FOUND",
                        f"Local source file disappeared during sync: {loc.local_path}",
                    ) from exc
                except PermissionError as exc:
                    raise GhosthandError(
                        "PERMISSION_DENIED",
                        f"Local file access denied: {loc.local_path}",
                    ) from exc
                except OSError as exc:
                    raise GhosthandError(
                        "IO_ERROR",
                        f"Cannot open local file {loc.local_path}: {exc}",
                    ) from exc

                temporary = str(dest_path.parent / f".ssh-mcp-{uuid4().hex}.tmp")
                temp_may_exist = False
                file_bytes = 0
                stream_digest = sha256()
                try:
                    try:
                        # Mark temp_may_exist before awaiting OPEN so cancellation mid-OPEN still cleans up
                        # our unique uuid4 temp path if the server already created it before the cancel arrived.
                        temp_may_exist = True
                        async with sftp.open(
                            temporary, "xb", attrs=asyncssh.SFTPAttrs(permissions=0o600)
                        ) as remote_file:
                            while True:
                                try:
                                    chunk = await local_fh.read(_SFTP_READ_SIZE)
                                except OSError as exc:
                                    raise GhosthandError(
                                        "IO_ERROR",
                                        f"Failed reading local file {loc.local_path}: {exc}",
                                    ) from exc
                                if not chunk:
                                    break
                                if file_bytes + len(chunk) > loc.size:
                                    raise GhosthandError(
                                        "IO_ERROR",
                                        f"Local file changed size during sync: {loc.local_path}",
                                    )
                                if await remote_file.write(chunk) != len(chunk):
                                    raise GhosthandError(
                                        "IO_ERROR", "Incomplete SFTP write"
                                    )
                                stream_digest.update(chunk)
                                file_bytes += len(chunk)
                                bytes_transferred += len(chunk)
                                now = monotonic()
                                if now - last_progress >= _PROGRESS_CHUNK_INTERVAL:
                                    last_progress = now
                                    await events.emit_event(
                                        {
                                            "event": "transfer_progress",
                                            "op": "sync",
                                            "bytes_transferred": bytes_transferred,
                                            "total_bytes": total_transfer_bytes,
                                            "elapsed_ms": round((now - started) * 1000),
                                            "files_done": files_done,
                                            "files_total": files_total,
                                            "current_file": rel,
                                        }
                                    )
                            if (
                                file_bytes != loc.size
                                or stream_digest.hexdigest() != loc.sha256
                            ):
                                raise GhosthandError(
                                    "IO_ERROR",
                                    f"Local file changed during sync: {loc.local_path}",
                                )
                            default_mode = 0o755 if loc.is_executable else 0o644
                            await _apply_staged_metadata(
                                sftp,
                                remote_file,
                                temporary,
                                existing,
                                default_mode=default_mode,
                                mode=mode,
                            )
                    finally:
                        with anyio.move_on_after(3, shield=True), suppress(OSError):
                            await local_fh.aclose()
                    atomic_method = await _commit_staged_file(
                        sftp,
                        temporary,
                        dest_str,
                        existing=existing,
                        create_only=False,
                    )
                    temp_may_exist = atomic_method == "hardlink"
                finally:
                    if temp_may_exist:
                        with anyio.move_on_after(3, shield=True), suppress(*FS_ERRORS):
                            await sftp.remove(temporary)

                files_done += 1
                now = monotonic()
                if now - last_progress >= _PROGRESS_FILE_INTERVAL:
                    last_progress = now
                    await events.emit_event(
                        {
                            "event": "transfer_progress",
                            "op": "sync",
                            "bytes_transferred": bytes_transferred,
                            "total_bytes": total_transfer_bytes,
                            "elapsed_ms": round((now - started) * 1000),
                            "files_done": files_done,
                            "files_total": files_total,
                            "current_file": rel,
                        }
                    )
                return dest_str

            # Phase 1: commit ALL newly created files before overwriting any existing files.
            uploaded_abs_paths.extend(
                await _run_bounded(
                    created, effective_concurrency, lambda rel: _upload_one(rel, is_new=True)
                )
            )
            # Phase 2: commit ALL updated files before deleting obsolete files.
            uploaded_abs_paths.extend(
                await _run_bounded(
                    updated, effective_concurrency, lambda rel: _upload_one(rel, is_new=False)
                )
            )

        if files_total > 0:
            await events.emit_event(
                {
                    "event": "transfer_progress",
                    "op": "sync",
                    "bytes_transferred": bytes_transferred,
                    "total_bytes": total_transfer_bytes,
                    "elapsed_ms": round((monotonic() - started) * 1000),
                    "files_done": files_done,
                    "files_total": files_total,
                    "final": True,
                }
            )

        # Phase 3: delete obsolete files (bounded-concurrent) and prune empty directories bottom-up.
        removed_dirs: list[str] = []
        if delete:
            delete_parents: set[str] = set()
            for rel in post_delete:
                parts = rel.split("/")
                for depth in range(1, len(parts)):
                    delete_parents.add("/".join(parts[:depth]))
            if delete_parents:
                async def _verify_delete_parent(rel_dir: str) -> None:
                    cur = target_dir
                    for part in rel_dir.split("/"):
                        cur = cur / part
                        try:
                            attrs = await sftp.lstat(str(cur))
                        except MISSING_PATH:
                            return
                        if attrs.type == FILEXFER_TYPE_SYMLINK:
                            raise GhosthandError(
                                "INVALID_ARGUMENT",
                                f"Remote path segment is a symlink, not a directory: {cur}",
                            )
                        if attrs.type != FILEXFER_TYPE_DIRECTORY:
                            raise GhosthandError(
                                "INVALID_ARGUMENT",
                                f"Remote path segment is not a directory: {cur}",
                            )

                await _run_bounded(
                    sorted(delete_parents), effective_concurrency, _verify_delete_parent
                )

            async def _remove_one(rel: str) -> None:
                with suppress(*MISSING_PATH):
                    await sftp.remove(str(target_dir / rel))

            await _run_bounded(post_delete, effective_concurrency, _remove_one)
            rmdir_fn: Any = getattr(sftp, "rmdir", None)
            if rmdir_fn is not None:
                dir_not_empty_exc = getattr(
                    asyncssh, "SFTPDirNotEmpty", asyncssh.SFTPFailure
                )
                for rel_dir in prunable_dirs:
                    try:
                        await rmdir_fn(str(target_dir / rel_dir))
                        removed_dirs.append(rel_dir)
                    except RECONNECT_ERRORS:
                        raise
                    except MISSING_PATH + UNSUPPORTED_ERRORS + (
                        asyncssh.SFTPFailure,
                        dir_not_empty_exc,
                    ):
                        pass
                    except OSError as exc:
                        if exc.errno not in (errno.ENOTEMPTY, errno.EEXIST, errno.ENOENT):
                            raise

        if chown is not None and not used_stream:
            touched: list[str] = []
            seen_touched: set[str] = set()
            for p in (target_str, *created_dirs, *uploaded_abs_paths):
                if p not in seen_touched:
                    seen_touched.add(p)
                    touched.append(p)
            await _run_remote_chown(connection, chown, touched)

    transfer_mode = (
        "none" if files_total == 0 else ("stream" if used_stream else "sftp")
    )
    return {
        **details,
        "path": target_str,
        "local_dir": str(src_root),
        "dry_run": False,
        "delete": delete,
        "created": created,
        "updated": updated,
        "deleted": deleted,
        "deleted_dirs": removed_dirs,
        "unchanged_count": unchanged_count,
        "skipped_symlinks": skipped_symlinks,
        "bytes_transferred": bytes_transferred,
        "files_transferred": files_done,
        "transfer_mode": transfer_mode,
        "duration_ms": round((monotonic() - started) * 1000),
    }
