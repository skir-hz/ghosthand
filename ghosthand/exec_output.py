"""Bounded, ANSI-stripped, credential-redacted stream collectors and output paging cache."""

from __future__ import annotations

import asyncio
import errno
import inspect
import io
import json
import logging
import math
import os
import re
import stat
import time
from contextlib import suppress
from dataclasses import dataclass
from pathlib import Path
from typing import Any, Literal
from uuid import uuid4

from .errors import GhosthandError
from .settings import MAX_OUTPUT_OVERRIDE_CHARS, resolve_output_limit

logger = logging.getLogger("ghosthand")

_OUTPUT_CAPTURE_CHARS = MAX_OUTPUT_OVERRIDE_CHARS
_OUTPUT_CACHE_SIZE = 8
_OUTPUT_CACHE_TTL_SECONDS = 3600
_STALE_TMP_SECONDS = 300
_MAX_CACHE_FILE_BYTES = 4 * 1024 * 1024
_FUTURE_CLOCK_SKEW_SECONDS = 60.0
_OUTPUT_ID_RE = re.compile(r"^[0-9a-f]{32}$")
_TEMP_FILE_RE = re.compile(r"^[0-9a-f]{32}\.[0-9]+\.[0-9a-f]{8}\.tmp$")
_FRAME_LIMIT = 64 * 1024
_STDIN_CHUNK_CHARS = 16_384
OUTPUT_PAGE_CHARS = 8_000
_PRIVATE_KEY_BEGIN = re.compile(
    r"-----BEGIN ([A-Z0-9 -]{0,64}PRIVATE KEY(?: BLOCK)?)-----"
)
_CREDENTIAL_PREFIX = re.compile(
    r"(?<=[^a-z0-9])(?:bearer[ \t]|"
    r"""authorization['"]?[ \t]*:[ \t]*basic[ \t]|"""
    r"(?:aws_secret_access_key|openai_api_key|anthropic_api_key|"
    r"""github_token|api_token|access_token|password|secret(?:_key)?)['"]?[ \t]*[:=])""",
    re.IGNORECASE | re.ASCII,
)


class OutputBuffer:
    """Bounded stream collector keeping head (40%) and tail (60%) when truncated."""

    def __init__(self, limit: int):
        self.limit = limit
        self.total = 0
        self.head = ""
        self.tail = ""

    def append(self, chunk: str) -> None:
        self.total += len(chunk)
        remaining = self.limit - len(self.head)
        self.head += chunk[:remaining]
        self.tail = (self.tail + chunk)[-self.limit :]

    def _align_head(self, budget: int) -> int:
        if budget <= 0:
            return 0
        idx = self.head.rfind("\n", 0, budget)
        return idx + 1 if idx >= 0 else budget

    def _align_tail(self, budget: int) -> int:
        if budget <= 0:
            return 0
        if budget < len(self.tail) and self.tail[-budget - 1] == "\n":
            return budget
        tail_slice = self.tail[-budget:]
        idx = tail_slice.find("\n")
        if idx >= 0 and idx + 1 < len(tail_slice):
            return len(tail_slice) - (idx + 1)
        return budget

    def _split(self) -> tuple[int, int, str, int]:
        omitted = self.total - self.limit
        # Iterate to a fixed point because formatting the omitted digit count changes marker length.
        while True:
            marker = f"\n[... {omitted} characters omitted ...]\n"
            kept = max(0, self.limit - len(marker))
            if omitted == self.total - kept:
                break
            omitted = self.total - kept
        head_budget = kept * 2 // 5
        tail_budget = kept - head_budget
        head_size = self._align_head(head_budget)
        tail_size = self._align_tail(tail_budget)
        omitted = self.total - head_size - tail_size
        marker = f"\n[... {omitted} characters omitted ...]\n"
        while head_size + len(marker) + tail_size > self.limit and (
            head_size or tail_size
        ):
            overflow = head_size + len(marker) + tail_size - self.limit
            if tail_size >= overflow:
                tail_size = self._align_tail(tail_size - overflow)
            elif head_size >= overflow:
                head_size = self._align_head(head_size - overflow)
            else:
                head_size = 0
                tail_size = 0
            omitted = self.total - head_size - tail_size
            marker = f"\n[... {omitted} characters omitted ...]\n"
        return head_size, omitted, marker, tail_size

    def omitted_range(self) -> tuple[int, int] | None:
        if self.total <= self.limit:
            return None
        head_size, omitted, _, _ = self._split()
        return head_size, head_size + omitted

    def display(self) -> str:
        if self.total <= self.limit:
            return self.head
        head_size, _, marker, tail_size = self._split()
        tail_text = self.tail[-tail_size:] if tail_size else ""
        return self.head[:head_size] + marker + tail_text


class RedactedOutputBuffer(OutputBuffer):
    """Filter private key blocks and credential lines before collecting output."""

    def __init__(self, limit: int):
        super().__init__(limit)
        self._pending = ""
        self._key_end = ""
        self._context: str | None = "\n"
        self._hide_line = False
        self._escape: str = ""

    def _plain_text(self, chunk: str) -> str:
        # Strip ANSI CSI/OSC/ESC sequences across chunk boundaries so escape codes cannot disguise secrets.
        if not self._escape and not re.search(r"[\x1b\x07\x08\x9b\x9d]", chunk):
            return chunk
        visible: list[str] = []
        for char in chunk:
            if char in "\r\n":
                self._escape = ""
            elif self._escape in ("osc", "osc-esc"):
                if char in "\a\x9c" or (self._escape == "osc-esc" and char == "\\"):
                    self._escape = ""
                else:
                    self._escape = "osc-esc" if char == "\x1b" else "osc"
                continue
            elif char == "\x1b":
                self._escape = "esc"
                continue
            elif char == "\x9b" or (self._escape == "esc" and char == "["):
                self._escape = "csi"
                continue
            elif char == "\x9d" or (self._escape == "esc" and char == "]"):
                self._escape = "osc"
                continue
            elif self._escape in ("esc", "intermediate") and " " <= char <= "~":
                self._escape = "intermediate" if char <= "/" else ""
                continue
            elif self._escape == "csi" and " " <= char <= "~":
                if char >= "@":
                    self._escape = ""
                continue
            else:
                self._escape = ""
                if char in "\a\b":
                    continue
            visible.append(char)
        return "".join(visible)

    def _append_visible(self, text: str) -> None:
        super().append(text)

    def _filter_credentials(self, text: str) -> None:
        visible: list[str] = []
        for part in re.finditer(r"[^\r\n]+|[\r\n]+", text):
            segment = part[0]
            if segment[0] in "\r\n":
                visible.append(segment)
                self._context = "\n"
                self._hide_line = False
                continue
            if self._hide_line:
                continue
            if self._context is not None:
                data = self._context + segment
                match = _CREDENTIAL_PREFIX.search(data)
                if match is None:
                    visible.append(segment)
                    # Keep a full field name and its boundary, even across runs of spaces.
                    compact = re.sub(r"[ \t]+", " ", data)
                    self._context = compact[-32:]
                    continue
                prefix_end = match.end() - len(self._context)
                visible.append(segment[:prefix_end])
                segment = segment[prefix_end:]
                self._context = None  # The prefix is complete; wait for a value.
            value = segment.lstrip()
            visible.append(segment[: len(segment) - len(value)])
            if value:
                visible.append("[REDACTED]")
                self._hide_line = True
        self._append_visible("".join(visible))

    def append(self, chunk: str, *, final: bool = False) -> None:
        data = self._pending + self._plain_text(chunk)
        start = 0
        while start < len(data):
            if self._key_end:
                end = data.find(self._key_end, start)
                if end < 0:
                    break
                start = end + len(self._key_end)
                self._key_end = ""
            else:
                match = _PRIVATE_KEY_BEGIN.search(data, start)
                if match is None:
                    break
                self._filter_credentials(
                    data[start : match.start()] + "[REDACTED PRIVATE KEY]"
                )
                # Suppress everything until the matching PEM END banner so multiline private keys never leak.
                self._key_end = f"-----END {match[1]}-----"
                start = match.end()

        # Retain enough characters to recognize an armor marker split across reads.
        end = len(data) if final else max(start, len(data) - 100)
        if not self._key_end:
            self._filter_credentials(data[start:end])
        self._pending = data[end:]


class TerminalOutputBuffer(RedactedOutputBuffer):
    """Collapse CR redraws after redaction so discarded frames cannot hide a key header."""

    def __init__(self, limit: int):
        super().__init__(limit)
        self._frame: io.StringIO = io.StringIO()
        self._cr: bool = False
        self._streaming: bool = False

    def _emit(self, text: str) -> None:
        super()._append_visible(text)

    def _append_visible(self, text: str) -> None:
        committed: list[str] = []
        # Buffer each line until '\n'; a standalone '\r' discards the uncommitted frame (progress-bar redraw).
        for match in re.finditer(r"[^\r\n]+|[\r\n]", text):
            part = match[0]
            if part == "\n":
                committed.extend((self._frame.getvalue(), "\r\n" if self._cr else "\n"))
                self._frame = io.StringIO()
                self._streaming = self._cr = False
            elif part == "\r":
                self._cr = True
            else:
                if self._cr:
                    if self._streaming:
                        committed.append("\n")
                    self._frame = io.StringIO()
                    self._streaming = self._cr = False
                # shortcut: stream oversized frames intact, increase the bound for larger redraws.
                if (
                    not self._streaming
                    and self._frame.tell() + len(part) > _FRAME_LIMIT
                ):
                    committed.append(self._frame.getvalue())
                    self._frame = io.StringIO()
                    self._streaming = True
                if self._streaming:
                    committed.append(part)
                else:
                    self._frame.write(part)
        self._emit("".join(committed))

    def append(self, chunk: str, *, final: bool = False) -> None:
        super().append(chunk, final=final)
        if final:
            self._emit(self._frame.getvalue())
            self._frame = io.StringIO()


class PagedOutputBuffer(TerminalOutputBuffer):
    """TerminalOutputBuffer that also captures up to 200k redacted chars for ssh_output paging."""

    def __init__(self, limit: int):
        super().__init__(limit)
        self.capture = io.StringIO()

    def _emit(self, text: str) -> None:
        super()._emit(text)
        remaining = _OUTPUT_CAPTURE_CHARS - self.capture.tell()
        if remaining > 0:
            self.capture.write(text[:remaining])


def _is_peer_closed_pipe(exc: BaseException) -> bool:
    if isinstance(exc, (BrokenPipeError, ConnectionResetError)):
        return True
    return isinstance(exc, OSError) and (
        exc.errno in (errno.EPIPE, errno.ECONNRESET)
        or getattr(exc, "winerror", None) in (109, 232)
    )


async def drain_stream(stream: Any) -> None:
    """Await stream.drain() when provided by the backend writer (AsyncSSH / WSL)."""
    drain = getattr(stream, "drain", None)
    if callable(drain):
        awaited = drain()
        if inspect.isawaitable(awaited):
            await awaited


async def collect_streams(
    process,
    stdout: OutputBuffer,
    stderr: OutputBuffer,
    *,
    stdin_data: str | None = None,
) -> int | None:
    # Drain stdout/stderr (and optionally feed stdin) concurrently to avoid pipe deadlocks before process exit.
    async def drain(reader, output):
        while chunk := await reader.read(8192):
            output.append(chunk)

    async def feed(data: str) -> None:
        # Ignore peer pipe close if the remote command exits without consuming all of stdin.
        try:
            for offset in range(0, len(data), _STDIN_CHUNK_CHARS):
                process.stdin.write(data[offset : offset + _STDIN_CHUNK_CHARS])
                await drain_stream(process.stdin)
            process.stdin.write_eof()
        except OSError as exc:
            if not _is_peer_closed_pipe(exc):
                raise

    tasks: list[asyncio.Task[Any]] = [
        asyncio.create_task(drain(process.stdout, stdout)),
        asyncio.create_task(drain(process.stderr, stderr)),
    ]
    if stdin_data is not None:
        tasks.append(asyncio.create_task(feed(stdin_data)))
    try:
        await asyncio.gather(*tasks)
        await process.wait_closed()
        return process.returncode
    finally:
        for task in tasks:
            task.cancel()
        await asyncio.gather(*tasks, return_exceptions=True)


_StreamSnapshot = tuple[str, int, tuple[int, int] | None]


@dataclass(frozen=True)
class _CachedOutput:
    streams: dict[str, _StreamSnapshot]
    created_at: float
    seq: int = 0


def _is_junction(path: Path) -> bool:
    isjunction = getattr(os.path, "isjunction", None)
    if callable(isjunction):
        try:
            return bool(isjunction(path))
        except OSError:
            return False
    if os.name == "nt":
        try:
            st = os.lstat(path)
        except OSError:
            return False
        reparse_tag = getattr(st, "st_reparse_tag", 0)
        mount_tag = getattr(stat, "IO_REPARSE_TAG_MOUNT_POINT", 0xA0000003)
        if reparse_tag:
            return bool(reparse_tag == mount_tag)
    return False


def _is_owned_by_current_user(st: os.stat_result) -> bool:
    if os.name == "nt":
        return True
    getuid = getattr(os, "getuid", None)
    if not callable(getuid):
        return True
    return bool(st.st_uid == getuid())


def _storage_ancestors(storage_dir: Path) -> tuple[Path, ...]:
    """Return [grandparent (state_dir), parent (outputs/), storage_dir] top-down, deduplicated."""
    chain: list[Path] = []
    for candidate in (storage_dir.parent.parent, storage_dir.parent, storage_dir):
        if candidate not in chain:
            chain.append(candidate)
    return tuple(chain)


def _parse_cached_output(raw: object, *, now: float) -> _CachedOutput | None:
    """Strictly validate a persisted OutputCache JSON object before serving it."""
    if not isinstance(raw, dict):
        return None
    version = raw.get("version")
    if type(version) is not int or version != 1:
        return None
    created_at = raw.get("created_at")
    if not isinstance(created_at, (int, float)) or isinstance(created_at, bool):
        return None
    try:
        created_at_f = float(created_at)
    except OverflowError:
        return None
    if not math.isfinite(created_at_f) or created_at_f > now + _FUTURE_CLOCK_SKEW_SECONDS:
        return None
    seq_raw = raw.get("seq", 0)
    if isinstance(seq_raw, bool) or not isinstance(seq_raw, int) or seq_raw < 0:
        return None
    streams_raw = raw.get("streams")
    if not isinstance(streams_raw, dict):
        return None
    parsed_streams: dict[str, _StreamSnapshot] = {}
    for name in ("stdout", "stderr"):
        item = streams_raw.get(name)
        if not isinstance(item, dict):
            return None
        content = item.get("content")
        total = item.get("total")
        omitted = item.get("omitted_range")
        if (
            not isinstance(content, str)
            or not isinstance(total, int)
            or isinstance(total, bool)
            or total < len(content)
        ):
            return None
        try:
            content.encode("utf-8")
        except UnicodeEncodeError:
            return None
        if omitted is None:
            omitted_tuple: tuple[int, int] | None = None
        elif isinstance(omitted, list) and len(omitted) == 2:
            start, end = omitted
            if (
                not isinstance(start, int)
                or isinstance(start, bool)
                or not isinstance(end, int)
                or isinstance(end, bool)
                or start < 0
                or end < start
                or end > total
            ):
                return None
            omitted_tuple = (start, end)
        else:
            return None
        parsed_streams[name] = (content, total, omitted_tuple)
    return _CachedOutput(streams=parsed_streams, created_at=created_at_f, seq=seq_raw)


class OutputCache:
    """Bounded FIFO + TTL cache of redacted ssh_exec outputs, optionally persisted to disk."""

    def __init__(
        self,
        storage_dir: Path | None = None,
        *,
        max_entries: int = _OUTPUT_CACHE_SIZE,
        ttl_seconds: float = _OUTPUT_CACHE_TTL_SECONDS,
    ) -> None:
        if (
            isinstance(max_entries, bool)
            or not isinstance(max_entries, int)
            or max_entries < 1
        ):
            raise ValueError("max_entries must be an int >= 1")
        if (
            isinstance(ttl_seconds, bool)
            or not isinstance(ttl_seconds, (int, float))
            or not math.isfinite(ttl_seconds)
            or ttl_seconds <= 0
        ):
            raise ValueError("ttl_seconds must be a finite number > 0")
        self._storage_dir = storage_dir
        self._max_entries = max_entries
        self._ttl_seconds = float(ttl_seconds)
        self._entries: dict[str, _CachedOutput] = {}
        self._next_seq = 1
        self._seq_initialized = storage_dir is None

    def _evict_memory_if_full(self) -> None:
        while len(self._entries) >= self._max_entries:
            oldest_id = min(
                self._entries,
                key=lambda oid: (
                    self._entries[oid].created_at,
                    self._entries[oid].seq,
                    oid,
                ),
            )
            del self._entries[oldest_id]

    @staticmethod
    def _validate_existing_dir(storage_dir: Path) -> bool:
        for ancestor in _storage_ancestors(storage_dir):
            try:
                st = os.lstat(ancestor)
            except OSError:
                return False
            if (
                stat.S_ISLNK(st.st_mode)
                or ancestor.is_symlink()
                or _is_junction(ancestor)
                or not stat.S_ISDIR(st.st_mode)
            ):
                return False
            if ancestor == storage_dir and not _is_owned_by_current_user(st):
                return False
        return True

    @staticmethod
    def _ensure_storage_dir(storage_dir: Path) -> bool:
        ancestors = _storage_ancestors(storage_dir)
        # Validate every existing ancestor before creating directories or changing permissions.
        for ancestor in ancestors:
            try:
                st = os.lstat(ancestor)
            except FileNotFoundError:
                continue
            except OSError:
                return False
            if (
                stat.S_ISLNK(st.st_mode)
                or ancestor.is_symlink()
                or _is_junction(ancestor)
                or not stat.S_ISDIR(st.st_mode)
            ):
                return False

        for idx, ancestor in enumerate(ancestors):
            created = False
            try:
                st = os.lstat(ancestor)
            except FileNotFoundError:
                try:
                    ancestor.mkdir(mode=0o700, parents=(idx == 0), exist_ok=True)
                    st = os.lstat(ancestor)
                except OSError:
                    return False
                created = True
            except OSError:
                return False
            if (
                stat.S_ISLNK(st.st_mode)
                or ancestor.is_symlink()
                or _is_junction(ancestor)
                or not stat.S_ISDIR(st.st_mode)
            ):
                return False
            if os.name != "nt" and (ancestor == storage_dir or created):
                if not _is_owned_by_current_user(st):
                    return False
                try:
                    os.chmod(ancestor, 0o700)
                except OSError:
                    return False
        return True

    @staticmethod
    def _read_disk_entry(path: Path, now: float) -> _CachedOutput | None:
        flags = (
            os.O_RDONLY
            | getattr(os, "O_NOFOLLOW", 0)
            | getattr(os, "O_BINARY", 0)
        )
        try:
            fd = os.open(path, flags)
        except OSError:
            return None
        try:
            with os.fdopen(fd, "rb") as file:
                st = os.fstat(file.fileno())
                if not stat.S_ISREG(st.st_mode) or not _is_owned_by_current_user(st):
                    return None
                if st.st_size > _MAX_CACHE_FILE_BYTES:
                    return None
                data = file.read(_MAX_CACHE_FILE_BYTES + 1)
            if len(data) > _MAX_CACHE_FILE_BYTES:
                return None
            raw = json.loads(data.decode("utf-8"))
            return _parse_cached_output(raw, now=now)
        except (ValueError, OverflowError, RecursionError, OSError, UnicodeError):
            return None

    def _init_next_seq(self, now: float) -> None:
        if self._seq_initialized:
            return
        self._seq_initialized = True
        storage_dir = self._storage_dir
        if storage_dir is None or not self._validate_existing_dir(storage_dir):
            return
        max_seq = 0
        try:
            with os.scandir(storage_dir) as entries:
                for item in entries:
                    name = item.name
                    if not name.endswith(".json"):
                        continue
                    stem = name[:-5]
                    if _OUTPUT_ID_RE.fullmatch(stem) is None:
                        continue
                    path = Path(item.path)
                    try:
                        st = item.stat(follow_symlinks=False)
                    except OSError:
                        continue
                    if (
                        stat.S_ISLNK(st.st_mode)
                        or path.is_symlink()
                        or _is_junction(path)
                        or not stat.S_ISREG(st.st_mode)
                        or not _is_owned_by_current_user(st)
                    ):
                        continue
                    parsed = self._read_disk_entry(path, now)
                    if parsed is not None and parsed.seq > max_seq:
                        max_seq = parsed.seq
        except OSError:
            return
        if max_seq >= self._next_seq:
            self._next_seq = max_seq + 1

    def _load_from_disk(self, output_id: str, now: float) -> _CachedOutput | None:
        storage_dir = self._storage_dir
        if storage_dir is None or not self._validate_existing_dir(storage_dir):
            return None
        file_path = storage_dir / f"{output_id}.json"
        try:
            file_stat = os.lstat(file_path)
        except OSError:
            return None
        if (
            stat.S_ISLNK(file_stat.st_mode)
            or file_path.is_symlink()
            or _is_junction(file_path)
            or not stat.S_ISREG(file_stat.st_mode)
            or not _is_owned_by_current_user(file_stat)
        ):
            return None
        parsed = self._read_disk_entry(file_path, now)
        if parsed is None:
            return None
        if now - parsed.created_at > self._ttl_seconds:
            with suppress(OSError):
                file_path.unlink()
            return None
        return parsed

    def _unlink_disk_entry(self, output_id: str) -> None:
        storage_dir = self._storage_dir
        if storage_dir is None or not self._validate_existing_dir(storage_dir):
            return
        try:
            file_path = storage_dir / f"{output_id}.json"
            file_stat = os.lstat(file_path)
            if (
                stat.S_ISLNK(file_stat.st_mode)
                or file_path.is_symlink()
                or _is_junction(file_path)
                or not stat.S_ISREG(file_stat.st_mode)
                or not _is_owned_by_current_user(file_stat)
            ):
                return
            file_path.unlink()
        except OSError:
            pass

    def _prune_disk(self, storage_dir: Path, now: float) -> None:
        if not self._validate_existing_dir(storage_dir):
            return
        valid: list[tuple[float, int, str, str, Path]] = []
        with os.scandir(storage_dir) as entries:
            for item in entries:
                name = item.name
                path = Path(item.path)
                try:
                    st = item.stat(follow_symlinks=False)
                except OSError:
                    continue
                if (
                    stat.S_ISLNK(st.st_mode)
                    or path.is_symlink()
                    or _is_junction(path)
                    or not stat.S_ISREG(st.st_mode)
                    or not _is_owned_by_current_user(st)
                ):
                    continue
                if name.endswith(".tmp"):
                    if (
                        _TEMP_FILE_RE.fullmatch(name) is not None
                        and now - st.st_mtime > _STALE_TMP_SECONDS
                    ):
                        with suppress(OSError):
                            path.unlink()
                    continue
                if not name.endswith(".json"):
                    continue
                stem = name[:-5]
                if _OUTPUT_ID_RE.fullmatch(stem) is None:
                    continue
                parsed = self._read_disk_entry(path, now)
                if parsed is None:
                    if now - st.st_mtime > self._ttl_seconds:
                        with suppress(OSError):
                            path.unlink()
                    continue
                if now - parsed.created_at > self._ttl_seconds:
                    with suppress(OSError):
                        path.unlink()
                    self._entries.pop(stem, None)
                    continue
                valid.append((parsed.created_at, parsed.seq, name, stem, path))

        if len(valid) > self._max_entries:
            valid.sort(key=lambda row: (row[0], row[1], row[2]))
            for _, _, _, stem, path in valid[: len(valid) - self._max_entries]:
                with suppress(OSError):
                    path.unlink()
                self._entries.pop(stem, None)

    def _persist_to_disk(
        self, output_id: str, entry: _CachedOutput, now: float
    ) -> None:
        storage_dir = self._storage_dir
        if storage_dir is None:
            return
        try:
            if not self._ensure_storage_dir(storage_dir):
                logger.warning(
                    "Skipping output cache disk write: unsafe directory %s", storage_dir
                )
                return

            final_path = storage_dir / f"{output_id}.json"
            try:
                final_stat = os.lstat(final_path)
            except FileNotFoundError:
                pass
            else:
                if (
                    stat.S_ISLNK(final_stat.st_mode)
                    or final_path.is_symlink()
                    or _is_junction(final_path)
                    or not stat.S_ISREG(final_stat.st_mode)
                    or not _is_owned_by_current_user(final_stat)
                ):
                    logger.warning(
                        "Skipping output cache disk write: unsafe target %s", final_path
                    )
                    return

            payload = {
                "version": 1,
                "created_at": entry.created_at,
                "seq": entry.seq,
                "streams": {
                    name: {
                        "content": content,
                        "total": total,
                        "omitted_range": (
                            [omitted_range[0], omitted_range[1]]
                            if omitted_range is not None
                            else None
                        ),
                    }
                    for name, (content, total, omitted_range) in entry.streams.items()
                },
            }
            tmp_path = storage_dir / f"{output_id}.{os.getpid()}.{uuid4().hex[:8]}.tmp"
            created = False
            try:
                flags = (
                    os.O_WRONLY
                    | os.O_CREAT
                    | os.O_EXCL
                    | getattr(os, "O_NOFOLLOW", 0)
                )
                fd = os.open(tmp_path, flags, 0o600)
                created = True
                with os.fdopen(fd, "w", encoding="utf-8") as file:
                    json.dump(payload, file, ensure_ascii=False)
                attempts = 5 if os.name == "nt" else 1
                for attempt in range(attempts):
                    try:
                        os.replace(tmp_path, final_path)
                        break
                    except PermissionError:
                        if attempt + 1 == attempts:
                            raise
                        time.sleep(0.02)
            except BaseException:
                if created:
                    with suppress(OSError):
                        tmp_path.unlink()
                raise

            self._prune_disk(storage_dir, now)
        except OSError as exc:
            logger.warning(
                "Failed to persist output cache entry %s: %s", output_id, exc
            )

    def store(self, streams: dict[str, PagedOutputBuffer]) -> str:
        now = time.time()
        expired = [
            oid
            for oid, item in self._entries.items()
            if now - item.created_at > self._ttl_seconds
        ]
        for oid in expired:
            del self._entries[oid]
        if self._storage_dir is not None and not self._seq_initialized:
            self._init_next_seq(now)
        self._evict_memory_if_full()
        output_id = uuid4().hex
        seq = self._next_seq
        self._next_seq += 1
        entry = _CachedOutput(
            streams={
                name: (stream.capture.getvalue(), stream.total, stream.omitted_range())
                for name, stream in streams.items()
            },
            created_at=now,
            seq=seq,
        )
        self._entries[output_id] = entry
        if self._storage_dir is not None:
            self._persist_to_disk(output_id, entry, now)
        return output_id

    def page(
        self,
        output_id: str,
        stream: Literal["stdout", "stderr"],
        offset: int,
        length: int | None,
        limit: int,
        *,
        omitted_only: bool = False,
    ) -> dict[str, Any]:
        if isinstance(offset, bool) or not isinstance(offset, int) or offset < 0:
            raise GhosthandError(
                "INVALID_ARGUMENT",
                "Expected offset >= 0 and length >= 1",
                fields=["offset"],
            )
        if length is None:
            page_chars = min(OUTPUT_PAGE_CHARS, limit)
            clamped_from: int | None = None
        else:
            page_chars, clamped_from = resolve_output_limit(
                limit, length, min_value=1, param_name="length"
            )
        if not isinstance(output_id, str) or _OUTPUT_ID_RE.fullmatch(output_id) is None:
            raise GhosthandError(
                "OUTPUT_NOT_FOUND", "Output ID is unknown or no longer cached"
            )
        now = time.time()
        entry = self._entries.get(output_id)
        if entry is not None:
            if now - entry.created_at > self._ttl_seconds:
                del self._entries[output_id]
                self._unlink_disk_entry(output_id)
                raise GhosthandError(
                    "OUTPUT_NOT_FOUND", "Output ID is unknown or no longer cached"
                )
        else:
            entry = self._load_from_disk(output_id, now)
            if entry is None:
                raise GhosthandError(
                    "OUTPUT_NOT_FOUND", "Output ID is unknown or no longer cached"
                )
            self._evict_memory_if_full()
            self._entries[output_id] = entry
        content, total, omitted_range = entry.streams[stream]
        if omitted_only:
            if omitted_range is None:
                empty_payload: dict[str, Any] = {
                    "stream": stream,
                    "offset": offset,
                    "content": "",
                    "next_offset": None,
                    "cached_chars": len(content),
                    "total_chars": total,
                    "omitted_only": True,
                    "page_limit": page_chars,
                }
                if clamped_from is not None:
                    empty_payload["length_clamped_from"] = clamped_from
                return empty_payload
            omitted_start, omitted_end = omitted_range
            start = max(offset, omitted_start)
            stop = min(len(content), omitted_end)
        else:
            start = offset
            stop = len(content)

        if start >= stop:
            chunk = ""
            next_offset: int | None = None
        else:
            raw_end = min(start + page_chars, stop)
            if raw_end < stop:
                last_nl = content.rfind("\n", start, raw_end)
                end = last_nl + 1 if last_nl >= start else raw_end
            else:
                end = raw_end
            chunk = content[start:end]
            next_offset = end if end < stop else None

        payload: dict[str, Any] = {
            "stream": stream,
            "offset": start,
            "content": chunk,
            "next_offset": next_offset,
            "cached_chars": len(content),
            "total_chars": total,
            "page_limit": page_chars,
        }
        if clamped_from is not None:
            payload["length_clamped_from"] = clamped_from
        if omitted_range is not None:
            payload["omitted_start"] = omitted_range[0]
            payload["omitted_end"] = omitted_range[1]
        if omitted_only:
            payload["omitted_only"] = True
        return payload
