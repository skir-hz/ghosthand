# pyright: standard
import asyncio
import json
from collections.abc import Mapping
from contextlib import asynccontextmanager
from dataclasses import replace
from hashlib import sha256
from pathlib import PurePosixPath
from typing import Any

import asyncssh
import pytest
from asyncssh.constants import (
    FILEXFER_TYPE_DIRECTORY,
    FILEXFER_TYPE_FIFO,
    FILEXFER_TYPE_REGULAR,
)
from mcp.types import CallToolResult, TextContent

from ghosthand import cli, remote_files
from ghosthand import daemon as daemon_module
from ghosthand.daemon import _arguments
from ghosthand.errors import GhosthandError
from ghosthand.mcp_server import create_server


class _FakeCliRequest:
    def __init__(self, monkeypatch, results=None):
        self.calls: list[dict[str, Any]] = []
        self.results = results or {}
        monkeypatch.setattr(cli, "request", self)

    def __call__(
        self, action, params=None, *, project_dir=None, start=True, on_event=None
    ):
        self.calls.append(
            {
                "action": action,
                "params": params,
                "project_dir": project_dir,
            }
        )
        value = self.results.get(action)
        if isinstance(value, Exception):
            raise value
        if callable(value):
            return value(params)
        return value


def _mount_files(
    sftp,
    remote_root: str,
    files: Mapping[str, bytes | Exception | tuple[int, int | None]],
    binary_reader,
    *,
    realpath_map: dict[str, str] | None = None,
    open_errors: dict[str, Exception] | None = None,
    on_open=None,
):
    """Mount a multi-file virtual SFTP tree for batch read tests."""

    def resolve(path: str) -> str:
        if realpath_map and path in realpath_map:
            return realpath_map[path]
        return path

    async def realpath(path: str) -> str:
        target = resolve(path)
        entry = files.get(target)
        if isinstance(entry, Exception):
            raise entry
        return target

    async def stat(path: str):
        if path == remote_root:
            return asyncssh.SFTPAttrs(type=FILEXFER_TYPE_DIRECTORY)
        entry = files.get(path)
        if entry is None:
            raise asyncssh.SFTPNoSuchFile("missing")
        if isinstance(entry, Exception):
            raise entry
        if isinstance(entry, tuple):
            return asyncssh.SFTPAttrs(type=entry[0], size=entry[1])
        return asyncssh.SFTPAttrs(type=FILEXFER_TYPE_REGULAR, size=len(entry))

    @asynccontextmanager
    async def open_file(path: str, mode: str = "rb", **kwargs):
        assert mode == "rb"
        if open_errors and path in open_errors:
            raise open_errors[path]
        if on_open is not None:
            await on_open(path)
        entry = files.get(path)
        if not isinstance(entry, bytes):
            raise asyncssh.SFTPNoSuchFile("missing")
        yield binary_reader(entry)

    sftp.realpath.side_effect = realpath
    sftp.stat.side_effect = stat
    sftp.open.side_effect = open_file


async def test_file_too_large_error_message_hints_tail_and_exec(
    remote, mock_files, monkeypatch
):
    project, _, _, sftp = remote
    monkeypatch.setattr(remote_files, "MAX_FILE_BYTES", 10)
    mock_files(sftp, b"0123456789abcdef")

    with pytest.raises(GhosthandError) as stat_err:
        await project.ssh_read_file("huge.log")
    assert stat_err.value.error_code == "FILE_TOO_LARGE"
    assert "--tail-lines/--tail-bytes" in str(stat_err.value)
    assert "exec" in str(stat_err.value)

    sftp.stat.side_effect = None
    sftp.stat.return_value = asyncssh.SFTPAttrs(type=FILEXFER_TYPE_REGULAR, size=None)
    with pytest.raises(GhosthandError) as stream_err:
        await project.ssh_read_file("huge.log")
    assert stream_err.value.error_code == "FILE_TOO_LARGE"
    assert "--tail-lines/--tail-bytes" in str(stream_err.value)
    assert "exec" in str(stream_err.value)


async def test_read_files_happy_path_and_bom_and_ranges(
    remote, remote_root, binary_reader
):
    project, _, _, sftp = remote
    a_bytes = b"\xef\xbb\xbfline1\nline2\nline3\n"
    b_bytes = "第一行\r\n第二行\r\n".encode()
    c_bytes = b"solo"
    _mount_files(
        sftp,
        remote_root,
        {
            f"{remote_root}/a.py": a_bytes,
            f"{remote_root}/dir/b.txt": b_bytes,
            f"{remote_root}/c.txt": c_bytes,
        },
        binary_reader,
    )

    result = await project.ssh_read_files(
        [
            {"path": "a.py", "start_line": 2, "end_line": 3},
            {"path": "dir/b.txt"},
            {"path": "c.txt", "start_line": 1, "end_line": None},
        ]
    )
    assert result["total_files"] == 3
    assert result["succeeded"] == 3
    assert result["failed"] == 0
    assert result["truncated"] is False
    assert result["max_chars"] == project.settings.output_limit
    assert result["target"] == "developer@example.com:22"

    f0, f1, f2 = result["files"]
    assert f0 == {
        "ok": True,
        "path": f"{remote_root}/a.py",
        "requested_path": "a.py",
        "content": "line2\nline3\n",
        "content_truncated": False,
        "start_line": 2,
        "end_line": 3,
        "total_lines": 3,
        "eol": "lf",
        "sha256": sha256(a_bytes).hexdigest(),
    }
    assert f1 == {
        "ok": True,
        "path": f"{remote_root}/dir/b.txt",
        "requested_path": "dir/b.txt",
        "content": "第一行\r\n第二行\r\n",
        "content_truncated": False,
        "start_line": 1,
        "end_line": 2,
        "total_lines": 2,
        "eol": "crlf",
        "sha256": sha256(b_bytes).hexdigest(),
    }
    assert f2 == {
        "ok": True,
        "path": f"{remote_root}/c.txt",
        "requested_path": "c.txt",
        "content": "solo",
        "content_truncated": False,
        "start_line": 1,
        "end_line": 1,
        "total_lines": 1,
        "eol": "none",
        "sha256": sha256(c_bytes).hexdigest(),
    }
    assert result["total_chars"] == len(f0["content"]) + len(f1["content"]) + len(
        f2["content"]
    )


async def test_read_files_bounded_concurrency_and_order_preservation(
    remote, remote_root, binary_reader
):
    project, _, _, sftp = remote
    in_flight = 0
    max_in_flight = 0
    files_map = {f"{remote_root}/f{i}.txt": f"file-{i}\n".encode() for i in range(6)}

    async def slow_open(path: str):
        nonlocal in_flight, max_in_flight
        in_flight += 1
        max_in_flight = max(max_in_flight, in_flight)
        # Reverse sleep order so later files finish faster, proving output stays in input order.
        idx = int(path.rsplit("/f", 1)[1].split(".", 1)[0])
        try:
            await asyncio.sleep(0.01 * (6 - idx))
        finally:
            in_flight -= 1

    _mount_files(sftp, remote_root, files_map, binary_reader, on_open=slow_open)
    specs = [{"path": f"f{i}.txt"} for i in range(6)]
    result = await project.ssh_read_files(specs)
    assert [f["requested_path"] for f in result["files"]] == [
        f"f{i}.txt" for i in range(6)
    ]
    assert [f["content"] for f in result["files"]] == [f"file-{i}\n" for i in range(6)]
    assert 2 <= max_in_flight <= remote_files._BATCH_READ_CONCURRENCY


async def test_read_files_partial_failures_and_error_isolation(
    remote, remote_root, binary_reader, monkeypatch
):
    project, _, _, sftp = remote
    monkeypatch.setattr(remote_files, "MAX_FILE_BYTES", 16)
    ok_bytes = b"good\n"
    _mount_files(
        sftp,
        remote_root,
        {
            f"{remote_root}/ok.txt": ok_bytes,
            f"{remote_root}/dir": (FILEXFER_TYPE_DIRECTORY, None),
            f"{remote_root}/fifo": (FILEXFER_TYPE_FIFO, 0),
            f"{remote_root}/bin.dat": b"abc\x00def",
            f"{remote_root}/bad_utf8.txt": b"\xff\xfe",
            f"{remote_root}/huge.txt": b"x" * 32,
            f"{remote_root}/secret.txt": asyncssh.SFTPPermissionDenied("denied"),
            f"{remote_root}/notdir.txt": asyncssh.SFTPNotADirectory("not dir"),
            f"{remote_root}/iofail.txt": asyncssh.SFTPFailure("boom"),
        },
        binary_reader,
        realpath_map={f"{remote_root}/escape": "/outside/root/secret"},
    )

    result = await project.ssh_read_files(
        [
            {"path": "ok.txt"},
            {"path": "missing.txt"},
            {"path": "dir"},
            {"path": "fifo"},
            {"path": "bin.dat"},
            {"path": "bad_utf8.txt"},
            {"path": "huge.txt"},
            {"path": "secret.txt"},
            {"path": "escape"},
            {"path": "notdir.txt"},
            {"path": "iofail.txt"},
        ]
    )
    assert result["total_files"] == 11
    assert result["succeeded"] == 1
    assert result["failed"] == 10
    assert result["files"][0]["ok"] is True
    assert result["files"][0]["content"] == "good\n"

    codes = [
        (item["requested_path"], item["ok"], item.get("error_code"))
        for item in result["files"][1:]
    ]
    assert codes == [
        ("missing.txt", False, "PATH_NOT_FOUND"),
        ("dir", False, "IS_A_DIRECTORY"),
        ("fifo", False, "PATH_NOT_FOUND"),
        ("bin.dat", False, "BINARY_FILE"),
        ("bad_utf8.txt", False, "NON_UTF8_FILE"),
        ("huge.txt", False, "FILE_TOO_LARGE"),
        ("secret.txt", False, "PERMISSION_DENIED"),
        ("escape", False, "PATH_OUTSIDE_ROOT"),
        ("notdir.txt", False, "NOT_A_DIRECTORY"),
        ("iofail.txt", False, "IO_ERROR"),
    ]
    huge_item = result["files"][6]
    assert "--tail-lines/--tail-bytes" in huge_item["message"]


async def test_read_files_reconnects_on_transport_drop(
    remote, remote_root, binary_reader
):
    project, connect, _, sftp = remote
    calls = 0

    async def flaky_open(path: str):
        nonlocal calls
        calls += 1
        if calls == 1:
            raise asyncssh.SFTPConnectionLost("dropped")

    _mount_files(
        sftp,
        remote_root,
        {
            f"{remote_root}/a.txt": b"alpha\n",
            f"{remote_root}/b.txt": b"beta\n",
        },
        binary_reader,
        on_open=flaky_open,
    )

    result = await project.ssh_read_files([{"path": "a.txt"}, {"path": "b.txt"}])
    assert result["succeeded"] == 2
    assert result["failed"] == 0
    assert [f["content"] for f in result["files"]] == ["alpha\n", "beta\n"]
    assert connect.await_count == 2


async def test_read_files_shared_budget_and_end_line_recalculation(
    remote, remote_root, binary_reader
):
    project, _, _, sftp = remote
    project.settings = replace(project.settings, output_limit=150)

    # f1: 70 chars (fits fully); f2: starts at line 5, only line 5 fits cleanly within remaining 30 chars;
    # f3: non-empty, skipped due to exhausted budget (keeps sha256/total_lines/eol);
    # f4: empty file, stays non-truncated even when budget is 0.
    f1_bytes = ("a" * 69 + "\n").encode()  # 70 chars
    f2_lines = [f"skip-{i}\n" for i in range(1, 5)] + [
        "line5-text-1234567890\n",  # 22 chars (total used = 92)
        "line6-text-1234567890\n",  # 22 chars -> only 8 chars remain for budget=100, rolled back to line 5!
        "line7-tail\n",
    ]
    f2_bytes = "".join(f2_lines).encode()
    f3_bytes = b"third file content\r\nsecond line\r\n"
    f4_bytes = b""

    _mount_files(
        sftp,
        remote_root,
        {
            f"{remote_root}/f1.txt": f1_bytes,
            f"{remote_root}/f2.txt": f2_bytes,
            f"{remote_root}/f3.txt": f3_bytes,
            f"{remote_root}/f4.txt": f4_bytes,
        },
        binary_reader,
    )

    result = await project.ssh_read_files(
        [
            {"path": "f1.txt"},
            {"path": "f2.txt", "start_line": 5, "end_line": 7},
            {"path": "f3.txt"},
            {"path": "f4.txt"},
        ],
        max_chars=100,
    )
    assert result["max_chars"] == 100
    assert result["total_chars"] == 92
    assert result["truncated"] is True
    assert result["succeeded"] == 4
    assert result["failed"] == 0

    r1, r2, r3, r4 = result["files"]
    assert r1["content"] == "a" * 69 + "\n"
    assert r1["content_truncated"] is False
    assert "budget_exhausted" not in r1
    assert r1["end_line"] == 1

    assert r2["content"] == "line5-text-1234567890\n"
    assert len(r2["content"]) == 22
    assert r2["content_truncated"] is True
    assert r2["budget_exhausted"] is True
    assert r2["start_line"] == 5
    assert r2["end_line"] == 5
    assert r2["total_lines"] == 7
    assert r2["sha256"] == sha256(f2_bytes).hexdigest()

    assert r3["content"] == ""
    assert r3["content_truncated"] is True
    assert r3["budget_exhausted"] is True
    assert r3["end_line"] is None
    assert r3["total_lines"] == 2
    assert r3["eol"] == "crlf"
    assert r3["sha256"] == sha256(f3_bytes).hexdigest()

    assert r4["content"] == ""
    assert r4["content_truncated"] is False
    assert "budget_exhausted" not in r4
    assert r4["end_line"] is None
    assert r4["total_lines"] == 0
    assert r4["sha256"] == sha256(f4_bytes).hexdigest()

    # max_chars above output_limit (150) widens up to 200_000 without clamping.
    widened = await project.ssh_read_files([{"path": "f1.txt"}], max_chars=500)
    assert widened["max_chars"] == 500
    assert "max_chars_clamped_from" not in widened

    # max_chars above max(output_limit, 200_000) is clamped with explicit marker.
    clamped = await project.ssh_read_files([{"path": "f1.txt"}], max_chars=999999)
    assert clamped["max_chars"] == 200_000
    assert clamped["max_chars_clamped_from"] == 999999


@pytest.mark.parametrize(
    ("files", "max_chars", "expected_code"),
    [
        ([], None, "INVALID_ARGUMENT"),
        ([{"path": f"f{i}.txt"} for i in range(21)], None, "INVALID_ARGUMENT"),
        ([{"path": ""}], None, "INVALID_ARGUMENT"),
        ([{"path": "sub\\file"}], None, "INVALID_ARGUMENT"),
        ([{"path": "a\x00b"}], None, "INVALID_ARGUMENT"),
        ([{"path": "../outside"}], None, "PATH_OUTSIDE_ROOT"),
        ([{"path": "a.txt", "start_line": 0}], None, "INVALID_ARGUMENT"),
        ([{"path": "a.txt", "start_line": True}], None, "INVALID_ARGUMENT"),
        ([{"path": "a.txt", "end_line": False}], None, "INVALID_ARGUMENT"),
        ([{"path": "a.txt", "start_line": 5, "end_line": 4}], None, "INVALID_ARGUMENT"),
        ([{"path": "a.txt", "extra": 1}], None, "INVALID_ARGUMENT"),
        ([{"path": "a.txt"}], 99, "INVALID_ARGUMENT"),
        ([{"path": "a.txt"}], True, "INVALID_ARGUMENT"),
    ],
)
async def test_read_files_rejects_invalid_arguments_before_connect(
    remote, files, max_chars, expected_code
):
    project, connect, _, _ = remote
    with pytest.raises(GhosthandError) as err:
        await project.ssh_read_files(files, max_chars=max_chars)
    assert err.value.error_code == expected_code
    connect.assert_not_called()


async def test_read_files_respects_restrict_to_root_and_readonly_roots(
    remote, remote_root, binary_reader
):
    project, connect, _, sftp = remote
    project.settings = replace(project.settings, restrict_to_root=True)
    with pytest.raises(GhosthandError) as err:
        await project.ssh_read_files([{"path": "/etc/hosts"}])
    assert err.value.error_code == "PATH_OUTSIDE_ROOT"
    connect.assert_not_called()

    project.settings = replace(
        project.settings,
        restrict_to_root=True,
        readonly_roots=(PurePosixPath("/etc"),),
    )
    _mount_files(
        sftp,
        remote_root,
        {
            f"{remote_root}/local.txt": b"local\n",
            "/etc/hosts": b"127.0.0.1 localhost\n",
            "/var/secret": b"no\n",
        },
        binary_reader,
    )
    result = await project.ssh_read_files(
        [{"path": "local.txt"}, {"path": "/etc/hosts"}, {"path": "/var/secret"}]
    )
    assert result["succeeded"] == 2
    assert result["failed"] == 1
    assert result["files"][0]["ok"] is True
    assert result["files"][1]["ok"] is True
    assert result["files"][1]["path"] == "/etc/hosts"
    assert result["files"][2]["ok"] is False
    assert result["files"][2]["error_code"] == "PATH_OUTSIDE_ROOT"


def test_daemon_arguments_and_cancellable_for_read_files():
    assert "read_files" in daemon_module._CANCELLABLE_ACTIONS
    parsed = _arguments(
        "read_files",
        {
            "files": [{"path": "a.py"}, {"path": "b.py", "start_line": 2, "end_line": 10}],
            "max_chars": 500,
        },
    )
    assert parsed["max_chars"] == 500
    assert len(parsed["files"]) == 2

    for bad in (
        {"files": []},
        {"files": [{"path": f"f{i}"} for i in range(21)]},
        {"files": ["a.py"]},
        {"files": [{"path": "a.py", "extra": 1}]},
        {"files": [{"path": "a.py", "start_line": 0}]},
        {"files": [{"path": "a.py", "start_line": True}]},
        {"files": [{"path": "a.py", "start_line": None}]},
        {"files": [{"path": "a.py", "end_line": 0}]},
        {"files": [{"path": "a.py", "end_line": False}]},
        {"files": [{"path": "a.py"}], "max_chars": 50},
        {"files": [{"path": "a.py"}], "max_chars": True},
    ):
        with pytest.raises(GhosthandError) as err:
            _arguments("read_files", bad)
        assert err.value.error_code == "INVALID_ARGUMENT"


async def test_mcp_ssh_read_files_validation_and_summary(
    remote, remote_root, binary_reader
):
    project, connect, _, sftp = remote
    _mount_files(
        sftp,
        remote_root,
        {
            f"{remote_root}/a.py": b"print('a')\n",
            f"{remote_root}/b.py": b"print('b')\n",
        },
        binary_reader,
    )

    server = create_server(project)

    # Validation errors before connect.
    for bad_args in (
        {"files": '[{"path":"a.py"}]'},
        {"files": [{"path": "a.py"}], "max_chars": "500"},
        {"files": []},
        {"files": [{"path": f"f{i}.py"} for i in range(21)]},
        {"files": [{"path": "a.py", "start_line": True}]},
        {"files": [{"path": "a.py", "unknown": 1}]},
        {"files": [{"path": "a.py"}], "max_chars": 99},
        {"files": [{"path": "a.py"}], "extraArg": 1},
    ):
        res = await server.call_tool("ssh_read_files", bad_args)
        assert isinstance(res, CallToolResult) and res.isError
        assert res.structuredContent is not None
        assert res.structuredContent["error_code"] == "INVALID_ARGUMENT"
    connect.assert_not_called()

    # Happy path with full content.
    ok_res = await server.call_tool(
        "ssh_read_files",
        {"files": [{"path": "a.py"}, {"path": "missing.py"}], "max_chars": 1000},
    )
    assert isinstance(ok_res, CallToolResult) and not ok_res.isError
    payload = ok_res.structuredContent
    assert payload is not None
    assert payload["total_files"] == 2
    assert payload["succeeded"] == 1
    assert payload["failed"] == 1
    text = ok_res.content[0]
    assert isinstance(text, TextContent)
    assert json.loads(text.text) == payload

    # Compact summary when compat_full_content=False.
    project.settings = replace(project.settings, compat_full_content=False)
    compact = await create_server(project).call_tool(
        "ssh_read_files",
        {"files": [{"path": "a.py"}, {"path": "b.py"}]},
    )
    assert isinstance(compact, CallToolResult) and not compact.isError
    summary = compact.content[0]
    assert isinstance(summary, TextContent)
    assert "total_files=2 succeeded=2 failed=0" in summary.text
    assert "print('a')" not in summary.text


def test_cli_read_single_and_multi_file(monkeypatch, capsys):
    sha_a = "a" * 64
    sha_b = "b" * 64
    sha_c = "c" * 64
    fake = _FakeCliRequest(
        monkeypatch,
        {
            "read": {
                "path": "/srv/app/a.py",
                "content": "one\ntwo\n",
                "content_truncated": False,
                "start_line": 1,
                "end_line": 2,
                "total_lines": 2,
                "eol": "lf",
                "sha256": sha_a,
            },
            "read_files": {
                "files": [
                    {
                        "ok": True,
                        "path": "/srv/app/a.py",
                        "requested_path": "a.py",
                        "content": "alpha\nbeta\n",
                        "content_truncated": False,
                        "start_line": 10,
                        "end_line": 11,
                        "total_lines": 20,
                        "eol": "lf",
                        "sha256": sha_a,
                    },
                    {
                        "ok": True,
                        "path": "/srv/app/b.py",
                        "requested_path": "b.py",
                        "content": "gamma",
                        "content_truncated": True,
                        "budget_exhausted": True,
                        "start_line": 10,
                        "end_line": 10,
                        "total_lines": 15,
                        "eol": "crlf",
                        "sha256": sha_b,
                    },
                    {
                        "ok": True,
                        "path": "/srv/app/c.py",
                        "requested_path": "c.py",
                        "content": "",
                        "content_truncated": True,
                        "budget_exhausted": True,
                        "start_line": 10,
                        "end_line": None,
                        "total_lines": 30,
                        "eol": "lf",
                        "sha256": sha_c,
                    },
                ],
                "total_files": 3,
                "succeeded": 3,
                "failed": 0,
                "total_chars": 16,
                "max_chars": 200,
                "truncated": True,
            },
        },
    )

    # Single path keeps calling "read" action with zero schema changes.
    assert cli.main(["read", "a.py"]) == 0
    assert fake.calls[-1]["action"] == "read"
    assert fake.calls[-1]["params"] == {"rel_path": "a.py", "start_line": 1}
    assert f"# path=/srv/app/a.py lines=1-2 total_lines=2 sha256={sha_a}" in capsys.readouterr().out

    # Single path supports --max-chars >= 100 and rejects < 100 pre-flight.
    assert cli.main(["read", "a.py", "--max-chars", "500"]) == 0
    assert fake.calls[-1]["action"] == "read"
    assert fake.calls[-1]["params"] == {
        "rel_path": "a.py",
        "start_line": 1,
        "max_chars": 500,
    }
    capsys.readouterr()

    calls_before = len(fake.calls)
    assert cli.main(["read", "a.py", "--max-chars", "50"]) == 1
    assert "ERROR [INVALID_ARGUMENT]" in capsys.readouterr().err
    assert len(fake.calls) == calls_before

    # Multi-path calls "read_files" with line range, -n, and --max-chars.
    assert (
        cli.main(
            [
                "read",
                "a.py",
                "b.py",
                "c.py",
                "--start-line",
                "10",
                "--end-line",
                "20",
                "--max-chars",
                "200",
                "-n",
            ]
        )
        == 0
    )
    assert fake.calls[-1]["action"] == "read_files"
    assert fake.calls[-1]["params"] == {
        "files": [
            {"path": "a.py", "start_line": 10, "end_line": 20},
            {"path": "b.py", "start_line": 10, "end_line": 20},
            {"path": "c.py", "start_line": 10, "end_line": 20},
        ],
        "max_chars": 200,
    }
    out = capsys.readouterr().out
    assert f"# path=/srv/app/a.py lines=10-11 total_lines=20 sha256={sha_a}" in out
    assert "10 | alpha\n11 | beta\n" in out
    assert (
        f"# path=/srv/app/b.py lines=10-10 (truncated) total_lines=15 sha256={sha_b} eol=crlf budget_exhausted=true"
        in out
    )
    assert "10 | gamma\n" in out
    assert "raise --max-chars or read individually with ghosthand read b.py --start-line 10" in out
    assert (
        f"# path=/srv/app/c.py lines=empty (truncated) total_lines=30 sha256={sha_c} budget_exhausted=true"
        in out
    )
    assert "ghosthand read c.py --start-line 10" in out

    # Multi-path partial failure returns exit code 1 in both text and JSON modes.
    fake.results["read_files"] = {
        "files": [
            {
                "ok": True,
                "path": "/srv/app/中文.py",
                "requested_path": "中文.py",
                "content": "你好\n",
                "content_truncated": False,
                "start_line": 1,
                "end_line": 1,
                "total_lines": 1,
                "eol": "lf",
                "sha256": sha_a,
            },
            {
                "ok": False,
                "path": "/srv/app/missing.py",
                "requested_path": "missing.py",
                "error_code": "PATH_NOT_FOUND",
                "message": "File or directory does not exist",
            },
        ],
        "total_files": 2,
        "succeeded": 1,
        "failed": 1,
        "total_chars": 3,
        "max_chars": 12000,
        "truncated": False,
    }
    assert cli.main(["read", "中文.py", "missing.py"]) == 1
    out = capsys.readouterr().out
    assert "# path=/srv/app/中文.py lines=1-1 total_lines=1" in out
    assert (
        "# path=/srv/app/missing.py error=PATH_NOT_FOUND message=File or directory does not exist"
        in out
    )

    assert cli.main(["read", "中文.py", "missing.py", "--json"]) == 1
    parsed = json.loads(capsys.readouterr().out)
    assert parsed["failed"] == 1
    assert parsed["succeeded"] == 1

    # Multi-path rejects --tail-lines, --tail-bytes, and --max-chars < 100 before IPC.
    calls_before = len(fake.calls)
    for bad_argv in (
        ["read", "a.py", "b.py", "--tail-lines", "5"],
        ["read", "a.py", "b.py", "--tail-bytes", "64"],
        ["read", "a.py", "b.py", "--max-chars", "50"],
    ):
        assert cli.main(bad_argv) == 1
        assert "ERROR [INVALID_ARGUMENT]" in capsys.readouterr().err
    assert len(fake.calls) == calls_before

    # --help documents multi-file and --max-chars.
    assert cli.main(["read", "--help"]) == 0
    help_text = capsys.readouterr().out
    assert "--max-chars" in help_text
    assert "path [path ...]" in help_text


async def test_daemon_dispatches_read_files_end_to_end(tmp_path, monkeypatch):
    from ghosthand import ipc

    monkeypatch.setenv("GHOSTHAND_STATE_DIR", str(tmp_path / "state"))
    monkeypatch.setenv("APPDATA", str(tmp_path / "config"))
    monkeypatch.setenv("XDG_CONFIG_HOME", str(tmp_path / "config"))
    proj_dir = tmp_path / "proj"
    proj_dir.mkdir()
    (proj_dir / ".ghosthand.env").write_text(
        "SSH_HOST=file.example\nSSH_USER=dev\nREMOTE_PROJECT_ROOT=/srv/app\n",
        encoding="utf-8",
    )

    recorded: list[dict[str, Any]] = []

    class _FakeProj:
        def __init__(self, settings, *, sudo_enabled=None, output_cache_dir=None):
            self.settings = settings
            self.sudo_enabled = sudo_enabled
            self._connection = None

        async def close(self):
            pass

        def _effective_target(self):
            return self.settings.target

        async def ssh_read_files(self, *, files, max_chars=None):
            recorded.append({"files": files, "max_chars": max_chars})
            return {
                "files": [
                    {
                        "ok": True,
                        "path": f"/srv/app/{item['path']}",
                        "requested_path": item["path"],
                        "content": "ok\n",
                        "content_truncated": False,
                        "start_line": item.get("start_line", 1),
                        "end_line": 1,
                        "total_lines": 1,
                        "eol": "lf",
                        "sha256": "0" * 64,
                    }
                    for item in files
                ],
                "total_files": len(files),
                "succeeded": len(files),
                "failed": 0,
                "total_chars": 3 * len(files),
                "max_chars": max_chars or self.settings.output_limit,
                "truncated": False,
            }

    monkeypatch.setattr(daemon_module, "SSHProject", _FakeProj)
    daemon = daemon_module.Daemon()
    task = asyncio.create_task(daemon.serve())
    try:
        state = None
        for _ in range(200):
            state = ipc.read_state()
            if state is not None and state["token"] == daemon.token:
                break
            await asyncio.sleep(0.01)
        assert state is not None
        reader, writer = await asyncio.open_connection("127.0.0.1", state["port"])
        req = {
            "token": state["token"],
            "action": "read_files",
            "project_dir": str(proj_dir),
            "params": {
                "files": [{"path": "a.py"}, {"path": "b.py", "start_line": 2}],
                "max_chars": 500,
            },
        }
        writer.write(json.dumps(req).encode() + b"\n")
        await writer.drain()
        reply = json.loads(await reader.readline())
        writer.close()
        await writer.wait_closed()
        assert reply["ok"] is True
        assert reply["result"]["total_files"] == 2
        assert reply["result"]["max_chars"] == 500
        assert recorded == [
            {
                "files": [{"path": "a.py"}, {"path": "b.py", "start_line": 2}],
                "max_chars": 500,
            }
        ]
    finally:
        daemon._stop.set()
        await asyncio.wait_for(task, 5)


async def test_batch_read_first_file_pretruncation_marks_budget_exhausted_and_cli_hint(
    remote, binary_reader, monkeypatch, capsys
):
    project, _, _, sftp = remote
    _mount_files(
        sftp,
        "/srv/project",
        {
            "/srv/project/long.txt": b"x" * 101 + b"\n",
            "/srv/project/next.txt": b"second\n",
        },
        binary_reader,
    )
    res = await project.ssh_read_files(
        [{"path": "long.txt"}, {"path": "next.txt"}],
        max_chars=100,
    )
    first, second = res["files"]
    assert first["ok"] is True
    assert first["content_truncated"] is True
    assert first["budget_exhausted"] is True
    assert len(first["content"]) == 100
    assert first["end_line"] == 1
    assert res["total_chars"] == 100
    assert second["ok"] is True
    assert second["content"] == ""
    assert second["end_line"] is None
    assert second["budget_exhausted"] is True
    assert second["sha256"] == sha256(b"second\n").hexdigest()

    monkeypatch.setattr(cli, "_call", lambda _args, _action, **_params: res)
    rc = cli.main(["read", "long.txt", "next.txt", "--max-chars", "100"])
    assert rc == 0
    out = capsys.readouterr().out
    assert "raise --max-chars or read individually with ghosthand read long.txt --start-line 1" in out
    assert "skip with --start-line" not in out


async def test_batch_read_first_file_multiline_pretruncation_aligns_to_line_boundary(
    remote, remote_root, binary_reader, monkeypatch, capsys
):
    project, _, _, sftp = remote
    # Lines 1..18 are 19 chars each except line 18 is 22 chars -> 17*19 + 22 = 345 chars.
    # Line 19 straddles max_chars=350 right after "Limit".
    lines_1_to_18 = [f"Option{i:02d}=value0000\n" for i in range(1, 18)] + [
        "Option18=value0000123\n"
    ]
    assert sum(len(line) for line in lines_1_to_18) == 345
    all_lines = lines_1_to_18 + [
        "LimitNOFILE=65536\n",
        "Restart=always\n",
        "RestartSec=5\n",
        "User=app\n",
    ]
    service_bytes = "".join(all_lines).encode()
    other_bytes = b"key=value\n"

    _mount_files(
        sftp,
        remote_root,
        {
            f"{remote_root}/app.service": service_bytes,
            f"{remote_root}/other.conf": other_bytes,
        },
        binary_reader,
    )

    res = await project.ssh_read_files(
        [{"path": "app.service"}, {"path": "other.conf"}],
        max_chars=350,
    )
    assert res["total_chars"] == 345
    assert res["truncated"] is True
    first, second = res["files"]
    assert first["content"] == "".join(lines_1_to_18)
    assert "Limit" not in first["content"]
    assert first["content_truncated"] is True
    assert first["budget_exhausted"] is True
    assert first["start_line"] == 1
    assert first["end_line"] == 18
    assert first["total_lines"] == 22
    assert first["sha256"] == sha256(service_bytes).hexdigest()

    assert second["content"] == ""
    assert second["content_truncated"] is True
    assert second["budget_exhausted"] is True
    assert second["end_line"] is None
    assert second["sha256"] == sha256(other_bytes).hexdigest()

    monkeypatch.setattr(cli, "_call", lambda _args, _action, **_params: res)
    rc = cli.main(["read", "app.service", "other.conf", "--max-chars", "350"])
    assert rc == 0
    out = capsys.readouterr().out
    assert "lines=1-18 (truncated) total_lines=22" in out
    assert "ghosthand read app.service --start-line 19" in out
    assert "ghosthand read other.conf --start-line 1" in out


async def test_batch_read_subsequent_file_first_line_exceeds_leftover_is_skipped(
    remote, remote_root, binary_reader, monkeypatch, capsys
):
    project, _, _, sftp = remote
    f1_bytes = ("a" * 79 + "\n").encode()  # 80 chars -> leaves 20 chars in budget=100
    f2_bytes = b"first-line-longer-than-twenty-chars-here\nsecond\n"
    f3_bytes = b"tiny\n"

    _mount_files(
        sftp,
        remote_root,
        {
            f"{remote_root}/f1.txt": f1_bytes,
            f"{remote_root}/f2.txt": f2_bytes,
            f"{remote_root}/f3.txt": f3_bytes,
        },
        binary_reader,
    )

    res = await project.ssh_read_files(
        [{"path": "f1.txt"}, {"path": "f2.txt"}, {"path": "f3.txt"}],
        max_chars=100,
    )
    assert res["total_chars"] == 80
    assert res["truncated"] is True
    r1, r2, r3 = res["files"]
    assert r1["content"] == "a" * 79 + "\n"
    assert r1["content_truncated"] is False
    assert "budget_exhausted" not in r1

    assert r2["content"] == ""
    assert r2["content_truncated"] is True
    assert r2["budget_exhausted"] is True
    assert r2["end_line"] is None
    assert r2["total_lines"] == 2
    assert r2["eol"] == "lf"
    assert r2["sha256"] == sha256(f2_bytes).hexdigest()

    # Remaining budget was zeroed so f3 does not grab leftover crumbs out of order.
    assert r3["content"] == ""
    assert r3["content_truncated"] is True
    assert r3["budget_exhausted"] is True
    assert r3["end_line"] is None
    assert r3["sha256"] == sha256(f3_bytes).hexdigest()

    monkeypatch.setattr(cli, "_call", lambda _args, _action, **_params: res)
    rc = cli.main(["read", "f1.txt", "f2.txt", "f3.txt", "--max-chars", "100"])
    assert rc == 0
    out = capsys.readouterr().out
    assert "[content skipped: batch character budget exhausted; read individually with ghosthand read f2.txt --start-line 1]" in out


async def test_batch_read_crlf_split_boundary_rolls_back_cleanly(
    remote, remote_root, binary_reader, monkeypatch, capsys
):
    project, _, _, sftp = remote
    # Case 1: First file CRLF where max_chars=100 lands right between \r (idx 99) and \n (idx 100).
    crlf_first = ("a" * 48 + "\r\n" + "b" * 49 + "\r\n" + "c\r\n").encode()
    assert len(crlf_first) == 104
    assert crlf_first[99:101] == b"\r\n"

    # Case 2: Second file CRLF where remaining budget (40 chars) lands right between \r and \n.
    prefix_file = ("p" * 59 + "\n").encode()  # 60 chars -> 40 chars left in max_chars=100
    crlf_second = ("x" * 18 + "\r\n" + "y" * 19 + "\r\n" + "z\r\n").encode()
    assert crlf_second[39:41] == b"\r\n"

    # Case 3: Single oversized CRLF first line where max_chars=100 lands between \r and \n.
    crlf_single = ("z" * 99 + "\r\n").encode()
    assert crlf_single[99:101] == b"\r\n"

    tail_file = b"tail\n"

    _mount_files(
        sftp,
        remote_root,
        {
            f"{remote_root}/first_crlf.txt": crlf_first,
            f"{remote_root}/prefix.txt": prefix_file,
            f"{remote_root}/second_crlf.txt": crlf_second,
            f"{remote_root}/single_crlf.txt": crlf_single,
            f"{remote_root}/tail.txt": tail_file,
        },
        binary_reader,
    )

    res1 = await project.ssh_read_files(
        [{"path": "first_crlf.txt"}, {"path": "tail.txt"}],
        max_chars=100,
    )
    f1, f1_tail = res1["files"]
    assert f1["content"] == "a" * 48 + "\r\n"
    assert not f1["content"].endswith("\r")
    assert f1["end_line"] == 1
    assert f1["eol"] == "crlf"
    assert f1["content_truncated"] is True
    assert f1["budget_exhausted"] is True
    assert res1["total_chars"] == 50
    assert f1_tail["content"] == ""
    assert f1_tail["budget_exhausted"] is True
    assert f1_tail["sha256"] == sha256(tail_file).hexdigest()

    monkeypatch.setattr(cli, "_call", lambda _args, _action, **_params: res1)
    assert cli.main(["read", "first_crlf.txt", "tail.txt", "--max-chars", "100"]) == 0
    assert "ghosthand read first_crlf.txt --start-line 2" in capsys.readouterr().out

    res2 = await project.ssh_read_files(
        [{"path": "prefix.txt"}, {"path": "second_crlf.txt"}, {"path": "tail.txt"}],
        max_chars=100,
    )
    _, f2, f2_tail = res2["files"]
    assert f2["content"] == "x" * 18 + "\r\n"
    assert not f2["content"].endswith("\r")
    assert f2["end_line"] == 1
    assert f2["eol"] == "crlf"
    assert f2["content_truncated"] is True
    assert f2["budget_exhausted"] is True
    assert res2["total_chars"] == 80
    assert f2_tail["content"] == ""
    assert f2_tail["budget_exhausted"] is True
    assert f2_tail["sha256"] == sha256(tail_file).hexdigest()

    res3 = await project.ssh_read_files(
        [{"path": "single_crlf.txt"}, {"path": "tail.txt"}],
        max_chars=100,
    )
    f3, _ = res3["files"]
    assert f3["content"] == "z" * 99
    assert not f3["content"].endswith("\r")
    assert f3["end_line"] == 1
    assert f3["content_truncated"] is True
    assert f3["budget_exhausted"] is True
    assert res3["total_chars"] == 99

    monkeypatch.setattr(cli, "_call", lambda _args, _action, **_params: res3)
    assert cli.main(["read", "single_crlf.txt", "tail.txt", "--max-chars", "100"]) == 0
    assert "ghosthand read single_crlf.txt --start-line 1" in capsys.readouterr().out
