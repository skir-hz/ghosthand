# pyright: standard
import asyncio
import os
import shlex
import shutil
from pathlib import PurePosixPath
from types import SimpleNamespace
from typing import cast

import anyio
import asyncssh
import pytest
from asyncssh.constants import FILEXFER_TYPE_DIRECTORY, FILEXFER_TYPE_REGULAR
from mcp.types import CallToolResult

from ghosthand.errors import GhosthandError
from ghosthand.mcp_server import create_server
from ghosthand.project import SSHProject
from ghosthand.remote_exec import (
    _MAX_MATCH_TEXT,
    _TRUNCATED_PREFIX,
    _TRUNCATED_SUFFIX,
    _git_grep_pathspecs,
    _truncate_match_text,
    run_command,
)
from ghosthand.settings import OUTPUT_LIMIT, Settings


async def test_exec_captures_independent_streams_and_quotes_cwd(
    remote, process, remote_root
):
    project, _, connection, _ = remote
    running = process("start:" + "x" * OUTPUT_LIMIT + ":end", "diagnostic", 7)
    connection.create_process.side_effect = None
    connection.create_process.return_value = running
    cwd = "it's here"
    result = await project.ssh_exec("work; more", cwd=cwd)
    assert result["exit_code"] == 7
    assert result["process_state"] == "exited"
    assert result["stderr"] == "diagnostic"
    assert not result["stderr_truncated"]
    assert not result["timed_out"]
    assert result["stdout_truncated"]
    assert result["stdout_total_chars"] == OUTPUT_LIMIT + 10
    assert result["stdout_cached_chars"] == OUTPUT_LIMIT + 10
    assert "stderr_total_chars" not in result
    assert len(result["stdout"]) == OUTPUT_LIMIT
    before, marker, after = result["stdout"].split("\n")
    assert result["stdout_omitted_offset"] == len(before)
    assert before.startswith("start:") and after.endswith(":end")
    assert f"{OUTPUT_LIMIT + 10 - len(before + after)} characters omitted" in marker
    assert result["cwd"] == f"{remote_root}/{cwd}"
    assert result["request_id"]
    assert result["target"] == "developer@example.com:22"
    command = connection.create_process.call_args.args[0]
    tokens = shlex.split(command)
    q_cwd = shlex.quote(f"{remote_root}/{cwd}")
    assert tokens[:2] == ["/bin/sh", "-c"]
    assert tokens[2].startswith(
        f'cd -P {q_cwd} && [ "$PWD" = {q_cwd} ] || exit 125; '
    )
    assert 'exec "$gh_setsid" --wait /bin/sh -c "$1" "$2" "$3"' in tokens[2]
    assert tokens[-1] == "work; more"
    running.stdin.write.assert_called_once_with("start\n")
    running.stdin.write_eof.assert_called_once()
    running.close.assert_called_once()


@pytest.mark.parametrize(
    ("status", "state"),
    [(0, "terminated"), (1, "still_running"), (2, "unknown")],
)
async def test_exec_timeout_cancels_group_and_keeps_partial_output(
    remote, status, state, process
):
    project, _, connection, _ = remote
    running = process()

    async def stdout(_size):
        if running.stdout.read.await_count == 1:
            return "working\rpartial DB_PASS\x1b[0mWORD=synthetic\r"
        await asyncio.Event().wait()

    running.stdout.read.side_effect = stdout
    control = process(exit_code=status)
    connection.create_process.side_effect = [running, control]
    result = await project.ssh_exec("long-running", timeout=1)
    running.close.assert_called_once()
    assert result["exit_code"] is None
    assert result["timed_out"]
    assert result["error_code"] == "TIMEOUT"
    assert result["process_state"] == state
    assert result["request_id"]
    assert result["stdout"] == "partial DB_PASSWORD=[REDACTED]"
    control.close.assert_called_once()
    cancel = shlex.split(connection.create_process.call_args.args[0])
    assert cancel[-1] == "123"
    assert cancel[2].index("kill -TERM") < cancel[2].index("kill -KILL")


async def test_timeout_before_group_id_does_not_start_command(remote, process):
    project, _, connection, _ = remote
    running = process()

    async def await_group():
        await asyncio.Event().wait()

    running.stderr.readline.side_effect = await_group
    connection.create_process.side_effect = None
    connection.create_process.return_value = running
    result = await project.ssh_exec("long-running", timeout=1)
    assert result["timed_out"]
    assert result["process_state"] == "unknown"
    connection.create_process.assert_awaited_once()
    running.stdin.write.assert_not_called()
    running.close.assert_called_once()


@pytest.fixture
async def linux_shell(tmp_path):
    launcher = []
    env = dict(os.environ)
    if os.name == "nt":
        if not shutil.which("wsl.exe"):
            pytest.skip("process-group verification requires Linux or WSL")
        launcher = ["wsl.exe", "--exec"]
        env["WSL_UTF8"] = "1"

    async def spawn(command):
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

    check = await spawn(
        "command -v setsid >/dev/null && command -v git >/dev/null && pwd"
    )
    cwd, _ = await asyncio.wait_for(check.communicate(), 15)
    if check.returncode:
        pytest.skip("process-group verification requires Linux setsid and git")
    return spawn, cwd.decode().strip()


def shell_connection(spawn) -> asyncssh.SSHClientConnection:
    async def create_process(command, **_kwargs):
        proc = await spawn(command)
        while True:
            line = await proc.stderr.readline()
            if not line or line.rstrip(b"\r\n") == b"GH-TEST-READY":
                break

        def text_reader(reader):
            async def read(size):
                return (await reader.read(size)).decode("utf-8", errors="replace")

            async def readline():
                return (await reader.readline()).decode("utf-8", errors="replace")

            return SimpleNamespace(read=read, readline=readline)

        class Process:
            stdin = SimpleNamespace(
                write=lambda text: proc.stdin.write(text.encode()),
                write_eof=proc.stdin.close,
            )
            stdout = text_reader(proc.stdout)
            stderr = text_reader(proc.stderr)
            wait_closed = proc.wait
            close = proc.stdin.close

            async def aclose(self):
                if proc.returncode is None:
                    proc.kill()
                await proc.wait()

            @property
            def returncode(self):
                return proc.returncode

        return Process()

    # The local shell implements only the connection method used by run_command.
    return cast(
        asyncssh.SSHClientConnection, SimpleNamespace(create_process=create_process)
    )


async def test_exec_timeout_stops_real_linux_group_including_term_resistant_child(
    linux_shell, tmp_path
):
    spawn, cwd = linux_shell
    project = SSHProject(Settings("local", "test", PurePosixPath(cwd), "unused"))
    command = (
        "(trap '' TERM; while [ ! -e stop ]; do echo child >> child.log; sleep 0.05; done) & "
        "while [ ! -e stop ]; do echo parent >> parent.log; sleep 0.05; done"
    )
    try:
        result = await run_command(
            project, shell_connection(spawn), command, PurePosixPath(cwd), timeout=2
        )
        assert result["timed_out"]
        assert result["process_state"] == "terminated"
        paths = [tmp_path / "parent.log", tmp_path / "child.log"]
        contents = [path.read_bytes() for path in paths]
        assert all(contents)
        await asyncio.sleep(0.3)
        assert [path.read_bytes() for path in paths] == contents
    finally:
        (tmp_path / "stop").touch()


async def test_anyio_cancel_stops_running_linux_group(linux_shell, tmp_path):
    spawn, cwd = linux_shell
    project = SSHProject(Settings("local", "test", PurePosixPath(cwd), "unused"))
    heartbeat = tmp_path / "heartbeat"
    cancelled = False

    async def run():
        nonlocal cancelled
        try:
            await run_command(
                project,
                shell_connection(spawn),
                "while [ ! -f stop ]; do echo tick >> heartbeat; sleep 0.05; done",
                PurePosixPath(cwd),
                timeout=30,
            )
        except asyncio.CancelledError:
            cancelled = True
            raise

    try:
        with anyio.fail_after(10):
            async with anyio.create_task_group() as tasks:
                tasks.start_soon(run)
                while not heartbeat.exists():
                    await anyio.sleep(0.05)
                tasks.cancel_scope.cancel()
        assert cancelled
        contents = heartbeat.read_bytes()
        assert contents
        await anyio.sleep(0.3)
        assert heartbeat.read_bytes() == contents
    finally:
        (tmp_path / "stop").touch()


@pytest.mark.parametrize("backend", ["rg", "git", None])
async def test_search_shell_backends(remote, linux_shell, tmp_path, backend):
    spawn, cwd = linux_shell
    project, _, connection, sftp = remote
    project.settings = Settings("local", "test", PurePosixPath(cwd), "unused")
    if backend == "rg":
        check = await spawn("command -v rg")
        await check.communicate()
        if check.returncode:
            pytest.skip("ripgrep backend verification requires Linux rg")
    (tmp_path / "bin").mkdir()
    commands = ["sh", "setsid", "awk"]
    if backend:
        commands.append(backend)
    setup = await spawn(
        f"for tool in {' '.join(commands)}; do "
        'ln -s "$(command -v "$tool")" "bin/$tool" || exit 1; done'
    )
    _, stderr = await setup.communicate()
    assert setup.returncode == 0, stderr

    async def spawn_backend(command):
        return await spawn(
            f"export PATH={shlex.quote(cwd + '/bin')} SHELL=/bin/sh "
            f"GIT_CONFIG_COUNT=1 GIT_CONFIG_KEY_0=grep.column GIT_CONFIG_VALUE_0=true; {command}"
        )

    local = shell_connection(spawn_backend)
    connection.create_process.side_effect = local.create_process
    if backend is None:
        error = await create_server(project).call_tool(
            "ssh_search", {"pattern": "needle"}
        )
        assert isinstance(error, CallToolResult)
        assert error.structuredContent is not None
        assert error.isError
        assert error.structuredContent["error_code"] == "SEARCH_BACKEND_MISSING"
        return
    (tmp_path / ".gitignore").write_text("ignored\n", encoding="utf-8")
    for name in ("visible", ".hidden", "ignored"):
        (tmp_path / name).write_text("my needle.*:more\n", encoding="utf-8")
    (tmp_path / "decoy").write_text("needle:more\n", encoding="utf-8")
    assert (await project.ssh_search("needle.*"))["matches"] == [
        {"path": "visible", "line": 1, "text": "my needle.*:more"}
    ]
    assert {
        match["path"]
        for match in (await project.ssh_search("needle.*", include_hidden=True))[
            "matches"
        ]
    } == {"visible", ".hidden"}
    (tmp_path / "sub").mkdir()
    (tmp_path / "sub" / "visible").write_text("needle\n", encoding="utf-8")
    assert (await project.ssh_search("needle", "sub"))["matches"] == [
        {"path": "sub/visible", "line": 1, "text": "needle"}
    ]
    sftp.stat.return_value.type = FILEXFER_TYPE_REGULAR
    ignored = await project.ssh_search("needle", "ignored", include_hidden=True)
    assert ignored["exit_code"] == 1
    assert ignored["matches"] == []
    assert (await project.ssh_search("needle", "visible"))["matches"][0][
        "path"
    ] == "visible"

    # Explicit hidden sub_path searches inside dotfiles/dotdirs even when include_hidden=False.
    (tmp_path / ".github" / "workflows").mkdir(parents=True)
    (tmp_path / ".github" / "workflows" / "ci.yml").write_text(
        "run: workflow_needle\n", encoding="utf-8"
    )
    sftp.stat.return_value.type = FILEXFER_TYPE_DIRECTORY
    gh = await project.ssh_search("workflow_needle", ".github/workflows")
    assert gh["matches"] == [
        {"path": ".github/workflows/ci.yml", "line": 1, "text": "run: workflow_needle"}
    ]

    # Long minified line does not starve subsequent matches in the 20KB OutputBuffer.
    (tmp_path / "min").mkdir()
    (tmp_path / "min" / "01_bundle.min.js").write_text(
        "var a='" + ("x" * 25_000) + "long_needle" + ("y" * 25_000) + "';\r\n",
        encoding="utf-8",
        newline="\n",
    )
    (tmp_path / "min" / "02_app.js").write_text(
        "const x = 'long_needle';\n", encoding="utf-8", newline="\n"
    )
    long_res = await project.ssh_search("long_needle", "min")
    by_path = {m["path"]: m for m in long_res["matches"]}
    assert set(by_path) == {"min/01_bundle.min.js", "min/02_app.js"}
    bundle_text = by_path["min/01_bundle.min.js"]["text"]
    assert "long_needle" in bundle_text
    assert bundle_text.startswith(_TRUNCATED_PREFIX)
    assert bundle_text.endswith(_TRUNCATED_SUFFIX)
    assert "\r" not in bundle_text
    assert len(bundle_text) <= 535
    assert by_path["min/02_app.js"]["text"] == "const x = 'long_needle';"

    # Match positions, special characters, overlong patterns, and long paths (> 200 chars).
    (tmp_path / "win").mkdir()
    (tmp_path / "win" / "start.txt").write_text(
        "aa" + "edge_needle" + ("b" * 900) + "\r\n", encoding="utf-8", newline="\n"
    )
    (tmp_path / "win" / "end.txt").write_text(
        ("c" * 900) + "edge_needle" + "dd\r\n", encoding="utf-8", newline="\n"
    )
    edge_res = await project.ssh_search("edge_needle", "win")
    edge_by_path = {m["path"]: m["text"] for m in edge_res["matches"]}
    start_text = edge_by_path["win/start.txt"]
    assert "edge_needle" in start_text
    assert not start_text.startswith(_TRUNCATED_PREFIX)
    assert start_text.endswith(_TRUNCATED_SUFFIX)
    assert "\r" not in start_text
    assert len(start_text) == _MAX_MATCH_TEXT + len(_TRUNCATED_SUFFIX)
    end_text = edge_by_path["win/end.txt"]
    assert "edge_needle" in end_text
    assert end_text.startswith(_TRUNCATED_PREFIX)
    assert not end_text.endswith(_TRUNCATED_SUFFIX)
    assert "\r" not in end_text
    assert len(end_text) == len(_TRUNCATED_PREFIX) + _MAX_MATCH_TEXT

    special_pat = r"""needle.*'"\$%s`"""
    (tmp_path / "win" / "special.txt").write_text(
        ("p" * 800) + special_pat + ("q" * 800) + "\n", encoding="utf-8"
    )
    special_res = await project.ssh_search(special_pat, "win")
    assert len(special_res["matches"]) == 1
    special_text = special_res["matches"][0]["text"]
    assert special_pat in special_text
    assert special_text.startswith(_TRUNCATED_PREFIX)
    assert special_text.endswith(_TRUNCATED_SUFFIX)
    assert len(special_text) == (
        len(_TRUNCATED_PREFIX) + _MAX_MATCH_TEXT + len(_TRUNCATED_SUFFIX)
    )

    huge_pat = "H" * (_MAX_MATCH_TEXT + 120)
    (tmp_path / "win" / "huge.txt").write_text(
        ("m" * 200) + huge_pat + ("n" * 200) + "\n", encoding="utf-8"
    )
    huge_res = await project.ssh_search(huge_pat, "win")
    assert huge_res["matches"] == [
        {
            "path": "win/huge.txt",
            "line": 1,
            "text": _TRUNCATED_PREFIX + huge_pat[:_MAX_MATCH_TEXT] + _TRUNCATED_SUFFIX,
        }
    ]

    deep_dir = tmp_path / "longpath"
    for idx in range(12):
        deep_dir = deep_dir / f"segment_{idx:02d}_0123456789"
    deep_dir.mkdir(parents=True)
    deep_file = deep_dir / "exact_window.txt"
    rel_deep = deep_file.relative_to(tmp_path).as_posix()
    assert len(rel_deep) > 200
    exact_500 = ("z" * (_MAX_MATCH_TEXT - len("path_needle"))) + "path_needle"
    deep_file.write_text(exact_500 + "\n", encoding="utf-8")
    deep_res = await project.ssh_search("path_needle", "longpath")
    assert deep_res["matches"] == [{"path": rel_deep, "line": 1, "text": exact_500}]

    # Regex, ignore_case, and glob filtering across root, sub_path directories, and single files.
    (tmp_path / "pkg" / "nested").mkdir(parents=True)
    (tmp_path / "pkg" / "vendor").mkdir(parents=True)
    (tmp_path / "dir[1]").mkdir()
    (tmp_path / "root_code.py").write_text("Token_123 alpha\n", encoding="utf-8")
    (tmp_path / "pkg" / "app.py").write_text("TOKEN_456 beta\n", encoding="utf-8")
    (tmp_path / "pkg" / "test_app.py").write_text("token_789 gamma\n", encoding="utf-8")
    (tmp_path / "pkg" / "notes.md").write_text("token_999 delta\n", encoding="utf-8")
    (tmp_path / "pkg" / "nested" / "mod.py").write_text(
        "token_111 epsilon\n", encoding="utf-8"
    )
    (tmp_path / "pkg" / "vendor" / "dep.py").write_text(
        "token_222 zeta\n", encoding="utf-8"
    )
    (tmp_path / "dir[1]" / "meta.py").write_text("token_333 eta\n", encoding="utf-8")
    (tmp_path / "dir[1]" / "meta.txt").write_text("token_444 theta\n", encoding="utf-8")
    (tmp_path / "pkg" / "long_case.txt").write_text(
        ("x" * 2200) + "MiXeD_CaSe_ToKeN" + ("y" * 2200) + "\n", encoding="utf-8"
    )

    sftp.stat.return_value.type = FILEXFER_TYPE_DIRECTORY
    # Literal default does not treat regex pattern as regex.
    assert (await project.ssh_search(r"token_[0-9]+"))["matches"] == []
    # Regex + case-sensitive matches only lowercase token_NNN.
    re_sensitive = await project.ssh_search(r"token_[0-9]+", regex=True)
    assert {m["path"] for m in re_sensitive["matches"]} == {
        "pkg/test_app.py",
        "pkg/notes.md",
        "pkg/nested/mod.py",
        "pkg/vendor/dep.py",
        "dir[1]/meta.py",
        "dir[1]/meta.txt",
    }
    # Regex + ignore_case matches Token_, TOKEN_, and token_.
    re_icase = await project.ssh_search(
        r"token_[0-9]+", regex=True, ignore_case=True
    )
    assert {m["path"] for m in re_icase["matches"]} == {
        "root_code.py",
        "pkg/app.py",
        "pkg/test_app.py",
        "pkg/notes.md",
        "pkg/nested/mod.py",
        "pkg/vendor/dep.py",
        "dir[1]/meta.py",
        "dir[1]/meta.txt",
    }
    # Empty globs list is normalized as no globs.
    assert {
        m["path"]
        for m in (
            await project.ssh_search(
                r"token_[0-9]+", regex=True, ignore_case=True, globs=[]
            )
        )["matches"]
    } == {m["path"] for m in re_icase["matches"]}
    # Positive + negative globs at root.
    root_globs = await project.ssh_search(
        r"token_[0-9]+",
        regex=True,
        ignore_case=True,
        globs=["*.py", "!test_*.py", "!vendor/"],
    )
    assert {m["path"] for m in root_globs["matches"]} == {
        "root_code.py",
        "pkg/app.py",
        "pkg/nested/mod.py",
        "dir[1]/meta.py",
    }
    # Multiple positive globs are OR'd.
    multi_globs = await project.ssh_search(
        r"token_[0-9]+",
        "pkg",
        regex=True,
        ignore_case=True,
        globs=["*.md", "pkg/app.py"],
    )
    assert {m["path"] for m in multi_globs["matches"]} == {
        "pkg/app.py",
        "pkg/notes.md",
    }
    # Negative-only glob with sub_path.
    neg_only = await project.ssh_search(
        r"token_[0-9]+",
        "pkg",
        regex=True,
        ignore_case=True,
        globs=["!*.md", "!vendor/"],
    )
    assert {m["path"] for m in neg_only["matches"]} == {
        "pkg/app.py",
        "pkg/test_app.py",
        "pkg/nested/mod.py",
    }
    # sub_path containing glob metacharacters + positive glob.
    meta_res = await project.ssh_search(
        "token_", "dir[1]", ignore_case=True, globs=["*.py"]
    )
    assert {m["path"] for m in meta_res["matches"]} == {"dir[1]/meta.py"}
    # Single-file sub_path with matching vs non-matching vs excluding globs.
    sftp.stat.return_value.type = FILEXFER_TYPE_REGULAR
    assert {
        m["path"]
        for m in (
            await project.ssh_search(
                "token_456", "pkg/app.py", ignore_case=True, globs=["*.py"]
            )
        )["matches"]
    } == {"pkg/app.py"}
    file_miss = await project.ssh_search(
        "token_456", "pkg/app.py", ignore_case=True, globs=["*.md"]
    )
    assert file_miss["exit_code"] == 1
    assert file_miss["matches"] == []
    file_excl = await project.ssh_search(
        "token_456", "pkg/app.py", ignore_case=True, globs=["!*.py"]
    )
    assert file_excl["exit_code"] == 1
    assert file_excl["matches"] == []

    # Long line windowing with ignore_case (literal) centers on match; regex keeps leading window cleanly.
    sftp.stat.return_value.type = FILEXFER_TYPE_DIRECTORY
    icase_long = await project.ssh_search(
        "mixed_case_token", "pkg", ignore_case=True, globs=["*.txt"]
    )
    assert len(icase_long["matches"]) == 1
    icase_text = icase_long["matches"][0]["text"]
    assert "MiXeD_CaSe_ToKeN" in icase_text
    assert icase_text.startswith(_TRUNCATED_PREFIX)
    assert icase_text.endswith(_TRUNCATED_SUFFIX)

    regex_long = await project.ssh_search(
        "MiXeD_.*ToKeN", "pkg", regex=True, globs=["*.txt"]
    )
    assert len(regex_long["matches"]) == 1
    regex_text = regex_long["matches"][0]["text"]
    assert regex_text == ("x" * _MAX_MATCH_TEXT) + _TRUNCATED_SUFFIX


async def test_search_builds_literal_commands_and_limits_structured_matches(
    remote, process, mock_files, remote_root
):
    project, _, connection, sftp = remote
    sftp.stat.return_value = asyncssh.SFTPAttrs(type=FILEXFER_TYPE_REGULAR)
    connection.create_process.side_effect = None
    connection.create_process.return_value = process(
        "./a:b\x001:one:two\n./a:b\x002:three\n"
    )
    pattern, path = "-x'; touch dummy", "a:b"
    result = await project.ssh_search(pattern, path, max_results=1, include_hidden=True)
    command = shlex.split(connection.create_process.call_args.args[0])[-1]
    q_pattern = shlex.quote(pattern)
    assert 'case "$rg_help" in *--no-config*) rg_cfg=--no-config;; esac;' in command
    assert (
        'case "$rg_help" in *--no-require-git*) rg_req=--no-require-git;; esac;'
        in command
    )
    assert (
        '${rg_req:+"$rg_req"} --hidden -g \'!.git/\' --max-depth 1 --files -0 .'
        in command
    )
    assert "xargs" not in command
    assert f"GHOSTHAND_SCOPE=./{path}" in command
    assert (
        f'rg ${{rg_cfg:+"$rg_cfg"}} --color=never --null -n -H -F -- {q_pattern} ./{path}'
        in command
    )
    assert "--max-columns" not in command
    assert f"GHOSTHAND_PATTERN={q_pattern}" in command
    assert '${git_nocol:+"$git_nocol"}' in command
    assert f"--null -n -F -I -e {q_pattern} -- ':(literal){path}'" in command
    assert result["matches"] == [{"path": path, "line": 1, "text": "one:two"}]
    assert result["path"] == f"{remote_root}/{path}"
    assert result["truncated"]
    mock_files(sftp, b"one:two\n")
    assert (await project.ssh_read_file(result["matches"][0]["path"]))[
        "content"
    ] == "one:two\n"


async def test_search_no_match_is_distinct_from_failure(remote, process):
    project, _, connection, _ = remote
    connection.create_process.side_effect = [
        process(exit_code=1),
        process(stderr="error", exit_code=2),
    ]
    assert (await project.ssh_search("missing"))["exit_code"] == 1
    result = await project.ssh_search("needle")
    assert result["exit_code"] == 2
    assert result["stderr"] == "error"


async def test_search_parses_partial_eof_when_truncated_and_caps_match_text(
    remote, process
):
    project, _, connection, _ = remote
    long_line = "a.js\x001:" + ("x" * 700) + "\n"
    partial_tail = "b.js\x0042:" + ("z" * OUTPUT_LIMIT)
    connection.create_process.side_effect = None
    connection.create_process.return_value = process(long_line + partial_tail)
    result = await project.ssh_search("x")
    assert result["output_truncated"] is True
    assert result["truncated"] is True
    assert len(result["matches"]) == 2
    assert result["matches"][0] == {
        "path": "a.js",
        "line": 1,
        "text": ("x" * 500) + " ...[truncated]",
    }
    assert result["matches"][1]["path"] == "b.js"
    assert result["matches"][1]["line"] == 42
    assert result["matches"][1]["text"].endswith(" ...[truncated]")
    assert len(result["matches"][1]["text"]) == 500 + len(" ...[truncated]")


def test_truncate_match_text_window_positions_and_special_patterns():
    assert _truncate_match_text("hello needle\r", "needle") == "hello needle"
    exact = ("a" * (_MAX_MATCH_TEXT - 6)) + "needle"
    assert _truncate_match_text(exact + "\r", "needle") == exact

    # Match near start: right-truncated only, full window budget used.
    start_line = "xx" + "needle" + ("y" * 800) + "\r"
    start_out = _truncate_match_text(start_line, "needle")
    assert start_out == start_line[:_MAX_MATCH_TEXT] + _TRUNCATED_SUFFIX
    assert not start_out.startswith(_TRUNCATED_PREFIX)
    assert "needle" in start_out

    # Match past char 500 in the middle: both sides truncated, centered, full budget used.
    mid_line = ("a" * 700) + "needle" + ("b" * 700)
    mid_out = _truncate_match_text(mid_line, "needle")
    assert mid_out.startswith(_TRUNCATED_PREFIX)
    assert mid_out.endswith(_TRUNCATED_SUFFIX)
    mid_core = mid_out[len(_TRUNCATED_PREFIX) : -len(_TRUNCATED_SUFFIX)]
    assert len(mid_core) == _MAX_MATCH_TEXT
    assert mid_core == ("a" * 247) + "needle" + ("b" * 247)

    # Match near end: left-truncated only, full window budget used.
    end_line = ("a" * 800) + "needle" + "zz\r"
    end_out = _truncate_match_text(end_line, "needle")
    assert end_out.startswith(_TRUNCATED_PREFIX)
    assert not end_out.endswith(_TRUNCATED_SUFFIX)
    end_core = end_out[len(_TRUNCATED_PREFIX) :]
    assert len(end_core) == _MAX_MATCH_TEXT
    assert end_core.endswith("needlezz")

    # Regex metacharacters and shell characters are matched literally.
    special = r"""needle.*'"\$%s"""
    special_line = ("l" * 650) + special + ("r" * 650)
    special_out = _truncate_match_text(special_line, special)
    assert special_out.startswith(_TRUNCATED_PREFIX)
    assert special_out.endswith(_TRUNCATED_SUFFIX)
    assert special in special_out
    assert len(special_out) == len(_TRUNCATED_PREFIX) + _MAX_MATCH_TEXT + len(
        _TRUNCATED_SUFFIX
    )

    # Pattern longer than _MAX_MATCH_TEXT starts at match position and takes _MAX_MATCH_TEXT chars.
    long_pat = "P" * (_MAX_MATCH_TEXT + 80)
    long_pat_line = ("a" * 120) + long_pat + ("b" * 120)
    assert (
        _truncate_match_text(long_pat_line, long_pat)
        == _TRUNCATED_PREFIX + long_pat[:_MAX_MATCH_TEXT] + _TRUNCATED_SUFFIX
    )
    assert (
        _truncate_match_text(long_pat + "tail", long_pat)
        == long_pat[:_MAX_MATCH_TEXT] + _TRUNCATED_SUFFIX
    )

    # Defensive fallback when pattern is absent from text.
    missing_out = _truncate_match_text("q" * 700, "absent")
    assert missing_out == ("q" * _MAX_MATCH_TEXT) + _TRUNCATED_SUFFIX


def test_truncate_match_text_no_duplicate_markers_and_partial_eof():
    core = "x" * _MAX_MATCH_TEXT
    left_only = _TRUNCATED_PREFIX + core
    right_only = core + _TRUNCATED_SUFFIX
    both = _TRUNCATED_PREFIX + core + _TRUNCATED_SUFFIX

    assert _truncate_match_text(left_only, "x") == left_only
    assert _truncate_match_text(right_only, "x") == right_only
    assert _truncate_match_text(right_only + "\r", "x") == right_only
    assert _truncate_match_text(both, "x") == both

    # Partial EOF appends right marker once, never duplicating an existing right marker.
    assert _truncate_match_text(right_only, "x", partial_eof=True) == right_only
    assert _truncate_match_text(both, "x", partial_eof=True) == both
    assert _truncate_match_text(left_only, "x", partial_eof=True) == both
    assert _truncate_match_text("short", "short", partial_eof=True) == (
        "short" + _TRUNCATED_SUFFIX
    )

    # Oversized partial EOF with match near the truncated tail keeps both markers.
    tail_line = ("a" * 700) + "needle"
    tail_out = _truncate_match_text(tail_line, "needle", partial_eof=True)
    assert tail_out.startswith(_TRUNCATED_PREFIX)
    assert tail_out.endswith(_TRUNCATED_SUFFIX)
    assert "needle" in tail_out
    assert tail_out.count("...[truncated]") == 2


async def test_search_host_fallback_centers_window_and_preserves_long_paths(
    remote, process
):
    project, _, connection, _ = remote
    long_path = (
        "/".join(f"dir_{i:02d}_0123456789" for i in range(12)) + "/bundle.min.js"
    )
    assert len(long_path) > 200
    raw_output = (
        # Raw un-windowed rg line (match past char 500)
        f"{long_path}\x001:" + ("a" * 600) + "needle" + ("b" * 600) + "\r\n"
        # Raw un-windowed git grep line with long path and exact 500-char text
        f"{long_path}\x002\x00" + ("c" * 494) + "needle\n"
        # Already both-side truncated line from remote awk (must not duplicate markers)
        f"min.js\x003:{_TRUNCATED_PREFIX}"
        + ("d" * 247)
        + "needle"
        + ("e" * 247)
        + f"{_TRUNCATED_SUFFIX}\n"
        # Partial EOF truncated by OutputBuffer after already-left-truncated remote text
        f"tail.js\x004:{_TRUNCATED_PREFIX}" + ("f" * OUTPUT_LIMIT)
    )
    connection.create_process.side_effect = None
    connection.create_process.return_value = process(raw_output)

    result = await project.ssh_search("needle")
    assert result["output_truncated"] is True
    assert len(result["matches"]) == 4

    m0, m1, m2, m3 = result["matches"]
    assert m0["path"] == long_path
    assert m0["line"] == 1
    assert m0["text"] == (
        _TRUNCATED_PREFIX + ("a" * 247) + "needle" + ("b" * 247) + _TRUNCATED_SUFFIX
    )
    assert m1 == {"path": long_path, "line": 2, "text": ("c" * 494) + "needle"}
    assert m2["text"] == (
        _TRUNCATED_PREFIX + ("d" * 247) + "needle" + ("e" * 247) + _TRUNCATED_SUFFIX
    )
    assert m2["text"].count("...[truncated]") == 2
    assert m3["path"] == "tail.js"
    assert m3["line"] == 4
    assert m3["text"].startswith(_TRUNCATED_PREFIX)
    assert m3["text"].endswith(_TRUNCATED_SUFFIX)
    assert m3["text"].count("...[truncated]") == 2
    assert len(m3["text"]) == (
        len(_TRUNCATED_PREFIX) + _MAX_MATCH_TEXT + len(_TRUNCATED_SUFFIX)
    )


@pytest.mark.parametrize("awk_name", ["awk", "mawk"])
async def test_search_rg_wrapper_window_and_exit_codes(
    remote, linux_shell, tmp_path, awk_name
):
    spawn, cwd = linux_shell
    project, _, connection, sftp = remote
    project.settings = Settings("local", "test", PurePosixPath(cwd), "unused")

    check_awk = await spawn(f"command -v {awk_name}")
    await check_awk.communicate()
    if check_awk.returncode:
        pytest.skip(f"{awk_name} not available in Linux shell")

    bin_dir = tmp_path / "bin"
    bin_dir.mkdir()
    setup = await spawn(
        "for tool in sh setsid printf cat; do "
        'ln -s "$(command -v "$tool")" "bin/$tool" || exit 1; done; '
        f'ln -s "$(command -v {awk_name})" "bin/awk" || exit 1'
    )
    _, stderr = await setup.communicate()
    assert setup.returncode == 0, stderr

    # Stub rg that emits rg-formatted NUL/colon lines and configurable exit codes.
    long_path = "/".join(f"d_{i:02d}_0123456789" for i in range(15)) + "/app.min.js"
    assert len(long_path) > 200
    (tmp_path / "stub_out").write_bytes(
        f"./{long_path}\x007:".encode()
        + (b"x" * 25_000)
        + b"needle.*'\"$"
        + (b"y" * 25_000)
        + b"\r\n"
        + f"./{long_path}\x008:".encode()
        + (b"z" * (_MAX_MATCH_TEXT - len("needle.*'\"$")))
        + b"needle.*'\"$\n"
    )
    (tmp_path / "stub_files").write_bytes(b"./sub/file.js\x00")
    (tmp_path / "stub_files_mode").write_text("ok", encoding="utf-8")
    rg_stub = bin_dir / "rg"
    rg_stub.write_text(
        "#!/bin/sh\n"
        'for arg in "$@"; do\n'
        '  if [ "$arg" = "--files" ]; then\n'
        "    fmode=$(cat stub_files_mode)\n"
        '    if [ "$fmode" = "error" ]; then printf "rg files fatal error\\n" >&2; exit 2; fi\n'
        '    if [ "$fmode" = "found_error" ]; then cat stub_files; printf "rg files partial error\\n" >&2; exit 2; fi\n'
        '    if [ "$fmode" = "empty" ]; then exit 1; fi\n'
        "    cat stub_files; exit 0\n"
        "  fi\n"
        "done\n"
        "mode=$(cat stub_mode)\n"
        'if [ "$mode" = "match" ]; then cat stub_out; exit 0; fi\n'
        'if [ "$mode" = "nomatch" ]; then exit 1; fi\n'
        'printf "rg fatal error\\n" >&2; exit 2\n',
        encoding="utf-8",
        newline="\n",
    )
    chmod = await spawn("chmod +x bin/rg")
    await chmod.communicate()
    assert chmod.returncode == 0

    async def spawn_stub(command):
        return await spawn(
            f"export PATH={shlex.quote(cwd + '/bin')} SHELL=/bin/sh; {command}"
        )

    local = shell_connection(spawn_stub)
    connection.create_process.side_effect = local.create_process

    # rel == "." branch: match (0), no-match (1), error (2)
    sftp.stat.return_value = asyncssh.SFTPAttrs(type=FILEXFER_TYPE_DIRECTORY)
    (tmp_path / "stub_mode").write_text("match", encoding="utf-8")
    res = await project.ssh_search("needle.*'\"$")
    assert res["exit_code"] == 0
    assert len(res["matches"]) == 2
    assert res["matches"][0]["path"] == long_path
    assert res["matches"][0]["line"] == 7
    assert "needle.*'\"$" in res["matches"][0]["text"]
    assert res["matches"][0]["text"].startswith(_TRUNCATED_PREFIX)
    assert res["matches"][0]["text"].endswith(_TRUNCATED_SUFFIX)
    assert "\r" not in res["matches"][0]["text"]
    assert len(res["matches"][0]["text"]) == (
        len(_TRUNCATED_PREFIX) + _MAX_MATCH_TEXT + len(_TRUNCATED_SUFFIX)
    )
    assert res["matches"][1] == {
        "path": long_path,
        "line": 8,
        "text": ("z" * (_MAX_MATCH_TEXT - len("needle.*'\"$"))) + "needle.*'\"$",
    }

    (tmp_path / "stub_mode").write_text("nomatch", encoding="utf-8")
    no_match = await project.ssh_search("needle.*'\"$")
    assert no_match["exit_code"] == 1
    assert no_match["matches"] == []

    (tmp_path / "stub_mode").write_text("error", encoding="utf-8")
    err = await project.ssh_search("needle.*'\"$")
    assert err["exit_code"] == 2
    assert "rg fatal error" in err["stderr"]

    # Directory sub_path branch: match (0), no-match (1), exact fatal error (2)
    (tmp_path / "stub_mode").write_text("match", encoding="utf-8")
    sub_res = await project.ssh_search("needle.*'\"$", "sub")
    assert sub_res["exit_code"] == 0
    assert len(sub_res["matches"]) == 2
    assert "needle.*'\"$" in sub_res["matches"][0]["text"]

    (tmp_path / "stub_mode").write_text("nomatch", encoding="utf-8")
    sub_nomatch = await project.ssh_search("needle.*'\"$", "sub")
    assert sub_nomatch["exit_code"] == 1
    assert sub_nomatch["matches"] == []

    (tmp_path / "stub_mode").write_text("error", encoding="utf-8")
    sub_err = await project.ssh_search("needle.*'\"$", "sub")
    assert sub_err["exit_code"] == 2
    assert "rg fatal error" in sub_err["stderr"]

    # Single-file sub_path branch: eligible match (0), nomatch (1), rg fatal error (2),
    # ignored/excluded (1), and rg --files fatal error (2).
    sftp.stat.return_value = asyncssh.SFTPAttrs(type=FILEXFER_TYPE_REGULAR)
    (tmp_path / "stub_files").write_bytes(b"./sub/other.js\x00./sub/file.js\x00")
    (tmp_path / "stub_files_mode").write_text("ok", encoding="utf-8")

    (tmp_path / "stub_mode").write_text("match", encoding="utf-8")
    file_res = await project.ssh_search("needle.*'\"$", "sub/file.js")
    assert file_res["exit_code"] == 0
    assert len(file_res["matches"]) == 2
    assert "needle.*'\"$" in file_res["matches"][0]["text"]

    (tmp_path / "stub_mode").write_text("nomatch", encoding="utf-8")
    file_nomatch = await project.ssh_search("needle.*'\"$", "sub/file.js")
    assert file_nomatch["exit_code"] == 1
    assert file_nomatch["matches"] == []

    (tmp_path / "stub_mode").write_text("error", encoding="utf-8")
    file_err = await project.ssh_search("needle.*'\"$", "sub/file.js")
    assert file_err["exit_code"] == 2
    assert "rg fatal error" in file_err["stderr"]

    # Ignored / excluded single file: parent listing succeeds (rc=0) without target, or empty (rc=1).
    (tmp_path / "stub_mode").write_text("match", encoding="utf-8")
    (tmp_path / "stub_files").write_bytes(b"./sub/other.js\x00")
    file_ignored = await project.ssh_search("needle.*'\"$", "sub/file.js")
    assert file_ignored["exit_code"] == 1
    assert file_ignored["matches"] == []
    assert file_ignored["stderr"] == ""

    (tmp_path / "stub_files_mode").write_text("empty", encoding="utf-8")
    file_empty = await project.ssh_search("needle.*'\"$", "sub/file.js")
    assert file_empty["exit_code"] == 1
    assert file_empty["matches"] == []
    assert file_empty["stderr"] == ""

    # Fatal error in `rg --files` (e.g. invalid glob syntax) preserves exit code 2 and stderr.
    (tmp_path / "stub_files_mode").write_text("error", encoding="utf-8")
    file_probe_err = await project.ssh_search("needle.*'\"$", "sub/file.js")
    assert file_probe_err["exit_code"] == 2
    assert "rg files fatal error" in file_probe_err["stderr"]

    # Emitting the target file before `rg --files` fails with exit code 2 must fail closed (never run rg).
    (tmp_path / "stub_mode").write_text("match", encoding="utf-8")
    (tmp_path / "stub_files").write_bytes(b"./sub/file.js\x00")
    (tmp_path / "stub_files_mode").write_text("found_error", encoding="utf-8")
    file_partial_err = await project.ssh_search("needle.*'\"$", "sub/file.js")
    assert file_partial_err["exit_code"] == 2
    assert file_partial_err["matches"] == []
    assert "rg files partial error" in file_partial_err["stderr"]

    # ignore_case=True passes GHOSTHAND_ICASE=1 and centers mixed-case matches in awk/mawk.
    sftp.stat.return_value = asyncssh.SFTPAttrs(type=FILEXFER_TYPE_DIRECTORY)
    (tmp_path / "stub_mode").write_text("match", encoding="utf-8")
    icase_res = await project.ssh_search("NEEDLE.*'\"$", ignore_case=True)
    assert icase_res["exit_code"] == 0
    assert "needle.*'\"$" in icase_res["matches"][0]["text"]
    assert icase_res["matches"][0]["text"].startswith(_TRUNCATED_PREFIX)
    assert icase_res["matches"][0]["text"].endswith(_TRUNCATED_SUFFIX)

    # regex=True passes GHOSTHAND_PATTERN='' to awk/mawk, keeping leading 500 chars without regex evaluation.
    re_res = await project.ssh_search(r"needle\.\*", regex=True)
    assert re_res["exit_code"] == 0
    assert re_res["matches"][0]["text"] == ("x" * _MAX_MATCH_TEXT) + _TRUNCATED_SUFFIX


async def test_search_builds_regex_icase_and_glob_commands(remote, process):
    project, _, connection, sftp = remote
    connection.create_process.side_effect = [
        process(exit_code=1),
        process(exit_code=1),
        process(exit_code=1),
    ]

    # Root search with regex + ignore_case + globs.
    await project.ssh_search(
        r"foo\d+",
        ".",
        regex=True,
        ignore_case=True,
        globs=["*.py", "!test_*.py"],
    )
    cmd = shlex.split(connection.create_process.call_args.args[0])[-1]
    assert 'rg ${rg_cfg:+"$rg_cfg"} --color=never --null -n -H -i ' in cmd
    assert "-n -H -F" not in cmd
    assert "-g '*.py' -g '!test_*.py'" in cmd
    assert "GHOSTHAND_PATTERN=''" in cmd
    assert "GHOSTHAND_ICASE=1" not in cmd
    assert "--null -n -E -i -I -e" in cmd
    assert "':(glob)**/*.py'" in cmd
    assert "':(glob,exclude)**/test_*.py'" in cmd

    # sub_path directory search passes ./src directly to rg (no --files or xargs).
    sftp.stat.return_value = asyncssh.SFTPAttrs(type=FILEXFER_TYPE_DIRECTORY)
    await project.ssh_search(
        "Hello",
        "src",
        regex=False,
        ignore_case=True,
        globs=["*.py", "!test_*.py"],
    )
    cmd_sub = shlex.split(connection.create_process.call_args.args[0])[-1]
    assert (
        'rg ${rg_cfg:+"$rg_cfg"} --color=never --null -n -H -F -i '
        '${rg_req:+"$rg_req"} -g \'*.py\' -g \'!test_*.py\' -- Hello ./src'
    ) in cmd_sub
    assert "--files" not in cmd_sub
    assert "xargs" not in cmd_sub
    assert "GHOSTHAND_ICASE=1 GHOSTHAND_PATTERN=Hello" in cmd_sub
    assert "--null -n -F -i -I -e Hello -- ':(glob)src/**/*.py'" in cmd_sub
    assert "':(glob,exclude)**/test_*.py'" in cmd_sub

    # sub_path single-file search probes only ./src at --max-depth 1, then runs rg directly on ./src/app.py.
    sftp.stat.return_value = asyncssh.SFTPAttrs(type=FILEXFER_TYPE_REGULAR)
    await project.ssh_search(
        "Hello",
        "src/app.py",
        regex=False,
        ignore_case=True,
        globs=["*.py", "!test_*.py"],
    )
    cmd_file = shlex.split(connection.create_process.call_args.args[0])[-1]
    assert (
        'rg ${rg_cfg:+"$rg_cfg"} ${rg_req:+"$rg_req"} -g \'*.py\' -g \'!test_*.py\' '
        "--max-depth 1 --files -0 ./src"
    ) in cmd_file
    assert "GHOSTHAND_SCOPE=./src/app.py" in cmd_file
    assert (
        'rg ${rg_cfg:+"$rg_cfg"} --color=never --null -n -H -F -i -- Hello ./src/app.py'
        in cmd_file
    )
    assert "xargs" not in cmd_file


def test_git_grep_pathspecs_edge_cases():
    # No globs preserves literal target and optional hidden exclusions.
    assert _git_grep_pathspecs(PurePosixPath("."), False, False, []) == [
        ":(literal).",
        ":(glob,exclude)**/.*",
        ":(glob,exclude)**/.*/**",
    ]
    assert _git_grep_pathspecs(PurePosixPath("a:b"), True, True, []) == [
        ":(literal)a:b"
    ]

    # Root with anchored and unanchored positive + negative globs.
    assert _git_grep_pathspecs(
        PurePosixPath("."),
        False,
        True,
        ["*.py", "/top.txt", "sub/*.ts", "!vendor/", "!/root_only.py"],
    ) == [
        ":(glob)**/*.py",
        ":(glob)top.txt",
        ":(glob)sub/*.ts",
        ":(glob,exclude)**/vendor/**",
        ":(glob,exclude)root_only.py",
        ":(glob,exclude)root_only.py/**",
    ]

    # Subdirectory with glob metacharacters and prefix-matching / relative / root-outside globs.
    assert _git_grep_pathspecs(
        PurePosixPath("a[1]"),
        False,
        True,
        ["*.py", "a[1]/*.ts", "nested/*.js", "/other/*.md"],
    ) == [
        r":(glob)a\[1\]/**/*.py",
        r":(glob)a\[1\]/*.ts",
        r":(glob)a\[1\]/nested/*.js",
    ]
    # Root-anchored positive glob outside sub_path excludes the sub_path cleanly.
    assert _git_grep_pathspecs(
        PurePosixPath("sub"), False, True, ["/other/*.py"]
    ) == [":(literal)sub", ":(literal,exclude)sub"]

    # Single file matching vs non-matching positive globs.
    assert _git_grep_pathspecs(
        PurePosixPath("src/app.py"), True, True, ["*.py", "!test_*.py"]
    ) == [
        ":(literal)src/app.py",
        ":(glob,exclude)**/test_*.py",
        ":(glob,exclude)**/test_*.py/**",
    ]
    assert _git_grep_pathspecs(
        PurePosixPath("src/app.py"), True, True, ["*.md", "/app.py"]
    ) == [":(literal)src/app.py", ":(literal,exclude)src/app.py"]


@pytest.mark.parametrize(
    "bad_globs",
    [
        [""],
        ["!"],
        ["*.py", ""],
        ["*.py\n*.ts"],
        ["*.py\x00"],
        [123],
        "*.py",
    ],
)
async def test_search_rejects_invalid_globs(remote, bad_globs):
    project, connect, connection, _ = remote
    with pytest.raises(GhosthandError) as exc_info:
        await project.ssh_search("needle", globs=bad_globs)
    assert exc_info.value.error_code == "INVALID_ARGUMENT"
    connect.assert_not_awaited()
    connection.create_process.assert_not_called()


def test_truncate_match_text_ignore_case_and_regex():
    # Literal ignore_case centers around match past char 500.
    icase_line = ("a" * 700) + "NeEdLe" + ("b" * 700)
    icase_out = _truncate_match_text(icase_line, "needle", ignore_case=True)
    assert icase_out == (
        _TRUNCATED_PREFIX + ("a" * 247) + "NeEdLe" + ("b" * 247) + _TRUNCATED_SUFFIX
    )

    # Regex centers around matched span.
    regex_line = ("a" * 700) + "foo1234bar" + ("b" * 700)
    regex_out = _truncate_match_text(regex_line, r"foo\d{4}bar", regex=True)
    assert regex_out == (
        _TRUNCATED_PREFIX + ("a" * 245) + "foo1234bar" + ("b" * 245) + _TRUNCATED_SUFFIX
    )

    # Regex + ignore_case centers around mixed-case regex match.
    regex_icase_line = ("a" * 700) + "FOO9876BAR" + ("b" * 700)
    regex_icase_out = _truncate_match_text(
        regex_icase_line, r"foo\d{4}bar", regex=True, ignore_case=True
    )
    assert regex_icase_out == (
        _TRUNCATED_PREFIX + ("a" * 245) + "FOO9876BAR" + ("b" * 245) + _TRUNCATED_SUFFIX
    )

    # Regex syntax unsupported by Python's re falls back cleanly to start=0 without raising.
    bad_re_line = ("q" * 700) + "match"
    assert (
        _truncate_match_text(bad_re_line, r"[unclosed", regex=True)
        == ("q" * _MAX_MATCH_TEXT) + _TRUNCATED_SUFFIX
    )
    assert (
        _truncate_match_text(bad_re_line, r"\p{L}+", regex=True)
        == ("q" * _MAX_MATCH_TEXT) + _TRUNCATED_SUFFIX
    )


@pytest.mark.parametrize("backend", ["rg", "git"])
async def test_search_readonly_roots_directory_and_single_file(
    remote, linux_shell, tmp_path, backend
):
    from ghosthand.errors import GhosthandError

    spawn, cwd = linux_shell
    if backend == "rg":
        check = await spawn("command -v rg")
        await check.communicate()
        if check.returncode:
            pytest.skip("ripgrep backend verification requires Linux rg")

    (tmp_path / "bin").mkdir()
    setup = await spawn(
        f"for tool in sh setsid awk xargs grep {backend}; do "
        'ln -s "$(command -v "$tool")" "bin/$tool" || exit 1; done'
    )
    _, stderr = await setup.communicate()
    assert setup.returncode == 0, stderr

    proj_dir = tmp_path / "proj"
    ro_dir = tmp_path / "readonly_logs"
    outside_dir = tmp_path / "outside_secret"
    (proj_dir).mkdir()
    (ro_dir / "nginx").mkdir(parents=True)
    (ro_dir / ".hidden_dir").mkdir()
    outside_dir.mkdir()

    (ro_dir / "syslog").write_text("boot ok\nops_needle: line 2\n", encoding="utf-8")
    (ro_dir / "nginx" / "error.log").write_text(
        "upstream ops_needle timeout\n", encoding="utf-8"
    )
    (ro_dir / ".dotlog").write_text("hidden ops_needle\n", encoding="utf-8")
    (ro_dir / ".hidden_dir" / "trace.log").write_text(
        "trace ops_needle\n", encoding="utf-8"
    )
    (outside_dir / "secret.txt").write_text("ops_needle secret\n", encoding="utf-8")

    proj_posix = PurePosixPath(f"{cwd}/proj")
    ro_posix = PurePosixPath(f"{cwd}/readonly_logs")
    outside_posix = PurePosixPath(f"{cwd}/outside_secret")

    project, _, connection, sftp = remote
    project.settings = Settings(
        "local",
        "test",
        proj_posix,
        "unused",
        readonly_roots=(PurePosixPath("/nonexistent/optional"), ro_posix),
    )

    async def spawn_backend(command):
        return await spawn(
            f"export PATH={shlex.quote(cwd + '/bin')} SHELL=/bin/sh; {command}"
        )

    local = shell_connection(spawn_backend)
    connection.create_process.side_effect = local.create_process

    async def real_stat(path: str) -> asyncssh.SFTPAttrs:
        rel = PurePosixPath(path).relative_to(PurePosixPath(cwd))
        host_path = tmp_path / Path(*rel.parts)
        if not host_path.exists():
            raise asyncssh.SFTPNoSuchFile(path)
        kind = FILEXFER_TYPE_DIRECTORY if host_path.is_dir() else FILEXFER_TYPE_REGULAR
        return asyncssh.SFTPAttrs(
            type=kind,
            size=host_path.stat().st_size if kind == FILEXFER_TYPE_REGULAR else None,
        )

    from pathlib import Path

    async def real_realpath(path: str) -> str:
        if path == "/nonexistent/optional":
            raise asyncssh.SFTPNoSuchFile(path)
        if path == f"{ro_posix}/escape":
            return str(outside_posix)
        return path

    sftp.realpath.side_effect = real_realpath
    sftp.stat.side_effect = real_stat

    # Directory search inside readonly root returns absolute POSIX paths.
    dir_res = await project.ssh_search("ops_needle", str(ro_posix))
    assert dir_res["path"] == str(ro_posix)
    assert {m["path"] for m in dir_res["matches"]} == {
        f"{ro_posix}/syslog",
        f"{ro_posix}/nginx/error.log",
    }

    hidden_dir_res = await project.ssh_search(
        "ops_needle", str(ro_posix), include_hidden=True
    )
    assert {m["path"] for m in hidden_dir_res["matches"]} == {
        f"{ro_posix}/syslog",
        f"{ro_posix}/nginx/error.log",
        f"{ro_posix}/.dotlog",
        f"{ro_posix}/.hidden_dir/trace.log",
    }

    # Explicit hidden directory and explicit hidden file honor effective_hidden automatically.
    dotdir_res = await project.ssh_search("ops_needle", f"{ro_posix}/.hidden_dir")
    assert dotdir_res["matches"] == [
        {
            "path": f"{ro_posix}/.hidden_dir/trace.log",
            "line": 1,
            "text": "trace ops_needle",
        }
    ]
    dotfile_res = await project.ssh_search("ops_needle", f"{ro_posix}/.dotlog")
    assert dotfile_res["matches"] == [
        {"path": f"{ro_posix}/.dotlog", "line": 1, "text": "hidden ops_needle"}
    ]

    # Single regular file search inside readonly root returns exact absolute file path.
    file_res = await project.ssh_search("ops_needle", f"{ro_posix}/syslog")
    assert file_res["path"] == f"{ro_posix}/syslog"
    assert file_res["matches"] == [
        {"path": f"{ro_posix}/syslog", "line": 2, "text": "ops_needle: line 2"}
    ]

    # Outside allowlist and symlink escape are rejected; ssh_exec cwd rejects readonly root too.
    for bad_search in (str(outside_posix), f"{ro_posix}/escape"):
        with pytest.raises(GhosthandError) as err:
            await project.ssh_search("ops_needle", bad_search)
        assert err.value.error_code == "PATH_OUTSIDE_ROOT"

    with pytest.raises(GhosthandError) as exec_err:
        await project.ssh_exec("pwd", cwd=str(ro_posix))
    assert exec_err.value.error_code == "PATH_OUTSIDE_ROOT"


async def test_search_readonly_rg_command_generation_and_malformed_filename_guard(
    remote, process
):
    from dataclasses import replace

    project, _, connection, sftp = remote
    project.settings = replace(
        project.settings,
        readonly_roots=(PurePosixPath("/var/log"), PurePosixPath("/etc/.secret_conf")),
    )

    # Directory search: cwd is /var/log, target is '.', malformed '../escape' records are dropped.
    sftp.stat.return_value = asyncssh.SFTPAttrs(type=FILEXFER_TYPE_DIRECTORY)
    connection.create_process.side_effect = None
    connection.create_process.return_value = process(
        "./nginx/error.log\x005:timeout\n../etc/passwd\x001:root\n/etc/shadow\x001:x\n"
    )
    dir_res = await project.ssh_search("timeout", "/var/log")
    dir_outer_cmd = connection.create_process.call_args.args[0]
    dir_tokens = shlex.split(dir_outer_cmd)
    assert dir_tokens[:2] == ["/bin/sh", "-c"]
    assert dir_tokens[2].startswith(
        'cd -P /var/log && [ "$PWD" = /var/log ] || exit 125; '
    )
    assert 'exec "$gh_setsid" --wait /bin/sh -c "$1" "$2" "$3"' in dir_tokens[2]
    dir_inner_cmd = dir_tokens[-1]
    assert (
        'rg ${rg_cfg:+"$rg_cfg"} --color=never --null -n -H -F ${rg_req:+"$rg_req"} -- timeout .'
        in dir_inner_cmd
    )
    assert dir_res["path"] == "/var/log"
    assert dir_res["matches"] == [
        {"path": "/var/log/nginx/error.log", "line": 5, "text": "timeout"}
    ]

    # Single regular file inside hidden readonly parent: cwd is /etc/.secret_conf, probes --max-depth 1 --files -0 ., returns exact resolved path.
    sftp.stat.return_value = asyncssh.SFTPAttrs(type=FILEXFER_TYPE_REGULAR)
    connection.create_process.return_value = process("./app.conf\x003:token_ref\n")
    file_res = await project.ssh_search("token_ref", "/etc/.secret_conf/app.conf")
    file_outer_cmd = connection.create_process.call_args.args[0]
    file_tokens = shlex.split(file_outer_cmd)
    assert file_tokens[:2] == ["/bin/sh", "-c"]
    assert file_tokens[2].startswith(
        'cd -P /etc/.secret_conf && [ "$PWD" = /etc/.secret_conf ] || exit 125; '
    )
    assert 'exec "$gh_setsid" --wait /bin/sh -c "$1" "$2" "$3"' in file_tokens[2]
    file_inner_cmd = file_tokens[-1]
    assert (
        'rg ${rg_cfg:+"$rg_cfg"} ${rg_req:+"$rg_req"} --hidden -g \'!.git/\' --max-depth 1 --files -0 .'
        in file_inner_cmd
    )
    assert "GHOSTHAND_SCOPE=./app.conf awk " in file_inner_cmd
    assert (
        '"1 0") rg ${rg_cfg:+"$rg_cfg"} --color=never --null -n -H -F -- token_ref ./app.conf ;; '
        in file_inner_cmd
    )
    assert "-- ':(literal)app.conf'" in file_inner_cmd
    assert file_res["path"] == "/etc/.secret_conf/app.conf"
    assert file_res["matches"] == [
        {"path": "/etc/.secret_conf/app.conf", "line": 3, "text": "token_ref"}
    ]

    # Single readonly file with glob passes the glob into the --max-depth 1 --files -0 . probe and emits exclude pathspec for git grep.
    connection.create_process.side_effect = [process(exit_code=1)]
    excluded_res = await project.ssh_search(
        "token_ref",
        "/etc/.secret_conf/app.conf",
        regex=True,
        ignore_case=True,
        globs=["*.log"],
    )
    assert excluded_res["matches"] == []
    excl_cmd = shlex.split(connection.create_process.call_args.args[0])[-1]
    assert (
        'rg ${rg_cfg:+"$rg_cfg"} ${rg_req:+"$rg_req"} --hidden -g \'*.log\' -g \'!.git/\' --max-depth 1 --files -0 .'
        in excl_cmd
    )
    assert "GHOSTHAND_SCOPE=./app.conf awk " in excl_cmd
    assert "':(literal,exclude)app.conf'" in excl_cmd

    # Readonly directory search forwards regex, ignore_case, and globs to both rg and git grep.
    sftp.stat.return_value = asyncssh.SFTPAttrs(type=FILEXFER_TYPE_DIRECTORY)
    connection.create_process.side_effect = [process("./nginx/site.conf\x005:Server_Name\n")]
    ro_dir_res = await project.ssh_search(
        r"server_\w+",
        "/var/log",
        regex=True,
        ignore_case=True,
        globs=["*.conf", "!*.bak"],
    )
    assert ro_dir_res["matches"] == [
        {"path": "/var/log/nginx/site.conf", "line": 5, "text": "Server_Name"}
    ]
    dir_cmd = shlex.split(connection.create_process.call_args.args[0])[-1]
    assert '-n -H -i ${rg_req:+"$rg_req"} -g \'*.conf\' -g \'!*.bak\'' in dir_cmd
    assert "-n -E -i -I" in dir_cmd
    assert "':(glob)**/*.conf'" in dir_cmd
    assert "':(glob,exclude)**/*.bak'" in dir_cmd


@pytest.mark.parametrize("backend", ["rg_shim", "rg", "git"])
async def test_search_sub_path_does_not_traverse_unreadable_sibling(
    remote, linux_shell, tmp_path, backend
):
    spawn, _ = linux_shell
    uid_proc = await spawn("id -u")
    uid_out, _ = await uid_proc.communicate()
    if uid_out.decode().strip() == "0":
        pytest.skip("chmod 000 permission test requires a non-root Linux user")
    if backend == "rg":
        check = await spawn("command -v rg")
        await check.communicate()
        if check.returncode:
            pytest.skip("real ripgrep test requires Linux rg")

    # Use a real Linux filesystem directory under /tmp so chmod 000 is enforced even under WSL.
    mk_proc = await spawn("mktemp -d /tmp/gh-search-perm-XXXXXX")
    root_out, mk_err = await mk_proc.communicate()
    assert mk_proc.returncode == 0, mk_err
    linux_root = root_out.decode().strip()

    try:
        setup_script = (
            f"root={shlex.quote(linux_root)}\n"
            'mkdir -p "$root/bin" "$root/locked_sibling" "$root/sub" "$root/file_dir/locked_child"\n'
            'printf "find_me in sub\\n" > "$root/sub/target.txt"\n'
            'printf "find_me in file_dir\\n" > "$root/file_dir/target.txt"\n'
            'printf "find_me at top\\n" > "$root/top.txt"\n'
            'printf "secret find_me\\n" > "$root/locked_sibling/secret.txt"\n'
            'printf "secret child find_me\\n" > "$root/file_dir/locked_child/secret.txt"\n'
            'chmod 000 "$root/locked_sibling" "$root/file_dir/locked_child"\n'
        )
        setup_tools = ["sh", "setsid", "awk", "printf", "find", "grep"]
        if backend in ("rg", "git"):
            setup_tools.append(backend)
        setup_script += (
            f"for tool in {' '.join(setup_tools)}; do "
            'ln -s "$(command -v "$tool")" "$root/bin/$tool" || exit 1; done\n'
        )
        if backend == "rg_shim":
            # Real-filesystem rg shim that traverses only the requested target/depth,
            # surfacing Permission Denied on stderr and exit 2 if an unreadable dir is traversed.
            shim = (
                "#!/bin/sh\n"
                "files=0\n"
                'maxdepth=""\n'
                "while [ $# -gt 0 ]; do\n"
                '  case "$1" in\n'
                "    --files) files=1; shift ;;\n"
                '    --max-depth) maxdepth="$2"; shift 2 ;;\n'
                "    --) shift; break ;;\n"
                "    -g) shift 2 ;;\n"
                "    -*) shift ;;\n"
                "    *) break ;;\n"
                "  esac\n"
                "done\n"
                'if [ "$files" -eq 1 ]; then\n'
                '  target="$1"\n'
                '  if [ -n "$maxdepth" ]; then\n'
                '    find "$target" -maxdepth "$maxdepth" -type f -print0\n'
                "  else\n"
                '    find "$target" -type f -print0\n'
                "  fi\n"
                "  rc=$?\n"
                '  [ "$rc" -ne 0 ] && exit 2\n'
                "  exit 0\n"
                "fi\n"
                'pattern="$1"; target="$2"\n'
                'if [ -d "$target" ]; then\n'
                '  list=$(find "$target" -type f) || exit 2\n'
                "  rc=1\n"
                "  for f in $list; do\n"
                '    grep -F -n -H -Z -- "$pattern" "$f"\n'
                "    grc=$?\n"
                '    if [ "$grc" -eq 0 ]; then rc=0; elif [ "$grc" -gt 1 ]; then exit 2; fi\n'
                "  done\n"
                '  exit "$rc"\n'
                "fi\n"
                'grep -F -n -H -Z -- "$pattern" "$target"\n'
            )
            setup_script += (
                f'printf %s {shlex.quote(shim)} > "$root/bin/rg"\n'
                'chmod +x "$root/bin/rg"\n'
            )
        setup_proc = await spawn(setup_script)
        _, setup_err = await setup_proc.communicate()
        assert setup_proc.returncode == 0, setup_err

        # Confirm chmod 000 actually blocks traversal on this filesystem.
        probe = await spawn(f"ls {shlex.quote(linux_root + '/locked_sibling')} >/dev/null 2>&1")
        await probe.communicate()
        if probe.returncode == 0:
            pytest.skip("filesystem does not enforce chmod 000")

        project, _, connection, sftp = remote
        project.settings = Settings("local", "test", PurePosixPath(linux_root), "unused")

        async def spawn_backend(command):
            return await spawn(
                f"export PATH={shlex.quote(linux_root + '/bin')} SHELL=/bin/sh; {command}"
            )

        local = shell_connection(spawn_backend)
        connection.create_process.side_effect = local.create_process

        # 1. Directory sub_path does not touch unreadable sibling directory.
        sftp.stat.return_value = asyncssh.SFTPAttrs(type=FILEXFER_TYPE_DIRECTORY)
        dir_hit = await project.ssh_search("find_me", "sub")
        assert dir_hit["exit_code"] == 0
        assert dir_hit["stderr"] == ""
        assert dir_hit["matches"] == [
            {"path": "sub/target.txt", "line": 1, "text": "find_me in sub"}
        ]
        dir_miss = await project.ssh_search("absent_needle", "sub")
        assert dir_miss["exit_code"] == 1
        assert dir_miss["stderr"] == ""
        assert dir_miss["matches"] == []

        # 2. Single-file sub_path does not touch unreadable sibling OR unreadable child dir.
        sftp.stat.return_value = asyncssh.SFTPAttrs(type=FILEXFER_TYPE_REGULAR)
        file_hit = await project.ssh_search("find_me", "file_dir/target.txt")
        assert file_hit["exit_code"] == 0
        assert file_hit["stderr"] == ""
        assert file_hit["matches"] == [
            {"path": "file_dir/target.txt", "line": 1, "text": "find_me in file_dir"}
        ]
        file_miss = await project.ssh_search("absent_needle", "file_dir/target.txt")
        assert file_miss["exit_code"] == 1
        assert file_miss["stderr"] == ""
        assert file_miss["matches"] == []

        # 3. Single-file at project root (parent='.') does not descend into unreadable sibling.
        top_hit = await project.ssh_search("find_me", "top.txt")
        assert top_hit["exit_code"] == 0
        assert top_hit["stderr"] == ""
        assert top_hit["matches"] == [
            {"path": "top.txt", "line": 1, "text": "find_me at top"}
        ]
        top_miss = await project.ssh_search("absent_needle", "top.txt")
        assert top_miss["exit_code"] == 1
        assert top_miss["stderr"] == ""
        assert top_miss["matches"] == []
    finally:
        cleanup = await spawn(
            f"chmod -R u+rwx {shlex.quote(linux_root)} 2>/dev/null; "
            f"rm -rf {shlex.quote(linux_root)}"
        )
        await cleanup.communicate()


async def test_exec_max_output_chars_narrowing_clamping_paging_and_validation(
    remote, process
):
    from dataclasses import replace

    project, connect, connection, _ = remote

    # Invalid values (< 100 or bool) fail before connecting to SSH.
    for bad in (99, 0, -1, True, False):
        with pytest.raises(GhosthandError, match="integer >= 100") as exc:
            await project.ssh_exec("echo hi", max_output_chars=bad)  # type: ignore[arg-type]
        assert exc.value.error_code == "INVALID_ARGUMENT"
    connect.assert_not_awaited()

    # Direct run_command() also validates max_output_chars.
    with pytest.raises(GhosthandError, match="integer >= 100") as exc:
        await run_command(
            project,
            connection,
            "echo hi",
            PurePosixPath("/srv/project"),
            timeout=5,
            max_output_chars=50,
        )
    assert exc.value.error_code == "INVALID_ARGUMENT"

    # Narrowing below settings.output_limit truncates preview while caching full output for paging.
    lines = "".join(f"line-{i:04d} payload\n" for i in range(300))  # 5,400 chars < 12,000
    assert len(lines) < project.settings.output_limit
    connection.create_process.side_effect = None
    connection.create_process.return_value = process(lines, "err\n", 0)
    narrow = await project.ssh_exec("dump", max_output_chars=400)
    assert narrow["stdout_truncated"] is True
    assert narrow["stderr_truncated"] is False
    assert narrow["output_limit"] == 400
    assert "output_limit_clamped_from" not in narrow
    assert len(narrow["stdout"]) <= 400
    assert narrow["stdout_total_chars"] == len(lines)
    assert narrow["stdout_cached_chars"] == len(lines)
    oid = narrow["output_id"]
    omitted_start = narrow["stdout_omitted_offset"]
    omitted_end = narrow["stdout_omitted_end"]
    assert omitted_start < omitted_end

    # Full output and omitted-only range remain readable via ssh_output.
    full_page = await project.ssh_output(oid, offset=0, length=len(lines))
    assert full_page["content"] == lines
    assert full_page["next_offset"] is None
    omitted_page = await project.ssh_output(oid, omitted_only=True, length=len(lines))
    assert omitted_page["content"] == lines[omitted_start:omitted_end]
    assert omitted_page["next_offset"] is None

    # Widening: explicit max_output_chars above settings.output_limit (up to 200_000) is honored.
    project.settings = replace(project.settings, output_limit=500)
    connection.create_process.return_value = process(lines, "", 0)
    widened = await project.ssh_exec("dump", max_output_chars=50_000)
    assert widened["stdout_truncated"] is False
    assert widened["stdout"] == lines
    assert widened["output_limit"] == 50_000
    assert "output_limit_clamped_from" not in widened

    # Clamping: values above max(settings.output_limit, 200_000) are clamped with explicit marker.
    connection.create_process.return_value = process(lines, "", 0)
    clamped_untrunc = await project.ssh_exec("dump", max_output_chars=250_000)
    assert clamped_untrunc["stdout_truncated"] is False
    assert clamped_untrunc["output_limit"] == 200_000
    assert clamped_untrunc["output_limit_clamped_from"] == 250_000

    # When settings.output_limit > 200_000, hard cap rises to settings.output_limit while cache capture stays capped at 200_000.
    project.settings = replace(project.settings, output_limit=230_000)
    huge = "x" * 240_000
    connection.create_process.return_value = process(huge, "", 0)
    big_clamped = await project.ssh_exec("dump", max_output_chars=300_000)
    assert big_clamped["output_limit"] == 230_000
    assert big_clamped["output_limit_clamped_from"] == 300_000
    assert big_clamped["stdout_truncated"] is True
    assert big_clamped["stdout_cached_chars"] == 200_000


@pytest.mark.parametrize(
    "bad_globs",
    [
        ["../a.py"],
        ["sub/../other/*.py"],
        ["!../secret"],
        ["/../etc"],
        [".."],
        ["!.."],
    ],
)
async def test_search_rejects_parent_traversal_globs(remote, bad_globs):
    project, connect, connection, _ = remote
    with pytest.raises(GhosthandError, match=r"\.\.") as exc_info:
        await project.ssh_search("needle", globs=bad_globs)
    assert exc_info.value.error_code == "INVALID_ARGUMENT"
    assert exc_info.value.details["fields"] == ["globs"]
    connect.assert_not_awaited()
    connection.create_process.assert_not_called()


async def test_search_allows_double_dot_inside_filename_globs(remote, process):
    project, _, connection, _ = remote
    connection.create_process.side_effect = None
    connection.create_process.return_value = process(exit_code=1)
    res = await project.ssh_search("needle", globs=["a..b.py", "sub/..keep.py"])
    assert res["exit_code"] == 1
    cmd = shlex.split(connection.create_process.call_args.args[0])[-1]
    assert "-g a..b.py -g sub/..keep.py" in cmd


async def test_search_rg_hidden_excludes_dotgit_unless_targeting_dotgit(
    remote, process
):
    from dataclasses import replace

    project, _, connection, sftp = remote
    sftp.stat.return_value = asyncssh.SFTPAttrs(type=FILEXFER_TYPE_DIRECTORY)
    connection.create_process.side_effect = [process(exit_code=1) for _ in range(7)]

    # include_hidden=True at root places -g '!.git/' AFTER user globs so -g '*' cannot re-include .git/.
    await project.ssh_search("needle", ".", include_hidden=True, globs=["*.py"])
    root_cmd = shlex.split(connection.create_process.call_args.args[0])[-1]
    assert '${rg_req:+"$rg_req"} --hidden -g \'*.py\' -g \'!.git/\'' in root_cmd

    await project.ssh_search("needle", ".", include_hidden=True, globs=["*"])
    star_cmd = shlex.split(connection.create_process.call_args.args[0])[-1]
    assert '${rg_req:+"$rg_req"} --hidden -g \'*\' -g \'!.git/\'' in star_cmd

    # Implicit hidden sub_path outside .git also excludes .git/.
    await project.ssh_search("needle", ".github/workflows")
    gh_cmd = shlex.split(connection.create_process.call_args.args[0])[-1]
    assert '${rg_req:+"$rg_req"} --hidden -g \'!.git/\'' in gh_cmd

    # Explicit sub_path targeting .git or inside .git does NOT exclude .git/.
    await project.ssh_search("needle", ".git")
    git_dir_cmd = shlex.split(connection.create_process.call_args.args[0])[-1]
    assert '${rg_req:+"$rg_req"} --hidden -- ' in git_dir_cmd
    assert "-g '!.git/'" not in git_dir_cmd

    sftp.stat.return_value = asyncssh.SFTPAttrs(type=FILEXFER_TYPE_REGULAR)
    await project.ssh_search("needle", ".git/config")
    git_file_cmd = shlex.split(connection.create_process.call_args.args[0])[-1]
    assert (
        '${rg_req:+"$rg_req"} --hidden --max-depth 1 --files -0 ./.git' in git_file_cmd
    )
    assert "-g '!.git/'" not in git_file_cmd

    # Readonly root also puts -g '!.git/' after user globs, and omits it when targeting .git.
    project.settings = replace(
        project.settings, readonly_roots=(PurePosixPath("/srv/repo"),)
    )
    sftp.stat.return_value = asyncssh.SFTPAttrs(type=FILEXFER_TYPE_DIRECTORY)
    await project.ssh_search("needle", "/srv/repo", include_hidden=True, globs=["*"])
    ro_star_cmd = shlex.split(connection.create_process.call_args.args[0])[-1]
    assert '${rg_req:+"$rg_req"} --hidden -g \'*\' -g \'!.git/\'' in ro_star_cmd

    await project.ssh_search("needle", "/srv/repo/.git")
    ro_git_cmd = shlex.split(connection.create_process.call_args.args[0])[-1]
    assert '${rg_req:+"$rg_req"} --hidden -- ' in ro_git_cmd
    assert "-g '!.git/'" not in ro_git_cmd


@pytest.mark.parametrize("backend", ["rg", "git"])
async def test_search_hidden_with_star_glob_still_excludes_dotgit_e2e(
    remote, linux_shell, tmp_path, backend
):
    spawn, cwd = linux_shell
    if backend == "rg":
        check = await spawn("command -v rg")
        await check.communicate()
        if check.returncode:
            pytest.skip("ripgrep backend verification requires Linux rg")

    (tmp_path / "bin").mkdir()
    setup = await spawn(
        f"for tool in sh setsid awk printf {backend}; do "
        'ln -s "$(command -v "$tool")" "bin/$tool" || exit 1; done'
    )
    _, stderr = await setup.communicate()
    assert setup.returncode == 0, stderr

    (tmp_path / ".git").mkdir()
    (tmp_path / ".git" / "config").write_text("needle in git metadata\n", encoding="utf-8")
    (tmp_path / ".hidden.txt").write_text("needle in hidden file\n", encoding="utf-8")
    (tmp_path / "visible.txt").write_text("needle in visible file\n", encoding="utf-8")

    project, _, connection, sftp = remote
    project.settings = Settings("local", "test", PurePosixPath(cwd), "unused")

    async def spawn_backend(command):
        return await spawn(
            f"export PATH={shlex.quote(cwd + '/bin')} SHELL=/bin/sh; {command}"
        )

    local = shell_connection(spawn_backend)
    connection.create_process.side_effect = local.create_process
    sftp.stat.return_value = asyncssh.SFTPAttrs(type=FILEXFER_TYPE_DIRECTORY)

    res = await project.ssh_search("needle", ".", include_hidden=True, globs=["*"])
    assert res["exit_code"] == 0
    assert {m["path"] for m in res["matches"]} == {".hidden.txt", "visible.txt"}


async def test_search_dir_scope_negative_glob_exclusion_and_reinclusion(
    remote, process
):
    from ghosthand.remote_exec import _dir_scope_excluded

    # Direct helper checks: directory, single file, ancestor, re-inclusion, anchored, and ** globs.
    assert _dir_scope_excluded(PurePosixPath("."), is_file=False, globs=["!templates/"]) is False
    assert _dir_scope_excluded(PurePosixPath("templates"), is_file=False, globs=["!templates/"]) is True
    assert _dir_scope_excluded(PurePosixPath("templates/a.py"), is_file=True, globs=["!templates/"]) is True
    assert (
        _dir_scope_excluded(
            PurePosixPath("templates/a.py"), is_file=True, globs=["!templates/", "*.py"]
        )
        is True
    )
    assert (
        _dir_scope_excluded(
            PurePosixPath("templates/a.py"), is_file=True, globs=["*.py", "!templates/"]
        )
        is True
    )
    assert (
        _dir_scope_excluded(
            PurePosixPath("templates"), is_file=False, globs=["!templates/", "templates/"]
        )
        is False
    )
    assert (
        _dir_scope_excluded(
            PurePosixPath("templates/a.py"),
            is_file=True,
            globs=["!templates/", "templates/"],
        )
        is False
    )
    assert (
        _dir_scope_excluded(
            PurePosixPath("templates"), is_file=False, globs=["!templates/**", "*.py"]
        )
        is False
    )
    assert (
        _dir_scope_excluded(
            PurePosixPath("templates/sub"),
            is_file=False,
            globs=["!templates/**", "*.py"],
        )
        is True
    )
    assert (
        _dir_scope_excluded(
            PurePosixPath("templates/sub/a.py"),
            is_file=True,
            globs=["!templates/**", "*.py"],
        )
        is True
    )
    assert (
        _dir_scope_excluded(
            PurePosixPath("a/templates/b.py"), is_file=True, globs=["!templates/"]
        )
        is True
    )
    assert (
        _dir_scope_excluded(
            PurePosixPath("a/templates/b.py"), is_file=True, globs=["!/templates/"]
        )
        is False
    )

    # Generated rg commands short-circuit with `false` when excluded, and run rg when re-included.
    project, _, connection, sftp = remote
    connection.create_process.side_effect = [process(exit_code=1) for _ in range(5)]

    sftp.stat.return_value = asyncssh.SFTPAttrs(type=FILEXFER_TYPE_DIRECTORY)
    await project.ssh_search("x", "templates", globs=["!templates/", "*.py"])
    excl_dir_cmd = shlex.split(connection.create_process.call_args.args[0])[-1]
    assert '{ false; echo "P$?" >&4; }' in excl_dir_cmd

    sftp.stat.return_value = asyncssh.SFTPAttrs(type=FILEXFER_TYPE_REGULAR)
    await project.ssh_search("x", "templates/a.py", globs=["!templates/", "*.py"])
    excl_file_cmd = shlex.split(connection.create_process.call_args.args[0])[-1]
    assert '{ false; echo "P$?" >&4; }' in excl_file_cmd

    # Re-included directory runs rg directly on ./templates.
    sftp.stat.return_value = asyncssh.SFTPAttrs(type=FILEXFER_TYPE_DIRECTORY)
    await project.ssh_search("x", "templates", globs=["!templates/", "templates/"])
    reincl_dir_cmd = shlex.split(connection.create_process.call_args.args[0])[-1]
    assert '{ false; echo "P$?" >&4; }' not in reincl_dir_cmd
    assert "-- x ./templates" in reincl_dir_cmd

    # !templates/** + *.py does not short-circuit templates itself, but does short-circuit templates/sub/a.py.
    await project.ssh_search("x", "templates", globs=["!templates/**", "*.py"])
    globstar_dir_cmd = shlex.split(connection.create_process.call_args.args[0])[-1]
    assert '{ false; echo "P$?" >&4; }' not in globstar_dir_cmd
    assert "-- x ./templates" in globstar_dir_cmd

    sftp.stat.return_value = asyncssh.SFTPAttrs(type=FILEXFER_TYPE_REGULAR)
    await project.ssh_search("x", "templates/sub/a.py", globs=["!templates/**", "*.py"])
    globstar_file_cmd = shlex.split(connection.create_process.call_args.args[0])[-1]
    assert '{ false; echo "P$?" >&4; }' in globstar_file_cmd


@pytest.mark.parametrize(
    ("awk_name", "locale"),
    [("awk", "C.UTF-8"), ("awk", "C"), ("mawk", "C.UTF-8")],
)
async def test_search_awk_window_multibyte_utf8_and_long_ascii_preview(
    remote, linux_shell, tmp_path, awk_name, locale
):
    spawn, cwd = linux_shell
    project, _, connection, sftp = remote
    project.settings = Settings("local", "test", PurePosixPath(cwd), "unused")

    check_awk = await spawn(f"command -v {awk_name}")
    await check_awk.communicate()
    if check_awk.returncode:
        pytest.skip(f"{awk_name} not available in Linux shell")

    bin_dir = tmp_path / "bin"
    bin_dir.mkdir()
    setup = await spawn(
        "for tool in sh setsid printf cat; do "
        'ln -s "$(command -v "$tool")" "bin/$tool" || exit 1; done; '
        f'ln -s "$(command -v {awk_name})" "bin/awk" || exit 1'
    )
    _, stderr = await setup.communicate()
    assert setup.returncode == 0, stderr

    # 209-char (609-byte) line must NOT be falsely truncated;
    # 610-char (1810-byte) and 2000-char (6000-byte) lines must truncate cleanly to 500 Unicode chars with zero \ufffd.
    line_209 = ("汉" * 100) + "a" * 7 + "目标" + ("字" * 100)
    assert len(line_209) == 209
    assert len(line_209.encode("utf-8")) == 613

    line_610 = ("甲" * 300) + "x" * 8 + "目标" + ("乙" * 300)
    assert len(line_610) == 610
    assert len(line_610.encode("utf-8")) == 1814

    line_610_tail = ("丙" * 608) + "目标"
    assert len(line_610_tail) == 610

    line_610_head = "目标" + ("丁" * 608)
    assert len(line_610_head) == 610

    line_2000 = "a" + ("丙" * 999) + "目标" + ("丁" * 998)
    assert len(line_2000) == 2000
    assert len(line_2000.encode("utf-8")) > 5900

    (tmp_path / "stub_out").write_bytes(
        f"./zh.txt\x001:{line_209}\n"
        f"./zh.txt\x002:{line_610}\n"
        f"./zh.txt\x003:{line_610_tail}\n"
        f"./zh.txt\x004:{line_610_head}\n"
        f"./zh.txt\x005:{line_2000}\n".encode()
    )
    rg_stub = bin_dir / "rg"
    rg_stub.write_text("#!/bin/sh\ncat stub_out\nexit 0\n", encoding="utf-8", newline="\n")
    chmod = await spawn("chmod +x bin/rg")
    await chmod.communicate()
    assert chmod.returncode == 0

    async def spawn_stub(command):
        return await spawn(
            f"export LC_ALL={locale} PATH={shlex.quote(cwd + '/bin')} SHELL=/bin/sh; {command}"
        )

    local = shell_connection(spawn_stub)
    connection.create_process.side_effect = local.create_process
    sftp.stat.return_value = asyncssh.SFTPAttrs(type=FILEXFER_TYPE_DIRECTORY)

    res = await project.ssh_search("目标")
    assert res["exit_code"] == 0
    assert len(res["matches"]) == 5

    m1, m2, m3, m4, m5 = res["matches"]
    assert m1 == {"path": "zh.txt", "line": 1, "text": line_209}
    assert "\ufffd" not in m1["text"]

    for m in (m2, m5):
        text = m["text"]
        assert "\ufffd" not in text
        assert "目标" in text
        assert text.startswith(_TRUNCATED_PREFIX)
        assert text.endswith(_TRUNCATED_SUFFIX)
        assert text.count("...[truncated]") == 2
        core = text[len(_TRUNCATED_PREFIX) : -len(_TRUNCATED_SUFFIX)]
        assert len(core) == _MAX_MATCH_TEXT

    assert m3["text"].startswith(_TRUNCATED_PREFIX)
    assert not m3["text"].endswith(_TRUNCATED_SUFFIX)
    assert m3["text"].endswith("目标")
    assert len(m3["text"][len(_TRUNCATED_PREFIX) :]) == _MAX_MATCH_TEXT

    assert not m4["text"].startswith(_TRUNCATED_PREFIX)
    assert m4["text"].endswith(_TRUNCATED_SUFFIX)
    assert m4["text"].startswith("目标")
    assert len(m4["text"][: -len(_TRUNCATED_SUFFIX)]) == _MAX_MATCH_TEXT

    # Long ASCII line (1800 chars, match at char 1700) under tight output_limit=600 MUST keep exact 500-char
    # centered window in byte_mode so the match survives stdout preview truncation.
    ascii_line = ("a" * 1700) + "NEEDLE" + ("b" * 94)
    assert len(ascii_line) == 1800
    (tmp_path / "stub_out").write_bytes(f"./big.js\x009:{ascii_line}\n".encode())
    project.settings = Settings(
        "local", "test", PurePosixPath(cwd), "unused", output_limit=600
    )
    ascii_res = await project.ssh_search("NEEDLE")
    assert ascii_res["exit_code"] == 0
    assert ascii_res["output_truncated"] is False
    assert len(ascii_res["matches"]) == 1
    ascii_text = ascii_res["matches"][0]["text"]
    assert "NEEDLE" in ascii_text
    assert ascii_text.startswith(_TRUNCATED_PREFIX)
    assert not ascii_text.endswith(_TRUNCATED_SUFFIX)
    assert len(ascii_text[len(_TRUNCATED_PREFIX) :]) == _MAX_MATCH_TEXT


@pytest.mark.parametrize("awk_name", ["awk", "mawk"])
async def test_search_single_file_awk_missing_or_corrupted_rc_fails_closed(
    linux_shell, awk_name
):
    from ghosthand.remote_exec import _SEARCH_AWK_SINGLE_FILE

    spawn, _ = linux_shell
    check_awk = await spawn(f"command -v {awk_name}")
    await check_awk.communicate()
    if check_awk.returncode:
        pytest.skip(f"{awk_name} not available in Linux shell")

    for raw_bytes, expected in (
        (b"./sub/other.js\x00", "0 2"),
        (b"", "0 2"),
        (b"./sub/other.js\x00__RC__=abc\x00", "0 2"),
        (b"./sub/other.js\x00__RC__=0extra\x00", "0 2"),
        (b"./sub/other.js\x00__RC__=0\x00", "0 0"),
        (b"./sub/file.js\x00__RC__=0\x00", "1 0"),
        (b"./sub/file.js\x00", "1 2"),
        (b"./sub/file.js\x00__RC__=2\x00", "1 2"),
        (b"./sub/file.js\x00__RC__=bad\x00", "1 2"),
    ):
        proc = await spawn(
            f"GHOSTHAND_SCOPE=./sub/file.js {awk_name} {_SEARCH_AWK_SINGLE_FILE}"
        )
        out, err = await proc.communicate(raw_bytes)
        assert proc.returncode == 0, err
        assert out.decode("utf-8").strip() == expected

    # End-to-end POSIX case handler fails closed with exit code 2 on missing/corrupted/non-zero __RC__,
    # even when the target file was already emitted before failure.
    for bad_stream in (
        r"printf './sub/other.js\0'",
        r"printf './sub/other.js\0__RC__=bad\0'",
        r"printf './sub/file.js\0'",
        r"printf './sub/file.js\0__RC__=2\0'",
        r"printf './sub/file.js\0__RC__=bad\0'",
    ):
        check_case = await spawn(
            f"( chk=$( {{ {bad_stream}; }} | GHOSTHAND_SCOPE=./sub/file.js {awk_name} {_SEARCH_AWK_SINGLE_FILE} ); "
            'case "$chk" in "1 0") exit 0 ;; "0 0"|"0 1") exit 1 ;; '
            '"0 "*) exit "${chk#0 }" ;; "1 "*) exit "${chk#1 }" ;; *) exit 2 ;; esac )'
        )
        await check_case.communicate()
        assert check_case.returncode == 2


def test_glob_to_regex_brace_alternation_and_dir_scope():
    from ghosthand.remote_exec import (
        _dir_scope_excluded,
        _glob_match,
        _glob_matches_file,
    )

    # Basic and nested brace alternation.
    assert _glob_match("**/{templates,tests}", "templates") is True
    assert _glob_match("**/{templates,tests}", "tests") is True
    assert _glob_match("**/{templates,tests}", "ghosthand/templates") is True
    assert _glob_match("**/{templates,tests}", "src") is False
    assert _glob_match("**/{templates,tests}", "templates2") is False

    assert _glob_match("**/{a,{templates,tests}}", "a") is True
    assert _glob_match("**/{a,{templates,tests}}", "ghosthand/templates") is True
    assert _glob_match("**/{a,{templates,tests}}", "sub/tests") is True
    assert _glob_match("**/{a,{templates,tests}}", "b") is False

    # Empty alternatives match ripgrep globset semantics: empty branches in `{2,}`/`{,2}`
    # do not match empty string, whereas `{}` matches empty.
    assert _glob_match("templates{2,}", "templates2") is True
    assert _glob_match("templates{2,}", "templates") is False
    assert _glob_match("templates{2,}", "templates3") is False
    assert _glob_match("templates{,2}", "templates2") is True
    assert _glob_match("templates{,2}", "templates") is False
    assert _glob_match("templates{}", "templates") is True
    assert _glob_match("templates{}", "templates2") is False
    assert (
        _dir_scope_excluded(
            PurePosixPath("ghosthand/templates"),
            is_file=False,
            globs=["!templates{2,}/"],
        )
        is False
    )
    assert (
        _dir_scope_excluded(
            PurePosixPath("ghosthand/templates2"),
            is_file=False,
            globs=["!templates{2,}/"],
        )
        is True
    )
    # Pathological unmatched opening braces compile in linear time without quadratic rescans.
    many_open = "{" * 2000
    assert _glob_match(many_open, many_open) is True
    assert _glob_match(many_open, "x") is False

    # Escaped braces / commas stay literal.
    assert _glob_match(r"\{templates,tests\}", "{templates,tests}") is True
    assert _glob_match(r"\{templates,tests\}", "templates") is False
    assert _glob_match(r"\{templates,tests\}", "tests") is False
    assert _glob_match(r"{a\,b,c}", "a,b") is True
    assert _glob_match(r"{a\,b,c}", "c") is True
    assert _glob_match(r"{a\,b,c}", "a") is False

    # Unclosed brace falls back cleanly to literal '{' without raising.
    assert _glob_match("{templates", "{templates") is True
    assert _glob_match("{templates", "templates") is False
    assert _glob_match("{a,{b,c}", "{a,b") is True
    assert _glob_match("{a,{b,c}", "{a,c") is True

    # Character classes containing '{', ',', '}' keep them literal.
    assert _glob_match("[{,}]", "{") is True
    assert _glob_match("[{,}]", ",") is True
    assert _glob_match("[{,}]", "}") is True
    assert _glob_match("[{,}]", "a") is False
    assert _glob_match("{[a,b],c}", "a") is True
    assert _glob_match("{[a,b],c}", ",") is True
    assert _glob_match("{[a,b],c}", "c") is True
    assert _glob_match("{[}],c}", "}") is True

    # Deeply nested braces hit the depth guard safely without raising.
    deep = ("{" * 25) + "a,b" + ("}" * 25)
    assert isinstance(_glob_match(deep, "a"), bool)

    # File matching and directory scope exclusion with brace globs.
    assert _glob_matches_file(PurePosixPath("src/app.py"), "*.{py,ts}") is True
    assert _glob_matches_file(PurePosixPath("src/app.rs"), "*.{py,ts}") is False

    for target, is_file in (
        (PurePosixPath("ghosthand/templates"), False),
        (PurePosixPath("ghosthand/templates/skill"), False),
        (PurePosixPath("ghosthand/templates/skill/SKILL.md"), True),
        (PurePosixPath("tests"), False),
        (PurePosixPath("tests/test_sample.md"), True),
    ):
        assert _dir_scope_excluded(target, is_file=is_file, globs=["!{templates,tests}/"]) is True
        assert (
            _dir_scope_excluded(
                target, is_file=is_file, globs=["!{templates,tests}/", "*.md"]
            )
            is True
        )
        assert (
            _dir_scope_excluded(
                target, is_file=is_file, globs=["!{a,{templates,tests}}/"]
            )
            is True
        )
        assert (
            _dir_scope_excluded(
                target,
                is_file=is_file,
                globs=["!{templates,tests}/", "{templates,tests}/"],
            )
            is False
        )

    assert (
        _dir_scope_excluded(
            PurePosixPath("ghosthand/templates"),
            is_file=False,
            globs=[r"!\{templates,tests\}/"],
        )
        is False
    )
    assert (
        _dir_scope_excluded(
            PurePosixPath("ghosthand/{templates,tests}"),
            is_file=False,
            globs=[r"!\{templates,tests\}/"],
        )
        is True
    )
    assert (
        _dir_scope_excluded(
            PurePosixPath("ghosthand/templates"),
            is_file=False,
            globs=["!{templates/"],
        )
        is False
    )


@pytest.mark.parametrize("backend", ["rg_shim", "rg"])
async def test_search_brace_negative_glob_consistent_across_root_dir_and_file(
    remote, linux_shell, tmp_path, backend
):
    from pathlib import Path

    spawn, cwd = linux_shell
    if backend == "rg":
        check = await spawn("command -v rg")
        await check.communicate()
        if check.returncode:
            pytest.skip("real ripgrep test requires Linux rg")

    bin_dir = tmp_path / "bin"
    bin_dir.mkdir()
    proj_dir = tmp_path / "proj"
    proj_dir.mkdir()
    setup_tools = ["sh", "setsid", "awk", "printf"]
    if backend == "rg":
        setup_tools.append("rg")
    else:
        setup_tools.extend(["env", "python3"])
    setup = await spawn(
        f"for tool in {' '.join(setup_tools)}; do "
        'ln -s "$(command -v "$tool")" "bin/$tool" || exit 1; done'
    )
    _, stderr = await setup.communicate()
    assert setup.returncode == 0, stderr

    if backend == "rg_shim":
        # Real-filesystem rg shim that evaluates -g globs (including {a,b}) on traversed
        # children, mirroring real rg's behavior of not checking ancestors of explicit targets.
        shim = (
            "#!/usr/bin/env python3\n"
            "import os, re, sys\n"
            "args = sys.argv[1:]\n"
            "files_mode = False\n"
            "max_depth = None\n"
            "globs = []\n"
            "i = 0\n"
            "while i < len(args):\n"
            "    a = args[i]\n"
            "    if a == '--': i += 1; break\n"
            "    elif a == '--files': files_mode = True; i += 1\n"
            "    elif a == '--max-depth': max_depth = int(args[i + 1]); i += 2\n"
            "    elif a == '-g': globs.append(args[i + 1]); i += 2\n"
            "    elif a.startswith('-'): i += 1\n"
            "    else: break\n"
            "rest = args[i:]\n"
            "def expand_braces(p):\n"
            "    m = re.search(r'\\{([^{}]+)\\}', p)\n"
            "    if not m: return [p]\n"
            "    res = []\n"
            "    for alt in m.group(1).split(','):\n"
            "        res.extend(expand_braces(p[:m.start()] + alt + p[m.end():]))\n"
            "    return res\n"
            "def glob_re(p):\n"
            "    out = ['\\\\A']\n"
            "    j = 0\n"
            "    while j < len(p):\n"
            "        if p[j:j+3] == '**/': out.append('(?:.*/)?'); j += 3\n"
            "        elif p[j:j+2] == '**': out.append('.*'); j += 2\n"
            "        elif p[j] == '*': out.append('[^/]*'); j += 1\n"
            "        else: out.append(re.escape(p[j])); j += 1\n"
            "    out.append('\\\\Z')\n"
            "    return re.compile(''.join(out))\n"
            "rules = []\n"
            "for g in globs:\n"
            "    neg = g.startswith('!')\n"
            "    b = g[1:] if neg else g\n"
            "    dir_only = b.endswith('/')\n"
            "    b = b.lstrip('/').rstrip('/')\n"
            "    pats = [glob_re(x if '/' in x else '**/' + x) for x in expand_braces(b)]\n"
            "    rules.append((neg, dir_only, pats))\n"
            "def dir_excluded(rel):\n"
            "    excl = False\n"
            "    for neg, _do, pats in rules:\n"
            "        if any(r.match(rel) for r in pats): excl = neg\n"
            "    return excl\n"
            "def file_allowed(rel):\n"
            "    has_pos = any(not neg and not do for neg, do, _ in rules)\n"
            "    ok = not has_pos\n"
            "    for neg, do, pats in rules:\n"
            "        if do: continue\n"
            "        if any(r.match(rel) for r in pats): ok = not neg\n"
            "    return ok\n"
            "def iter_files(root):\n"
            "    if os.path.isfile(root): yield root; return\n"
            "    base_depth = 0 if root == '.' else len(root.lstrip('./').split('/'))\n"
            "    for dp, dns, fns in os.walk(root):\n"
            "        rel_dp = '' if dp == '.' else dp[2:] if dp.startswith('./') else dp\n"
            "        cur_depth = 0 if not rel_dp else len(rel_dp.split('/'))\n"
            "        if max_depth is not None and cur_depth - base_depth >= max_depth:\n"
            "            dns[:] = []\n"
            "        else:\n"
            "            dns[:] = [d for d in sorted(dns) if not dir_excluded((rel_dp + '/' if rel_dp else '') + d)]\n"
            "        for f in sorted(fns):\n"
            "            rel = (rel_dp + '/' if rel_dp else '') + f\n"
            "            if file_allowed(rel): yield './' + rel\n"
            "if files_mode:\n"
            "    found = False\n"
            "    for f in iter_files(rest[0]):\n"
            "        sys.stdout.buffer.write(f.encode() + b'\\0')\n"
            "        found = True\n"
            "    sys.exit(0 if found else 1)\n"
            "needle, target = rest[0], rest[1]\n"
            "hit = False\n"
            "for f in iter_files(target):\n"
            "    with open(f, 'r', encoding='utf-8') as fh:\n"
            "        for ln, line in enumerate(fh, 1):\n"
            "            if needle in line:\n"
            "                sys.stdout.buffer.write(f'{f}\\0{ln}:{line.rstrip(chr(10))}\\n'.encode())\n"
            "                hit = True\n"
            "sys.exit(0 if hit else 1)\n"
        )
        rg_path = bin_dir / "rg"
        rg_path.write_text(shim, encoding="utf-8", newline="\n")
        chmod = await spawn("chmod +x bin/rg")
        await chmod.communicate()
        assert chmod.returncode == 0

    (proj_dir / "ghosthand" / "templates" / "skill").mkdir(parents=True)
    (proj_dir / "tests").mkdir()
    (proj_dir / "docs").mkdir()
    (proj_dir / "ghosthand" / "templates" / "skill" / "SKILL.md").write_text(
        "brace_needle in template\n", encoding="utf-8"
    )
    (proj_dir / "tests" / "test_sample.md").write_text(
        "brace_needle in tests\n", encoding="utf-8"
    )
    (proj_dir / "docs" / "guide.md").write_text(
        "brace_needle in docs md\n", encoding="utf-8"
    )
    (proj_dir / "docs" / "notes.txt").write_text(
        "brace_needle in docs txt\n", encoding="utf-8"
    )

    proj_posix = PurePosixPath(f"{cwd}/proj")
    project, _, connection, sftp = remote
    project.settings = Settings("local", "test", proj_posix, "unused")

    async def spawn_backend(command):
        return await spawn(
            f"export PATH={shlex.quote(cwd + '/bin')} SHELL=/bin/sh; {command}"
        )

    local = shell_connection(spawn_backend)
    connection.create_process.side_effect = local.create_process

    async def real_stat(path: str) -> asyncssh.SFTPAttrs:
        rel = PurePosixPath(path).relative_to(proj_posix)
        host_path = proj_dir / Path(*rel.parts)
        kind = FILEXFER_TYPE_DIRECTORY if host_path.is_dir() else FILEXFER_TYPE_REGULAR
        return asyncssh.SFTPAttrs(type=kind)

    sftp.stat.side_effect = real_stat

    for globs, expected_root_paths in (
        (["!{templates,tests}/"], {"docs/guide.md", "docs/notes.txt"}),
        (["!{templates,tests}/", "*.md"], {"docs/guide.md"}),
    ):
        root_res = await project.ssh_search("brace_needle", ".", globs=globs)
        assert root_res["exit_code"] == 0
        assert {m["path"] for m in root_res["matches"]} == expected_root_paths

        # Scoped excluded dir, nested dir, and single file must match root's exclusion identically.
        for excluded_scope in (
            "ghosthand/templates",
            "ghosthand/templates/skill",
            "ghosthand/templates/skill/SKILL.md",
            "tests",
            "tests/test_sample.md",
        ):
            scoped_res = await project.ssh_search(
                "brace_needle", excluded_scope, globs=globs
            )
            assert scoped_res["exit_code"] == 1
            assert scoped_res["matches"] == []

        # Non-excluded subdir and single file still return their expected matches.
        docs_res = await project.ssh_search("brace_needle", "docs", globs=globs)
        assert docs_res["exit_code"] == 0
        assert {m["path"] for m in docs_res["matches"]} == expected_root_paths

        guide_res = await project.ssh_search(
            "brace_needle", "docs/guide.md", globs=globs
        )
        assert guide_res["exit_code"] == 0
        assert [m["path"] for m in guide_res["matches"]] == ["docs/guide.md"]


async def test_exec_and_search_unrestricted_absolute_and_writable_roots(
    remote, process
):
    from dataclasses import replace

    project, _, connection, sftp = remote
    sftp.stat.return_value = asyncssh.SFTPAttrs(type=FILEXFER_TYPE_DIRECTORY)

    # Default unrestricted mode allows explicit absolute cwd in exec and absolute sub_path in search.
    exec_res = await project.ssh_exec("pwd", cwd="/var/tmp")
    assert exec_res["cwd"] == "/var/tmp"
    exec_tokens = shlex.split(connection.create_process.call_args.args[0])
    assert exec_tokens[:2] == ["/bin/sh", "-c"]
    assert exec_tokens[2].startswith(
        'cd -P /var/tmp && [ "$PWD" = /var/tmp ] || exit 125; '
    )

    connection.create_process.side_effect = lambda *_a, **_kw: process(
        "./nginx.conf\x001:server\n"
    )
    search_res = await project.ssh_search("server", "/etc/nginx")
    assert search_res["path"] == "/etc/nginx"
    assert search_res["matches"] == [
        {"path": "/etc/nginx/nginx.conf", "line": 1, "text": "server"}
    ]

    # writable_roots auto-enables restricted mode: exec allows writable_roots, blocks readonly_roots & outside;
    # search allows both readonly_roots and writable_roots, blocks outside.
    project.settings = replace(
        project.settings,
        readonly_roots=(PurePosixPath("/var/log"),),
        writable_roots=(PurePosixPath("/var/app"),),
    )
    ok_exec = await project.ssh_exec("pwd", cwd="/var/app/sub")
    assert ok_exec["cwd"] == "/var/app/sub"
    for blocked_cwd in ("/var/log", "/etc"):
        with pytest.raises(GhosthandError) as err:
            await project.ssh_exec("pwd", cwd=blocked_cwd)
        assert err.value.error_code == "PATH_OUTSIDE_ROOT"

    for allowed_search in ("/var/log", "/var/app"):
        res = await project.ssh_search("server", allowed_search)
        assert res["path"] == allowed_search
    with pytest.raises(GhosthandError) as outside_search:
        await project.ssh_search("server", "/etc")
    assert outside_search.value.error_code == "PATH_OUTSIDE_ROOT"


async def test_exec_merge_stderr_wrapper_and_validation(remote, process):
    project, connect, connection, _ = remote
    connection.create_process.side_effect = lambda *_a, **_kw: process("out\n", "", 0)

    # Default merge_stderr=False omits 2>&1 redirection in the wrapper.
    await project.ssh_exec("echo hi")
    default_cmd = connection.create_process.call_args.args[0]
    default_tokens = shlex.split(default_cmd)
    assert default_tokens[:2] == ["/bin/sh", "-c"]
    default_wrapper = shlex.split(default_tokens[2])[-3]
    assert 'printf "%s\\n" "$$" >&2;' in default_wrapper
    assert default_wrapper.endswith('exec "$sh_bin" -c "$1"')
    assert "2>&1" not in default_wrapper

    # merge_stderr=True appends 2>&1 AFTER the PGID handshake.
    await project.ssh_exec("echo hi", merge_stderr=True)
    merged_cmd = connection.create_process.call_args.args[0]
    merged_tokens = shlex.split(merged_cmd)
    assert merged_tokens[:2] == ["/bin/sh", "-c"]
    merged_wrapper = shlex.split(merged_tokens[2])[-3]
    assert 'printf "%s\\n" "$$" >&2;' in merged_wrapper
    assert merged_wrapper.endswith('exec "$sh_bin" -c "$1" 2>&1')

    # Non-bool merge_stderr rejected before connecting.
    connect.reset_mock()
    with pytest.raises(GhosthandError) as bad_err:
        await project.ssh_exec("echo hi", merge_stderr=cast(bool, "true"))
    assert bad_err.value.error_code == "INVALID_ARGUMENT"


async def test_run_command_search_uses_bin_sh_while_exec_uses_user_shell(
    remote, process, remote_root
):
    project, _, connection, _ = remote
    connection.create_process.side_effect = lambda *_a, **_kw: process("out\n", "", 0)

    await run_command(
        project,
        connection,
        "export PATH=/usr/bin; rg needle",
        remote_root,
        timeout=10,
        search=True,
        merge_stderr=True,
    )
    search_cmd = connection.create_process.call_args.args[0]
    search_tokens = shlex.split(search_cmd)
    # Outer launch must invoke /bin/sh -c directly so non-POSIX login shells (csh/fish) never parse cd/&&.
    assert search_tokens[:2] == ["/bin/sh", "-c"]
    assert search_tokens[-1] == "export PATH=/usr/bin; rg needle"
    search_prelude = search_tokens[2]
    search_wrapper = shlex.split(search_prelude)[-3]
    assert search_wrapper.endswith('exec /bin/sh -c "$1"')
    assert "${SHELL" not in search_wrapper
    assert "2>&1" not in search_wrapper

    await run_command(
        project,
        connection,
        "echo hi",
        remote_root,
        timeout=10,
        search=False,
    )
    exec_cmd = connection.create_process.call_args.args[0]
    exec_tokens = shlex.split(exec_cmd)
    assert exec_tokens[:2] == ["/bin/sh", "-c"]
    assert exec_tokens[-1] == "echo hi"
    exec_wrapper = shlex.split(exec_tokens[2])[-3]
    assert "sh_bin=/bin/sh;" in exec_wrapper
    assert 'exec "$sh_bin" -c "$1"' in exec_wrapper


async def test_exec_merge_stderr_chronological_linux_shell(linux_shell):
    spawn, cwd = linux_shell
    project = SSHProject(Settings("local", "test", PurePosixPath(cwd), "unused"))
    command = "printf 'out1\\n'; printf 'err1\\n' >&2; printf 'out2\\n'"
    result = await run_command(
        project,
        shell_connection(spawn),
        command,
        PurePosixPath(cwd),
        timeout=10,
        merge_stderr=True,
    )
    assert result["exit_code"] == 0
    assert result["stdout"] == "out1\nerr1\nout2\n"
    assert result["stderr"] == ""


async def test_run_command_pwd_toctou_check_rejects_symlink_swap(linux_shell):
    spawn, cwd = linux_shell
    setup = await spawn("mkdir -p real_dir && ln -s real_dir swap_link")
    await setup.communicate()
    assert setup.returncode == 0

    project = SSHProject(Settings("local", "test", PurePosixPath(cwd), "unused"))
    with pytest.raises(GhosthandError) as err:
        await run_command(
            project,
            shell_connection(spawn),
            "pwd",
            PurePosixPath(cwd) / "swap_link",
            timeout=10,
        )
    assert err.value.error_code == "EXEC_START_FAILED"


async def test_search_absolute_single_file_honors_gitignore_probe(remote, linux_shell):
    spawn, cwd = linux_shell
    check_rg = await spawn("command -v rg >/dev/null 2>&1")
    await check_rg.communicate()
    if check_rg.returncode != 0:
        pytest.skip("ripgrep (rg) is not installed in linux_shell")

    setup = await spawn(
        "mkdir -p ext && printf 'ignored.log\\n' > ext/.gitignore "
        "&& printf 'probe_needle\\n' > ext/ignored.log "
        "&& printf 'probe_needle\\n' > ext/kept.log"
    )
    await setup.communicate()
    assert setup.returncode == 0

    ext_dir = PurePosixPath(cwd) / "ext"
    ignored_file = ext_dir / "ignored.log"
    kept_file = ext_dir / "kept.log"

    project, _, connection, sftp = remote
    local = shell_connection(spawn)
    connection.create_process.side_effect = local.create_process
    sftp.realpath.side_effect = lambda p: p
    sftp.stat.return_value = asyncssh.SFTPAttrs(type=FILEXFER_TYPE_REGULAR)

    ignored_res = await project.ssh_search("probe_needle", str(ignored_file))
    assert ignored_res["matches"] == []
    assert ignored_res["exit_code"] == 1

    kept_res = await project.ssh_search("probe_needle", str(kept_file))
    assert kept_res["matches"] == [
        {"path": str(kept_file), "line": 1, "text": "probe_needle"}
    ]


@pytest.mark.parametrize(
    ("help_flags", "reject_flags", "expect_cfg", "expect_req"),
    [
        # Legacy ripgrep < 13 (e.g. Ubuntu 20.04 rg 11.0.2, Debian 11 rg 12.1.1):
        # advertises --no-config, rejects --no-require-git with exit code 2.
        ("--no-config\n", ["--no-require-git"], True, False),
        # Ancient ripgrep lacking both --no-config and --no-require-git.
        ("--color\n", ["--no-config", "--no-require-git"], False, False),
        # Modern ripgrep >= 13: advertises both flags and receives both.
        ("--no-config\n--no-require-git\n", [], True, True),
    ],
)
async def test_search_rg_capability_probe_legacy_and_modern_linux_shell(
    remote, linux_shell, tmp_path, help_flags, reject_flags, expect_cfg, expect_req
):
    spawn, cwd = linux_shell
    project, _, connection, sftp = remote
    project.settings = Settings("local", "test", PurePosixPath(cwd), "unused")

    bin_dir = tmp_path / "bin"
    bin_dir.mkdir()
    # Minimal PATH without external grep proves the probe runs in pure POSIX sh.
    setup = await spawn(
        "for tool in sh setsid printf cat awk; do "
        'ln -s "$(command -v "$tool")" "bin/$tool" || exit 1; done'
    )
    _, stderr = await setup.communicate()
    assert setup.returncode == 0, stderr

    reject_cases = "\n".join(
        f'  {flag}) printf "error: unexpected argument %s\\n" "$arg" >&2; exit 2 ;;'
        for flag in reject_flags
    )
    rg_stub = bin_dir / "rg"
    rg_stub.write_text(
        "#!/bin/sh\n"
        'if [ "$1" = "--help" ]; then\n'
        f"  printf %s {shlex.quote(help_flags)}\n"
        "  exit 0\n"
        "fi\n"
        'printf "%s\\n" "$*" >> rg_calls.log\n'
        'for arg in "$@"; do\n'
        '  case "$arg" in\n'
        f"{reject_cases}\n"
        "  esac\n"
        "done\n"
        'for arg in "$@"; do\n'
        '  if [ "$arg" = "--files" ]; then\n'
        "    printf './sub/app.py\\0'\n"
        "    exit 0\n"
        "  fi\n"
        "done\n"
        "printf './sub/app.py\\0%s\\n' '1:needle hit'\n"
        "exit 0\n",
        encoding="utf-8",
        newline="\n",
    )
    chmod = await spawn("chmod +x bin/rg")
    await chmod.communicate()
    assert chmod.returncode == 0

    async def spawn_stub(command):
        return await spawn(
            f"export PATH={shlex.quote(cwd + '/bin')} SHELL=/bin/sh; {command}"
        )

    local = shell_connection(spawn_stub)
    connection.create_process.side_effect = local.create_process

    # 1. Directory search.
    sftp.stat.return_value = asyncssh.SFTPAttrs(type=FILEXFER_TYPE_DIRECTORY)
    dir_res = await project.ssh_search("needle", "sub")
    assert dir_res["exit_code"] == 0
    assert dir_res["stderr"] == ""
    assert dir_res["matches"] == [{"path": "sub/app.py", "line": 1, "text": "needle hit"}]

    # 2. Single-file search (runs --files probe AND rg search).
    sftp.stat.return_value = asyncssh.SFTPAttrs(type=FILEXFER_TYPE_REGULAR)
    file_res = await project.ssh_search("needle", "sub/app.py")
    assert file_res["exit_code"] == 0
    assert file_res["stderr"] == ""
    assert file_res["matches"] == [{"path": "sub/app.py", "line": 1, "text": "needle hit"}]

    calls = (tmp_path / "rg_calls.log").read_text(encoding="utf-8").splitlines()
    assert len(calls) == 3  # dir search, single-file --files probe, single-file search
    dir_call, probe_call, single_call = calls
    assert ("--no-config" in dir_call) is expect_cfg
    assert ("--no-require-git" in dir_call) is expect_req
    assert ("--no-config" in probe_call) is expect_cfg
    assert ("--no-require-git" in probe_call) is expect_req
    assert ("--no-config" in single_call) is expect_cfg
    assert "--no-require-git" not in single_call


@pytest.mark.parametrize(
    ("help_text", "reject_nocol", "expect_nocol"),
    [
        # Legacy git < 2.19: help lacks --column and rejects --no-column with exit 129.
        ("usage: git grep [options]\n    --no-index\n", True, False),
        # Git 2.19..2.39: help advertises --column.
        ("usage: git grep [options]\n    --column   show column\n", False, True),
        # Git 2.40+: help advertises --[no-]column.
        ("usage: git grep [options]\n    --[no-]column   show column\n", False, True),
    ],
)
async def test_search_git_grep_capability_probe_legacy_and_modern_linux_shell(
    remote, linux_shell, tmp_path, help_text, reject_nocol, expect_nocol
):
    spawn, cwd = linux_shell
    project, _, connection, sftp = remote
    project.settings = Settings("local", "test", PurePosixPath(cwd), "unused")

    bin_dir = tmp_path / "bin"
    bin_dir.mkdir()
    setup = await spawn(
        "for tool in sh setsid printf cat awk; do "
        'ln -s "$(command -v "$tool")" "bin/$tool" || exit 1; done'
    )
    _, stderr = await setup.communicate()
    assert setup.returncode == 0, stderr

    reject_block = (
        'for arg in "$@"; do\n'
        '  if [ "$arg" = "--no-column" ]; then\n'
        "    printf 'error: unknown option --no-column\\n' >&2\n"
        "    exit 129\n"
        "  fi\n"
        "done\n"
        if reject_nocol
        else ""
    )
    git_stub = bin_dir / "git"
    git_stub.write_text(
        "#!/bin/sh\n"
        'if [ "$1" = "grep" ] && [ "$2" = "-h" ]; then\n'
        f"  printf %s {shlex.quote(help_text)} >&2\n"
        "  exit 129\n"
        "fi\n"
        'printf "%s\\n" "$*" >> git_calls.log\n'
        f"{reject_block}"
        "printf 'sub/app.py\\0%s\\0%s\\n' '1' 'needle hit'\n"
        "exit 0\n",
        encoding="utf-8",
        newline="\n",
    )
    chmod = await spawn("chmod +x bin/git")
    await chmod.communicate()
    assert chmod.returncode == 0

    async def spawn_stub(command):
        return await spawn(
            f"export PATH={shlex.quote(cwd + '/bin')} SHELL=/bin/sh; {command}"
        )

    local = shell_connection(spawn_stub)
    connection.create_process.side_effect = local.create_process
    sftp.stat.return_value = asyncssh.SFTPAttrs(type=FILEXFER_TYPE_DIRECTORY)

    res = await project.ssh_search("needle", "sub")
    assert res["exit_code"] == 0
    assert res["stderr"] == ""
    assert res["matches"] == [{"path": "sub/app.py", "line": 1, "text": "needle hit"}]
    calls = (tmp_path / "git_calls.log").read_text(encoding="utf-8").splitlines()
    assert len(calls) == 1
    assert ("--no-column" in calls[0]) is expect_nocol


@pytest.mark.parametrize(
    ("kwargs", "expected_fields"),
    [
        ({"paths": []}, ["paths"]),
        ({"paths": "src"}, ["paths"]),
        ({"paths": ["src", 123]}, ["paths"]),
        ({"paths": [None]}, ["paths"]),
        ({"sub_path": "src", "paths": ["tests"]}, ["sub_path", "paths"]),
    ],
)
async def test_search_multi_path_validation_rejects_bad_arguments(
    remote, kwargs, expected_fields
):
    project, connect, connection, _ = remote
    with pytest.raises(GhosthandError) as exc_info:
        await project.ssh_search("needle", **kwargs)
    assert exc_info.value.error_code == "INVALID_ARGUMENT"
    assert exc_info.value.details["fields"] == expected_fields
    connect.assert_not_awaited()
    connection.create_process.assert_not_called()


async def test_search_multi_path_fail_fast_dedup_early_stop_and_errors(
    remote, process, remote_root
):
    from asyncssh.constants import FILEXFER_TYPE_SYMLINK

    project, _, connection, sftp = remote

    # 1. Fail-fast when second target does not exist: details["path"] points to offending path, zero commands run.
    async def missing_second_stat(path: str) -> asyncssh.SFTPAttrs:
        if path.endswith("/missing.py"):
            raise asyncssh.SFTPNoSuchFile(path)
        return asyncssh.SFTPAttrs(type=FILEXFER_TYPE_DIRECTORY)

    sftp.stat.side_effect = missing_second_stat
    with pytest.raises(GhosthandError) as missing_err:
        await project.ssh_search("needle", paths=["src", "missing.py"])
    assert missing_err.value.error_code == "PATH_NOT_FOUND"
    assert missing_err.value.details["path"] == f"{remote_root}/missing.py"
    assert "paths" not in missing_err.value.details
    connection.create_process.assert_not_called()

    # 2. Fail-fast when second target is neither regular file nor directory.
    async def non_regular_stat(path: str) -> asyncssh.SFTPAttrs:
        if path.endswith("/weird"):
            return asyncssh.SFTPAttrs(type=FILEXFER_TYPE_SYMLINK)
        return asyncssh.SFTPAttrs(type=FILEXFER_TYPE_DIRECTORY)

    sftp.stat.side_effect = non_regular_stat
    with pytest.raises(GhosthandError) as bad_type_err:
        await project.ssh_search("needle", paths=["src", "weird"])
    assert bad_type_err.value.error_code == "INVALID_ARGUMENT"
    assert bad_type_err.value.details["path"] == f"{remote_root}/weird"
    connection.create_process.assert_not_called()

    # 3. Single-path call (paths=None) keeps payload 100% backward compatible (no "paths" key).
    sftp.stat.side_effect = None
    sftp.stat.return_value = asyncssh.SFTPAttrs(type=FILEXFER_TYPE_DIRECTORY)
    connection.create_process.side_effect = [process("./src/a.py\x001:needle\n")]
    single = await project.ssh_search("needle", "src")
    assert single["path"] == f"{remote_root}/src"
    assert "paths" not in single

    # 4. Duplicate canonical targets (src and ./src) deduplicate to a single command run.
    connection.create_process.reset_mock()
    connection.create_process.side_effect = [process("./src/a.py\x001:needle\n")]
    dedup_targets = await project.ssh_search("needle", paths=["src", "./src"])
    assert connection.create_process.await_count == 1
    assert dedup_targets["path"] == f"{remote_root}/src"
    assert dedup_targets["paths"] == [f"{remote_root}/src"]
    assert dedup_targets["matches"] == [{"path": "src/a.py", "line": 1, "text": "needle"}]

    # 5. max_results early stop skips later targets once len(matches) > max_results.
    connection.create_process.reset_mock()
    connection.create_process.side_effect = [
        process("./a/1.py\x001:needle\n./a/1.py\x002:needle\n./a/1.py\x003:needle\n"),
        process("./b/1.py\x001:needle\n"),
    ]
    early = await project.ssh_search("needle", paths=["a", "b", "c"], max_results=2)
    assert connection.create_process.await_count == 1
    assert early["exit_code"] == 0
    assert early["truncated"] is True
    assert early["output_truncated"] is False
    assert len(early["matches"]) == 2
    assert early["paths"] == [f"{remote_root}/a", f"{remote_root}/b", f"{remote_root}/c"]

    # 6. Overlapping match deduplication across targets + early stop on 2nd target before 3rd target.
    connection.create_process.reset_mock()
    connection.create_process.side_effect = [
        process("./a/1.py\x001:needle\n./a/1.py\x002:needle\n"),
        process("./a/1.py\x001:needle\n./b/2.py\x005:needle\n"),
        process("./c/3.py\x009:needle\n"),
    ]
    dedup_early = await project.ssh_search("needle", paths=["a", "b", "c"], max_results=2)
    assert connection.create_process.await_count == 2
    assert dedup_early["exit_code"] == 0
    assert dedup_early["truncated"] is True
    assert dedup_early["matches"] == [
        {"path": "a/1.py", "line": 1, "text": "needle"},
        {"path": "a/1.py", "line": 2, "text": "needle"},
    ]

    # 7. All-miss multi-path returns exit_code=1.
    connection.create_process.reset_mock()
    connection.create_process.side_effect = [process(exit_code=1), process(exit_code=1)]
    all_miss = await project.ssh_search("absent", paths=["a", "b"])
    assert all_miss["exit_code"] == 1
    assert all_miss["matches"] == []
    assert all_miss["truncated"] is False

    # 8. Target error (exit_code=2) propagates stderr and stops before remaining targets.
    connection.create_process.reset_mock()
    connection.create_process.side_effect = [
        process("./a/1.py\x001:needle\n", exit_code=0),
        process("", stderr="rg: bad glob\n", exit_code=2),
        process("./c/3.py\x001:needle\n", exit_code=0),
    ]
    err_res = await project.ssh_search("needle", paths=["a", "b", "c"])
    assert connection.create_process.await_count == 2
    assert err_res["exit_code"] == 2
    assert err_res["stderr"] == "rg: bad glob\n"
    assert err_res["matches"] == [{"path": "a/1.py", "line": 1, "text": "needle"}]

    # 9. Missing search backend (exit code 69) on any target raises SEARCH_BACKEND_MISSING.
    connection.create_process.reset_mock()
    connection.create_process.side_effect = [
        process(exit_code=1),
        process(exit_code=69),
    ]
    with pytest.raises(GhosthandError) as missing_backend:
        await project.ssh_search("needle", paths=["a", "b"])
    assert missing_backend.value.error_code == "SEARCH_BACKEND_MISSING"

    # 10. Outside-root second path fails upfront with details["path"] pointing to the offending path.
    connection.create_process.reset_mock()
    with pytest.raises(GhosthandError) as outside_err:
        await project.ssh_search("needle", paths=["src", "../outside"])
    assert outside_err.value.error_code == "PATH_OUTSIDE_ROOT"
    assert outside_err.value.details["path"] == "../outside"
    connection.create_process.assert_not_called()

    # 11. Timeout on a later target propagates TIMEOUT, keeps earlier matches, and stops remaining targets.
    timed_out_proc = process()

    async def hang_stdout(_size):
        await asyncio.Event().wait()

    timed_out_proc.stdout.read.side_effect = hang_stdout
    cancel_proc = process(exit_code=0)
    connection.create_process.reset_mock()
    connection.create_process.side_effect = [
        process("./a/1.py\x001:needle\n", exit_code=0),
        timed_out_proc,
        cancel_proc,
        process("./c/3.py\x001:needle\n", exit_code=0),
    ]
    real_wait_for = asyncio.wait_for
    wait_calls = 0

    async def fast_timeout(coro, timeout):
        nonlocal wait_calls
        wait_calls += 1
        if wait_calls == 2 and timeout == 30:
            return await real_wait_for(coro, 0.05)
        return await real_wait_for(coro, timeout)

    with pytest.MonkeyPatch.context() as mp:
        mp.setattr(asyncio, "wait_for", fast_timeout)
        timeout_res = await project.ssh_search("needle", paths=["a", "b", "c"])
    assert connection.create_process.await_count == 3  # target a, target b, cancel_group for b
    assert timeout_res["timed_out"] is True
    assert timeout_res["error_code"] == "TIMEOUT"
    assert timeout_res["exit_code"] is None
    assert timeout_res["process_state"] == "terminated"
    assert timeout_res["path"] == f"{remote_root}/b"
    assert timeout_res["matches"] == [{"path": "a/1.py", "line": 1, "text": "needle"}]

    # 12. Equivalent relative + absolute target deduplicates to one run and canonical match dedup avoids false truncation.
    connection.create_process.reset_mock()
    connection.create_process.side_effect = [
        process("./src/app.py\x001:needle\n", exit_code=0),
    ]
    equiv_res = await project.ssh_search(
        "needle", paths=["src", f"{remote_root}/src"], max_results=1
    )
    assert connection.create_process.await_count == 1
    assert equiv_res["paths"] == [f"{remote_root}/src"]
    assert equiv_res["matches"] == [{"path": "src/app.py", "line": 1, "text": "needle"}]
    assert equiv_res["truncated"] is False

    # Overlapping relative dir + absolute file inside it deduplicate by canonical absolute path.
    async def stat_dir_then_file(path_str: str):
        if path_str.endswith("/app.py"):
            return asyncssh.SFTPAttrs(type=FILEXFER_TYPE_REGULAR)
        return asyncssh.SFTPAttrs(type=FILEXFER_TYPE_DIRECTORY)

    sftp.stat.side_effect = stat_dir_then_file
    connection.create_process.reset_mock()
    connection.create_process.side_effect = [
        process("./src/app.py\x001:needle\n", exit_code=0),
        process("./app.py\x001:needle\n", exit_code=0),
    ]
    overlap_abs = await project.ssh_search(
        "needle", paths=["src", f"{remote_root}/src/app.py"], max_results=1
    )
    assert overlap_abs["matches"] == [{"path": "src/app.py", "line": 1, "text": "needle"}]
    assert overlap_abs["truncated"] is False
    sftp.stat.side_effect = None
    sftp.stat.return_value = asyncssh.SFTPAttrs(type=FILEXFER_TYPE_DIRECTORY)

    # 13. Second target returning exit 69 reports the failing second target in error details["path"].
    connection.create_process.reset_mock()
    connection.create_process.side_effect = [
        process(exit_code=1),
        process(exit_code=69),
    ]
    with pytest.raises(GhosthandError) as exc_info:
        await project.ssh_search("needle", paths=["a", "b"])
    assert exc_info.value.error_code == "SEARCH_BACKEND_MISSING"
    assert exc_info.value.details["path"] == f"{remote_root}/b"

    # 14. Multi-target stderr enforces project.settings.output_limit and sets stderr_truncated=True.
    project.settings = Settings(
        "example.com", "developer", remote_root, "unused", output_limit=100
    )
    connection.create_process.reset_mock()
    connection.create_process.side_effect = [
        process(stderr="e" * 90, exit_code=1),
        process(stderr="f" * 90, exit_code=1),
    ]
    stderr_res = await project.ssh_search("needle", paths=["a", "b"])
    assert stderr_res["stderr_truncated"] is True
    assert len(stderr_res["stderr"]) <= 100


@pytest.mark.parametrize("backend", ["rg", "git"])
async def test_search_multi_path_mixed_dir_file_and_absolute_linux_shell(
    remote, linux_shell, tmp_path, backend
):
    from pathlib import Path

    spawn, cwd = linux_shell
    if backend == "rg":
        check = await spawn("command -v rg")
        await check.communicate()
        if check.returncode:
            pytest.skip("ripgrep backend verification requires Linux rg")

    (tmp_path / "bin").mkdir()
    setup = await spawn(
        f"for tool in sh setsid awk printf {backend}; do "
        'ln -s "$(command -v "$tool")" "bin/$tool" || exit 1; done'
    )
    _, stderr = await setup.communicate()
    assert setup.returncode == 0, stderr

    proj_dir = tmp_path / "proj"
    ext_dir = tmp_path / "ext_logs"
    (proj_dir / "src").mkdir(parents=True)
    ext_dir.mkdir()
    (proj_dir / "src" / "app.py").write_text("multi_needle in app\n", encoding="utf-8")
    (proj_dir / "face_rec.py").write_text("multi_needle in face\n", encoding="utf-8")
    (proj_dir / "other.py").write_text("multi_needle in other\n", encoding="utf-8")
    (ext_dir / "service.log").write_text("multi_needle in log\n", encoding="utf-8")

    proj_posix = PurePosixPath(f"{cwd}/proj")
    ext_posix = PurePosixPath(f"{cwd}/ext_logs")

    project, _, connection, sftp = remote
    project.settings = Settings(
        "local",
        "test",
        proj_posix,
        "unused",
        readonly_roots=(ext_posix,),
    )

    async def spawn_backend(command):
        return await spawn(
            f"export PATH={shlex.quote(cwd + '/bin')} SHELL=/bin/sh; {command}"
        )

    local = shell_connection(spawn_backend)
    connection.create_process.side_effect = local.create_process

    async def real_stat(path: str) -> asyncssh.SFTPAttrs:
        rel = PurePosixPath(path).relative_to(PurePosixPath(cwd))
        host_path = tmp_path / Path(*rel.parts)
        if not host_path.exists():
            raise asyncssh.SFTPNoSuchFile(path)
        kind = FILEXFER_TYPE_DIRECTORY if host_path.is_dir() else FILEXFER_TYPE_REGULAR
        return asyncssh.SFTPAttrs(type=kind)

    sftp.realpath.side_effect = lambda p: p
    sftp.stat.side_effect = real_stat

    # Mixed relative directory + relative single file + absolute readonly file.
    mixed = await project.ssh_search(
        "multi_needle",
        paths=["src", "face_rec.py", f"{ext_posix}/service.log"],
    )
    assert mixed["exit_code"] == 0
    assert mixed["path"] == f"{proj_posix}/src"
    assert mixed["paths"] == [
        f"{proj_posix}/src",
        f"{proj_posix}/face_rec.py",
        f"{ext_posix}/service.log",
    ]
    assert mixed["matches"] == [
        {"path": "src/app.py", "line": 1, "text": "multi_needle in app"},
        {"path": "face_rec.py", "line": 1, "text": "multi_needle in face"},
        {
            "path": f"{ext_posix}/service.log",
            "line": 1,
            "text": "multi_needle in log",
        },
    ]

    # Overlapping targets (src + src/app.py) deduplicate matches cleanly.
    overlap = await project.ssh_search("multi_needle", paths=["src", "src/app.py"])
    assert overlap["exit_code"] == 0
    assert overlap["matches"] == [
        {"path": "src/app.py", "line": 1, "text": "multi_needle in app"}
    ]


async def test_cancel_group_non_posix_shell_compat_and_hardening(
    remote, process, caplog, monkeypatch
):
    import logging
    from unittest.mock import Mock

    from ghosthand import remote_exec

    # 1. _CANCEL_GROUP contains zero '!' characters (safe against csh/tcsh history expansion)
    # and shield timeout is elevated to 8 seconds.
    assert "!" not in remote_exec._CANCEL_GROUP
    assert remote_exec._CANCEL_GROUP_TIMEOUT == 8.0

    # 2. cancel_group invokes explicit /bin/sh -c with clean_path exported inside the script
    # (never top-level `PATH=... cmd` which fails under csh/tcsh).
    project, _, connection, _ = remote
    connection.clean_path = "/usr/local/bin:/usr/bin:/bin"

    def hanging_process():
        p = process()
        events: list[str] = []
        p.terminate = Mock(side_effect=lambda: events.append("terminate"))
        p.close = Mock(side_effect=lambda: events.append("close"))
        p.events = events

        async def block(_size):
            await asyncio.Event().wait()

        p.stdout.read.side_effect = block
        return p

    running = hanging_process()
    control = process(exit_code=0)
    connection.create_process.side_effect = [running, control]
    result = await project.ssh_exec("sleep 10", timeout=1)
    assert result["timed_out"] is True
    assert result["process_state"] == "terminated"
    # process.terminate() is called BEFORE process.close() on timeout.
    assert running.events == ["terminate", "close"]

    launch_tokens = shlex.split(connection.create_process.call_args_list[0].args[0])
    assert launch_tokens[:2] == ["/bin/sh", "-c"]
    assert "!" not in launch_tokens[2]

    cancel_cmd = connection.create_process.call_args_list[1].args[0]
    cancel_tokens = shlex.split(cancel_cmd)
    assert cancel_tokens[:2] == ["/bin/sh", "-c"]
    assert cancel_tokens[2].startswith("PATH=/usr/local/bin:/usr/bin:/bin; export PATH; ")
    assert "!" not in cancel_cmd
    assert cancel_tokens[-2:] == ["sh", "123"]

    # 3. Normal exit must NOT call process.terminate().
    normal = process("ok\n", "", 0)
    normal.terminate = Mock()
    connection.create_process.side_effect = [normal]
    ok_res = await project.ssh_exec("echo ok", timeout=5)
    assert ok_res["exit_code"] == 0
    normal.terminate.assert_not_called()

    # 4. cancel_group exception logs warning with exception type only (never leaks message/secrets).
    running_err = hanging_process()
    connection.create_process.side_effect = [
        running_err,
        OSError("super-secret-token-should-not-log"),
    ]
    caplog.clear()
    with caplog.at_level(logging.WARNING, logger="ghosthand"):
        err_res = await project.ssh_exec("sleep 10", timeout=1)
    assert err_res["timed_out"] is True
    assert err_res["process_state"] == "unknown"
    assert running_err.events == ["terminate", "close"]
    assert "OSError" in caplog.text
    assert "super-secret-token-should-not-log" not in caplog.text

    # 5. Shield timeout inside cancel_group logs warning and returns cleanly.
    monkeypatch.setattr(remote_exec, "_CANCEL_GROUP_TIMEOUT", 0.05)
    running_hang = hanging_process()
    stuck_control = process()

    async def hang_forever():
        await asyncio.Event().wait()

    stuck_control.wait_closed.side_effect = hang_forever
    connection.create_process.side_effect = [running_hang, stuck_control]
    caplog.clear()
    with caplog.at_level(logging.WARNING, logger="ghosthand"):
        hang_res = await project.ssh_exec("sleep 10", timeout=1)
    assert hang_res["timed_out"] is True
    assert hang_res["process_state"] == "unknown"
    assert "Timed out waiting to cancel remote process group" in caplog.text
    assert running_hang.events == ["terminate", "close"]

    # 6. Task cancellation also invokes terminate() before close().
    monkeypatch.setattr(remote_exec, "_CANCEL_GROUP_TIMEOUT", 8.0)
    running_cancel = hanging_process()
    entered = asyncio.Event()

    async def wait_entered(_size):
        entered.set()
        await asyncio.Event().wait()

    running_cancel.stdout.read.side_effect = wait_entered
    cancel_ctrl = process(exit_code=0)
    connection.create_process.side_effect = [running_cancel, cancel_ctrl]
    task = asyncio.create_task(project.ssh_exec("sleep 30", timeout=30))
    await asyncio.wait_for(entered.wait(), 2)
    task.cancel()
    with pytest.raises(asyncio.CancelledError):
        await task
    assert running_cancel.events == ["terminate", "close"]


# ---------------------------------------------------------------------------
# P0: 3-tier process-group launch fallback, WSL clean_path isolation,
# /proc/self/stat safety guard, and /proc + integer-sleep timeout cleanup
# ---------------------------------------------------------------------------


async def test_exec_prelude_and_cancel_group_csh_safe_and_wsl_clean_path_scoping(
    remote, process
):
    from ghosthand import remote_exec

    assert "!" not in remote_exec._CANCEL_GROUP
    assert "\n" not in remote_exec._CANCEL_GROUP
    assert "!" not in remote_exec._EXEC_PYTHON_LAUNCHER
    assert "\n" not in remote_exec._EXEC_PYTHON_LAUNCHER
    assert "!" not in remote_exec._EXEC_PROC_PGID_CHECK
    assert "\n" not in remote_exec._EXEC_PROC_PGID_CHECK

    project, _, connection, _ = remote
    connection.clean_path = "/usr/local/bin:/usr/bin:/bin"
    connection.create_process.side_effect = None
    connection.create_process.return_value = process("ok\n", "", 0)

    await project.ssh_exec("echo ok")
    launch_cmd = connection.create_process.call_args.args[0]
    tokens = shlex.split(launch_cmd)
    assert tokens[:2] == ["/bin/sh", "-c"]
    prelude = tokens[2]
    assert "!" not in prelude
    assert "\n" not in prelude
    # WSL clean_path must only scope setsid/python3 lookup inside $(...) and never export PATH for user commands.
    assert "$(PATH=/usr/local/bin:/usr/bin:/bin; command -v setsid 2>/dev/null)" in prelude
    assert "$(PATH=/usr/local/bin:/usr/bin:/bin; command -v python3 2>/dev/null)" in prelude
    assert "export PATH=" not in prelude
    wrapper = shlex.split(prelude)[-3]
    assert "/proc/self/stat" in wrapper
    assert 'printf "%s\\n" "$$" >&2;' in wrapper


async def test_exec_three_tier_launcher_and_proc_guard_linux_shell(
    linux_shell, tmp_path
):
    spawn, cwd = linux_shell
    check_py = await spawn("command -v python3 >/dev/null 2>&1")
    await check_py.communicate()
    has_python3 = check_py.returncode == 0
    check_bb = await spawn("command -v busybox >/dev/null 2>&1")
    await check_bb.communicate()
    has_busybox = check_bb.returncode == 0

    project = SSHProject(Settings("local", "test", PurePosixPath(cwd), "unused"))

    def scoped_conn(bin_posix: str, *, clean_path: str | None = None):
        async def spawn_scoped(command: str):
            return await spawn(
                f"export PATH={shlex.quote(bin_posix)} SHELL=/bin/sh; {command}"
            )

        raw_conn = SimpleNamespace(
            create_process=shell_connection(spawn_scoped).create_process
        )
        if clean_path is not None:
            raw_conn.clean_path = clean_path
        return cast(asyncssh.SSHClientConnection, raw_conn)

    # Helper: create a Tier-3 setsid stub that rejects --wait (like BusyBox setsid)
    # and delegates plain invocations to real BusyBox setsid (or python3 os.setsid()).
    def write_plain_setsid_stub(dest) -> None:
        if has_busybox:
            dest.write_text(
                "#!/bin/sh\n"
                'case "${1:-}" in --wait) exit 1 ;; esac\n'
                'exec /usr/bin/busybox setsid "$@"\n',
                encoding="utf-8",
                newline="\n",
            )
        else:
            dest.write_text(
                "#!/bin/sh\n"
                'case "${1:-}" in --wait) exit 1 ;; esac\n'
                'exec /usr/bin/python3 -I -c "import os,sys; os.setsid(); os.execvp(sys.argv[1], sys.argv[1:])" "$@"\n',
                encoding="utf-8",
                newline="\n",
            )

    pgid_probe_cmd = (
        'IFS= read -r st </proc/self/stat; st=${st##*) }; set -- $st; '
        'printf "pid=%s pgrp=%s sid=%s\\n" "$$" "$3" "$4"; exit 7'
    )

    # 1. Tier 1: util-linux setsid --wait
    res1 = await run_command(
        project, shell_connection(spawn), pgid_probe_cmd, PurePosixPath(cwd), timeout=10
    )
    assert res1["exit_code"] == 7
    parts1 = dict(item.split("=") for item in res1["stdout"].strip().split())
    assert parts1["pid"] == parts1["pgrp"] == parts1["sid"]

    # 2. Tier 2: no setsid --wait (plain setsid rejecting --wait), python3 available
    if has_python3:
        bin2 = tmp_path / "bin_tier2"
        bin2.mkdir()
        write_plain_setsid_stub(bin2 / "setsid")
        # Plant a shadowing subprocess.py in cwd to verify `python3 -I` ignores cwd.
        (tmp_path / "subprocess.py").write_text(
            'raise RuntimeError("cwd hijack")\n', encoding="utf-8"
        )
        setup2 = await spawn(
            f"chmod +x {shlex.quote(cwd + '/bin_tier2/setsid')} && "
            f'ln -s "$(command -v python3)" {shlex.quote(cwd + "/bin_tier2/python3")} && '
            f'ln -s "$(command -v sleep)" {shlex.quote(cwd + "/bin_tier2/sleep")}'
        )
        await setup2.communicate()
        assert setup2.returncode == 0
        try:
            res2 = await run_command(
                project,
                scoped_conn(f"{cwd}/bin_tier2"),
                pgid_probe_cmd,
                PurePosixPath(cwd),
                timeout=10,
            )
            assert res2["exit_code"] == 7
            parts2 = dict(item.split("=") for item in res2["stdout"].strip().split())
            assert parts2["pid"] == parts2["pgrp"] == parts2["sid"]

            # Verify Tier 2 timeout cancellation kills child process group too.
            marker2 = tmp_path / "tier2_child.log"
            t2_cmd = (
                "(trap '' TERM; while [ ! -e stop_t2 ]; do echo c >> tier2_child.log; sleep 0.05; done) & "
                "while [ ! -e stop_t2 ]; do sleep 0.05; done"
            )
            try:
                t2_res = await run_command(
                    project,
                    scoped_conn(f"{cwd}/bin_tier2"),
                    t2_cmd,
                    PurePosixPath(cwd),
                    timeout=2,
                )
                assert t2_res["timed_out"] is True
                assert t2_res["process_state"] == "terminated"
                snap = marker2.read_bytes()
                assert snap
                await asyncio.sleep(0.3)
                assert marker2.read_bytes() == snap
            finally:
                (tmp_path / "stop_t2").touch()
        finally:
            (tmp_path / "subprocess.py").unlink(missing_ok=True)

    # 3. Tier 3: no setsid --wait and no python3, only plain BusyBox-style setsid
    if has_busybox or has_python3:
        bin3 = tmp_path / "bin_tier3"
        bin3.mkdir()
        write_plain_setsid_stub(bin3 / "setsid")
        setup3 = await spawn(
            f"chmod +x {shlex.quote(cwd + '/bin_tier3/setsid')} && "
            f'ln -s "$(command -v sleep)" {shlex.quote(cwd + "/bin_tier3/sleep")}'
        )
        await setup3.communicate()
        assert setup3.returncode == 0
        res3 = await run_command(
            project,
            scoped_conn(f"{cwd}/bin_tier3"),
            pgid_probe_cmd,
            PurePosixPath(cwd),
            timeout=10,
        )
        assert res3["exit_code"] == 7
        parts3 = dict(item.split("=") for item in res3["stdout"].strip().split())
        assert parts3["pid"] == parts3["pgrp"] == parts3["sid"]

        # Tier 3 timeout cancellation kills child process group (with NO ps in PATH!).
        marker3 = tmp_path / "tier3_child.log"
        t3_cmd = (
            "(trap '' TERM; while [ ! -e stop_t3 ]; do echo c >> tier3_child.log; sleep 0.05; done) & "
            "while [ ! -e stop_t3 ]; do sleep 0.05; done"
        )
        try:
            t3_res = await run_command(
                project,
                scoped_conn(f"{cwd}/bin_tier3"),
                t3_cmd,
                PurePosixPath(cwd),
                timeout=2,
            )
            assert t3_res["timed_out"] is True
            assert t3_res["process_state"] == "terminated"
            snap3 = marker3.read_bytes()
            assert snap3
            await asyncio.sleep(0.3)
            assert marker3.read_bytes() == snap3
        finally:
            (tmp_path / "stop_t3").touch()

    # 4. All 3 tiers missing -> EXEC_START_FAILED
    bin_empty = tmp_path / "bin_empty"
    bin_empty.mkdir()
    with pytest.raises(GhosthandError) as no_tier_err:
        await run_command(
            project,
            scoped_conn(f"{cwd}/bin_empty"),
            "echo never",
            PurePosixPath(cwd),
            timeout=10,
        )
    assert no_tier_err.value.error_code == "EXEC_START_FAILED"

    # 5. Broken setsid that fails to isolate PGID/SID -> /proc/self/stat guard exits 125 -> EXEC_START_FAILED
    bin_broken = tmp_path / "bin_broken"
    bin_broken.mkdir()
    (bin_broken / "setsid").write_text(
        "#!/bin/sh\n"
        'case "${1:-}" in --wait) exit 1 ;; esac\n'
        'exec "$@"\n',
        encoding="utf-8",
        newline="\n",
    )
    chmod_b = await spawn(f"chmod +x {shlex.quote(cwd + '/bin_broken/setsid')}")
    await chmod_b.communicate()
    assert chmod_b.returncode == 0
    with pytest.raises(GhosthandError) as broken_err:
        await run_command(
            project,
            scoped_conn(f"{cwd}/bin_broken"),
            "echo never",
            PurePosixPath(cwd),
            timeout=10,
        )
    assert broken_err.value.error_code == "EXEC_START_FAILED"

    # 6. WSL clean_path isolates setsid/python3 lookup without polluting user command PATH.
    if has_python3:
        user_bin = tmp_path / "user_bin"
        clean_bin = tmp_path / "clean_bin"
        user_bin.mkdir()
        clean_bin.mkdir()
        # Plant a decoy failing python3 in user_bin (like WindowsApps python3.exe stub).
        (user_bin / "python3").write_text(
            "#!/bin/sh\necho decoy >&2\nexit 99\n", encoding="utf-8", newline="\n"
        )
        setup_cp = await spawn(
            f"chmod +x {shlex.quote(cwd + '/user_bin/python3')} && "
            f'ln -s "$(command -v python3)" {shlex.quote(cwd + "/clean_bin/python3")}'
        )
        await setup_cp.communicate()
        assert setup_cp.returncode == 0
        cp_res = await run_command(
            project,
            scoped_conn(f"{cwd}/user_bin", clean_path=f"{cwd}/clean_bin"),
            'printf "%s" "$PATH"',
            PurePosixPath(cwd),
            timeout=10,
        )
        assert cp_res["exit_code"] == 0
        assert cp_res["stdout"] == f"{cwd}/user_bin"


async def test_cancel_group_proc_scan_and_integer_sleep_fallback_linux_shell(
    linux_shell, tmp_path
):
    """Timeout cancellation works via /proc scan and integer `sleep 1` when `ps` is absent and `sleep` rejects decimals."""
    spawn, cwd = linux_shell
    bin_dir = tmp_path / "bin_minimal_cancel"
    bin_dir.mkdir()
    # Stub `sleep` that rejects non-integer arguments (simulating minimal BusyBox sleep without float support).
    (bin_dir / "sleep").write_text(
        "#!/bin/sh\n"
        'case "${1:-}" in *[!0-9]*|"") exit 1 ;; esac\n'
        'exec /bin/sleep "$1"\n',
        encoding="utf-8",
        newline="\n",
    )
    setup = await spawn(
        f"chmod +x {shlex.quote(cwd + '/bin_minimal_cancel/sleep')} && "
        f'ln -s "$(command -v setsid)" {shlex.quote(cwd + "/bin_minimal_cancel/setsid")}'
    )
    await setup.communicate()
    assert setup.returncode == 0

    async def spawn_minimal(command: str):
        return await spawn(
            f"export PATH={shlex.quote(cwd + '/bin_minimal_cancel')} SHELL=/bin/sh; {command}"
        )

    project = SSHProject(Settings("local", "test", PurePosixPath(cwd), "unused"))
    marker = tmp_path / "int_sleep_child.log"
    cmd = (
        "(trap '' TERM; while [ ! -e stop_int ]; do echo tick >> int_sleep_child.log; /bin/sleep 0.05; done) & "
        "while [ ! -e stop_int ]; do /bin/sleep 0.05; done"
    )
    try:
        res = await run_command(
            project,
            shell_connection(spawn_minimal),
            cmd,
            PurePosixPath(cwd),
            timeout=1,
        )
        assert res["timed_out"] is True
        assert res["process_state"] == "terminated"
        snap = marker.read_bytes()
        assert snap
        await asyncio.sleep(0.3)
        assert marker.read_bytes() == snap
    finally:
        (tmp_path / "stop_int").touch()


# ---------------------------------------------------------------------------
# P1: 3rd-tier `grep` search fallback
# ---------------------------------------------------------------------------


async def test_search_grep_fallback_command_shape_and_exit_codes(remote, process):
    from ghosthand import remote_exec

    assert "!" not in remote_exec._GREP_CAPABILITY_PROBE
    assert "\n" not in remote_exec._GREP_CAPABILITY_PROBE
    assert "xargs" not in remote_exec._GREP_CAPABILITY_PROBE
    assert "!" not in remote_exec._SEARCH_AWK_GREP_WINDOW
    assert "\n" not in remote_exec._SEARCH_AWK_GREP_WINDOW
    assert "xargs" not in remote_exec._SEARCH_AWK_GREP_WINDOW
    for is_file in (False, True):
        for effective_hidden in (False, True):
            branch = remote_exec._build_grep_search_branch(
                "./a:b.txt" if is_file else ".",
                is_file=is_file,
                effective_hidden=effective_hidden,
                exclude_dotgit=effective_hidden,
                grep_mode="-F",
                grep_icase="",
                needle="needle",
                regex=False,
                ignore_case=False,
                frame_sep="__GHSEP_test__",
            )
            assert "\n" not in branch
            assert "xargs" not in branch
            if is_file:
                assert "!" not in branch

    project, _, connection, _ = remote
    # Without globs: grep fallback branch is emitted, no xargs.
    connection.create_process.side_effect = [process(exit_code=1)]
    await project.ssh_search("needle")
    cmd = shlex.split(connection.create_process.call_args.args[0])[-1]
    assert "elif command -v grep >/dev/null 2>&1; then " in cmd
    assert "xargs" not in cmd
    assert "\n" not in cmd

    # With globs: grep branch exits _SEARCH_GREP_GLOBS_UNSUPPORTED (70), no xargs.
    connection.create_process.side_effect = [process(exit_code=70)]
    with pytest.raises(GhosthandError) as glob_err:
        await project.ssh_search("needle", globs=["*.py"])
    assert glob_err.value.error_code == "SEARCH_BACKEND_MISSING"
    assert "globs" in str(glob_err.value)
    cmd_glob = shlex.split(connection.create_process.call_args.args[0])[-1]
    assert "elif command -v grep >/dev/null 2>&1; then exit 70;" in cmd_glob
    assert "xargs" not in cmd_glob

    # Multi-path also surfaces exit 70 as SEARCH_BACKEND_MISSING.
    connection.create_process.side_effect = [process(exit_code=1), process(exit_code=70)]
    with pytest.raises(GhosthandError) as mp_glob_err:
        await project.ssh_search("needle", paths=["a", "b"], globs=["*.py"])
    assert mp_glob_err.value.error_code == "SEARCH_BACKEND_MISSING"
    assert "globs" in str(mp_glob_err.value)

    # Exit 69 mentions ripgrep (rg), Git, or grep.
    connection.create_process.side_effect = [process(exit_code=69)]
    with pytest.raises(GhosthandError) as all_missing:
        await project.ssh_search("needle")
    assert all_missing.value.error_code == "SEARCH_BACKEND_MISSING"
    assert "grep" in str(all_missing.value)


@pytest.mark.parametrize("grep_flavor", ["gnu", "busybox_fake_I_no_Z"])
async def test_search_grep_fallback_linux_shell(
    remote, linux_shell, tmp_path, grep_flavor
):
    spawn, cwd = linux_shell
    project, _, connection, sftp = remote

    # Create fixtures on the native Linux filesystem (mktemp -d) so filenames containing ':'
    # work even when running tests on Windows via WSL.
    mk = await spawn("mktemp -d")
    mk_out, mk_err = await mk.communicate()
    assert mk.returncode == 0, mk_err
    linux_root = mk_out.decode("utf-8").strip()
    proj_posix = f"{linux_root}/proj"
    ext_posix = f"{linux_root}/ext"
    project.settings = Settings(
        "local",
        "test",
        PurePosixPath(proj_posix),
        "unused",
        readonly_roots=(PurePosixPath(ext_posix),),
    )

    bin_dir = tmp_path / f"bin_{grep_flavor}"
    bin_dir.mkdir()
    base_tools = ["sh", "setsid", "awk", "find", "head", "tr", "wc", "dd"]
    setup = await spawn(
        f"for tool in {' '.join(base_tools)}; do "
        f'ln -s "$(command -v "$tool")" {shlex.quote(cwd + f"/bin_{grep_flavor}")}/"$tool" || exit 1; done'
    )
    _, setup_err = await setup.communicate()
    assert setup.returncode == 0, setup_err

    if grep_flavor == "gnu":
        ln_grep = await spawn(
            f'ln -s "$(command -v grep)" {shlex.quote(cwd + f"/bin_{grep_flavor}/grep")}'
        )
        await ln_grep.communicate()
        assert ln_grep.returncode == 0
    else:
        # Simulate BusyBox 1.30.1 grep: rejects -Z, silently accepts -I as a no-op and still matches text before NUL.
        (bin_dir / "grep").write_text(
            "#!/bin/sh\n"
            'for a in "$@"; do\n'
            '  case "$a" in\n'
            "    -Z) echo 'grep: invalid option -- Z' >&2; exit 1 ;;\n"
            "  esac\n"
            "done\n"
            'exec /usr/bin/python3 -I -c "'
            "import re,sys\n"
            "argv=sys.argv[1:]\n"
            "num=False; fixed=False; icase=False; pat=None; files=[]; i=0\n"
            "while i < len(argv):\n"
            "  a=argv[i]\n"
            "  if a=='--': files.extend(argv[i+1:]); break\n"
            "  elif a=='-I': pass\n"
            "  elif a=='-n': num=True\n"
            "  elif a=='-F': fixed=True\n"
            "  elif a=='-E': fixed=False\n"
            "  elif a=='-i': icase=True\n"
            "  elif a=='-e': i+=1; pat=argv[i]\n"
            "  elif a.startswith('-'): sys.exit(2)\n"
            "  else: files.append(a)\n"
            "  i+=1\n"
            "flags=re.IGNORECASE if icase else 0\n"
            "if not fixed:\n"
            "  try: rx=re.compile(pat, flags)\n"
            "  except re.error as e: sys.stderr.write(str(e)+'\\n'); sys.exit(2)\n"
            "else:\n"
            "  rx=None\n"
            "def match(line):\n"
            "  cstr=line.split('\\x00',1)[0]\n"
            "  if fixed: return (pat.lower() in cstr.lower()) if icase else (pat in cstr)\n"
            "  return rx.search(cstr) is not None\n"
            "matched=False\n"
            "streams=[sys.stdin.buffer] if not files else [open(f,'rb') for f in files]\n"
            "for st in streams:\n"
            "  for ln, raw in enumerate(st.read().splitlines(), 1):\n"
            "    text=raw.decode('utf-8','replace')\n"
            "    if match(text):\n"
            "      matched=True\n"
            "      sys.stdout.write((f'{ln}:{text}\\n') if num else f'{text}\\n')\n"
            "sys.exit(0 if matched else 1)\n"
            '" "$@"\n',
            encoding="utf-8",
            newline="\n",
        )
        chmod_g = await spawn(
            f"chmod +x {shlex.quote(cwd + f'/bin_{grep_flavor}/grep')}"
        )
        await chmod_g.communicate()
        assert chmod_g.returncode == 0

    async def spawn_grep_only(command: str):
        return await spawn(
            f"export PATH={shlex.quote(cwd + f'/bin_{grep_flavor}')} SHELL=/bin/sh; {command}"
        )

    connection.create_process.side_effect = shell_connection(spawn_grep_only).create_process

    dir_paths = {proj_posix, f"{proj_posix}/sub", f"{proj_posix}/.git", ext_posix}
    file_paths = {
        f"{proj_posix}/visible.txt",
        f"{proj_posix}/a:b.txt",
        f"{proj_posix}/sub/nested.py",
        f"{proj_posix}/.hidden",
        f"{proj_posix}/.git/config",
        f"{proj_posix}/bin.dat",
        f"{proj_posix}/long.txt",
        f"{ext_posix}/service.log",
    }

    async def real_stat(path_str: str) -> asyncssh.SFTPAttrs:
        if path_str in dir_paths:
            return asyncssh.SFTPAttrs(type=FILEXFER_TYPE_DIRECTORY)
        if path_str in file_paths:
            return asyncssh.SFTPAttrs(type=FILEXFER_TYPE_REGULAR)
        raise asyncssh.SFTPNoSuchFile(path_str)

    sftp.realpath.side_effect = lambda p: p
    sftp.stat.side_effect = real_stat

    try:
        # Populate fixture files on native Linux filesystem (including colon filename and binary match-before-NUL).
        long_line = ("x" * 350) + "LONG_NEEDLE" + ("y" * 350)
        seed = await spawn(
            f"mkdir -p {shlex.quote(proj_posix + '/sub')} {shlex.quote(proj_posix + '/.git')} {shlex.quote(ext_posix)} && "
            f"printf 'alpha Needle.*beta\\n' > {shlex.quote(proj_posix + '/visible.txt')} && "
            f"printf 'left:needle.*:right\\n' > {shlex.quote(proj_posix + '/a:b.txt')} && "
            f"printf \"val = 'needle.*'\\n\" > {shlex.quote(proj_posix + '/sub/nested.py')} && "
            f"printf 'secret needle.*\\n' > {shlex.quote(proj_posix + '/.hidden')} && "
            f"printf 'git needle.*\\n' > {shlex.quote(proj_posix + '/.git/config')} && "
            f"printf 'needle.*\\000binary payload\\n' > {shlex.quote(proj_posix + '/bin.dat')} && "
            f"printf '%s\\n' {shlex.quote(long_line)} > {shlex.quote(proj_posix + '/long.txt')} && "
            f"printf 'ext:needle.*:ok\\n' > {shlex.quote(ext_posix + '/service.log')}"
        )
        _, seed_err = await seed.communicate()
        assert seed.returncode == 0, seed_err

        # 1. Default literal directory search: excludes hidden, .git, binary; handles colon filename accurately.
        res = await project.ssh_search("needle.*")
        assert res["exit_code"] == 0
        assert sorted(res["matches"], key=lambda m: m["path"]) == [
            {"path": "a:b.txt", "line": 1, "text": "left:needle.*:right"},
            {"path": "sub/nested.py", "line": 1, "text": "val = 'needle.*'"},
        ]

        # 2. ignore_case=True matches `Needle.*` in visible.txt too.
        icase_res = await project.ssh_search("needle.*", ignore_case=True)
        assert icase_res["exit_code"] == 0
        assert {m["path"] for m in icase_res["matches"]} == {
            "visible.txt",
            "a:b.txt",
            "sub/nested.py",
        }

        # 3. include_hidden=True includes .hidden while still excluding .git and binary.
        hid_res = await project.ssh_search("needle.*", include_hidden=True)
        assert hid_res["exit_code"] == 0
        assert {m["path"] for m in hid_res["matches"]} == {
            "a:b.txt",
            "sub/nested.py",
            ".hidden",
        }

        # 4. Explicitly targeting .git searches inside .git.
        git_dir_res = await project.ssh_search("needle.*", ".git")
        assert git_dir_res["exit_code"] == 0
        assert git_dir_res["matches"] == [
            {"path": ".git/config", "line": 1, "text": "git needle.*"}
        ]

        # 5. Relative subdirectory search.
        sub_res = await project.ssh_search("needle.*", "sub")
        assert sub_res["exit_code"] == 0
        assert sub_res["matches"] == [
            {"path": "sub/nested.py", "line": 1, "text": "val = 'needle.*'"}
        ]

        # 6. Single-file search: colon filename matches, binary file skipped (exit 1).
        colon_file = await project.ssh_search("needle.*", "a:b.txt")
        assert colon_file["exit_code"] == 0
        assert colon_file["matches"] == [
            {"path": "a:b.txt", "line": 1, "text": "left:needle.*:right"}
        ]
        bin_file = await project.ssh_search("needle.*", "bin.dat")
        assert bin_file["exit_code"] == 1
        assert bin_file["matches"] == []

        # 7. Regex search + invalid regex error (exit 2) + no match (exit 1).
        rx_res = await project.ssh_search(r"val = 'needle\.\*'", "sub", regex=True)
        assert rx_res["exit_code"] == 0
        assert len(rx_res["matches"]) == 1

        nomatch = await project.ssh_search("definitely_absent_token_xyz")
        assert nomatch["exit_code"] == 1
        assert nomatch["matches"] == []

        bad_rx = await project.ssh_search("[unclosed", regex=True)
        assert bad_rx["exit_code"] == 2
        assert bad_rx["stderr"]

        # 8. Long line truncated around match via _SEARCH_AWK_WINDOW.
        long_res = await project.ssh_search("LONG_NEEDLE", "long.txt")
        assert long_res["exit_code"] == 0
        assert "LONG_NEEDLE" in long_res["matches"][0]["text"]
        assert long_res["matches"][0]["text"].startswith(_TRUNCATED_PREFIX)
        assert long_res["matches"][0]["text"].endswith(_TRUNCATED_SUFFIX)

        # 9. Readonly absolute directory and single file search.
        ext_dir_res = await project.ssh_search("needle.*", ext_posix)
        assert ext_dir_res["exit_code"] == 0
        assert ext_dir_res["matches"] == [
            {"path": f"{ext_posix}/service.log", "line": 1, "text": "ext:needle.*:ok"}
        ]
        ext_file_res = await project.ssh_search("needle.*", f"{ext_posix}/service.log")
        assert ext_file_res["exit_code"] == 0
        assert ext_file_res["matches"] == [
            {"path": f"{ext_posix}/service.log", "line": 1, "text": "ext:needle.*:ok"}
        ]

        # 10. Passing globs with grep-only backend raises SEARCH_BACKEND_MISSING.
        with pytest.raises(GhosthandError) as glob_err:
            await project.ssh_search("needle.*", globs=["*.py"])
        assert glob_err.value.error_code == "SEARCH_BACKEND_MISSING"
        assert "globs" in str(glob_err.value)
    finally:
        cleanup = await spawn(f"rm -rf {shlex.quote(linux_root)}")
        await cleanup.communicate()


async def test_search_real_busybox_full_toolchain_linux_shell(
    remote, linux_shell, tmp_path
):
    """Real BusyBox 1.30.1 full toolchain (sh/grep/awk/find/tr/wc/setsid) end-to-end search."""
    spawn, cwd = linux_shell
    check_bb = await spawn("command -v busybox")
    bb_out, _ = await check_bb.communicate()
    if check_bb.returncode != 0:
        pytest.skip("requires real busybox binary")
    bb_path = bb_out.decode("utf-8").strip()

    project, _, connection, sftp = remote
    mk = await spawn("mktemp -d")
    mk_out, mk_err = await mk.communicate()
    assert mk.returncode == 0, mk_err
    linux_root = mk_out.decode("utf-8").strip()
    proj_posix = f"{linux_root}/proj"
    project.settings = Settings("local", "test", PurePosixPath(proj_posix), "unused")

    bin_dir = tmp_path / "bin_real_busybox"
    bin_dir.mkdir()
    bb_tools = ["sh", "grep", "awk", "find", "tr", "wc", "setsid"]
    setup = await spawn(
        f"for tool in {' '.join(bb_tools)}; do "
        f'ln -s {shlex.quote(bb_path)} {shlex.quote(cwd + "/bin_real_busybox")}/"$tool" || exit 1; done'
    )
    _, setup_err = await setup.communicate()
    assert setup.returncode == 0, setup_err

    async def spawn_busybox(command: str):
        return await spawn(
            f"export PATH={shlex.quote(cwd + '/bin_real_busybox')} SHELL=/bin/sh; {command}"
        )

    connection.create_process.side_effect = shell_connection(spawn_busybox).create_process

    dir_paths = {proj_posix, f"{proj_posix}/sub", f"{proj_posix}/.git"}
    file_paths = {
        f"{proj_posix}/visible.txt",
        f"{proj_posix}/a:b.txt",
        f"{proj_posix}/sub/nested.py",
        f"{proj_posix}/.hidden",
        f"{proj_posix}/.git/config",
        f"{proj_posix}/late_nul.bin",
        f"{proj_posix}/long.txt",
        f"{proj_posix}/utf8_long.txt",
    }

    async def real_stat(path_str: str) -> asyncssh.SFTPAttrs:
        if path_str in dir_paths:
            return asyncssh.SFTPAttrs(type=FILEXFER_TYPE_DIRECTORY)
        if path_str in file_paths:
            return asyncssh.SFTPAttrs(type=FILEXFER_TYPE_REGULAR)
        raise asyncssh.SFTPNoSuchFile(path_str)

    sftp.realpath.side_effect = lambda p: p
    sftp.stat.side_effect = real_stat

    try:
        long_ascii = ("x" * 350) + "LONG_BB_NEEDLE" + ("y" * 350)
        long_utf8 = ("中" * 300) + "UTF8_NEEDLE" + ("文" * 300)
        # Create late_nul.bin with NUL byte AFTER 9000 bytes (beyond 8192 bytes) via python3 in setup.
        seed = await spawn(
            f"mkdir -p {shlex.quote(proj_posix + '/sub')} {shlex.quote(proj_posix + '/.git')} && "
            f"printf 'alpha needle.* beta\\n' > {shlex.quote(proj_posix + '/visible.txt')} && "
            f"printf 'left:needle.*:right\\n' > {shlex.quote(proj_posix + '/a:b.txt')} && "
            f"printf \"val = 'needle.*'\\n\" > {shlex.quote(proj_posix + '/sub/nested.py')} && "
            f"printf 'secret needle.*\\n' > {shlex.quote(proj_posix + '/.hidden')} && "
            f"printf 'git needle.*\\n' > {shlex.quote(proj_posix + '/.git/config')} && "
            f"printf '%s\\n' {shlex.quote(long_ascii)} > {shlex.quote(proj_posix + '/long.txt')} && "
            f"printf '%s\\n' {shlex.quote(long_utf8)} > {shlex.quote(proj_posix + '/utf8_long.txt')} && "
            f'python3 -c "import sys; open(sys.argv[1], \'wb\').write(b\'needle.*\\n\' + b\'a\'*9000 + b\'\\x00tail\\n\')" '
            f"{shlex.quote(proj_posix + '/late_nul.bin')}"
        )
        _, seed_err = await seed.communicate()
        assert seed.returncode == 0, seed_err

        # 1. Ordinary text + colon filename matches; late-NUL (>8192B) binary, .hidden, and .git are all skipped!
        res = await project.ssh_search("needle.*")
        assert res["exit_code"] == 0
        assert sorted(res["matches"], key=lambda m: m["path"]) == [
            {"path": "a:b.txt", "line": 1, "text": "left:needle.*:right"},
            {"path": "sub/nested.py", "line": 1, "text": "val = 'needle.*'"},
            {"path": "visible.txt", "line": 1, "text": "alpha needle.* beta"},
        ]

        # 2. Single-file search on colon filename matches; late-NUL (>8192B) binary file is skipped (exit 1).
        colon_res = await project.ssh_search("needle.*", "a:b.txt")
        assert colon_res["exit_code"] == 0
        assert colon_res["matches"] == [
            {"path": "a:b.txt", "line": 1, "text": "left:needle.*:right"}
        ]
        late_bin_res = await project.ssh_search("needle.*", "late_nul.bin")
        assert late_bin_res["exit_code"] == 1
        assert late_bin_res["matches"] == []

        # 3. Long ASCII and multibyte UTF-8 lines truncated around match cleanly under real BusyBox awk!
        long_res = await project.ssh_search("LONG_BB_NEEDLE", "long.txt")
        assert long_res["exit_code"] == 0
        assert "LONG_BB_NEEDLE" in long_res["matches"][0]["text"]
        assert long_res["matches"][0]["text"].startswith(_TRUNCATED_PREFIX)
        assert long_res["matches"][0]["text"].endswith(_TRUNCATED_SUFFIX)

        utf8_res = await project.ssh_search("UTF8_NEEDLE", "utf8_long.txt")
        assert utf8_res["exit_code"] == 0
        assert "UTF8_NEEDLE" in utf8_res["matches"][0]["text"]
        assert utf8_res["matches"][0]["text"].startswith(_TRUNCATED_PREFIX)
        assert utf8_res["matches"][0]["text"].endswith(_TRUNCATED_SUFFIX)
        assert "\ufffd" not in utf8_res["matches"][0]["text"]

        # 4. Directory search on long line also truncates cleanly.
        dir_long = await project.ssh_search("LONG_BB_NEEDLE")
        assert dir_long["exit_code"] == 0
        assert dir_long["matches"][0]["path"] == "long.txt"
        assert dir_long["matches"][0]["text"].startswith(_TRUNCATED_PREFIX)
    finally:
        cleanup = await spawn(f"rm -rf {shlex.quote(linux_root)}")
        await cleanup.communicate()


async def test_search_awk_nonzero_exit_not_swallowed_linux_shell(
    remote, linux_shell, tmp_path
):
    """A failing awk (draining stdin and exiting 20) must never be swallowed as exit_code 0."""
    spawn, cwd = linux_shell
    project, _, connection, sftp = remote
    proj_dir = tmp_path / "awk_err_proj"
    proj_dir.mkdir()
    (proj_dir / "demo.txt").write_text("hello needle\n", encoding="utf-8")
    proj_posix = f"{cwd}/awk_err_proj"
    project.settings = Settings("local", "test", PurePosixPath(proj_posix), "unused")

    async def real_stat(path_str: str) -> asyncssh.SFTPAttrs:
        if path_str == proj_posix:
            return asyncssh.SFTPAttrs(type=FILEXFER_TYPE_DIRECTORY)
        return asyncssh.SFTPAttrs(type=FILEXFER_TYPE_REGULAR)

    sftp.realpath.side_effect = lambda p: p
    sftp.stat.side_effect = real_stat

    # Stub awk that drains stdin and exits 20.
    def write_failing_awk(dest_dir) -> None:
        (dest_dir / "awk").write_text(
            "#!/bin/sh\ncat >/dev/null\nexit 20\n",
            encoding="utf-8",
            newline="\n",
        )

    # 1. git grep (_wrap_search_window) propagates awk exit 20.
    bin_git = tmp_path / "bin_awk_fail_git"
    bin_git.mkdir()
    write_failing_awk(bin_git)
    setup_git = await spawn(
        f"chmod +x {shlex.quote(cwd + '/bin_awk_fail_git/awk')} && "
        f'for t in sh setsid cat git; do ln -s "$(command -v "$t")" {shlex.quote(cwd + "/bin_awk_fail_git")}/"$t" || exit 1; done'
    )
    await setup_git.communicate()
    assert setup_git.returncode == 0

    async def spawn_git(command: str):
        return await spawn(
            f"export PATH={shlex.quote(cwd + '/bin_awk_fail_git')} SHELL=/bin/sh; {command}"
        )

    connection.create_process.side_effect = shell_connection(spawn_git).create_process
    git_res = await project.ssh_search("needle")
    assert git_res["exit_code"] == 20

    # 2. grep fallback (both directory and single-file) propagates non-zero awk exit (never 0).
    bin_grep = tmp_path / "bin_awk_fail_grep"
    bin_grep.mkdir()
    write_failing_awk(bin_grep)
    setup_grep = await spawn(
        f"chmod +x {shlex.quote(cwd + '/bin_awk_fail_grep/awk')} && "
        f'for t in sh setsid cat grep find tr wc; do ln -s "$(command -v "$t")" {shlex.quote(cwd + "/bin_awk_fail_grep")}/"$t" || exit 1; done'
    )
    await setup_grep.communicate()
    assert setup_grep.returncode == 0

    async def spawn_grep(command: str):
        return await spawn(
            f"export PATH={shlex.quote(cwd + '/bin_awk_fail_grep')} SHELL=/bin/sh; {command}"
        )

    connection.create_process.side_effect = shell_connection(spawn_grep).create_process
    grep_dir_res = await project.ssh_search("needle")
    assert grep_dir_res["exit_code"] == 2

    grep_file_res = await project.ssh_search("needle", "demo.txt")
    assert grep_file_res["exit_code"] == 20


async def test_cancel_group_multiline_comm_and_missing_sleep_linux_shell(
    linux_shell, tmp_path
):
    """_CANCEL_GROUP detects processes whose /proc/<pid>/stat comm contains LF, and returns unknown (rc=2) when sleep is absent."""
    spawn, cwd = linux_shell
    check_py = await spawn("command -v python3 >/dev/null 2>&1")
    await check_py.communicate()
    if check_py.returncode != 0:
        pytest.skip("requires python3 to set PR_SET_NAME with newline")

    project = SSHProject(Settings("local", "test", PurePosixPath(cwd), "unused"))

    # 1. Process whose comm contains embedded newline (`gh\ncomm`) and ignores SIGTERM:
    # _CANCEL_GROUP must read full multi-line /proc/<pid>/stat, detect it as live, and SIGKILL it cleanly.
    bin_no_ps = tmp_path / "bin_no_ps_comm"
    bin_no_ps.mkdir()
    setup_nops = await spawn(
        f'for t in setsid sleep python3; do ln -s "$(command -v "$t")" {shlex.quote(cwd + "/bin_no_ps_comm")}/"$t" || exit 1; done'
    )
    await setup_nops.communicate()
    assert setup_nops.returncode == 0

    async def spawn_nops(command: str):
        return await spawn(
            f"export PATH={shlex.quote(cwd + '/bin_no_ps_comm')} SHELL=/bin/sh; {command}"
        )

    lf_marker = tmp_path / "lf_comm.log"
    lf_py = (
        "import ctypes, signal, time; "
        "signal.signal(signal.SIGTERM, signal.SIG_IGN); "
        "ctypes.CDLL('libc.so.6').prctl(15, b'gh\\ncomm\\x00', 0, 0, 0); "
        "f = open('lf_comm.log', 'a'); "
        "exec('while True:\\n f.write(\"x\\\\n\"); f.flush(); time.sleep(0.05)')"
    )
    res_lf = await run_command(
        project,
        shell_connection(spawn_nops),
        f"exec python3 -c {shlex.quote(lf_py)}",
        PurePosixPath(cwd),
        timeout=1,
    )
    assert res_lf["timed_out"] is True
    assert res_lf["process_state"] == "terminated"
    snap_lf = lf_marker.read_bytes()
    assert snap_lf
    await asyncio.sleep(0.3)
    assert lf_marker.read_bytes() == snap_lf

    # 2. Missing `sleep` in PATH: wait_group must exit 2 (process_state="unknown") rather than escalating to SIGKILL without grace period.
    bin_no_sleep = tmp_path / "bin_no_sleep"
    bin_no_sleep.mkdir()
    setup_ns = await spawn(
        f'for t in setsid python3; do ln -s "$(command -v "$t")" {shlex.quote(cwd + "/bin_no_sleep")}/"$t" || exit 1; done'
    )
    await setup_ns.communicate()
    assert setup_ns.returncode == 0

    async def spawn_no_sleep(command: str):
        return await spawn(
            f"export PATH={shlex.quote(cwd + '/bin_no_sleep')} SHELL=/bin/sh; {command}"
        )

    stop_ns = tmp_path / "stop_ns"
    ns_py = (
        "import os, signal, time; "
        "signal.signal(signal.SIGTERM, signal.SIG_IGN); "
        "t0 = time.monotonic(); "
        "exec('while not os.path.exists(\"stop_ns\") and time.monotonic() - t0 < 8:\\n time.sleep(0.05)')"
    )
    try:
        res_ns = await run_command(
            project,
            shell_connection(spawn_no_sleep),
            f"exec python3 -c {shlex.quote(ns_py)}",
            PurePosixPath(cwd),
            timeout=1,
        )
        assert res_ns["timed_out"] is True
        assert res_ns["process_state"] == "unknown"
    finally:
        stop_ns.touch()

    # 3. Multithreaded process whose main thread exits (Z via pthread_exit) while a sibling thread
    #    ignores SIGTERM and keeps running: /proc/<pid>/task/*/stat scan must detect it and SIGKILL it.
    from ghosthand import remote_exec

    assert "/task/[0-9]*/stat" in remote_exec._CANCEL_GROUP
    assert "!" not in remote_exec._CANCEL_GROUP
    assert "\n" not in remote_exec._CANCEL_GROUP

    mt_marker = tmp_path / "mt_zombie.log"
    mt_script = tmp_path / "mt_zombie.py"
    mt_script.write_text(
        "import ctypes, signal, threading, time\n"
        "signal.signal(signal.SIGTERM, signal.SIG_IGN)\n"
        "f = open('mt_zombie.log', 'a')\n"
        "def worker():\n"
        "    while True:\n"
        "        f.write('w\\n')\n"
        "        f.flush()\n"
        "        time.sleep(0.05)\n"
        "t = threading.Thread(target=worker)\n"
        "t.start()\n"
        "time.sleep(0.15)\n"
        "libc = ctypes.CDLL('libc.so.6')\n"
        "libc.pthread_exit(ctypes.c_void_p(0))\n",
        encoding="utf-8",
        newline="\n",
    )
    res_mt = await run_command(
        project,
        shell_connection(spawn_nops),
        "exec python3 mt_zombie.py",
        PurePosixPath(cwd),
        timeout=1,
    )
    assert res_mt["timed_out"] is True
    assert res_mt["process_state"] == "terminated"
    snap_mt = mt_marker.read_bytes()
    assert snap_mt
    await asyncio.sleep(0.3)
    assert mt_marker.read_bytes() == snap_mt


def test_parse_search_output_preserves_lf_in_filename_for_nul_and_frame_sep():
    from ghosthand.remote_exec import _parse_search_output

    root = PurePosixPath("/srv/app")
    # 1. rg / git grep NUL framing preserves LF inside filenames without truncating to the suffix.
    nul_out = "dir/line1\nline2.py\x007:match_nul\nnormal.py\x002:match_ok\n"
    matches_nul: list[dict] = []
    _parse_search_output(
        nul_out,
        output_truncated=False,
        root=root,
        resolved=root,
        is_absolute=False,
        kind=FILEXFER_TYPE_DIRECTORY,
        pattern="match",
        regex=False,
        ignore_case=False,
        max_results=50,
        matches=matches_nul,
        frame_sep="__GHSEP_UNUSED__",
    )
    assert matches_nul == [
        {"path": "dir/line1\nline2.py", "line": 7, "text": "match_nul"},
        {"path": "normal.py", "line": 2, "text": "match_ok"},
    ]

    # 2. Portable zero-NUL grep frame_sep also preserves LF inside filenames.
    sep = "__GHSEP_TEST1234__"
    sep_out = f"dir/line1\nline2.py{sep}9:match_sep\na:b.txt{sep}3:colon_ok\n"
    matches_sep: list[dict] = []
    _parse_search_output(
        sep_out,
        output_truncated=False,
        root=root,
        resolved=root,
        is_absolute=False,
        kind=FILEXFER_TYPE_DIRECTORY,
        pattern="match",
        regex=False,
        ignore_case=False,
        max_results=50,
        matches=matches_sep,
        frame_sep=sep,
    )
    assert matches_sep == [
        {"path": "dir/line1\nline2.py", "line": 9, "text": "match_sep"},
        {"path": "a:b.txt", "line": 3, "text": "colon_ok"},
    ]


async def test_search_busybox_missing_tr_or_failing_tr_wc_reports_error_linux_shell(
    remote, linux_shell, tmp_path
):
    from dataclasses import replace

    spawn, cwd = linux_shell
    chk_bb = await spawn("command -v busybox >/dev/null 2>&1")
    await chk_bb.communicate()
    if chk_bb.returncode != 0:
        pytest.skip("busybox not installed in Linux test environment")

    project, _, connection, sftp = remote
    ws = tmp_path / "ws_bb_err"
    ws.mkdir()
    (ws / "plain.txt").write_text("needle in plain text\n", encoding="utf-8")
    (ws / "blob.bin").write_bytes(b"needle\x00binary\n")
    ws_linux = f"{cwd}/ws_bb_err"

    sftp.realpath.side_effect = lambda p: p
    sftp.stat.side_effect = lambda p: asyncssh.SFTPAttrs(
        type=FILEXFER_TYPE_DIRECTORY
        if p == ws_linux
        else FILEXFER_TYPE_REGULAR
    )
    project._root = PurePosixPath(ws_linux)
    project.settings = replace(project.settings, root=PurePosixPath(ws_linux))

    # 1. BusyBox grep (fake -I) without `tr` in PATH: must fail with exit_code=2 instead of returning binary matches as 0.
    bin_no_tr = tmp_path / "bin_bb_notr"
    bin_no_tr.mkdir()
    bin_no_tr_linux = f"{cwd}/bin_bb_notr"
    setup_notr = await spawn(
        f'bb=$(command -v busybox); '
        f'for t in sh grep awk find wc setsid sleep; do ln -s "$bb" {shlex.quote(bin_no_tr_linux)}/"$t" || exit 1; done'
    )
    await setup_notr.communicate()
    assert setup_notr.returncode == 0

    async def spawn_notr(command: str):
        return await spawn(
            f"export PATH={shlex.quote(bin_no_tr_linux)} SHELL=/bin/sh; {command}"
        )

    connection.create_process.side_effect = shell_connection(spawn_notr).create_process
    res_notr_dir = await project.ssh_search("needle")
    assert res_notr_dir["exit_code"] == 2
    res_notr_file = await project.ssh_search("needle", "blob.bin")
    assert res_notr_file["exit_code"] == 2

    # 2. Failing `tr` on BusyBox must report error (exit_code=2), NOT misclassify plain text as binary / no-match.
    bin_bad_tr = tmp_path / "bin_bb_badtr"
    bin_bad_tr.mkdir()
    bin_bad_tr_linux = f"{cwd}/bin_bb_badtr"
    setup_badtr = await spawn(
        f'bb=$(command -v busybox); '
        f'for t in sh grep awk find wc setsid sleep; do ln -s "$bb" {shlex.quote(bin_bad_tr_linux)}/"$t" || exit 1; done'
    )
    await setup_badtr.communicate()
    assert setup_badtr.returncode == 0
    bad_tr = bin_bad_tr / "tr"
    bad_tr.write_text("#!/bin/sh\nexit 17\n", encoding="utf-8", newline="\n")
    await (await spawn(f"chmod +x {shlex.quote(bin_bad_tr_linux + '/tr')}")).communicate()

    async def spawn_badtr(command: str):
        return await spawn(
            f"export PATH={shlex.quote(bin_bad_tr_linux)} SHELL=/bin/sh; {command}"
        )

    connection.create_process.side_effect = shell_connection(spawn_badtr).create_process
    res_badtr_dir = await project.ssh_search("needle")
    assert res_badtr_dir["exit_code"] == 2
    res_badtr_file = await project.ssh_search("needle", "plain.txt")
    assert res_badtr_file["exit_code"] == 2

    # 3. Failing `wc` on BusyBox must report error (exit_code=2), NOT let binary files pass as 0==0.
    bin_bad_wc = tmp_path / "bin_bb_badwc"
    bin_bad_wc.mkdir()
    bin_bad_wc_linux = f"{cwd}/bin_bb_badwc"
    setup_badwc = await spawn(
        f'bb=$(command -v busybox); '
        f'for t in sh grep awk find tr setsid sleep; do ln -s "$bb" {shlex.quote(bin_bad_wc_linux)}/"$t" || exit 1; done'
    )
    await setup_badwc.communicate()
    assert setup_badwc.returncode == 0
    bad_wc = bin_bad_wc / "wc"
    bad_wc.write_text("#!/bin/sh\nexit 19\n", encoding="utf-8", newline="\n")
    await (await spawn(f"chmod +x {shlex.quote(bin_bad_wc_linux + '/wc')}")).communicate()

    async def spawn_badwc(command: str):
        return await spawn(
            f"export PATH={shlex.quote(bin_bad_wc_linux)} SHELL=/bin/sh; {command}"
        )

    connection.create_process.side_effect = shell_connection(spawn_badwc).create_process
    res_badwc_dir = await project.ssh_search("needle")
    assert res_badwc_dir["exit_code"] == 2
    res_badwc_file = await project.ssh_search("needle", "blob.bin")
    assert res_badwc_file["exit_code"] == 2
