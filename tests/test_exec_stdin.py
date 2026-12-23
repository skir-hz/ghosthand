# pyright: standard
import asyncio
import base64
import codecs
import errno
import io
import os
import re
import shlex
import shutil
import sys
from pathlib import PurePosixPath
from types import SimpleNamespace
from typing import Any, cast
from unittest.mock import AsyncMock, Mock

import asyncssh
import pytest
from mcp.types import CallToolResult

from ghosthand import cli
from ghosthand.daemon import _arguments
from ghosthand.errors import GhosthandError
from ghosthand.exec_output import OutputBuffer, collect_streams
from ghosthand.mcp_server import _accepts_raw_str, create_server
from ghosthand.project import SSHProject
from ghosthand.remote_exec import run_command
from ghosthand.settings import Settings
from ghosthand.wsl_backend import _TextStreamWriter

_MARKER_RE = re.compile(r'GH-STDIN-[0-9a-f]{32}')


def _b64(data: str | bytes) -> str:
    raw = data.encode("utf-8") if isinstance(data, str) else data
    return base64.b64encode(raw).decode("ascii")


class FakeRequest:
    def __init__(self, monkeypatch, result: dict[str, Any] | None = None):
        self.calls: list[dict[str, Any]] = []
        self.result = result or {
            "stdout": "ok\n",
            "stderr": "",
            "exit_code": 0,
            "process_state": "exited",
            "duration_ms": 2,
            "timed_out": False,
        }

        def fake(action, params=None, **kwargs):
            self.calls.append({"action": action, "params": params or {}, **kwargs})
            return dict(self.result)

        monkeypatch.setattr(cli, "request", fake)


def _set_stdin(monkeypatch, data: bytes) -> None:
    monkeypatch.setattr(
        sys, "stdin", SimpleNamespace(buffer=io.BytesIO(data))
    )


def _make_stdin_process(
    *,
    marker: str | None = None,
    ack: str | None = None,
    stdout_chunks: list[str] | None = None,
    stderr_chunks: list[str] | None = None,
    exit_code: int = 0,
    drain_error: BaseException | None = None,
    write_error: BaseException | None = None,
    write_eof_error: BaseException | None = None,
):
    writes: list[str] = []
    events: list[str] = []

    def write(chunk: str) -> None:
        events.append(f"write:{len(chunk)}")
        if write_error is not None and chunk != "start\n":
            raise write_error
        writes.append(chunk)

    async def drain() -> None:
        events.append("drain")
        if drain_error is not None and len(writes) > 1:
            raise drain_error

    def write_eof() -> None:
        events.append("write_eof")
        if write_eof_error is not None:
            raise write_eof_error

    lines = ["123\n"]
    if ack is not None:
        lines.append(ack)
    elif marker is not None:
        lines.append(f"{marker}\n")

    out_iter = iter([*(stdout_chunks or []), ""])
    err_iter = iter([*(stderr_chunks or []), ""])

    async def read_out(_size: int) -> str:
        return next(out_iter, "")

    async def read_err(_size: int) -> str:
        return next(err_iter, "")

    proc = SimpleNamespace(
        stdin=SimpleNamespace(write=write, drain=drain, write_eof=write_eof),
        stdout=SimpleNamespace(read=AsyncMock(side_effect=read_out)),
        stderr=SimpleNamespace(
            readline=AsyncMock(side_effect=lines),
            read=AsyncMock(side_effect=read_err),
        ),
        wait_closed=AsyncMock(),
        returncode=exit_code,
        close=Mock(),
        writes=writes,
        events=events,
    )
    return proc


# ---------------------------------------------------------------------------
# WSL _TextStreamWriter.drain()
# ---------------------------------------------------------------------------


async def test_wsl_text_stream_writer_drain_normal_closing_and_errors():
    underlying = SimpleNamespace(
        is_closing=Mock(return_value=False),
        write=Mock(),
        drain=AsyncMock(),
        can_write_eof=Mock(return_value=True),
        write_eof=Mock(),
        close=Mock(),
    )
    writer = _TextStreamWriter(cast(asyncio.StreamWriter, underlying))
    await writer.drain()
    underlying.drain.assert_awaited_once()

    # Returns early when stream is already closing.
    underlying.drain.reset_mock()
    underlying.is_closing.return_value = True
    await writer.drain()
    underlying.drain.assert_not_awaited()

    # Suppresses peer-closed pipe / reset errors cleanly, but propagates unexpected OS errors.
    underlying.is_closing.return_value = False
    win_broken = OSError("broken pipe")
    win_broken.winerror = 109  # type: ignore[attr-defined]
    win_no_data = OSError("no data")
    win_no_data.winerror = 232  # type: ignore[attr-defined]
    for exc in (
        BrokenPipeError(),
        ConnectionResetError(),
        OSError(errno.EPIPE, "epipe"),
        OSError(errno.ECONNRESET, "reset"),
        win_broken,
        win_no_data,
    ):
        underlying.drain = AsyncMock(side_effect=exc)
        await writer.drain()
        underlying.drain.assert_awaited_once()

    underlying.drain = AsyncMock(side_effect=OSError(errno.EIO, "io failure"))
    with pytest.raises(OSError) as err_info:
        await writer.drain()
    assert err_info.value.errno == errno.EIO


# ---------------------------------------------------------------------------
# remote_exec & collect_streams
# ---------------------------------------------------------------------------


async def test_exec_stdin_handshake_and_payloads(remote):
    project, _, connection, _ = remote
    captured_procs: list[Any] = []

    async def fake_create_process(command: str, **_kwargs):
        match = _MARKER_RE.search(command)
        assert match is not None, command
        proc = _make_stdin_process(marker=match.group(0), stdout_chunks=["echoed\n"])
        captured_procs.append((command, proc))
        return proc

    connection.create_process.side_effect = fake_create_process

    # Normal UTF-8 stdin including quotes, newlines, multibyte text.
    payload = "hello 'world' \"quoted\"\n中文🎉\r\nline3"
    res = await project.ssh_exec("cat", stdin=payload)
    assert res["exit_code"] == 0
    assert res["stdout"] == "echoed\n"
    _, proc = captured_procs[-1]
    assert proc.writes[0] == "start\n"
    assert "".join(proc.writes[1:]) == payload
    assert proc.events[-1] == "write_eof"
    # Handshake drained start\n BEFORE sending payload and did NOT call write_eof after start\n.
    assert proc.events[:3] == ["write:6", "drain", f"write:{len(payload)}"]

    # Empty string stdin="" is valid and sends EOF without data chunks.
    res_empty = await project.ssh_exec("cat", stdin="")
    assert res_empty["exit_code"] == 0
    _, proc_empty = captured_procs[-1]
    assert proc_empty.writes == ["start\n"]
    assert proc_empty.events == ["write:6", "drain", "write_eof"]


async def test_exec_stdin_merge_stderr_places_redir_after_ready_marker(remote):
    project, _, connection, _ = remote
    captured_command: list[str] = []

    async def fake_create_process(command: str, **_kwargs):
        captured_command.append(command)
        match = _MARKER_RE.search(command)
        assert match is not None
        return _make_stdin_process(marker=match.group(0), stdout_chunks=["merged\n"])

    connection.create_process.side_effect = fake_create_process
    res = await project.ssh_exec("cat", merge_stderr=True, stdin="data\n")
    assert res["exit_code"] == 0
    assert res["stdout"] == "merged\n"
    tokens = shlex.split(captured_command[0])
    assert tokens[:2] == ["/bin/sh", "-c"]
    wrapper = shlex.split(tokens[2])[-3]
    match = _MARKER_RE.search(wrapper)
    assert match is not None
    marker_pos = wrapper.index(match.group(0))
    exec_pos = wrapper.index('exec "$sh_bin" -c "$1" 2>&1')
    assert marker_pos < exec_pos


async def test_exec_stdin_validation_and_blacklist_isolation(remote):
    project, connect, connection, _ = remote
    project.settings = Settings(
        "example.com",
        "developer",
        PurePosixPath("/srv/project"),
        "verified_hosts",
        command_blacklist=(re.compile(r"rm -rf /"),),
    )

    # Non-string stdin rejected before connecting.
    for bad in (123, True, False, ["a"], {"a": 1}):
        with pytest.raises(GhosthandError) as exc_info:
            await project.ssh_exec("cat", stdin=cast(str, bad))
        assert exc_info.value.error_code == "INVALID_ARGUMENT"
    connect.assert_not_awaited()

    # Command blacklist must NOT reject data passed via stdin.
    async def fake_create_process(command: str, **_kwargs):
        match = _MARKER_RE.search(command)
        assert match is not None
        return _make_stdin_process(marker=match.group(0), stdout_chunks=["ok\n"])

    connection.create_process.side_effect = fake_create_process
    res = await project.ssh_exec("cat", stdin="rm -rf / is just text data\n")
    assert res["exit_code"] == 0
    assert res["stdout"] == "ok\n"


def _make_control_process(returncode: int = 0):
    return SimpleNamespace(
        stdin=SimpleNamespace(write_eof=Mock()),
        wait_closed=AsyncMock(),
        returncode=returncode,
        close=Mock(),
    )


@pytest.mark.parametrize("ack_line", ["wrong-marker\n", ""])
async def test_exec_stdin_failed_ready_marker_raises(remote, ack_line):
    project, _, connection, _ = remote
    proc = _make_stdin_process(ack=ack_line)
    control = _make_control_process(returncode=0)
    connection.create_process.side_effect = [proc, control]

    with pytest.raises(GhosthandError) as exc_info:
        await project.ssh_exec("cat", stdin="hello\n")
    assert exc_info.value.error_code == "EXEC_START_FAILED"
    assert proc.writes == ["start\n"]
    assert connection.create_process.call_count == 2
    cancel_cmd = connection.create_process.call_args_list[1].args[0]
    assert cancel_cmd.endswith(" sh 123")
    control.stdin.write_eof.assert_called_once()
    control.close.assert_called_once()
    proc.close.assert_called_once()


async def test_exec_cancels_process_group_on_stream_read_error(remote):
    project, _, connection, _ = remote
    proc = _make_stdin_process()
    proc.stdout.read = AsyncMock(side_effect=RuntimeError("stream read exploded"))
    control = _make_control_process(returncode=0)
    connection.create_process.side_effect = [proc, control]

    with pytest.raises(RuntimeError, match="stream read exploded"):
        await project.ssh_exec("cat")
    assert connection.create_process.call_count == 2
    cancel_cmd = connection.create_process.call_args_list[1].args[0]
    assert cancel_cmd.endswith(" sh 123")
    control.stdin.write_eof.assert_called_once()
    control.close.assert_called_once()
    proc.close.assert_called_once()


async def test_collect_streams_large_stdin_concurrent_with_large_stdout_no_deadlock():
    """Simulate a tiny bounded OS pipe where sequential feed-then-read would deadlock."""
    payload = ("0123456789abcdef\n" * 12_000)  # > 200 KiB
    assert len(payload) > 128 * 1024

    in_queue: asyncio.Queue[str | None] = asyncio.Queue(maxsize=2)
    out_queue: asyncio.Queue[str | None] = asyncio.Queue(maxsize=2)
    pending_chunks: list[str] = []

    class BackpressuredStdin:
        def write(self, data: str) -> None:
            pending_chunks.append(data)

        async def drain(self) -> None:
            while pending_chunks:
                await in_queue.put(pending_chunks.pop(0))

        def write_eof(self) -> None:
            # Flush any remaining chunk before EOF sentinel.
            while pending_chunks:
                in_queue.put_nowait(pending_chunks.pop(0))
            in_queue.put_nowait(None)

    async def remote_cat() -> None:
        while True:
            chunk = await in_queue.get()
            if chunk is None:
                await out_queue.put(None)
                return
            await out_queue.put(chunk)

    class BackpressuredStdout:
        def __init__(self) -> None:
            self._buf = ""
            self._eof = False

        async def read(self, size: int) -> str:
            while not self._buf and not self._eof:
                chunk = await out_queue.get()
                if chunk is None:
                    self._eof = True
                else:
                    self._buf += chunk
            out, self._buf = self._buf[:size], self._buf[size:]
            return out

    cat_task = asyncio.create_task(remote_cat())
    proc = SimpleNamespace(
        stdin=BackpressuredStdin(),
        stdout=BackpressuredStdout(),
        stderr=SimpleNamespace(read=AsyncMock(return_value="")),
        wait_closed=AsyncMock(side_effect=lambda: cat_task),
        returncode=0,
    )
    stdout_buf = OutputBuffer(len(payload) + 1024)
    stderr_buf = OutputBuffer(1024)

    code = await asyncio.wait_for(
        collect_streams(proc, stdout_buf, stderr_buf, stdin_data=payload),
        timeout=5.0,
    )
    assert code == 0
    assert stdout_buf.display() == payload
    assert stderr_buf.display() == ""


@pytest.mark.parametrize(
    ("phase", "error"),
    [
        ("write", BrokenPipeError("broken pipe")),
        ("drain", ConnectionResetError("reset")),
        ("drain", OSError(errno.EPIPE, "epipe")),
        ("drain", OSError(errno.ECONNRESET, "connreset")),
        ("write_eof", BrokenPipeError("eof broken")),
    ],
)
async def test_collect_streams_early_remote_exit_ignores_stdin_errors(phase, error):
    kwargs: dict[str, Any] = {
        "stdout_chunks": ["first-line\n"],
        "exit_code": 0,
    }
    kwargs[f"{phase}_error"] = error
    proc = _make_stdin_process(**kwargs)
    # Seed start\n so drain_error triggers on payload write.
    proc.writes.append("start\n")
    stdout_buf = OutputBuffer(1024)
    stderr_buf = OutputBuffer(1024)

    code = await collect_streams(
        proc, stdout_buf, stderr_buf, stdin_data="x" * 40_000
    )
    assert code == 0
    assert stdout_buf.display() == "first-line\n"


@pytest.mark.parametrize(
    "error",
    [
        asyncssh.ConnectionLost("transport dropped"),
        OSError(errno.EIO, "unexpected io error"),
    ],
)
async def test_collect_streams_propagates_non_pipe_stdin_errors(error):
    proc = _make_stdin_process(stdout_chunks=["first-line\n"], drain_error=error)
    proc.writes.append("start\n")
    stdout_buf = OutputBuffer(1024)
    stderr_buf = OutputBuffer(1024)

    with pytest.raises(type(error)):
        await collect_streams(proc, stdout_buf, stderr_buf, stdin_data="x" * 40_000)


@pytest.fixture
async def linux_shell(tmp_path):
    launcher: list[str] = []
    env = dict(os.environ)
    if os.name == "nt":
        if not shutil.which("wsl.exe"):
            pytest.skip("real shell verification requires Linux or WSL")
        launcher = ["wsl.exe", "--exec"]
        env["WSL_UTF8"] = "1"

    async def spawn(command: str):
        return await asyncio.create_subprocess_exec(
            *launcher,
            "sh",
            "-c",
            'printf "\\nGH-TEST-READY\\n" >&2; exec sh -c "$1"',
            "_",
            command,
            cwd=tmp_path,
            env=env,
            stdin=asyncio.subprocess.PIPE,
            stdout=asyncio.subprocess.PIPE,
            stderr=asyncio.subprocess.PIPE,
        )

    check = await spawn("command -v setsid >/dev/null && pwd")
    cwd, _ = await asyncio.wait_for(check.communicate(), 15)
    if check.returncode:
        pytest.skip("real shell verification requires Linux setsid")
    return spawn, cwd.decode().strip()


async def test_exec_stdin_real_linux_shell_roundtrip_large_and_early_exit(linux_shell):
    spawn, cwd = linux_shell

    async def create_process(command: str, **_kwargs):
        proc = await spawn(command)
        assert proc.stdin is not None
        assert proc.stdout is not None
        assert proc.stderr is not None
        while True:
            line = await proc.stderr.readline()
            if not line or line.rstrip(b"\r\n") == b"GH-TEST-READY":
                break

        def text_reader(reader):
            decoder = codecs.getincrementaldecoder("utf-8")("strict")

            async def read(size: int) -> str:
                while True:
                    raw = await reader.read(size)
                    if not raw:
                        return decoder.decode(b"", final=True)
                    text = decoder.decode(raw, final=False)
                    if text:
                        return text

            async def readline() -> str:
                raw = await reader.readline()
                return decoder.decode(raw, final=not raw)

            return SimpleNamespace(read=read, readline=readline)

        class RealProcess:
            stdin = _TextStreamWriter(proc.stdin)
            stdout = text_reader(proc.stdout)
            stderr = text_reader(proc.stderr)
            wait_closed = proc.wait

            def close(self) -> None:
                self.stdin.write_eof()

            async def aclose(self) -> None:
                if proc.returncode is None:
                    proc.kill()
                await proc.wait()

            @property
            def returncode(self) -> int | None:
                return proc.returncode

        return RealProcess()

    conn = cast(
        asyncssh.SSHClientConnection, SimpleNamespace(create_process=create_process)
    )
    project = SSHProject(
        Settings("local", "test", PurePosixPath(cwd), "unused", output_limit=250_000)
    )

    # 1. Multibyte UTF-8 + newlines roundtrip with no bytes swallowed by `read -r start`.
    sample = "first line\n中文测试 🚀\n'single' \"double\" $HOME\n"
    res = await run_command(
        project, conn, "cat", PurePosixPath(cwd), timeout=15, stdin=sample
    )
    assert res["exit_code"] == 0
    assert res["stdout"] == sample
    assert res["stderr"] == ""

    # 2. Large (>128 KiB) bidirectional stdin+stdout without deadlocking.
    large = ("line-" + "a" * 60 + "\n") * 2500  # ~165 KiB
    assert len(large) > 128 * 1024
    res_large = await run_command(
        project, conn, "cat", PurePosixPath(cwd), timeout=15, stdin=large
    )
    assert res_large["exit_code"] == 0
    assert res_large["stdout"] == large

    # 3. Early remote exit without reading stdin completes cleanly.
    res_early = await run_command(
        project, conn, "printf done", PurePosixPath(cwd), timeout=15, stdin=large
    )
    assert res_early["exit_code"] == 0
    assert res_early["stdout"] == "done"

    # 4. Empty stdin produces empty output.
    res_empty = await run_command(
        project, conn, "cat", PurePosixPath(cwd), timeout=15, stdin=""
    )
    assert res_empty["exit_code"] == 0
    assert res_empty["stdout"] == ""

    # 5. merge_stderr=True works with stdin without polluting stderr ack.
    res_merged = await run_command(
        project,
        conn,
        "cat; printf 'err-msg\\n' >&2",
        PurePosixPath(cwd),
        timeout=15,
        merge_stderr=True,
        stdin="out-msg\n",
    )
    assert res_merged["exit_code"] == 0
    assert res_merged["stdout"] == "out-msg\nerr-msg\n"
    assert res_merged["stderr"] == ""

    # 6. Multi-byte Chinese character positioned across the 8192-byte read chunk boundary.
    split_sample = "a" * 8191 + "中文境界测试\n" + "b" * 100
    res_split = await run_command(
        project, conn, "cat", PurePosixPath(cwd), timeout=15, stdin=split_sample
    )
    assert res_split["exit_code"] == 0
    assert res_split["stdout"] == split_sample
    assert res_split["stderr"] == ""


async def test_exec_stdin_works_across_tier2_and_tier3_launchers(linux_shell, tmp_path):
    spawn, cwd = linux_shell
    check_py = await spawn("command -v python3 >/dev/null 2>&1")
    await check_py.communicate()
    check_bb = await spawn("command -v busybox >/dev/null 2>&1")
    await check_bb.communicate()
    if check_py.returncode != 0 and check_bb.returncode != 0:
        pytest.skip("requires python3 or busybox to test fallback tiers")

    def make_scoped_conn(bin_posix: str):
        async def create_process(command: str, **_kwargs):
            proc = await spawn(
                f"export PATH={shlex.quote(bin_posix)} SHELL=/bin/sh; {command}"
            )
            assert proc.stdin is not None
            assert proc.stdout is not None
            assert proc.stderr is not None
            while True:
                line = await proc.stderr.readline()
                if not line or line.rstrip(b"\r\n") == b"GH-TEST-READY":
                    break

            def text_reader(reader):
                decoder = codecs.getincrementaldecoder("utf-8")("strict")

                async def read(size: int) -> str:
                    while True:
                        raw = await reader.read(size)
                        if not raw:
                            return decoder.decode(b"", final=True)
                        text = decoder.decode(raw, final=False)
                        if text:
                            return text

                async def readline() -> str:
                    raw = await reader.readline()
                    return decoder.decode(raw, final=not raw)

                return SimpleNamespace(read=read, readline=readline)

            class RealProcess:
                stdin = _TextStreamWriter(proc.stdin)
                stdout = text_reader(proc.stdout)
                stderr = text_reader(proc.stderr)
                wait_closed = proc.wait

                def close(self) -> None:
                    self.stdin.write_eof()

                async def aclose(self) -> None:
                    if proc.returncode is None:
                        proc.kill()
                    await proc.wait()

                @property
                def returncode(self) -> int | None:
                    return proc.returncode

            return RealProcess()

        return cast(
            asyncssh.SSHClientConnection, SimpleNamespace(create_process=create_process)
        )

    project = SSHProject(
        Settings("local", "test", PurePosixPath(cwd), "unused", output_limit=250_000)
    )
    payload = "tier-stdin-line1\n中文数据 🎉\n'quoted' \"text\"\n"

    # Tier 2 (python3 -I fallback, no setsid).
    if check_py.returncode == 0:
        bin2 = tmp_path / "t2_bin"
        bin2.mkdir()
        setup2 = await spawn(
            f'ln -s "$(command -v python3)" {shlex.quote(cwd + "/t2_bin/python3")} && '
            f'ln -s "$(command -v cat)" {shlex.quote(cwd + "/t2_bin/cat")}'
        )
        await setup2.communicate()
        assert setup2.returncode == 0
        res2 = await run_command(
            project,
            make_scoped_conn(f"{cwd}/t2_bin"),
            "cat",
            PurePosixPath(cwd),
            timeout=15,
            stdin=payload,
        )
        assert res2["exit_code"] == 0
        assert res2["stdout"] == payload
        assert res2["stderr"] == ""

    # Tier 3 (plain BusyBox-style setsid without --wait, no python3).
    bin3 = tmp_path / "t3_bin"
    bin3.mkdir()
    if check_bb.returncode == 0:
        (bin3 / "setsid").write_text(
            "#!/bin/sh\n"
            'case "${1:-}" in --wait) exit 1 ;; esac\n'
            'exec /usr/bin/busybox setsid "$@"\n',
            encoding="utf-8",
            newline="\n",
        )
    else:
        (bin3 / "setsid").write_text(
            "#!/bin/sh\n"
            'case "${1:-}" in --wait) exit 1 ;; esac\n'
            'exec /usr/bin/python3 -I -c "import os,sys; os.setsid(); os.execvp(sys.argv[1], sys.argv[1:])" "$@"\n',
            encoding="utf-8",
            newline="\n",
        )
    setup3 = await spawn(
        f"chmod +x {shlex.quote(cwd + '/t3_bin/setsid')} && "
        f'ln -s "$(command -v cat)" {shlex.quote(cwd + "/t3_bin/cat")}'
    )
    await setup3.communicate()
    assert setup3.returncode == 0
    res3 = await run_command(
        project,
        make_scoped_conn(f"{cwd}/t3_bin"),
        "cat",
        PurePosixPath(cwd),
        timeout=15,
        stdin=payload,
    )
    assert res3["exit_code"] == 0
    assert res3["stdout"] == payload
    assert res3["stderr"] == ""


# ---------------------------------------------------------------------------
# CLI --input* options, dash normalization, mutual exclusion, and hints
# ---------------------------------------------------------------------------


def test_cli_exec_input_modes(monkeypatch, capsys, tmp_path):
    fake = FakeRequest(monkeypatch)

    # Default (no --input*): stdin key omitted for backward compatibility.
    assert cli.main(["exec", "cat"]) == 0
    assert "stdin" not in fake.calls[-1]["params"]
    capsys.readouterr()

    # --input inline UTF-8 text (including CRLF and empty string).
    assert cli.main(["exec", "--input", "hello\r\n中文\n", "--", "cat"]) == 0
    assert fake.calls[-1]["params"]["command"] == "cat"
    assert fake.calls[-1]["params"]["stdin"] == "hello\r\n中文\n"
    capsys.readouterr()

    assert cli.main(["exec", "--input", "", "cat"]) == 0
    assert fake.calls[-1]["params"]["stdin"] == ""
    capsys.readouterr()

    exact_text = "\ufeffa\r\n中文\n"
    wrapped_b64 = _b64(exact_text)[:6] + "\r\n " + _b64(exact_text)[6:]

    # --input-stdin strips PowerShell UTF-8 BOM and preserves CRLF.
    _set_stdin(monkeypatch, b"\xef\xbb\xbfrow1\r\n\xe4\xb8\xad\xe6\x96\x87\r\n")
    assert cli.main(["exec", "--input-stdin", "--", "python3", "-"]) == 0
    assert fake.calls[-1]["params"]["stdin"] == "row1\r\n中文\r\n"
    capsys.readouterr()

    # --input-stdin-b64 strips outer PowerShell BOM from ASCII Base64, keeps inner BOM & CRLF exact.
    _set_stdin(monkeypatch, b"\xef\xbb\xbf" + wrapped_b64.encode("ascii"))
    assert cli.main(["exec", "--input-stdin-b64", "--", "python3", "-"]) == 0
    assert fake.calls[-1]["params"]["stdin"] == exact_text
    capsys.readouterr()

    # --input-file reads exact UTF-8 bytes (preserving BOM & CRLF).
    data_file = tmp_path / "payload.txt"
    data_file.write_bytes(exact_text.encode("utf-8"))
    assert cli.main(["exec", "--input-file", str(data_file), "cat"]) == 0
    assert fake.calls[-1]["params"]["stdin"] == exact_text
    capsys.readouterr()

    # Allowed combinations: --from-file + --input-stdin, --command-b64 + --input-stdin-b64, --stdin + --input.
    script_file = tmp_path / "run.sh"
    script_file.write_bytes(b"cat\r\n")
    _set_stdin(monkeypatch, b"from-pipe\n")
    assert cli.main(["exec", "--from-file", str(script_file), "--input-stdin"]) == 0
    assert fake.calls[-1]["params"]["command"] == "cat\n"
    assert fake.calls[-1]["params"]["stdin"] == "from-pipe\n"
    capsys.readouterr()

    _set_stdin(monkeypatch, _b64("b64-data").encode("ascii"))
    assert (
        cli.main(["exec", "--command-b64", _b64("cat"), "--input-stdin-b64"]) == 0
    )
    assert fake.calls[-1]["params"]["command"] == "cat"
    assert fake.calls[-1]["params"]["stdin"] == "b64-data"
    capsys.readouterr()

    _set_stdin(monkeypatch, b"cat\r\n")
    assert cli.main(["exec", "--stdin", "--input", "inline-data"]) == 0
    assert fake.calls[-1]["params"]["command"] == "cat\n"
    assert fake.calls[-1]["params"]["stdin"] == "inline-data"
    capsys.readouterr()


def test_cli_exec_input_dash_normalization_and_remote_cmd_safety(monkeypatch, capsys):
    fake = FakeRequest(monkeypatch)

    # Leading-dash --input value before -- is normalized.
    assert cli.main(["exec", "--input", "-foo", "--", "cat"]) == 0
    assert fake.calls[-1]["params"]["command"] == "cat"
    assert fake.calls[-1]["params"]["stdin"] == "-foo"
    capsys.readouterr()

    # Leading-dash --input value without -- (before positional command) is normalized.
    assert cli.main(["exec", "--timeout", "10", "--input", "-bar", "cat"]) == 0
    assert fake.calls[-1]["params"]["command"] == "cat"
    assert fake.calls[-1]["params"]["timeout"] == 10
    assert fake.calls[-1]["params"]["stdin"] == "-bar"
    capsys.readouterr()

    # Single-dash value "-".
    assert cli.main(["exec", "--input", "-", "--", "cat"]) == 0
    assert fake.calls[-1]["params"]["stdin"] == "-"
    capsys.readouterr()

    # Remote command containing `--input -foo` MUST NOT be mangled (with or without `--`).
    assert cli.main(["exec", "python3", "--input", "-foo"]) == 0
    assert "stdin" not in fake.calls[-1]["params"]
    assert fake.calls[-1]["params"]["command"] == "python3 --input -foo"
    capsys.readouterr()

    assert (
        cli.main(["exec", "--cwd", "sub", "python3", "-c", "print('--input')", "--input", "-foo"])
        == 0
    )
    assert "stdin" not in fake.calls[-1]["params"]
    assert fake.calls[-1]["params"]["cwd"] == "sub"
    assert (
        fake.calls[-1]["params"]["command"]
        == "python3 -c 'print('\"'\"'--input'\"'\"')' --input -foo"
    )
    capsys.readouterr()

    assert cli.main(["exec", "--input", "-in", "tool", "--input", "-remote"]) == 0
    assert fake.calls[-1]["params"]["stdin"] == "-in"
    assert fake.calls[-1]["params"]["command"] == "tool --input -remote"
    capsys.readouterr()

    # Known exec flag right after --input is NOT swallowed as its value.
    calls_before = len(fake.calls)
    assert cli.main(["exec", "--input", "--cwd", "cat"]) == 2
    assert len(fake.calls) == calls_before
    capsys.readouterr()


def test_cli_exec_double_dash_option_values(monkeypatch, capsys):
    fake = FakeRequest(monkeypatch)

    # `--input=--` and `--input=-- -- cat` must pass literal "--" instead of Python 3.12's [].
    assert cli.main(["exec", "--input=--", "cat"]) == 0
    assert fake.calls[-1]["params"]["command"] == "cat"
    assert fake.calls[-1]["params"]["stdin"] == "--"
    capsys.readouterr()

    assert cli.main(["exec", "--input=--", "--", "cat"]) == 0
    assert fake.calls[-1]["params"]["command"] == "cat"
    assert fake.calls[-1]["params"]["stdin"] == "--"
    capsys.readouterr()

    # `--input -- -- cat`: bare `--` terminates option parsing, cleanly failing with exit 2.
    calls_before = len(fake.calls)
    assert cli.main(["exec", "--input", "--", "--", "cat"]) == 2
    assert len(fake.calls) == calls_before
    capsys.readouterr()

    # `--command-b64=--` produces INVALID_ARGUMENT (never AttributeError).
    assert cli.main(["exec", "--command-b64=--"]) == 1
    err = capsys.readouterr().err
    assert "INVALID_ARGUMENT" in err
    assert "--command-b64 must be valid Base64" in err
    assert len(fake.calls) == calls_before


def test_cli_exec_stdin_error_hints_and_exclusions(monkeypatch, capsys, tmp_path):
    fake = FakeRequest(monkeypatch)

    # Helpful error when --stdin or --stdin-b64 is combined with trailing command args.
    for bad in (
        ["exec", "--stdin", "python3", "-"],
        ["exec", "--stdin-b64", "--", "python3", "-"],
        ["exec", "--stdin-b64", "cat"],
    ):
        assert cli.main(bad) == 1
        err = capsys.readouterr().err
        assert "INVALID_ARGUMENT" in err
        assert "--input-stdin" in err
        assert "--input-stdin-b64" in err

    # Mutual exclusion between command local stdin and data local stdin.
    for bad in (
        ["exec", "--stdin", "--input-stdin"],
        ["exec", "--stdin", "--input-stdin-b64"],
        ["exec", "--stdin-b64", "--input-stdin"],
        ["exec", "--stdin-b64", "--input-stdin-b64"],
    ):
        assert cli.main(bad) == 1
        err = capsys.readouterr().err
        assert "Cannot read both the command and --input-stdin/--input-stdin-b64" in err

    # Multiple --input* flags and removed --input-b64 rejected by argparse.
    for bad in (
        ["exec", "--input-b64", _b64("b"), "cat"],
        ["exec", "--input", "a", "--input-stdin", "cat"],
        ["exec", "--input-stdin", "--input-stdin-b64", "cat"],
        ["exec", "--input-file", str(tmp_path / "x"), "--input", "a", "cat"],
    ):
        assert cli.main(bad) == 2
        capsys.readouterr()

    # Invalid encodings / missing file on --input* flags.
    _set_stdin(monkeypatch, b"\xff\xfe")
    assert cli.main(["exec", "--input-stdin", "cat"]) == 1
    assert "stdin must be UTF-8 text" in capsys.readouterr().err

    _set_stdin(monkeypatch, b"not-b64!")
    assert cli.main(["exec", "--input-stdin-b64", "cat"]) == 1
    assert "INVALID_ARGUMENT" in capsys.readouterr().err

    _set_stdin(monkeypatch, _b64(b"\xff\xfe").encode("ascii"))
    assert cli.main(["exec", "--input-stdin-b64", "cat"]) == 1
    assert "valid UTF-8" in capsys.readouterr().err

    _set_stdin(monkeypatch, "中文".encode())
    assert cli.main(["exec", "--input-stdin-b64", "cat"]) == 1
    assert "stdin must be ASCII Base64" in capsys.readouterr().err

    assert cli.main(["exec", "--input-file", str(tmp_path / "missing.txt"), "cat"]) == 1
    assert "Cannot read local file" in capsys.readouterr().err

    # `job start` must NOT accept --input* flags and must NOT suggest unsupported --input-stdin.
    assert cli.main(["job", "start", "--input", "hi", "cat"]) == 2
    capsys.readouterr()

    for bad in (
        ["job", "start", "--stdin", "cat"],
        ["job", "start", "--stdin-b64", "cat"],
    ):
        assert cli.main(bad) == 1
        err = capsys.readouterr().err
        assert "INVALID_ARGUMENT" in err
        assert "--input-stdin" not in err

    # `exec --help` lists remaining input flags and omits removed --input-b64.
    assert cli.main(["exec", "--help"]) == 0
    help_text = capsys.readouterr().out
    for flag in ("--input", "--input-stdin", "--input-stdin-b64", "--input-file"):
        assert flag in help_text
    assert "--input-b64" not in help_text

    assert fake.calls == []


# ---------------------------------------------------------------------------
# Daemon _arguments("exec", ...)
# ---------------------------------------------------------------------------


def test_daemon_arguments_exec_stdin():
    default_args = _arguments("exec", {"command": "cat"})
    assert default_args["stdin"] is None

    assert _arguments("exec", {"command": "cat", "stdin": None})["stdin"] is None
    assert _arguments("exec", {"command": "cat", "stdin": ""})["stdin"] == ""
    assert _arguments("exec", {"command": "cat", "stdin": "hello\n"})["stdin"] == "hello\n"

    for bad in (123, True, False, ["a"], {"a": 1}):
        with pytest.raises(GhosthandError) as exc_info:
            _arguments("exec", {"command": "cat", "stdin": bad})
        assert exc_info.value.error_code == "INVALID_ARGUMENT"
        assert exc_info.value.details.get("fields") == ["stdin"]


# ---------------------------------------------------------------------------
# MCP ssh_exec stdin schema, JSON-string preservation, and strict rejection
# ---------------------------------------------------------------------------


async def test_mcp_ssh_exec_stdin_accepts_strings_including_json_and_rejects_non_strings(
    remote,
):
    project, connect, connection, _ = remote
    server = create_server(project)

    tools = await server.list_tools()
    exec_tool = next(tool for tool in tools if tool.name == "ssh_exec")
    assert "stdin" in exec_tool.inputSchema["properties"]

    # Non-string stdin values rejected strictly before touching SSH.
    for bad in (123, True, False, ["a"], {"a": 1}):
        result = await server.call_tool("ssh_exec", {"command": "cat", "stdin": bad})
        assert isinstance(result, CallToolResult) and result.isError
        assert result.structuredContent is not None
        assert result.structuredContent["error_code"] == "INVALID_ARGUMENT"
    connect.assert_not_awaited()

    seen_procs: list[Any] = []

    async def fake_create_process(command: str, **_kwargs):
        match = _MARKER_RE.search(command)
        assert match is not None
        proc = _make_stdin_process(marker=match.group(0), stdout_chunks=["ok\n"])
        seen_procs.append(proc)
        return proc

    connection.create_process.side_effect = fake_create_process

    # Valid strings — including JSON literals, 5000-digit ints, and deeply nested brackets — must arrive verbatim!
    for sample in (
        '{"a": 1}',
        "[1, 2]",
        "null",
        "true",
        "123",
        "9" * 5000,
        "[" * 1500 + "]" * 1500,
        "",
        "中文\n",
    ):
        result = await server.call_tool("ssh_exec", {"command": "cat", "stdin": sample})
        assert isinstance(result, CallToolResult) and not result.isError
        proc = seen_procs[-1]
        assert "".join(proc.writes[1:]) == sample


async def test_mcp_strict_func_metadata_does_not_match_list_of_str(remote, process):
    project, _, connection, _ = remote
    project.sudo_enabled = True
    server = create_server(project)

    assert _accepts_raw_str(str) is True
    assert _accepts_raw_str(str | None) is True
    assert _accepts_raw_str(list[str]) is False
    assert _accepts_raw_str(list[str] | None) is False

    # list[str] parameters preserve FastMCP's original JSON pre-parsing behavior.
    connection.create_process.side_effect = None
    connection.create_process.return_value = process("./app.py\x001:needle\n")
    search_res = await server.call_tool(
        "ssh_search", {"pattern": "needle", "globs": '["*.py"]'}
    )
    assert isinstance(search_res, CallToolResult) and not search_res.isError
    assert search_res.structuredContent is not None
    assert search_res.structuredContent["matches"] == [
        {"path": "app.py", "line": 1, "text": "needle"}
    ]

    sudo_tool = next(
        t for t in server._tool_manager.list_tools() if t.name == "ssh_sudo_exec"
    )
    pre_parsed = sudo_tool.fn_metadata.pre_parse_json({"argv": '["/usr/bin/id"]'})
    assert pre_parsed["argv"] == ["/usr/bin/id"]
