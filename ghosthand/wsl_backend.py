"""Windows WSL backend launching wsl.exe processes and managing the persistent wsl_fs.py RPC agent."""

from __future__ import annotations

import asyncio
import base64
import codecs
import errno
import functools
import json
import logging
import os
import shutil
import struct
import subprocess
from collections.abc import AsyncIterator
from contextlib import AbstractAsyncContextManager, asynccontextmanager, suppress
from dataclasses import dataclass
from pathlib import Path, PurePosixPath
from typing import Any
from uuid import uuid4

import anyio

from .errors import GhosthandError
from .exec_output import _is_peer_closed_pipe
from .settings import Settings

logger = logging.getLogger("ghosthand")

# Wire frame: [u32be meta_len][utf8 json meta][u32be payload_len][raw payload].
_HEADER = struct.Struct(">I")
_MAX_META_LEN = 16 * 1024 * 1024
# Probe standard Linux PATH (skipping Windows interop), require Python >= 3.9, and exec length-prefixed wsl_fs.py with -I.
_BOOTSTRAP = (
    "p=$(PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin "
    "command -v python3) || exit 127; "
    'exec "$p" -I -c '
    "'import sys; sys.exit(126) if sys.version_info < (3, 9) else None; "
    "n = int(sys.stdin.buffer.readline()); "
    'exec(compile(sys.stdin.buffer.read(n), "wsl_fs.py", "exec"), {"__name__": "__main__"})'
    "'"
)


@functools.lru_cache(maxsize=1)
def _wsl_fs_source() -> bytes:
    return Path(__file__).with_name("wsl_fs.py").read_bytes()


def find_wsl_exe() -> str:
    exe = shutil.which("wsl.exe")
    if exe is None and os.name == "nt":
        # 32-bit Python under WOW64 cannot see System32\wsl.exe; Sysnative bypasses redirection.
        candidate = (
            Path(os.environ.get("SystemRoot", r"C:\Windows")) / "Sysnative" / "wsl.exe"
        )
        if candidate.is_file():
            exe = str(candidate)
    if exe is None:
        raise GhosthandError(
            "CONNECTION_FAILED", "wsl.exe was not found on this Windows host"
        )
    return exe


def _wsl_env() -> dict[str, str]:
    # Strip WSLENV so host env vars do not leak into Linux; WSL_UTF8 requests UTF-8 diagnostics from wsl.exe.
    env = {key: value for key, value in os.environ.items() if key.upper() != "WSLENV"}
    env["WSL_UTF8"] = "1"
    return env


def _creationflags() -> int:
    # Prevent wsl.exe from flashing a console window when the MCP server runs detached.
    return getattr(subprocess, "CREATE_NO_WINDOW", 0) if os.name == "nt" else 0


def _wsl_args(wsl_exe: str, distro: str, user: str | None, *command: str) -> list[str]:
    args = [wsl_exe]
    if distro != "*":
        args.extend(("--distribution", distro))
    if user:
        args.extend(("--user", user))
    # --cd / avoids DrvFs cwd translation; --exec bypasses login shell startup scripts and noise.
    args.extend(("--cd", "/", "--exec", *command))
    return args


def decode_wsl_output(data: bytes) -> str:
    # Older or error-path wsl.exe prints UTF-16LE (often with BOM) despite WSL_UTF8=1.
    if b"\x00" in data:
        return data.decode("utf-16-le", errors="replace").lstrip("\ufeff")
    return data.decode("utf-8", errors="replace")


def classify_wsl_error(
    returncode: int | None,
    *diagnostics: bytes,
    explicit_user: bool = False,
) -> GhosthandError:
    text = "\n".join(
        part
        for chunk in diagnostics
        if chunk and (part := decode_wsl_output(chunk).strip())
    )
    lower = text.lower()
    if "WSL_E_DISTRO_NOT_FOUND" in text:
        return GhosthandError("CONFIG_INVALID", "Configured WSL distribution not found")
    if "WSL_E_DEFAULT_DISTRO_NOT_FOUND" in text:
        return GhosthandError(
            "CONFIG_INVALID", "No default WSL distribution is configured"
        )
    if "WSL_E_USER_NOT_FOUND" in text or (
        explicit_user
        and (
            "getpwnam(" in text
            or "getuid" in lower
            or "no such user" in lower
            or "user not found" in lower
        )
    ):
        return GhosthandError("CONFIG_INVALID", "Configured WSL user not found")
    if returncode == 127:
        return GhosthandError(
            "CONNECTION_FAILED", "WSL distribution does not have python3 installed"
        )
    if returncode == 126:
        return GhosthandError(
            "CONNECTION_FAILED", "WSL distribution requires Python 3.9 or newer"
        )
    if (
        "WSL_E_WSL_OPTIONAL_COMPONENT_REQUIRED" in text
        or "HCS_E_" in text
        or "Wsl/Service/" in text
    ):
        return GhosthandError(
            "CONNECTION_FAILED", "WSL service or optional component is unavailable"
        )
    # Linux exit codes are 0..255; out-of-range values (e.g. 0xFFFFFFFF / HRESULTs) come from wsl.exe itself.
    if returncode is not None and (returncode > 255 or returncode < 0):
        return GhosthandError(
            "CONNECTION_FAILED", "WSL runtime failed to start the target process"
        )
    return GhosthandError("CONNECTION_FAILED", "WSL connection or process failed")


def _raise_fs_error(meta: dict[str, Any]) -> None:
    kind = meta.get("error")
    message = str(meta.get("message") or "WSL file operation failed")
    if kind == "not_found":
        raise FileNotFoundError(message)
    if kind == "not_dir":
        raise NotADirectoryError(message)
    if kind == "exists":
        raise FileExistsError(message)
    if kind == "not_empty":
        raise OSError(errno.ENOTEMPTY, message)
    if kind == "permission":
        raise PermissionError(message)
    if kind == "unsupported":
        raise NotImplementedError(message)
    raise OSError(message)


async def _terminate_subprocess(
    proc: asyncio.subprocess.Process, *, close_stdin: bool = False
) -> None:
    # Shielded teardown: EOF stdin first so wsl_fs.py can exit cleanly, then hard-kill wsl.exe if it stalls.
    with anyio.CancelScope(shield=True):
        if close_stdin and proc.stdin is not None:
            with suppress(BrokenPipeError, ConnectionResetError, OSError):
                if proc.stdin.can_write_eof() and not proc.stdin.is_closing():
                    proc.stdin.write_eof()
            with suppress(OSError):
                proc.stdin.close()
            if proc.returncode is None:
                with suppress(asyncio.TimeoutError):
                    await asyncio.wait_for(proc.wait(), timeout=1.0)
        if proc.returncode is None:
            with suppress(ProcessLookupError):
                proc.kill()
            with suppress(asyncio.TimeoutError, OSError):
                await asyncio.wait_for(proc.wait(), timeout=3.0)


@dataclass(frozen=True)
class WSLFileAttrs:
    type: int
    size: int | None = None
    permissions: int | None = None
    uid: int | None = None
    gid: int | None = None
    user: str | None = None
    group: str | None = None
    mtime: float | int | None = None


def _attrs(meta: dict[str, Any]) -> WSLFileAttrs:
    raw_user = meta.get("user")
    raw_group = meta.get("group")
    return WSLFileAttrs(
        type=int(meta["type"]),
        size=meta.get("size"),
        permissions=meta.get("permissions"),
        uid=meta.get("uid"),
        gid=meta.get("gid"),
        user=raw_user if isinstance(raw_user, str) and raw_user else None,
        group=raw_group if isinstance(raw_group, str) and raw_group else None,
        mtime=meta.get("mtime"),
    )


@dataclass(frozen=True)
class WSLDirEntry:
    filename: bytes
    attrs: WSLFileAttrs


@dataclass(frozen=True)
class WSLCompletedProcess:
    exit_status: int | None
    stdout: str
    stderr: str


class _TextStreamWriter:
    def __init__(self, stream: asyncio.StreamWriter):
        self._stream = stream

    def write(self, data: str) -> None:
        if self._stream.is_closing():
            return
        with suppress(BrokenPipeError, ConnectionResetError, OSError):
            self._stream.write(data.encode("utf-8"))

    async def drain(self) -> None:
        if self._stream.is_closing():
            return
        try:
            await self._stream.drain()
        except OSError as exc:
            if not _is_peer_closed_pipe(exc):
                raise

    def write_eof(self) -> None:
        if self._stream.is_closing():
            return
        with suppress(BrokenPipeError, ConnectionResetError, OSError):
            if self._stream.can_write_eof():
                self._stream.write_eof()
        with suppress(BrokenPipeError, ConnectionResetError, OSError):
            self._stream.close()


class _TextStreamReader:
    """Incremental UTF-8 reader preserving multibyte chars across read(1) and read(N)."""

    def __init__(self, stream: asyncio.StreamReader, errors: str = "replace"):
        self._stream = stream
        self._decoder = codecs.getincrementaldecoder("utf-8")(errors)
        self._buffer = ""
        self._eof = False

    async def _fill(self, read_bytes: int = 8192) -> None:
        raw = await self._stream.read(read_bytes)
        if not raw:
            self._eof = True
            self._buffer += self._decoder.decode(b"", final=True)
            return
        self._buffer += self._decoder.decode(raw, final=False)

    async def read(self, size: int = -1) -> str:
        if size == 0:
            return ""
        if size < 0:
            while not self._eof:
                await self._fill(8192)
            chunk, self._buffer = self._buffer, ""
            return chunk
        while not self._buffer and not self._eof:
            # Cap read(1) readahead at 64B to limit extra buffering during byte-gated sudo handshakes.
            await self._fill(max(size, 4096) if size > 1 else 64)
        chunk, self._buffer = self._buffer[:size], self._buffer[size:]
        return chunk

    async def readline(self) -> str:
        while "\n" not in self._buffer and not self._eof:
            await self._fill(4096)
        newline = self._buffer.find("\n")
        if newline >= 0:
            end = newline + 1
            line, self._buffer = self._buffer[:end], self._buffer[end:]
            return line
        line, self._buffer = self._buffer, ""
        return line


class WSLProcess:
    def __init__(
        self,
        proc: asyncio.subprocess.Process,
        *,
        errors: str = "replace",
        explicit_user: bool = False,
    ):
        assert proc.stdin is not None
        assert proc.stdout is not None
        assert proc.stderr is not None
        self._proc = proc
        self._explicit_user = explicit_user
        self._closed = False
        self.stdin = _TextStreamWriter(proc.stdin)
        self.stdout = _TextStreamReader(proc.stdout, errors=errors)
        self.stderr = _TextStreamReader(proc.stderr, errors=errors)

    @property
    def returncode(self) -> int | None:
        return self._proc.returncode

    async def wait_closed(self) -> None:
        code = await self._proc.wait()
        # Distinguish wsl.exe runtime failures (outside 0..255) from intentional close() kills.
        if not self._closed and (code > 255 or code < 0):
            raise classify_wsl_error(code, explicit_user=self._explicit_user)

    def close(self) -> None:
        self._closed = True
        self.stdin.write_eof()
        if self._proc.returncode is None:
            with suppress(ProcessLookupError):
                self._proc.kill()

    async def aclose(self) -> None:
        self.close()
        await _terminate_subprocess(self._proc)


class _FrameProtocolError(Exception):
    def __init__(self, raw_prefix: bytes):
        super().__init__("Invalid frame from WSL file agent")
        self.raw_prefix = raw_prefix


class _WSLRemoteFile:
    def __init__(self, client: WSLFileClient, fh: int):
        self._client = client
        self._fh = fh

    async def read(self, size: int = -1, offset: int | None = None) -> bytes:
        req: dict[str, Any] = {"op": "read", "fh": self._fh, "size": size}
        if offset is not None:
            req["offset"] = offset
        _, payload = await self._client._rpc(req)
        return payload

    async def write(self, data: bytes) -> int:
        meta, _ = await self._client._rpc({"op": "write", "fh": self._fh}, data)
        return int(meta["written"])

    async def chmod(self, mode: int) -> None:
        await self._client._rpc({"op": "fchmod", "fh": self._fh, "mode": mode})

    async def chown(
        self, uid: int | None = None, gid: int | None = None
    ) -> None:
        await self._client._rpc(
            {"op": "fchown", "fh": self._fh, "uid": uid, "gid": gid}
        )


class _WSLScandir:
    """Async iterator over bounded or full WSL scandir results exposing agent-side skipped count."""

    def __init__(
        self, client: WSLFileClient, path: bytes, max_entries: int | None = None
    ):
        self._client = client
        self._path = path
        self._max_entries = max_entries
        self._items: list[WSLDirEntry] | None = None
        self._index = 0
        self.skipped_entries = 0

    def __aiter__(self) -> _WSLScandir:
        return self

    async def __anext__(self) -> WSLDirEntry:
        if self._items is None:
            req: dict[str, Any] = {"op": "scandir"}
            if self._max_entries is not None:
                req["max_entries"] = self._max_entries
            reply, _ = await self._client._rpc(req, self._path)
            self.skipped_entries = int(reply.get("skipped_entries", 0))
            self._items = [
                WSLDirEntry(
                    filename=base64.b64decode(item["name_b64"]),
                    attrs=_attrs(item),
                )
                for item in reply["entries"]
            ]
        if self._index >= len(self._items):
            raise StopAsyncIteration
        item = self._items[self._index]
        self._index += 1
        return item

    async def aclose(self) -> None:
        self._items = []
        self._index = 0


class WSLFileClient:
    """Async RPC client talking to the persistent wsl_fs.py agent over stdio pipes."""

    def __init__(self, proc: asyncio.subprocess.Process):
        assert proc.stdin is not None
        assert proc.stdout is not None
        assert proc.stderr is not None
        self._proc = proc
        self._stdin = proc.stdin
        self._stdout = proc.stdout
        self._stderr = proc.stderr
        # Serializes request/response framing on the single stdio pipe pair.
        self._lock = asyncio.Lock()
        self._closed = False
        self._broken = False

    def is_closed(self) -> bool:
        return self._closed or self._broken or self._proc.returncode is not None

    async def _read_frame(self) -> tuple[dict[str, Any], bytes]:
        try:
            raw_meta_len = await self._stdout.readexactly(4)
        except asyncio.IncompleteReadError as exc:
            raise _FrameProtocolError(exc.partial) from exc
        (meta_len,) = _HEADER.unpack(raw_meta_len)
        if meta_len > _MAX_META_LEN:
            raise _FrameProtocolError(raw_meta_len)
        try:
            raw_meta = await self._stdout.readexactly(meta_len)
            raw_payload_len = await self._stdout.readexactly(4)
            (payload_len,) = _HEADER.unpack(raw_payload_len)
            payload = await self._stdout.readexactly(payload_len)
        except asyncio.IncompleteReadError as exc:
            raise _FrameProtocolError(raw_meta_len + exc.partial) from exc
        try:
            meta = json.loads(raw_meta.decode("utf-8"))
        except (UnicodeDecodeError, ValueError) as exc:
            raise _FrameProtocolError(raw_meta_len + raw_meta) from exc
        if not isinstance(meta, dict):
            raise _FrameProtocolError(raw_meta_len + raw_meta)
        return meta, payload

    async def _send_and_recv(
        self, meta: dict[str, Any], payload: bytes = b""
    ) -> tuple[dict[str, Any], bytes]:
        raw_meta = json.dumps(meta, separators=(",", ":")).encode("utf-8")
        self._stdin.write(
            _HEADER.pack(len(raw_meta))
            + raw_meta
            + _HEADER.pack(len(payload))
            + payload
        )
        await self._stdin.drain()
        return await self._read_frame()

    async def _rpc(
        self, meta: dict[str, Any], payload: bytes = b""
    ) -> tuple[dict[str, Any], bytes]:
        async with self._lock:
            if self.is_closed():
                raise ConnectionResetError("WSL file agent is closed")
            try:
                reply, data = await self._send_and_recv(meta, payload)
            except asyncio.CancelledError:
                # Mid-flight cancel leaves unread reply bytes on the pipe; mark broken and kill to prevent desync.
                self._broken = True
                self.exit()
                raise
            except (
                _FrameProtocolError,
                BrokenPipeError,
                ConnectionError,
                OSError,
            ) as exc:
                # Surface framing/pipe failure as ConnectionResetError so SSHProject tears down and reconnects.
                self._broken = True
                self.exit()
                raise ConnectionResetError("WSL file agent disconnected") from exc
        if "error" in reply:
            _raise_fs_error(reply)
        return reply, data

    async def hello(self, root: str) -> dict[str, Any]:
        # Caller handles framing errors directly so pre-handshake wsl.exe diagnostics can be classified.
        async with self._lock:
            reply, _ = await self._send_and_recv({"op": "hello", "root": root})
        if "error" in reply:
            _raise_fs_error(reply)
        return reply

    async def realpath(self, path: str) -> str:
        reply, _ = await self._rpc({"op": "realpath", "path": path})
        return str(reply["path"])

    async def isdir(self, path: str) -> bool:
        reply, _ = await self._rpc({"op": "isdir", "path": path})
        return bool(reply["value"])

    async def isfile(self, path: str) -> bool:
        reply, _ = await self._rpc({"op": "isfile", "path": path})
        return bool(reply["value"])

    async def stat(self, path: str) -> WSLFileAttrs:
        reply, _ = await self._rpc({"op": "stat", "path": path})
        return _attrs(reply)

    async def lstat(self, path: str) -> WSLFileAttrs:
        reply, _ = await self._rpc({"op": "lstat", "path": path})
        return _attrs(reply)

    async def readlink(self, path: str) -> str:
        reply, _ = await self._rpc({"op": "readlink", "path": path})
        return str(reply["target"])

    async def mkdir(self, path: str) -> None:
        await self._rpc({"op": "mkdir", "path": path})

    async def rmdir(self, path: str) -> None:
        await self._rpc({"op": "rmdir", "path": path})

    def scandir(
        self, path: bytes, max_entries: int | None = None
    ) -> _WSLScandir:
        return _WSLScandir(self, path, max_entries=max_entries)

    def open(
        self,
        path: str,
        mode: str = "rb",
        *,
        attrs: Any = None,
        encoding: str | None = None,
    ) -> AbstractAsyncContextManager[_WSLRemoteFile]:
        _ = encoding
        permissions = getattr(attrs, "permissions", None)

        @asynccontextmanager
        async def _context() -> AsyncIterator[_WSLRemoteFile]:
            req: dict[str, Any] = {"op": "open", "path": path, "mode": mode}
            if permissions is not None:
                req["permissions"] = int(permissions)
            reply, _ = await self._rpc(req)
            fh = int(reply["fh"])
            try:
                yield _WSLRemoteFile(self, fh)
            finally:
                # Shield close_fh so cancellation during file I/O does not leak fds in the persistent agent.
                if not self.is_closed():
                    with anyio.CancelScope(shield=True), suppress(Exception):
                        await self._rpc({"op": "close_fh", "fh": fh})

        return _context()

    async def chmod(self, path: str, mode: int) -> None:
        await self._rpc({"op": "chmod", "path": path, "mode": mode})

    async def chown(
        self, path: str, uid: int | None = None, gid: int | None = None
    ) -> None:
        await self._rpc({"op": "chown", "path": path, "uid": uid, "gid": gid})

    async def link(self, oldpath: str, newpath: str) -> None:
        await self._rpc({"op": "link", "src": oldpath, "dst": newpath})

    async def rename(self, oldpath: str, newpath: str) -> None:
        await self._rpc({"op": "rename", "src": oldpath, "dst": newpath})

    async def posix_rename(self, oldpath: str, newpath: str) -> None:
        await self._rpc({"op": "posix_rename", "src": oldpath, "dst": newpath})

    async def remove(self, path: str) -> None:
        await self._rpc({"op": "remove", "path": path})

    def exit(self) -> None:
        self._closed = True
        with suppress(BrokenPipeError, ConnectionResetError, OSError):
            if self._stdin.can_write_eof() and not self._stdin.is_closing():
                self._stdin.write_eof()
        with suppress(OSError):
            self._stdin.close()
        if self._broken and self._proc.returncode is None:
            with suppress(ProcessLookupError):
                self._proc.kill()

    async def wait_closed(self) -> None:
        self._closed = True
        await _terminate_subprocess(self._proc, close_stdin=not self._broken)


class WSLConnection:
    """Process and job launcher targeting a local WSL distribution."""

    def __init__(
        self,
        wsl_exe: str,
        distro: str,
        user: str | None,
        file_client: WSLFileClient,
        *,
        resolved_distro: str,
        resolved_user: str,
        resolved_uid: int,
        clean_path: str,
        drvfs_mounts: tuple[str, ...],
    ):
        self._wsl_exe = wsl_exe
        self._distro = distro
        self._user = user
        self._file_client = file_client
        self._closed = False
        self.resolved_distro = resolved_distro
        self.resolved_user = resolved_user
        self.resolved_uid = resolved_uid
        self.clean_path = clean_path
        self.drvfs_mounts = drvfs_mounts

    def is_closed(self) -> bool:
        return self._closed or self._file_client.is_closed()

    def close(self) -> None:
        self._closed = True
        self._file_client.exit()

    async def wait_closed(self) -> None:
        self._closed = True
        await self._file_client.wait_closed()

    async def create_process(
        self,
        command: str,
        *,
        request_pty: bool = False,
        encoding: str = "utf-8",
        errors: str = "replace",
    ) -> WSLProcess:
        _ = request_pty, encoding
        # Emit a per-process marker so pre-exec wsl.exe warnings never pollute Linux stderr.
        sentinel = f"GH-WSL-START-{uuid4().hex}"
        sentinel_line = f"{sentinel}\n".encode("ascii")
        args = _wsl_args(
            self._wsl_exe,
            self._distro,
            self._user,
            "/bin/sh",
            "-c",
            'printf "\\n%s\\n" "$1" >&2; exec /bin/sh -c "$2"',
            "_",
            sentinel,
            command,
        )
        try:
            proc = await asyncio.create_subprocess_exec(
                *args,
                stdin=asyncio.subprocess.PIPE,
                stdout=asyncio.subprocess.PIPE,
                stderr=asyncio.subprocess.PIPE,
                env=_wsl_env(),
                creationflags=_creationflags(),
            )
        except OSError as exc:
            raise GhosthandError(
                "CONNECTION_FAILED", "Failed to launch wsl.exe"
            ) from exc
        assert proc.stderr is not None
        assert proc.stdout is not None
        pre_stderr = bytearray()
        try:
            while True:
                try:
                    line = await proc.stderr.readline()
                except ValueError as exc:
                    raise GhosthandError(
                        "CONNECTION_FAILED",
                        "WSL process emitted an oversized pre-startup diagnostic line",
                    ) from exc
                if not line:
                    rest_out = await proc.stdout.read()
                    await proc.wait()
                    raise classify_wsl_error(
                        proc.returncode,
                        rest_out,
                        bytes(pre_stderr),
                        explicit_user=bool(self._user),
                    )
                if line == sentinel_line or line.rstrip(b"\r\n") == sentinel.encode(
                    "ascii"
                ):
                    break
                if len(pre_stderr) < 65536:
                    pre_stderr.extend(line[: 65536 - len(pre_stderr)])
        except BaseException:
            await _terminate_subprocess(proc)
            raise
        return WSLProcess(proc, errors=errors, explicit_user=bool(self._user))

    async def run(
        self,
        command: str,
        *,
        input: str | None = None,
        encoding: str = "utf-8",
        timeout: float | None = None,
    ) -> WSLCompletedProcess:
        _ = encoding
        # Strip DrvFs/Windows PATH entries so helper commands (e.g. python3) never invoke Windows .exe stubs.
        args = _wsl_args(
            self._wsl_exe,
            self._distro,
            self._user,
            "/usr/bin/env",
            f"PATH={self.clean_path}",
            "/bin/sh",
            "-c",
            command,
        )
        try:
            proc = await asyncio.create_subprocess_exec(
                *args,
                stdin=asyncio.subprocess.PIPE,
                stdout=asyncio.subprocess.PIPE,
                stderr=asyncio.subprocess.PIPE,
                env=_wsl_env(),
                creationflags=_creationflags(),
            )
        except OSError as exc:
            raise GhosthandError(
                "CONNECTION_FAILED", "Failed to launch wsl.exe"
            ) from exc
        payload = input.encode("utf-8") if input is not None else None
        try:
            coro = proc.communicate(payload)
            stdout, stderr = (
                await asyncio.wait_for(coro, timeout=timeout)
                if timeout is not None
                else await coro
            )
        except BaseException:
            await _terminate_subprocess(proc)
            raise
        code = proc.returncode
        if code is not None and (code > 255 or code < 0):
            raise classify_wsl_error(
                code, stdout, stderr, explicit_user=bool(self._user)
            )
        return WSLCompletedProcess(
            exit_status=code,
            stdout=stdout.decode("utf-8", errors="replace"),
            stderr=stderr.decode("utf-8", errors="replace"),
        )


async def open_wsl_session(
    settings: Settings,
) -> tuple[WSLConnection, WSLFileClient, PurePosixPath]:
    assert settings.wsl_distro is not None
    wsl_exe = find_wsl_exe()
    source = _wsl_fs_source()
    args = _wsl_args(
        wsl_exe,
        settings.wsl_distro,
        settings.wsl_user,
        "/bin/sh",
        "-c",
        _BOOTSTRAP,
    )
    logger.info(
        "Opening WSL session for %s",
        settings.target,
    )
    try:
        proc = await asyncio.create_subprocess_exec(
            *args,
            stdin=asyncio.subprocess.PIPE,
            stdout=asyncio.subprocess.PIPE,
            stderr=asyncio.subprocess.PIPE,
            env=_wsl_env(),
            creationflags=_creationflags(),
        )
    except OSError as exc:
        raise GhosthandError("CONNECTION_FAILED", "Failed to launch wsl.exe") from exc

    assert proc.stdin is not None
    assert proc.stdout is not None
    assert proc.stderr is not None
    client = WSLFileClient(proc)
    try:
        proc.stdin.write(f"{len(source)}\n".encode("ascii") + source)
        # Ignore early pipe close if wsl.exe/bootstrap exited before reading source; hello() gathers diagnostics.
        with suppress(BrokenPipeError, ConnectionResetError):
            await proc.stdin.drain()
        hello = await asyncio.wait_for(client.hello(str(settings.root)), timeout=15)
    except (_FrameProtocolError, BrokenPipeError, ConnectionError, OSError) as exc:
        # Prepend raw_prefix because wsl.exe error text was partially consumed while expecting a 4-byte frame header.
        raw_prefix = exc.raw_prefix if isinstance(exc, _FrameProtocolError) else b""
        with suppress(OSError):
            proc.stdin.close()
        rest_out = b""
        rest_err = b""
        with suppress(asyncio.TimeoutError, OSError):
            rest_out = await asyncio.wait_for(proc.stdout.read(), timeout=2)
        with suppress(asyncio.TimeoutError, OSError):
            rest_err = await asyncio.wait_for(proc.stderr.read(), timeout=2)
        with suppress(asyncio.TimeoutError, OSError):
            await asyncio.wait_for(proc.wait(), timeout=2)
        await _terminate_subprocess(proc)
        raise classify_wsl_error(
            proc.returncode,
            raw_prefix + rest_out,
            rest_err,
            explicit_user=bool(settings.wsl_user),
        ) from exc
    except BaseException:
        await _terminate_subprocess(proc)
        raise

    root = PurePosixPath(str(hello["root"]))
    if not root.is_absolute() or not bool(hello.get("root_isdir")):
        await client.wait_closed()
        raise GhosthandError(
            "PATH_NOT_FOUND", "REMOTE_PROJECT_ROOT must resolve to a directory"
        )

    resolved_distro = str(hello.get("distro") or "") or (
        settings.wsl_distro if settings.wsl_distro != "*" else "default"
    )
    resolved_user = str(hello.get("user") or "") or settings.wsl_user or "unknown"
    resolved_uid = int(hello.get("uid", -1))
    clean_path = str(hello.get("clean_path") or "")
    drvfs_mounts = tuple(str(m) for m in hello.get("drvfs_mounts", ()))

    connection = WSLConnection(
        wsl_exe,
        settings.wsl_distro,
        settings.wsl_user,
        client,
        resolved_distro=resolved_distro,
        resolved_user=resolved_user,
        resolved_uid=resolved_uid,
        clean_path=clean_path,
        drvfs_mounts=drvfs_mounts,
    )
    return connection, client, root
