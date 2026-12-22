"""Project-scoped remote filesystem operations with atomic write and optimistic SHA-256 locking."""

from __future__ import annotations

import asyncio
import codecs
import difflib
import inspect
import io
import os
import posixpath
import re
import shlex
from collections import deque
from collections.abc import AsyncGenerator
from contextlib import aclosing, suppress
from hashlib import sha256
from pathlib import Path, PurePosixPath
from stat import S_IMODE, S_ISGID, S_ISREG, S_ISUID
from time import monotonic
from typing import Annotated, Any, NamedTuple, cast
from uuid import uuid4
from weakref import WeakKeyDictionary

import anyio
import asyncssh
from asyncssh.constants import (
    FILEXFER_TYPE_DIRECTORY,
    FILEXFER_TYPE_REGULAR,
    FILEXFER_TYPE_SYMLINK,
)
from pydantic import ConfigDict, Field, with_config
from typing_extensions import NotRequired, TypedDict

from . import events
from .backend import (
    DirEntry,
    FileAttrs,
    ProjectContext,
    RemoteConnection,
    RemoteFile,
    RemoteFileSystem,
)
from .errors import (
    EXISTS_ERRORS,
    FS_ERRORS,
    MISSING_PATH,
    NOT_A_DIRECTORY,
    PERMISSION_ERRORS,
    RECONNECT_ERRORS,
    UNSUPPORTED_ERRORS,
    GhosthandError,
)
from .settings import MAX_OUTPUT_OVERRIDE_CHARS, resolve_output_limit

_DIRECTORY_ENTRY_TYPES = {
    FILEXFER_TYPE_DIRECTORY: "directory",
    FILEXFER_TYPE_REGULAR: "file",
    FILEXFER_TYPE_SYMLINK: "symlink",
}
MAX_FILE_BYTES = 32 * 1024 * 1024
MAX_TAIL_BYTES = 4 * 1024 * 1024
MAX_TAIL_LINES = 100_000
MAX_TAIL_SCAN_BYTES = 4 * 1024 * 1024
MAX_BATCH_READ_FILES = 20
_BATCH_READ_CONCURRENCY = 4
_SFTP_READ_SIZE = 256 * 1024
_SFTP_PIPELINE_CONCURRENCY = 6
_OWNER_CACHE_LIMIT = 256
_OWNER_CACHE_ATTR = "_ghosthand_owner_cache"
_LS_SCAN_MIN = 2000
_PROGRESS_INTERVAL_SECONDS = 1.5
# Pure POSIX sh remote SHA-256 and owner probes (no single quotes, '!', or newlines so shlex.quote stays shell-agnostic).
# Feed the file via stdin redirection so filenames (which may contain newlines) never enter digest output.
_REMOTE_SHA256_BODY = (
    'if command -v sha256sum >/dev/null 2>&1; then sha256sum < "$1"; '
    'elif command -v shasum >/dev/null 2>&1; then shasum -a 256 < "$1"; '
    'elif command -v python3 >/dev/null 2>&1; then '
    'python3 -c "import hashlib,sys; h=hashlib.sha256(); '
    'fh=open(sys.argv[1], chr(114)+chr(98)); '
    '[h.update(c) for c in iter(lambda: fh.read(262144), bytes())]; '
    'fh.close(); print(h.hexdigest())" "$1"; '
)
_REMOTE_SHA256_SCRIPT = _REMOTE_SHA256_BODY + "else exit 127; fi"


def _build_owner_probe_script(uid_arg: str, gid_arg: str) -> str:
    return (
        f'if [ -n "{uid_arg}" ]; then '
        'u=""; '
        "if command -v getent >/dev/null 2>&1; then "
        f'e=$(getent passwd "{uid_arg}" 2>/dev/null) || e=""; u=${{e%%:*}}; '
        "fi; "
        'if [ -z "$u" ] && [ -r /etc/passwd ] && command -v awk >/dev/null 2>&1; then '
        f'u=$(awk -F: -v id="{uid_arg}" "\\$3 == id {{ print \\$1; exit }}" /etc/passwd 2>/dev/null) || u=""; '
        "fi; "
        'printf "GH_USER=%s\\n" "$u"; '
        "fi; "
        f'if [ -n "{gid_arg}" ]; then '
        'g=""; '
        "if command -v getent >/dev/null 2>&1; then "
        f'e=$(getent group "{gid_arg}" 2>/dev/null) || e=""; g=${{e%%:*}}; '
        "fi; "
        'if [ -z "$g" ] && [ -r /etc/group ] && command -v awk >/dev/null 2>&1; then '
        f'g=$(awk -F: -v id="{gid_arg}" "\\$3 == id {{ print \\$1; exit }}" /etc/group 2>/dev/null) || g=""; '
        "fi; "
        'printf "GH_GROUP=%s\\n" "$g"; '
        "fi"
    )


_REMOTE_OWNER_ONLY_SCRIPT = _build_owner_probe_script("$1", "$2")
_REMOTE_STAT_SHA256_OWNER_SCRIPT = (
    _build_owner_probe_script("$2", "$3") + "; " + _REMOTE_SHA256_BODY + "fi"
)


class _OwnerCache(NamedTuple):
    users: dict[int, str | None]
    groups: dict[int, str | None]


_FALLBACK_OWNER_CACHES: WeakKeyDictionary[Any, _OwnerCache] = WeakKeyDictionary()


def _accepts_max_entries(fn: Any) -> bool:
    try:
        return "max_entries" in inspect.signature(fn).parameters
    except (TypeError, ValueError):
        return False


def relative_path(value: str) -> PurePosixPath:
    # Reject '\' so Windows separators are never treated as literal POSIX filename characters.
    if not value or "\0" in value or "\\" in value:
        raise GhosthandError(
            "INVALID_ARGUMENT",
            "Expected a relative POSIX path within REMOTE_PROJECT_ROOT without '..'",
        )
    path = PurePosixPath(value)
    if path.is_absolute() or ".." in path.parts:
        raise GhosthandError(
            "PATH_OUTSIDE_ROOT",
            "Expected a relative POSIX path within REMOTE_PROJECT_ROOT without '..'",
        )
    return path


async def resolve_path(
    sftp: RemoteFileSystem,
    root: PurePosixPath,
    path: PurePosixPath,
) -> PurePosixPath:
    # Canonicalize on the remote host to block symlink escapes outside REMOTE_PROJECT_ROOT.
    resolved = PurePosixPath(await sftp.realpath(str(root / path)))
    if not resolved.is_relative_to(root) or ".." in resolved.parts:
        raise GhosthandError(
            "PATH_OUTSIDE_ROOT", "Path resolves outside REMOTE_PROJECT_ROOT"
        )
    return resolved


def parse_read_path(
    raw_path: str,
    allowed_roots: tuple[PurePosixPath, ...] = (),
    *,
    restrict: bool | None = None,
) -> PurePosixPath:
    effective_restrict = bool(allowed_roots) if restrict is None else restrict
    restricted_relative_only = effective_restrict and not allowed_roots
    error_msg = (
        "Expected a relative POSIX path within REMOTE_PROJECT_ROOT without '..'"
        if restricted_relative_only
        else "Expected a POSIX path without '..', '\\\\', or NUL"
    )
    if not raw_path or "\0" in raw_path or "\\" in raw_path:
        raise GhosthandError("INVALID_ARGUMENT", error_msg)
    parsed = PurePosixPath(raw_path)
    if ".." in parsed.parts or (parsed.is_absolute() and restricted_relative_only):
        raise GhosthandError("PATH_OUTSIDE_ROOT", error_msg)
    return parsed


def parse_write_path(
    raw_path: str,
    writable_roots: tuple[PurePosixPath, ...] = (),
    *,
    restrict: bool = False,
) -> PurePosixPath:
    return parse_read_path(raw_path, writable_roots, restrict=restrict)


async def _canonicalize_roots(
    sftp: RemoteFileSystem,
    roots: tuple[PurePosixPath, ...],
) -> list[PurePosixPath]:
    canonical_roots: list[PurePosixPath] = []
    for configured in roots:
        # Skip temporarily absent optional directories so remaining allowlisted roots stay usable.
        with suppress(*MISSING_PATH):
            canonical = PurePosixPath(await sftp.realpath(str(configured)))
            if canonical.is_absolute() and ".." not in canonical.parts:
                canonical_roots.append(canonical)
    return canonical_roots


async def resolve_read_path(
    sftp: RemoteFileSystem,
    root: PurePosixPath,
    allowed_roots: tuple[PurePosixPath, ...],
    raw_path: str,
    *,
    restrict: bool | None = None,
) -> tuple[PurePosixPath, bool]:
    """Resolve a project-relative path under root, or an explicit absolute path subject to restriction policy."""
    effective_restrict = bool(allowed_roots) if restrict is None else restrict
    parsed = parse_read_path(raw_path, allowed_roots, restrict=effective_restrict)
    if not parsed.is_absolute():
        return await resolve_path(sftp, root, parsed), False
    resolved = PurePosixPath(await sftp.realpath(str(parsed)))
    if not resolved.is_absolute() or ".." in resolved.parts:
        raise GhosthandError(
            "PATH_OUTSIDE_ROOT",
            "Path resolved to an invalid target",
        )
    if not effective_restrict:
        return resolved, True
    canonical_allowed = await _canonicalize_roots(sftp, allowed_roots)
    if not any(resolved.is_relative_to(allowed) for allowed in canonical_allowed):
        raise GhosthandError(
            "PATH_OUTSIDE_ROOT",
            "Path resolves outside REMOTE_PROJECT_ROOT and allowed roots",
        )
    return resolved, True


async def resolve_cwd_path(
    sftp: RemoteFileSystem,
    root: PurePosixPath,
    writable_roots: tuple[PurePosixPath, ...],
    raw_path: str,
    *,
    restrict: bool,
) -> tuple[PurePosixPath, list[PurePosixPath]]:
    """Resolve a relative cwd under root or an explicit absolute cwd; returns (resolved, canonical_writable_roots)."""
    parsed = parse_write_path(raw_path, writable_roots, restrict=restrict)
    if not parsed.is_absolute():
        return await resolve_path(sftp, root, parsed), []
    resolved = PurePosixPath(await sftp.realpath(str(parsed)))
    if not resolved.is_absolute() or ".." in resolved.parts:
        raise GhosthandError(
            "PATH_OUTSIDE_ROOT",
            "Path resolved to an invalid target",
        )
    if not restrict:
        return resolved, []
    canonical_allowed = await _canonicalize_roots(sftp, writable_roots)
    if not any(resolved.is_relative_to(allowed) for allowed in canonical_allowed):
        raise GhosthandError(
            "PATH_OUTSIDE_ROOT",
            "Path resolves outside REMOTE_PROJECT_ROOT and SSH_WRITABLE_ROOTS",
        )
    return resolved, canonical_allowed


async def _read_file_range(
    file: RemoteFile, start_line: int, end_line: int, limit: int
) -> dict[str, Any]:
    digest = sha256()
    # Carry incomplete UTF-8 and CRLF across reads; strip a single leading UTF-8 BOM once to match _apply_patch.
    decoder = io.IncrementalNewlineDecoder(
        codecs.getincrementaldecoder("utf-8")("strict"), translate=False
    )
    strip_bom = True
    content = io.StringIO()
    truncated = False
    complete_lines = 0
    partial_line = False
    bytes_read = 0
    has_crlf = False
    has_lf = False
    has_cr = False
    shown_end_line: int | None = None
    while True:
        chunk = await file.read(_SFTP_READ_SIZE)
        bytes_read += len(chunk)
        if bytes_read > MAX_FILE_BYTES:
            raise GhosthandError(
                "FILE_TOO_LARGE",
                f"File size ({bytes_read} bytes) exceeds the 32 MiB read limit; use --tail-lines/--tail-bytes or exec with head/tail/sed",
            )
        if b"\x00" in chunk:
            raise GhosthandError(
                "BINARY_FILE", "File appears to be binary (contains NUL byte)"
            )
        digest.update(chunk)
        try:
            text = decoder.decode(chunk, final=not chunk)
        except UnicodeDecodeError:
            raise GhosthandError("NON_UTF8_FILE", "File is not valid UTF-8") from None
        if strip_bom and text:
            text = text.removeprefix("\ufeff")
            strip_bom = False
        for fragment in io.StringIO(text, newline=""):
            current_line = complete_lines + 1
            if start_line <= current_line <= end_line and not truncated:
                remaining = limit - content.tell()
                piece = fragment[:remaining]
                if (
                    len(fragment) > remaining
                    and piece.endswith("\r")
                    and fragment[remaining : remaining + 1] == "\n"
                ):
                    piece = piece[:-1]
                if piece:
                    content.write(piece)
                    shown_end_line = current_line
                truncated = len(fragment) > remaining
            if fragment.endswith("\r\n"):
                has_crlf = True
                partial_line = False
            elif fragment.endswith("\n"):
                has_lf = True
                partial_line = False
            elif fragment.endswith("\r"):
                has_cr = True
                partial_line = False
            else:
                partial_line = True
            if not partial_line:
                complete_lines += 1
        if not chunk:
            break
    if has_crlf and not has_lf and not has_cr:
        eol = "crlf"
    elif has_lf and not has_crlf and not has_cr:
        eol = "lf"
    elif not (has_crlf or has_lf or has_cr):
        eol = "none"
    else:
        eol = "mixed"
    return {
        "content": content.getvalue(),
        "content_truncated": truncated,
        "start_line": start_line,
        "end_line": shown_end_line,
        "total_lines": complete_lines + int(partial_line),
        "eol": eol,
        "sha256": digest.hexdigest(),
    }


class _TailShortReadError(Exception):
    """Internal signal that a remote file shrank or rotated between stat and read."""


async def _read_byte_range(file: RemoteFile, start: int, end: int) -> bytes:
    """Read [start, end) from a remote file in chunks, rejecting binary NUL bytes."""
    pos = start
    parts: list[bytes] = []
    while pos < end:
        chunk = await file.read(min(_SFTP_READ_SIZE, end - pos), offset=pos)
        if not chunk:
            break
        if b"\x00" in chunk:
            raise GhosthandError(
                "BINARY_FILE", "File appears to be binary (contains NUL byte)"
            )
        parts.append(chunk)
        pos += len(chunk)
    return b"".join(parts)


def _skip_utf8_continuations(data: bytes) -> int:
    """Return number of leading UTF-8 continuation bytes (at most 3) to skip after mid-file seek."""
    skip = 0
    while skip < 3 and skip < len(data) and 0x80 <= data[skip] <= 0xBF:
        skip += 1
    return skip


def _count_eol_bytes(chunk: bytes, end: int, next_byte: int | None) -> int:
    """Count LF and standalone CR terminators in chunk[:end], treating CRLF as one terminator."""
    lf_count = chunk.count(b"\n", 0, end)
    cr_total = chunk.count(b"\r", 0, end)
    if cr_total == 0:
        return lf_count
    if end < len(chunk):
        crlf_count = chunk.count(b"\r\n", 0, end + 1)
    else:
        crlf_count = chunk.count(b"\r\n") + int(
            chunk.endswith(b"\r") and next_byte == 0x0A
        )
    return lf_count + (cr_total - crlf_count)


def _rfind_eol_byte(chunk: bytes, end: int, next_byte: int | None) -> int:
    """Find the rightmost LF or standalone CR byte index in chunk[:end]."""
    lf_idx = chunk.rfind(b"\n", 0, end)
    cr_end = end
    while True:
        cr_idx = chunk.rfind(b"\r", lf_idx + 1, cr_end)
        if cr_idx < 0:
            return lf_idx
        following = chunk[cr_idx + 1] if cr_idx + 1 < len(chunk) else next_byte
        if following != 0x0A:
            return cr_idx
        cr_end = cr_idx


def _find_eol_char(text: str) -> int:
    """Find the leftmost LF or standalone CR index in text without splitting CRLF."""
    lf_idx = text.find("\n")
    search_end = lf_idx if lf_idx >= 0 else len(text)
    cr_idx = text.find("\r", 0, search_end)
    if cr_idx < 0:
        return lf_idx
    if cr_idx + 1 < len(text) and text[cr_idx + 1] == "\n":
        return cr_idx + 1
    return cr_idx


def _utf8_char_to_byte_offset(raw: bytes, target_chars: int) -> int:
    """Map a character offset in raw.decode('utf-8', errors='replace') to its exact byte offset in raw."""
    if target_chars <= 0:
        return 0
    decoder = codecs.getincrementaldecoder("utf-8")("replace")
    chars = 0
    pos = 0
    total = len(raw)
    block_size = 1024
    while pos < total:
        block_end = min(total, pos + block_size)
        state = decoder.getstate()
        piece = decoder.decode(raw[pos:block_end], final=(block_end == total))
        if chars + len(piece) < target_chars:
            chars += len(piece)
            pos = block_end
            continue
        decoder.setstate(state)
        for i in range(pos, block_end):
            is_final = i + 1 == total
            emitted = decoder.decode(raw[i : i + 1], final=is_final)
            if not emitted:
                continue
            if chars + len(emitted) >= target_chars:
                if len(emitted) > 1 and chars + 1 == target_chars:
                    return i
                buffered = len(decoder.getstate()[0])
                return i + 1 - buffered
            chars += len(emitted)
        pos = block_end
    return total


async def _read_file_tail(
    file: RemoteFile,
    file_size: int,
    limit: int,
    *,
    tail_lines: int | None,
    tail_bytes: int | None,
) -> dict[str, Any]:
    """Read the tail of a regular file by line count or byte count without reading from byte 0."""
    tail_param_key = "tail_lines" if tail_lines is not None else "tail_bytes"
    tail_param_value = tail_lines if tail_lines is not None else tail_bytes

    if file_size == 0:
        return {
            "mode": "tail",
            "content": "",
            "content_truncated": False,
            "file_size": 0,
            "byte_offset": 0,
            "bytes_read": 0,
            "lines_returned": 0,
            "eol": "none",
            "sha256": None,
            tail_param_key: tail_param_value,
        }

    content_truncated = False
    actual_end = file_size
    if tail_bytes is not None:
        start_offset = max(0, file_size - tail_bytes)
        expected = file_size - start_offset
        raw = await _read_byte_range(file, start_offset, file_size)
        if len(raw) < expected:
            raise _TailShortReadError
        if start_offset > 0:
            skip = _skip_utf8_continuations(raw)
            byte_offset = start_offset + skip
            raw = raw[skip:]
        else:
            byte_offset = 0
    else:
        assert tail_lines is not None
        scan_floor = max(0, file_size - MAX_TAIL_SCAN_BYTES)
        pos = file_size
        needed = tail_lines
        checked_eof_eol = False
        found_boundary = False
        byte_offset = scan_floor
        next_byte: int | None = None
        chunks: list[bytes] = []

        while pos > scan_floor:
            chunk_start = max(scan_floor, pos - _SFTP_READ_SIZE)
            expected = pos - chunk_start
            chunk = await _read_byte_range(file, chunk_start, pos)
            if len(chunk) < expected:
                raise _TailShortReadError

            # Ignore a single trailing EOL ('\r\n', '\n', or '\r') at EOF so "a\nb\n", "a\r\nb\r\n",
            # and "a\rb\r" all count as 2 lines; next_byte tracks cross-chunk CRLF boundaries.
            search_end = len(chunk)
            if not checked_eof_eol:
                checked_eof_eol = True
                if chunk[-1] in (0x0A, 0x0D):
                    search_end = len(chunk) - 1

            eol_count = _count_eol_bytes(chunk, search_end, next_byte)
            if eol_count >= needed:
                idx = search_end
                for _ in range(needed):
                    idx = _rfind_eol_byte(chunk, idx, next_byte)
                chunks.append(chunk[idx + 1 :])
                byte_offset = chunk_start + idx + 1
                found_boundary = True
                break

            needed -= eol_count
            chunks.append(chunk)
            next_byte = chunk[0]
            pos = chunk_start

        raw = b"".join(reversed(chunks))
        if not found_boundary:
            byte_offset = scan_floor
            if scan_floor > 0:
                content_truncated = True
                skip = _skip_utf8_continuations(raw)
                byte_offset += skip
                raw = raw[skip:]

    content = raw.decode("utf-8", errors="replace")
    stripped_bom = False
    if byte_offset == 0 and content.startswith("\ufeff"):
        content = content.removeprefix("\ufeff")
        stripped_bom = True

    if len(content) > limit:
        content_truncated = True
        # Keep the newest (trailing) characters, aligning to the next line boundary
        # (LF or standalone CR, never splitting CRLF) inside the kept window when non-empty.
        cut_start = len(content) - limit
        tail_slice = content[cut_start:]
        prev_char = content[cut_start - 1]
        if prev_char == "\n" or (prev_char == "\r" and tail_slice[0] != "\n"):
            kept_len = limit
        else:
            idx = _find_eol_char(tail_slice)
            if idx >= 0 and idx + 1 < len(tail_slice):
                kept_len = len(tail_slice) - (idx + 1)
            else:
                kept_len = limit
        cut = len(content) - kept_len
        content = content[cut:]
        target_chars = cut + (1 if stripped_bom else 0)
        byte_offset = min(
            actual_end, byte_offset + _utf8_char_to_byte_offset(raw, target_chars)
        )

    lines = list(io.StringIO(content, newline="")) if content else []
    has_crlf = False
    has_lf = False
    has_cr = False
    for fragment in lines:
        if fragment.endswith("\r\n"):
            has_crlf = True
        elif fragment.endswith("\n"):
            has_lf = True
        elif fragment.endswith("\r"):
            has_cr = True
    if has_crlf and not has_lf and not has_cr:
        eol = "crlf"
    elif has_lf and not has_crlf and not has_cr:
        eol = "lf"
    elif not (has_crlf or has_lf or has_cr):
        eol = "none"
    else:
        eol = "mixed"

    return {
        "mode": "tail",
        "content": content,
        "content_truncated": content_truncated,
        "file_size": file_size,
        "byte_offset": byte_offset,
        "bytes_read": max(0, actual_end - byte_offset),
        "lines_returned": len(lines),
        "eol": eol,
        "sha256": None,
        tail_param_key: tail_param_value,
    }


async def _ensure_parent_dir(
    sftp: RemoteFileSystem,
    root: PurePosixPath,
    rel_parent: PurePosixPath,
) -> PurePosixPath:
    """Resolve an existing parent directory within root, or create missing segments safely."""
    try:
        parent = await resolve_path(sftp, root, rel_parent)
        if (await sftp.stat(str(parent))).type != FILEXFER_TYPE_DIRECTORY:
            raise GhosthandError(
                "PATH_NOT_FOUND", "Parent path component is not a directory"
            )
        return parent
    except MISSING_PATH:
        # Walk segment-by-segment with lstat so symlinks are verified against root before creating child dirs.
        current = root
        for part in rel_parent.parts:
            if part in ("", "."):
                continue
            next_path = current / part
            try:
                attrs = await sftp.lstat(str(next_path))
                if attrs.type == FILEXFER_TYPE_SYMLINK:
                    try:
                        target = PurePosixPath(await sftp.realpath(str(next_path)))
                    except MISSING_PATH:
                        raise GhosthandError(
                            "PATH_NOT_FOUND",
                            "Parent path component is not a directory",
                        ) from None
                    if not target.is_relative_to(root) or ".." in target.parts:
                        raise GhosthandError(
                            "PATH_OUTSIDE_ROOT",
                            "Path resolves outside allowed root",
                        )
                    try:
                        target_attrs = await sftp.stat(str(target))
                    except MISSING_PATH:
                        raise GhosthandError(
                            "PATH_NOT_FOUND",
                            "Parent path component is not a directory",
                        ) from None
                    if target_attrs.type != FILEXFER_TYPE_DIRECTORY:
                        raise GhosthandError(
                            "PATH_NOT_FOUND",
                            "Parent path component is not a directory",
                        )
                    current = target
                    continue
                if attrs.type != FILEXFER_TYPE_DIRECTORY:
                    raise GhosthandError(
                        "PATH_NOT_FOUND", "Parent path component is not a directory"
                    )
            except MISSING_PATH:
                try:
                    await sftp.mkdir(str(next_path))
                except EXISTS_ERRORS + (asyncssh.SFTPFailure,):
                    # Treat SFTPFailure alongside FileExistsError as a possible concurrent mkdir race.
                    if (
                        await sftp.lstat(str(next_path))
                    ).type != FILEXFER_TYPE_DIRECTORY:
                        raise
            current = next_path
        return await resolve_path(sftp, root, current.relative_to(root))


async def _ensure_absolute_parent_dir(
    sftp: RemoteFileSystem,
    abs_parent: PurePosixPath,
) -> PurePosixPath:
    """Resolve an existing absolute parent directory, or create missing segments from the longest existing canonical ancestor."""
    try:
        parent = PurePosixPath(await sftp.realpath(str(abs_parent)))
        if not parent.is_absolute() or ".." in parent.parts:
            raise GhosthandError(
                "PATH_OUTSIDE_ROOT", "Path resolved to an invalid target"
            )
        if (await sftp.stat(str(parent))).type != FILEXFER_TYPE_DIRECTORY:
            raise GhosthandError(
                "PATH_NOT_FOUND", "Parent path component is not a directory"
            )
        return parent
    except NOT_A_DIRECTORY:
        raise GhosthandError(
            "PATH_NOT_FOUND", "Parent path component is not a directory"
        ) from None
    except MISSING_PATH:
        pass

    canonical_base: PurePosixPath | None = None
    missing_parts: tuple[str, ...] = ()
    for ancestor in abs_parent.parents:
        try:
            candidate = PurePosixPath(await sftp.realpath(str(ancestor)))
            attrs = await sftp.stat(str(candidate))
        except MISSING_PATH:
            continue
        except NOT_A_DIRECTORY:
            raise GhosthandError(
                "PATH_NOT_FOUND", "Parent path component is not a directory"
            ) from None
        if not candidate.is_absolute() or ".." in candidate.parts:
            raise GhosthandError(
                "PATH_OUTSIDE_ROOT", "Path resolved to an invalid target"
            )
        if attrs.type != FILEXFER_TYPE_DIRECTORY:
            raise GhosthandError(
                "PATH_NOT_FOUND", "Parent path component is not a directory"
            )
        canonical_base = candidate
        missing_parts = abs_parent.relative_to(ancestor).parts
        break

    if canonical_base is None:
        raise GhosthandError("PATH_NOT_FOUND", "Parent directory does not exist")

    current = canonical_base
    for part in missing_parts:
        if part in ("", "."):
            continue
        next_path = current / part
        try:
            attrs = await sftp.lstat(str(next_path))
            if attrs.type != FILEXFER_TYPE_DIRECTORY:
                raise GhosthandError(
                    "PATH_NOT_FOUND", "Parent path component is not a directory"
                )
        except MISSING_PATH:
            try:
                await sftp.mkdir(str(next_path))
            except EXISTS_ERRORS + (asyncssh.SFTPFailure,):
                if (
                    await sftp.lstat(str(next_path))
                ).type != FILEXFER_TYPE_DIRECTORY:
                    raise
        current = next_path

    resolved = PurePosixPath(await sftp.realpath(str(current)))
    if not resolved.is_absolute() or ".." in resolved.parts:
        raise GhosthandError("PATH_OUTSIDE_ROOT", "Path resolved to an invalid target")
    return resolved


async def _match_writable_anchor(
    sftp: RemoteFileSystem,
    abs_parent: PurePosixPath,
    canonical_roots: list[PurePosixPath],
) -> tuple[PurePosixPath, PurePosixPath] | None:
    """Return (canonical_root, rel_parent) for the most specific writable root containing the nearest existing ancestor."""
    for ancestor in abs_parent.parents:
        try:
            anc_real = PurePosixPath(await sftp.realpath(str(ancestor)))
        except MISSING_PATH + NOT_A_DIRECTORY:
            continue
        if not anc_real.is_absolute() or ".." in anc_real.parts:
            return None
        best: tuple[int, PurePosixPath, PurePosixPath] | None = None
        for canonical in canonical_roots:
            if anc_real.is_relative_to(canonical):
                depth = len(canonical.parts)
                rel = anc_real.relative_to(canonical) / abs_parent.relative_to(ancestor)
                if best is None or depth > best[0]:
                    best = (depth, canonical, rel)
        if best is None:
            return None
        try:
            attrs = await sftp.stat(str(anc_real))
        except MISSING_PATH:
            return best[1], best[2]
        if attrs.type != FILEXFER_TYPE_DIRECTORY:
            raise GhosthandError(
                "PATH_NOT_FOUND", "Parent path component is not a directory"
            )
        return best[1], best[2]
    return None


async def _resolve_write_parent(
    sftp: RemoteFileSystem,
    root: PurePosixPath,
    parsed: PurePosixPath,
    writable_roots: tuple[PurePosixPath, ...],
    *,
    restrict: bool,
    create_parents: bool,
) -> PurePosixPath:
    if not parsed.is_absolute():
        if create_parents:
            return await _ensure_parent_dir(sftp, root, parsed.parent)
        return await resolve_path(sftp, root, parsed.parent)

    abs_parent = parsed.parent
    if not restrict:
        if create_parents:
            return await _ensure_absolute_parent_dir(sftp, abs_parent)
        parent = PurePosixPath(await sftp.realpath(str(abs_parent)))
        if not parent.is_absolute() or ".." in parent.parts:
            raise GhosthandError(
                "PATH_OUTSIDE_ROOT", "Path resolved to an invalid target"
            )
        return parent

    canonical_roots = await _canonicalize_roots(sftp, writable_roots)
    if not create_parents:
        try:
            parent = PurePosixPath(await sftp.realpath(str(abs_parent)))
        except MISSING_PATH:
            if await _match_writable_anchor(sftp, abs_parent, canonical_roots) is None:
                raise GhosthandError(
                    "PATH_OUTSIDE_ROOT",
                    "Path resolves outside REMOTE_PROJECT_ROOT and SSH_WRITABLE_ROOTS",
                ) from None
            raise
        if (
            not parent.is_absolute()
            or ".." in parent.parts
            or not any(parent.is_relative_to(c) for c in canonical_roots)
        ):
            raise GhosthandError(
                "PATH_OUTSIDE_ROOT",
                "Path resolves outside REMOTE_PROJECT_ROOT and SSH_WRITABLE_ROOTS",
            )
        return parent

    try:
        parent = PurePosixPath(await sftp.realpath(str(abs_parent)))
        if (
            not parent.is_absolute()
            or ".." in parent.parts
            or not any(parent.is_relative_to(c) for c in canonical_roots)
        ):
            raise GhosthandError(
                "PATH_OUTSIDE_ROOT",
                "Path resolves outside REMOTE_PROJECT_ROOT and SSH_WRITABLE_ROOTS",
            )
        if (await sftp.stat(str(parent))).type != FILEXFER_TYPE_DIRECTORY:
            raise GhosthandError(
                "PATH_NOT_FOUND", "Parent path component is not a directory"
            )
        return parent
    except NOT_A_DIRECTORY:
        if await _match_writable_anchor(sftp, abs_parent, canonical_roots) is None:
            raise GhosthandError(
                "PATH_OUTSIDE_ROOT",
                "Path resolves outside REMOTE_PROJECT_ROOT and SSH_WRITABLE_ROOTS",
            ) from None
        raise GhosthandError(
            "PATH_NOT_FOUND", "Parent path component is not a directory"
        ) from None
    except MISSING_PATH:
        pass

    matched = await _match_writable_anchor(sftp, abs_parent, canonical_roots)
    if matched is None:
        raise GhosthandError(
            "PATH_OUTSIDE_ROOT",
            "Path resolves outside REMOTE_PROJECT_ROOT and SSH_WRITABLE_ROOTS",
        )
    anchor, rel_parent = matched
    return await _ensure_parent_dir(sftp, anchor, rel_parent)


async def list_directory(
    project: ProjectContext,
    details: dict[str, Any],
    rel_path: str,
    max_entries: int,
) -> dict[str, Any]:
    restrict = project.settings.effective_restrict_to_root
    read_roots = project.settings.all_read_roots
    parsed = parse_read_path(rel_path, read_roots, restrict=restrict)
    if not 1 <= max_entries <= 500:
        raise GhosthandError("INVALID_ARGUMENT", "Expected 1 <= max_entries <= 500")

    async def _op(
        _connection: RemoteConnection,
        sftp: RemoteFileSystem,
        root: PurePosixPath,
    ) -> dict[str, Any]:
        details["path"] = str(parsed if parsed.is_absolute() else root / parsed)
        resolved, is_absolute = await resolve_read_path(
            sftp, root, read_roots, rel_path, restrict=restrict
        )
        details["path"] = str(resolved)
        parent = resolved if is_absolute else resolved.relative_to(root)
        scan_cap = max(max_entries, _LS_SCAN_MIN)
        entries: list[dict[str, Any]] = []
        skipped_entries = 0
        scan_truncated = False
        target_bytes = str(resolved).encode("utf-8")
        # AsyncSSH declares an iterator but implements scandir as an async generator.
        if _accepts_max_entries(sftp.scandir):
            scan = cast(
                AsyncGenerator[DirEntry, None],
                cast(Any, sftp.scandir)(target_bytes, max_entries=scan_cap),
            )
        else:
            scan = cast(
                AsyncGenerator[DirEntry, None],
                sftp.scandir(target_bytes),
            )
        # Decode each filename separately so one invalid name doesn't abort the listing.
        try:
            async with aclosing(scan) as listing:
                async for entry in listing:
                    raw_name = cast(
                        bytes, entry.filename
                    )  # A bytes path yields bytes names.
                    if raw_name in (b".", b".."):
                        continue
                    if not raw_name or any(c in raw_name for c in b"/\\\0"):
                        skipped_entries += 1
                        continue
                    try:
                        name = raw_name.decode("utf-8")
                    except UnicodeDecodeError:
                        skipped_entries += 1
                        continue
                    if len(entries) == scan_cap:
                        scan_truncated = True
                        break
                    entries.append(
                        {
                            "path": str(parent / name),
                            "type": _DIRECTORY_ENTRY_TYPES.get(
                                entry.attrs.type, "other"
                            ),
                            "size": entry.attrs.size,
                        }
                    )
                skipped_entries += getattr(listing, "skipped_entries", 0)
        except asyncssh.SFTPFailure:
            # SFTP v3 servers often return generic FX_FAILURE when opendir targets a regular file.
            with suppress(*FS_ERRORS):
                if (await sftp.stat(str(resolved))).type != FILEXFER_TYPE_DIRECTORY:
                    raise GhosthandError(
                        "NOT_A_DIRECTORY", "Path is not a directory"
                    ) from None
            raise
        entries.sort(
            key=lambda e: (
                0 if e["type"] == "directory" else 1,
                e["path"].casefold(),
                e["path"],
            )
        )
        truncated = scan_truncated or len(entries) > max_entries
        return {
            "entries": entries[:max_entries],
            "truncated": truncated,
            "skipped_entries": skipped_entries,
        }

    return {**await project._run_idempotent(_op), **details}


def _get_owner_cache(connection: Any) -> _OwnerCache | None:
    existing = getattr(connection, _OWNER_CACHE_ATTR, None)
    if isinstance(existing, _OwnerCache):
        return existing
    cache = _OwnerCache({}, {})
    try:
        setattr(connection, _OWNER_CACHE_ATTR, cache)
        return cache
    except (AttributeError, TypeError):
        pass
    try:
        return _FALLBACK_OWNER_CACHES.setdefault(connection, cache)
    except TypeError:
        return None


def _cache_put(table: dict[int, str | None], key: int, value: str | None) -> None:
    if key in table:
        del table[key]
    elif len(table) >= _OWNER_CACHE_LIMIT:
        table.pop(next(iter(table)))
    table[key] = value


def _attr_name(attrs: Any, *fields: str) -> str | None:
    for field in fields:
        value = getattr(attrs, field, None)
        if isinstance(value, str) and value:
            return value
    return None


def _valid_ugid(value: Any) -> int | None:
    if isinstance(value, int) and not isinstance(value, bool) and value >= 0:
        return value
    return None


def _command_path_prefix(connection: RemoteConnection) -> str:
    clean_path = getattr(connection, "clean_path", None)
    return (
        f"PATH={shlex.quote(clean_path)} "
        if isinstance(clean_path, str) and clean_path
        else ""
    )


async def _run_probe_command(connection: RemoteConnection, cmd: str) -> str | None:
    run_fn: Any = getattr(connection, "run", None)
    if run_fn is None:
        return None
    try:
        completed = await run_fn(cmd, encoding="utf-8")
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
        return None
    if completed is None or getattr(completed, "exit_status", None) != 0:
        return None
    raw_out = getattr(completed, "stdout", None)
    if isinstance(raw_out, bytes):
        return raw_out.decode("utf-8", errors="replace")
    if isinstance(raw_out, str):
        return raw_out
    return ""


async def _stream_sftp_sha256(sftp: RemoteFileSystem, resolved_path: str) -> str:
    digest = sha256()
    async with sftp.open(resolved_path, "rb") as remote_file:
        while chunk := await remote_file.read(_SFTP_READ_SIZE):
            digest.update(bytes(chunk))
    return digest.hexdigest()


async def _remote_file_sha256(
    connection: RemoteConnection,
    sftp: RemoteFileSystem,
    resolved_path: str,
) -> str:
    """Compute SHA-256 on the remote host via one shell probe, falling back to SFTP streaming."""
    cmd = (
        f"{_command_path_prefix(connection)}/bin/sh -c "
        f"{shlex.quote(_REMOTE_SHA256_SCRIPT)} _ {shlex.quote(resolved_path)}"
    )
    text = await _run_probe_command(connection, cmd)
    if text is not None:
        parts = text.strip().lstrip("\\").split(None, 1)
        if parts and re.fullmatch(r"[0-9a-fA-F]{64}", parts[0]):
            return parts[0].lower()
    return await _stream_sftp_sha256(sftp, resolved_path)


async def _remote_stat_probe(
    connection: RemoteConnection,
    sftp: RemoteFileSystem,
    resolved_path: str,
    *,
    attrs: Any,
    include_sha256: bool,
    uid: int | None,
    gid: int | None,
) -> tuple[str | None, str | None, str | None]:
    """Resolve optional SHA-256 and user/group names in at most one remote command, caching names per connection."""
    cache = _get_owner_cache(connection)
    user_name = _attr_name(attrs, "user", "owner")
    group_name = _attr_name(attrs, "group")

    if cache is not None:
        if uid is not None:
            if user_name is not None:
                _cache_put(cache.users, uid, user_name)
            elif uid in cache.users:
                user_name = cache.users[uid]
        if gid is not None:
            if group_name is not None:
                _cache_put(cache.groups, gid, group_name)
            elif gid in cache.groups:
                group_name = cache.groups[gid]

    need_user = (
        uid is not None
        and user_name is None
        and (cache is None or uid not in cache.users)
    )
    need_group = (
        gid is not None
        and group_name is None
        and (cache is None or gid not in cache.groups)
    )

    if not need_user and not need_group:
        if not include_sha256:
            return None, user_name, group_name
        return (
            await _remote_file_sha256(connection, sftp, resolved_path),
            user_name,
            group_name,
        )

    uid_arg = str(uid) if need_user and uid is not None else ""
    gid_arg = str(gid) if need_group and gid is not None else ""
    prefix = _command_path_prefix(connection)
    if include_sha256:
        cmd = (
            f"{prefix}/bin/sh -c {shlex.quote(_REMOTE_STAT_SHA256_OWNER_SCRIPT)} "
            f"_ {shlex.quote(resolved_path)} {shlex.quote(uid_arg)} {shlex.quote(gid_arg)}"
        )
    else:
        cmd = (
            f"{prefix}/bin/sh -c {shlex.quote(_REMOTE_OWNER_ONLY_SCRIPT)} "
            f"_ {shlex.quote(uid_arg)} {shlex.quote(gid_arg)}"
        )

    text = await _run_probe_command(connection, cmd)
    resolved_sha256: str | None = None
    if text is not None:
        user_seen = 0
        resolved_user: str | None = None
        group_seen = 0
        resolved_group: str | None = None
        marker_after_digest = False
        for raw_line in text.split("\n"):
            line = raw_line.rstrip("\r")
            if line.startswith("GH_USER="):
                if resolved_sha256 is not None:
                    marker_after_digest = True
                    break
                user_seen += 1
                if user_seen == 1:
                    resolved_user = line[len("GH_USER=") :] or None
            elif line.startswith("GH_GROUP="):
                if resolved_sha256 is not None:
                    marker_after_digest = True
                    break
                group_seen += 1
                if group_seen == 1:
                    resolved_group = line[len("GH_GROUP=") :] or None
            elif include_sha256 and resolved_sha256 is None:
                parts = line.strip().lstrip("\\").split(None, 1)
                if parts and re.fullmatch(r"[0-9a-fA-F]{64}", parts[0]):
                    resolved_sha256 = parts[0].lower()

        ambiguous_owners = marker_after_digest or user_seen > 1 or group_seen > 1
        if not ambiguous_owners:
            if need_user and user_seen == 1:
                user_name = resolved_user
                if cache is not None and uid is not None:
                    _cache_put(cache.users, uid, resolved_user)
            if need_group and group_seen == 1:
                group_name = resolved_group
                if cache is not None and gid is not None:
                    _cache_put(cache.groups, gid, resolved_group)

    if include_sha256:
        if resolved_sha256 is None:
            resolved_sha256 = await _stream_sftp_sha256(sftp, resolved_path)
        return resolved_sha256, user_name, group_name
    return None, user_name, group_name


async def _readlink_optional(sftp: RemoteFileSystem, path: str) -> str | None:
    readlink_fn: Any = getattr(sftp, "readlink", None)
    if readlink_fn is None:
        return None
    try:
        raw = await readlink_fn(path)
    except RECONNECT_ERRORS:
        raise
    except UNSUPPORTED_ERRORS + FS_ERRORS:
        return None
    if isinstance(raw, bytes):
        return raw.decode("utf-8", errors="replace")
    return str(raw) if isinstance(raw, str) else None


async def stat_path(
    project: ProjectContext,
    details: dict[str, Any],
    rel_path: str,
    *,
    include_sha256: bool = True,
) -> dict[str, Any]:
    """Inspect remote file/directory/symlink metadata under read path policy without escaping via symlinks."""
    if not isinstance(include_sha256, bool):
        raise GhosthandError("INVALID_ARGUMENT", "include_sha256 must be a boolean")
    restrict = project.settings.effective_restrict_to_root
    read_roots = project.settings.all_read_roots
    parsed = parse_read_path(rel_path, read_roots, restrict=restrict)

    async def _op(
        connection: RemoteConnection,
        sftp: RemoteFileSystem,
        root: PurePosixPath,
    ) -> dict[str, Any]:
        details["path"] = str(parsed if parsed.is_absolute() else root / parsed)
        allowed_roots: list[PurePosixPath] | None
        symlink_target: str | None = None
        target_type: str | None = None

        if parsed in (PurePosixPath("."), PurePosixPath("/")) or not parsed.name:
            resolved, _ = await resolve_read_path(
                sftp, root, read_roots, rel_path, restrict=restrict
            )
            resolved_str = str(resolved)
            details["path"] = resolved_str
            attrs = await sftp.lstat(resolved_str)
        else:
            if not parsed.is_absolute():
                parent = await resolve_path(sftp, root, parsed.parent)
                allowed_roots = [root]
                candidate = parent / parsed.name
            else:
                canonical_allowed = (
                    await _canonicalize_roots(sftp, read_roots) if restrict else None
                )
                parent = PurePosixPath(await sftp.realpath(str(parsed.parent)))
                if not parent.is_absolute() or ".." in parent.parts:
                    raise GhosthandError(
                        "PATH_OUTSIDE_ROOT", "Path resolved to an invalid target"
                    )
                if canonical_allowed is None or any(
                    parent.is_relative_to(allowed) for allowed in canonical_allowed
                ):
                    allowed_roots = canonical_allowed
                    candidate = parent / parsed.name
                else:
                    resolved, _ = await resolve_read_path(
                        sftp, root, read_roots, rel_path, restrict=restrict
                    )
                    allowed_roots = canonical_allowed
                    candidate = resolved

            resolved_str = str(candidate)
            details["path"] = resolved_str
            attrs = await sftp.lstat(resolved_str)

            if attrs.type == FILEXFER_TYPE_SYMLINK:
                try:
                    target_real = PurePosixPath(await sftp.realpath(resolved_str))
                except MISSING_PATH:
                    # Dangling symlink: never stat external paths, and still block escaping targets under restriction.
                    symlink_target = await _readlink_optional(sftp, resolved_str)
                    if allowed_roots is not None and symlink_target is not None:
                        lexical = PurePosixPath(
                            posixpath.normpath(
                                symlink_target
                                if symlink_target.startswith("/")
                                else posixpath.join(str(candidate.parent), symlink_target)
                            )
                        )
                        if not any(
                            lexical.is_relative_to(allowed)
                            for allowed in allowed_roots
                        ):
                            raise GhosthandError(
                                "PATH_OUTSIDE_ROOT",
                                "Symlink resolves outside allowed root",
                            ) from None
                else:
                    valid_target = (
                        target_real.is_absolute() and ".." not in target_real.parts
                    )
                    in_bounds = valid_target and (
                        allowed_roots is None
                        or any(
                            target_real.is_relative_to(allowed)
                            for allowed in allowed_roots
                        )
                    )
                    if not in_bounds:
                        raise GhosthandError(
                            "PATH_OUTSIDE_ROOT",
                            "Symlink resolves outside allowed root",
                        )
                    symlink_target = await _readlink_optional(sftp, resolved_str)
                    try:
                        target_attrs = await sftp.stat(str(target_real))
                    except RECONNECT_ERRORS:
                        raise
                    except FS_ERRORS:
                        target_attrs = None
                    if target_attrs is not None:
                        target_type = _DIRECTORY_ENTRY_TYPES.get(
                            target_attrs.type, "other"
                        )
            else:
                resolved = PurePosixPath(await sftp.realpath(resolved_str))
                valid_resolved = resolved.is_absolute() and ".." not in resolved.parts
                if not valid_resolved or (
                    allowed_roots is not None
                    and not any(
                        resolved.is_relative_to(allowed) for allowed in allowed_roots
                    )
                ):
                    raise GhosthandError(
                        "PATH_OUTSIDE_ROOT",
                        "Path resolves outside allowed root",
                    )
                resolved_str = str(resolved)
                details["path"] = resolved_str

        entry_type = _DIRECTORY_ENTRY_TYPES.get(attrs.type, "other")
        perms = S_IMODE(attrs.permissions) if attrs.permissions is not None else None
        mode_str = f"{perms:04o}" if perms is not None else None
        raw_uid = getattr(attrs, "uid", None)
        raw_gid = getattr(attrs, "gid", None)
        file_sha256, user_name, group_name = await _remote_stat_probe(
            connection,
            sftp,
            resolved_str,
            attrs=attrs,
            include_sha256=(entry_type == "file" and include_sha256),
            uid=_valid_ugid(raw_uid),
            gid=_valid_ugid(raw_gid),
        )
        result: dict[str, Any] = {
            "type": entry_type,
            "size": attrs.size,
            "permissions": perms,
            "mode": mode_str,
            "uid": raw_uid,
            "gid": raw_gid,
            "user": user_name,
            "group": group_name,
            "mtime": getattr(attrs, "mtime", None),
            "sha256": file_sha256,
        }
        if entry_type == "symlink":
            result["symlink_target"] = symlink_target
            result["target_type"] = target_type
        return result

    return {**await project._run_idempotent(_op), **details}


async def read_file(
    project: ProjectContext,
    details: dict[str, Any],
    rel_path: str,
    start_line: int = 1,
    end_line: int | None = None,
    *,
    tail_lines: int | None = None,
    tail_bytes: int | None = None,
    max_chars: int | None = None,
) -> dict[str, Any]:
    restrict = project.settings.effective_restrict_to_root
    read_roots = project.settings.all_read_roots
    parsed = parse_read_path(rel_path, read_roots, restrict=restrict)
    limit, clamped_from = resolve_output_limit(
        project.settings.output_limit,
        max_chars,
        min_value=100,
        param_name="max_chars",
    )
    tail_mode = tail_lines is not None or tail_bytes is not None
    if tail_lines is not None and tail_bytes is not None:
        raise GhosthandError(
            "INVALID_ARGUMENT", "tail_lines and tail_bytes are mutually exclusive"
        )
    resolved_end_line = 0
    if tail_mode:
        if isinstance(start_line, bool) or start_line != 1 or end_line is not None:
            raise GhosthandError(
                "INVALID_ARGUMENT",
                "tail_lines and tail_bytes cannot be combined with start_line or end_line",
            )
        if tail_lines is not None and (
            isinstance(tail_lines, bool)
            or not isinstance(tail_lines, int)
            or not 1 <= tail_lines <= MAX_TAIL_LINES
        ):
            raise GhosthandError(
                "INVALID_ARGUMENT",
                f"Expected 1 <= tail_lines <= {MAX_TAIL_LINES}",
            )
        if tail_bytes is not None and (
            isinstance(tail_bytes, bool)
            or not isinstance(tail_bytes, int)
            or not 1 <= tail_bytes <= MAX_TAIL_BYTES
        ):
            raise GhosthandError(
                "INVALID_ARGUMENT",
                f"Expected 1 <= tail_bytes <= {MAX_TAIL_BYTES}",
            )
    else:
        resolved_end_line = start_line + 199 if end_line is None else end_line
        if start_line < 1 or resolved_end_line < start_line:
            raise GhosthandError(
                "INVALID_ARGUMENT", "Expected 1 <= start_line <= end_line"
            )

    async def _op(
        _connection: RemoteConnection,
        sftp: RemoteFileSystem,
        root: PurePosixPath,
    ) -> dict[str, Any]:
        details["path"] = str(parsed if parsed.is_absolute() else root / parsed)
        resolved_path, _ = await resolve_read_path(
            sftp, root, read_roots, rel_path, restrict=restrict
        )
        resolved = str(resolved_path)
        details["path"] = resolved
        attrs = await sftp.stat(resolved)
        if attrs.type == FILEXFER_TYPE_DIRECTORY:
            raise GhosthandError(
                "IS_A_DIRECTORY", "Path is a directory, not a regular file (use ls)"
            )
        if attrs.type != FILEXFER_TYPE_REGULAR:
            raise GhosthandError("PATH_NOT_FOUND", "Path must be a regular file")
        if tail_mode:
            for attempt in range(2):
                if attempt > 0:
                    attrs = await sftp.stat(resolved)
                    if attrs.type == FILEXFER_TYPE_DIRECTORY:
                        raise GhosthandError(
                            "IS_A_DIRECTORY",
                            "Path is a directory, not a regular file (use ls)",
                        )
                    if attrs.type != FILEXFER_TYPE_REGULAR:
                        raise GhosthandError(
                            "PATH_NOT_FOUND", "Path must be a regular file"
                        )
                file_size = attrs.size
                if file_size is None:
                    raise GhosthandError(
                        "IO_ERROR", "Unable to determine remote file size"
                    )
                try:
                    async with sftp.open(resolved, "rb") as file:
                        return await _read_file_tail(
                            file,
                            file_size,
                            limit,
                            tail_lines=tail_lines,
                            tail_bytes=tail_bytes,
                        )
                except _TailShortReadError:
                    if attempt == 1:
                        raise GhosthandError(
                            "IO_ERROR",
                            "Remote file changed size during tail read",
                        ) from None
            raise RuntimeError("Unreachable")
        if attrs.size is not None and attrs.size > MAX_FILE_BYTES:
            raise GhosthandError(
                "FILE_TOO_LARGE",
                f"File size ({attrs.size} bytes) exceeds the 32 MiB read limit; use --tail-lines/--tail-bytes or exec with head/tail/sed",
            )
        async with sftp.open(resolved, "rb") as file:
            return await _read_file_range(file, start_line, resolved_end_line, limit)

    hard_cap = max(project.settings.output_limit, MAX_OUTPUT_OVERRIDE_CHARS)
    payload: dict[str, Any] = {
        **await project._run_idempotent(_op),
        "max_chars": limit,
        **details,
    }
    if hard_cap > MAX_OUTPUT_OVERRIDE_CHARS:
        payload["max_chars_cap"] = hard_cap
    if clamped_from is not None:
        payload["max_chars_clamped_from"] = clamped_from
    return payload


@with_config(ConfigDict(extra="forbid"))
class ReadFileSpec(TypedDict):
    path: str
    start_line: NotRequired[Annotated[int, Field(strict=True, ge=1)]]
    end_line: NotRequired[Annotated[int, Field(strict=True, ge=1)] | None]


class _NormalizedReadSpec(NamedTuple):
    raw_path: str
    parsed: PurePosixPath
    start_line: int
    end_line: int


_READ_SPEC_KEYS = frozenset({"path", "start_line", "end_line"})


def _align_batch_slice(
    content: str,
    budget: int,
    *,
    allow_partial_first_line: bool,
) -> str:
    """Slice content to fit within budget on a complete line boundary.

    Drops an incomplete trailing line (including a split CRLF pair) unless the
    first line alone exceeds budget: when allow_partial_first_line is True,
    falls back to character slicing so the batch still makes forward progress;
    otherwise returns "" so subsequent files are cleanly skipped.
    """
    raw = content[:budget]
    if not raw:
        return ""
    split_crlf = (
        len(content) > budget
        and raw.endswith("\r")
        and content[budget : budget + 1] == "\n"
    )
    if raw.endswith(("\n", "\r")) and not split_crlf:
        return raw
    lines = list(io.StringIO(raw, newline=""))
    if len(lines) > 1:
        return "".join(lines[:-1])
    if allow_partial_first_line:
        return raw[:-1] if split_crlf and len(raw) > 1 else raw
    return ""


async def read_files(
    project: ProjectContext,
    details: dict[str, Any],
    items: list[ReadFileSpec],
    max_chars: int | None = None,
) -> dict[str, Any]:
    """Read multiple UTF-8 files with bounded concurrency, per-file error isolation, and a shared character budget."""
    if not isinstance(items, list) or not 1 <= len(items) <= MAX_BATCH_READ_FILES:
        raise GhosthandError(
            "INVALID_ARGUMENT",
            f"Expected between 1 and {MAX_BATCH_READ_FILES} files to read",
            fields=["files"],
        )
    total_budget, clamped_from = resolve_output_limit(
        project.settings.output_limit,
        max_chars,
        min_value=100,
        param_name="max_chars",
    )

    restrict = project.settings.effective_restrict_to_root
    read_roots = project.settings.all_read_roots
    normalized: list[_NormalizedReadSpec] = []
    for item in items:
        if (
            not isinstance(item, dict)
            or not (set(item) <= _READ_SPEC_KEYS)
            or "path" not in item
        ):
            raise GhosthandError(
                "INVALID_ARGUMENT",
                'Each file entry must be {"path": str, "start_line"?: int >= 1, "end_line"?: int >= 1 | null}',
                fields=["files"],
            )
        raw_path = item["path"]
        if not isinstance(raw_path, str):
            raise GhosthandError(
                "INVALID_ARGUMENT",
                "Each file entry path must be a string",
                fields=["files"],
            )
        details["path"] = raw_path
        parsed = parse_read_path(raw_path, read_roots, restrict=restrict)
        start_line_val: Any = item.get("start_line", 1)
        if (
            isinstance(start_line_val, bool)
            or not isinstance(start_line_val, int)
            or start_line_val < 1
        ):
            raise GhosthandError(
                "INVALID_ARGUMENT",
                "Expected 1 <= start_line <= end_line",
                fields=["files"],
            )
        end_line_val: Any = item.get("end_line")
        if end_line_val is None:
            resolved_end_line = start_line_val + 199
        elif isinstance(end_line_val, bool) or not isinstance(end_line_val, int):
            raise GhosthandError(
                "INVALID_ARGUMENT",
                "Expected 1 <= start_line <= end_line",
                fields=["files"],
            )
        else:
            resolved_end_line = end_line_val
        if resolved_end_line < start_line_val:
            raise GhosthandError(
                "INVALID_ARGUMENT",
                "Expected 1 <= start_line <= end_line",
                fields=["files"],
            )
        normalized.append(
            _NormalizedReadSpec(raw_path, parsed, start_line_val, resolved_end_line)
        )
    details["path"] = normalized[0].raw_path

    async def _read_one(
        sftp: RemoteFileSystem,
        root: PurePosixPath,
        spec: _NormalizedReadSpec,
    ) -> dict[str, Any]:
        current_path = str(spec.parsed if spec.parsed.is_absolute() else root / spec.parsed)
        try:
            resolved_path, _ = await resolve_read_path(
                sftp, root, read_roots, spec.raw_path, restrict=restrict
            )
            current_path = str(resolved_path)
            attrs = await sftp.stat(current_path)
            if attrs.type == FILEXFER_TYPE_DIRECTORY:
                raise GhosthandError(
                    "IS_A_DIRECTORY",
                    "Path is a directory, not a regular file (use ls)",
                )
            if attrs.type != FILEXFER_TYPE_REGULAR:
                raise GhosthandError("PATH_NOT_FOUND", "Path must be a regular file")
            if attrs.size is not None and attrs.size > MAX_FILE_BYTES:
                raise GhosthandError(
                    "FILE_TOO_LARGE",
                    f"File size ({attrs.size} bytes) exceeds the 32 MiB read limit; use --tail-lines/--tail-bytes or exec with head/tail/sed",
                )
            async with sftp.open(current_path, "rb") as file:
                # Read one lookahead char past total_budget so split CRLF boundaries at total_budget are detectable.
                data = await _read_file_range(
                    file, spec.start_line, spec.end_line, total_budget + 1
                )
            return {
                "ok": True,
                "path": current_path,
                "requested_path": spec.raw_path,
                **data,
            }
        except RECONNECT_ERRORS + (asyncssh.ChannelOpenError, asyncio.TimeoutError):
            raise
        except GhosthandError as exc:
            return {
                "ok": False,
                "path": current_path,
                "requested_path": spec.raw_path,
                "error_code": exc.error_code,
                "message": str(exc),
            }
        except MISSING_PATH:
            return {
                "ok": False,
                "path": current_path,
                "requested_path": spec.raw_path,
                "error_code": "PATH_NOT_FOUND",
                "message": "File or directory does not exist",
            }
        except NOT_A_DIRECTORY:
            return {
                "ok": False,
                "path": current_path,
                "requested_path": spec.raw_path,
                "error_code": "NOT_A_DIRECTORY",
                "message": "Path is not a directory",
            }
        except PERMISSION_ERRORS:
            return {
                "ok": False,
                "path": current_path,
                "requested_path": spec.raw_path,
                "error_code": "PERMISSION_DENIED",
                "message": "Remote file access denied",
            }
        except FS_ERRORS:
            return {
                "ok": False,
                "path": current_path,
                "requested_path": spec.raw_path,
                "error_code": "IO_ERROR",
                "message": "Remote file operation failed",
            }

    async def _op(
        _connection: RemoteConnection,
        sftp: RemoteFileSystem,
        root: PurePosixPath,
    ) -> dict[str, Any]:
        sem = asyncio.Semaphore(_BATCH_READ_CONCURRENCY)

        async def _bounded(spec: _NormalizedReadSpec) -> dict[str, Any]:
            async with sem:
                return await _read_one(sftp, root, spec)

        tasks = [asyncio.create_task(_bounded(spec)) for spec in normalized]
        try:
            raw_results = await asyncio.gather(*tasks)
        except BaseException:
            for task in tasks:
                if not task.done():
                    task.cancel()
            await asyncio.gather(*tasks, return_exceptions=True)
            raise

        # Apply the shared character budget deterministically in input order while preserving metadata/sha256.
        remaining_budget = total_budget
        used_chars = 0
        results: list[dict[str, Any]] = []
        for entry in raw_results:
            if not entry["ok"]:
                results.append(entry)
                continue
            content: str = entry["content"]
            content_truncated = bool(entry["content_truncated"])
            start_line: int = entry["start_line"]
            end_line: int | None = entry["end_line"]
            budget_exhausted = False
            if content:
                if remaining_budget <= 0:
                    content = ""
                    content_truncated = True
                    budget_exhausted = True
                    end_line = None
                elif len(content) > remaining_budget or content_truncated:
                    kept = _align_batch_slice(
                        content,
                        remaining_budget,
                        allow_partial_first_line=(used_chars == 0),
                    )
                    content = kept
                    used_chars += len(kept)
                    remaining_budget = 0
                    content_truncated = True
                    budget_exhausted = True
                    if kept:
                        kept_lines = sum(1 for _ in io.StringIO(kept, newline=""))
                        end_line = start_line + kept_lines - 1
                    else:
                        end_line = None
                else:
                    used_chars += len(content)
                    remaining_budget -= len(content)
            item_out: dict[str, Any] = {
                "ok": True,
                "path": entry["path"],
                "requested_path": entry["requested_path"],
                "content": content,
                "content_truncated": content_truncated,
                "start_line": start_line,
                "end_line": end_line,
                "total_lines": entry["total_lines"],
                "eol": entry["eol"],
                "sha256": entry["sha256"],
            }
            if budget_exhausted:
                item_out["budget_exhausted"] = True
            results.append(item_out)

        if results:
            details["path"] = results[0]["path"]
        hard_cap = max(project.settings.output_limit, MAX_OUTPUT_OVERRIDE_CHARS)
        payload: dict[str, Any] = {
            "files": results,
            "total_files": len(results),
            "succeeded": sum(1 for r in results if r["ok"]),
            "failed": sum(1 for r in results if not r["ok"]),
            "total_chars": used_chars,
            "max_chars": total_budget,
            "truncated": any(r.get("content_truncated") for r in results if r["ok"]),
        }
        if hard_cap > MAX_OUTPUT_OVERRIDE_CHARS:
            payload["max_chars_cap"] = hard_cap
        if clamped_from is not None:
            payload["max_chars_clamped_from"] = clamped_from
        return payload

    return {**await project._run_idempotent(_op), **details}


@with_config(ConfigDict(extra="forbid"))
class TextEdit(TypedDict):
    old_text: Annotated[str, Field(min_length=1)]
    new_text: str


def _apply_patch(
    original: bytearray, edits: list[TextEdit], path: PurePosixPath, limit: int
) -> tuple[bytes, dict[str, Any]]:
    if b"\x00" in original:
        raise GhosthandError(
            "BINARY_FILE", "Destination appears to be binary (contains NUL byte)"
        )
    # Strip any UTF-8 BOM during matching, then re-emit BOM only if the original file had one.
    try:
        before = original.decode("utf-8-sig")
    except UnicodeDecodeError:
        raise GhosthandError(
            "NON_UTF8_FILE", "Destination is not valid UTF-8"
        ) from None

    after = before
    for index, edit in enumerate(edits, 1):
        old = edit["old_text"]
        start = after.find(old)
        # Reject missing or ambiguous matches so sequential edits cannot patch the wrong occurrence.
        if start < 0:
            if after.replace("\r\n", "\n").find(old.replace("\r\n", "\n")) >= 0:
                raise GhosthandError(
                    "PATCH_MATCH_FAILED",
                    f"Edit {index} matched 0 times (expected 1; line-ending mismatch between file and old_text)",
                    edit_index=index,
                    match_count=0,
                    eol_mismatch=True,
                )
            raise GhosthandError(
                "PATCH_MATCH_FAILED",
                f"Edit {index} matched 0 times (expected 1)",
                edit_index=index,
                match_count=0,
            )
        if after.find(old, start + 1) >= 0:
            count = 1
            pos = start + 1
            while (pos := after.find(old, pos)) >= 0:
                count += 1
                pos += 1
            raise GhosthandError(
                "PATCH_MATCH_FAILED",
                f"Edit {index} matched {count} times (expected 1)",
                edit_index=index,
                match_count=count,
            )
        after = after[:start] + edit["new_text"] + after[start + len(old) :]

    encoding = "utf-8-sig" if original.startswith(codecs.BOM_UTF8) else "utf-8"
    try:
        data = after.encode(encoding)
    except UnicodeEncodeError:
        raise GhosthandError(
            "INVALID_ARGUMENT", "Replacement must be valid UTF-8"
        ) from None
    diff_label = str(path).lstrip("/")
    lines = difflib.unified_diff(
        list(io.StringIO(before, newline="")),
        list(io.StringIO(after, newline="")),
        fromfile=f"a/{diff_label}",
        tofile=f"b/{diff_label}",
        n=0,
    )
    preview = io.StringIO()
    truncated = False
    for line in lines:
        if not line.endswith(("\r", "\n")):
            line += "\n\\ No newline at end of file\n"
        remaining = limit - preview.tell()
        preview.write(line[:remaining])
        if len(line) > remaining:
            truncated = True
            break
    return data, {"diff": preview.getvalue(), "diff_truncated": truncated}


async def update_file(
    project: ProjectContext,
    details: dict[str, Any],
    rel_path: str,
    content: bytes | list[TextEdit],
    expected_sha256: str | None,
    create_only: bool,
) -> dict[str, Any]:
    restrict = project.settings.effective_restrict_to_root
    writable_roots = project.settings.writable_roots
    path = parse_write_path(rel_path, writable_roots, restrict=restrict)
    if path in (PurePosixPath("."), PurePosixPath("/")) or not path.name:
        raise GhosthandError("INVALID_ARGUMENT", "rel_path must name a file")
    if create_only and expected_sha256 is not None:
        raise GhosthandError(
            "INVALID_ARGUMENT",
            "create_only and expected_sha256 are mutually exclusive",
        )
    if isinstance(content, list) and expected_sha256 is None:
        raise GhosthandError("INVALID_ARGUMENT", "Patching requires expected_sha256")
    if expected_sha256 is not None and not re.fullmatch(
        r"[0-9a-fA-F]{64}", expected_sha256
    ):
        raise GhosthandError(
            "INVALID_ARGUMENT",
            "expected_sha256 must be a 64-digit hexadecimal hash",
        )
    if isinstance(content, list) and (
        not content or any(not edit["old_text"] for edit in content)
    ):
        raise GhosthandError(
            "INVALID_ARGUMENT", "Expected non-empty edits and old_text"
        )
    preview = {}

    # Serialize in-process writes; external writers are caught by expected_sha256 or create_only.
    async with project._write_lock, project._session() as (_, sftp, root):
        details["path"] = str(path if path.is_absolute() else root / path)
        if isinstance(content, bytes) and expected_sha256 is None:
            parent = await _resolve_write_parent(
                sftp,
                root,
                path,
                writable_roots,
                restrict=restrict,
                create_parents=True,
            )
        elif isinstance(content, bytes):
            # Optimistic-locked writes target an existing file; never create parent directories on a missing path.
            try:
                parent = await _resolve_write_parent(
                    sftp,
                    root,
                    path,
                    writable_roots,
                    restrict=restrict,
                    create_parents=False,
                )
            except MISSING_PATH:
                raise GhosthandError(
                    "SHA256_CONFLICT",
                    "SHA-256 conflict: destination has changed or is missing",
                    current_sha256=None,
                ) from None
        else:
            parent = await _resolve_write_parent(
                sftp,
                root,
                path,
                writable_roots,
                restrict=restrict,
                create_parents=False,
            )
        destination = str(parent / path.name)
        details["path"] = destination
        existing = None
        with suppress(*MISSING_PATH):
            existing = await sftp.lstat(destination)

        if create_only and existing is not None:
            raise GhosthandError("TARGET_EXISTS", "Destination already exists")
        if existing is not None and existing.type != FILEXFER_TYPE_REGULAR:
            raise GhosthandError(
                "INVALID_ARGUMENT",
                "Existing destination must be a regular file",
            )
        original = bytearray()
        if expected_sha256 is not None:
            current_sha256 = None
            if existing is not None:
                if (
                    isinstance(content, list)
                    and existing.size is not None
                    and existing.size > MAX_FILE_BYTES
                ):
                    raise GhosthandError(
                        "FILE_TOO_LARGE",
                        f"File size ({existing.size} bytes) exceeds the 32 MiB patch limit",
                    )
                digest = sha256()
                async with sftp.open(destination, "rb") as file:
                    while chunk := await file.read(_SFTP_READ_SIZE):
                        digest.update(chunk)
                        if isinstance(content, list):
                            if len(original) + len(chunk) > MAX_FILE_BYTES:
                                raise GhosthandError(
                                    "FILE_TOO_LARGE",
                                    f"File size ({len(original) + len(chunk)} bytes) exceeds the 32 MiB patch limit",
                                )
                            original.extend(chunk)
                current_sha256 = digest.hexdigest()
            if current_sha256 != expected_sha256.lower():
                raise GhosthandError(
                    "SHA256_CONFLICT",
                    "SHA-256 conflict: destination has changed or is missing",
                    current_sha256=current_sha256,
                )

        if isinstance(content, list):
            data, preview = _apply_patch(
                original, content, path, project.settings.output_limit
            )
        else:
            data = content

        # Stage into a 0o600 sibling temp file so the final link/rename stays atomic on one filesystem.
        temporary = str(parent / f".ssh-mcp-{uuid4().hex}.tmp")
        created = False
        try:
            async with sftp.open(
                temporary, "xb", attrs=asyncssh.SFTPAttrs(permissions=0o600)
            ) as file:
                created = True
                if await file.write(data) != len(data):
                    raise GhosthandError("IO_ERROR", "Incomplete SFTP write")
                await _apply_staged_metadata(sftp, file, temporary, existing)
            atomic_method = await _commit_staged_file(
                sftp,
                temporary,
                destination,
                existing=existing,
                create_only=create_only,
            )
            # Hardlink leaves the temp path behind; rename and posix_rename already moved it away.
            created = atomic_method == "hardlink"
        finally:
            if created:
                # Shield temp cleanup so task cancellation after staging does not orphan remote .tmp files.
                with anyio.move_on_after(3, shield=True), suppress(*FS_ERRORS):
                    await sftp.remove(temporary)

    return {
        "bytes_written": len(data),
        "sha256": sha256(data).hexdigest(),
        "atomic_method": atomic_method,
        **preview,
        **details,
    }


async def _apply_staged_metadata(
    sftp: RemoteFileSystem,
    file: RemoteFile,
    temporary: str,
    existing: FileAttrs | None,
    *,
    default_mode: int | None = 0o644,
    mode: int | None = None,
) -> None:
    if existing is None:
        target_mode = mode if mode is not None else default_mode
        if target_mode is None:
            return
        file_chmod = getattr(file, "chmod", None)
        with suppress(*UNSUPPORTED_ERRORS):
            if file_chmod is not None:
                await file_chmod(target_mode & 0o7777)
            else:
                await sftp.chmod(temporary, target_mode & 0o7777)
        return
    # Preserve ownership before chmod on the open handle (FSETSTAT / fchown+fchmod) because Linux chown clears setid bits.
    uid = getattr(existing, "uid", None)
    gid = getattr(existing, "gid", None)
    needs_chown = uid is not None or gid is not None
    chown_ok = not needs_chown
    if needs_chown:
        file_chown = getattr(file, "chown", None)
        sftp_chown = getattr(sftp, "chown", None)
        if file_chown is not None or sftp_chown is not None:
            try:
                if file_chown is not None:
                    await file_chown(uid, gid)
                else:
                    assert sftp_chown is not None
                    await sftp_chown(temporary, uid, gid)
                chown_ok = True
            except UNSUPPORTED_ERRORS + PERMISSION_ERRORS + (asyncssh.SFTPFailure,):
                pass
    target_mode: int | None = None
    if mode is not None:
        target_mode = mode & 0o7777
    elif existing.permissions is not None:
        target_mode = S_IMODE(existing.permissions)
    if target_mode is not None:
        if not chown_ok:
            # Strip setuid/setgid bits whenever ownership could not be preserved so elevated bits are never applied under the wrong owner.
            target_mode &= ~(S_ISUID | S_ISGID)
        # Preserve or apply file mode where supported; DrvFs and restricted SFTP servers may refuse chmod.
        file_chmod = getattr(file, "chmod", None)
        with suppress(*UNSUPPORTED_ERRORS):
            if file_chmod is not None:
                await file_chmod(target_mode)
            else:
                await sftp.chmod(temporary, target_mode)


async def _commit_staged_file(
    sftp: RemoteFileSystem,
    temporary: str,
    destination: str,
    *,
    existing: FileAttrs | None,
    create_only: bool,
) -> str:
    try:
        # Atomic commit ladder: create_only prefers hardlink (atomic no-clobber) then SFTP v3 rename; overwrites use posix_rename.
        if create_only:
            try:
                await sftp.link(temporary, destination)
                return "hardlink"
            except UNSUPPORTED_ERRORS:
                await sftp.rename(temporary, destination)
                return "rename"
        if existing is None:
            # New-file writes also use non-overwriting rename so an external concurrent create is not silently clobbered.
            await sftp.rename(temporary, destination)
            return "rename"
        await sftp.posix_rename(temporary, destination)
        return "posix_rename"
    except EXISTS_ERRORS as exc:
        if existing is not None:
            raise
        raise GhosthandError("TARGET_EXISTS", "Destination already exists") from exc
    except asyncssh.SFTPFailure as exc:
        # Some SFTP servers return generic FX_FAILURE instead of FX_FILE_ALREADY_EXISTS when rename/link collides.
        if existing is None:
            with suppress(*MISSING_PATH):
                await sftp.lstat(destination)
                raise GhosthandError(
                    "TARGET_EXISTS", "Destination already exists"
                ) from exc
        raise
    except UNSUPPORTED_ERRORS as exc:
        raise GhosthandError(
            "ATOMIC_UNSUPPORTED",
            "Server does not support the required atomic write operation",
        ) from exc


def _supports_offset_pipeline(remote_file: Any) -> bool:
    return isinstance(remote_file, asyncssh.SFTPClientFile) or bool(
        getattr(remote_file, "_supports_offset_pipeline", False)
    )


def _write_all_fd(fd: int, data: bytes) -> None:
    view = memoryview(data)
    written = 0
    while written < len(view):
        step = os.write(fd, view[written:])
        if step <= 0:
            raise OSError("Incomplete local file write")
        written += step


async def download_file(
    project: ProjectContext,
    details: dict[str, Any],
    rel_path: str,
    local_path: str,
    *,
    force: bool = False,
) -> dict[str, Any]:
    restrict = project.settings.effective_restrict_to_root
    read_roots = project.settings.all_read_roots
    path = parse_read_path(rel_path, read_roots, restrict=restrict)
    if path == PurePosixPath(".") or not path.name:
        raise GhosthandError("INVALID_ARGUMENT", "rel_path must name a file")
    details["path"] = str(path if path.is_absolute() else project.settings.root / path)
    if not local_path or "\0" in local_path or not Path(local_path).is_absolute():
        raise GhosthandError(
            "INVALID_ARGUMENT", "local_path must be an absolute local path"
        )

    dest = Path(local_path)
    if dest.is_symlink():
        raise GhosthandError(
            "INVALID_ARGUMENT", "Local destination must not be a symlink"
        )
    if dest.exists() and dest.is_dir():
        remote_name = path.name
        if (
            remote_name in (".", "..")
            or "\\" in remote_name
            or (os.name == "nt" and ":" in remote_name)
        ):
            raise GhosthandError(
                "INVALID_ARGUMENT",
                f"Remote filename {remote_name!r} is not safe as an automatic local destination name; "
                "specify an explicit local file path",
            )
        candidate = dest / remote_name
        if candidate.parent != dest:
            raise GhosthandError(
                "INVALID_ARGUMENT",
                f"Remote filename {remote_name!r} is not safe as an automatic local destination name; "
                "specify an explicit local file path",
            )
        dest = candidate
    if dest.is_symlink():
        raise GhosthandError(
            "INVALID_ARGUMENT", "Local destination must not be a symlink"
        )
    if dest.exists():
        if not dest.is_file():
            raise GhosthandError(
                "INVALID_ARGUMENT", "Local destination must be a regular file"
            )
        if not force:
            raise GhosthandError(
                "TARGET_EXISTS",
                f"Local destination already exists: {dest} (pass --force to overwrite)",
            )
    for ancestor in dest.parents:
        if ancestor.exists() or ancestor.is_symlink():
            if not ancestor.is_dir():
                raise GhosthandError(
                    "INVALID_ARGUMENT",
                    f"Local destination parent is not a directory: {ancestor}",
                )
            break

    binary_flag = getattr(os, "O_BINARY", 0)

    async def _op(
        _connection: RemoteConnection,
        sftp: RemoteFileSystem,
        root: PurePosixPath,
    ) -> dict[str, Any]:
        details["path"] = str(path if path.is_absolute() else root / path)
        resolved_path, _ = await resolve_read_path(
            sftp, root, read_roots, rel_path, restrict=restrict
        )
        resolved = str(resolved_path)
        details["path"] = resolved
        attrs = await sftp.stat(resolved)
        if attrs.type == FILEXFER_TYPE_DIRECTORY:
            raise GhosthandError(
                "IS_A_DIRECTORY", "Path is a directory, not a regular file"
            )
        if attrs.type != FILEXFER_TYPE_REGULAR:
            raise GhosthandError("PATH_NOT_FOUND", "Path must be a regular file")

        try:
            dest.parent.mkdir(parents=True, exist_ok=True)
        except PermissionError as exc:
            raise GhosthandError(
                "PERMISSION_DENIED",
                f"Local directory access denied: {dest.parent}",
            ) from exc
        except OSError as exc:
            raise GhosthandError(
                "INVALID_ARGUMENT" if not dest.parent.is_dir() else "IO_ERROR",
                f"Cannot create local destination directory {dest.parent}: {exc}",
            ) from exc
        if not dest.parent.is_dir():
            raise GhosthandError(
                "INVALID_ARGUMENT",
                f"Local destination parent is not a directory: {dest.parent}",
            )

        temp_path = dest.with_name(f".ghosthand-pull-{uuid4().hex}.tmp")
        fd: int | None = None
        temp_exists = False
        digest = sha256()
        total_bytes = 0
        try:
            try:
                fd = os.open(
                    temp_path,
                    os.O_WRONLY | os.O_CREAT | os.O_EXCL | binary_flag,
                    0o600,
                )
                temp_exists = True
            except PermissionError as exc:
                raise GhosthandError(
                    "PERMISSION_DENIED",
                    f"Local file access denied: {temp_path}",
                ) from exc
            except OSError as exc:
                raise GhosthandError(
                    "IO_ERROR",
                    f"Cannot create local temporary file {temp_path}: {exc}",
                ) from exc

            local_fd = fd
            started = monotonic()
            last_progress = started

            async def _consume_chunk(raw: bytes) -> None:
                nonlocal total_bytes, last_progress
                try:
                    _write_all_fd(local_fd, raw)
                except PermissionError as exc:
                    raise GhosthandError(
                        "PERMISSION_DENIED",
                        f"Local file access denied: {temp_path}",
                    ) from exc
                except OSError as exc:
                    raise GhosthandError(
                        "IO_ERROR",
                        f"Failed writing local temporary file {temp_path}: {exc}",
                    ) from exc
                digest.update(raw)
                total_bytes += len(raw)
                now = monotonic()
                if now - last_progress >= _PROGRESS_INTERVAL_SECONDS:
                    last_progress = now
                    await events.emit_event(
                        {
                            "event": "transfer_progress",
                            "op": "pull",
                            "bytes_transferred": total_bytes,
                            "total_bytes": attrs.size,
                            "elapsed_ms": round((now - started) * 1000),
                        }
                    )

            async with sftp.open(resolved, "rb") as remote_file:
                target_size = attrs.size
                if (
                    _supports_offset_pipeline(remote_file)
                    and target_size is not None
                    and target_size > _SFTP_READ_SIZE
                ):
                    read_fn: Any = remote_file.read
                    queue: deque[tuple[int, int, asyncio.Task[bytes]]] = deque()
                    schedule_offset = 0
                    reached_eof = False

                    async def _read_at(req_len: int, req_offset: int) -> bytes:
                        return bytes(await read_fn(req_len, offset=req_offset))

                    def _fill_read_window() -> None:
                        nonlocal schedule_offset
                        while (
                            len(queue) < _SFTP_PIPELINE_CONCURRENCY
                            and schedule_offset < target_size
                        ):
                            req_len = min(
                                _SFTP_READ_SIZE, target_size - schedule_offset
                            )
                            req_offset = schedule_offset
                            schedule_offset += req_len
                            queue.append(
                                (
                                    req_offset,
                                    req_len,
                                    asyncio.create_task(
                                        _read_at(req_len, req_offset)
                                    ),
                                )
                            )

                    async def _cancel_read_window() -> None:
                        if not queue:
                            return
                        pending = [task for _, _, task in queue]
                        queue.clear()
                        for pending_task in pending:
                            if not pending_task.done():
                                pending_task.cancel()
                        with anyio.move_on_after(3, shield=True):
                            await asyncio.gather(*pending, return_exceptions=True)

                    try:
                        _fill_read_window()
                        while queue:
                            chunk_offset, expected_len, head_task = queue[0]
                            raw = await head_task
                            queue.popleft()
                            if not raw:
                                reached_eof = True
                                await _cancel_read_window()
                                break
                            await _consume_chunk(raw)
                            filled = len(raw)
                            if filled < expected_len:
                                while filled < expected_len:
                                    more = await _read_at(
                                        expected_len - filled,
                                        chunk_offset + filled,
                                    )
                                    if not more:
                                        reached_eof = True
                                        break
                                    await _consume_chunk(more)
                                    filled += len(more)
                                if reached_eof:
                                    await _cancel_read_window()
                                    break
                            _fill_read_window()

                        if not reached_eof:
                            pos = target_size
                            while trailing := await _read_at(_SFTP_READ_SIZE, pos):
                                await _consume_chunk(trailing)
                                pos += len(trailing)
                    finally:
                        await _cancel_read_window()
                else:
                    while chunk := await remote_file.read(_SFTP_READ_SIZE):
                        await _consume_chunk(bytes(chunk))
                if total_bytes > 0:
                    await events.emit_event(
                        {
                            "event": "transfer_progress",
                            "op": "pull",
                            "bytes_transferred": total_bytes,
                            "total_bytes": attrs.size
                            if attrs.size is not None and attrs.size >= total_bytes
                            else total_bytes,
                            "elapsed_ms": round((monotonic() - started) * 1000),
                            "final": True,
                        }
                    )

            try:
                os.close(fd)
            except OSError as exc:
                fd = None
                raise GhosthandError(
                    "IO_ERROR",
                    f"Failed closing local temporary file {temp_path}: {exc}",
                ) from exc
            fd = None

            if dest.is_symlink():
                raise GhosthandError(
                    "INVALID_ARGUMENT", "Local destination must not be a symlink"
                )
            if dest.exists() and not dest.is_file():
                raise GhosthandError(
                    "INVALID_ARGUMENT", "Local destination must be a regular file"
                )

            if not force:
                # Publish atomically without clobbering; fall back to existence check + os.replace where hardlinks are unsupported.
                try:
                    os.link(temp_path, dest)
                except FileExistsError as exc:
                    raise GhosthandError(
                        "TARGET_EXISTS",
                        f"Local destination already exists: {dest} (pass --force to overwrite)",
                    ) from exc
                except (OSError, NotImplementedError):
                    if dest.exists() or dest.is_symlink():
                        raise GhosthandError(
                            "TARGET_EXISTS",
                            f"Local destination already exists: {dest} (pass --force to overwrite)",
                        ) from None
                    try:
                        os.replace(temp_path, dest)
                    except PermissionError as exc:
                        raise GhosthandError(
                            "PERMISSION_DENIED",
                            f"Local file access denied: {dest}",
                        ) from exc
                    except OSError as exc:
                        raise GhosthandError(
                            "IO_ERROR",
                            f"Failed committing local file {dest}: {exc}",
                        ) from exc
                    temp_exists = False
            else:
                try:
                    os.replace(temp_path, dest)
                except PermissionError as exc:
                    raise GhosthandError(
                        "PERMISSION_DENIED",
                        f"Local file access denied: {dest}",
                    ) from exc
                except OSError as exc:
                    raise GhosthandError(
                        "IO_ERROR",
                        f"Failed committing local file {dest}: {exc}",
                    ) from exc
                temp_exists = False
        finally:
            if fd is not None:
                with suppress(OSError):
                    os.close(fd)
            if temp_exists:
                with suppress(OSError):
                    temp_path.unlink()

        return {
            "path": resolved,
            "local_path": str(dest),
            "bytes_transferred": total_bytes,
            "sha256": digest.hexdigest(),
        }

    result = await project._run_idempotent(_op)
    return {**details, **result}


async def upload_file(
    project: ProjectContext,
    details: dict[str, Any],
    local_path: str,
    rel_path: str,
    expected_sha256: str | None = None,
    create_only: bool = False,
    *,
    mode: int | None = None,
) -> dict[str, Any]:
    restrict = project.settings.effective_restrict_to_root
    writable_roots = project.settings.writable_roots
    path = parse_write_path(rel_path, writable_roots, restrict=restrict)
    if path in (PurePosixPath("."), PurePosixPath("/")) or not path.name:
        raise GhosthandError("INVALID_ARGUMENT", "rel_path must name a file")
    details["path"] = str(path if path.is_absolute() else project.settings.root / path)
    if mode is not None and (
        isinstance(mode, bool) or not isinstance(mode, int) or not 0 <= mode <= 0o7777
    ):
        raise GhosthandError(
            "INVALID_ARGUMENT", "mode must be an integer between 0 and 0o7777"
        )
    if create_only and expected_sha256 is not None:
        raise GhosthandError(
            "INVALID_ARGUMENT",
            "create_only and expected_sha256 are mutually exclusive",
        )
    if expected_sha256 is not None and not re.fullmatch(
        r"[0-9a-fA-F]{64}", expected_sha256
    ):
        raise GhosthandError(
            "INVALID_ARGUMENT",
            "expected_sha256 must be a 64-digit hexadecimal hash",
        )
    if not local_path or "\0" in local_path or not Path(local_path).is_absolute():
        raise GhosthandError(
            "INVALID_ARGUMENT", "local_path must be an absolute local path"
        )

    src = Path(local_path)
    try:
        src_stat = src.stat()
    except FileNotFoundError as exc:
        raise GhosthandError(
            "PATH_NOT_FOUND", f"Local source file does not exist: {src}"
        ) from exc
    except PermissionError as exc:
        raise GhosthandError(
            "PERMISSION_DENIED", f"Local file access denied: {src}"
        ) from exc
    except OSError as exc:
        raise GhosthandError(
            "IO_ERROR", f"Cannot access local source file {src}: {exc}"
        ) from exc
    if not S_ISREG(src_stat.st_mode):
        raise GhosthandError(
            "INVALID_ARGUMENT", f"Local source must be a regular file: {src}"
        )

    async with project._write_lock, project._session() as (connection, sftp, root):
        details["path"] = str(path if path.is_absolute() else root / path)
        if expected_sha256 is None:
            parent = await _resolve_write_parent(
                sftp,
                root,
                path,
                writable_roots,
                restrict=restrict,
                create_parents=True,
            )
        else:
            # Optimistic-locked writes target an existing file; never create parent directories on a missing path.
            try:
                parent = await _resolve_write_parent(
                    sftp,
                    root,
                    path,
                    writable_roots,
                    restrict=restrict,
                    create_parents=False,
                )
            except MISSING_PATH:
                raise GhosthandError(
                    "SHA256_CONFLICT",
                    "SHA-256 conflict: destination has changed or is missing",
                    current_sha256=None,
                ) from None
        destination = str(parent / path.name)
        details["path"] = destination
        existing = None
        with suppress(*MISSING_PATH):
            existing = await sftp.lstat(destination)

        if create_only and existing is not None:
            raise GhosthandError("TARGET_EXISTS", "Destination already exists")
        if existing is not None and existing.type != FILEXFER_TYPE_REGULAR:
            raise GhosthandError(
                "INVALID_ARGUMENT",
                "Existing destination must be a regular file",
            )
        if expected_sha256 is not None:
            current_sha256 = (
                await _remote_file_sha256(connection, sftp, destination)
                if existing is not None
                else None
            )
            if current_sha256 != expected_sha256.lower():
                raise GhosthandError(
                    "SHA256_CONFLICT",
                    "SHA-256 conflict: destination has changed or is missing",
                    current_sha256=current_sha256,
                )

        try:
            local_file = await anyio.open_file(src, "rb")
        except FileNotFoundError as exc:
            raise GhosthandError(
                "PATH_NOT_FOUND", f"Local source file does not exist: {src}"
            ) from exc
        except PermissionError as exc:
            raise GhosthandError(
                "PERMISSION_DENIED", f"Local file access denied: {src}"
            ) from exc
        except OSError as exc:
            raise GhosthandError(
                "IO_ERROR", f"Cannot open local source file {src}: {exc}"
            ) from exc

        temporary = str(parent / f".ssh-mcp-{uuid4().hex}.tmp")
        created = False
        digest = sha256()
        total_bytes = 0
        started = monotonic()
        last_progress = started
        try:
            try:
                async with sftp.open(
                    temporary, "xb", attrs=asyncssh.SFTPAttrs(permissions=0o600)
                ) as remote_file:
                    created = True
                    if (
                        _supports_offset_pipeline(remote_file)
                        and src_stat.st_size > _SFTP_READ_SIZE
                    ):
                        write_fn: Any = remote_file.write
                        in_flight: dict[asyncio.Task[int], int] = {}
                        next_offset = 0

                        async def _write_at(
                            chunk_data: bytes, chunk_offset: int
                        ) -> int:
                            return int(await write_fn(chunk_data, offset=chunk_offset))

                        async def _drain_one_batch() -> None:
                            nonlocal total_bytes, last_progress
                            done, _ = await asyncio.wait(
                                in_flight.keys(),
                                return_when=asyncio.FIRST_COMPLETED,
                            )
                            for finished in done:
                                expected_len = in_flight.pop(finished)
                                if finished.result() != expected_len:
                                    raise GhosthandError(
                                        "IO_ERROR", "Incomplete SFTP write"
                                    )
                                total_bytes += expected_len
                            now = monotonic()
                            if now - last_progress >= _PROGRESS_INTERVAL_SECONDS:
                                last_progress = now
                                await events.emit_event(
                                    {
                                        "event": "transfer_progress",
                                        "op": "push",
                                        "bytes_transferred": total_bytes,
                                        "total_bytes": src_stat.st_size,
                                        "elapsed_ms": round((now - started) * 1000),
                                    }
                                )

                        try:
                            while True:
                                try:
                                    chunk = await local_file.read(_SFTP_READ_SIZE)
                                except OSError as exc:
                                    raise GhosthandError(
                                        "IO_ERROR",
                                        f"Failed reading local source file {src}: {exc}",
                                    ) from exc
                                if not chunk:
                                    break
                                raw = bytes(chunk)
                                chunk_len = len(raw)
                                chunk_offset = next_offset
                                next_offset += chunk_len
                                digest.update(raw)
                                task = asyncio.create_task(
                                    _write_at(raw, chunk_offset)
                                )
                                in_flight[task] = chunk_len
                                if len(in_flight) >= _SFTP_PIPELINE_CONCURRENCY:
                                    await _drain_one_batch()
                            while in_flight:
                                await _drain_one_batch()
                        finally:
                            if in_flight:
                                pending_writes = list(in_flight.keys())
                                in_flight.clear()
                                for pending_task in pending_writes:
                                    if not pending_task.done():
                                        pending_task.cancel()
                                with anyio.move_on_after(3, shield=True):
                                    await asyncio.gather(
                                        *pending_writes, return_exceptions=True
                                    )
                    else:
                        while True:
                            try:
                                chunk = await local_file.read(_SFTP_READ_SIZE)
                            except OSError as exc:
                                raise GhosthandError(
                                    "IO_ERROR",
                                    f"Failed reading local source file {src}: {exc}",
                                ) from exc
                            if not chunk:
                                break
                            if await remote_file.write(chunk) != len(chunk):
                                raise GhosthandError("IO_ERROR", "Incomplete SFTP write")
                            digest.update(chunk)
                            total_bytes += len(chunk)
                            now = monotonic()
                            if now - last_progress >= _PROGRESS_INTERVAL_SECONDS:
                                last_progress = now
                                await events.emit_event(
                                    {
                                        "event": "transfer_progress",
                                        "op": "push",
                                        "bytes_transferred": total_bytes,
                                        "total_bytes": src_stat.st_size,
                                        "elapsed_ms": round((now - started) * 1000),
                                    }
                                )
                    if total_bytes > 0:
                        await events.emit_event(
                            {
                                "event": "transfer_progress",
                                "op": "push",
                                "bytes_transferred": total_bytes,
                                "total_bytes": max(src_stat.st_size, total_bytes),
                                "elapsed_ms": round((monotonic() - started) * 1000),
                                "final": True,
                            }
                        )
                    await _apply_staged_metadata(
                        sftp, remote_file, temporary, existing, mode=mode
                    )
            finally:
                with anyio.move_on_after(3, shield=True), suppress(OSError):
                    await local_file.aclose()
            atomic_method = await _commit_staged_file(
                sftp,
                temporary,
                destination,
                existing=existing,
                create_only=create_only,
            )
            created = atomic_method == "hardlink"
        finally:
            if created:
                # Shield temp cleanup so task cancellation after staging does not orphan remote .tmp files.
                with anyio.move_on_after(3, shield=True), suppress(*FS_ERRORS):
                    await sftp.remove(temporary)

    return {
        **details,
        "path": destination,
        "local_path": str(src),
        "bytes_transferred": total_bytes,
        "sha256": digest.hexdigest(),
        "atomic_method": atomic_method,
    }
