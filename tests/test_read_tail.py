# pyright: standard
import asyncio
import json
import sys
from contextlib import asynccontextmanager
from dataclasses import replace
from pathlib import Path, PurePosixPath
from types import SimpleNamespace
from typing import Any, cast

import asyncssh
import pytest
from asyncssh.constants import (
    FILEXFER_TYPE_DIRECTORY,
    FILEXFER_TYPE_FIFO,
    FILEXFER_TYPE_REGULAR,
)
from mcp.types import CallToolResult, TextContent

from ghosthand import cli, remote_files, wsl_fs
from ghosthand.daemon import _arguments
from ghosthand.errors import GhosthandError
from ghosthand.mcp_server import create_server
from ghosthand.project import SSHProject
from ghosthand.settings import Settings
from ghosthand.wsl_backend import WSLFileClient


class _SeekableBytesFile:
    """In-memory RemoteFile supporting offset reads and recording read calls."""

    def __init__(self, data: bytes):
        self._data = data
        self._pos = 0
        self.reads: list[tuple[int, int | None]] = []

    async def read(self, size: int = -1, offset: int | None = None) -> bytes:
        self.reads.append((size, offset))
        if offset is not None:
            self._pos = offset
        if size < 0:
            chunk = self._data[self._pos :]
        else:
            chunk = self._data[self._pos : self._pos + size]
        self._pos += len(chunk)
        return chunk


class _VirtualHugeFile:
    """Sparse virtual file (> 32 MiB) backed by a prefix pattern and explicit tail bytes."""

    def __init__(self, prefix_size: int, tail_data: bytes, fill_byte: bytes = b"x"):
        assert len(fill_byte) == 1
        self.prefix_size = prefix_size
        self.tail_data = tail_data
        self.fill_byte = fill_byte
        self.total_size = prefix_size + len(tail_data)
        self.reads: list[tuple[int, int | None]] = []

    async def read(self, size: int = -1, offset: int | None = None) -> bytes:
        self.reads.append((size, offset))
        pos = 0 if offset is None else offset
        if pos >= self.total_size:
            return b""
        end = self.total_size if size < 0 else min(self.total_size, pos + size)
        parts: list[bytes] = []
        if pos < self.prefix_size:
            fill_end = min(end, self.prefix_size)
            parts.append(self.fill_byte * (fill_end - pos))
            pos = fill_end
        if pos < end:
            tail_start = pos - self.prefix_size
            tail_end = end - self.prefix_size
            parts.append(self.tail_data[tail_start:tail_end])
        return b"".join(parts)


def _mount_seekable(sftp, remote_root: str, data: bytes, *, file_type: int = FILEXFER_TYPE_REGULAR):
    reader = _SeekableBytesFile(data)

    @asynccontextmanager
    async def open_file(path, mode="rb", **kwargs):
        assert mode == "rb"
        yield reader

    sftp.open.side_effect = open_file
    sftp.stat.side_effect = lambda path: (
        asyncssh.SFTPAttrs(type=FILEXFER_TYPE_DIRECTORY)
        if path == remote_root
        else asyncssh.SFTPAttrs(type=file_type, size=len(data))
    )
    return reader


def _mount_virtual(sftp, remote_root: str, virtual: _VirtualHugeFile):
    @asynccontextmanager
    async def open_file(path, mode="rb", **kwargs):
        assert mode == "rb"
        yield virtual

    sftp.open.side_effect = open_file
    sftp.stat.side_effect = lambda path: (
        asyncssh.SFTPAttrs(type=FILEXFER_TYPE_DIRECTORY)
        if path == remote_root
        else asyncssh.SFTPAttrs(type=FILEXFER_TYPE_REGULAR, size=virtual.total_size)
    )


class _FakeCliRequest:
    def __init__(self, monkeypatch, result=None):
        self.calls: list[dict] = []
        self.result = result
        monkeypatch.setattr(cli, "request", self)

    def __call__(self, action, params=None, *, project_dir=None, start=True, on_event=None):
        self.calls.append({"action": action, "params": params, "project_dir": project_dir})
        if isinstance(self.result, Exception):
            raise self.result
        return self.result


async def test_tail_lines_small_and_no_trailing_newline(remote, remote_root):
    project, _, _, sftp = remote
    data = b"line1\nline2\nline3\n"
    _mount_seekable(sftp, remote_root, data)

    r1 = await project.ssh_read_file("app.log", tail_lines=2)
    assert r1["mode"] == "tail"
    assert r1["content"] == "line2\nline3\n"
    assert r1["content_truncated"] is False
    assert r1["file_size"] == len(data)
    assert r1["byte_offset"] == 6
    assert r1["bytes_read"] == 12
    assert r1["lines_returned"] == 2
    assert r1["eol"] == "lf"
    assert r1["sha256"] is None
    assert r1["tail_lines"] == 2
    assert "tail_bytes" not in r1

    # Requesting more lines than file has returns full file from byte 0.
    r_all = await project.ssh_read_file("app.log", tail_lines=10)
    assert r_all["content"] == "line1\nline2\nline3\n"
    assert r_all["byte_offset"] == 0
    assert r_all["bytes_read"] == len(data)
    assert r_all["lines_returned"] == 3
    assert r_all["content_truncated"] is False

    # File without trailing newline.
    no_nl = b"alpha\nbeta\ngamma"
    _mount_seekable(sftp, remote_root, no_nl)
    r_last1 = await project.ssh_read_file("no_nl.log", tail_lines=1)
    assert r_last1["content"] == "gamma"
    assert r_last1["byte_offset"] == 11
    assert r_last1["bytes_read"] == 5
    assert r_last1["lines_returned"] == 1
    assert r_last1["eol"] == "none"

    r_last2 = await project.ssh_read_file("no_nl.log", tail_lines=2)
    assert r_last2["content"] == "beta\ngamma"
    assert r_last2["byte_offset"] == 6
    assert r_last2["lines_returned"] == 2
    assert r_last2["eol"] == "lf"


async def test_tail_empty_file_and_single_newlines(remote, remote_root):
    project, _, _, sftp = remote
    reader = _mount_seekable(sftp, remote_root, b"")

    for kwargs, key in (({"tail_lines": 5}, "tail_lines"), ({"tail_bytes": 100}, "tail_bytes")):
        res = await project.ssh_read_file("empty.log", **kwargs)
        assert res["mode"] == "tail"
        assert res["content"] == ""
        assert res["content_truncated"] is False
        assert res["file_size"] == 0
        assert res["byte_offset"] == 0
        assert res["bytes_read"] == 0
        assert res["lines_returned"] == 0
        assert res["eol"] == "none"
        assert res["sha256"] is None
        assert res[key] == kwargs[key]
    assert reader.reads == []

    # File consisting solely of newlines.
    _mount_seekable(sftp, remote_root, b"\n\n")
    r_nl1 = await project.ssh_read_file("nl.log", tail_lines=1)
    assert r_nl1["content"] == "\n"
    assert r_nl1["byte_offset"] == 1
    assert r_nl1["lines_returned"] == 1

    r_nl2 = await project.ssh_read_file("nl.log", tail_lines=2)
    assert r_nl2["content"] == "\n\n"
    assert r_nl2["byte_offset"] == 0
    assert r_nl2["lines_returned"] == 2


async def test_tail_eol_crlf_and_mixed_and_bom(remote, remote_root):
    project, _, _, sftp = remote
    _mount_seekable(sftp, remote_root, b"\xef\xbb\xbfone\r\ntwo\r\nthree\r\n")

    r_crlf = await project.ssh_read_file("win.log", tail_lines=2)
    assert r_crlf["content"] == "two\r\nthree\r\n"
    assert r_crlf["eol"] == "crlf"
    assert r_crlf["lines_returned"] == 2

    # BOM stripped only when byte_offset == 0.
    r_full = await project.ssh_read_file("win.log", tail_lines=10)
    assert r_full["content"] == "one\r\ntwo\r\nthree\r\n"
    assert r_full["byte_offset"] == 0
    assert r_full["eol"] == "crlf"

    # Literal U+FEFF inside file at byte_offset > 0 must NOT be stripped.
    _mount_seekable(sftp, remote_root, b"head\n\xef\xbb\xbfmid\n")
    r_mid = await project.ssh_read_file("mid.log", tail_lines=1)
    assert r_mid["byte_offset"] == 5
    assert r_mid["content"] == "\ufeffmid\n"

    # Mixed EOL detection.
    _mount_seekable(sftp, remote_root, b"a\r\nb\nc\r\n")
    r_mixed = await project.ssh_read_file("mixed.log", tail_lines=3)
    assert r_mixed["eol"] == "mixed"


async def test_tail_bytes_utf8_boundary_and_invalid_utf8(remote, remote_root):
    project, _, _, sftp = remote
    # "a" (1) + "中" (3: e4 b8 ad) + "文" (3: e6 96 87) + "🙂" (4: f0 9f 99 82) + "\n" (1) = 12 bytes
    data = "a中文🙂\n".encode()
    assert len(data) == 12
    _mount_seekable(sftp, remote_root, data)

    # Seek lands inside "中" at byte 2 (0xb8, 0xad are 2 continuation bytes).
    res = await project.ssh_read_file("utf8.log", tail_bytes=10)
    assert res["content"] == "文🙂\n"
    assert "\ufffd" not in res["content"]
    assert res["byte_offset"] == 4
    assert res["bytes_read"] == 8
    assert res["tail_bytes"] == 10

    # Seek lands inside 4-byte emoji at byte 8 (3 continuation bytes: 0x9f, 0x99, 0x82).
    res_emoji = await project.ssh_read_file("utf8.log", tail_bytes=4)
    assert res_emoji["content"] == "\n"
    assert "\ufffd" not in res_emoji["content"]
    assert res_emoji["byte_offset"] == 11
    assert res_emoji["bytes_read"] == 1

    # Invalid UTF-8 bytes are tolerated (replaced with U+FFFD), not rejected.
    _mount_seekable(sftp, remote_root, b"ok\n\xff\xfeend\n")
    res_bad = await project.ssh_read_file("bad.log", tail_lines=1)
    assert res_bad["content"] == "\ufffd\ufffdend\n"
    assert res_bad["lines_returned"] == 1


async def test_tail_rejects_binary_directory_and_non_regular(remote, remote_root, monkeypatch):
    project, _, _, sftp = remote
    monkeypatch.setattr(remote_files, "_SFTP_READ_SIZE", 8)

    # NUL byte rejected in tail_bytes and multi-chunk tail_lines.
    _mount_seekable(sftp, remote_root, b"line1\x00bad\nline2\nline3\n")
    with pytest.raises(GhosthandError) as err1:
        await project.ssh_read_file("bin.log", tail_lines=3)
    assert err1.value.error_code == "BINARY_FILE"

    with pytest.raises(GhosthandError) as err2:
        await project.ssh_read_file("bin.log", tail_bytes=20)
    assert err2.value.error_code == "BINARY_FILE"

    # Directory -> IS_A_DIRECTORY.
    _mount_seekable(sftp, remote_root, b"", file_type=FILEXFER_TYPE_DIRECTORY)
    with pytest.raises(GhosthandError) as dir_err:
        await project.ssh_read_file("subdir", tail_lines=5)
    assert dir_err.value.error_code == "IS_A_DIRECTORY"

    # Non-regular file -> PATH_NOT_FOUND.
    _mount_seekable(sftp, remote_root, b"", file_type=FILEXFER_TYPE_FIFO)
    with pytest.raises(GhosthandError) as fifo_err:
        await project.ssh_read_file("pipe", tail_bytes=10)
    assert fifo_err.value.error_code == "PATH_NOT_FOUND"


async def test_tail_multichunk_backward_scan_and_scan_cap(remote, remote_root, monkeypatch):
    project, _, _, sftp = remote
    monkeypatch.setattr(remote_files, "_SFTP_READ_SIZE", 3)
    _mount_seekable(sftp, remote_root, b"aa\nbb\ncc\n")

    res = await project.ssh_read_file("chunked.log", tail_lines=2)
    assert res["content"] == "bb\ncc\n"
    assert res["byte_offset"] == 3
    assert res["bytes_read"] == 6
    assert res["lines_returned"] == 2
    assert res["content_truncated"] is False

    # Hitting MAX_TAIL_SCAN_BYTES marks content_truncated=True and skips leading UTF-8 continuation bytes.
    monkeypatch.setattr(remote_files, "MAX_TAIL_SCAN_BYTES", 8)
    monkeypatch.setattr(remote_files, "_SFTP_READ_SIZE", 4)
    # "prefix" (6) + "中" (3: e4 b8 ad) + "tail\n" (5) = 14 bytes; scan_floor = 6 -> lands on e4? Make it 7!
    # "prefix!" (7) + "中" (3: 7,8,9) + "tail1\n" (6) = 16 bytes -> scan_floor = 8 (continuation 0xb8, 0xad).
    payload = "prefix!中tail1\n".encode()
    assert len(payload) == 16
    _mount_seekable(sftp, remote_root, payload)
    capped = await project.ssh_read_file("long.log", tail_lines=5)
    assert capped["content_truncated"] is True
    assert capped["content"] == "tail1\n"
    assert "\ufffd" not in capped["content"]
    assert capped["byte_offset"] == 10
    assert capped["bytes_read"] == 6


async def test_tail_succeeds_on_huge_file_over_32_mib(remote, remote_root):
    project, _, _, sftp = remote
    prefix_size = 40 * 1024 * 1024  # 40 MiB (> 32 MiB MAX_FILE_BYTES)
    tail_bytes = b"\nlast-3\nlast-2\nlast-1\n"
    virtual = _VirtualHugeFile(prefix_size, tail_bytes)
    _mount_virtual(sftp, remote_root, virtual)

    # Normal read still raises FILE_TOO_LARGE without opening the file.
    with pytest.raises(GhosthandError) as normal_err:
        await project.ssh_read_file("huge.log")
    assert normal_err.value.error_code == "FILE_TOO_LARGE"
    assert virtual.reads == []

    # tail_lines reads only from the end of the 40 MiB file.
    res_lines = await project.ssh_read_file("huge.log", tail_lines=2)
    assert res_lines["mode"] == "tail"
    assert res_lines["content"] == "last-2\nlast-1\n"
    assert res_lines["file_size"] == virtual.total_size
    assert res_lines["byte_offset"] == virtual.total_size - len(b"last-2\nlast-1\n")
    assert res_lines["bytes_read"] == len(b"last-2\nlast-1\n")
    assert res_lines["lines_returned"] == 2
    assert res_lines["content_truncated"] is False
    assert all(offset is not None and offset > 39 * 1024 * 1024 for _, offset in virtual.reads)

    # tail_bytes reads only the requested trailing bytes.
    virtual.reads.clear()
    res_bytes = await project.ssh_read_file("huge.log", tail_bytes=14)
    assert res_bytes["content"] == "last-2\nlast-1\n"
    assert res_bytes["byte_offset"] == virtual.total_size - 14
    assert res_bytes["bytes_read"] == 14
    assert res_bytes["tail_bytes"] == 14
    assert virtual.reads == [(14, virtual.total_size - 14)]


async def test_tail_output_limit_keeps_newest_content(remote, remote_root):
    project, _, _, sftp = remote
    project.settings = replace(project.settings, output_limit=12)

    # Exact newline boundary right before the last 12 chars: keeps "line2\nline3\n".
    data = b"line1\nline2\nline3\n"
    _mount_seekable(sftp, remote_root, data)
    res = await project.ssh_read_file("capped.log", tail_lines=10)
    assert res["content"] == "line2\nline3\n"
    assert res["content_truncated"] is True
    assert res["byte_offset"] == 6
    assert res["bytes_read"] == 12
    assert res["lines_returned"] == 2

    # Mid-line cut aligns forward to next newline so we keep complete newest lines.
    project.settings = replace(project.settings, output_limit=10)
    res_aligned = await project.ssh_read_file("capped.log", tail_lines=10)
    assert res_aligned["content"] == "line3\n"
    assert res_aligned["content_truncated"] is True
    assert res_aligned["byte_offset"] == 12
    assert res_aligned["bytes_read"] == 6
    assert res_aligned["lines_returned"] == 1

    # Single long line without internal newline keeps the newest `limit` chars (never empty).
    project.settings = replace(project.settings, output_limit=5)
    _mount_seekable(sftp, remote_root, b"0123456789\n")
    res_single = await project.ssh_read_file("single.log", tail_bytes=11)
    assert res_single["content"] == "6789\n"
    assert res_single["content_truncated"] is True
    assert res_single["byte_offset"] == 6
    assert res_single["bytes_read"] == 5


async def test_tail_shrink_retries_once_and_fails_on_repeated_shrink(remote, remote_root):
    project, _, _, sftp = remote

    def _mount_sequence(sizes: list[int], payloads: list[bytes]) -> None:
        size_iter = iter(sizes)
        payload_iter = iter(payloads)

        @asynccontextmanager
        async def open_seq(path, mode="rb", **kw):
            _ = path, mode, kw
            yield _SeekableBytesFile(next(payload_iter))

        sftp.open.side_effect = open_seq
        sftp.stat.side_effect = lambda path: (
            asyncssh.SFTPAttrs(type=FILEXFER_TYPE_DIRECTORY)
            if path == remote_root
            else asyncssh.SFTPAttrs(type=FILEXFER_TYPE_REGULAR, size=next(size_iter))
        )

    # 1. File shrinks once between stat() and read() -> retry succeeds with accurate metadata (tail_lines & tail_bytes).
    for kwargs in ({"tail_lines": 2}, {"tail_bytes": 10}):
        _mount_sequence([20, 8], [b"new1\nn2\n", b"new1\nn2\n"])

        res = await project.ssh_read_file("rotated.log", **kwargs)
        assert res["file_size"] == 8
        assert res["byte_offset"] == 0
        assert res["bytes_read"] == 8
        assert res["content"] == "new1\nn2\n"
        assert res["lines_returned"] == 2

    # 2. File shrinks repeatedly on both attempts -> raises IO_ERROR.
    for kwargs in ({"tail_lines": 2}, {"tail_bytes": 10}):
        _mount_sequence([30, 15], [b"short\n", b"tiny\n"])

        with pytest.raises(GhosthandError) as exc_info:
            await project.ssh_read_file("shrinking.log", **kwargs)
        assert exc_info.value.error_code == "IO_ERROR"
        assert "changed size during tail read" in str(exc_info.value)


async def test_tail_cr_only_cross_chunk_crlf_and_limit_alignment(remote, remote_root, monkeypatch):
    project, _, _, sftp = remote

    # CR-only file: "a\rb\r" counts as 2 lines, tail_lines=1 returns only "b\r".
    _mount_seekable(sftp, remote_root, b"a\rb\r")
    r_cr1 = await project.ssh_read_file("cr.log", tail_lines=1)
    assert r_cr1["content"] == "b\r"
    assert r_cr1["byte_offset"] == 2
    assert r_cr1["bytes_read"] == 2
    assert r_cr1["lines_returned"] == 1

    r_cr2 = await project.ssh_read_file("cr.log", tail_lines=2)
    assert r_cr2["content"] == "a\rb\r"
    assert r_cr2["byte_offset"] == 0
    assert r_cr2["bytes_read"] == 4
    assert r_cr2["lines_returned"] == 2

    # CRLF split across chunk boundaries (both mid-file and at EOF) at every small chunk size.
    crlf_data = b"aa\r\nbb\r\n"
    for chunk_size in (1, 2, 3, 4, 5):
        monkeypatch.setattr(remote_files, "_SFTP_READ_SIZE", chunk_size)
        _mount_seekable(sftp, remote_root, crlf_data)
        r1 = await project.ssh_read_file("crlf.log", tail_lines=1)
        assert r1["content"] == "bb\r\n"
        assert r1["byte_offset"] == 4
        assert r1["bytes_read"] == 4
        assert r1["lines_returned"] == 1
        assert r1["eol"] == "crlf"

        r2 = await project.ssh_read_file("crlf.log", tail_lines=2)
        assert r2["content"] == "aa\r\nbb\r\n"
        assert r2["byte_offset"] == 0
        assert r2["bytes_read"] == 8
        assert r2["lines_returned"] == 2

    # output_limit alignment on CRLF: never splits between \r and \n.
    monkeypatch.setattr(remote_files, "_SFTP_READ_SIZE", 256 * 1024)
    _mount_seekable(sftp, remote_root, b"line1\r\nline2\r\n")
    # limit=8 cuts right between '\r' (idx 5) and '\n' (idx 6) -> skips orphaned '\n', keeps "line2\r\n".
    project.settings = replace(project.settings, output_limit=8)
    r_split_crlf = await project.ssh_read_file("win.log", tail_lines=10)
    assert r_split_crlf["content"] == "line2\r\n"
    assert r_split_crlf["byte_offset"] == 7
    assert r_split_crlf["bytes_read"] == 7
    assert r_split_crlf["lines_returned"] == 1
    assert r_split_crlf["eol"] == "crlf"

    # limit=10 cuts mid-line ("1\r\nline2\r\n") -> aligns past "\r\n", keeps "line2\r\n".
    project.settings = replace(project.settings, output_limit=10)
    r_mid_crlf = await project.ssh_read_file("win.log", tail_lines=10)
    assert r_mid_crlf["content"] == "line2\r\n"
    assert r_mid_crlf["byte_offset"] == 7
    assert r_mid_crlf["bytes_read"] == 7

    # output_limit alignment on CR-only files.
    _mount_seekable(sftp, remote_root, b"line1\rline2\r")
    project.settings = replace(project.settings, output_limit=8)
    r_mid_cr = await project.ssh_read_file("mac.log", tail_lines=10)
    assert r_mid_cr["content"] == "line2\r"
    assert r_mid_cr["byte_offset"] == 6
    assert r_mid_cr["bytes_read"] == 6
    assert r_mid_cr["lines_returned"] == 1

    project.settings = replace(project.settings, output_limit=6)
    r_exact_cr = await project.ssh_read_file("mac.log", tail_lines=10)
    assert r_exact_cr["content"] == "line2\r"
    assert r_exact_cr["byte_offset"] == 6
    assert r_exact_cr["bytes_read"] == 6


async def test_tail_output_limit_exact_byte_offset_with_invalid_utf8(remote, remote_root):
    project, _, _, sftp = remote
    project.settings = replace(project.settings, output_limit=100)

    raw = b"\xff\n\xff" + b"a" * 99
    _mount_seekable(sftp, remote_root, raw)
    res = await project.ssh_read_file("invalid.log", tail_lines=2)
    assert res["content_truncated"] is True
    assert res["byte_offset"] == 2
    assert res["bytes_read"] == 100
    assert res["content"] == "\ufffd" + "a" * 99

    # Leading UTF-8 BOM + invalid UTF-8 bytes keeps exact byte_offset accounting for the 3-byte BOM.
    raw_bom = b"\xef\xbb\xbf\xff\n\xff" + b"a" * 99
    _mount_seekable(sftp, remote_root, raw_bom)
    res_bom = await project.ssh_read_file("invalid_bom.log", tail_lines=2)
    assert res_bom["content_truncated"] is True
    assert res_bom["byte_offset"] == 5
    assert res_bom["bytes_read"] == 100
    assert res_bom["content"] == "\ufffd" + "a" * 99


@pytest.mark.parametrize(
    "kwargs",
    [
        {"tail_lines": 5, "tail_bytes": 100},
        {"start_line": 2, "tail_lines": 5},
        {"end_line": 10, "tail_lines": 5},
        {"start_line": 2, "tail_bytes": 50},
        {"end_line": 10, "tail_bytes": 50},
        {"tail_lines": 0},
        {"tail_lines": -3},
        {"tail_lines": remote_files.MAX_TAIL_LINES + 1},
        {"tail_lines": True},
        {"tail_bytes": 0},
        {"tail_bytes": -1},
        {"tail_bytes": remote_files.MAX_TAIL_BYTES + 1},
        {"tail_bytes": False},
    ],
)
async def test_backend_tail_validation_errors_before_connect(remote, kwargs):
    project, connect, _, _ = remote
    with pytest.raises(GhosthandError) as err:
        await project.ssh_read_file("app.log", **kwargs)
    assert err.value.error_code == "INVALID_ARGUMENT"
    connect.assert_not_awaited()


@pytest.mark.parametrize(
    "argv",
    [
        ["read", "app.log", "--tail-lines", "10", "--tail-bytes", "100"],
        ["read", "app.log", "--tail-lines", "10", "--start-line", "1"],
        ["read", "app.log", "--tail-lines", "10", "--end-line", "20"],
        ["read", "app.log", "--tail-lines", "10", "-n"],
        ["read", "app.log", "--tail-lines", "10", "--line-numbers"],
        ["read", "app.log", "--tail-bytes", "100", "--start-line", "1"],
        ["read", "app.log", "--tail-bytes", "100", "--end-line", "20"],
        ["read", "app.log", "--tail-bytes", "100", "-n"],
        ["read", "app.log", "--tail-lines", "0"],
        ["read", "app.log", "--tail-lines", "-5"],
        ["read", "app.log", "--tail-bytes", "0"],
        ["read", "app.log", "--tail-bytes", "-1"],
    ],
)
def test_cli_tail_invalid_combinations_rejected(monkeypatch, capsys, argv):
    fake = _FakeCliRequest(monkeypatch)
    assert cli.main(argv) == 1
    captured = capsys.readouterr()
    assert "ERROR [INVALID_ARGUMENT]:" in captured.err
    assert fake.calls == []

    # Same error in --json mode emits structured JSON to stderr.
    assert cli.main(["--json", *argv]) == 1
    payload = json.loads(capsys.readouterr().err)
    assert payload["error_code"] == "INVALID_ARGUMENT"


def test_cli_tail_formatting_and_json(monkeypatch, capsys):
    tail_result = {
        "path": "/srv/app/server.log",
        "mode": "tail",
        "content": "err1\r\nerr2\r\n",
        "content_truncated": False,
        "file_size": 50_000_000,
        "byte_offset": 49_999_988,
        "bytes_read": 12,
        "lines_returned": 2,
        "eol": "crlf",
        "sha256": None,
        "tail_lines": 2,
    }
    fake = _FakeCliRequest(monkeypatch, tail_result)

    assert cli.main(["read", "server.log", "--tail-lines", "2"]) == 0
    assert fake.calls[-1] == {
        "action": "read",
        "params": {"rel_path": "server.log", "tail_lines": 2},
        "project_dir": Path.cwd().resolve(),
    }
    out_lines = capsys.readouterr().out.splitlines()
    assert out_lines == [
        "# path=/srv/app/server.log mode=tail lines=2 byte_offset=49999988/50000000 sha256=none eol=crlf",
        "err1",
        "err2",
    ]

    # Truncated tail output includes truncated=true and footer hint.
    fake.result = {
        **tail_result,
        "content": "newest\n",
        "content_truncated": True,
        "eol": "lf",
        "lines_returned": 1,
        "tail_bytes": 4096,
    }
    fake.result.pop("tail_lines")
    assert cli.main(["read", "server.log", "--tail-bytes", "4096"]) == 0
    assert fake.calls[-1]["params"] == {"rel_path": "server.log", "tail_bytes": 4096}
    out_lines = capsys.readouterr().out.splitlines()
    assert out_lines == [
        "# path=/srv/app/server.log mode=tail lines=1 byte_offset=49999988/50000000 sha256=none truncated=true",
        "newest",
        (
            "[tail content truncated (output limit or 4 MiB scan cap reached); showing newest content; "
            "raise --max-chars, use smaller --tail-lines/--tail-bytes, or inspect with ghosthand exec]"
        ),
    ]

    # Tail mode supports --max-chars; clamped response prints header clamp tag and omits raise --max-chars.
    fake.result = {
        **fake.result,
        "max_chars": 200_000,
        "max_chars_clamped_from": 300_000,
    }
    assert cli.main(["read", "server.log", "--tail-bytes", "4096", "--max-chars", "300000"]) == 0
    assert fake.calls[-1]["params"] == {
        "rel_path": "server.log",
        "tail_bytes": 4096,
        "max_chars": 300_000,
    }
    clamped_lines = capsys.readouterr().out.splitlines()
    assert clamped_lines == [
        "# path=/srv/app/server.log mode=tail lines=1 byte_offset=49999988/50000000 sha256=none truncated=true max_chars=200000(clamped_from=300000)",
        "newest",
        (
            "[tail content truncated (output limit or 4 MiB scan cap reached); showing newest content; "
            "use smaller --tail-lines/--tail-bytes or inspect with ghosthand exec]"
        ),
    ]

    # --json outputs raw structured dict.
    assert cli.main(["read", "server.log", "--tail-bytes", "4096", "--json"]) == 0
    assert json.loads(capsys.readouterr().out) == fake.result


def test_daemon_read_arguments_validation():
    assert _arguments("read", {"rel_path": "a.log", "tail_lines": 50}) == {
        "rel_path": "a.log",
        "start_line": 1,
        "end_line": None,
        "tail_lines": 50,
        "tail_bytes": None,
        "max_chars": None,
    }
    assert _arguments("read", {"rel_path": "a.log", "tail_bytes": 1024, "max_chars": 500}) == {
        "rel_path": "a.log",
        "start_line": 1,
        "end_line": None,
        "tail_lines": None,
        "tail_bytes": 1024,
        "max_chars": 500,
    }
    for bad in (
        {"rel_path": "a.log", "tail_lines": True},
        {"rel_path": "a.log", "tail_lines": "50"},
        {"rel_path": "a.log", "tail_lines": 1.5},
        {"rel_path": "a.log", "tail_bytes": False},
        {"rel_path": "a.log", "tail_bytes": "100"},
        {"rel_path": "a.log", "tail_bytes": 2.5},
        {"rel_path": "a.log", "max_chars": 99},
        {"rel_path": "a.log", "max_chars": True},
        {"rel_path": "a.log", "max_chars": "500"},
        {"rel_path": "a.log", "start_line": 1, "tail_lines": 5},
        {"rel_path": "a.log", "start_line": 1, "tail_bytes": 10},
        {"rel_path": "a.log", "end_line": 10, "tail_lines": 5},
        {"rel_path": "a.log", "end_line": 10, "tail_bytes": 10},
    ):
        with pytest.raises(GhosthandError) as err:
            _arguments("read", bad)
        assert err.value.error_code == "INVALID_ARGUMENT"


async def test_mcp_ssh_read_file_tail_compat_and_summary(remote, remote_root):
    project, connect, _, sftp = remote
    _mount_seekable(sftp, remote_root, b"one\ntwo\nthree\n")

    # compat_full_content=True (default): TextContent is full JSON.
    server = create_server(project)
    res_full = await server.call_tool(
        "ssh_read_file", {"rel_path": "a.log", "tail_lines": 2}
    )
    assert isinstance(res_full, CallToolResult)
    assert not res_full.isError
    payload = res_full.structuredContent
    assert payload is not None
    assert payload["mode"] == "tail"
    assert payload["content"] == "two\nthree\n"
    assert payload["lines_returned"] == 2
    assert isinstance(res_full.content[0], TextContent)
    assert json.loads(res_full.content[0].text) == payload

    # compat_full_content=False: compact single-line summary without KeyError('total_lines').
    project.settings = replace(project.settings, compat_full_content=False)
    res_compact = await server.call_tool(
        "ssh_read_file", {"rel_path": "a.log", "tail_bytes": 6}
    )
    assert isinstance(res_compact, CallToolResult)
    assert not res_compact.isError
    assert isinstance(res_compact.content[0], TextContent)
    summary = res_compact.content[0].text
    assert "mode=tail" in summary
    assert "file_size=14" in summary
    assert "byte_offset=8" in summary
    assert "lines_returned=1" in summary
    assert "content_truncated=False" in summary
    assert "three" not in summary

    # Strict argument rejection for string/bool/float/zero values and start_line/end_line+tail combinations before SSH connect.
    connect.reset_mock()
    for bad_args in (
        {"rel_path": "a.log", "tail_lines": "10"},
        {"rel_path": "a.log", "tail_bytes": "100"},
        {"rel_path": "a.log", "tail_lines": True},
        {"rel_path": "a.log", "tail_bytes": False},
        {"rel_path": "a.log", "tail_lines": 0},
        {"rel_path": "a.log", "tail_bytes": 0},
        {"rel_path": "a.log", "start_line": 1, "tail_lines": 5},
        {"rel_path": "a.log", "start_line": 1, "tail_bytes": 10},
        {"rel_path": "a.log", "end_line": 5, "tail_lines": 5},
        {"rel_path": "a.log", "end_line": 5, "tail_bytes": 10},
        {"rel_path": "a.log", "start_line": True},
        {"rel_path": "a.log", "start_line": 1.0},
        {"rel_path": "a.log", "start_line": "1"},
        {"rel_path": "a.log", "end_line": False},
        {"rel_path": "a.log", "end_line": 2.0},
        {"rel_path": "a.log", "end_line": "2"},
    ):
        err_res = await server.call_tool("ssh_read_file", bad_args)
        assert isinstance(err_res, CallToolResult) and err_res.isError
        assert err_res.structuredContent is not None
        assert err_res.structuredContent["error_code"] == "INVALID_ARGUMENT"
    connect.assert_not_awaited()


async def test_wsl_fs_offset_read_tail_round_trip(tmp_path):
    script = Path(wsl_fs.__file__).resolve()
    proc = await asyncio.create_subprocess_exec(
        sys.executable,
        "-I",
        str(script),
        stdin=asyncio.subprocess.PIPE,
        stdout=asyncio.subprocess.PIPE,
        stderr=asyncio.subprocess.PIPE,
    )
    client = WSLFileClient(proc)
    try:
        hello = await client.hello(str(tmp_path))
        assert hello["root_isdir"] is True

        log_path = tmp_path / "service.log"
        lines = [f"entry-{i:04d} 中文日志\n" for i in range(1, 201)]
        raw = "".join(lines).encode("utf-8")
        log_path.write_bytes(raw)

        # Direct offset read via WSLFileClient.
        async with client.open(str(log_path), "rb") as fh:
            tail_chunk = await fh.read(32, offset=len(raw) - 32)
            assert tail_chunk == raw[-32:]

        # Full remote_files.read_file tail round-trip through WSLFileClient adapter.
        class _MountedClient:
            def __init__(self, inner: WSLFileClient, base: Path):
                self._inner = inner
                self._base = base.resolve()

            def _local(self, posix_path: str) -> str:
                rel = posix_path.removeprefix("/root").lstrip("/")
                return str(self._base / rel) if rel else str(self._base)

            def _posix(self, local_path: str) -> str:
                rel = Path(local_path).resolve().relative_to(self._base)
                return "/root" if str(rel) == "." else "/root/" + rel.as_posix()

            async def realpath(self, path: str) -> str:
                return self._posix(await self._inner.realpath(self._local(path)))

            async def stat(self, path: str):
                return await self._inner.stat(self._local(path))

            def open(self, path: str, mode: str = "rb", *, attrs=None, encoding=None):
                return self._inner.open(self._local(path), mode, attrs=attrs, encoding=encoding)

        mounted = _MountedClient(client, tmp_path)
        settings = Settings(
            "example.com", "developer", PurePosixPath("/root"), "verified_hosts"
        )
        project = SSHProject(settings)
        project._connection = cast(Any, SimpleNamespace(is_closed=lambda: False))
        project._sftp = cast(Any, mounted)
        project._root = PurePosixPath("/root")

        res_lines = await project.ssh_read_file("service.log", tail_lines=3)
        assert res_lines["content"] == "".join(lines[-3:])
        assert res_lines["lines_returned"] == 3
        assert res_lines["file_size"] == len(raw)
        assert res_lines["byte_offset"] == len(raw) - len("".join(lines[-3:]).encode("utf-8"))
        assert res_lines["content_truncated"] is False

        res_bytes = await project.ssh_read_file("service.log", tail_bytes=50)
        assert "\ufffd" not in res_bytes["content"]
        assert res_bytes["content"].endswith(lines[-1])
        assert res_bytes["byte_offset"] + res_bytes["bytes_read"] == len(raw)
    finally:
        client.exit()
        await client.wait_closed()
