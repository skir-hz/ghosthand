# pyright: standard
import asyncio
import json
import os
from pathlib import PurePosixPath
from unittest.mock import Mock

import pytest

from ghosthand.errors import GhosthandError
from ghosthand.project import SSHProject
from ghosthand.settings import (
    OUTPUT_LIMIT,
    Settings,
    config_fingerprint,
    file_fingerprint,
    find_project_dir,
)


def test_command_blacklist_precedence(project_env, monkeypatch):
    monkeypatch.setenv("SSH_HOST", "example.invalid")
    monkeypatch.setenv("SSH_USER", "tester")
    monkeypatch.setenv("REMOTE_PROJECT_ROOT", "/srv/project")
    assert Settings.from_env().command_blacklist == ()
    (project_env / ".env").write_text("""SSH_COMMAND_BLACKLIST='["a{2,4}"]'""")
    (rule,) = Settings.from_env().command_blacklist
    assert rule.search("prefix aaa")
    (project_env / ".ghosthand.env").write_text("SSH_COMMAND_BLACKLIST=")
    assert Settings.from_env().command_blacklist == ()
    monkeypatch.setenv("SSH_COMMAND_BLACKLIST", '["process"]')
    assert Settings.from_env().command_blacklist[0].pattern == "process"


@pytest.mark.parametrize(
    "raw",
    ["private[", '"private"', '["private",0]', '["private",""]', '["(?P<private>"]'],
)
def test_invalid_command_blacklist(project_env, monkeypatch, raw):
    monkeypatch.setenv("SSH_HOST", "example.invalid")
    monkeypatch.setenv("SSH_USER", "tester")
    monkeypatch.setenv("REMOTE_PROJECT_ROOT", "/srv/project")
    monkeypatch.setenv("SSH_COMMAND_BLACKLIST", raw)
    with pytest.raises(GhosthandError) as error:
        Settings.from_env()
    assert error.value.error_code == "CONFIG_INVALID"
    assert "private" not in json.dumps(error.value.payload())


async def test_settings_merge_project_files_and_process_env(project_env, monkeypatch):
    with pytest.raises(ValueError) as exc_info:
        Settings.from_env()
    message = str(exc_info.value)
    assert "SSH_HOST" in message
    assert "SSH_USER" in message
    assert "REMOTE_PROJECT_ROOT" in message
    assert ".ghosthand.env" in message

    (project_env / ".ghosthand.env").write_text(
        "SSH_HOST=project.example\nSSH_USER=project-user\nSSH_PASSWORD=\nSSH_PORT=\n",
        encoding="utf-8",
    )
    (project_env / ".env").write_text(
        "SSH_HOST=fallback.example\nSSH_USER=fallback-user\nSSH_PASSWORD=fallback\n"
        "REMOTE_PROJECT_ROOT=/fallback\nSSH_PORT=2222\n",
        encoding="utf-8",
    )
    monkeypatch.setenv("SSH_HOST", "")
    monkeypatch.setenv("SSH_USER", "process-user")

    settings = Settings.from_env()
    assert OUTPUT_LIMIT == 12_000
    assert settings.output_limit == 12_000
    assert settings.host == "project.example"
    assert settings.user == "process-user"
    assert settings.root == PurePosixPath("/fallback")
    assert settings.port == 22
    assert settings.password is None
    assert os.environ["SSH_HOST"] == ""
    assert "REMOTE_PROJECT_ROOT" not in os.environ

    monkeypatch.setenv("SSH_PORT", "2223")
    assert Settings.from_env().port == 2223


async def test_lazy_settings_retry_and_cache(project_env, monkeypatch, remote):
    _, connect, _, _ = remote
    load_settings = Mock(wraps=Settings.from_env)
    monkeypatch.setattr(Settings, "from_env", load_settings)
    project = SSHProject()
    load_settings.assert_not_called()

    with pytest.raises(
        GhosthandError, match="Missing required SSH configuration"
    ) as error:
        await project.ssh_exec("true")
    assert error.value.error_code == "CONFIG_MISSING"
    connect.assert_not_called()

    (project_env / ".ghosthand.env").write_text(
        "SSH_HOST=project.example\nSSH_USER=developer\nREMOTE_PROJECT_ROOT=/srv/project\n",
        encoding="utf-8",
    )
    await asyncio.gather(*(project.ssh_exec("true") for _ in range(4)))
    assert load_settings.call_count == 2
    connect.assert_awaited_once()


def test_wsl_settings_explicit_default_and_empty_override(project_env, monkeypatch):
    (project_env / ".env").write_text(
        "WSL_DISTRO=Ubuntu-22.04\nREMOTE_PROJECT_ROOT=/home/dev/app\n",
        encoding="utf-8",
    )
    settings = Settings.from_env()
    assert settings.is_wsl
    assert settings.output_limit == 12_000
    assert settings.wsl_distro == "Ubuntu-22.04"
    assert settings.wsl_user is None
    assert settings.target == "wsl:Ubuntu-22.04"
    assert settings.root == PurePosixPath("/home/dev/app")

    monkeypatch.setenv("WSL_DISTRO", "*")
    monkeypatch.setenv("WSL_USER", "alice")
    default_settings = Settings.from_env()
    assert default_settings.is_wsl
    assert default_settings.wsl_distro == "*"
    assert default_settings.wsl_user == "alice"
    assert default_settings.target == "wsl:alice@*"

    monkeypatch.delenv("WSL_DISTRO")
    monkeypatch.delenv("WSL_USER")
    (project_env / ".ghosthand.env").write_text(
        "WSL_DISTRO=\nSSH_HOST=ssh.example\nSSH_USER=dev\n",
        encoding="utf-8",
    )
    switched = Settings.from_env()
    assert not switched.is_wsl
    assert switched.wsl_distro is None
    assert switched.host == "ssh.example"
    assert switched.target == "dev@ssh.example:22"


def test_wsl_settings_ignores_ssh_credentials_and_keeps_shared_policies(
    project_env, monkeypatch
):
    monkeypatch.setenv("WSL_DISTRO", "Ubuntu-22.04")
    monkeypatch.setenv("REMOTE_PROJECT_ROOT", "/srv/project")
    monkeypatch.setenv("SSH_PORT", "not-an-int")
    monkeypatch.setenv("SSH_KEEPALIVE_INTERVAL", "-99")
    monkeypatch.setenv("SSH_KNOWN_HOSTS", "/nonexistent/known_hosts")
    monkeypatch.setenv("SSH_KEY_PATH", "/nonexistent/id_ed25519")
    monkeypatch.setenv("SSH_KEY_PASSPHRASE", "never-load-passphrase")
    monkeypatch.setenv("SSH_PASSWORD", "never-load-password")
    monkeypatch.setenv("SSH_COMMAND_BLACKLIST", '["rm -rf /"]')
    monkeypatch.setenv("SSH_MAX_CONCURRENT_EXEC", "6")
    monkeypatch.setenv("SSH_MAX_OUTPUT_CHARS", "5000")
    monkeypatch.setenv("SSH_TARGET_NAME", "local-wsl")
    monkeypatch.setenv("SSH_MCP_COMPAT_FULL_CONTENT", "false")

    settings = Settings.from_env()
    assert settings.is_wsl
    assert settings.key is None
    assert settings.key_passphrase is None
    assert settings.password is None
    assert settings.max_concurrent_exec == 6
    assert settings.output_limit == 5000
    assert settings.target == "local-wsl"
    assert settings.compat_full_content is False
    assert len(settings.command_blacklist) == 1


@pytest.mark.parametrize(
    ("extra_env", "expected_snippet"),
    [
        ({"SSH_HOST": "example.com"}, "SSH_HOST"),
        ({"SSH_HOST_ALIAS": "app"}, "SSH_HOST_ALIAS"),
        ({"SSH_USER": "dev"}, "WSL_USER"),
    ],
)
def test_wsl_settings_mutual_exclusion(
    project_env, monkeypatch, extra_env, expected_snippet
):
    monkeypatch.setenv("WSL_DISTRO", "Ubuntu-22.04")
    monkeypatch.setenv("REMOTE_PROJECT_ROOT", "/srv/project")
    for key, value in extra_env.items():
        monkeypatch.setenv(key, value)
    with pytest.raises(GhosthandError) as error:
        Settings.from_env()
    assert error.value.error_code == "CONFIG_INVALID"
    assert expected_snippet in str(error.value)


def test_wsl_user_without_distro_rejected(project_env, monkeypatch):
    monkeypatch.setenv("SSH_HOST", "example.com")
    monkeypatch.setenv("SSH_USER", "dev")
    monkeypatch.setenv("REMOTE_PROJECT_ROOT", "/srv/project")
    monkeypatch.setenv("WSL_USER", "alice")
    with pytest.raises(GhosthandError) as error:
        Settings.from_env()
    assert error.value.error_code == "CONFIG_INVALID"


@pytest.mark.parametrize(
    "bad_distro",
    [
        "-Ubuntu",
        "Ubuntu 22.04",
        "Ubuntu\t22",
        "Ubuntu\x07",
        "Ubuntu/22",
        "Ubuntu\\22",
        "Ubuntu:22",
        "Ubuntu*",
        "Ubuntu?",
        'Ubuntu"',
        "Ubuntu<22>",
        "Ubuntu|22",
    ],
)
def test_wsl_invalid_distro_names(project_env, monkeypatch, bad_distro):
    monkeypatch.setenv("WSL_DISTRO", bad_distro)
    monkeypatch.setenv("REMOTE_PROJECT_ROOT", "/srv/project")
    with pytest.raises(GhosthandError) as error:
        Settings.from_env()
    assert error.value.error_code == "CONFIG_INVALID"


@pytest.mark.parametrize(
    "bad_user",
    [
        "-root",
        "0user",
        "alice bob",
        "alice:root",
        "alice/bob",
        "alice\\bob",
        "a" * 65,
    ],
)
def test_wsl_invalid_user_names(project_env, monkeypatch, bad_user):
    monkeypatch.setenv("WSL_DISTRO", "Ubuntu-22.04")
    monkeypatch.setenv("WSL_USER", bad_user)
    monkeypatch.setenv("REMOTE_PROJECT_ROOT", "/srv/project")
    with pytest.raises(GhosthandError) as error:
        Settings.from_env()
    assert error.value.error_code == "CONFIG_INVALID"


@pytest.mark.parametrize(
    "bad_root",
    [
        r"D:\project",
        "D:/project",
        r"\\wsl.localhost\Ubuntu-22.04\home\dev",
    ],
)
def test_wsl_rejects_windows_root_with_clear_hint(project_env, monkeypatch, bad_root):
    monkeypatch.setenv("WSL_DISTRO", "Ubuntu-22.04")
    monkeypatch.setenv("REMOTE_PROJECT_ROOT", bad_root)
    with pytest.raises(GhosthandError) as error:
        Settings.from_env()
    assert error.value.error_code == "CONFIG_INVALID"
    assert "WSL" in str(error.value)


def test_wsl_missing_root_reports_config_missing(project_env, monkeypatch):
    monkeypatch.setenv("WSL_DISTRO", "Ubuntu-22.04")
    with pytest.raises(GhosthandError) as error:
        Settings.from_env()
    assert error.value.error_code == "CONFIG_MISSING"
    assert "REMOTE_PROJECT_ROOT" in str(error.value)


def test_compat_full_content_default_and_values(project_env, monkeypatch):
    monkeypatch.setenv("SSH_HOST", "example.invalid")
    monkeypatch.setenv("SSH_USER", "tester")
    monkeypatch.setenv("REMOTE_PROJECT_ROOT", "/srv/project")
    assert Settings.from_env().compat_full_content is True

    for raw in ("0", "false", "FALSE", "no", "off", " False "):
        monkeypatch.setenv("SSH_MCP_COMPAT_FULL_CONTENT", raw)
        assert Settings.from_env().compat_full_content is False

    for raw in ("1", "true", "TRUE", "yes", "on", ""):
        monkeypatch.setenv("SSH_MCP_COMPAT_FULL_CONTENT", raw)
        assert Settings.from_env().compat_full_content is True

    monkeypatch.delenv("SSH_MCP_COMPAT_FULL_CONTENT")
    (project_env / ".env").write_text("SSH_MCP_COMPAT_FULL_CONTENT=0\n")
    assert Settings.from_env().compat_full_content is False
    (project_env / ".ghosthand.env").write_text("SSH_MCP_COMPAT_FULL_CONTENT=\n")
    assert Settings.from_env().compat_full_content is True

    monkeypatch.setenv("SSH_MCP_COMPAT_FULL_CONTENT", "maybe")
    with pytest.raises(GhosthandError) as error:
        Settings.from_env()
    assert error.value.error_code == "CONFIG_INVALID"


def test_upward_project_search_and_fallback(project_env, monkeypatch):
    nested = project_env / "a" / "b"
    nested.mkdir(parents=True)
    assert find_project_dir(nested) == nested.resolve()
    (project_env / ".env").write_text("SSH_HOST=env-only\n")
    # .env alone does not mark a project root, so the search falls back to the start dir.
    assert find_project_dir(nested) == nested.resolve()
    (project_env / ".ghosthand.env").write_text(
        "SSH_HOST=upper.example\nSSH_USER=dev\nREMOTE_PROJECT_ROOT=/srv/app\n"
    )
    assert find_project_dir(nested) == project_env.resolve()
    monkeypatch.chdir(nested)
    assert find_project_dir() == project_env.resolve()
    settings = Settings.from_env()
    assert (settings.host, settings.root) == ("upper.example", PurePosixPath("/srv/app"))
    (nested / ".ghosthand.env").write_text(
        "SSH_HOST=inner.example\nSSH_USER=dev\nREMOTE_PROJECT_ROOT=/srv/inner\n"
    )
    assert Settings.from_env(nested).host == "inner.example"


def test_process_env_can_be_ignored(project_env, monkeypatch):
    (project_env / ".ghosthand.env").write_text(
        "SSH_HOST=file.example\nSSH_USER=dev\nREMOTE_PROJECT_ROOT=/srv/app\n"
    )
    monkeypatch.setenv("SSH_HOST", "env.example")
    assert Settings.from_env(project_env).host == "env.example"
    assert Settings.from_env(project_env, process_env=False).host == "file.example"


def test_config_fingerprint_tracks_dotenv_edits(project_env):
    assert config_fingerprint(project_env) == (None, None)
    env_file = project_env / ".ghosthand.env"
    env_file.write_text("SSH_HOST=a\n")
    first = config_fingerprint(project_env)
    assert first[0] is not None and first[1] is None
    env_file.write_text("SSH_HOST=longer\n")
    assert config_fingerprint(project_env) != first
    stat = env_file.stat()
    os.utime(env_file, ns=(stat.st_atime_ns, stat.st_mtime_ns + 1_000_000_000))
    assert file_fingerprint(env_file) == (stat.st_mtime_ns + 1_000_000_000, stat.st_size)
    (project_env / ".env").write_text("X=1\n")
    assert config_fingerprint(project_env)[1] is not None


def test_readonly_roots_ssh_and_wsl_precedence(project_env, monkeypatch):
    monkeypatch.setenv("SSH_HOST", "example.invalid")
    monkeypatch.setenv("SSH_USER", "tester")
    monkeypatch.setenv("REMOTE_PROJECT_ROOT", "/srv/project")
    assert Settings.from_env().readonly_roots == ()

    (project_env / ".env").write_text(
        'SSH_READONLY_ROOTS=\'["/var/log", "/etc/nginx/"]\'\n',
        encoding="utf-8",
    )
    assert Settings.from_env().readonly_roots == (
        PurePosixPath("/var/log"),
        PurePosixPath("/etc/nginx"),
    )

    (project_env / ".ghosthand.env").write_text(
        "SSH_READONLY_ROOTS=\n",
        encoding="utf-8",
    )
    assert Settings.from_env().readonly_roots == ()

    monkeypatch.setenv("SSH_READONLY_ROOTS", '["/opt/logs"]')
    assert Settings.from_env().readonly_roots == (PurePosixPath("/opt/logs"),)

    monkeypatch.delenv("SSH_HOST")
    monkeypatch.delenv("SSH_USER")
    monkeypatch.setenv("WSL_DISTRO", "Ubuntu-22.04")
    monkeypatch.setenv("SSH_READONLY_ROOTS", '["/var/log", "/etc/systemd"]')
    wsl_settings = Settings.from_env()
    assert wsl_settings.is_wsl
    assert wsl_settings.readonly_roots == (
        PurePosixPath("/var/log"),
        PurePosixPath("/etc/systemd"),
    )


@pytest.mark.parametrize(
    "raw",
    [
        "not-json[",
        '"/private/log"',
        '{"root": "/private/log"}',
        '["/var/log", 123]',
        '[""]',
        '[" /var/log"]',
        '["private/relative"]',
        '["./private"]',
        '["/var/log/../private"]',
        '["/private/.."]',
        '["/private\\\\log"]',
        '["/private\\u0000log"]',
    ],
)
def test_invalid_readonly_roots_rejected(project_env, monkeypatch, raw):
    monkeypatch.setenv("SSH_HOST", "example.invalid")
    monkeypatch.setenv("SSH_USER", "tester")
    monkeypatch.setenv("REMOTE_PROJECT_ROOT", "/srv/project")
    monkeypatch.setenv("SSH_READONLY_ROOTS", raw)
    with pytest.raises(GhosthandError) as error:
        Settings.from_env()
    assert error.value.error_code == "CONFIG_INVALID"
    assert "SSH_READONLY_ROOTS" in str(error.value)
    assert "private" not in json.dumps(error.value.payload())


def test_writable_roots_restrict_to_root_and_properties(project_env, monkeypatch):
    monkeypatch.setenv("SSH_HOST", "example.invalid")
    monkeypatch.setenv("SSH_USER", "tester")
    monkeypatch.setenv("REMOTE_PROJECT_ROOT", "/srv/project")

    default = Settings.from_env()
    assert default.writable_roots == ()
    assert default.restrict_to_root is False
    assert default.effective_restrict_to_root is False
    assert default.all_read_roots == ()

    # Precedence for SSH_WRITABLE_ROOTS across .env, .ghosthand.env, and process env.
    (project_env / ".env").write_text(
        'SSH_WRITABLE_ROOTS=\'["/var/app", "/opt/data/"]\'\n',
        encoding="utf-8",
    )
    from_dotenv = Settings.from_env()
    assert from_dotenv.writable_roots == (
        PurePosixPath("/var/app"),
        PurePosixPath("/opt/data"),
    )
    assert from_dotenv.restrict_to_root is False
    assert from_dotenv.effective_restrict_to_root is True
    assert from_dotenv.all_read_roots == from_dotenv.writable_roots

    (project_env / ".ghosthand.env").write_text(
        "SSH_WRITABLE_ROOTS=\n",
        encoding="utf-8",
    )
    cleared = Settings.from_env()
    assert cleared.writable_roots == ()
    assert cleared.effective_restrict_to_root is False

    monkeypatch.setenv("SSH_READONLY_ROOTS", '["/var/log"]')
    monkeypatch.setenv("SSH_WRITABLE_ROOTS", '["/srv/deploy"]')
    combined = Settings.from_env()
    assert combined.effective_restrict_to_root is True
    assert combined.all_read_roots == (
        PurePosixPath("/var/log"),
        PurePosixPath("/srv/deploy"),
    )

    # Explicit SSH_RESTRICT_TO_ROOT values in SSH and WSL modes.
    monkeypatch.delenv("SSH_READONLY_ROOTS")
    monkeypatch.delenv("SSH_WRITABLE_ROOTS")
    for raw in ("1", "true", "TRUE", "yes", "on", " True "):
        monkeypatch.setenv("SSH_RESTRICT_TO_ROOT", raw)
        cfg = Settings.from_env()
        assert cfg.restrict_to_root is True
        assert cfg.effective_restrict_to_root is True

    for raw in ("0", "false", "FALSE", "no", "off", ""):
        monkeypatch.setenv("SSH_RESTRICT_TO_ROOT", raw)
        cfg = Settings.from_env()
        assert cfg.restrict_to_root is False
        assert cfg.effective_restrict_to_root is False

    # WSL branch propagates writable_roots and restrict_to_root.
    monkeypatch.delenv("SSH_HOST")
    monkeypatch.delenv("SSH_USER")
    monkeypatch.setenv("WSL_DISTRO", "Ubuntu-22.04")
    monkeypatch.setenv("SSH_WRITABLE_ROOTS", '["/opt/wsl-write"]')
    monkeypatch.setenv("SSH_RESTRICT_TO_ROOT", "1")
    wsl_cfg = Settings.from_env()
    assert wsl_cfg.is_wsl
    assert wsl_cfg.writable_roots == (PurePosixPath("/opt/wsl-write"),)
    assert wsl_cfg.restrict_to_root is True
    assert wsl_cfg.effective_restrict_to_root is True


@pytest.mark.parametrize(
    "raw",
    [
        "not-json[",
        '"/private/dir"',
        '["/var/app", 123]',
        '[""]',
        '["private/relative"]',
        '["/var/app/../private"]',
        '["/private\\\\dir"]',
        '["/private\\u0000dir"]',
    ],
)
def test_invalid_writable_roots_rejected(project_env, monkeypatch, raw):
    monkeypatch.setenv("SSH_HOST", "example.invalid")
    monkeypatch.setenv("SSH_USER", "tester")
    monkeypatch.setenv("REMOTE_PROJECT_ROOT", "/srv/project")
    monkeypatch.setenv("SSH_WRITABLE_ROOTS", raw)
    with pytest.raises(GhosthandError) as error:
        Settings.from_env()
    assert error.value.error_code == "CONFIG_INVALID"
    assert "SSH_WRITABLE_ROOTS" in str(error.value)
    assert "private" not in json.dumps(error.value.payload())


@pytest.mark.parametrize("raw", ["maybe", "2", "truthy"])
def test_invalid_restrict_to_root_rejected(project_env, monkeypatch, raw):
    monkeypatch.setenv("SSH_HOST", "example.invalid")
    monkeypatch.setenv("SSH_USER", "tester")
    monkeypatch.setenv("REMOTE_PROJECT_ROOT", "/srv/project")
    monkeypatch.setenv("SSH_RESTRICT_TO_ROOT", raw)
    with pytest.raises(GhosthandError) as error:
        Settings.from_env()
    assert error.value.error_code == "CONFIG_INVALID"
    assert "SSH_RESTRICT_TO_ROOT" in str(error.value)


@pytest.mark.parametrize("false_raw", ["0", "false", "no", "off"])
@pytest.mark.parametrize(
    "allowlist_var", ["SSH_READONLY_ROOTS", "SSH_WRITABLE_ROOTS"]
)
def test_restrict_to_root_false_contradicts_allowlists(
    project_env, monkeypatch, false_raw, allowlist_var
):
    monkeypatch.setenv("SSH_HOST", "example.invalid")
    monkeypatch.setenv("SSH_USER", "tester")
    monkeypatch.setenv("REMOTE_PROJECT_ROOT", "/srv/project")
    monkeypatch.setenv("SSH_RESTRICT_TO_ROOT", false_raw)
    monkeypatch.setenv(allowlist_var, '["/var/log"]')
    with pytest.raises(GhosthandError) as error:
        Settings.from_env()
    assert error.value.error_code == "CONFIG_INVALID"
    assert (
        "SSH_RESTRICT_TO_ROOT=0 cannot be combined with SSH_READONLY_ROOTS or SSH_WRITABLE_ROOTS"
        in str(error.value)
    )


def test_ghosthand_mode_default_precedence_and_validation(project_env, monkeypatch):
    monkeypatch.setenv("SSH_HOST", "example.invalid")
    monkeypatch.setenv("SSH_USER", "tester")
    monkeypatch.setenv("REMOTE_PROJECT_ROOT", "/srv/project")
    default_cfg = Settings.from_env()
    assert default_cfg.mode == "remote-workspace"
    assert default_cfg.mode_explicit is False
    assert default_cfg.project_dir == project_env.resolve()

    (project_env / ".env").write_text("GHOSTHAND_MODE=ops-target\n", encoding="utf-8")
    env_cfg = Settings.from_env()
    assert env_cfg.mode == "ops-target"
    assert env_cfg.mode_explicit is True
    assert env_cfg.project_dir == project_env.resolve()

    # Empty override in .ghosthand.env clears .env back to default remote-workspace.
    (project_env / ".ghosthand.env").write_text("GHOSTHAND_MODE=\n", encoding="utf-8")
    cleared_cfg = Settings.from_env()
    assert cleared_cfg.mode == "remote-workspace"
    assert cleared_cfg.mode_explicit is False

    # Case and whitespace insensitivity across process env and WSL mode.
    for raw, expected in (
        (" OPS-TARGET ", "ops-target"),
        ("Remote-Workspace", "remote-workspace"),
        ("  remote-workspace\t", "remote-workspace"),
    ):
        monkeypatch.setenv("GHOSTHAND_MODE", raw)
        parsed_cfg = Settings.from_env()
        assert parsed_cfg.mode == expected
        assert parsed_cfg.mode_explicit is True

    monkeypatch.delenv("SSH_HOST")
    monkeypatch.delenv("SSH_USER")
    monkeypatch.setenv("WSL_DISTRO", "Ubuntu-22.04")
    monkeypatch.setenv("GHOSTHAND_MODE", "ops-target")
    wsl_cfg = Settings.from_env()
    assert wsl_cfg.is_wsl
    assert wsl_cfg.mode == "ops-target"
    assert wsl_cfg.mode_explicit is True
    assert wsl_cfg.project_dir == project_env.resolve()

    monkeypatch.delenv("GHOSTHAND_MODE")
    wsl_unset = Settings.from_env()
    assert wsl_unset.is_wsl
    assert wsl_unset.mode == "remote-workspace"
    assert wsl_unset.mode_explicit is False
    assert wsl_unset.project_dir == project_env.resolve()

    for bad_mode in ("local", "hybrid", "private-secret-mode"):
        monkeypatch.setenv("GHOSTHAND_MODE", bad_mode)
        with pytest.raises(GhosthandError) as error:
            Settings.from_env()
        assert error.value.error_code == "CONFIG_INVALID"
        assert (
            str(error.value)
            == "GHOSTHAND_MODE must be 'remote-workspace' or 'ops-target'"
        )
        assert "private" not in json.dumps(error.value.payload())


def test_from_env_explicit_env_file_ssh_wsl_isolation_and_errors(project_env, monkeypatch):
    # Sibling .ghosthand.env and .env must NEVER bleed through when env_file is specified.
    (project_env / ".ghosthand.env").write_text(
        "SSH_HOST=sibling.example\nSSH_USER=sibling\nREMOTE_PROJECT_ROOT=/srv/sibling\n"
        "SSH_TARGET_NAME=sibling-target\n",
        encoding="utf-8",
    )
    (project_env / ".env").write_text(
        "SSH_PORT=2299\nSSH_TARGET_NAME=dot-env-target\n",
        encoding="utf-8",
    )

    ssh_file = project_env / "prod.env"
    ssh_file.write_text(
        "SSH_HOST=prod.example\nSSH_USER=deploy\nREMOTE_PROJECT_ROOT=/srv/prod\n",
        encoding="utf-8",
    )
    ssh_cfg = Settings.from_env(project_env, process_env=False, env_file=ssh_file)
    assert not ssh_cfg.is_wsl
    assert ssh_cfg.host == "prod.example"
    assert ssh_cfg.user == "deploy"
    assert ssh_cfg.port == 22
    assert ssh_cfg.target_name is None
    assert ssh_cfg.root == PurePosixPath("/srv/prod")
    assert ssh_cfg.project_dir == project_env.resolve()
    assert ssh_cfg.env_file == ssh_file.resolve()

    # Partial env_file must NOT borrow missing keys from sibling .ghosthand.env or .env.
    partial_file = project_env / "partial.env"
    partial_file.write_text("SSH_HOST=only-host.example\n", encoding="utf-8")
    with pytest.raises(GhosthandError) as partial_err:
        Settings.from_env(project_env, process_env=False, env_file=partial_file)
    assert partial_err.value.error_code == "CONFIG_MISSING"
    assert str(partial_file.resolve()) in str(partial_err.value)
    assert "CLI daemon ignores process environment variables" in str(partial_err.value)
    assert "via environment variables" not in str(partial_err.value)

    # WSL env_file loads cleanly and records env_file + project_dir.
    wsl_file = project_env / "wsl.env"
    wsl_file.write_text(
        "WSL_DISTRO=Ubuntu-22.04\nWSL_USER=dev\nREMOTE_PROJECT_ROOT=/home/dev/app\n",
        encoding="utf-8",
    )
    wsl_cfg = Settings.from_env(project_env, process_env=False, env_file=wsl_file)
    assert wsl_cfg.is_wsl
    assert wsl_cfg.wsl_distro == "Ubuntu-22.04"
    assert wsl_cfg.wsl_user == "dev"
    assert wsl_cfg.root == PurePosixPath("/home/dev/app")
    assert wsl_cfg.project_dir == project_env.resolve()
    assert wsl_cfg.env_file == wsl_file.resolve()

    # Missing file -> CONFIG_MISSING.
    missing = project_env / "missing.env"
    with pytest.raises(GhosthandError) as missing_err:
        Settings.from_env(project_env, process_env=False, env_file=missing)
    assert missing_err.value.error_code == "CONFIG_MISSING"
    assert str(missing.resolve()) in str(missing_err.value)

    # Directory -> CONFIG_INVALID.
    sub = project_env / "subdir"
    sub.mkdir()
    with pytest.raises(GhosthandError) as dir_err:
        Settings.from_env(project_env, process_env=False, env_file=sub)
    assert dir_err.value.error_code == "CONFIG_INVALID"
    assert "not a regular file" in str(dir_err.value)

    # Non-UTF-8 file -> CONFIG_INVALID.
    bad_utf8 = project_env / "bad.env"
    bad_utf8.write_bytes(b"\xff\xfeSSH_HOST=x\n")
    with pytest.raises(GhosthandError) as utf8_err:
        Settings.from_env(project_env, process_env=False, env_file=bad_utf8)
    assert utf8_err.value.error_code == "CONFIG_INVALID"
    assert "bad.env" in str(utf8_err.value)

    # config_fingerprint with env_file tracks only that file.
    fp_prod_1 = config_fingerprint(project_env, env_file=ssh_file)
    assert len(fp_prod_1) == 1 and fp_prod_1[0] is not None
    (project_env / ".ghosthand.env").write_text("SSH_HOST=changed-sibling\n", encoding="utf-8")
    assert config_fingerprint(project_env, env_file=ssh_file) == fp_prod_1
    ssh_file.write_text(
        "SSH_HOST=prod-v2.example\nSSH_USER=deploy\nREMOTE_PROJECT_ROOT=/srv/prod\n",
        encoding="utf-8",
    )
    assert config_fingerprint(project_env, env_file=ssh_file) != fp_prod_1


def test_config_missing_messages_differ_by_process_env_and_env_file(project_env, monkeypatch):
    # 1. process_env=False, env_file=None (CLI daemon default) -> SSH & WSL
    with pytest.raises(GhosthandError) as ssh_cli_err:
        Settings.from_env(project_env, process_env=False)
    assert ssh_cli_err.value.error_code == "CONFIG_MISSING"
    ssh_cli_msg = str(ssh_cli_err.value)
    assert "via environment variables" not in ssh_cli_msg
    assert "--env-file <path>" in ssh_cli_msg
    assert "CLI daemon ignores process environment variables" in ssh_cli_msg

    (project_env / ".ghosthand.env").write_text("WSL_DISTRO=Ubuntu-22.04\n", encoding="utf-8")
    with pytest.raises(GhosthandError) as wsl_cli_err:
        Settings.from_env(project_env, process_env=False)
    assert wsl_cli_err.value.error_code == "CONFIG_MISSING"
    wsl_cli_msg = str(wsl_cli_err.value)
    assert "via environment variables" not in wsl_cli_msg
    assert "--env-file <path>" in wsl_cli_msg
    assert "CLI daemon ignores process environment variables" in wsl_cli_msg

    # 2. process_env=True, env_file=None (MCP server) -> keeps env vars hint
    with pytest.raises(GhosthandError) as wsl_mcp_err:
        Settings.from_env(project_env, process_env=True)
    assert "via environment variables or .ghosthand.env / .env" in str(wsl_mcp_err.value)

    (project_env / ".ghosthand.env").unlink()
    with pytest.raises(GhosthandError) as ssh_mcp_err:
        Settings.from_env(project_env, process_env=True)
    assert "via environment variables or .ghosthand.env / .env" in str(ssh_mcp_err.value)

    # 3. env_file set with process_env=False vs process_env=True (SSH & WSL)
    wsl_missing_root = project_env / "wsl-no-root.env"
    wsl_missing_root.write_text("WSL_DISTRO=Ubuntu-22.04\n", encoding="utf-8")
    with pytest.raises(GhosthandError) as wsl_ef_cli:
        Settings.from_env(project_env, process_env=False, env_file=wsl_missing_root)
    assert str(wsl_missing_root.resolve()) in str(wsl_ef_cli.value)
    assert "CLI daemon ignores process environment variables" in str(wsl_ef_cli.value)
    assert "via environment variables" not in str(wsl_ef_cli.value)

    with pytest.raises(GhosthandError) as wsl_ef_mcp:
        Settings.from_env(project_env, process_env=True, env_file=wsl_missing_root)
    assert f"Set it via environment variables or in {wsl_missing_root.resolve()}" in str(
        wsl_ef_mcp.value
    )

    ssh_empty = project_env / "ssh-empty.env"
    ssh_empty.write_text("", encoding="utf-8")
    with pytest.raises(GhosthandError) as ssh_ef_mcp:
        Settings.from_env(project_env, process_env=True, env_file=ssh_empty)
    assert f"Set them via environment variables or in {ssh_empty.resolve()}" in str(
        ssh_ef_mcp.value
    )


def test_env_file_oserror_and_directory_fingerprint(project_env, monkeypatch):
    from pathlib import Path

    # Default file_fingerprint detects directories (so config.toml-as-dir is not skipped as None),
    # while regular_only=True returns None so dotenv/env-file cache invalidates when replaced by a dir.
    sub = project_env / "dir_not_file"
    sub.mkdir()
    assert file_fingerprint(sub) is not None
    assert file_fingerprint(sub, regular_only=True) is None
    assert config_fingerprint(project_env, env_file=sub) == (None,)

    # Resolve/stat OSError or ValueError on env_file maps to CONFIG_INVALID.
    bad_path = project_env / "bad_env.env"
    orig_resolve = Path.resolve

    def boom_resolve(self: Path, strict: bool = False) -> Path:
        if self == bad_path:
            raise OSError("WinError 123")
        return orig_resolve(self, strict=strict)

    monkeypatch.setattr(Path, "resolve", boom_resolve)
    with pytest.raises(GhosthandError) as err:
        Settings.from_env(project_env, process_env=False, env_file=bad_path)
    assert err.value.error_code == "CONFIG_INVALID"
    assert "Invalid env file path" in str(err.value)
