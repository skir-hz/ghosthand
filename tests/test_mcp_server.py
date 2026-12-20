# pyright: standard
import json
import sys
from dataclasses import replace
from hashlib import sha256

import pytest
from mcp import ClientSession, StdioServerParameters
from mcp.client.stdio import stdio_client
from mcp.types import CallToolResult, TextContent

from ghosthand.mcp_server import create_server
from ghosthand.project import SSHProject
from ghosthand.settings import OUTPUT_LIMIT


@pytest.mark.parametrize("tool", ["ssh_exec", "ssh_job_start"])
async def test_blocked_command_before_ssh(tool, project_env, monkeypatch, remote):
    _, connect, connection, _ = remote
    monkeypatch.setenv("SSH_HOST", "example.invalid")
    monkeypatch.setenv("SSH_USER", "tester")
    monkeypatch.setenv("REMOTE_PROJECT_ROOT", "/srv/project")
    monkeypatch.setenv("SSH_PASSWORD", "private-password")
    monkeypatch.setenv("SSH_COMMAND_BLACKLIST", '["private-[0-9]{2,4}"]')
    result = await create_server(SSHProject()).call_tool(
        tool, {"command": "echo private-123", "cwd": "src"}
    )
    assert isinstance(result, CallToolResult) and result.isError
    payload = result.structuredContent
    assert payload is not None and payload["error_code"] == "COMMAND_BLOCKED"
    assert payload["details"] == {
        "request_id": payload["details"]["request_id"],
        "target": "tester@example.invalid:22",
        "cwd": "src",
    }
    text = result.content[0]
    assert isinstance(text, TextContent) and json.loads(text.text) == payload
    assert "private" not in text.text
    connect.assert_not_called()
    connection.create_process.assert_not_called()
    connection.start_sftp_client.assert_not_called()


@pytest.mark.parametrize(
    "replacement", ["edited", "文" * OUTPUT_LIMIT], ids=["short", "long"]
)
async def test_patch_result_and_diff(remote, mock_files, replacement):
    project, _, _, sftp = remote
    original = b"\xef\xbb\xbfprivate context\r\nold\r\nend"
    expected = original.replace(b"old", replacement.encode())
    _, writer = mock_files(sftp, original)
    result = await create_server(project).call_tool(
        "ssh_patch_file",
        {
            "rel_path": "file",
            "edits": [
                {"old_text": "old\r\n", "new_text": "first\r\n"},
                {"old_text": "first", "new_text": replacement},
            ],
            "expected_sha256": sha256(original).hexdigest(),
        },
    )
    assert isinstance(result, CallToolResult)
    assert not result.isError
    payload = result.structuredContent
    assert payload is not None
    writer.write.assert_awaited_once_with(expected)
    assert payload["sha256"] == sha256(expected).hexdigest()
    diff = f"--- a/file\n+++ b/file\n@@ -2 +2 @@\n-old\r\n+{replacement}\r\n"
    assert payload["diff"] == diff[:OUTPUT_LIMIT]
    assert payload["diff_truncated"] == (len(diff) > OUTPUT_LIMIT)
    text = result.content[0]
    assert isinstance(text, TextContent) and json.loads(text.text) == payload


async def test_patch_compact_summary_when_compat_disabled(remote, mock_files):
    project, _, _, sftp = remote
    project.settings = replace(project.settings, compat_full_content=False)
    original = b"old\n"
    mock_files(sftp, original)
    result = await create_server(project).call_tool(
        "ssh_patch_file",
        {
            "rel_path": "file",
            "edits": [{"old_text": "old", "new_text": "edited"}],
            "expected_sha256": sha256(original).hexdigest(),
        },
    )
    assert isinstance(result, CallToolResult)
    assert not result.isError
    assert result.structuredContent is not None
    text = result.content[0]
    assert isinstance(text, TextContent)
    assert "bytes_written=" in text.text
    assert "edited" not in text.text


@pytest.mark.parametrize(
    "args",
    [
        {"edits": []},
        {"edits": '[{"old_text":"x","new_text":"private replacement"}]'},
        {"edits": [{"old_text": "", "new_text": "private replacement"}]},
        {
            "edits": [
                {
                    "old_text": "x",
                    "new_text": "private replacement",
                    "replace_all": True,
                }
            ]
        },
        {"edits": [{"old_text": "x"}]},
        {},
    ],
)
async def test_patch_argument_validation(remote, args):
    project, connect, _, _ = remote
    arguments = {
        "rel_path": "file",
        "edits": [{"old_text": "x", "new_text": "private replacement"}],
    }
    if args:
        arguments.update(expected_sha256="0" * 64, **args)
    result = await create_server(project).call_tool("ssh_patch_file", arguments)
    assert isinstance(result, CallToolResult) and result.isError
    assert result.structuredContent is not None
    assert result.structuredContent["error_code"] == "INVALID_ARGUMENT"
    assert "private replacement" not in str(result)
    connect.assert_not_awaited()


@pytest.mark.parametrize(
    ("name", "arguments", "unknown"),
    [
        ("ssh_exec", {"command": "true"}, "timeOut"),
        ("ssh_search", {"pattern": "text"}, "includeHidden"),
        ("ssh_read_file", {"rel_path": "file.txt"}, "startLine"),
        ("ssh_write_file", {"rel_path": "file.txt", "content": "new"}, "createOnly"),
        (
            "ssh_write_file",
            {"rel_path": "file.txt", "content": "new"},
            "expectedSha256",
        ),
    ],
)
async def test_unknown_tool_argument_rejected_before_ssh(
    remote, name, arguments, unknown
):
    project, connect, _, sftp = remote
    server = create_server(project)
    result = await server.call_tool(name, {**arguments, unknown: True})
    assert isinstance(result, CallToolResult)
    assert result.structuredContent is not None
    assert result.isError
    assert result.structuredContent["error_code"] == "INVALID_ARGUMENT"
    assert result.structuredContent["details"]["fields"] == [[unknown]]
    connect.assert_not_awaited()
    sftp.open.assert_not_called()


async def test_stdio_lists_default_tools(project_env, remote_root, server_script):
    (project_env / ".ghosthand.env").write_text("SSH_MCP_ENABLE_SUDO=1\n")
    params = StdioServerParameters(
        command=sys.executable,
        args=[str(server_script)],
        cwd=project_env,
        env={
            "SSH_HOST": "example.invalid",
            "SSH_USER": "developer",
            "REMOTE_PROJECT_ROOT": remote_root,
        },
    )
    async with (
        stdio_client(params) as (reader, writer),
        ClientSession(reader, writer) as session,
    ):
        await session.initialize()
        tools = await session.list_tools()
        assert all(
            tool.inputSchema["additionalProperties"] is False for tool in tools.tools
        )
        assert {tool.name for tool in tools.tools} == {
            "ssh_info",
            "ssh_exec",
            "ssh_job_start",
            "ssh_job_status",
            "ssh_job_kill",
            "ssh_job_list",
            "ssh_job_prune",
            "ssh_output",
            "ssh_search",
            "ssh_ls",
            "ssh_stat",
            "ssh_read_file",
            "ssh_read_files",
            "ssh_write_file",
            "ssh_patch_file",
        }
        result = await session.call_tool("ssh_read_file", {"rel_path": "../outside"})
        assert result.isError
        assert result.structuredContent is not None
        assert result.structuredContent["error_code"] == "PATH_OUTSIDE_ROOT"
        text = result.content[0]
        assert isinstance(text, TextContent)
        assert result.structuredContent == json.loads(text.text)
        invalid = await session.call_tool("ssh_exec", {"timeout": [1]})
        assert invalid.isError
        assert invalid.structuredContent is not None
        assert invalid.structuredContent["error_code"] == "INVALID_ARGUMENT"
        assert invalid.structuredContent["details"]["cwd"] == "."
        invalid = await session.call_tool(
            "ssh_output", {"output_id": "id", "stream": "stdin"}
        )
        assert invalid.isError
        assert invalid.structuredContent is not None
        assert invalid.structuredContent["error_code"] == "INVALID_ARGUMENT"
        assert invalid.structuredContent["details"]["output_id"] == "id"


async def test_stdio_lists_sudo_guidance_when_enabled(project_env, server_script):
    params = StdioServerParameters(
        command=sys.executable,
        args=[str(server_script)],
        cwd=project_env,
        env={"SSH_MCP_ENABLE_SUDO": "1"},
    )
    async with (
        stdio_client(params) as (reader, writer),
        ClientSession(reader, writer) as session,
    ):
        await session.initialize()
        tools = await session.list_tools()

    descriptions = {tool.name: tool.description for tool in tools.tools}
    assert set(descriptions) == {
        "ssh_info",
        "ssh_exec",
        "ssh_job_start",
        "ssh_job_status",
        "ssh_job_kill",
        "ssh_job_list",
        "ssh_job_prune",
        "ssh_output",
        "ssh_search",
        "ssh_ls",
        "ssh_stat",
        "ssh_read_file",
        "ssh_read_files",
        "ssh_write_file",
        "ssh_sudo_exec",
        "ssh_patch_file",
    }
    sudo_description = descriptions["ssh_sudo_exec"]
    assert sudo_description is not None
    for phrase in (
        "argv as an argument array",
        "first item is the absolute path to the executable",
        "Only this tool requires the MCP server process",
        "Windows with an interactive desktop",
        "Linux or WSL cannot display the approval window",
        "Each approval covers one command",
        "review the command in the local Windows approval window",
        "enter their password only there",
        "Never include the password in chat, tool arguments, or the command",
        "process_state=unknown",
        "read-only check of the remote state before deciding whether to retry",
        "Never retry automatically",
    ):
        assert phrase in sudo_description


async def test_stdio_defers_missing_settings_until_tool_call(
    project_env, server_script
):
    params = StdioServerParameters(
        command=sys.executable,
        args=[str(server_script)],
        cwd=project_env,
        env={},
    )
    calls = {
        "ssh_info": {},
        "ssh_exec": {"command": "true"},
        "ssh_job_start": {"command": "true"},
        "ssh_job_status": {"job_id": "a" * 32},
        "ssh_job_kill": {"job_id": "a" * 32},
        "ssh_job_list": {},
        "ssh_job_prune": {},
        "ssh_output": {"output_id": "id"},
        "ssh_search": {"pattern": "needle"},
        "ssh_ls": {},
        "ssh_stat": {"rel_path": "file.txt"},
        "ssh_read_file": {"rel_path": "file.txt"},
        "ssh_read_files": {"files": [{"path": "file.txt"}]},
        "ssh_write_file": {"rel_path": "file.txt", "content": "text"},
        "ssh_patch_file": {
            "rel_path": "file.txt",
            "edits": [{"old_text": "a", "new_text": "b"}],
            "expected_sha256": "0" * 64,
        },
    }
    async with (
        stdio_client(params) as (reader, writer),
        ClientSession(reader, writer) as session,
    ):
        await session.initialize()
        tools = await session.list_tools()
        assert {tool.name for tool in tools.tools} == set(calls)

        for name, arguments in calls.items():
            result = await session.call_tool(name, arguments)
            assert result.isError
            payload = result.structuredContent
            assert payload is not None
            assert payload["error_code"] == "CONFIG_MISSING"
            assert "Missing required SSH configuration" in payload["message"]
            assert ".ghosthand.env" in payload["message"]


async def test_stdio_loads_project_dotenv_with_precedence(
    project_env, remote_root, server_script
):
    (project_env / ".env").write_text(
        "SSH_HOST=from-dotenv.invalid\n"
        "SSH_USER=dotenv-user\n"
        f"REMOTE_PROJECT_ROOT={remote_root}\n",
        encoding="utf-8",
    )
    (project_env / ".ghosthand.env").write_text(
        "SSH_HOST=from-ghosthand.invalid\n",
        encoding="utf-8",
    )
    params = StdioServerParameters(
        command=sys.executable,
        args=[str(server_script)],
        cwd=project_env,
        env={"SSH_USER": "from-env"},
    )
    async with (
        stdio_client(params) as (reader, writer),
        ClientSession(reader, writer) as session,
    ):
        await session.initialize()
        tools = await session.list_tools()
        assert len(tools.tools) == 15
        result = await session.call_tool("ssh_read_file", {"rel_path": "../outside"})
        assert result.isError
        assert result.structuredContent is not None
        assert result.structuredContent["error_code"] == "PATH_OUTSIDE_ROOT"


async def test_job_list_and_prune_compact_summary_and_validation(remote, monkeypatch):
    from types import SimpleNamespace
    from unittest.mock import AsyncMock

    project, connect, connection, _ = remote
    project.settings = replace(project.settings, compat_full_content=False)
    server = create_server(project)

    invalid_list = await server.call_tool("ssh_job_list", {"state": "bogus"})
    assert isinstance(invalid_list, CallToolResult) and invalid_list.isError
    assert invalid_list.structuredContent is not None
    assert invalid_list.structuredContent["error_code"] == "INVALID_ARGUMENT"
    assert invalid_list.structuredContent["details"]["cwd"] == "."

    invalid_prune = await server.call_tool("ssh_job_prune", {"keep": "two"})
    assert isinstance(invalid_prune, CallToolResult) and invalid_prune.isError
    assert invalid_prune.structuredContent is not None
    assert invalid_prune.structuredContent["error_code"] == "INVALID_ARGUMENT"
    assert invalid_prune.structuredContent["details"]["cwd"] == "."
    connect.assert_not_awaited()

    reply = SimpleNamespace(
        exit_status=0,
        stdout=json.dumps({"jobs": [], "truncated": False, "total_jobs": 0}),
    )
    connection.run = AsyncMock(return_value=reply)
    listed = await server.call_tool("ssh_job_list", {})
    assert isinstance(listed, CallToolResult) and not listed.isError
    text = listed.content[0]
    assert isinstance(text, TextContent)
    assert "jobs=0 total_jobs=0 truncated=False" in text.text

    reply.stdout = json.dumps(
        {
            "pruned_job_ids": ["a" * 32],
            "pruned_count": 1,
            "kept_count": 2,
            "running_count": 1,
            "freed_bytes": 512,
        }
    )
    pruned = await server.call_tool("ssh_job_prune", {"keep": 2})
    assert isinstance(pruned, CallToolResult) and not pruned.isError
    text = pruned.content[0]
    assert isinstance(text, TextContent)
    assert "pruned_count=1 kept_count=2 running_count=1 freed_bytes=512" in text.text


async def test_compact_summary_exec_job_fields_and_lifespan_close(remote, monkeypatch):
    from unittest.mock import AsyncMock

    from ghosthand.mcp_server import _summarize_result

    exec_summary = _summarize_result(
        "ssh_exec",
        {
            "target": "dev@host:22",
            "cwd": "/srv/app",
            "exit_code": None,
            "process_state": "terminated",
            "timed_out": True,
            "duration_ms": 1000,
            "error_code": "TIMEOUT",
            "stdout_truncated": True,
            "stderr_truncated": True,
            "output_id": "abc123",
        },
    )
    assert "error_code=TIMEOUT" in exec_summary
    assert "stdout_truncated=true" in exec_summary
    assert "stderr_truncated=true" in exec_summary
    assert "output_id=abc123" in exec_summary

    job_status_summary = _summarize_result(
        "ssh_job_status",
        {
            "target": "dev@host:22",
            "job_id": "a" * 32,
            "state": "running",
            "exit_code": None,
            "next_offset": 120,
            "available_chars": 240,
            "log_truncated": False,
        },
    )
    assert "target=dev@host:22" in job_status_summary
    assert "next_offset=120 available_chars=240 log_truncated=False" in job_status_summary

    job_start_summary = _summarize_result(
        "ssh_job_start",
        {
            "target": "dev@host:22",
            "job_id": "a" * 32,
            "state": "running",
            "exit_code": None,
        },
    )
    assert job_start_summary.startswith("target=dev@host:22 job_id=")

    project, _, _, _ = remote
    close_spy = AsyncMock()
    monkeypatch.setattr(project, "close", close_spy)
    server = create_server(project)
    async with server._mcp_server.lifespan(server._mcp_server):
        pass
    close_spy.assert_awaited_once()


async def test_mcp_ssh_output_omitted_only_and_flexible_length(remote, process):
    project, _, connection, _ = remote
    lines = "".join(f"entry-{i:04d} ok\n" for i in range(2_500))  # 35,000 chars
    connection.create_process.side_effect = [process(lines)]
    server = create_server(project)

    exec_reply = await server.call_tool("ssh_exec", {"command": "dump"})
    assert isinstance(exec_reply, CallToolResult) and not exec_reply.isError
    exec_payload = exec_reply.structuredContent
    assert exec_payload is not None
    oid = exec_payload["output_id"]
    omitted_start = exec_payload["stdout_omitted_offset"]
    omitted_end = exec_payload["stdout_omitted_end"]
    assert omitted_start < omitted_end

    # Invalid omitted_only type rejected by MCP schema validation.
    invalid = await server.call_tool(
        "ssh_output", {"output_id": oid, "omitted_only": ["bad"]}
    )
    assert isinstance(invalid, CallToolResult) and invalid.isError
    assert invalid.structuredContent is not None
    assert invalid.structuredContent["error_code"] == "INVALID_ARGUMENT"

    # omitted_only=True with explicit length > 8,000 reads only the omitted middle cleanly.
    page = await server.call_tool(
        "ssh_output",
        {"output_id": oid, "omitted_only": True, "length": 10_000},
    )
    assert isinstance(page, CallToolResult) and not page.isError
    payload = page.structuredContent
    assert payload is not None
    assert payload["offset"] == omitted_start
    assert payload["omitted_start"] == omitted_start
    assert payload["omitted_end"] == omitted_end
    assert payload["omitted_only"] is True
    assert 8_000 < len(payload["content"]) <= 10_000
    assert payload["content"].endswith("\n")


async def test_search_mcp_schema_and_invocation(remote, process):
    import shlex

    project, connect, connection, _ = remote
    server = create_server(project)
    tools = await server.list_tools()
    search_tool = next(tool for tool in tools if tool.name == "ssh_search")
    props = search_tool.inputSchema["properties"]
    assert search_tool.inputSchema["additionalProperties"] is False
    assert search_tool.inputSchema["required"] == ["pattern"]
    assert props["regex"]["type"] == "boolean"
    assert props["regex"]["default"] is False
    assert props["ignore_case"]["type"] == "boolean"
    assert props["ignore_case"]["default"] is False
    assert props["globs"]["default"] is None
    assert "paths" in props
    assert props["paths"]["default"] is None

    # Invalid globs and invalid paths rejected before touching SSH (globs keeps FastMCP JSON pre-parse compatibility).
    for bad_globs in ("*.py", [123], ["*.py", ""], ["!"]):
        invalid = await server.call_tool(
            "ssh_search", {"pattern": "needle", "globs": bad_globs}
        )
        assert isinstance(invalid, CallToolResult) and invalid.isError
        assert invalid.structuredContent is not None
        assert invalid.structuredContent["error_code"] == "INVALID_ARGUMENT"
    for bad_args in (
        {"pattern": "needle", "paths": '["src", "tests"]'},
        {"pattern": "needle", "paths": "src"},
        {"pattern": "needle", "paths": []},
        {"pattern": "needle", "paths": [123]},
        {"pattern": "needle", "sub_path": "src", "paths": ["tests"]},
    ):
        invalid = await server.call_tool("ssh_search", bad_args)
        assert isinstance(invalid, CallToolResult) and invalid.isError
        assert invalid.structuredContent is not None
        assert invalid.structuredContent["error_code"] == "INVALID_ARGUMENT"
    connect.assert_not_awaited()

    # Valid invocation forwards regex, ignore_case, and globs to remote_exec.search.
    connection.create_process.side_effect = None
    connection.create_process.return_value = process("./src/app.py\x004:Foo123\n")
    result = await server.call_tool(
        "ssh_search",
        {
            "pattern": r"foo\d+",
            "sub_path": "src",
            "regex": True,
            "ignore_case": True,
            "globs": ["*.py", "!test_*.py"],
        },
    )
    assert isinstance(result, CallToolResult) and not result.isError
    assert result.structuredContent is not None
    assert "paths" not in result.structuredContent
    assert result.structuredContent["matches"] == [
        {"path": "src/app.py", "line": 4, "text": "Foo123"}
    ]
    command = shlex.split(connection.create_process.call_args.args[0])[-1]
    assert "-g '*.py' -g '!test_*.py'" in command
    assert "-n -H -i" in command
    assert "-n -E -i" in command

    # Multi-path invocation returns both path (first target) and paths, and summarizes cleanly when compat is disabled.
    project.settings = replace(project.settings, compat_full_content=False)
    connection.create_process.side_effect = [
        process("./src/app.py\x004:Foo123\n"),
        process("./face_rec.py\x009:Foo456\n"),
    ]
    multi_res = await server.call_tool(
        "ssh_search",
        {"pattern": "Foo", "paths": ["src", "face_rec.py"]},
    )
    assert isinstance(multi_res, CallToolResult) and not multi_res.isError
    assert multi_res.structuredContent is not None
    assert multi_res.structuredContent["path"] == "/srv/project/src"
    assert multi_res.structuredContent["paths"] == [
        "/srv/project/src",
        "/srv/project/face_rec.py",
    ]
    assert multi_res.structuredContent["matches"] == [
        {"path": "src/app.py", "line": 4, "text": "Foo123"},
        {"path": "face_rec.py", "line": 9, "text": "Foo456"},
    ]
    summary = multi_res.content[0]
    assert isinstance(summary, TextContent)
    assert "path=/srv/project/src matches=2" in summary.text


async def test_mcp_readonly_roots_allow_read_tools_and_block_mutating_or_exec_tools(
    remote, process, mock_files, monkeypatch
):
    from pathlib import PurePosixPath
    from unittest.mock import AsyncMock

    import asyncssh
    from asyncssh.constants import FILEXFER_TYPE_DIRECTORY, FILEXFER_TYPE_REGULAR

    project, connect, connection, sftp = remote
    project.sudo_enabled = True
    project.settings = replace(
        project.settings,
        readonly_roots=(PurePosixPath("/var/log"), PurePosixPath("/etc/nginx")),
    )
    approve_spy = AsyncMock(side_effect=AssertionError("sudo approval must not run"))
    monkeypatch.setattr("ghosthand.sudo._approve_sudo", approve_spy)
    server = create_server(project)

    # All write / patch / exec / job_start / sudo tools MUST reject allowlisted readonly roots before connecting.
    for tool_name, arguments in (
        ("ssh_write_file", {"rel_path": "/etc/nginx/nginx.conf", "content": "x"}),
        (
            "ssh_patch_file",
            {
                "rel_path": "/etc/nginx/nginx.conf",
                "edits": [{"old_text": "a", "new_text": "b"}],
                "expected_sha256": "0" * 64,
            },
        ),
        ("ssh_exec", {"command": "id", "cwd": "/var/log"}),
        ("ssh_job_start", {"command": "id", "cwd": "/var/log"}),
        ("ssh_sudo_exec", {"argv": ["/usr/bin/id"], "cwd": "/var/log"}),
    ):
        res = await server.call_tool(tool_name, arguments)
        assert isinstance(res, CallToolResult) and res.isError
        assert res.structuredContent is not None
        assert res.structuredContent["error_code"] == "PATH_OUTSIDE_ROOT"
    connect.assert_not_awaited()
    approve_spy.assert_not_awaited()

    # Read-only tools (ssh_ls, ssh_read_file, ssh_search) succeed on allowlisted readonly roots.
    async def listing(_path):
        yield asyncssh.SFTPName(
            b"nginx.conf",
            attrs=asyncssh.SFTPAttrs(type=FILEXFER_TYPE_REGULAR, size=18),
        )

    sftp.scandir.side_effect = listing
    ls_res = await server.call_tool("ssh_ls", {"rel_path": "/etc/nginx"})
    assert isinstance(ls_res, CallToolResult) and not ls_res.isError
    assert ls_res.structuredContent is not None
    assert ls_res.structuredContent["entries"] == [
        {"path": "/etc/nginx/nginx.conf", "type": "file", "size": 18}
    ]

    mock_files(sftp, b"worker_processes auto;\n")
    read_res = await server.call_tool(
        "ssh_read_file", {"rel_path": "/etc/nginx/nginx.conf"}
    )
    assert isinstance(read_res, CallToolResult) and not read_res.isError
    assert read_res.structuredContent is not None
    assert read_res.structuredContent["path"] == "/etc/nginx/nginx.conf"
    assert read_res.structuredContent["content"] == "worker_processes auto;\n"

    sftp.stat.side_effect = None
    sftp.stat.return_value = asyncssh.SFTPAttrs(type=FILEXFER_TYPE_DIRECTORY)
    connection.create_process.side_effect = None
    connection.create_process.return_value = process(
        "./access.log\x0012:GET /healthz 200\n"
    )
    search_res = await server.call_tool(
        "ssh_search", {"pattern": "healthz", "sub_path": "/var/log"}
    )
    assert isinstance(search_res, CallToolResult) and not search_res.isError
    assert search_res.structuredContent is not None
    assert search_res.structuredContent["path"] == "/var/log"
    assert search_res.structuredContent["matches"] == [
        {"path": "/var/log/access.log", "line": 12, "text": "GET /healthz 200"}
    ]


async def test_exec_mcp_schema_and_max_output_chars(remote, process):
    project, connect, connection, _ = remote
    server = create_server(project)

    tools = await server.list_tools()
    exec_tool = next(tool for tool in tools if tool.name == "ssh_exec")
    props = exec_tool.inputSchema["properties"]
    assert exec_tool.inputSchema["additionalProperties"] is False
    assert exec_tool.inputSchema["required"] == ["command"]
    assert "max_output_chars" in props
    assert props["max_output_chars"]["default"] is None

    # Invalid max_output_chars values (including JSON-parseable strings and floats) are rejected before connecting to SSH.
    for bad in ("500", "null", 500.0, True, False, 99, 0, -5, "not-an-int"):
        invalid = await server.call_tool(
            "ssh_exec", {"command": "echo hi", "max_output_chars": bad}
        )
        assert isinstance(invalid, CallToolResult) and invalid.isError
        assert invalid.structuredContent is not None
        assert invalid.structuredContent["error_code"] == "INVALID_ARGUMENT"
    connect.assert_not_awaited()

    # Valid max_output_chars narrows the preview while keeping full output cached for ssh_output.
    lines = "".join(f"row-{i:04d} data\n" for i in range(250))
    connection.create_process.side_effect = [process(lines)]
    reply = await server.call_tool(
        "ssh_exec", {"command": "dump", "max_output_chars": 300}
    )
    assert isinstance(reply, CallToolResult) and not reply.isError
    payload = reply.structuredContent
    assert payload is not None
    assert payload["stdout_truncated"] is True
    assert len(payload["stdout"]) <= 300
    assert payload["stdout_total_chars"] == len(lines)
    oid = payload["output_id"]

    page = await server.call_tool(
        "ssh_output", {"output_id": oid, "omitted_only": True, "length": len(lines)}
    )
    assert isinstance(page, CallToolResult) and not page.isError
    assert page.structuredContent is not None
    assert (
        page.structuredContent["content"]
        == lines[payload["stdout_omitted_offset"] : payload["stdout_omitted_end"]]
    )


async def test_exec_mcp_schema_and_merge_stderr(remote, process):
    import shlex

    project, connect, connection, _ = remote
    server = create_server(project)

    tools = await server.list_tools()
    exec_tool = next(tool for tool in tools if tool.name == "ssh_exec")
    props = exec_tool.inputSchema["properties"]
    assert props["merge_stderr"]["type"] == "boolean"
    assert props["merge_stderr"]["default"] is False

    # String and non-bool merge_stderr values must be rejected before touching SSH.
    for bad in ("true", "false", "1", "yes", 1, 0, None, ["true"]):
        invalid = await server.call_tool(
            "ssh_exec", {"command": "echo hi", "merge_stderr": bad}
        )
        assert isinstance(invalid, CallToolResult) and invalid.isError
        assert invalid.structuredContent is not None
        assert invalid.structuredContent["error_code"] == "INVALID_ARGUMENT"
    connect.assert_not_awaited()

    connection.create_process.side_effect = None
    connection.create_process.return_value = process("merged\n", "", 0)
    ok = await server.call_tool(
        "ssh_exec", {"command": "echo hi", "merge_stderr": True}
    )
    assert isinstance(ok, CallToolResult) and not ok.isError
    assert ok.structuredContent is not None
    assert ok.structuredContent["stdout"] == "merged\n"
    prelude = shlex.split(connection.create_process.call_args.args[0])[2]
    wrapper = shlex.split(prelude)[-3]
    assert wrapper.endswith('exec "$sh_bin" -c "$1" 2>&1')


async def test_mcp_writable_roots_allow_read_write_exec_and_block_outside(
    remote, process, mock_files
):
    from pathlib import PurePosixPath

    import asyncssh
    from asyncssh.constants import FILEXFER_TYPE_DIRECTORY, FILEXFER_TYPE_REGULAR

    project, _, connection, sftp = remote
    project.settings = replace(
        project.settings,
        writable_roots=(PurePosixPath("/var/app"),),
    )
    server = create_server(project)

    mock_files(sftp, b"hello\n")
    sftp.stat.side_effect = lambda path: (
        asyncssh.SFTPAttrs(type=FILEXFER_TYPE_DIRECTORY)
        if path in (str(project.settings.root), "/var/app")
        else asyncssh.SFTPAttrs(type=FILEXFER_TYPE_REGULAR, size=6)
    )
    read_res = await server.call_tool("ssh_read_file", {"rel_path": "/var/app/a.txt"})
    assert isinstance(read_res, CallToolResult) and not read_res.isError

    write_res = await server.call_tool(
        "ssh_write_file", {"rel_path": "/var/app/a.txt", "content": "world\n"}
    )
    assert isinstance(write_res, CallToolResult) and not write_res.isError

    sftp.stat.side_effect = None
    sftp.stat.return_value = asyncssh.SFTPAttrs(type=FILEXFER_TYPE_DIRECTORY)
    connection.create_process.side_effect = None
    connection.create_process.return_value = process("ok\n", "", 0)
    exec_res = await server.call_tool(
        "ssh_exec", {"command": "pwd", "cwd": "/var/app"}
    )
    assert isinstance(exec_res, CallToolResult) and not exec_res.isError

    for tool_name, arguments in (
        ("ssh_read_file", {"rel_path": "/etc/passwd"}),
        ("ssh_write_file", {"rel_path": "/etc/passwd", "content": "x"}),
        ("ssh_exec", {"command": "pwd", "cwd": "/etc"}),
    ):
        blocked = await server.call_tool(tool_name, arguments)
        assert isinstance(blocked, CallToolResult) and blocked.isError
        assert blocked.structuredContent is not None
        assert blocked.structuredContent["error_code"] == "PATH_OUTSIDE_ROOT"


async def test_stat_mcp_schema_validation_and_compact_summary(remote, mock_files):
    import asyncssh
    from asyncssh.constants import FILEXFER_TYPE_REGULAR

    project, connect, _, sftp = remote
    project.settings = replace(project.settings, compat_full_content=False)
    server = create_server(project)

    tools = await server.list_tools()
    stat_tool = next(tool for tool in tools if tool.name == "ssh_stat")
    props = stat_tool.inputSchema["properties"]
    assert stat_tool.inputSchema["additionalProperties"] is False
    assert stat_tool.inputSchema["required"] == ["rel_path"]
    assert props["include_sha256"]["type"] == "boolean"
    assert props["include_sha256"]["default"] is True

    # String and non-bool include_sha256 rejected pre-flight.
    for bad in ("true", "false", 1, 0, None):
        invalid = await server.call_tool(
            "ssh_stat", {"rel_path": "a.txt", "include_sha256": bad}
        )
        assert isinstance(invalid, CallToolResult) and invalid.isError
        assert invalid.structuredContent is not None
        assert invalid.structuredContent["error_code"] == "INVALID_ARGUMENT"
        assert invalid.structuredContent["details"]["path"] == "a.txt"
    connect.assert_not_awaited()

    body = b"hello stat\n"
    mock_files(sftp, body)
    sftp.lstat.return_value = asyncssh.SFTPAttrs(
        type=FILEXFER_TYPE_REGULAR,
        size=len(body),
        permissions=0o644,
        uid=995,
        gid=994,
        owner="staticsites",
        group="staticsites\x1b[31m\n",
        mtime=1700000000,
    )
    ok = await server.call_tool("ssh_stat", {"rel_path": "a.txt"})
    assert isinstance(ok, CallToolResult) and not ok.isError
    payload = ok.structuredContent
    assert payload is not None
    assert payload["type"] == "file"
    assert payload["mode"] == "0644"
    assert payload["user"] == "staticsites"
    assert payload["group"] == "staticsites\x1b[31m\n"
    assert payload["sha256"] == sha256(body).hexdigest()
    summary = ok.content[0]
    assert isinstance(summary, TextContent)
    assert "type=file" in summary.text
    assert "mode=0644" in summary.text
    assert "uid=995(staticsites)" in summary.text
    assert r"gid=994(staticsites\n)" in summary.text
    assert "\x1b" not in summary.text
    assert f"sha256={sha256(body).hexdigest()}" in summary.text

    # Unresolved user/group falls back to numeric uid/gid, and None renders as '-'.
    sftp.lstat.return_value = asyncssh.SFTPAttrs(
        type=FILEXFER_TYPE_REGULAR,
        size=len(body),
        permissions=0o644,
        uid=1000,
        gid=None,
        mtime=1700000000,
    )
    ok_unresolved = await server.call_tool(
        "ssh_stat", {"rel_path": "a.txt", "include_sha256": False}
    )
    assert isinstance(ok_unresolved, CallToolResult) and not ok_unresolved.isError
    unresolved_summary = ok_unresolved.content[0]
    assert isinstance(unresolved_summary, TextContent)
    assert "uid=1000 gid=-" in unresolved_summary.text


async def test_sudo_exec_rejects_string_argv_before_approval_or_ssh(
    remote, monkeypatch
):
    from unittest.mock import AsyncMock

    project, connect, _, _ = remote
    project.sudo_enabled = True
    approve_spy = AsyncMock(side_effect=AssertionError("sudo approval must not run"))
    monkeypatch.setattr("ghosthand.sudo._approve_sudo", approve_spy)
    server = create_server(project)

    for bad_argv in ('["/usr/bin/id", "private-arg"]', "/usr/bin/id private-arg"):
        invalid = await server.call_tool("ssh_sudo_exec", {"argv": bad_argv})
        assert isinstance(invalid, CallToolResult) and invalid.isError
        assert invalid.structuredContent is not None
        assert invalid.structuredContent["error_code"] == "INVALID_ARGUMENT"
        assert invalid.structuredContent["details"]["fields"] == [["argv"]]
        assert "private-arg" not in str(invalid)
    connect.assert_not_awaited()
    approve_spy.assert_not_awaited()


@pytest.mark.parametrize(
    "bad_args",
    [
        {"keep": False},
        {"keep": True},
        {"keep": "0"},
        {"keep": "false"},
        {"older_than_days": False},
        {"older_than_days": True},
        {"older_than_days": "0"},
        {"older_than_days": "false"},
        {"prune_all": 1},
        {"prune_all": 0},
        {"prune_all": "true"},
        {"prune_all": "false"},
        {"prune_all": "1"},
    ],
)
async def test_ssh_job_prune_strict_type_validation_before_ssh(remote, bad_args):
    from unittest.mock import AsyncMock

    project, connect, connection, _ = remote
    connection.run = AsyncMock()
    server = create_server(project)

    invalid = await server.call_tool("ssh_job_prune", bad_args)
    assert isinstance(invalid, CallToolResult) and invalid.isError
    assert invalid.structuredContent is not None
    assert invalid.structuredContent["error_code"] == "INVALID_ARGUMENT"
    connect.assert_not_awaited()
    connection.run.assert_not_called()


async def test_mcp_output_limit_strict_types_and_clamp_summaries(remote, mock_files):
    from ghosthand.mcp_server import _summarize_result

    project, connect, _, sftp = remote
    server = create_server(project)

    # Reject string/bool length on ssh_output & ssh_job_status, and string/bool/small max_chars on ssh_read_file.
    for tool_name, bad_args in (
        ("ssh_output", {"output_id": "a" * 32, "length": "500"}),
        ("ssh_output", {"output_id": "a" * 32, "length": True}),
        ("ssh_job_status", {"job_id": "b" * 32, "length": "500"}),
        ("ssh_job_status", {"job_id": "b" * 32, "length": False}),
        ("ssh_read_file", {"rel_path": "a.txt", "max_chars": "500"}),
        ("ssh_read_file", {"rel_path": "a.txt", "max_chars": True}),
        ("ssh_read_file", {"rel_path": "a.txt", "max_chars": 99}),
    ):
        res = await server.call_tool(tool_name, bad_args)
        assert isinstance(res, CallToolResult) and res.isError
        assert res.structuredContent is not None
        assert res.structuredContent["error_code"] == "INVALID_ARGUMENT"
    connect.assert_not_awaited()

    # ssh_read_file accepts max_chars and reports max_chars_clamped_from when clamped.
    mock_files(sftp, b"hello world\n")
    ok = await server.call_tool(
        "ssh_read_file", {"rel_path": "a.txt", "max_chars": 300_000}
    )
    assert isinstance(ok, CallToolResult) and not ok.isError
    assert ok.structuredContent is not None
    assert ok.structuredContent["max_chars"] == 200_000
    assert ok.structuredContent["max_chars_clamped_from"] == 300_000

    # Compact summaries include clamp markers across all 5 tools.
    assert "output_limit=200000(clamped_from=500000)" in _summarize_result(
        "ssh_exec",
        {
            "target": "dev@host:22",
            "cwd": "/srv/app",
            "exit_code": 0,
            "process_state": "exited",
            "timed_out": False,
            "duration_ms": 10,
            "output_limit": 200_000,
            "output_limit_clamped_from": 500_000,
        },
    )
    assert "page_limit=200000(clamped_from=300000)" in _summarize_result(
        "ssh_output",
        {
            "target": "dev@host:22",
            "output_id": "a" * 32,
            "stream": "stdout",
            "offset": 0,
            "next_offset": None,
            "cached_chars": 10,
            "total_chars": 10,
            "page_limit": 200_000,
            "length_clamped_from": 300_000,
        },
    )
    assert "page_limit=200000(clamped_from=300000)" in _summarize_result(
        "ssh_job_status",
        {
            "target": "dev@host:22",
            "job_id": "b" * 32,
            "state": "exited",
            "exit_code": 0,
            "next_offset": 10,
            "available_chars": 10,
            "log_truncated": False,
            "page_limit": 200_000,
            "length_clamped_from": 300_000,
        },
    )
    assert "max_chars=200000(clamped_from=300000)" in _summarize_result(
        "ssh_read_file",
        {
            "target": "dev@host:22",
            "path": "/srv/app/a.txt",
            "total_lines": 1,
            "sha256": "0" * 64,
            "content_truncated": False,
            "max_chars": 200_000,
            "max_chars_clamped_from": 300_000,
        },
    )
    assert "max_chars=200000(clamped_from=300000)" in _summarize_result(
        "ssh_read_files",
        {
            "target": "dev@host:22",
            "total_files": 1,
            "succeeded": 1,
            "failed": 0,
            "total_chars": 5,
            "max_chars": 200_000,
            "max_chars_clamped_from": 300_000,
            "truncated": False,
        },
    )
