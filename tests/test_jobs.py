# pyright: standard
import json
import os
import subprocess
import sys
from contextlib import AsyncExitStack
from pathlib import Path, PurePosixPath
from unittest.mock import AsyncMock

import asyncssh
import pytest
from mcp.types import CallToolResult

from ghosthand.linux_job import LOG_LIMIT
from ghosthand.mcp_server import create_server
from ghosthand.project import SSHProject
from ghosthand.settings import Settings


def test_linux_jobs():
    fixture = Path(__file__).parent / "fixtures" / "linux_jobs.py"
    if sys.platform == "linux":
        cmd = [sys.executable, str(fixture)]
    else:
        distro = os.environ.get("GHOSTHAND_JOB_TEST_WSL")
        if not distro:
            pytest.skip("set GHOSTHAND_JOB_TEST_WSL for the Linux process-group test")
        wsl = ["wsl.exe", "-d", distro, "--exec"]
        path = subprocess.check_output(
            [*wsl, "wslpath", "-a", fixture.as_posix()], text=True
        ).strip()
        cmd = [*wsl, "python3", path]
    source = Path(__file__).resolve().parents[1] / "ghosthand" / "linux_job.py"
    subprocess.run(cmd, input=source.read_bytes(), timeout=45, check=True)


async def test_paged_running_job(project_env):
    log = project_env / "log"
    initial = ("λ" * 4094 + "\npa\x1b[31mss").encode()
    log.write_bytes(initial)
    reads = []
    state = "running"

    class Server(asyncssh.SSHServer):
        def begin_auth(self, username):
            return False

    class LogSFTP(asyncssh.SFTPServer):
        def read(self, file_obj, offset, size):
            reads.append((offset, size))
            return super().read(file_obj, offset, size)

    async def status(process):
        length = int(await process.stdin.readline())
        remaining = length
        while remaining > 0:
            chunk = await process.stdin.read(remaining)
            assert chunk
            remaining -= len(chunk)
        request = json.loads(await process.stdin.read())
        assert request["action"] == "status"
        process.stdout.write(
            json.dumps(
                {
                    "log_path": "/log",
                    "log_size": log.stat().st_size,
                    "state": state,
                    "exit_code": None if state == "running" else 0,
                    "duration_ms": 1,
                }
            )
        )
        process.exit(0)

    async with AsyncExitStack() as stack:
        key = asyncssh.generate_private_key("ssh-ed25519")
        listener = await stack.enter_async_context(
            await asyncssh.listen(
                "127.0.0.1",
                0,
                config=None,
                server_factory=Server,
                server_host_keys=[key],
                sftp_factory=lambda channel: LogSFTP(channel, chroot=str(project_env)),
                process_factory=status,
            )
        )
        port = listener.get_port()
        hosts = project_env / "known_hosts"
        hosts.write_bytes(f"[127.0.0.1]:{port} ".encode() + key.export_public_key())
        cfg = Settings("127.0.0.1", "test", PurePosixPath("/"), str(hosts), port=port)
        project = SSHProject(cfg)
        stack.push_async_callback(project._close)
        job = "b" * 32
        first = await project.ssh_job_status(job, offset=4093)
        assert first["content"] == "λ\n" and first["next_offset"] == 4095
        assert reads == [(0, len(initial))]

        delta = (
            b"word=synthetic-value\n-----BEGIN OPENSSH PRIVATE KEY-----\nprivate-body\n"
        )
        with log.open("ab") as stream:
            stream.write(delta)
        await project._close()
        page = await project.ssh_job_status(job, offset=first["next_offset"], length=12)
        assert page["content"] == "password=[RE"
        assert reads == [(0, len(initial)), (len(initial), len(delta))]
        reads.clear()
        same = await project.ssh_job_status(job, offset=page["available_chars"])
        assert same["content"] == "" and not reads

        with log.open("ab") as stream:
            stream.write(b"-----END OPENSSH PRIVATE KEY-----\nnext")
        another = SSHProject(cfg)
        stack.push_async_callback(another._close)
        reply = await create_server(another).call_tool(
            "ssh_job_status", {"job_id": job, "offset": page["next_offset"]}
        )
        assert isinstance(reply, CallToolResult) and reply.structuredContent
        tail = reply.structuredContent
        assert tail["content"] == "DACTED]\n[REDACTED PRIVATE KEY]\n"
        previous_size = log.stat().st_size
        assert reads == [(0, previous_size)]
        reads.clear()
        with log.open("ab") as stream:
            stream.write(b"x" * LOG_LIMIT)
        state = "exited"
        truncated = await another.ssh_job_status(
            job, offset=tail["next_offset"], length=5
        )
        assert truncated["content"] == "nextx" and truncated["log_truncated"]
        assert sum(size for _, size in reads) == LOG_LIMIT + 1 - previous_size
        reads.clear()
        end = await another.ssh_job_status(job, offset=truncated["available_chars"])
        assert end["content"] == "" and end["log_truncated"] and not reads


@pytest.mark.parametrize(
    ("tool", "args", "code"),
    [
        ("ssh_job_status", {"job_id": "../etc"}, "INVALID_ARGUMENT"),
        ("ssh_job_status", {"job_id": "b" * 32, "offset": -1}, "INVALID_ARGUMENT"),
        ("ssh_job_status", {"job_id": "b" * 32, "tail_lines": -1}, "INVALID_ARGUMENT"),
        (
            "ssh_job_status",
            {"job_id": "b" * 32, "offset": 1, "tail_lines": 5},
            "INVALID_ARGUMENT",
        ),
        (
            "ssh_job_status",
            {"job_id": "b" * 32, "offset": 0, "tail_lines": 5},
            "INVALID_ARGUMENT",
        ),
        (
            "ssh_job_status",
            {"job_id": "b" * 32, "length": 8000, "tail_lines": 5},
            "INVALID_ARGUMENT",
        ),
        (
            "ssh_job_status",
            {"job_id": "b" * 32, "length": 500, "tail_lines": 5},
            "INVALID_ARGUMENT",
        ),
        ("ssh_job_kill", {"job_id": "b" * 31}, "INVALID_ARGUMENT"),
        ("ssh_job_start", {"command": "true", "cwd": ".."}, "PATH_OUTSIDE_ROOT"),
        ("ssh_job_list", {"max_results": 0}, "INVALID_ARGUMENT"),
        ("ssh_job_list", {"max_results": 501}, "INVALID_ARGUMENT"),
        ("ssh_job_list", {"state": "other"}, "INVALID_ARGUMENT"),
        ("ssh_job_prune", {"keep": -1}, "INVALID_ARGUMENT"),
        ("ssh_job_prune", {"older_than_days": -0.5}, "INVALID_ARGUMENT"),
        ("ssh_job_prune", {"older_than_days": float("nan")}, "INVALID_ARGUMENT"),
        ("ssh_job_prune", {"older_than_days": float("inf")}, "INVALID_ARGUMENT"),
        ("ssh_job_prune", {"prune_all": True, "keep": 1}, "INVALID_ARGUMENT"),
        ("ssh_job_prune", {"prune_all": True, "older_than_days": 1}, "INVALID_ARGUMENT"),
    ],
)
async def test_invalid_requests(remote, tool, args, code):
    project, connect, _, _ = remote
    reply = await create_server(project).call_tool(tool, args)
    assert isinstance(reply, CallToolResult) and reply.structuredContent
    assert reply.structuredContent["error_code"] == code
    connect.assert_not_awaited()


async def test_start_rejects_realpath_escape(remote):
    project, _, connection, sftp = remote
    sftp.realpath.side_effect = ["/workspace", "/outside"]
    reply = await create_server(project).call_tool(
        "ssh_job_start", {"command": "true", "cwd": "link"}
    )
    assert isinstance(reply, CallToolResult) and reply.structuredContent
    assert reply.structuredContent["error_code"] == "PATH_OUTSIDE_ROOT"
    assert reply.structuredContent["details"]["cwd"] == "/workspace/link"
    connection.create_process.assert_not_called()

    sftp.realpath.side_effect = ["/workspace/file.txt"]
    sftp.isdir.side_effect = [False]
    not_dir = await create_server(project).call_tool(
        "ssh_job_start", {"command": "true", "cwd": "file.txt"}
    )
    assert isinstance(not_dir, CallToolResult) and not_dir.structuredContent
    assert not_dir.structuredContent["error_code"] == "PATH_NOT_FOUND"
    assert not_dir.structuredContent["details"]["cwd"] == "/workspace/file.txt"


@pytest.mark.parametrize(
    ("tool", "args"),
    [
        ("ssh_job_start", {"command": "true"}),
        ("ssh_job_kill", {"job_id": "c" * 32}),
    ],
)
async def test_uncertain_delivery_includes_id_without_retry(remote, tool, args):
    project, connect, connection, _ = remote
    connection.run = AsyncMock(side_effect=ConnectionResetError)
    reply = await create_server(project).call_tool(tool, args)
    assert isinstance(reply, CallToolResult) and reply.structuredContent
    assert reply.structuredContent["error_code"] == "CONNECTION_FAILED"
    assert len(reply.structuredContent["details"]["job_id"]) == 32
    connect.assert_awaited_once()
    connection.run.assert_awaited_once()


async def test_job_list_redacts_commands_and_reconnects_once(remote, remote_root):
    project, connect, connection, _ = remote
    payload = {
        "jobs": [
            {
                "job_id": "a" * 32,
                "state": "exited",
                "exit_code": 0,
                "duration_ms": 12,
                "log_size": 4,
                "created_at": 1700000000.0,
                "finished_at": 1700000001.0,
                "cwd": "/workspace",
                "command": "OPENAI_API_KEY=sk-secret-123 make test",
            }
        ],
        "truncated": False,
        "total_jobs": 1,
    }
    ok_reply = type("Reply", (), {"exit_status": 0, "stdout": json.dumps(payload)})()
    connection.run = AsyncMock(side_effect=[ConnectionResetError("drop"), ok_reply])
    result = await project.ssh_job_list(max_results=10, state="finished")
    assert connect.await_count == 2
    assert connection.run.await_count == 2
    assert result["cwd"] == str(remote_root)
    assert result["total_jobs"] == 1
    assert "sk-secret-123" not in result["jobs"][0]["command"]
    assert "OPENAI_API_KEY=[REDACTED]" in result["jobs"][0]["command"]


async def test_job_prune_evicts_log_cache_and_never_retries(remote, remote_root):
    project, connect, connection, _ = remote
    pruned_id = "d" * 32
    kept_id = "e" * 32
    project._job_logs[f"/home/dev/.ghosthand-jobs/proj/{pruned_id}/log"] = b"cached"
    project._job_logs[f"/home/dev/.ghosthand-jobs/proj/{kept_id}/log"] = b"keep"
    ok_reply = type(
        "Reply",
        (),
        {
            "exit_status": 0,
            "stdout": json.dumps(
                {
                    "pruned_job_ids": [pruned_id],
                    "pruned_count": 1,
                    "kept_count": 1,
                    "running_count": 0,
                    "freed_bytes": 42,
                }
            ),
        },
    )()
    connection.run = AsyncMock(return_value=ok_reply)
    result = await project.ssh_job_prune(keep=1)
    assert result["cwd"] == str(remote_root)
    assert result["pruned_job_ids"] == [pruned_id]
    assert f"/home/dev/.ghosthand-jobs/proj/{pruned_id}/log" not in project._job_logs
    assert f"/home/dev/.ghosthand-jobs/proj/{kept_id}/log" in project._job_logs

    connection.run = AsyncMock(side_effect=ConnectionResetError("drop"))
    connect.reset_mock()
    reply = await create_server(project).call_tool("ssh_job_prune", {"prune_all": True})
    assert isinstance(reply, CallToolResult) and reply.structuredContent
    assert reply.structuredContent["error_code"] == "CONNECTION_FAILED"
    assert reply.structuredContent["details"]["cwd"] == str(remote_root)
    connection.run.assert_awaited_once()


async def test_job_status_tail_lines_validation_and_reconnect(remote, mock_files):
    from dataclasses import replace

    from ghosthand.errors import GhosthandError

    project, connect, connection, sftp = remote
    job_id = "f" * 32

    with pytest.raises(GhosthandError, match="32 lowercase hex"):
        await project.ssh_job_status("bad-id")
    with pytest.raises(GhosthandError, match="Invalid log range"):
        await project.ssh_job_status(job_id, offset=-1)
    with pytest.raises(GhosthandError, match="tail_lines cannot be combined"):
        await project.ssh_job_status(job_id, offset=5, tail_lines=2)
    with pytest.raises(GhosthandError, match="tail_lines cannot be combined"):
        await project.ssh_job_status(job_id, length=500, tail_lines=2)
    connect.assert_not_awaited()

    log_data = b"line 1\nline 2\nline 3\nline 4\n"

    async def read_offset(size=-1, offset=None):
        start = 0 if offset is None else offset
        return log_data[start:] if size < 0 else log_data[start : start + size]

    from contextlib import asynccontextmanager
    from types import SimpleNamespace

    @asynccontextmanager
    async def open_log(_path, _mode, **_kwargs):
        yield SimpleNamespace(read=read_offset)

    sftp.open.side_effect = open_log
    ok_reply = SimpleNamespace(
        exit_status=0,
        stdout=json.dumps(
            {
                "state": "exited",
                "exit_code": 0,
                "duration_ms": 5,
                "log_path": f"/logs/{job_id}/log",
                "log_size": len(log_data),
            }
        ),
    )
    # First attempt drops transport; ssh_job_status reconnects once transparently.
    connection.run = AsyncMock(side_effect=[ConnectionResetError("drop"), ok_reply])
    tailed = await project.ssh_job_status(job_id, tail_lines=2)
    assert connect.await_count == 2
    assert connection.run.await_count == 2
    assert tailed["content"] == "line 3\nline 4\n"
    assert tailed["offset"] == len("line 1\nline 2\n")
    assert tailed["next_offset"] == len(log_data)
    assert tailed["available_chars"] == len(log_data)
    assert tailed["log_truncated"] is False

    # tail_lines=0 returns empty content with accurate available_chars and next_offset.
    connection.run = AsyncMock(return_value=ok_reply)
    zero = await project.ssh_job_status(job_id, tail_lines=0)
    assert zero["content"] == ""
    assert zero["offset"] == len(log_data)
    assert zero["next_offset"] == len(log_data)
    assert zero["available_chars"] == len(log_data)

    # Cap oversized tail to min(output_limit, OUTPUT_PAGE_CHARS * 2) aligned to a line boundary.
    project.settings = replace(project.settings, output_limit=10)
    capped = await project.ssh_job_status(job_id, tail_lines=4)
    assert capped["content"] == "line 4\n"
    assert capped["offset"] == len(log_data) - len("line 4\n")
    assert capped["next_offset"] == len(log_data)
    assert capped["available_chars"] == len(log_data)
    assert capped["log_truncated"] is True


async def test_job_status_line_aligned_paging_and_flexible_length(remote):
    from contextlib import asynccontextmanager
    from types import SimpleNamespace

    from ghosthand.settings import OUTPUT_LIMIT

    project, _, connection, sftp = remote
    job_id = "c" * 32
    multiline = "".join(f"job-line-{i:04d} ok\n" for i in range(1_600))  # 17 chars/line = 27,200
    raw = multiline.encode()

    async def read_offset(size=-1, offset=None):
        start = 0 if offset is None else offset
        return raw[start:] if size < 0 else raw[start : start + size]

    @asynccontextmanager
    async def open_log(_path, _mode, **_kwargs):
        yield SimpleNamespace(read=read_offset)

    sftp.open.side_effect = open_log
    ok_reply = SimpleNamespace(
        exit_status=0,
        stdout=json.dumps(
            {
                "state": "exited",
                "exit_code": 0,
                "duration_ms": 5,
                "log_path": f"/logs/{job_id}/log",
                "log_size": len(raw),
            }
        ),
    )
    connection.run = AsyncMock(return_value=ok_reply)

    # Default page size (8,000) aligns cleanly to line boundaries across all pages.
    collected: list[str] = []
    offset = 0
    while offset < len(multiline):
        page = await project.ssh_job_status(job_id, offset=offset)
        assert len(page["content"]) <= 8_000
        if page["next_offset"] < page["available_chars"]:
            assert page["content"].endswith("\n")
        collected.append(page["content"])
        offset = page["next_offset"]
    assert "".join(collected) == multiline

    # Explicit length > 8,000 up to 200,000 is honored without clamping and stays line-aligned.
    medium = await project.ssh_job_status(job_id, offset=0, length=10_000)
    assert medium["page_limit"] == 10_000
    assert "length_clamped_from" not in medium
    assert 8_000 < len(medium["content"]) <= 10_000
    assert medium["content"].endswith("\n")
    widened = await project.ssh_job_status(job_id, offset=0, length=20_000)
    assert widened["page_limit"] == 20_000
    assert "length_clamped_from" not in widened
    assert 12_000 < len(widened["content"]) <= 20_000
    assert widened["content"].endswith("\n")
    clamped = await project.ssh_job_status(job_id, offset=0, length=250_000)
    assert clamped["page_limit"] == 200_000
    assert clamped["length_clamped_from"] == 250_000
    assert clamped["content"] == multiline

    # Default length=None respects settings.output_limit when < 8,000 without clamping.
    from dataclasses import replace

    project.settings = replace(project.settings, output_limit=500)
    small_default = await project.ssh_job_status(job_id, offset=0)
    assert small_default["page_limit"] == 500
    assert "length_clamped_from" not in small_default
    assert len(small_default["content"]) <= 500
    project.settings = replace(project.settings, output_limit=OUTPUT_LIMIT)

    # Single line longer than page size falls back to raw slice for forward progress.
    long_job = "d" * 32
    raw = b"x" * 25_000
    connection.run = AsyncMock(
        return_value=SimpleNamespace(
            exit_status=0,
            stdout=json.dumps(
                {
                    "state": "exited",
                    "exit_code": 0,
                    "duration_ms": 5,
                    "log_path": f"/logs/{long_job}/log",
                    "log_size": len(raw),
                }
            ),
        )
    )
    fallback = await project.ssh_job_status(long_job, offset=0, length=12_000)
    assert len(fallback["content"]) == 12_000 and fallback["next_offset"] == 12_000


async def test_job_status_paging_aligns_standalone_cr_and_preserves_crlf(remote):
    from types import SimpleNamespace

    project, _, connection, sftp = remote
    raw = b""

    def fake_open(_path, _mode="rb", **_kwargs):
        class _Reader:
            async def __aenter__(self):
                return self

            async def __aexit__(self, *_exc):
                return False

            async def read(self, size=-1, offset=0):
                return raw[offset : offset + size] if size >= 0 else raw[offset:]

        return _Reader()

    sftp.open.side_effect = fake_open

    def set_log(job_id: str, payload: bytes) -> None:
        nonlocal raw
        raw = payload
        connection.run = AsyncMock(
            return_value=SimpleNamespace(
                exit_status=0,
                stdout=json.dumps(
                    {
                        "state": "exited",
                        "exit_code": 0,
                        "duration_ms": 2,
                        "log_path": f"/logs/{job_id}/log",
                        "log_size": len(raw),
                    }
                ),
            )
        )

    # Standalone CR lines: abc\rdef\rghi paged with length=6 aligns on CR boundaries.
    cr_job = "1" * 32
    set_log(cr_job, b"abc\rdef\rghi")
    pages: list[str] = []
    offset = 0
    while offset < len(raw):
        page = await project.ssh_job_status(cr_job, offset=offset, length=6)
        pages.append(page["content"])
        assert page["next_offset"] > offset
        offset = page["next_offset"]
    assert pages == ["abc\r", "def\r", "ghi"]

    # CRLF boundary: raw_end landing between \r and \n must never split \r\n.
    crlf_job = "2" * 32
    set_log(crlf_job, b"a\r\nbcd\r\nef")
    p1 = await project.ssh_job_status(crlf_job, offset=0, length=7)
    assert p1["content"] == "a\r\n" and p1["next_offset"] == 3
    p2 = await project.ssh_job_status(crlf_job, offset=p1["next_offset"], length=7)
    assert p2["content"] == "bcd\r\nef" and p2["next_offset"] == 10

    # Single CRLF line exceeding page length backs off 1 char instead of splitting \r\n.
    split_job = "3" * 32
    set_log(split_job, b"abc\r\ndef\r\nghi")
    parts: list[str] = []
    offset = 0
    while offset < len(raw):
        page = await project.ssh_job_status(split_job, offset=offset, length=4)
        assert not (
            page["content"].endswith("\r")
            and page["next_offset"] < len(raw)
            and raw[page["next_offset"] : page["next_offset"] + 1] == b"\n"
        )
        parts.append(page["content"])
        offset = page["next_offset"]
    assert "".join(parts) == "abc\r\ndef\r\nghi"


async def test_running_job_holds_back_trailing_cr_until_next_byte(remote):
    from types import SimpleNamespace

    project, _, connection, sftp = remote
    job_id = "4" * 32
    raw = b"hello\r"

    def fake_open(_path, _mode="rb", **_kwargs):
        class _Reader:
            async def __aenter__(self):
                return self

            async def __aexit__(self, *_exc):
                return False

            async def read(self, size=-1, offset=0):
                return raw[offset : offset + size] if size >= 0 else raw[offset:]

        return _Reader()

    sftp.open.side_effect = fake_open

    def set_state(payload: bytes, state: str = "running") -> None:
        nonlocal raw
        raw = payload
        connection.run = AsyncMock(
            return_value=SimpleNamespace(
                exit_status=0,
                stdout=json.dumps(
                    {
                        "state": state,
                        "exit_code": None if state == "running" else 0,
                        "duration_ms": 2,
                        "log_path": f"/logs/{job_id}/log",
                        "log_size": len(raw),
                    }
                ),
            )
        )

    # Trailing '\r' while running is held back so a following '\n' is never split across polls.
    set_state(b"hello\r", "running")
    p1 = await project.ssh_job_status(job_id, offset=0)
    assert p1["content"] == "" and p1["available_chars"] == 0

    set_state(b"hello\r\n", "running")
    p2 = await project.ssh_job_status(job_id, offset=0)
    assert p2["content"] == "hello\r\n" and p2["next_offset"] == 7

    # Non-trailing standalone '\r' publishes immediately while still holding back the final trailing '\r'.
    set_state(b"hello\r\na\rb\r", "running")
    p3 = await project.ssh_job_status(job_id, offset=7)
    assert p3["content"] == "a\r" and p3["next_offset"] == 9


async def test_job_prune_huge_int_older_than_days_rejected_without_overflow(remote):
    from ghosthand.daemon import _arguments
    from ghosthand.errors import GhosthandError

    project, connect, _, _ = remote
    huge = 10**310

    with pytest.raises(GhosthandError, match="finite") as direct_err:
        await project.ssh_job_prune(older_than_days=huge)
    assert direct_err.value.error_code == "INVALID_ARGUMENT"

    reply = await create_server(project).call_tool(
        "ssh_job_prune", {"older_than_days": huge}
    )
    assert isinstance(reply, CallToolResult) and reply.isError
    assert reply.structuredContent is not None
    assert reply.structuredContent["error_code"] == "INVALID_ARGUMENT"

    with pytest.raises(GhosthandError, match="finite") as daemon_err:
        _arguments("job_prune", {"older_than_days": huge})
    assert daemon_err.value.error_code == "INVALID_ARGUMENT"
    connect.assert_not_awaited()


async def test_job_start_absolute_cwd_unrestricted_and_writable_roots(
    remote, remote_root
):
    from dataclasses import replace
    from types import SimpleNamespace

    project, connect, connection, sftp = remote
    requests: list[dict] = []

    async def fake_run(_cmd, *, input="", **_kwargs):
        first_nl = input.index("\n")
        source_len = int(input[:first_nl])
        payload = json.loads(input[first_nl + 1 + source_len :])
        requests.append(payload)
        return SimpleNamespace(
            exit_status=0,
            stdout=json.dumps({"state": "running", "exit_code": None, "duration_ms": 0}),
        )

    connection.run = AsyncMock(side_effect=fake_run)

    # Default unrestricted mode allows explicit absolute cwd and passes restrict_to_root=False.
    res = await project.ssh_job_start("echo hi", cwd="/var/tmp")
    assert res["cwd"] == "/var/tmp"
    assert requests[-1]["root"] == remote_root
    assert requests[-1]["cwd"] == "/var/tmp"
    assert requests[-1]["restrict_to_root"] is False
    assert "cwd_roots" not in requests[-1]

    # Strict mode with empty writable_roots rejects absolute cwd before connecting.
    connect.reset_mock()
    project.settings = replace(project.settings, restrict_to_root=True)
    with pytest.raises(Exception) as strict_err:
        await project.ssh_job_start("echo hi", cwd="/var/tmp")
    assert getattr(strict_err.value, "error_code", None) == "PATH_OUTSIDE_ROOT"

    # writable_roots allows cwd inside writable_roots and sends canonical cwd_roots.
    project.settings = replace(
        project.settings,
        restrict_to_root=False,
        writable_roots=(PurePosixPath("/var/app"),),
    )
    sftp.realpath.side_effect = lambda p: p.replace("/var/app", "/mnt/app")
    ok = await project.ssh_job_start("echo hi", cwd="/var/app/sub")
    assert ok["cwd"] == "/mnt/app/sub"
    assert requests[-1]["root"] == remote_root
    assert requests[-1]["cwd"] == "/mnt/app/sub"
    assert requests[-1]["restrict_to_root"] is True
    assert requests[-1]["cwd_roots"] == [remote_root, "/mnt/app"]

    with pytest.raises(Exception) as outside_err:
        await project.ssh_job_start("echo hi", cwd="/etc")
    assert getattr(outside_err.value, "error_code", None) == "PATH_OUTSIDE_ROOT"


def test_linux_job_start_cwd_toctou_and_root_checks(tmp_path, monkeypatch):
    import io

    from ghosthand import linux_job

    root_dir = tmp_path / "proj"
    writable_dir = tmp_path / "writable"
    outside_dir = tmp_path / "outside"
    for d in (root_dir, writable_dir, outside_dir):
        d.mkdir()

    orig_cwd = os.getcwd()
    orig_chdir = os.chdir
    monkeypatch.setattr(linux_job, "_check_store_dir", lambda _p: None)
    monkeypatch.setattr(Path, "home", classmethod(lambda _cls: tmp_path))
    monkeypatch.setattr(os, "umask", lambda _m: 0o022)

    def run_start(req: dict, *, chdir_target: Path | None = None):
        monkeypatch.setattr(sys, "stdin", io.StringIO(json.dumps(req)))
        if chdir_target is not None:
            monkeypatch.setattr(os, "chdir", lambda _p: orig_chdir(chdir_target))
        else:
            monkeypatch.setattr(os, "chdir", orig_chdir)
        # Stop right after cwd validation (before directory.mkdir / os.fork).
        monkeypatch.setattr(
            Path,
            "mkdir",
            lambda self, *a, **kw: (_ for _ in ()).throw(RuntimeError("REACHED_MKDIR"))
            if self.name == req["job_id"]
            else None,
        )
        linux_job.main()

    try:
        # 1. Unrestricted mode allows outside_dir when actual cwd matches request["cwd"].
        with pytest.raises(RuntimeError, match="REACHED_MKDIR"):
            run_start(
                {
                    "action": "start",
                    "job_id": "a" * 32,
                    "root": str(root_dir),
                    "cwd": str(outside_dir),
                    "command": "true",
                    "restrict_to_root": False,
                }
            )

        # 2. TOCTOU symlink swap detected even when restrict_to_root=False.
        with pytest.raises(ValueError, match="cwd moved during startup"):
            run_start(
                {
                    "action": "start",
                    "job_id": "b" * 32,
                    "root": str(root_dir),
                    "cwd": str(writable_dir),
                    "command": "true",
                    "restrict_to_root": False,
                },
                chdir_target=outside_dir,
            )

        # 3. Restricted mode with cwd_roots allows writable_dir and rejects outside_dir.
        with pytest.raises(RuntimeError, match="REACHED_MKDIR"):
            run_start(
                {
                    "action": "start",
                    "job_id": "c" * 32,
                    "root": str(root_dir),
                    "cwd": str(writable_dir),
                    "command": "true",
                    "restrict_to_root": True,
                    "cwd_roots": [str(root_dir), str(writable_dir)],
                }
            )

        with pytest.raises(ValueError, match="cwd moved outside allowed roots"):
            run_start(
                {
                    "action": "start",
                    "job_id": "d" * 32,
                    "root": str(root_dir),
                    "cwd": str(outside_dir),
                    "command": "true",
                    "restrict_to_root": True,
                    "cwd_roots": [str(root_dir), str(writable_dir)],
                }
            )

        # 4. Legacy request without restrict_to_root / cwd_roots defaults to checking root.
        with pytest.raises(ValueError, match="cwd moved outside allowed roots"):
            run_start(
                {
                    "action": "start",
                    "job_id": "e" * 32,
                    "root": str(root_dir),
                    "cwd": str(outside_dir),
                    "command": "true",
                }
            )
    finally:
        orig_chdir(orig_cwd)


async def test_job_status_tail_lines_line_alignment(remote):
    from contextlib import asynccontextmanager
    from dataclasses import replace
    from types import SimpleNamespace

    project, _, connection, sftp = remote

    def serve_log(job_id: str, raw: bytes) -> None:
        async def read_offset(size=-1, offset=None):
            start = 0 if offset is None else offset
            return raw[start:] if size < 0 else raw[start : start + size]

        @asynccontextmanager
        async def open_log(_path, _mode, **_kwargs):
            yield SimpleNamespace(read=read_offset)

        sftp.open.side_effect = open_log
        connection.run = AsyncMock(
            return_value=SimpleNamespace(
                exit_status=0,
                stdout=json.dumps(
                    {
                        "state": "exited",
                        "exit_code": 0,
                        "duration_ms": 5,
                        "log_path": f"/logs/{job_id}/log",
                        "log_size": len(raw),
                    }
                ),
            )
        )

    # 1. Capped tail mid-line advances past the partial prefix to the next complete line.
    mid_job = "1" * 32
    mid_raw = b"alpha\nbeta-line\ngamma\ndelta\n"  # 6 + 10 + 6 + 6 = 28 bytes
    serve_log(mid_job, mid_raw)
    project.settings = replace(project.settings, output_limit=16)
    mid_res = await project.ssh_job_status(mid_job, tail_lines=4)
    # raw_tail[-16:] = "line\ngamma\ndelta\n" -> aligns to "gamma\ndelta\n"
    assert mid_res["content"] == "gamma\ndelta\n"
    assert mid_res["offset"] == len(mid_raw) - len("gamma\ndelta\n")
    assert mid_res["next_offset"] == len(mid_raw)
    assert mid_res["available_chars"] == len(mid_raw)
    assert mid_res["log_truncated"] is True

    # 2. Exact boundary (char right before -cap is '\n') keeps the full line cleanly.
    exact_job = "2" * 32
    exact_raw = b"aaaa\nbbbb\ncccc\n"  # 5 + 5 + 5 = 15 bytes
    serve_log(exact_job, exact_raw)
    project.settings = replace(project.settings, output_limit=10)
    exact_res = await project.ssh_job_status(exact_job, tail_lines=3)
    assert exact_res["content"] == "bbbb\ncccc\n"
    assert exact_res["offset"] == 5
    assert exact_res["next_offset"] == len(exact_raw)
    assert exact_res["available_chars"] == len(exact_raw)
    assert exact_res["log_truncated"] is True

    # 3. Single line longer than cap falls back to character slicing without returning empty text.
    long_job = "3" * 32
    long_raw = b"0123456789abcdefghij"  # 20 bytes, no newline
    serve_log(long_job, long_raw)
    project.settings = replace(project.settings, output_limit=10)
    long_res = await project.ssh_job_status(long_job, tail_lines=1)
    assert long_res["content"] == "abcdefghij"
    assert long_res["offset"] == 10
    assert long_res["next_offset"] == len(long_raw)
    assert long_res["available_chars"] == len(long_raw)
    assert long_res["log_truncated"] is True

    # Single long line ending with '\n' also keeps non-empty character slice.
    long_nl_job = "4" * 32
    long_nl_raw = b"0123456789abcdefghij\n"  # 21 bytes
    serve_log(long_nl_job, long_nl_raw)
    long_nl_res = await project.ssh_job_status(long_nl_job, tail_lines=1)
    assert long_nl_res["content"] == "bcdefghij\n"
    assert long_nl_res["offset"] == 11
    assert long_nl_res["next_offset"] == len(long_nl_raw)
    assert long_nl_res["available_chars"] == len(long_nl_raw)
    assert long_nl_res["log_truncated"] is True

    # 4. CR-delimited lines do not leave a partial prefix of the earlier line when capped.
    cr_job = "5" * 32
    first_cr = "a" * 90 + "\r"  # 91 chars
    second_cr = "b" * 50  # 50 chars
    cr_raw = (first_cr + second_cr).encode()
    serve_log(cr_job, cr_raw)
    project.settings = replace(project.settings, output_limit=100)
    cr_res = await project.ssh_job_status(cr_job, tail_lines=2)
    assert cr_res["content"] == second_cr
    assert cr_res["offset"] == len(first_cr)
    assert cr_res["next_offset"] == len(cr_raw)
    assert cr_res["available_chars"] == len(cr_raw)
    assert cr_res["log_truncated"] is True


def test_linux_job_shell_selection(monkeypatch):
    from ghosthand import linux_job

    valid_shells = {
        "/bin/bash",
        "/usr/bin/zsh",
        "/usr/sbin/nologin",
        "/bin/false",
        "/bin/true",
        "/usr/bin/fish",
        "/bin/csh",
    }
    exec_shells = set(valid_shells)

    monkeypatch.setattr(linux_job.os.path, "isfile", lambda p: p in valid_shells)
    monkeypatch.setattr(
        linux_job.os,
        "access",
        lambda p, mode: mode == os.X_OK and p in exec_shells,
    )

    monkeypatch.setenv("SHELL", "  /bin/bash  ")
    assert linux_job._job_shell() == "/bin/bash"

    monkeypatch.setenv("SHELL", "/usr/bin/zsh")
    assert linux_job._job_shell() == "/usr/bin/zsh"

    # Fallbacks to /bin/sh for unset, blank, relative, missing, non-executable, non-POSIX, and non-shell binaries.
    monkeypatch.delenv("SHELL", raising=False)
    assert linux_job._job_shell() == "/bin/sh"

    for invalid in (
        "",
        "   ",
        "bash",
        "./bash",
        "/nonexistent/shell",
        "/usr/sbin/nologin",
        "/bin/false",
        "/bin/true",
        "/usr/bin/fish",
        "/bin/csh",
    ):
        monkeypatch.setenv("SHELL", invalid)
        assert linux_job._job_shell() == "/bin/sh"

    # Non-regular or non-executable file falls back to /bin/sh.
    valid_shells.add("/tmp/not-exec")
    monkeypatch.setenv("SHELL", "/tmp/not-exec")
    assert linux_job._job_shell() == "/bin/sh"


def test_linux_job_group_has_live_process(tmp_path, monkeypatch):
    from ghosthand import linux_job

    self_pid = os.getpid()

    def write_stat(
        proc_root: Path, pid: int, comm: str, state: str, ppid: int, pgrp: int
    ) -> None:
        entry = proc_root / str(pid)
        entry.mkdir(parents=True, exist_ok=True)
        payload = f"{pid} ({comm}) {state} {ppid} {pgrp} {pgrp} 0 -1 0 0 0 0 0 0 0 20 0 1 0 100\n".encode()
        (entry / "stat").write_bytes(payload)
        tid_entry = entry / "task" / str(pid)
        tid_entry.mkdir(parents=True, exist_ok=True)
        (tid_entry / "stat").write_bytes(payload)

    # 1. Missing self stat (e.g. hidepid or unmounted /proc) returns None.
    empty_proc = tmp_path / "empty_proc"
    empty_proc.mkdir()
    assert linux_job._group_has_live_process(500, proc_root=empty_proc) is None

    # 2. Normal live process in target pgid returns True.
    proc_live = tmp_path / "proc_live"
    write_stat(proc_live, self_pid, "python3", "R", 1, self_pid)
    write_stat(proc_live, 500, "sh", "Z", self_pid, 500)
    write_stat(proc_live, 501, "sleep", "S", 500, 500)
    (proc_live / "self").mkdir()
    (proc_live / "cpuinfo").write_text("processor: 0\n")
    assert linux_job._group_has_live_process(500, proc_root=proc_live) is True

    # 3. Only zombie process in target pgid returns False.
    proc_zombie = tmp_path / "proc_zombie"
    write_stat(proc_zombie, self_pid, "python3", "R", 1, self_pid)
    write_stat(proc_zombie, 500, "sh", "Z", self_pid, 500)
    write_stat(proc_zombie, 600, "other", "S", 1, 600)
    assert linux_job._group_has_live_process(500, proc_root=proc_zombie) is False

    # 4. Missing leader /proc/<pgid>/stat returns None (untrusted procfs view);
    #    present zombie leader with no other group members returns False.
    assert linux_job._group_has_live_process(999, proc_root=proc_zombie) is None
    write_stat(proc_zombie, 999, "sh", "Z", self_pid, 999)
    assert linux_job._group_has_live_process(999, proc_root=proc_zombie) is False

    # 5. comm containing spaces, parentheses, and multiple ') ' tokens parses correctly.
    proc_weird = tmp_path / "proc_weird"
    write_stat(proc_weird, self_pid, "python3", "R", 1, self_pid)
    write_stat(proc_weird, 700, "my ) weird (proc) ) name", "S", 1, 700)
    assert linux_job._group_has_live_process(700, proc_root=proc_weird) is True

    write_stat(proc_weird, 700, "my ) weird (proc) ) name", "Z", 1, 700)
    assert linux_job._group_has_live_process(700, proc_root=proc_weird) is False

    # 6. Transiently vanishing / malformed single PID entries are ignored.
    proc_vanish = tmp_path / "proc_vanish"
    write_stat(proc_vanish, self_pid, "python3", "R", 1, self_pid)
    write_stat(proc_vanish, 800, "sh", "Z", self_pid, 800)
    (proc_vanish / "801").mkdir()  # vanished stat file -> FileNotFoundError
    (proc_vanish / "802").mkdir()
    (proc_vanish / "802" / "stat").write_bytes(b"corrupt-without-paren")
    (proc_vanish / "803").mkdir()
    (proc_vanish / "803" / "stat").write_bytes(b"803 (short) S 1\n")
    (proc_vanish / "804").mkdir()
    (proc_vanish / "804" / "stat").write_bytes(b"804 (badint) S 1 notanint\n")
    write_stat(proc_vanish, 805, "worker", "S", 1, 800)
    assert linux_job._group_has_live_process(800, proc_root=proc_vanish) is True

    (proc_vanish / "805" / "stat").unlink()
    assert linux_job._group_has_live_process(800, proc_root=proc_vanish) is False

    # 7. scandir OSError on proc_root returns None.
    monkeypatch.setattr(
        linux_job.os,
        "scandir",
        lambda _p: (_ for _ in ()).throw(PermissionError("denied")),
    )
    assert linux_job._group_has_live_process(500, proc_root=proc_live) is None


def test_linux_job_group_has_live_process_leader_and_permission_boundaries(
    tmp_path, monkeypatch
):
    from types import SimpleNamespace

    from ghosthand import linux_job

    self_pid = os.getpid()
    my_uid = 1000
    other_uid = 2000

    def write_stat(
        proc_root: Path, pid: int, comm: str, state: str, ppid: int, pgrp: int
    ) -> None:
        entry = proc_root / str(pid)
        entry.mkdir(parents=True, exist_ok=True)
        payload = f"{pid} ({comm}) {state} {ppid} {pgrp} {pgrp} 0 -1 0 0 0 0 0 0 0 20 0 1 0 100\n".encode()
        (entry / "stat").write_bytes(payload)
        tid_entry = entry / "task" / str(pid)
        tid_entry.mkdir(parents=True, exist_ok=True)
        (tid_entry / "stat").write_bytes(payload)

    proc_root = tmp_path / "proc"
    write_stat(proc_root, self_pid, "python3", "R", 1, self_pid)
    write_stat(proc_root, 500, "sh", "Z", self_pid, 500)
    write_stat(proc_root, 501, "blocked", "S", 1, 501)

    orig_read_bytes = Path.read_bytes
    orig_stat = linux_job.os.stat
    blocked_paths: set[Path] = set()
    uid_map: dict[Path, int | Exception] = {}

    def fake_read_bytes(self: Path) -> bytes:
        if self in blocked_paths:
            raise PermissionError("EACCES")
        return orig_read_bytes(self)

    def fake_stat(path, *args, **kwargs):
        p = Path(path)
        if p in uid_map:
            entry = uid_map[p]
            if isinstance(entry, Exception):
                raise entry
            return SimpleNamespace(st_uid=entry)
        return orig_stat(path, *args, **kwargs)

    monkeypatch.setattr(linux_job.os, "getuid", lambda: my_uid, raising=False)
    monkeypatch.setattr(Path, "read_bytes", fake_read_bytes)
    monkeypatch.setattr(linux_job.os, "stat", fake_stat)

    # 1. Leader /proc/<pgid>/stat unreadable returns None.
    blocked_paths.add(proc_root / "500" / "stat")
    assert linux_job._group_has_live_process(500, proc_root=proc_root) is None
    blocked_paths.clear()

    # 2. Same-user PID stat raising PermissionError with no live process returns None.
    blocked_paths.add(proc_root / "501" / "stat")
    uid_map[proc_root / "501"] = my_uid
    assert linux_job._group_has_live_process(500, proc_root=proc_root) is None

    # 3. Different-user PID stat raising PermissionError still returns False.
    uid_map[proc_root / "501"] = other_uid
    assert linux_job._group_has_live_process(500, proc_root=proc_root) is False

    # 4. Directory itself unreadable when checking uid cannot prove another user -> returns None.
    uid_map[proc_root / "501"] = PermissionError("dir denied")
    assert linux_job._group_has_live_process(500, proc_root=proc_root) is None

    # 5. Directory vanished between stat read and os.stat -> skipped, returns False.
    uid_map[proc_root / "501"] = FileNotFoundError("gone")
    assert linux_job._group_has_live_process(500, proc_root=proc_root) is False

    # 6. Same-user unreadable PID does not override a confirmed live member in pgid.
    uid_map[proc_root / "501"] = my_uid
    write_stat(proc_root, 502, "worker", "S", 500, 500)
    assert linux_job._group_has_live_process(500, proc_root=proc_root) is True


def test_linux_job_group_has_live_process_multithreaded_zombie_leader_and_threads(
    tmp_path, monkeypatch
):
    from types import SimpleNamespace

    from ghosthand import linux_job

    self_pid = os.getpid()
    my_uid = 1000

    def write_stat_file(
        path: Path, pid: int, comm: str, state: str, ppid: int, pgrp: int
    ) -> None:
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_bytes(
            f"{pid} ({comm}) {state} {ppid} {pgrp} {pgrp} 0 -1 0 0 0 0 0 0 0 20 0 1 0 100\n".encode()
        )

    proc_root = tmp_path / "proc"
    write_stat_file(proc_root / str(self_pid) / "stat", self_pid, "python3", "R", 1, self_pid)
    write_stat_file(proc_root / "500" / "stat", 500, "sh", "Z", self_pid, 500)
    # Child process in pgid=500 whose main thread exited (Z), with sibling thread 511 still alive (S).
    write_stat_file(proc_root / "510" / "stat", 510, "mt-app", "Z", 500, 500)
    write_stat_file(proc_root / "510" / "task" / "510" / "stat", 510, "mt-app", "Z", 500, 500)
    write_stat_file(proc_root / "510" / "task" / "511" / "stat", 511, "worker", "S", 500, 500)

    # 1. Live sibling thread (S) -> True.
    assert linux_job._group_has_live_process(500, proc_root=proc_root) is True

    # 2. Live sibling thread (R) -> True.
    write_stat_file(proc_root / "510" / "task" / "511" / "stat", 511, "worker", "R", 500, 500)
    assert linux_job._group_has_live_process(500, proc_root=proc_root) is True

    # 3. All threads zombie (Z) -> False (leader 500 also has its own zombie task entry).
    write_stat_file(proc_root / "500" / "task" / "500" / "stat", 500, "sh", "Z", self_pid, 500)
    write_stat_file(proc_root / "510" / "task" / "511" / "stat", 511, "worker", "Z", 500, 500)
    assert linux_job._group_has_live_process(500, proc_root=proc_root) is False

    # 3b. Missing task dir while proc_dir still exists (restricted procfs ENOENT) -> None.
    import shutil

    shutil.rmtree(proc_root / "510" / "task")
    assert linux_job._group_has_live_process(500, proc_root=proc_root) is None
    write_stat_file(proc_root / "510" / "task" / "510" / "stat", 510, "mt-app", "Z", 500, 500)
    write_stat_file(proc_root / "510" / "task" / "511" / "stat", 511, "worker", "Z", 500, 500)

    # 4. Unreadable task directory for same-user zombie in pgid -> None (maps to lost).
    orig_scandir = linux_job.os.scandir
    orig_stat = linux_job.os.stat
    blocked_task_dir = proc_root / "510" / "task"

    def fake_scandir(path):
        if Path(path) == blocked_task_dir:
            raise PermissionError("task denied")
        return orig_scandir(path)

    def fake_stat(path, *args, **kwargs):
        if Path(path) == proc_root / "510":
            return SimpleNamespace(st_uid=my_uid)
        return orig_stat(path, *args, **kwargs)

    monkeypatch.setattr(linux_job.os, "getuid", lambda: my_uid, raising=False)
    monkeypatch.setattr(linux_job.os, "scandir", fake_scandir)
    monkeypatch.setattr(linux_job.os, "stat", fake_stat)
    assert linux_job._group_has_live_process(500, proc_root=proc_root) is None


def test_linux_job_supervise_marks_lost_when_proc_unreadable(tmp_path, monkeypatch):
    from types import SimpleNamespace

    from ghosthand import linux_job

    job_dir = tmp_path / ("a" * 32)
    job_dir.mkdir()

    fake_child = SimpleNamespace(pid=4321, stdout=SimpleNamespace(fileno=lambda: 99))
    monkeypatch.setattr(linux_job.os, "setsid", lambda: None, raising=False)
    monkeypatch.setattr(linux_job.os, "dup2", lambda _a, _b: 0)
    monkeypatch.setattr(linux_job.subprocess, "Popen", lambda *_a, **_kw: fake_child)
    monkeypatch.setattr(linux_job.os, "set_blocking", lambda _fd, _b: None, raising=False)
    monkeypatch.setattr(
        linux_job,
        "identity",
        lambda pid, live=False: [pid, pid, pid, 100],
    )
    orig_read_text = Path.read_text

    def fake_read_text(self: Path, *args, **kwargs) -> str:
        if self.as_posix() == "/proc/sys/kernel/random/boot_id":
            return "boot-id-1\n"
        return orig_read_text(self, *args, **kwargs)

    monkeypatch.setattr(Path, "read_text", fake_read_text)
    monkeypatch.setattr(linux_job.os, "write", lambda _fd, data: len(data))
    monkeypatch.setattr(linux_job.os, "close", lambda _fd: None)
    monkeypatch.setattr(linux_job.select, "select", lambda *_a, **_kw: ([99], [], []))
    monkeypatch.setattr(linux_job.os, "read", lambda _fd, _n: b"")
    monkeypatch.setattr(linux_job.os, "P_PID", 0, raising=False)
    monkeypatch.setattr(linux_job.os, "WEXITED", 1, raising=False)
    monkeypatch.setattr(linux_job.os, "WNOHANG", 2, raising=False)
    monkeypatch.setattr(linux_job.os, "WNOWAIT", 4, raising=False)
    monkeypatch.setattr(linux_job.os, "CLD_EXITED", 1, raising=False)
    monkeypatch.setattr(
        linux_job.os,
        "waitid",
        lambda *_a, **_kw: SimpleNamespace(si_code=1, si_status=0),
        raising=False,
    )
    monkeypatch.setattr(linux_job, "_group_has_live_process", lambda _pgid: None)

    linux_job.supervise(job_dir, "true", "/workspace", ready=42, job_umask=0o022)
    saved = json.loads((job_dir / "state").read_text())
    assert saved["state"] == "lost"


def test_job_bootstrap_cmd_is_single_line_and_shell_safe():
    import shlex

    from ghosthand.remote_jobs import _JOB_BOOTSTRAP_CMD, _JOB_BOOTSTRAP_SCRIPT

    assert "\n" not in _JOB_BOOTSTRAP_CMD
    assert "!" not in _JOB_BOOTSTRAP_CMD
    assert _JOB_BOOTSTRAP_CMD.startswith("/bin/sh -c ")
    assert "\n" not in _JOB_BOOTSTRAP_SCRIPT
    assert "'" not in _JOB_BOOTSTRAP_SCRIPT
    assert "!" not in _JOB_BOOTSTRAP_SCRIPT
    assert "command -v python3" in _JOB_BOOTSTRAP_SCRIPT
    assert "GH_JOB_ERR=NO_PYTHON3" in _JOB_BOOTSTRAP_SCRIPT
    assert "GH_JOB_ERR=OLD_PYTHON3" in _JOB_BOOTSTRAP_SCRIPT
    assert "sys.version_info < (3, 9)" in _JOB_BOOTSTRAP_SCRIPT
    # Verify shlex splitting and embedded Python syntax.
    tokens = shlex.split(_JOB_BOOTSTRAP_CMD)
    assert tokens[:2] == ["/bin/sh", "-c"]
    assert tokens[2] == _JOB_BOOTSTRAP_SCRIPT
    py_code = shlex.split(_JOB_BOOTSTRAP_SCRIPT.split("exec ", 1)[1])[3]
    compile(py_code, "<job_bootstrap>", "exec")


@pytest.mark.parametrize(
    ("exit_status", "stderr", "expected_msg"),
    [
        (
            127,
            "GH_JOB_ERR=NO_PYTHON3\n",
            "Remote background jobs require python3 (3.9+), which was not found on the remote host",
        ),
        (
            127,
            b"GH_JOB_ERR=NO_PYTHON3\n",
            "Remote background jobs require python3 (3.9+), which was not found on the remote host",
        ),
        (
            126,
            "GH_JOB_ERR=OLD_PYTHON3\n",
            "Remote background jobs require Python 3.9 or newer on the remote host",
        ),
        (
            126,
            b"GH_JOB_ERR=OLD_PYTHON3\n",
            "Remote background jobs require Python 3.9 or newer on the remote host",
        ),
        (
            127,
            "sh: 1: /bin/sh: not found\n",
            "Job helper failed; check status before retrying",
        ),
        (
            127,
            None,
            "Job helper failed; check status before retrying",
        ),
        (
            126,
            "permission denied\n",
            "Job helper failed; check status before retrying",
        ),
        (
            126,
            "",
            "Job helper failed; check status before retrying",
        ),
        (
            1,
            "Traceback (most recent call last):\nRuntimeError: boom\n",
            "Job helper failed; check status before retrying",
        ),
        (
            1,
            "GH_JOB_ERR=NO_PYTHON3\n",
            "Job helper failed; check status before retrying",
        ),
        (
            127,
            "GH_JOB_ERR=OLD_PYTHON3\n",
            "Job helper failed; check status before retrying",
        ),
    ],
)
async def test_run_helper_classifies_python_unavailable_and_generic_failures(
    exit_status, stderr, expected_msg
):
    from types import SimpleNamespace
    from typing import cast

    from ghosthand.backend import RemoteConnection
    from ghosthand.errors import GhosthandError
    from ghosthand.remote_jobs import _run_helper

    conn = cast(
        RemoteConnection,
        SimpleNamespace(
            run=AsyncMock(
                return_value=SimpleNamespace(
                    exit_status=exit_status, stdout="", stderr=stderr
                )
            )
        ),
    )
    with pytest.raises(GhosthandError) as exc_info:
        await _run_helper(conn, {"action": "list", "root": "/workspace"})
    assert exc_info.value.error_code == "JOB_UNAVAILABLE"
    assert str(exc_info.value) == expected_msg


async def test_run_helper_invalid_stdout_keeps_original_message():
    from types import SimpleNamespace
    from typing import cast

    from ghosthand.backend import RemoteConnection
    from ghosthand.errors import GhosthandError
    from ghosthand.remote_jobs import _run_helper

    conn = cast(
        RemoteConnection,
        SimpleNamespace(
            run=AsyncMock(
                return_value=SimpleNamespace(
                    exit_status=0, stdout="not-valid-json", stderr=""
                )
            )
        ),
    )
    with pytest.raises(GhosthandError) as exc_info:
        await _run_helper(conn, {"action": "list", "root": "/workspace"})
    assert exc_info.value.error_code == "JOB_UNAVAILABLE"
    assert str(exc_info.value) == "Invalid job helper response"
