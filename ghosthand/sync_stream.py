"""Host-side single-channel SSH streaming bundle client for `ghosthand sync`."""

from __future__ import annotations

import asyncio
import base64
import errno
import functools
import json
import shlex
import struct
import zlib
from collections.abc import Awaitable, Callable, Mapping
from contextlib import suppress
from dataclasses import dataclass, field
from hashlib import sha256
from pathlib import Path
from time import monotonic
from typing import Any, cast

import anyio
import asyncssh

from . import events
from .backend import RemoteConnection
from .errors import RECONNECT_ERRORS, GhosthandError
from .exec_output import drain_stream
from .remote_files import _SFTP_READ_SIZE

_BUNDLE_DIRS_BATCH = 500
_BUNDLE_MAX_STDERR_BYTES = 16 * 1024
_BUNDLE_HANDSHAKE_TIMEOUT = 15.0
_BUNDLE_IDLE_TIMEOUT = 120.0
_BUNDLE_CLOSE_TIMEOUT = 10.0
_PROGRESS_CHUNK_INTERVAL = 1.5
_PROGRESS_FILE_INTERVAL = 1.0
_EMPTY_SHA256 = sha256(b"").hexdigest()

_REMOTE_BUNDLE_SH = (
    'command -v python3 >/dev/null 2>&1 || exit 127; '
    'exec python3 -c "import base64,sys,zlib; exec(zlib.decompress(base64.b64decode(sys.argv[1])))" "$1" "$2" "$3" "$4"'
)

_ALLOWED_BUNDLE_ERROR_CODES = frozenset(
    {
        "INVALID_ARGUMENT",
        "PATH_NOT_FOUND",
        "NOT_A_DIRECTORY",
        "PERMISSION_DENIED",
        "TARGET_EXISTS",
        "ATOMIC_UNSUPPORTED",
        "IO_ERROR",
    }
)


@dataclass(frozen=True)
class SyncLocalEntry:
    """Scanned local regular file metadata used during directory sync planning and upload."""

    rel_path: str
    local_path: Path
    size: int
    sha256: str
    is_executable: bool


async def open_local_source(loc: SyncLocalEntry) -> anyio.AsyncFile[bytes]:
    """Open a scanned local file for upload, mapping OS errors to Ghosthand error codes."""
    try:
        return await anyio.open_file(loc.local_path, "rb")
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


class TransferProgress:
    """Byte/file counters of one sync upload plus its throttled `transfer_progress` events."""

    def __init__(self, *, total_bytes: int, files_total: int, started: float) -> None:
        self.bytes_transferred = 0
        self.files_done = 0
        self._total_bytes = total_bytes
        self._files_total = files_total
        self._started = started
        self._last_emit = started

    async def maybe_emit(self, current_file: str, interval: float) -> None:
        now = monotonic()
        if now - self._last_emit >= interval:
            self._last_emit = now
            await events.emit_event(
                {
                    "event": "transfer_progress",
                    "op": "sync",
                    "bytes_transferred": self.bytes_transferred,
                    "total_bytes": self._total_bytes,
                    "elapsed_ms": round((now - self._started) * 1000),
                    "files_done": self.files_done,
                    "files_total": self._files_total,
                    "current_file": current_file,
                }
            )


@functools.lru_cache(maxsize=1)
def _linux_sync_b64() -> str:
    """Read and zlib-compress standalone `linux_sync.py` as an ASCII Base64 payload."""
    source = Path(__file__).with_name("linux_sync.py").read_bytes()
    return base64.b64encode(zlib.compress(source, 9)).decode("ascii")


def _is_pipe_error(exc: BaseException) -> bool:
    if isinstance(exc, (BrokenPipeError, ConnectionResetError)):
        return True
    return isinstance(exc, OSError) and (
        exc.errno in (errno.EPIPE, errno.ECONNRESET)
        or getattr(exc, "winerror", None) in (109, 232)
    )


async def close_process(proc: Any, *, graceful_eof: bool = False) -> None:
    """Close a remote SSH process cleanly under a short shielded timeout."""
    with anyio.move_on_after(3, shield=True):
        wait_closed: Any = getattr(proc, "wait_closed", None)
        if graceful_eof:
            stdin_stream: Any = getattr(proc, "stdin", None)
            write_eof: Any = getattr(stdin_stream, "write_eof", None)
            if callable(write_eof):
                with suppress(Exception):
                    write_eof()
            if callable(wait_closed):
                with anyio.move_on_after(1.5, shield=True), suppress(Exception):
                    await cast(Awaitable[Any], wait_closed())
        with suppress(Exception):
            proc.close()
        if callable(wait_closed):
            with suppress(Exception):
                await cast(Awaitable[Any], wait_closed())


def _parse_bundle_err(payload_text: str) -> GhosthandError:
    try:
        data = json.loads(payload_text)
    except ValueError:
        return GhosthandError("IO_ERROR", f"Remote sync failed: {payload_text}")
    if isinstance(data, dict):
        raw_code = data.get("code")
        code = (
            raw_code
            if isinstance(raw_code, str) and raw_code in _ALLOWED_BUNDLE_ERROR_CODES
            else "IO_ERROR"
        )
        msg = data.get("message")
        message = msg if isinstance(msg, str) and msg else "Remote sync failed"
        return GhosthandError(code, message)
    return GhosthandError("IO_ERROR", f"Remote sync failed: {payload_text}")


@dataclass(kw_only=True)
class _BundleTransfer:
    """State shared by the writer, ACK reader and idle watchdog after a successful handshake."""

    proc: Any
    readline_fn: Callable[[], Awaitable[Any]]
    write_fn: Callable[[bytes], Any]
    stdin_stream: Any
    stderr_chunks: bytearray
    target_exists: bool
    missing_dirs: list[str]
    ordered_uploads: list[tuple[str, bool]]
    local_files: Mapping[str, SyncLocalEntry]
    progress: TransferProgress
    idle_timeout: float
    progress_chunk_interval: float
    progress_file_interval: float
    last_activity: float
    # File count reported by the receiver's DONE line; None until it arrives.
    done_files: int | None = None
    abort_writing: asyncio.Event = field(default_factory=asyncio.Event)

    def _touch_activity(self) -> None:
        self.last_activity = monotonic()

    async def _read_stdout(self) -> None:
        while True:
            raw_line = await self.readline_fn()
            self._touch_activity()
            if not raw_line:
                if self.done_files is None:
                    raise GhosthandError(
                        "IO_ERROR",
                        "Remote sync receiver exited before completing transfer",
                    )
                return
            if not isinstance(raw_line, bytes):
                raise GhosthandError(
                    "IO_ERROR", "Remote sync receiver returned non-binary output"
                )
            line = raw_line.decode("utf-8", errors="replace").rstrip("\r\n")
            if line.startswith("OK "):
                try:
                    ack = json.loads(line[3:])
                except ValueError as exc:
                    raise GhosthandError(
                        "IO_ERROR", f"Malformed remote sync ACK: {line}"
                    ) from exc
                raw_ack_rel = ack.get("rel") if isinstance(ack, dict) else None
                ack_rel = raw_ack_rel if isinstance(raw_ack_rel, str) else ""
                self.progress.files_done += 1
                await self.progress.maybe_emit(ack_rel, self.progress_file_interval)
            elif line.startswith("DONE "):
                try:
                    summary = json.loads(line[5:])
                except ValueError as exc:
                    raise GhosthandError(
                        "IO_ERROR", f"Malformed remote sync DONE line: {line}"
                    ) from exc
                if isinstance(summary, dict) and isinstance(
                    summary.get("files"), int
                ):
                    self.done_files = summary["files"]
                else:
                    self.done_files = self.progress.files_done
                return
            elif line.startswith("ERR "):
                self.abort_writing.set()
                raise _parse_bundle_err(line[4:])
            else:
                self.abort_writing.set()
                raise GhosthandError(
                    "IO_ERROR",
                    f"Unexpected output from remote sync receiver: {line}",
                )

    async def _send_header(self, header_obj: dict[str, Any]) -> None:
        encoded = json.dumps(
            header_obj, ensure_ascii=True, separators=(",", ":")
        ).encode("utf-8")
        self.write_fn(struct.pack(">I", len(encoded)) + encoded)
        await drain_stream(self.stdin_stream)
        self._touch_activity()

    async def _write_frames(self) -> None:
        if not self.target_exists or self.missing_dirs:
            if not self.missing_dirs:
                await self._send_header({"op": "dirs", "dirs": []})
            else:
                for idx in range(0, len(self.missing_dirs), _BUNDLE_DIRS_BATCH):
                    if self.abort_writing.is_set():
                        return
                    await self._send_header(
                        {
                            "op": "dirs",
                            "dirs": self.missing_dirs[idx : idx + _BUNDLE_DIRS_BATCH],
                        }
                    )

        for rel, is_new in self.ordered_uploads:
            if self.abort_writing.is_set():
                return
            await self._send_file(rel, is_new=is_new)

        if self.abort_writing.is_set():
            return
        self.write_fn(struct.pack(">I", 0))
        await drain_stream(self.stdin_stream)
        write_eof = getattr(self.stdin_stream, "write_eof", None)
        if callable(write_eof):
            write_eof()

    async def _send_file(self, rel: str, *, is_new: bool) -> None:
        """Send one file header and its content; returns early once writing is aborted."""
        loc = self.local_files[rel]
        local_fh = await open_local_source(loc)
        try:
            expected_size = loc.size
            header_obj = {
                "rel": rel,
                "size": expected_size,
                "is_new": is_new,
                "is_exec": loc.is_executable,
            }
            if expected_size == 0:
                try:
                    probe = await local_fh.read(1)
                except OSError as exc:
                    raise GhosthandError(
                        "IO_ERROR",
                        f"Failed reading local file {loc.local_path}: {exc}",
                    ) from exc
                if probe:
                    raise GhosthandError(
                        "IO_ERROR",
                        f"Local file changed size during sync: {loc.local_path}",
                    )
                if loc.sha256 != _EMPTY_SHA256:
                    raise GhosthandError(
                        "IO_ERROR",
                        f"Local file changed content during sync: {loc.local_path}",
                    )
                await self._send_header(header_obj)
            else:
                try:
                    cur_size = loc.local_path.stat().st_size
                except FileNotFoundError as exc:
                    raise GhosthandError(
                        "PATH_NOT_FOUND",
                        f"Local source file disappeared during sync: {loc.local_path}",
                    ) from exc
                except OSError as exc:
                    raise GhosthandError(
                        "IO_ERROR",
                        f"Cannot stat local file {loc.local_path}: {exc}",
                    ) from exc
                if cur_size != expected_size:
                    raise GhosthandError(
                        "IO_ERROR",
                        f"Local file changed size during sync: {loc.local_path}",
                    )
                await self._send_header(header_obj)
                remaining = expected_size
                hasher = sha256()
                while remaining > 0:
                    if self.abort_writing.is_set():
                        return
                    # Read remaining + 1 on the final chunk so file growth is caught before writing it.
                    to_read = (
                        remaining + 1
                        if remaining <= _SFTP_READ_SIZE
                        else _SFTP_READ_SIZE
                    )
                    try:
                        chunk = await local_fh.read(to_read)
                    except OSError as exc:
                        raise GhosthandError(
                            "IO_ERROR",
                            f"Failed reading local file {loc.local_path}: {exc}",
                        ) from exc
                    if not chunk or len(chunk) > remaining:
                        raise GhosthandError(
                            "IO_ERROR",
                            f"Local file changed size during sync: {loc.local_path}",
                        )
                    hasher.update(chunk)
                    if (
                        remaining == len(chunk)
                        and hasher.hexdigest() != loc.sha256
                    ):
                        raise GhosthandError(
                            "IO_ERROR",
                            f"Local file changed content during sync: {loc.local_path}",
                        )
                    self.write_fn(chunk)
                    await drain_stream(self.stdin_stream)
                    self._touch_activity()
                    remaining -= len(chunk)
                    self.progress.bytes_transferred += len(chunk)
                    await self.progress.maybe_emit(rel, self.progress_chunk_interval)
        finally:
            with anyio.move_on_after(3, shield=True), suppress(OSError):
                await local_fh.aclose()

    async def _idle_watchdog(self) -> None:
        while True:
            remaining_idle = self.idle_timeout - (monotonic() - self.last_activity)
            if remaining_idle <= 0:
                raise GhosthandError(
                    "TIMEOUT",
                    "Remote sync receiver stalled with no transfer progress",
                )
            await asyncio.sleep(min(remaining_idle, 1.0))

    async def run(self) -> None:
        """Run writer, ACK reader and idle watchdog until the receiver reports DONE or one fails."""
        stdout_task: asyncio.Task[None] = asyncio.create_task(self._read_stdout())
        writer_task: asyncio.Task[None] = asyncio.create_task(self._write_frames())
        watchdog_task: asyncio.Task[None] = asyncio.create_task(self._idle_watchdog())
        try:
            done, _ = await asyncio.wait(
                (writer_task, stdout_task, watchdog_task),
                return_when=asyncio.FIRST_COMPLETED,
            )
            if watchdog_task in done:
                watchdog_exc = watchdog_task.exception()
                if watchdog_exc is not None:
                    raise watchdog_exc
            if stdout_task in done:
                stdout_exc = stdout_task.exception()
                if stdout_exc is not None:
                    if not writer_task.done():
                        writer_task.cancel()
                    with suppress(BaseException):
                        await writer_task
                    raise stdout_exc
                # Wait for writer to finish cleanly under the idle watchdog.
                done_w, _ = await asyncio.wait(
                    (writer_task, watchdog_task),
                    return_when=asyncio.FIRST_COMPLETED,
                )
                if watchdog_task in done_w:
                    wd_exc = watchdog_task.exception()
                    if wd_exc is not None:
                        raise wd_exc
                await writer_task
            else:
                writer_exc = writer_task.exception()
                if writer_exc is not None:
                    if _is_pipe_error(writer_exc) or isinstance(
                        writer_exc, asyncssh.Error
                    ):
                        # Receiver may have emitted an explicit ERR line right before closing stdin.
                        try:
                            await asyncio.wait_for(stdout_task, timeout=5.0)
                        except (GhosthandError, *RECONNECT_ERRORS):
                            raise
                        except Exception:  # noqa: BLE001, S110
                            pass
                        if isinstance(writer_exc, RECONNECT_ERRORS):
                            raise writer_exc
                        stderr_note = self.stderr_chunks.decode(
                            "utf-8", errors="replace"
                        ).strip()
                        suffix = f": {stderr_note}" if stderr_note else ""
                        raise GhosthandError(
                            "IO_ERROR",
                            f"Remote sync stream aborted ({type(writer_exc).__name__}){suffix}",
                        ) from writer_exc
                    # Local failure (e.g. file vanished/changed size): send EOF first so the remote receiver
                    # sees EOFError, cleans up its staged .tmp file, and exits cleanly before hard close.
                    await close_process(self.proc, graceful_eof=True)
                    if not stdout_task.done():
                        stdout_task.cancel()
                    with suppress(BaseException):
                        await stdout_task
                    raise writer_exc
                # Writer finished EOF frame; wait for receiver DONE/ERR under the idle watchdog.
                done_s, _ = await asyncio.wait(
                    (stdout_task, watchdog_task),
                    return_when=asyncio.FIRST_COMPLETED,
                )
                if watchdog_task in done_s:
                    wd_exc = watchdog_task.exception()
                    if wd_exc is not None:
                        raise wd_exc
                await stdout_task
        finally:
            for task in (watchdog_task, writer_task, stdout_task):
                if not task.done():
                    task.cancel()
            await asyncio.gather(
                watchdog_task, writer_task, stdout_task, return_exceptions=True
            )


async def stream_upload_bundle(
    connection: RemoteConnection,
    target_str: str,
    target_exists: bool,
    missing_dirs: list[str],
    created: list[str],
    updated: list[str],
    local_files: Mapping[str, SyncLocalEntry],
    *,
    chown: str | None,
    mode: int | None,
    total_transfer_bytes: int,
    started: float,
    handshake_timeout: float = _BUNDLE_HANDSHAKE_TIMEOUT,
    idle_timeout: float = _BUNDLE_IDLE_TIMEOUT,
    close_timeout: float = _BUNDLE_CLOSE_TIMEOUT,
    progress_chunk_interval: float = _PROGRESS_CHUNK_INTERVAL,
    progress_file_interval: float = _PROGRESS_FILE_INTERVAL,
) -> tuple[bool, int, int]:
    """Stream directories and files (created then updated) to a single remote python3 receiver.

    Returns (True, bytes_transferred, files_done) on success, or (False, 0, 0) if the receiver
    declined or could not start BEFORE emitting READY (zero remote mutations).
    """
    create_process_raw: Any = getattr(connection, "create_process", None)
    if not callable(create_process_raw):
        return False, 0, 0
    create_process = cast(Callable[..., Awaitable[Any]], create_process_raw)

    clean_path = getattr(connection, "clean_path", None)
    path_prefix = (
        f"PATH={shlex.quote(clean_path)} "
        if isinstance(clean_path, str) and clean_path
        else ""
    )
    cmd = (
        f"{path_prefix}/bin/sh -c {shlex.quote(_REMOTE_BUNDLE_SH)} "
        f"_ {shlex.quote(_linux_sync_b64())} {shlex.quote(target_str)} "
        f"{shlex.quote(chown or '')} {shlex.quote('' if mode is None else str(mode))}"
    )

    try:
        proc: Any = await create_process(cmd, request_pty=False, encoding=None)
    except RECONNECT_ERRORS:
        raise
    except (
        TypeError,
        NotImplementedError,
        AttributeError,
        asyncssh.ChannelOpenError,
        asyncssh.ProcessError,
        OSError,
    ):
        return False, 0, 0

    stderr_chunks = bytearray()

    async def _drain_stderr() -> None:
        stderr_stream: Any = getattr(proc, "stderr", None)
        read_raw: Any = getattr(stderr_stream, "read", None)
        if not callable(read_raw):
            return
        read_fn = cast(Callable[[int], Awaitable[Any]], read_raw)
        while True:
            try:
                chunk = await read_fn(4096)
            except Exception:  # noqa: BLE001
                return
            if not chunk:
                return
            raw = (
                chunk
                if isinstance(chunk, bytes)
                else str(chunk).encode("utf-8", errors="replace")
            )
            remaining_cap = _BUNDLE_MAX_STDERR_BYTES - len(stderr_chunks)
            if remaining_cap > 0:
                stderr_chunks.extend(raw[:remaining_cap])

    stdout_stream: Any = getattr(proc, "stdout", None)
    stdin_stream: Any = getattr(proc, "stdin", None)
    readline_raw: Any = getattr(stdout_stream, "readline", None)
    write_fn: Any = getattr(stdin_stream, "write", None)
    if not callable(readline_raw) or not callable(write_fn):
        await close_process(proc)
        return False, 0, 0
    readline_fn = cast(Callable[[], Awaitable[Any]], readline_raw)

    stderr_task: asyncio.Task[None] = asyncio.create_task(_drain_stderr())
    try:
        # Pre-write handshake: wait for READY\n (or explicit ERR {...}\n) with a bounded timeout before mutating anything.
        try:
            raw_ready = await asyncio.wait_for(
                readline_fn(), timeout=handshake_timeout
            )
        except RECONNECT_ERRORS:
            raise
        except (asyncio.TimeoutError, Exception):  # noqa: BLE001
            return False, 0, 0

        if not isinstance(raw_ready, bytes) or not raw_ready:
            return False, 0, 0
        ready_line = raw_ready.decode("utf-8", errors="replace").rstrip("\r\n")
        if ready_line.startswith("ERR "):
            raise _parse_bundle_err(ready_line[4:])
        if ready_line != "READY":
            return False, 0, 0

        # Handshake succeeded: from here on, any failure MUST fail loudly (never silently fall back).
        ordered_uploads: list[tuple[str, bool]] = [
            *((rel, True) for rel in created),
            *((rel, False) for rel in updated),
        ]
        files_total = len(ordered_uploads)
        progress = TransferProgress(
            total_bytes=total_transfer_bytes, files_total=files_total, started=started
        )
        transfer = _BundleTransfer(
            proc=proc,
            readline_fn=readline_fn,
            write_fn=write_fn,
            stdin_stream=stdin_stream,
            stderr_chunks=stderr_chunks,
            target_exists=target_exists,
            missing_dirs=missing_dirs,
            ordered_uploads=ordered_uploads,
            local_files=local_files,
            progress=progress,
            idle_timeout=idle_timeout,
            progress_chunk_interval=progress_chunk_interval,
            progress_file_interval=progress_file_interval,
            last_activity=monotonic(),
        )
        await transfer.run()
        done_files = transfer.done_files
        files_done = progress.files_done

        with suppress(asyncio.TimeoutError):
            await asyncio.wait_for(stderr_task, timeout=close_timeout)
        wait_closed: Any = getattr(proc, "wait_closed", None)
        if callable(wait_closed):
            try:
                await asyncio.wait_for(
                    cast(Awaitable[Any], wait_closed()),
                    timeout=close_timeout,
                )
            except asyncio.TimeoutError:
                if done_files != files_total or files_done != files_total:
                    raise GhosthandError(
                        "TIMEOUT",
                        "Remote sync receiver timed out while closing",
                    ) from None
        returncode = getattr(proc, "returncode", None)
        if (
            returncode not in (0, None)
            or done_files != files_total
            or files_done != files_total
        ):
            stderr_note = stderr_chunks.decode("utf-8", errors="replace").strip()
            detail = f": {stderr_note}" if stderr_note else ""
            raise GhosthandError(
                "IO_ERROR",
                f"Remote sync receiver failed (exit={returncode}, files={files_done}/{files_total}){detail}",
            )
        return True, progress.bytes_transferred, files_done
    finally:
        if not stderr_task.done():
            stderr_task.cancel()
        with suppress(BaseException):
            await stderr_task
        await close_process(proc)
