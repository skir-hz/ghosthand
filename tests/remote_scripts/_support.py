"""Shared helpers for the remote helper-script tests (Python 3.8+ stdlib only)."""

from __future__ import annotations

import contextlib
import json
import os
import struct
import subprocess
import sys
import tempfile
import threading
import unittest
from collections.abc import Iterator
from pathlib import Path
from types import ModuleType, SimpleNamespace
from typing import Any, BinaryIO, final
from unittest import mock

SCRIPTS_DIR = Path(__file__).resolve().parents[2] / "internal" / "embedassets" / "scripts"
PROCESS_TIMEOUT = 30
IS_POSIX = os.name == "posix"
IS_LINUX = sys.platform.startswith("linux")

_LEN = struct.Struct(">I")


def load_script(name: str) -> ModuleType:
    """Execute a helper script as a fresh module without leaving a __pycache__ in the embed tree."""
    path = SCRIPTS_DIR / f"{name}.py"
    module = ModuleType(name)
    module.__file__ = str(path)
    exec(compile(path.read_bytes(), str(path), "exec"), module.__dict__)  # noqa: S102
    return module


@contextlib.contextmanager
def missing_attr(target: Any, name: str) -> Iterator[None]:
    """Remove an attribute for the duration of the block (no-op when it is already absent)."""
    if not hasattr(target, name):
        yield
        return
    original = getattr(target, name)
    delattr(target, name)
    try:
        yield
    finally:
        setattr(target, name, original)


@contextlib.contextmanager
def fake_stdio(stdin: BinaryIO, stdout: BinaryIO) -> Iterator[None]:
    with contextlib.ExitStack() as stack:
        stack.enter_context(mock.patch.object(sys, "stdin", SimpleNamespace(buffer=stdin)))
        stack.enter_context(mock.patch.object(sys, "stdout", SimpleNamespace(buffer=stdout)))
        yield


class TempDirTestCase(unittest.TestCase):
    """Provides self.tmp, a symlink-free temporary directory removed after each test."""

    def setUp(self) -> None:
        holder = tempfile.TemporaryDirectory()
        self.addCleanup(holder.cleanup)
        self.tmp = Path(holder.name).resolve()


def spawn_script(name: str, *args: str) -> subprocess.Popen[bytes]:
    return subprocess.Popen(
        [sys.executable, "-I", str(SCRIPTS_DIR / f"{name}.py"), *args],
        stdin=subprocess.PIPE,
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
    )


def pack_wsl_frame(meta: dict[str, Any], payload: bytes = b"") -> bytes:
    raw = json.dumps(meta, separators=(",", ":")).encode("utf-8")
    return _LEN.pack(len(raw)) + raw + _LEN.pack(len(payload)) + payload


def pack_sync_frame(header: dict[str, Any], payload: bytes = b"") -> bytes:
    raw = json.dumps(header).encode("utf-8")
    return _LEN.pack(len(raw)) + raw + payload


SYNC_END = _LEN.pack(0)


class RemoteError(Exception):
    def __init__(self, reply: dict[str, Any]) -> None:
        super().__init__(f"{reply.get('error')}: {reply.get('message')}")
        self.kind = reply.get("error")


@final
class WslFsClient:
    """Minimal synchronous client for the wsl_fs.py frame protocol, backed by a real subprocess."""

    def __init__(self) -> None:
        self.proc = spawn_script("wsl_fs")
        assert self.proc.stdin is not None and self.proc.stdout is not None
        self._stdin = self.proc.stdin
        self._stdout = self.proc.stdout
        # A hung helper must fail the test through EOF instead of blocking the whole run.
        self._watchdog = threading.Timer(PROCESS_TIMEOUT, self.proc.kill)
        self._watchdog.daemon = True
        self._watchdog.start()
        self._closed = False
        self._stderr = b""

    def __enter__(self) -> WslFsClient:
        return self

    def __exit__(self, *_exc: object) -> None:
        self.close()

    def close(self) -> tuple[int | None, bytes]:
        """Send EOF and return (exit code, stderr); repeated calls return the same result."""
        if not self._closed:
            self._closed = True
            try:
                _out, self._stderr = self.proc.communicate(timeout=PROCESS_TIMEOUT)
            finally:
                self._watchdog.cancel()
        return self.proc.returncode, self._stderr

    def _read(self, count: int) -> bytes:
        data = self._stdout.read(count)
        if len(data) != count:
            raise EOFError("wsl_fs.py closed its stdout mid-frame")
        return data

    def call_raw(
        self, op: str, payload: bytes = b"", **fields: Any
    ) -> tuple[dict[str, Any], bytes]:
        self._stdin.write(pack_wsl_frame({"op": op, **fields}, payload))
        self._stdin.flush()
        meta = json.loads(self._read(_LEN.unpack(self._read(4))[0]))
        data = self._read(_LEN.unpack(self._read(4))[0])
        if not meta.get("ok"):
            raise RemoteError(meta)
        return meta, data

    def call(self, op: str, payload: bytes = b"", **fields: Any) -> dict[str, Any]:
        return self.call_raw(op, payload, **fields)[0]
