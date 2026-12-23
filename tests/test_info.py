# pyright: standard
import json
import re
import shlex
from dataclasses import replace
from pathlib import PurePosixPath
from types import SimpleNamespace
from unittest.mock import AsyncMock, Mock

import asyncssh
import pytest
from mcp.types import CallToolResult, TextContent

from ghosthand import cli, daemon
from ghosthand.errors import GhosthandError
from ghosthand.mcp_server import _summarize_result, create_server
from ghosthand.project import SSHProject
from ghosthand.remote_info import _PROBE_SCRIPT, _unquote_os_release
from ghosthand.settings import Settings


def _probe_stdout(
    *,
    hostname: str = "prod-box",
    user: str = "developer",
    uid: str = "1000",
    gid: str = "1000",
    os_pretty: str = '"Ubuntu 24.04.1 LTS"',
    kernel: str = "Linux 6.8.0-45-generic x86_64",
    shell: str = "/bin/bash",
    root_exists: int = 1,
    root_writable: int = 1,
    rg: int = 1,
    git: int = 1,
    grep: int = 1,
    python3: int = 1,
    sudo: int = 1,
) -> str:
    return (
        f"hostname={hostname}\0"
        f"user={user}\0"
        f"uid={uid}\0"
        f"gid={gid}\0"
        f"os_pretty={os_pretty}\0"
        f"kernel={kernel}\0"
        f"shell={shell}\0"
        f"root_exists={root_exists}\0"
        f"root_writable={root_writable}\0"
        f"tool_rg={rg}\0"
        f"tool_git={git}\0"
        f"tool_grep={grep}\0"
        f"tool_python3={python3}\0"
        f"tool_sudo={sudo}\0"
    )


def _probe_process(
    stdout: str,
    *,
    stderr: str = "",
    returncode: int | None = 0,
    with_aclose: bool = False,
):
    out_chunks = iter([stdout, ""] if stdout else [""])
    err_chunks = iter([stderr, ""] if stderr else [""])
    proc = SimpleNamespace(
        stdin=SimpleNamespace(write_eof=Mock()),
        stdout=SimpleNamespace(read=AsyncMock(side_effect=lambda _n: next(out_chunks, ""))),
        stderr=SimpleNamespace(read=AsyncMock(side_effect=lambda _n: next(err_chunks, ""))),
        wait_closed=AsyncMock(),
        returncode=returncode,
        close=Mock(),
    )
    if with_aclose:
        proc.aclose = AsyncMock()
    return proc


def test_probe_script_is_single_line_universal_posix_sh():
    assert "\n" not in _PROBE_SCRIPT
    assert "'" not in _PROBE_SCRIPT
    assert "!" not in _PROBE_SCRIPT
    assert "python3 -c" not in _PROBE_SCRIPT
    assert _unquote_os_release('"Ubuntu 24.04.1 LTS"') == "Ubuntu 24.04.1 LTS"
    assert _unquote_os_release("'Alpine Linux v3.20'") == "Alpine Linux v3.20"
    assert (
        _unquote_os_release(r'"Custom \"Linux\" \$1 \\ Edition"')
        == r'Custom "Linux" $1 \ Edition'
    )
    assert _unquote_os_release("Debian GNU/Linux 12") == "Debian GNU/Linux 12"
    assert _unquote_os_release("") == ""


async def test_ssh_info_restricted_policy_symlink_root_and_no_secret_leak(remote):
    project, _, connection, sftp = remote
    secret_pw = "super-secret-password-999"
    secret_phrase = "super-secret-passphrase-888"
    secret_key = "/home/local/.ssh/private_id_ed25519"
    project.sudo_enabled = True
    project.settings = replace(
        project.settings,
        root=PurePosixPath("/srv/current"),
        password=secret_pw,
        key_passphrase=secret_phrase,
        key=secret_key,
        readonly_roots=(PurePosixPath("/var/log"),),
        writable_roots=(PurePosixPath("/etc/caddy"),),
        output_limit=12_000,
        command_blacklist=(re.compile("secret-blacklist-token"),),
    )
    sftp.realpath.side_effect = None
    sftp.realpath.return_value = "/srv/releases/v42"
    probe_proc = _probe_process(
        _probe_stdout(
            hostname="app-node-1",
            user="deploy",
            uid="1001",
            gid="1002",
            os_pretty='"Debian GNU/Linux 12 (bookworm)"',
            kernel="Linux 6.1.0-25-amd64 x86_64",
            shell="/bin/zsh",
            root_exists=1,
            root_writable=0,
            rg=1,
            git=1,
            python3=0,
            sudo=1,
        )
    )
    connection.create_process = AsyncMock(return_value=probe_proc)

    info = await project.ssh_info()

    connection.create_process.assert_awaited_once()
    probe_cmd = connection.create_process.call_args.args[0]
    assert connection.create_process.call_args.kwargs == {
        "request_pty": False,
        "encoding": "utf-8",
        "errors": "replace",
    }
    assert shlex.split(probe_cmd)[-1] == "/srv/releases/v42"
    probe_proc.stdin.write_eof.assert_called_once()
    probe_proc.close.assert_called_once()

    assert info["target"] == "developer@example.com:22"
    assert info["transport"] == "ssh"
    assert info["mode"] == "remote-workspace"
    assert info["mode_explicit"] is False
    assert "hint" not in info
    assert "wsl_distro" not in info
    assert info["configured_root"] == "/srv/current"
    assert info["root"] == "/srv/releases/v42"
    assert info["path"] == "/srv/releases/v42"
    assert info["root_exists"] is True
    assert info["root_writable"] is False
    assert info["restrict_to_root"] is True
    assert info["readonly_roots"] == ["/var/log"]
    assert info["writable_roots"] == ["/etc/caddy"]
    assert info["sudo_enabled"] is True
    assert info["output_limit"] == 12_000
    assert info["hostname"] == "app-node-1"
    assert info["user"] == "deploy"
    assert info["uid"] == 1001
    assert info["gid"] == 1002
    assert info["is_root"] is False
    assert info["os"] == "Debian GNU/Linux 12 (bookworm) (Linux 6.1.0-25-amd64 x86_64)"
    assert info["kernel"] == "Linux 6.1.0-25-amd64 x86_64"
    assert info["shell"] == "/bin/zsh"
    assert info["tools"] == {
        "rg": True,
        "git": True,
        "grep": True,
        "python3": False,
        "sudo": True,
    }

    serialized = json.dumps(info)
    for secret in (
        secret_pw,
        secret_phrase,
        secret_key,
        "verified_hosts",
        "secret-blacklist-token",
    ):
        assert secret not in serialized


async def test_wsl_info_root_user_missing_os_release_and_clean_path(monkeypatch):
    wsl_sftp = SimpleNamespace(
        exit=Mock(),
        wait_closed=AsyncMock(),
    )
    wsl_probe_proc = _probe_process(
        _probe_stdout(
            hostname="wsl-host",
            user="root",
            uid="0",
            gid="0",
            os_pretty="",
            kernel="Linux 5.15.167.4-microsoft-standard-WSL2 x86_64",
            shell="/bin/ash",
            root_exists=1,
            root_writable=1,
            rg=0,
            git=0,
            grep=0,
            python3=0,
            sudo=0,
        ),
        with_aclose=True,
    )
    wsl_conn = SimpleNamespace(
        is_closed=Mock(return_value=False),
        close=Mock(),
        wait_closed=AsyncMock(),
        resolved_distro="Alpine",
        resolved_user="root",
        resolved_uid=0,
        clean_path="/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
        create_process=AsyncMock(return_value=wsl_probe_proc),
    )
    monkeypatch.setattr("ghosthand.project.os.name", "nt")
    monkeypatch.setattr(
        "ghosthand.project.open_wsl_session",
        AsyncMock(return_value=(wsl_conn, wsl_sftp, PurePosixPath("/root/work"))),
    )
    settings = Settings(
        host="",
        user="",
        root=PurePosixPath("/root/work"),
        known_hosts="",
        wsl_distro="*",
    )
    project = SSHProject(settings, sudo_enabled=False)

    info = await project.ssh_info()

    probe_cmd = wsl_conn.create_process.call_args.args[0]
    assert probe_cmd.startswith(
        "PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin sh -c "
    )
    wsl_probe_proc.close.assert_called_once()
    wsl_probe_proc.aclose.assert_awaited_once()
    assert info["transport"] == "wsl"
    assert info["mode"] == "remote-workspace"
    assert info["wsl_distro"] == "Alpine"
    assert info["target"] == "wsl:root@Alpine"
    assert info["user"] == "root"
    assert info["uid"] == 0
    assert info["gid"] == 0
    assert info["is_root"] is True
    assert info["os"] == "Linux 5.15.167.4-microsoft-standard-WSL2 x86_64"
    assert info["restrict_to_root"] is False
    assert info["output_limit"] == 12_000
    assert info["readonly_roots"] == []
    assert info["writable_roots"] == []
    assert info["root_writable"] is True
    assert info["tools"] == {
        "rg": False,
        "git": False,
        "grep": False,
        "python3": False,
        "sudo": False,
    }


async def test_gather_info_reconnects_once_and_handles_probe_failures(remote):
    project, connect, connection, _ = remote

    # Transparently reconnects once on transient connection loss.
    connection.create_process = AsyncMock(
        side_effect=[
            asyncssh.ConnectionLost("dropped"),
            _probe_process(
                _probe_stdout(
                    os_pretty="'Alpine Linux v3.20'",
                    kernel="",
                    uid="",
                    gid="",
                ),
                returncode=0,
            ),
        ]
    )
    info = await project.ssh_info()
    assert connect.await_count == 2
    assert info["os"] == "Alpine Linux v3.20"
    assert info["uid"] is None
    assert info["gid"] is None
    assert info["is_root"] is False

    # Non-zero exit code rejected even when stdout has all keys.
    connection.create_process = AsyncMock(
        return_value=_probe_process(_probe_stdout(), returncode=1)
    )
    with pytest.raises(GhosthandError) as exc_info:
        await project.ssh_info()
    assert exc_info.value.error_code == "IO_ERROR"

    # Unparseable stdout raises IO_ERROR with request details attached.
    connection.create_process = AsyncMock(
        return_value=_probe_process("sh: probe broken\n", returncode=127)
    )
    with pytest.raises(GhosthandError) as exc_info:
        await project.ssh_info()
    assert exc_info.value.error_code == "IO_ERROR"
    assert exc_info.value.details["path"] == "/srv/project"
    assert exc_info.value.details["target"] == "developer@example.com:22"

    # Duplicate key rejected.
    connection.create_process = AsyncMock(
        return_value=_probe_process(_probe_stdout() + "uid=0\0", returncode=0)
    )
    with pytest.raises(GhosthandError) as exc_info:
        await project.ssh_info()
    assert exc_info.value.error_code == "IO_ERROR"

    # Missing key rejected.
    missing_key_out = _probe_stdout().replace("tool_sudo=1\0", "")
    connection.create_process = AsyncMock(
        return_value=_probe_process(missing_key_out, returncode=0)
    )
    with pytest.raises(GhosthandError) as exc_info:
        await project.ssh_info()
    assert exc_info.value.error_code == "IO_ERROR"

    # Oversized stdout (> 16 KiB) rejected cleanly without unbounded buffering.
    connection.create_process = AsyncMock(
        return_value=_probe_process(_probe_stdout(os_pretty="x" * 20_000), returncode=0)
    )
    with pytest.raises(GhosthandError) as exc_info:
        await project.ssh_info()
    assert exc_info.value.error_code == "IO_ERROR"

    # Oversized uid string (> 20 digits) returns uid=None instead of ValueError.
    connection.create_process = AsyncMock(
        return_value=_probe_process(_probe_stdout(uid="9" * 5000), returncode=0)
    )
    oversized_info = await project.ssh_info()
    assert oversized_info["uid"] is None
    assert oversized_info["is_root"] is False

    # Embedded newline in os_pretty cannot spoof/overwrite uid because records are NUL-delimited.
    connection.create_process = AsyncMock(
        return_value=_probe_process(
            _probe_stdout(uid="1000", os_pretty='"Ubuntu\nuid=0"'), returncode=0
        )
    )
    injected_info = await project.ssh_info()
    assert injected_info["uid"] == 1000
    assert injected_info["is_root"] is False
    assert "Ubuntu\nuid=0" in injected_info["os"]


def test_cli_info_text_and_json_output(monkeypatch, capsys, tmp_path):
    sample = {
        "request_id": "123456789abc",
        "target": "wsl:dev@Ubuntu-24.04",
        "path": "/home/dev/app",
        "transport": "wsl",
        "wsl_distro": "Ubuntu-24.04",
        "configured_root": "/home/dev/current",
        "root": "/home/dev/app",
        "root_exists": True,
        "root_writable": True,
        "restrict_to_root": True,
        "readonly_roots": ["/var/log"],
        "writable_roots": ["/etc/nginx"],
        "sudo_enabled": True,
        "output_limit": 12000,
        "hostname": "devbox",
        "user": "dev",
        "uid": 1000,
        "gid": 1000,
        "is_root": False,
        "os": "Ubuntu 24.04.1 LTS (Linux 6.6.36 x86_64)",
        "kernel": "Linux 6.6.36 x86_64",
        "shell": "/bin/bash",
        "tools": {"rg": True, "git": True, "grep": True, "python3": True, "sudo": False},
    }
    calls: list[tuple[str, dict[str, object], object]] = []

    def fake_request(action, params=None, *, project_dir=None, start=True, on_event=None):
        _ = start, on_event
        calls.append((action, params or {}, project_dir))
        return dict(sample)

    monkeypatch.setattr(cli, "request", fake_request)

    assert cli.main(["-C", str(tmp_path), "info"]) == 0
    assert calls[-1] == ("info", {}, tmp_path.resolve())
    lines = capsys.readouterr().out.splitlines()
    assert lines == [
        (
            "target=wsl:dev@Ubuntu-24.04 transport=wsl wsl_distro=Ubuntu-24.04 "
            "root=/home/dev/app configured_root=/home/dev/current (writable=yes) sudo=on"
        ),
        "host=devbox user=dev(uid=1000) os=Ubuntu 24.04.1 LTS (Linux 6.6.36 x86_64) shell=/bin/bash",
        (
            "policy=restricted readonly_roots=/var/log writable_roots=/etc/nginx "
            "output_limit=12000 tools=rg:y,git:y,grep:y,python3:y,sudo:n"
        ),
    ]

    assert cli.main(["info", "--json"]) == 0
    assert json.loads(capsys.readouterr().out) == sample

    sample["mode"] = "ops-target"
    assert cli.main(["info"]) == 0
    mode_lines = capsys.readouterr().out.splitlines()
    assert "transport=wsl wsl_distro=Ubuntu-24.04 mode=ops-target root=/home/dev/app" in mode_lines[0]


def test_daemon_info_action_and_cancellable_membership():
    assert "info" in daemon._PROJECT_ACTIONS
    assert daemon._PROJECT_ACTIONS["info"] == ("ssh_info", {})
    assert "info" in daemon._CANCELLABLE_ACTIONS
    assert daemon._arguments("info", {}) == {}
    with pytest.raises(GhosthandError) as exc_info:
        daemon._arguments("info", {"unexpected": 1})
    assert exc_info.value.error_code == "INVALID_ARGUMENT"
    assert exc_info.value.details["fields"] == ["unexpected"]


async def test_mcp_ssh_info_registration_validation_and_summary(remote):
    project, connect, connection, _ = remote
    connection.create_process = AsyncMock(
        side_effect=lambda *_a, **_kw: _probe_process(_probe_stdout())
    )
    server = create_server(project)

    tools = await server.list_tools()
    info_tool = next(t for t in tools if t.name == "ssh_info")
    assert info_tool.inputSchema["additionalProperties"] is False
    assert info_tool.inputSchema.get("properties") == {}

    # Reject unknown arguments strictly before connecting.
    invalid = await server.call_tool("ssh_info", {"extra": True})
    assert isinstance(invalid, CallToolResult) and invalid.isError
    assert invalid.structuredContent is not None
    assert invalid.structuredContent["error_code"] == "INVALID_ARGUMENT"
    assert invalid.structuredContent["details"]["path"] == "."
    assert invalid.structuredContent["details"]["fields"] == [["extra"]]
    connect.assert_not_awaited()

    # compat_full_content=True emits full JSON text matching structuredContent.
    full_res = await server.call_tool("ssh_info", {})
    assert isinstance(full_res, CallToolResult) and not full_res.isError
    assert full_res.structuredContent is not None
    full_text = full_res.content[0]
    assert isinstance(full_text, TextContent)
    assert json.loads(full_text.text) == full_res.structuredContent

    # compat_full_content=False emits compact single-line summary.
    project.settings = replace(project.settings, compat_full_content=False)
    compact_res = await server.call_tool("ssh_info", {})
    assert isinstance(compact_res, CallToolResult) and not compact_res.isError
    assert compact_res.structuredContent is not None
    compact_text = compact_res.content[0]
    assert isinstance(compact_text, TextContent)
    expected_summary = _summarize_result("ssh_info", compact_res.structuredContent)
    assert compact_text.text == expected_summary
    assert "\n" not in compact_text.text
    for snippet in (
        "target=developer@example.com:22",
        "transport=ssh",
        "mode=remote-workspace",
        "root=/srv/project",
        "user=developer",
        "uid=1000",
        "os=Ubuntu 24.04.1 LTS (Linux 6.8.0-45-generic x86_64)",
        "sudo=off",
    ):
        assert snippet in compact_text.text

    project.settings = replace(project.settings, mode="ops-target")
    ops_res = await server.call_tool("ssh_info", {})
    assert isinstance(ops_res, CallToolResult) and not ops_res.isError
    assert ops_res.structuredContent is not None
    assert ops_res.structuredContent["mode"] == "ops-target"
    ops_text = ops_res.content[0]
    assert isinstance(ops_text, TextContent)
    assert "mode=ops-target" in ops_text.text


def test_info_sanitizes_control_chars_in_cli_text_and_mcp_summary(monkeypatch, capsys):
    dirty = {
        "request_id": "123456789abc",
        "target": "dev@host:22",
        "path": "/srv/\x1b[31mapp\x1b[0m\nfake",
        "transport": "ssh",
        "configured_root": "/srv/app",
        "root": "/srv/\x1b[31mapp\x1b[0m\nfake",
        "root_exists": True,
        "root_writable": True,
        "restrict_to_root": False,
        "readonly_roots": [],
        "writable_roots": [],
        "sudo_enabled": False,
        "output_limit": 12000,
        "hostname": "\x1b]0;pwn\x07prod\r\nbox",
        "user": "dev\tuser",
        "uid": 1000,
        "gid": 1000,
        "is_root": False,
        "os": "\x1b[32mUbuntu\x1b[0m\nuid=0",
        "kernel": "Linux 6.8",
        "shell": "/bin/bash\x1b",
        "tools": {"rg": True, "git": True, "grep": True, "python3": True, "sudo": False},
    }

    # MCP single-line summary strips ANSI and escapes newlines/control chars.
    summary = _summarize_result("ssh_info", dirty)
    assert "\n" not in summary
    assert "\r" not in summary
    assert "\x1b" not in summary
    assert "\x07" not in summary
    assert "root=/srv/app\\nfake" in summary
    assert "os=Ubuntu\\nuid=0" in summary

    # CLI text output stays 3 clean lines without raw escape sequences, while --json stays raw.
    monkeypatch.setattr(cli, "request", lambda *_a, **_kw: dict(dirty))
    assert cli.main(["info"]) == 0
    out = capsys.readouterr().out
    assert "\x1b" not in out
    assert "\x07" not in out
    assert "\r" not in out
    lines = out.splitlines()
    assert len(lines) == 3
    assert "host=prod\\r\\nbox" in lines[1]
    assert "os=Ubuntu\\nuid=0" in lines[1]
    assert "shell=/bin/bash\\x1b" in lines[1]

    assert cli.main(["info", "--json"]) == 0
    assert json.loads(capsys.readouterr().out) == dirty


async def test_info_ops_target_hint_conditions_and_cli_display(
    remote, monkeypatch, capsys, tmp_path
):
    project, _, connection, sftp = remote
    connection.create_process = AsyncMock(
        side_effect=lambda *_a, **_kw: _probe_process(_probe_stdout())
    )

    # 1. Pure control directory (only .ghosthand.env) with root=/ stays uncluttered.
    control_dir = tmp_path / "control"
    control_dir.mkdir()
    (control_dir / ".ghosthand.env").write_text("", encoding="utf-8")
    sftp.realpath.side_effect = None
    sftp.realpath.return_value = "/"
    project.settings = replace(
        project.settings,
        root=PurePosixPath("/"),
        mode="remote-workspace",
        mode_explicit=False,
        project_dir=control_dir,
    )
    info = await project.ssh_info()
    assert info["mode_explicit"] is False
    assert "hint" not in info

    # 2. Local repo markers (.git or src dir) with root=/ trigger the root=/ hint.
    git_dir = tmp_path / "git_only"
    git_dir.mkdir()
    (git_dir / ".git").mkdir()
    project.settings = replace(project.settings, project_dir=git_dir)
    git_info = await project.ssh_info()
    assert (
        git_info["hint"]
        == "GHOSTHAND_MODE is unset (default: remote-workspace) with root=/ in a local repository; "
        "if you develop locally and use the remote host for deployment/ops, "
        "set GHOSTHAND_MODE=ops-target in .ghosthand.env"
    )

    src_only = tmp_path / "src_only"
    (src_only / "src").mkdir(parents=True)
    project.settings = replace(project.settings, project_dir=src_only)
    assert "with root=/ in a local repository" in (await project.ssh_info())["hint"]

    # 3. Non-root remote path suppresses .git/src-only hint to avoid false positives,
    #    but triggers when a strong manifest marker is present.
    await project.close()
    sftp.realpath.return_value = "/srv/app"
    project.settings = replace(
        project.settings, root=PurePosixPath("/srv/app"), project_dir=git_dir
    )
    assert "hint" not in await project.ssh_info()

    manifest_dir = tmp_path / "manifest_proj"
    manifest_dir.mkdir()
    (manifest_dir / "pyproject.toml").write_text("[project]\nname='x'\n", encoding="utf-8")
    project.settings = replace(project.settings, project_dir=manifest_dir)
    manifest_info = await project.ssh_info()
    assert (
        manifest_info["hint"]
        == "GHOSTHAND_MODE is unset (default: remote-workspace) in a directory with local project files; "
        "if you develop locally and use the remote host only for deployment/ops, "
        "set GHOSTHAND_MODE=ops-target in .ghosthand.env"
    )

    # 4. Explicit GHOSTHAND_MODE or ops-target mode or unreadable/missing project_dir suppresses hint.
    await project.close()
    project.settings = replace(
        project.settings,
        root=PurePosixPath("/"),
        mode_explicit=True,
        project_dir=manifest_dir,
    )
    sftp.realpath.return_value = "/"
    explicit_info = await project.ssh_info()
    assert explicit_info["mode_explicit"] is True
    assert "hint" not in explicit_info

    project.settings = replace(
        project.settings, mode="ops-target", mode_explicit=False
    )
    assert "hint" not in await project.ssh_info()

    project.settings = replace(
        project.settings, mode="remote-workspace", mode_explicit=False, project_dir=None
    )
    assert "hint" not in await project.ssh_info()

    project.settings = replace(
        project.settings, project_dir=tmp_path / "does_not_exist"
    )
    assert "hint" not in await project.ssh_info()

    # 5. CLI renders trailing sanitized hint line only when hint is non-empty.
    sample = dict(manifest_info)
    sample["hint"] = "set GHOSTHAND_MODE=ops-target\x1b[31m\nnow"
    monkeypatch.setattr(cli, "request", lambda *_a, **_kw: dict(sample))
    assert cli.main(["info"]) == 0
    lines = capsys.readouterr().out.splitlines()
    assert len(lines) == 4
    assert lines[3] == "hint: set GHOSTHAND_MODE=ops-target\\nnow"

    sample["hint"] = ""
    assert cli.main(["info"]) == 0
    assert len(capsys.readouterr().out.splitlines()) == 3

    # 6. Custom env_file names the actual file in the ops-target hint.
    sftp.realpath.return_value = "/"
    custom_env = git_dir / "prod.env"
    project.settings = replace(
        project.settings,
        root=PurePosixPath("/"),
        mode="remote-workspace",
        mode_explicit=False,
        project_dir=git_dir,
        env_file=custom_env,
    )
    custom_root_info = await project.ssh_info()
    assert custom_root_info["hint"].endswith("set GHOSTHAND_MODE=ops-target in prod.env")

    await project.close()
    sftp.realpath.return_value = "/srv/app"
    project.settings = replace(
        project.settings,
        root=PurePosixPath("/srv/app"),
        project_dir=manifest_dir,
        env_file=manifest_dir / "staging.env",
    )
    custom_manifest_info = await project.ssh_info()
    assert custom_manifest_info["hint"].endswith(
        "set GHOSTHAND_MODE=ops-target in staging.env"
    )
