# pyright: standard
import json
import re
from pathlib import Path

import pytest

from ghosthand import cli, skill


@pytest.fixture
def home(tmp_path, monkeypatch):
    home = tmp_path / "home"
    home.mkdir()
    for name in ("USERPROFILE", "HOME"):
        monkeypatch.setenv(name, str(home))
    return home


def test_templates_are_concise_and_cross_referenced():
    text = skill.template()
    ref_text = skill.template("REFERENCE.md")
    bundle = skill.templates()
    assert bundle == {"SKILL.md": text, "REFERENCE.md": ref_text}
    assert len(text) < 4800

    match = re.match(r"---\n(.*?)\n---\n", text, re.DOTALL)
    assert match
    fields = dict(line.split(": ", 1) for line in match.group(1).splitlines())
    assert fields["name"] == "ghosthand"
    assert ".ghosthand.env" in fields["description"]
    for needle in (
        "REFERENCE.md",
        "12000",
        "--stdin",
        "--stdin-b64",
        "--command-b64",
        "--from-file",
        "--edits-file",
        "--input-file",
        "--input-stdin",
        "--unified",
        "--max-chars",
        "--shell",
        "--merge-stderr",
        "pwsh",
        "ghosthand <command> --help",
        "sudo",
        "remote-workspace",
        "ops-target",
        "GHOSTHAND_MODE",
        "ghosthand stat",
        "ghosthand sync",
        "--no-sha256",
        "0644",
        "--no-progress",
        "--env-file",
    ):
        assert needle in text

    for ref_needle in (
        "SSH_RESTRICT_TO_ROOT",
        "SSH_READONLY_ROOTS",
        "SSH_WRITABLE_ROOTS",
        "ssh_read_files",
        "ssh_stat",
        "GHOSTHAND_MODE",
        "ghosthand sync",
        "0644",
        "CREATE_BREAKAWAY_FROM_JOB",
        "outputs/<project_hash>",
        "--env-file",
    ):
        assert ref_needle in ref_text

    for removed in ("--script-file", "--overwrite", "--content-b64", "--edits-b64", "--input-b64"):
        assert removed not in text
        assert removed not in ref_text


def test_templates_differ_supports_str_and_mapping():
    assert not skill.templates_differ("a\r\n", "a\n\n")
    assert skill.templates_differ("a\n", "b\n")
    base = {"SKILL.md": "s1\n", "REFERENCE.md": "r1\n"}
    assert not skill.templates_differ(
        base, {"SKILL.md": "s1\r\n", "REFERENCE.md": "\ufeffr1\n\n"}
    )
    assert skill.templates_differ(base, {"SKILL.md": "s1\n", "REFERENCE.md": "r2\n"})
    assert skill.templates_differ({"SKILL.md": "s1\n"}, base)
    with pytest.raises(TypeError):
        skill.templates_differ("s1", base)  # pyright: ignore[reportCallIssue, reportArgumentType]


@pytest.mark.parametrize(
    ("scope", "relative"),
    [
        ([], "home/.agents/skills"),
        (["-g"], "home/.agents/skills"),
        (["--global"], "home/.agents/skills"),
        (["--project", "{tmp}/proj"], "proj/.agents/skills"),
        (["--dir", "{tmp}/custom/.claude/skills"], "custom/.claude/skills"),
    ],
)
def test_scopes_install_status_uninstall(home, tmp_path, capsys, scope, relative):
    args = [a.replace("{tmp}", str(tmp_path)) for a in scope]
    skill_dir = tmp_path / relative / "ghosthand"
    skill_file = skill_dir / "SKILL.md"
    ref_file = skill_dir / "REFERENCE.md"

    assert cli.main(["skill", "status", *args, "--json"]) == 0
    not_inst = json.loads(capsys.readouterr().out)
    assert not_inst["status"] == "not_installed"
    assert not_inst["files"] == {
        "SKILL.md": "not_installed",
        "REFERENCE.md": "not_installed",
    }

    assert cli.main(["skill", "install", *args]) == 0
    assert skill_file.read_text(encoding="utf-8") == skill.render_managed(
        skill.template("SKILL.md")
    )
    assert ref_file.read_text(encoding="utf-8") == skill.render_managed(
        skill.template("REFERENCE.md")
    )
    assert "Skill installed" in capsys.readouterr().out

    assert cli.main(["skill", "install", *args]) == 0
    assert "Skill up to date" in capsys.readouterr().out
    assert cli.main(["skill", "status", *args, "--json"]) == 0
    up_to_date = json.loads(capsys.readouterr().out)
    assert up_to_date["status"] == "up_to_date"
    assert up_to_date["files"] == {
        "SKILL.md": "up_to_date",
        "REFERENCE.md": "up_to_date",
    }

    assert cli.main(["skill", "uninstall", *args]) == 0
    assert not skill_dir.exists()
    assert "Skill removed" in capsys.readouterr().out
    assert cli.main(["skill", "uninstall", *args, "--json"]) == 0
    assert json.loads(capsys.readouterr().out)["status"] == "not_installed"


def test_project_default_dir_and_global_notice(home, tmp_path, monkeypatch, capsys):
    project = tmp_path / "proj"
    project.mkdir()
    monkeypatch.chdir(project)
    assert cli.main(["skill", "install", "--project"]) == 0
    assert "global" not in capsys.readouterr().out
    assert (project / ".agents" / "skills" / "ghosthand" / "SKILL.md").is_file()
    assert (project / ".agents" / "skills" / "ghosthand" / "REFERENCE.md").is_file()
    skill.install(skill.global_skills_dir())
    skill.uninstall(skill.project_skills_dir(project))
    assert cli.main(["skill", "install", "--project"]) == 0
    assert "a global ghosthand Skill also exists" in capsys.readouterr().out


@pytest.mark.parametrize("target_name", ["SKILL.md", "REFERENCE.md"])
def test_modified_skill_or_reference_requires_force_and_crlf_counts_as_same(
    home, capsys, target_name
):
    skills_dir = skill.global_skills_dir()
    skill_dir = skills_dir / "ghosthand"
    target_file = skill_dir / target_name
    skill.install(skills_dir)

    # Unmarked file with CRLF still counts as up_to_date when body matches template.
    raw_tpl = skill.template(target_name)
    target_file.write_bytes(raw_tpl.replace("\n", "\r\n").encode("utf-8"))
    assert skill.status(skills_dir)["status"] == "up_to_date"

    # Managed file with CRLF, UTF-8 BOM, and extra trailing blank lines still counts as up_to_date.
    managed = skill.render_managed(raw_tpl)
    target_file.write_bytes(
        b"\xef\xbb\xbf" + (managed + "\n\n").replace("\n", "\r\n").encode("utf-8")
    )
    assert skill.status(skills_dir)["status"] == "up_to_date"

    target_file.write_text("local custom content\n", encoding="utf-8")
    st = skill.status(skills_dir)
    assert st["status"] == "modified"
    assert st["files"][target_name] == "modified"
    assert target_name in st["message"]

    assert cli.main(["skill", "install"]) == 1
    err = capsys.readouterr().err
    assert "ERROR [SKILL_CONFLICT]" in err
    assert target_name in err
    assert target_file.read_text(encoding="utf-8") == "local custom content\n"

    assert cli.main(["skill", "install", "--force"]) == 0
    assert "Skill updated" in capsys.readouterr().out
    assert target_file.read_text(encoding="utf-8") == skill.render_managed(raw_tpl)


def test_legacy_single_file_install_without_reference_upgrades_without_force(
    home, capsys
):
    skills_dir = skill.global_skills_dir()
    skill_dir = skills_dir / "ghosthand"
    skill_file = skill_dir / "SKILL.md"
    ref_file = skill_dir / "REFERENCE.md"
    skill_dir.mkdir(parents=True)

    # 1) Older managed single-file SKILL.md (no REFERENCE.md present).
    old_managed = skill.render_managed("---\nname: ghosthand\n---\nold v1 body\n")
    skill_file.write_bytes(
        b"\xef\xbb\xbf" + (old_managed + "\n\n").replace("\n", "\r\n").encode("utf-8")
    )
    assert old_managed.startswith("---\nname: ghosthand\n---\n")
    assert (
        old_managed.strip()
        .splitlines()[-1]
        .startswith("<!-- ghosthand-managed: sha256=")
    )

    st = skill.status(skills_dir)
    assert st["status"] == "outdated"
    assert st["files"] == {"SKILL.md": "outdated", "REFERENCE.md": "not_installed"}

    assert cli.main(["skill", "install"]) == 0
    assert "Skill updated" in capsys.readouterr().out
    assert skill_file.read_text(encoding="utf-8") == skill.render_managed(
        skill.template("SKILL.md")
    )
    assert ref_file.read_text(encoding="utf-8") == skill.render_managed(
        skill.template("REFERENCE.md")
    )
    assert skill.status(skills_dir)["status"] == "up_to_date"

    # 2) Even if SKILL.md already matches current template, missing REFERENCE.md reports outdated and upgrades cleanly.
    ref_file.unlink()
    st_missing_ref = skill.status(skills_dir)
    assert st_missing_ref["status"] == "outdated"
    assert st_missing_ref["files"] == {
        "SKILL.md": "up_to_date",
        "REFERENCE.md": "not_installed",
    }
    report = skill.install(skills_dir)
    assert report["status"] == "updated"
    assert ref_file.is_file()

    # 3) Tampering with body while keeping old marker hash is detected as modified.
    tampered = old_managed.replace("old v1 body", "user edited body")
    skill_file.write_text(tampered, encoding="utf-8")
    assert skill.status(skills_dir)["status"] == "modified"
    assert cli.main(["skill", "install"]) == 1
    assert "ERROR [SKILL_CONFLICT]" in capsys.readouterr().err


def test_legacy_template_transitions_unmarked_official_skill(home):
    skills_dir = skill.global_skills_dir()
    skill_dir = skills_dir / "ghosthand"
    skill_file = skill_dir / "SKILL.md"
    ref_file = skill_dir / "REFERENCE.md"
    skill_dir.mkdir(parents=True)
    legacy_tpl = "---\nname: ghosthand\n---\nlegacy official content\n"

    # Without legacy_template an unmarked old copy looks modified; with legacy_template it is outdated.
    skill_file.write_bytes(b"\xef\xbb\xbf" + legacy_tpl.replace("\n", "\r\n").encode())
    assert skill.status(skills_dir)["status"] == "modified"
    assert skill.status(skills_dir, legacy_template=legacy_tpl)["status"] == "outdated"

    report = skill.install(skills_dir, legacy_template=legacy_tpl)
    assert report["status"] == "updated"
    assert skill_file.read_text(encoding="utf-8") == skill.render_managed()
    assert ref_file.read_text(encoding="utf-8") == skill.render_managed(
        skill.template("REFERENCE.md")
    )

    # A user-edited unmarked copy stays modified even when legacy_template is provided.
    skill_file.write_text(legacy_tpl + "custom note\n", encoding="utf-8")
    assert skill.status(skills_dir, legacy_template=legacy_tpl)["status"] == "modified"


def test_known_pre_marker_legacy_hashes_auto_upgrade_across_versions(
    home, monkeypatch, capsys
):
    skills_dir = skill.global_skills_dir()
    skill_dir = skills_dir / "ghosthand"
    skill_file = skill_dir / "SKILL.md"
    ref_file = skill_dir / "REFERENCE.md"
    skill_dir.mkdir(parents=True)

    # Simulate an unmodified official pre-marker single-file Skill whose hash is in _LEGACY_UNMARKED_SHA256S.
    historical_tpl = "---\nname: ghosthand\n---\nhistorical official pre-marker v0\n"
    historical_sha = skill._sha256_text(skill._normalize_body(historical_tpl))
    monkeypatch.setattr(
        skill,
        "_LEGACY_UNMARKED_SHA256S",
        skill._LEGACY_UNMARKED_SHA256S | {historical_sha},
    )
    skill_file.write_bytes(
        b"\xef\xbb\xbf"
        + (historical_tpl + "\n\n").replace("\n", "\r\n").encode("utf-8")
    )

    assert skill.status(skills_dir)["status"] == "outdated"
    assert cli.main(["skill", "install"]) == 0
    assert "Skill updated" in capsys.readouterr().out
    assert skill_file.read_text(encoding="utf-8") == skill.render_managed()
    assert ref_file.read_text(encoding="utf-8") == skill.render_managed(
        skill.template("REFERENCE.md")
    )
    assert skill.status(skills_dir)["status"] == "up_to_date"

    # Tampering with a pre-marker copy still reports modified and blocks overwrite without --force.
    skill_file.write_text(historical_tpl + "user note\n", encoding="utf-8")
    assert skill.status(skills_dir)["status"] == "modified"
    assert cli.main(["skill", "install"]) == 1
    assert "ERROR [SKILL_CONFLICT]" in capsys.readouterr().err


def test_unmarked_matching_bundle_backfills_markers_on_install(home, monkeypatch):
    skills_dir = skill.global_skills_dir()
    skill_dir = skills_dir / "ghosthand"
    skill_file = skill_dir / "SKILL.md"
    ref_file = skill_dir / "REFERENCE.md"
    skill_dir.mkdir(parents=True)

    # Unmarked copies of both files matching current templates report up_to_date.
    skill_file.write_text(skill.template("SKILL.md"), encoding="utf-8")
    ref_file.write_text(skill.template("REFERENCE.md"), encoding="utf-8")
    assert skill.status(skills_dir)["status"] == "up_to_date"

    # Calling install() stays up_to_date while stamping markers onto both files.
    report = skill.install(skills_dir)
    assert report["status"] == "up_to_date"
    assert skill_file.read_text(encoding="utf-8") == skill.render_managed(
        skill.template("SKILL.md")
    )
    assert ref_file.read_text(encoding="utf-8") == skill.render_managed(
        skill.template("REFERENCE.md")
    )

    # Subsequent template upgrades auto-update without --force thanks to the stamped markers.
    new_tpl = "---\nname: ghosthand\n---\nfuture official template v2\n"
    monkeypatch.setattr(skill, "template", lambda: new_tpl)
    assert skill.status(skills_dir)["status"] == "outdated"
    upgraded = skill.install(skills_dir)
    assert upgraded["status"] == "updated"
    assert skill_file.read_text(encoding="utf-8") == skill.render_managed(new_tpl)


def test_uninstall_keeps_directory_with_other_files(home):
    skills_dir = skill.global_skills_dir()
    skill.install(skills_dir)
    skill_dir = skills_dir / "ghosthand"
    extra = skill_dir / "notes.txt"
    extra.write_text("mine", encoding="utf-8")
    assert skill.uninstall(skills_dir)["status"] == "removed"
    assert extra.is_file()
    assert not (skill_dir / "SKILL.md").exists()
    assert not (skill_dir / "REFERENCE.md").exists()


@pytest.mark.parametrize("link", ["dir", "SKILL.md", "REFERENCE.md"])
def test_symlinks_are_refused(home, monkeypatch, capsys, link):
    skills_dir = skill.global_skills_dir()
    skill.install(skills_dir)
    skill_dir = skills_dir / "ghosthand"
    linked = skill_dir if link == "dir" else skill_dir / link
    original = Path.is_symlink
    monkeypatch.setattr(
        Path, "is_symlink", lambda self: self == linked or original(self)
    )
    assert skill.status(skills_dir)["status"] == "symlink"
    for command in (["skill", "install", "--force"], ["skill", "uninstall"]):
        assert cli.main(command) == 1
        assert "ERROR [SKILL_SYMLINK]" in capsys.readouterr().err
    assert (skill_dir / "SKILL.md").is_file()
    assert (skill_dir / "REFERENCE.md").is_file()


@pytest.mark.parametrize("kind", ["dir_is_file", "skill_is_dir", "reference_is_dir"])
def test_type_conflicts_report_conflict_and_reject_mutations(home, capsys, kind):
    skills_dir = skill.global_skills_dir()
    skills_dir.mkdir(parents=True)
    if kind == "dir_is_file":
        (skills_dir / "ghosthand").write_text("not a dir\n", encoding="utf-8")
    elif kind == "skill_is_dir":
        (skills_dir / "ghosthand" / "SKILL.md").mkdir(parents=True)
    else:
        (skills_dir / "ghosthand" / "REFERENCE.md").mkdir(parents=True)

    report = skill.status(skills_dir)
    assert report["status"] == "conflict"
    for command in (
        ["skill", "install"],
        ["skill", "install", "--force"],
        ["skill", "uninstall"],
    ):
        assert cli.main(command) == 1
        assert "ERROR [SKILL_CONFLICT]" in capsys.readouterr().err


def test_skill_wraps_unexpected_oserror(home, monkeypatch):
    skills_dir = skill.global_skills_dir()
    skill.install(skills_dir)
    ref_file = skills_dir / "ghosthand" / "REFERENCE.md"
    original_read_text = Path.read_text

    def fail_read_text(self, *args, **kwargs):
        if self == ref_file:
            raise PermissionError("denied")
        return original_read_text(self, *args, **kwargs)

    monkeypatch.setattr(Path, "read_text", fail_read_text)
    with pytest.raises(skill.ClientError) as exc_info:
        skill.status(skills_dir)
    assert exc_info.value.error_code == "SKILL_IO_ERROR"

    monkeypatch.setattr(Path, "read_text", original_read_text)
    original_unlink = Path.unlink

    def fail_unlink(self, *args, **kwargs):
        if self == ref_file:
            raise PermissionError("denied")
        return original_unlink(self, *args, **kwargs)

    monkeypatch.setattr(Path, "unlink", fail_unlink)
    with pytest.raises(skill.ClientError) as exc_info:
        skill.uninstall(skills_dir)
    assert exc_info.value.error_code == "SKILL_IO_ERROR"
    assert "REFERENCE.md" in str(exc_info.value)


def test_uninstall_preserves_unmanaged_user_reference_file(home):
    skills_dir = skill.global_skills_dir()
    skill_dir = skills_dir / "ghosthand"
    skill_file = skill_dir / "SKILL.md"
    ref_file = skill_dir / "REFERENCE.md"
    skill_dir.mkdir(parents=True)

    # Case 1: Only a user-created unmanaged REFERENCE.md exists (Skill never installed).
    ref_file.write_text("# my custom reference notes\n", encoding="utf-8")
    report = skill.uninstall(skills_dir)
    assert report["status"] == "not_installed"
    assert ref_file.is_file()
    assert ref_file.read_text(encoding="utf-8") == "# my custom reference notes\n"

    # Case 2: Legacy single-file SKILL.md installed alongside a user-created unmanaged REFERENCE.md.
    skill_file.write_text(skill.render_managed(skill.template("SKILL.md")), encoding="utf-8")
    removed = skill.uninstall(skills_dir)
    assert removed["status"] == "removed"
    assert not skill_file.exists()
    assert ref_file.is_file()
    assert ref_file.read_text(encoding="utf-8") == "# my custom reference notes\n"
    assert "kept unmanaged" in removed["message"]


def test_install_rolls_back_first_file_if_second_file_fails(home, monkeypatch):
    skills_dir = skill.global_skills_dir()
    skill_dir = skills_dir / "ghosthand"
    skill_file = skill_dir / "SKILL.md"
    ref_file = skill_dir / "REFERENCE.md"

    # Fresh install failure on REFERENCE.md rolls back SKILL.md and names REFERENCE.md.
    original_replace = skill.os.replace

    def fail_on_ref(src, dst):
        if Path(dst) == ref_file:
            raise PermissionError("disk read-only")
        return original_replace(src, dst)

    monkeypatch.setattr(skill.os, "replace", fail_on_ref)
    with pytest.raises(skill.ClientError) as exc_info:
        skill.install(skills_dir)
    assert exc_info.value.error_code == "SKILL_IO_ERROR"
    assert "REFERENCE.md" in str(exc_info.value)
    assert not skill_file.exists()
    assert not ref_file.exists()

    # Update failure on REFERENCE.md restores previous SKILL.md bytes.
    monkeypatch.setattr(skill.os, "replace", original_replace)
    skill_dir.mkdir(parents=True, exist_ok=True)
    old_skill = skill.render_managed("---\nname: ghosthand\n---\nold v1\n")
    skill_file.write_text(old_skill, encoding="utf-8")
    monkeypatch.setattr(skill.os, "replace", fail_on_ref)
    with pytest.raises(skill.ClientError) as exc_info:
        skill.install(skills_dir)
    assert exc_info.value.error_code == "SKILL_IO_ERROR"
    assert "REFERENCE.md" in str(exc_info.value)
    assert skill_file.read_text(encoding="utf-8") == old_skill
    assert not ref_file.exists()
