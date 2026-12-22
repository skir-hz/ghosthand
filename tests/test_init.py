# pyright: standard
from importlib import resources
from pathlib import Path, PurePosixPath

import pytest

from ghosthand import skill
from ghosthand.init import init_project, main, read_template
from ghosthand.settings import Settings


@pytest.mark.parametrize("mode", ["ssh", "wsl"])
@pytest.mark.parametrize(
    "filename", [".ghosthand.env.example", "AGENTS.md", "AGENTS.ops-target.md"]
)
def test_templates_readable_via_importlib_resources(mode, filename):
    resource = resources.files("ghosthand").joinpath("templates", mode, filename)
    assert resource.is_file()
    content = resource.read_text(encoding="utf-8")
    assert content.strip()
    assert read_template(mode, filename) == content


def test_ssh_default_init_parses_with_settings(project_env, capsys):
    target = project_env / "ssh-default"
    assert main(["ssh", str(target)]) == 0

    out = capsys.readouterr().out
    assert str(target / ".ghosthand.env") in out
    assert (target / ".ghosthand.env").is_file()
    assert (target / "AGENTS.md").read_text(encoding="utf-8") == read_template(
        "ssh", "AGENTS.md"
    )
    assert (target / ".gitignore").read_text(encoding="utf-8") == (
        ".ghosthand.env\n.env\nAGENTS.local.md\n"
    )

    settings = Settings.from_env(target)
    assert not settings.is_wsl
    assert settings.host == "dev.example.com"
    assert settings.user == "developer"
    assert settings.root == PurePosixPath("/")
    assert settings.known_hosts == str(Path("~/.ssh/known_hosts").expanduser())


def test_ssh_direct_init_with_options(project_env):
    target = project_env / "ssh-direct"
    known_hosts = str(project_env / "my hosts" / "known_hosts")
    assert (
        main(
            [
                "ssh",
                str(target),
                "--host",
                "prod.example.com",
                "--user",
                "deploy",
                "--root",
                "/srv/my app",
                "--known-hosts",
                known_hosts,
            ]
        )
        == 0
    )

    settings = Settings.from_env(target)
    assert settings.host == "prod.example.com"
    assert settings.user == "deploy"
    assert settings.root == PurePosixPath("/srv/my app")
    assert settings.known_hosts == known_hosts


def test_special_characters_roundtrip_with_settings(project_env):
    target = project_env / "special-chars"
    special_root = r"""/srv/my app #1 'single' "double" \ $HOME"""
    special_known_hosts = str(project_env / r"""dir #1 's' "d" $HOME""" / "known_hosts")
    assert (
        main(
            [
                "ssh",
                str(target),
                "--root",
                special_root,
                "--known-hosts",
                special_known_hosts,
            ]
        )
        == 0
    )

    settings = Settings.from_env(target)
    assert settings.root == PurePosixPath(special_root)
    assert settings.known_hosts == special_known_hosts


def test_ssh_alias_init_comments_direct_keys_and_resolves(project_env, monkeypatch):
    for var in ("USERPROFILE", "HOME"):
        monkeypatch.setenv(var, str(project_env))
    ssh_dir = project_env / ".ssh"
    ssh_dir.mkdir()
    (ssh_dir / "config").write_text(
        "Host app\n    HostName app.internal\n    User svc\n    Port 2222\n",
        encoding="utf-8",
    )

    target = project_env / "ssh-alias"
    assert main(["ssh", str(target), "--alias", "app", "--root", "/srv/app"]) == 0

    env_text = (target / ".ghosthand.env").read_text(encoding="utf-8")
    assert "# SSH_HOST=dev.example.com" in env_text
    assert "# SSH_USER=developer" in env_text
    assert "\nSSH_HOST_ALIAS=app\n" in env_text

    settings = Settings.from_env(target)
    assert settings.host == "app.internal"
    assert settings.user == "svc"
    assert settings.port == 2222
    assert settings.root == PurePosixPath("/srv/app")


def test_ssh_alias_init_with_explicit_user_overrides_alias_user(
    project_env, monkeypatch
):
    for var in ("USERPROFILE", "HOME"):
        monkeypatch.setenv(var, str(project_env))
    ssh_dir = project_env / ".ssh"
    ssh_dir.mkdir()
    (ssh_dir / "config").write_text(
        "Host app\n    HostName app.internal\n    User svc\n",
        encoding="utf-8",
    )

    target = project_env / "ssh-alias-user"
    assert (
        main(
            [
                "ssh",
                str(target),
                "--alias",
                "app",
                "--user",
                "override",
                "--root",
                "/srv/app",
            ]
        )
        == 0
    )

    settings = Settings.from_env(target)
    assert settings.host == "app.internal"
    assert settings.user == "override"
    assert settings.root == PurePosixPath("/srv/app")


def test_wsl_default_and_explicit_init_parse_with_settings(project_env):
    default_target = project_env / "wsl-default"
    assert main(["wsl", str(default_target)]) == 0

    default_settings = Settings.from_env(default_target)
    assert default_settings.is_wsl
    assert default_settings.wsl_distro == "*"
    assert default_settings.wsl_user is None
    assert default_settings.root == PurePosixPath("/home")
    assert (default_target / "AGENTS.md").read_text(encoding="utf-8") == read_template(
        "wsl", "AGENTS.md"
    )

    explicit_target = project_env / "wsl-explicit"
    assert (
        main(
            [
                "wsl",
                str(explicit_target),
                "--distro",
                "Ubuntu-22.04",
                "--user",
                "dev",
                "--root",
                "/home/dev/app",
            ]
        )
        == 0
    )

    explicit_settings = Settings.from_env(explicit_target)
    assert explicit_settings.is_wsl
    assert explicit_settings.wsl_distro == "Ubuntu-22.04"
    assert explicit_settings.wsl_user == "dev"
    assert explicit_settings.root == PurePosixPath("/home/dev/app")


@pytest.mark.parametrize("existing_name", [".ghosthand.env", "AGENTS.md"])
def test_conflict_protection_writes_no_partial_files_and_force_overwrites(
    project_env, capsys, existing_name
):
    target = project_env / "conflict"
    target.mkdir()
    existing_file = target / existing_name
    existing_file.write_text("keep-me\n", encoding="utf-8")

    rc = main(["ssh", str(target), "--host", "new.example.com"])
    assert rc == 1
    assert existing_name in capsys.readouterr().err
    assert existing_file.read_text(encoding="utf-8") == "keep-me\n"
    other_name = "AGENTS.md" if existing_name == ".ghosthand.env" else ".ghosthand.env"
    assert not (target / other_name).exists()
    assert not (target / ".gitignore").exists()

    rc_force = main(["ssh", str(target), "--host", "new.example.com", "--force"])
    assert rc_force == 0
    assert Settings.from_env(target).host == "new.example.com"
    assert (target / "AGENTS.md").read_text(encoding="utf-8") == read_template(
        "ssh", "AGENTS.md"
    )


@pytest.mark.parametrize("symlink_name", [".ghosthand.env", "AGENTS.md"])
def test_force_refuses_to_overwrite_symlink(
    project_env, monkeypatch, capsys, symlink_name
):
    target = project_env / "symlink-target"
    target.mkdir()
    symlink_path = target / symlink_name
    other_name = "AGENTS.md" if symlink_name == ".ghosthand.env" else ".ghosthand.env"

    orig_is_symlink = Path.is_symlink

    def fake_is_symlink(self: Path) -> bool:
        if self == symlink_path:
            return True
        return orig_is_symlink(self)

    monkeypatch.setattr(Path, "is_symlink", fake_is_symlink)

    rc = main(["ssh", str(target), "--force"])
    assert rc == 1
    assert "symlink" in capsys.readouterr().err
    assert not (target / other_name).exists()
    assert not (target / ".gitignore").exists()


def test_gitignore_creation_skip_and_existing_preservation(project_env, capsys):
    no_gi = project_env / "no-gitignore"
    assert main(["wsl", str(no_gi), "--no-gitignore"]) == 0
    assert not (no_gi / ".gitignore").exists()

    existing_missing = project_env / "existing-missing"
    existing_missing.mkdir()
    original_missing = "*.pyc\n# .ghosthand.env\n"
    (existing_missing / ".gitignore").write_text(original_missing, encoding="utf-8")
    assert main(["ssh", str(existing_missing)]) == 0
    assert (existing_missing / ".gitignore").read_text(
        encoding="utf-8"
    ) == original_missing
    assert ".ghosthand.env" in capsys.readouterr().out

    for rule in (".ghosthand.env\n", "/.ghosthand.env\n"):
        existing_covered = project_env / f"covered-{len(rule)}"
        existing_covered.mkdir()
        original_covered = f"*.pyc\n{rule}"
        (existing_covered / ".gitignore").write_text(original_covered, encoding="utf-8")
        result = init_project("wsl", existing_covered)
        assert result.gitignore_warning is None
        assert (existing_covered / ".gitignore").read_text(
            encoding="utf-8"
        ) == original_covered

    # Non-UTF-8 .gitignore is tolerated without modification and warns if not ignored
    non_utf8 = project_env / "non-utf8"
    non_utf8.mkdir()
    raw_bytes = b"\xff\xfe*.pyc\n"
    (non_utf8 / ".gitignore").write_bytes(raw_bytes)
    non_utf8_result = init_project("wsl", non_utf8)
    assert non_utf8_result.gitignore_warning is not None
    assert (non_utf8 / ".gitignore").read_bytes() == raw_bytes

    # Negated !.ghosthand.env after an earlier ignore rule still warns
    negated = project_env / "negated-gitignore"
    negated.mkdir()
    negated_content = ".ghosthand.env\n!.ghosthand.env\n"
    (negated / ".gitignore").write_text(negated_content, encoding="utf-8")
    negated_result = init_project("ssh", negated)
    assert negated_result.gitignore_warning is not None
    assert (negated / ".gitignore").read_text(encoding="utf-8") == negated_content


def test_invalid_arguments_rejected_without_side_effects(project_env, capsys):
    target = project_env / "bad-args"

    # Mutually exclusive --host and --alias via CLI and Python API
    assert main(["ssh", str(target), "--host", "a.example", "--alias", "app"]) == 2
    assert not target.exists()
    with pytest.raises(ValueError, match="mutually exclusive"):
        init_project("ssh", target, host="a.example", alias="app")
    assert not target.exists()

    # ASCII control character injection (newlines, NUL, VT, FS, DEL)
    for bad_value in (
        "foo\nSSH_PASSWORD=1",
        "foo\rbar",
        "foo\x00bar",
        "foo\x0bbar",
        "foo\x1cbar",
        "foo\x7fbar",
    ):
        assert main(["ssh", str(target), "--host", bad_value]) == 1
        assert "ASCII control characters" in capsys.readouterr().err
        assert not target.exists()

    # Non-POSIX root (including Windows and UNC WSL paths)
    for bad_root in (r"D:\project", "D:/project", r"\\wsl.localhost\Ubuntu\home\dev"):
        assert main(["wsl", str(target), "--root", bad_root]) == 1
        err = capsys.readouterr().err
        assert "WSL" in err
        assert not target.exists()

    assert main(["ssh", str(target), "--root", "relative/path"]) == 1
    assert "absolute POSIX path" in capsys.readouterr().err
    assert not target.exists()

    # Invalid WSL distro and user
    for bad_distro_args in (
        ["--distro=-Ubuntu"],
        ["--distro", "Ubuntu 22.04"],
        ["--distro", "Ubuntu/22"],
    ):
        assert main(["wsl", str(target), *bad_distro_args]) == 1
        assert "WSL distribution" in capsys.readouterr().err
        assert not target.exists()

    assert main(["wsl", str(target), "--user", "bad user"]) == 1
    assert "Linux username" in capsys.readouterr().err
    assert not target.exists()

    # Empty whitespace-only option
    assert main(["ssh", str(target), "--user", "   "]) == 1
    assert "must not be empty" in capsys.readouterr().err
    assert not target.exists()

    # Target path exists and is a regular file
    regular_file = project_env / "not-a-dir"
    regular_file.write_text("file-content\n", encoding="utf-8")
    assert main(["ssh", str(regular_file)]) == 1
    assert "not a directory" in capsys.readouterr().err
    assert regular_file.read_text(encoding="utf-8") == "file-content\n"


def test_with_skill_installs_project_skill_and_preflights_conflicts(project_env, capsys):
    target = project_env / "with-skill"
    skill_file = target / ".agents" / "skills" / "ghosthand" / "SKILL.md"
    assert main(["ssh", str(target), "--with-skill"]) == 0
    assert skill_file.read_text(encoding="utf-8") == skill.render_managed()
    assert "Skill installed" in capsys.readouterr().out

    conflict = project_env / "skill-conflict"
    conflict_skill = conflict / ".agents" / "skills" / "ghosthand" / "SKILL.md"
    conflict_skill.parent.mkdir(parents=True)
    conflict_skill.write_text("custom\n", encoding="utf-8")
    assert main(["wsl", str(conflict), "--with-skill"]) == 1
    assert "SKILL_CONFLICT" not in capsys.readouterr().out
    assert not (conflict / ".ghosthand.env").exists()
    assert not (conflict / "AGENTS.md").exists()
    assert conflict_skill.read_text(encoding="utf-8") == "custom\n"
    assert main(["wsl", str(conflict), "--with-skill", "--force"]) == 0
    assert conflict_skill.read_text(encoding="utf-8") == skill.render_managed()

    plain = project_env / "plain"
    assert main(["wsl", str(plain)]) == 0
    assert not (plain / ".agents").exists()


@pytest.mark.parametrize("mode", ["ssh", "wsl"])
def test_slim_agents_templates_point_to_cli_and_skill(mode):
    text = read_template(mode, "AGENTS.md")
    assert "`ghosthand` CLI" in text and "Skill" in text
    assert "ssh_*" in text and "ghosthand sudo" in text
    assert "--stdin-b64" in text and "REMOTE_PROJECT_ROOT" in text
    assert len(text.splitlines()) <= 20

    env_example = read_template(mode, ".ghosthand.env.example")
    for key in (
        "GHOSTHAND_MODE",
        "SSH_RESTRICT_TO_ROOT",
        "SSH_READONLY_ROOTS",
        "SSH_WRITABLE_ROOTS",
    ):
        assert f"# {key}=" in env_example
    assert "# SSH_MAX_OUTPUT_CHARS=12000" in env_example
    assert "SSH_MAX_OUTPUT_CHARS=20000" not in env_example
    assert "200000" in env_example
    assert "CLI Daemon" in env_example
    assert "--env-file" in env_example

    ops_text = read_template(mode, "AGENTS.ops-target.md")
    assert "`ghosthand` CLI" in ops_text and "Skill" in ops_text
    assert "GHOSTHAND_MODE=ops-target" in ops_text
    assert "ghosthand sync" in ops_text and "ghosthand stat" in ops_text
    assert "不要在本地查找或修改源码" not in ops_text
    assert len(ops_text.splitlines()) <= 20


def test_skip_existing_keeps_env_and_creates_missing_files(project_env, capsys):
    target = project_env / "existing-env"
    target.mkdir()
    custom_env = "SSH_HOST=my.real.host\nSSH_USER=me\nREMOTE_PROJECT_ROOT=/srv/me\n"
    (target / ".ghosthand.env").write_text(custom_env, encoding="utf-8")

    assert main(["ssh", str(target), "--skip-existing"]) == 0
    out = capsys.readouterr().out
    assert (target / ".ghosthand.env").read_text(encoding="utf-8") == custom_env
    assert (target / "AGENTS.md").read_text(encoding="utf-8") == read_template(
        "ssh", "AGENTS.md"
    )
    assert (target / ".gitignore").is_file()
    assert "Skipped existing:" in out and str(target / ".ghosthand.env") in out

    # Second run is a safe no-op when both files already exist.
    assert main(["ssh", str(target), "--skip-existing"]) == 0
    assert (target / ".ghosthand.env").read_text(encoding="utf-8") == custom_env


def test_skip_existing_with_skill_and_mutual_exclusion(project_env, capsys):
    target = project_env / "skip-with-skill"
    skill_file = target / ".agents" / "skills" / "ghosthand" / "SKILL.md"
    skill_file.parent.mkdir(parents=True)
    (target / ".ghosthand.env").write_text("WSL_DISTRO=*\nREMOTE_PROJECT_ROOT=/srv/a\n", encoding="utf-8")
    skill_file.write_text("my-custom-skill\n", encoding="utf-8")

    assert main(["wsl", str(target), "--skip-existing", "--with-skill"]) == 0
    out = capsys.readouterr().out
    assert (target / ".ghosthand.env").read_text(encoding="utf-8") == "WSL_DISTRO=*\nREMOTE_PROJECT_ROOT=/srv/a\n"
    assert skill_file.read_text(encoding="utf-8") == "my-custom-skill\n"
    assert (target / "AGENTS.md").read_text(encoding="utf-8") == read_template("wsl", "AGENTS.md")
    assert "Skipped existing Skill:" in out

    # Missing Skill is still created under --skip-existing --with-skill.
    fresh_skill = project_env / "skip-create-skill"
    fresh_skill.mkdir()
    (fresh_skill / ".ghosthand.env").write_text("WSL_DISTRO=*\nREMOTE_PROJECT_ROOT=/srv/b\n", encoding="utf-8")
    assert main(["wsl", str(fresh_skill), "--skip-existing", "--with-skill"]) == 0
    assert (fresh_skill / ".agents" / "skills" / "ghosthand" / "SKILL.md").read_text(
        encoding="utf-8"
    ) == skill.render_managed()

    # --force and --skip-existing are mutually exclusive.
    assert main(["ssh", str(target), "--force", "--skip-existing"]) == 2
    with pytest.raises(ValueError, match="mutually exclusive"):
        init_project("ssh", target, force=True, skip_existing=True)


def test_init_cli_has_clean_stderr_and_no_heavy_imports():
    import json
    import subprocess
    import sys

    for module_args in (["-m", "ghosthand.cli", "init", "--help"], ["-m", "ghosthand.init", "--help"]):
        proc = subprocess.run(
            [sys.executable, *module_args],
            capture_output=True,
            text=True,
            timeout=30,
            check=False,
        )
        assert proc.returncode == 0, proc.stderr
        assert proc.stderr == ""
        assert "ghosthand-init" not in proc.stdout
        assert "usage: ghosthand init" in proc.stdout

    check_script = (
        "import json, sys; "
        "from ghosthand.cli import main; "
        "code = main(['init', '--help']); "
        "heavy = sorted(m for m in ('asyncssh', 'dotenv', 'pydantic', 'mcp') if m in sys.modules); "
        "print(json.dumps({'code': code, 'heavy': heavy}))"
    )
    proc = subprocess.run(
        [sys.executable, "-c", check_script],
        capture_output=True,
        text=True,
        timeout=30,
        check=False,
    )
    assert proc.returncode == 0, proc.stderr
    assert proc.stderr == ""
    report = json.loads(proc.stdout.strip().splitlines()[-1])
    assert report == {"code": 0, "heavy": []}


def test_init_main_reconfigures_legacy_console_encoding_and_preserves_lf(
    project_env, monkeypatch
):
    import io
    import sys

    class TrackingTextIOWrapper(io.TextIOWrapper):
        def __init__(self, *args, **kwargs):
            super().__init__(*args, **kwargs)
            self.reconfigure_calls: list[dict[str, object]] = []

        def reconfigure(self, **kwargs):
            self.reconfigure_calls.append(dict(kwargs))
            return super().reconfigure(**kwargs)

    for idx, initial_newline in enumerate((None, "\r\n")):
        out_buf = io.BytesIO()
        err_buf = io.BytesIO()
        out_stream = TrackingTextIOWrapper(
            out_buf, encoding="cp1252", errors="strict", newline=initial_newline
        )
        err_stream = TrackingTextIOWrapper(
            err_buf, encoding="cp1252", errors="strict", newline=initial_newline
        )
        monkeypatch.setattr(sys, "stdout", out_stream)
        monkeypatch.setattr(sys, "stderr", err_stream)

        target = project_env / f"项目-{idx}"
        assert main(["wsl", str(target)]) == 0
        out_stream.flush()
        assert out_stream.reconfigure_calls == [
            {"errors": "backslashreplace", "newline": "\n"}
        ]
        assert err_stream.reconfigure_calls == [
            {"errors": "backslashreplace", "newline": "\n"}
        ]
        assert out_stream.errors == "backslashreplace"
        assert err_stream.errors == "backslashreplace"
        raw_out = out_buf.getvalue()
        assert b"\n" in raw_out and b"\r\n" not in raw_out
        assert "Initialized ghosthand (wsl)" in raw_out.decode("cp1252")

        # Verify LF stays raw LF and explicit CRLF is never doubled into \r\r\n.
        sample_out = io.BytesIO()
        sample_err = io.BytesIO()
        s_out = TrackingTextIOWrapper(
            sample_out, encoding="utf-8", errors="strict", newline=initial_newline
        )
        s_err = TrackingTextIOWrapper(
            sample_err, encoding="utf-8", errors="strict", newline=initial_newline
        )
        monkeypatch.setattr(sys, "stdout", s_out)
        monkeypatch.setattr(sys, "stderr", s_err)
        assert main(["ssh", str(target), "--root", "relative"]) == 1
        s_err.flush()
        assert b"\n" in sample_err.getvalue() and b"\r\n" not in sample_err.getvalue()

        sample_out.seek(0)
        sample_out.truncate(0)
        s_out.write("a\nb\n")
        s_out.flush()
        assert sample_out.getvalue() == b"a\nb\n"

        sample_out.seek(0)
        sample_out.truncate(0)
        s_out.write("a\r\nb\r\n")
        s_out.flush()
        assert sample_out.getvalue() == b"a\r\nb\r\n"


@pytest.mark.parametrize("mode", ["ssh", "wsl"])
def test_no_agents_skips_agents_but_preserves_gitignore_behavior(
    project_env, capsys, mode
):
    # Fresh directory: creates .ghosthand.env and .gitignore, skips AGENTS.md.
    fresh = project_env / f"{mode}-no-agents-fresh"
    assert main([mode, str(fresh), "--no-agents"]) == 0
    out = capsys.readouterr().out
    assert (fresh / ".ghosthand.env").is_file()
    assert (fresh / ".gitignore").read_text(encoding="utf-8") == (
        ".ghosthand.env\n.env\nAGENTS.local.md\n"
    )
    assert not (fresh / "AGENTS.md").exists()
    assert "AGENTS.md" not in out
    assert Settings.from_env(fresh).is_wsl is (mode == "wsl")

    # Existing AGENTS.md does not conflict; --force only overwrites .ghosthand.env.
    existing_agents = project_env / f"{mode}-no-agents-existing"
    existing_agents.mkdir()
    (existing_agents / "AGENTS.md").write_text("custom-agents\n", encoding="utf-8")
    assert main([mode, str(existing_agents), "--no-agents"]) == 0
    assert (existing_agents / "AGENTS.md").read_text(encoding="utf-8") == "custom-agents\n"
    assert (existing_agents / ".ghosthand.env").is_file()
    assert (existing_agents / ".gitignore").is_file()

    override_args = (
        ["--host", "forced.example.com"]
        if mode == "ssh"
        else ["--distro", "Ubuntu-22.04"]
    )
    assert main([mode, str(existing_agents), "--no-agents", "--force", *override_args]) == 0
    assert (existing_agents / "AGENTS.md").read_text(encoding="utf-8") == "custom-agents\n"
    settings = Settings.from_env(existing_agents)
    if mode == "ssh":
        assert settings.host == "forced.example.com"
    else:
        assert settings.wsl_distro == "Ubuntu-22.04"

    # --no-agents --skip-existing ignores AGENTS.md (not in skipped_files) and still creates missing .gitignore.
    skip_target = project_env / f"{mode}-no-agents-skip"
    skip_target.mkdir()
    custom_env = (
        "SSH_HOST=keep.example\nSSH_USER=u\nREMOTE_PROJECT_ROOT=/srv/app\n"
        if mode == "ssh"
        else "WSL_DISTRO=Ubuntu\nREMOTE_PROJECT_ROOT=/home/u/app\n"
    )
    (skip_target / ".ghosthand.env").write_text(custom_env, encoding="utf-8")
    (skip_target / "AGENTS.md").write_text("keep-agents\n", encoding="utf-8")
    result = init_project(mode, skip_target, no_agents=True, skip_existing=True)
    assert result.created_files == (skip_target / ".gitignore",)
    assert result.skipped_files == (skip_target / ".ghosthand.env",)
    assert (skip_target / ".ghosthand.env").read_text(encoding="utf-8") == custom_env
    assert (skip_target / "AGENTS.md").read_text(encoding="utf-8") == "keep-agents\n"

    # Existing .gitignore without .ghosthand.env still emits read-only warning unless --no-gitignore.
    warn_target = project_env / f"{mode}-no-agents-gi-warn"
    warn_target.mkdir()
    (warn_target / ".gitignore").write_text("*.pyc\n", encoding="utf-8")
    warn_result = init_project(mode, warn_target, no_agents=True)
    assert warn_result.gitignore_warning is not None
    assert (warn_target / ".gitignore").read_text(encoding="utf-8") == "*.pyc\n"
    assert not (warn_target / "AGENTS.md").exists()

    no_gi_target = project_env / f"{mode}-no-agents-no-gi"
    no_gi_target.mkdir()
    (no_gi_target / ".gitignore").write_text("*.pyc\n", encoding="utf-8")
    no_gi_result = init_project(mode, no_gi_target, no_agents=True, no_gitignore=True)
    assert no_gi_result.gitignore_warning is None
    assert no_gi_result.created_files == (no_gi_target / ".ghosthand.env",)

    # --no-agents composes cleanly with --with-skill.
    with_skill = project_env / f"{mode}-no-agents-skill"
    assert main([mode, str(with_skill), "--no-agents", "--with-skill"]) == 0
    assert (with_skill / ".ghosthand.env").is_file()
    assert (with_skill / ".gitignore").is_file()
    assert not (with_skill / "AGENTS.md").exists()
    assert (with_skill / ".agents" / "skills" / "ghosthand" / "SKILL.md").is_file()


@pytest.mark.parametrize("mode", ["ssh", "wsl"])
def test_env_only_behavior_conflicts_and_gitignore_check(
    project_env, monkeypatch, capsys, mode
):
    # Fresh directory: only .ghosthand.env is created (no AGENTS.md, no .gitignore).
    fresh = project_env / f"{mode}-env-only-fresh"
    result = init_project(mode, fresh, env_only=True)
    assert result.created_files == (fresh / ".ghosthand.env",)
    assert result.skipped_files == ()
    assert result.gitignore_warning is None
    assert (fresh / ".ghosthand.env").is_file()
    assert not (fresh / "AGENTS.md").exists()
    assert not (fresh / ".gitignore").exists()
    assert Settings.from_env(fresh).is_wsl is (mode == "wsl")

    # Existing AGENTS.md does not conflict; default refuses to overwrite existing .ghosthand.env.
    with_agents = project_env / f"{mode}-env-only-agents"
    with_agents.mkdir()
    (with_agents / "AGENTS.md").write_text("my-repo-agents\n", encoding="utf-8")
    assert main([mode, str(with_agents), "--env-only"]) == 0
    assert (with_agents / ".ghosthand.env").is_file()
    assert (with_agents / "AGENTS.md").read_text(encoding="utf-8") == "my-repo-agents\n"
    assert not (with_agents / ".gitignore").exists()

    old_env = (with_agents / ".ghosthand.env").read_text(encoding="utf-8")
    assert main([mode, str(with_agents), "--env-only"]) == 1
    assert ".ghosthand.env" in capsys.readouterr().err
    assert (with_agents / ".ghosthand.env").read_text(encoding="utf-8") == old_env

    # --env-only --force overwrites .ghosthand.env only and never touches AGENTS.md or creates .gitignore.
    override_args = (
        ["--host", "new-only.example.com"]
        if mode == "ssh"
        else ["--distro", "Debian"]
    )
    assert main([mode, str(with_agents), "--env-only", "--force", *override_args]) == 0
    assert (with_agents / "AGENTS.md").read_text(encoding="utf-8") == "my-repo-agents\n"
    assert not (with_agents / ".gitignore").exists()
    settings = Settings.from_env(with_agents)
    if mode == "ssh":
        assert settings.host == "new-only.example.com"
    else:
        assert settings.wsl_distro == "Debian"

    # --env-only --force still refuses to overwrite a symlinked .ghosthand.env,
    # while ignoring a symlinked AGENTS.md.
    sym_dir = project_env / f"{mode}-env-only-symlinks"
    sym_dir.mkdir()
    env_sym = sym_dir / ".ghosthand.env"
    agents_sym = sym_dir / "AGENTS.md"
    orig_is_symlink = Path.is_symlink

    def fake_agents_symlink(self: Path) -> bool:
        if self == agents_sym:
            return True
        return orig_is_symlink(self)

    monkeypatch.setattr(Path, "is_symlink", fake_agents_symlink)
    assert main([mode, str(sym_dir), "--env-only", "--force"]) == 0
    assert (sym_dir / ".ghosthand.env").is_file()

    def fake_env_symlink(self: Path) -> bool:
        if self == env_sym:
            return True
        return orig_is_symlink(self)

    monkeypatch.setattr(Path, "is_symlink", fake_env_symlink)
    assert main([mode, str(sym_dir), "--env-only", "--force"]) == 1
    assert "symlink" in capsys.readouterr().err
    monkeypatch.setattr(Path, "is_symlink", orig_is_symlink)

    # --env-only --skip-existing never lists AGENTS.md in skipped_files.
    skip_missing_env = project_env / f"{mode}-env-only-skip-create"
    skip_missing_env.mkdir()
    (skip_missing_env / "AGENTS.md").write_text("repo-agents\n", encoding="utf-8")
    skip_res1 = init_project(mode, skip_missing_env, env_only=True, skip_existing=True)
    assert skip_res1.created_files == (skip_missing_env / ".ghosthand.env",)
    assert skip_res1.skipped_files == ()
    assert not (skip_missing_env / ".gitignore").exists()

    assert main([mode, str(skip_missing_env), "--env-only", "--skip-existing"]) == 0
    out = capsys.readouterr().out
    assert "Skipped existing:" in out
    assert str(skip_missing_env / ".ghosthand.env") in out
    assert "AGENTS.md" not in out
    assert not (skip_missing_env / ".gitignore").exists()

    # Existing .gitignore without .ghosthand.env preserves read-only safety warning.
    gi_warn = project_env / f"{mode}-env-only-gi-warn"
    gi_warn.mkdir()
    (gi_warn / ".gitignore").write_text("*.log\n", encoding="utf-8")
    assert main([mode, str(gi_warn), "--env-only"]) == 0
    out = capsys.readouterr().out
    assert "Note: Existing" in out and ".ghosthand.env" in out
    assert (gi_warn / ".gitignore").read_text(encoding="utf-8") == "*.log\n"
    assert not (gi_warn / "AGENTS.md").exists()

    # Existing .gitignore already ignoring .ghosthand.env produces no warning.
    gi_ok = project_env / f"{mode}-env-only-gi-ok"
    gi_ok.mkdir()
    (gi_ok / ".gitignore").write_text("*.log\n.ghosthand.env\n", encoding="utf-8")
    gi_ok_res = init_project(mode, gi_ok, env_only=True)
    assert gi_ok_res.gitignore_warning is None
    assert (gi_ok / ".gitignore").read_text(encoding="utf-8") == "*.log\n.ghosthand.env\n"

    # --env-only --no-gitignore suppresses both creation and read-only warning.
    gi_muted = project_env / f"{mode}-env-only-no-gi"
    gi_muted.mkdir()
    (gi_muted / ".gitignore").write_text("*.log\n", encoding="utf-8")
    assert main([mode, str(gi_muted), "--env-only", "--no-gitignore"]) == 0
    out = capsys.readouterr().out
    assert "Note: Existing" not in out
    assert (gi_muted / ".gitignore").read_text(encoding="utf-8") == "*.log\n"

    # Idempotent combinations with --no-agents and --no-gitignore succeed.
    combo = project_env / f"{mode}-env-only-combo"
    assert main([mode, str(combo), "--env-only", "--no-agents", "--no-gitignore"]) == 0
    assert (combo / ".ghosthand.env").is_file()
    assert not (combo / "AGENTS.md").exists()
    assert not (combo / ".gitignore").exists()


@pytest.mark.parametrize("mode", ["ssh", "wsl"])
def test_env_only_and_with_skill_are_mutually_exclusive(
    project_env, monkeypatch, capsys, mode
):
    preflight_called = False

    def fail_if_called(*args, **kwargs):
        nonlocal preflight_called
        preflight_called = True
        raise AssertionError("skill preflight should not run for --env-only --with-skill")

    monkeypatch.setattr(skill, "preflight_install", fail_if_called)
    monkeypatch.setattr(skill, "status", fail_if_called)

    for flags in (["--env-only", "--with-skill"], ["--with-skill", "--env-only"]):
        target = project_env / f"{mode}-exclusive-{flags[0].lstrip('-')}"
        rc = main([mode, str(target), *flags])
        assert rc == 2
        err = capsys.readouterr().err
        assert "--env-only" in err and "--with-skill" in err
        assert not target.exists()
        assert not preflight_called


@pytest.mark.parametrize("mode", ["ssh", "wsl"])
def test_init_help_includes_new_options_and_updated_descriptions(capsys, mode):
    assert main([mode, "--help"]) == 0
    help_out = capsys.readouterr().out
    assert "--env-only" in help_out
    assert "--no-agents" in help_out
    assert "--workspace-mode" in help_out
    assert "Overwrite existing .ghosthand.env and AGENTS.md" not in help_out
    assert "Keep existing .ghosthand.env, AGENTS.md" not in help_out


@pytest.mark.parametrize("mode", ["ssh", "wsl"])
def test_workspace_mode_remote_workspace_and_ops_target(project_env, capsys, mode):
    default_dir = project_env / f"{mode}-ws-default"
    assert main([mode, str(default_dir)]) == 0
    default_env = (default_dir / ".ghosthand.env").read_text(encoding="utf-8")
    assert "# GHOSTHAND_MODE=remote-workspace" in default_env
    assert "\nGHOSTHAND_MODE=" not in default_env
    assert Settings.from_env(default_dir).mode == "remote-workspace"
    assert (default_dir / "AGENTS.md").read_text(encoding="utf-8") == read_template(
        mode, "AGENTS.md"
    )

    ops_dir = project_env / f"{mode}-ws-ops"
    assert main([mode, str(ops_dir), "--workspace-mode", "ops-target"]) == 0
    ops_env = (ops_dir / ".ghosthand.env").read_text(encoding="utf-8")
    assert "\nGHOSTHAND_MODE=ops-target\n" in ops_env
    assert "# GHOSTHAND_MODE=remote-workspace" not in ops_env
    assert Settings.from_env(ops_dir).mode == "ops-target"
    ops_agents = (ops_dir / "AGENTS.md").read_text(encoding="utf-8")
    assert ops_agents == read_template(mode, "AGENTS.ops-target.md")
    assert "GHOSTHAND_MODE=ops-target" in ops_agents
    assert "不要在本地查找或修改源码" not in ops_agents

    capsys.readouterr()
    bad_dir = project_env / f"{mode}-ws-bad"
    assert main([mode, str(bad_dir), "--workspace-mode", "invalid"]) == 2
    assert not bad_dir.exists()
    with pytest.raises(ValueError, match="workspace-mode"):
        init_project(mode, bad_dir, workspace_mode="invalid")  # pyright: ignore[reportArgumentType]
    assert not bad_dir.exists()
