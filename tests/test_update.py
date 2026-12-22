# pyright: standard
import importlib.metadata
import json
import os
import subprocess
import sys
from pathlib import Path
from typing import Any

import pytest

from ghosthand import cli, install, ipc, skill, update
from ghosthand.ipc import ClientError

OLD_SHA = "1" * 40
NEW_SHA = "2" * 40
OFFICIAL_HTTPS = "https://github.com/skir-hz/ghosthand.git"

BASE_PYPROJECT = """
[build-system]
requires = ["setuptools>=77"]
build-backend = "setuptools.build_meta"

[project]
name = "ghosthand"
dynamic = ["version"]
description = "Old description"
requires-python = ">=3.10"
dependencies = ["anyio>=4.5"]

[project.scripts]
ghosthand = "ghosthand.cli:main"

[project.optional-dependencies]
dev = ["pytest>=8.0.0"]

[tool.setuptools]
packages = ["ghosthand"]
""".lstrip()


class FakeDist:
    def __init__(
        self,
        version: str = "0.1.0",
        files: dict[str, str] | None = None,
        *,
        path: Path | None = None,
        metadata: dict[str, str] | None = None,
    ):
        self.version = version
        self._files = files or {}
        if path is not None:
            self._path: Path | None = path
        self.metadata: dict[str, str] = metadata or {"Name": "ghosthand"}

    def read_text(self, filename: str) -> str | None:
        return self._files.get(filename)


def _make_git_repo(path: Path, commit: str = OLD_SHA) -> Path:
    (path / ".git" / "refs" / "heads").mkdir(parents=True, exist_ok=True)
    (path / ".git" / "HEAD").write_text("ref: refs/heads/main\n", encoding="utf-8")
    (path / ".git" / "refs" / "heads" / "main").write_text(f"{commit}\n", encoding="utf-8")
    (path / "pyproject.toml").write_text(BASE_PYPROJECT, encoding="utf-8")
    (path / "ghosthand").mkdir(exist_ok=True)
    return path


@pytest.fixture
def isolated_env(tmp_path, monkeypatch):
    home = tmp_path / "home"
    home.mkdir()
    for var in ("USERPROFILE", "HOME"):
        monkeypatch.setenv(var, str(home))
    state = tmp_path / "state"
    state.mkdir()
    monkeypatch.setenv("GHOSTHAND_STATE_DIR", str(state))
    repo = _make_git_repo(tmp_path / "repo")
    # Place a sentinel launcher to prove `update` never modifies ~/.local/bin.
    launcher_dir = home / ".local" / "bin"
    launcher_dir.mkdir(parents=True)
    launcher = launcher_dir / install._LAUNCHER
    launcher.write_bytes(b"original-launcher")
    return tmp_path, home, state, repo, launcher


def _patch_editable_info(monkeypatch, repo: Path, *, installer: str | None = "pip"):
    info = update.InstallInfo(
        install_mode="editable",
        installed_version="0.1.0",
        installer=installer,
        source_dir=repo,
        git_commit=OLD_SHA,
    )
    monkeypatch.setattr(update, "detect_installation", lambda: info)
    return info


class GitStub:
    """Offline mock for update._run_git recording invocations and hooksPath/env safety."""

    def __init__(self, repo: Path, responses: dict[tuple[str, ...], tuple[int, str, str]] | None = None):
        self.repo = repo
        self.responses = dict(responses or {})
        self.calls: list[tuple[list[str], bool]] = []
        self.on_merge: Any = None

    def __call__(self, repo_dir: Path, args: list[str], *, readonly: bool, timeout: float):
        assert repo_dir == self.repo
        self.calls.append((list(args), readonly))
        key = tuple(args)
        if key[0] == "merge" and self.on_merge is not None:
            res = self.on_merge(args)
            if res is not None:
                return res
        if key in self.responses:
            rc, out, err = self.responses[key]
        else:
            # Match prefix keys for dynamic arguments like merge-base/show/cat-file.
            matched = None
            for k, v in self.responses.items():
                if key[: len(k)] == k:
                    matched = v
                    break
            if matched is None:
                raise AssertionError(f"Unexpected git command: {args}")
            rc, out, err = matched
        return subprocess.CompletedProcess(["git", *args], rc, out, err)


def _default_git_responses(
    *,
    raw_url: str = OFFICIAL_HTTPS,
    expanded_url: str = OFFICIAL_HTTPS,
    head: str = OLD_SHA,
    branch: str | None = "main",
    status_out: str = "",
    fetch_head: str = NEW_SHA,
    diff_files: str = "ghosthand/cli.py\n",
    target_pyproject: str = BASE_PYPROJECT,
) -> dict[tuple[str, ...], tuple[int, str, str]]:
    responses: dict[tuple[str, ...], tuple[int, str, str]] = {
        ("config", "--get", "remote.origin.url"): (0, f"{raw_url}\n", ""),
        ("remote", "get-url", "origin"): (0, f"{expanded_url}\n", ""),
        ("rev-parse", "HEAD"): (0, f"{head}\n", ""),
        ("status", "--porcelain", "--untracked-files=normal"): (0, status_out, ""),
        ("fetch", "origin", "refs/heads/main:refs/remotes/origin/main", "--no-tags"): (0, "", ""),
        ("rev-parse", "FETCH_HEAD"): (0, f"{fetch_head}\n", ""),
        ("merge-base", "--is-ancestor", "HEAD", fetch_head): (0, "", ""),
        ("diff", "--name-only", "HEAD", fetch_head): (0, diff_files, ""),
        ("show", f"{fetch_head}:pyproject.toml"): (0, target_pyproject, ""),
        (
            "merge",
            "--ff-only",
            "--no-autostash",
            "--no-overwrite-ignore",
            fetch_head,
        ): (0, "Updating...\n", ""),
    }
    if branch is None:
        responses[("symbolic-ref", "--quiet", "--short", "HEAD")] = (1, "", "")
    else:
        responses[("symbolic-ref", "--quiet", "--short", "HEAD")] = (0, f"{branch}\n", "")
    return responses


# ---------------------------------------------------------------------------
# 1. Installation detection matrix & version_info
# ---------------------------------------------------------------------------


def test_file_url_to_path_handles_windows_drive_url(monkeypatch):
    if os.name == "nt":
        assert update._file_url_to_path("file:///D:/ghosthand") == Path("D:\\ghosthand")
        assert update._file_url_to_path("file:///D:/my%20repo") == Path("D:\\my repo")
    else:
        assert update._file_url_to_path("file:///srv/ghosthand") == Path("/srv/ghosthand")
    assert update._file_url_to_path("https://github.com/skir-hz/ghosthand") is None


def test_detect_installation_matrix(tmp_path, monkeypatch):
    repo = _make_git_repo(tmp_path / "repo")
    venv = tmp_path / "venv"
    venv.mkdir()
    base = tmp_path / "base_python"
    base.mkdir()

    monkeypatch.setattr(sys, "prefix", str(venv))
    monkeypatch.setattr(sys, "base_prefix", str(base))
    monkeypatch.setattr(update, "_package_dir", lambda: repo / "ghosthand")
    monkeypatch.setattr(update, "_has_pip", lambda: True)
    monkeypatch.setattr(update, "_has_uv", lambda: False)

    # 1) Editable Git install inside dedicated venv
    file_url = repo.as_uri()
    dist = FakeDist(
        "0.1.0",
        {
            "INSTALLER": "pip\n",
            "direct_url.json": json.dumps({"url": file_url, "dir_info": {"editable": True}}),
        },
    )
    monkeypatch.setattr(importlib.metadata, "distribution", lambda _name: dist)
    info = update.detect_installation()
    assert info.install_mode == "editable"
    assert info.installer == "pip"
    assert info.source_dir == repo.resolve()
    assert info.git_commit == OLD_SHA

    # 2) Venv with no pip and only uv detects installer="uv"
    monkeypatch.setattr(update, "_has_pip", lambda: False)
    monkeypatch.setattr(update, "_has_uv", lambda: True)
    dist_no_installer = FakeDist(
        "0.1.0",
        {"direct_url.json": json.dumps({"url": file_url, "dir_info": {"editable": True}})},
    )
    monkeypatch.setattr(importlib.metadata, "distribution", lambda _name: dist_no_installer)
    info = update.detect_installation()
    assert info.install_mode == "editable" and info.installer == "uv"

    # 3) uv_tool
    (venv / "uv-receipt.toml").write_text("[tool]\n", encoding="utf-8")
    info = update.detect_installation()
    assert info.install_mode == "uv_tool"
    with pytest.raises(ClientError) as exc_info:
        update.run_update(check=True)
    assert exc_info.value.error_code == "UPDATE_UNSUPPORTED"
    assert exc_info.value.details["suggested_command"] == "uv tool upgrade ghosthand"
    (venv / "uv-receipt.toml").unlink()

    # 4) pipx
    (venv / "pipx_metadata.json").write_text("{}", encoding="utf-8")
    info = update.detect_installation()
    assert info.install_mode == "pipx"
    with pytest.raises(ClientError) as exc_info:
        update.run_update(check=True)
    assert exc_info.value.error_code == "UPDATE_UNSUPPORTED"
    assert exc_info.value.details["suggested_command"] == "pipx upgrade ghosthand"
    (venv / "pipx_metadata.json").unlink()

    # 5) vcs
    dist_vcs = FakeDist(
        "0.1.0",
        {
            "INSTALLER": "pip",
            "direct_url.json": json.dumps(
                {"url": OFFICIAL_HTTPS, "vcs_info": {"vcs": "git", "commit_id": OLD_SHA}}
            ),
        },
    )
    monkeypatch.setattr(importlib.metadata, "distribution", lambda _name: dist_vcs)
    assert update.detect_installation().install_mode == "vcs"

    # 6) pypi
    monkeypatch.setattr(importlib.metadata, "distribution", lambda _name: FakeDist("0.1.0", {"INSTALLER": "pip"}))
    assert update.detect_installation().install_mode == "pypi"

    # 7) system (prefix == base_prefix, or EXTERNALLY-MANAGED inside venv)
    (venv / "EXTERNALLY-MANAGED").write_text("[externally-managed]\n", encoding="utf-8")
    assert update.detect_installation().install_mode == "system"
    (venv / "EXTERNALLY-MANAGED").unlink()
    monkeypatch.setattr(sys, "prefix", str(base))
    assert update.detect_installation().install_mode == "system"
    monkeypatch.setattr(sys, "prefix", str(venv))

    # 8) local_non_git
    non_git = tmp_path / "plain_src"
    (non_git / "ghosthand").mkdir(parents=True)
    monkeypatch.setattr(update, "_package_dir", lambda: non_git / "ghosthand")
    dist_local = FakeDist(
        "0.1.0",
        {"direct_url.json": json.dumps({"url": non_git.as_uri(), "dir_info": {"editable": True}})},
    )
    monkeypatch.setattr(importlib.metadata, "distribution", lambda _name: dist_local)
    assert update.detect_installation().install_mode == "local_non_git"

    # 9) source_uninstalled
    monkeypatch.setattr(update, "_package_dir", lambda: repo / "ghosthand")

    def raise_not_found(_name):
        raise importlib.metadata.PackageNotFoundError("ghosthand")

    monkeypatch.setattr(importlib.metadata, "distribution", raise_not_found)
    info = update.detect_installation()
    assert info.install_mode == "source_uninstalled"
    assert info.installed_version is None
    assert info.source_dir == repo

    # 10) Local cwd .egg-info shadowing site-packages .dist-info still resolves editable install
    site_dir = venv / "Lib" / "site-packages"
    site_dir.mkdir(parents=True)
    egg_info = FakeDist("0.1.0", {}, path=repo / "ghosthand.egg-info")
    site_dist = FakeDist(
        "0.1.0",
        {
            "INSTALLER": "uv\n",
            "direct_url.json": json.dumps({"url": file_url, "dir_info": {"editable": True}}),
        },
        metadata={"Name": "ghosthand"},
    )
    monkeypatch.setattr(importlib.metadata, "distribution", lambda _name: egg_info)
    monkeypatch.setattr(importlib.metadata, "distributions", lambda *, path=None: [site_dist])
    monkeypatch.setattr(update.sysconfig, "get_path", lambda _k: str(site_dir))
    info = update.detect_installation()
    assert info.install_mode == "editable"
    assert info.installer == "uv"
    assert info.source_dir == repo.resolve()


def test_version_info_whitelists_daemon_fields_and_detects_mismatch(isolated_env, monkeypatch):
    _, _, _, repo, launcher = isolated_env
    _patch_editable_info(monkeypatch, repo, installer="uv")

    # Running daemon with secret/session fields -> stripped; old daemon without version -> mismatch=True.
    monkeypatch.setattr(
        ipc,
        "request",
        lambda action, params=None, *, project_dir=None, start=True: {
            "pid": 123,
            "token": "SUPER_SECRET",
            "sessions": [{"project_dir": "/secret"}],
        },
    )
    info = update.version_info()
    assert info["launcher"] == str(launcher)
    assert info["daemon"] == {
        "running": True,
        "pid": 123,
        "version": None,
        "git_commit": None,
        "mismatch": True,
    }
    assert "SUPER_SECRET" not in json.dumps(info)

    # Matching daemon -> mismatch=False.
    monkeypatch.setattr(
        ipc,
        "request",
        lambda *a, **k: {"pid": 123, "version": update.__version__, "git_commit": OLD_SHA},
    )
    assert update.version_info()["daemon"]["mismatch"] is False

    # Daemon not running.
    def not_running(*a, **k):
        raise ClientError("DAEMON_NOT_RUNNING", "not running")

    monkeypatch.setattr(ipc, "request", not_running)
    assert update.version_info()["daemon"] == {"running": False}


def test_non_editable_local_install_does_not_report_false_daemon_mismatch(
    isolated_env, tmp_path, monkeypatch
):
    _, _, _, repo, _ = isolated_env
    venv = tmp_path / "non_editable_venv"
    site_pkg = venv / "Lib" / "site-packages" / "ghosthand"
    site_pkg.mkdir(parents=True)
    base = tmp_path / "base_py"
    base.mkdir()

    monkeypatch.setattr(sys, "prefix", str(venv))
    monkeypatch.setattr(sys, "base_prefix", str(base))
    monkeypatch.setattr(update, "_package_dir", lambda: site_pkg)
    monkeypatch.setattr(update, "_has_pip", lambda: True)
    monkeypatch.setattr(update, "_has_uv", lambda: False)

    # `pip install .` from a Git repo records direct_url.json without editable=True.
    dist_non_editable = FakeDist(
        update.__version__,
        {
            "INSTALLER": "pip\n",
            "direct_url.json": json.dumps({"url": repo.as_uri(), "dir_info": {}}),
        },
    )
    monkeypatch.setattr(importlib.metadata, "distribution", lambda _name: dist_non_editable)

    detected = update.detect_installation()
    assert detected.install_mode == "local_non_git"
    assert detected.source_dir == repo.resolve()
    assert detected.git_commit is None

    # Running daemon loaded from site-packages has git_commit=None -> mismatch must be False.
    monkeypatch.setattr(
        ipc,
        "request",
        lambda *a, **k: {"pid": 456, "version": update.__version__, "git_commit": None},
    )
    vinfo = update.version_info()
    assert vinfo["install_mode"] == "local_non_git"
    assert vinfo["daemon"]["mismatch"] is False

    # Even if InstallInfo carries a commit under local_non_git, non-git install_mode avoids false commit mismatch,
    # while still flagging real version differences.
    monkeypatch.setattr(
        update,
        "detect_installation",
        lambda: update.InstallInfo(
            install_mode="local_non_git",
            installed_version=update.__version__,
            installer="pip",
            source_dir=repo,
            git_commit=OLD_SHA,
        ),
    )
    assert update.version_info()["daemon"]["mismatch"] is False

    monkeypatch.setattr(
        ipc,
        "request",
        lambda *a, **k: {"pid": 456, "version": "0.0.1", "git_commit": None},
    )
    assert update.version_info()["daemon"]["mismatch"] is True


# ---------------------------------------------------------------------------
# 2. URL whitelist & redaction
# ---------------------------------------------------------------------------


@pytest.mark.parametrize(
    "url",
    [
        "https://github.com/skir-hz/ghosthand",
        "https://github.com/skir-hz/ghosthand.git",
        "git@github.com:skir-hz/ghosthand",
        "git@github.com:skir-hz/ghosthand.git",
        "ssh://git@github.com/skir-hz/ghosthand",
        "ssh://git@github.com/skir-hz/ghosthand.git",
    ],
)
def test_official_urls_are_accepted(url):
    assert update.is_official_url(url) is True


@pytest.mark.parametrize(
    ("raw_url", "expanded_url", "secret"),
    [
        (OFFICIAL_HTTPS, "https://evil.example/skir-hz/ghosthand.git", None),
        (OFFICIAL_HTTPS, "http://github.com/skir-hz/ghosthand.git", None),
        (OFFICIAL_HTTPS, "file:///tmp/evil/ghosthand", None),
        ("http://github.com/skir-hz/ghosthand.git", "http://github.com/skir-hz/ghosthand.git", None),
        ("file:///D:/evil", "file:///D:/evil", None),
        (
            "https://user:ghp_topsecret123@github.com/skir-hz/ghosthand.git",
            "https://user:ghp_topsecret123@github.com/skir-hz/ghosthand.git",
            "ghp_topsecret123",
        ),
        (
            "https://github.com/otheruser/ghosthand.git",
            "https://github.com/otheruser/ghosthand.git",
            None,
        ),
        (
            "https://github.com/Meill2486/ghosthand.git",
            "https://github.com/Meill2486/ghosthand.git",
            None,
        ),
    ],
)
def test_untrusted_and_rewritten_urls_rejected_with_redaction(
    isolated_env, monkeypatch, raw_url, expanded_url, secret
):
    _, _, _, repo, _ = isolated_env
    _patch_editable_info(monkeypatch, repo)
    stub = GitStub(repo, _default_git_responses(raw_url=raw_url, expanded_url=expanded_url))
    monkeypatch.setattr(update, "_run_git", stub)

    with pytest.raises(ClientError) as exc_info:
        update.run_update(check=True)
    assert exc_info.value.error_code == "UPDATE_UNTRUSTED_SOURCE"
    if secret is not None:
        assert secret not in str(exc_info.value)
        assert secret not in json.dumps(exc_info.value.details)
        assert "***@" in str(exc_info.value)


def test_redact_url_strips_query_strings_and_fragments(isolated_env, monkeypatch):
    # Direct helper checks (including git-style quoted URLs in stderr).
    assert (
        update.redact_url("https://example.com/repo.git?access_token=supersecret#frag")
        == "https://example.com/repo.git?***#***"
    )
    assert (
        update.redact_url(
            "fatal: repository 'https://u:pw@example.com/r.git?token=abc#sec' not found"
        )
        == "fatal: repository 'https://***@example.com/r.git?***#***' not found"
    )
    assert (
        update.redact_url("https://github.com/skir-hz/ghosthand.git")
        == "https://github.com/skir-hz/ghosthand.git"
    )
    # Interior apostrophes in query/fragment must never truncate redaction.
    apostrophe_url = "https://example.invalid/repo.git?owner=O'Brien&access_token=EXAMPLE#sec'ret"
    assert update.redact_url(apostrophe_url) == "https://example.invalid/repo.git?***#***"
    assert (
        update.redact_url(f"{apostrophe_url}'", standalone=True)
        == "https://example.invalid/repo.git?***#***"
    )
    quoted_stderr = (
        f"fatal: repository '{apostrophe_url}' not found"
    )
    redacted_stderr = update.redact_url(quoted_stderr)
    assert redacted_stderr == "fatal: repository 'https://example.invalid/repo.git?***#***' not found"
    for leaked in ("Brien", "EXAMPLE", "sec", "ret"):
        assert leaked not in redacted_stderr

    # End-to-end UPDATE_UNTRUSTED_SOURCE must not leak query secrets, interior quotes, or fragments.
    _, _, _, repo, _ = isolated_env
    _patch_editable_info(monkeypatch, repo)
    for secret_url, forbidden in (
        (
            "https://evil.example/skir-hz/ghosthand.git?access_token=supersecret#frag",
            ("supersecret", "access_token", "frag"),
        ),
        (
            f"{apostrophe_url}'",
            ("Brien", "EXAMPLE", "sec", "ret", "access_token"),
        ),
    ):
        stub = GitStub(
            repo, _default_git_responses(raw_url=secret_url, expanded_url=secret_url)
        )
        monkeypatch.setattr(update, "_run_git", stub)

        with pytest.raises(ClientError) as exc_info:
            update.run_update(check=True)
        assert exc_info.value.error_code == "UPDATE_UNTRUSTED_SOURCE"
        err_text = str(exc_info.value)
        details_json = json.dumps(exc_info.value.details)
        for leaked in forbidden:
            assert leaked not in err_text
            assert leaked not in details_json
        assert "?***#***" in err_text
        assert "?***#***" in details_json


# ---------------------------------------------------------------------------
# 3. Read-only --check exact states
# ---------------------------------------------------------------------------


@pytest.mark.parametrize(
    ("remote_sha", "cat_rc", "head_is_anc", "remote_is_anc", "expected_status", "expected_ancestry"),
    [
        (OLD_SHA, 0, 0, 0, "up_to_date", "equal"),
        (NEW_SHA, 0, 0, 1, "behind", "behind"),
        (NEW_SHA, 0, 1, 0, "local_ahead", "local_ahead"),
        (NEW_SHA, 0, 1, 1, "diverged", "diverged"),
        (NEW_SHA, 1, 1, 1, "remote_changed", "unknown"),
    ],
)
def test_check_update_all_states_readonly(
    isolated_env,
    monkeypatch,
    capsys,
    remote_sha,
    cat_rc,
    head_is_anc,
    remote_is_anc,
    expected_status,
    expected_ancestry,
):
    _, _, _, repo, _ = isolated_env
    _patch_editable_info(monkeypatch, repo)

    responses = _default_git_responses(status_out=" M ghosthand/cli.py\n", branch="feature")
    responses[("ls-remote", "origin", "refs/heads/main")] = (
        0,
        f"{remote_sha}\trefs/heads/main\n",
        "",
    )
    responses[("cat-file", "-e", f"{remote_sha}^{{commit}}")] = (cat_rc, "", "")
    responses[("merge-base", "--is-ancestor", "HEAD", remote_sha)] = (head_is_anc, "", "")
    responses[("merge-base", "--is-ancestor", remote_sha, "HEAD")] = (remote_is_anc, "", "")

    stub = GitStub(repo, responses)
    monkeypatch.setattr(update, "_run_git", stub)
    monkeypatch.setattr(ipc, "request", lambda *a, **k: pytest.fail("must not touch daemon"))
    monkeypatch.setattr(ipc, "try_lock", lambda *a, **k: pytest.fail("must not acquire lock"))

    assert cli.main(["update", "--check", "--json"]) == 0
    payload = json.loads(capsys.readouterr().out)
    assert payload["status"] == expected_status
    assert payload["ancestry"] == expected_ancestry
    assert payload["current_sha"] == OLD_SHA
    assert payload["target_sha"] == remote_sha
    assert payload["dirty"] is True
    assert "dirty_worktree" in payload["blockers"]
    assert "not_on_main:feature" in payload["blockers"]
    # Every git invocation during --check must be readonly and never call fetch or merge.
    assert all(readonly for _, readonly in stub.calls)
    assert not any(args[0] in ("fetch", "merge") for args, _ in stub.calls)


# ---------------------------------------------------------------------------
# 4. Preflight blocks (dirty, branch, untracked, pyproject.toml, MANIFEST.in)
# ---------------------------------------------------------------------------


@pytest.mark.parametrize(
    ("branch", "status_out", "merge_head", "snippet"),
    [
        ("dev", "", False, "branch `dev`"),
        (None, "", False, "detached HEAD"),
        ("main", " M ghosthand/cli.py\n", False, "uncommitted changes"),
        ("main", "?? scratch.txt\n", False, "untracked files"),
        ("main", "", True, "in progress"),
    ],
)
def test_preflight_blocks_dirty_branch_and_in_progress_ops(
    isolated_env, monkeypatch, branch, status_out, merge_head, snippet
):
    _, _, _, repo, _ = isolated_env
    _patch_editable_info(monkeypatch, repo)
    if merge_head:
        (repo / ".git" / "MERGE_HEAD").write_text(f"{NEW_SHA}\n", encoding="utf-8")
    stub = GitStub(repo, _default_git_responses(branch=branch, status_out=status_out))
    monkeypatch.setattr(update, "_run_git", stub)
    monkeypatch.setattr(ipc, "request", lambda *a, **k: pytest.fail("must not stop daemon"))

    with pytest.raises(ClientError) as exc_info:
        update.run_update()
    assert exc_info.value.error_code == "UPDATE_BLOCKED"
    assert snippet in str(exc_info.value)
    assert not any(args[0] in ("fetch", "merge") for args, _ in stub.calls)


@pytest.mark.parametrize(
    ("installer", "expected_cmd_fragment"),
    [
        ("uv", "uv pip install --python"),
        ("pip", "-m pip install -e ."),
    ],
)
def test_packaging_change_in_pyproject_blocks_before_merge_and_daemon_stop(
    isolated_env, monkeypatch, installer, expected_cmd_fragment
):
    _, _, _, repo, _ = isolated_env
    _patch_editable_info(monkeypatch, repo, installer=installer)
    new_pyproject = BASE_PYPROJECT.replace('"anyio>=4.5"', '"anyio>=4.5", "httpx>=0.27"')
    stub = GitStub(
        repo,
        _default_git_responses(
            diff_files="ghosthand/cli.py\npyproject.toml\n",
            target_pyproject=new_pyproject,
        ),
    )
    monkeypatch.setattr(update, "_run_git", stub)
    monkeypatch.setattr(ipc, "request", lambda *a, **k: pytest.fail("must not stop daemon"))

    with pytest.raises(ClientError) as exc_info:
        update.run_update()
    assert exc_info.value.error_code == "UPDATE_BLOCKED"
    msg = str(exc_info.value)
    assert expected_cmd_fragment in msg
    assert "[dev]" in msg
    assert exc_info.value.details["changed_keys"] == ["project.dependencies"]
    assert not any(args[0] == "merge" for args, _ in stub.calls)


def test_manifest_change_blocks_before_merge(isolated_env, monkeypatch):
    _, _, _, repo, _ = isolated_env
    _patch_editable_info(monkeypatch, repo, installer="pip")
    stub = GitStub(repo, _default_git_responses(diff_files="MANIFEST.in\n"))
    monkeypatch.setattr(update, "_run_git", stub)

    with pytest.raises(ClientError) as exc_info:
        update.run_update()
    assert exc_info.value.error_code == "UPDATE_BLOCKED"
    assert "MANIFEST.in" in str(exc_info.value)
    assert not any(args[0] == "merge" for args, _ in stub.calls)


def test_non_semantic_pyproject_change_is_allowed(isolated_env, monkeypatch):
    _, _, _, repo, _ = isolated_env
    _patch_editable_info(monkeypatch, repo, installer="pip")
    benign_pyproject = BASE_PYPROJECT.replace("Old description", "Updated description")
    responses = _default_git_responses(
        diff_files="pyproject.toml\n", target_pyproject=benign_pyproject
    )
    stub = GitStub(repo, responses)

    def advance_head(_args):
        stub.responses[("rev-parse", "HEAD")] = (0, f"{NEW_SHA}\n", "")

    stub.on_merge = advance_head
    monkeypatch.setattr(update, "_run_git", stub)
    monkeypatch.setattr(update, "_run_smoke_test", lambda _repo: "0.1.1")

    res = update.run_update(no_skill=True)
    assert res["status"] == "updated"
    assert res["new_version"] == "0.1.1"


# ---------------------------------------------------------------------------
# 5. Daemon atomic stop_if_idle, daemon.lock, merge & smoke test
# ---------------------------------------------------------------------------


def test_daemon_stop_if_idle_and_lock_lifecycle(isolated_env, monkeypatch):
    _, _, state, repo, launcher = isolated_env
    _patch_editable_info(monkeypatch, repo)

    lock_path = state / ipc.LOCK_FILE
    events: list[str] = []
    lock_attempts = {"n": 0}
    real_try_lock = ipc.try_lock
    real_release = ipc.release_lock
    held_during_merge: list[bool] = []

    def fake_try_lock(path):
        lock_attempts["n"] += 1
        if lock_attempts["n"] <= 2:
            # 1st attempt: daemon holds lock; 2nd attempt: daemon still shutting down.
            return None
        events.append("lock_acquired")
        return real_try_lock(path)

    def fake_release(handle):
        events.append("lock_released")
        real_release(handle)

    def fake_request(action, params=None, *, project_dir=None, start=True):
        assert action == "daemon.stop_if_idle" and start is False
        events.append("stop_if_idle")
        return {"stopped": True}

    responses = _default_git_responses()
    stub = GitStub(repo, responses)

    def on_merge(_args):
        # Prove daemon.lock is currently held exclusively during merge!
        held_during_merge.append(real_try_lock(lock_path) is None)
        stub.responses[("rev-parse", "HEAD")] = (0, f"{NEW_SHA}\n", "")
        events.append("merged")

    stub.on_merge = on_merge
    monkeypatch.setattr(update, "_run_git", stub)
    monkeypatch.setattr(ipc, "try_lock", fake_try_lock)
    monkeypatch.setattr(ipc, "release_lock", fake_release)
    monkeypatch.setattr(ipc, "request", fake_request)
    monkeypatch.setattr(update.time, "sleep", lambda _: None)
    monkeypatch.setattr(
        update, "_run_smoke_test", lambda _repo: (events.append("smoke"), "0.2.0")[1]
    )

    result = update.run_update(no_skill=True)
    assert result["status"] == "updated"
    assert result["daemon_stopped"] is True
    assert result["old_commit"] == OLD_SHA
    assert result["new_commit"] == NEW_SHA
    assert result["new_version"] == "0.2.0"
    assert held_during_merge == [True]
    assert events == ["stop_if_idle", "lock_acquired", "merged", "smoke", "lock_released"]
    # Lock is free after update completes, and launcher was never touched.
    probe = real_try_lock(lock_path)
    assert probe is not None
    real_release(probe)
    assert launcher.read_bytes() == b"original-launcher"


def test_daemon_busy_old_daemon_and_stop_timeout(isolated_env, monkeypatch):
    _, _, _, repo, _ = isolated_env
    _patch_editable_info(monkeypatch, repo)
    stub = GitStub(repo, _default_git_responses())
    monkeypatch.setattr(update, "_run_git", stub)
    monkeypatch.setattr(ipc, "try_lock", lambda _p: None)
    monkeypatch.setattr(update.time, "sleep", lambda _: None)

    # 1) DAEMON_BUSY aborts without merging
    def busy(*a, **k):
        raise ClientError("DAEMON_BUSY", "busy", {"active_requests": 2})

    monkeypatch.setattr(ipc, "request", busy)
    with pytest.raises(ClientError) as exc_info:
        update.run_update(no_skill=True)
    assert exc_info.value.error_code == "DAEMON_BUSY"
    assert not any(args[0] == "merge" for args, _ in stub.calls)

    # 2) Older daemon (both UNKNOWN_ACTION and legacy INVALID_ARGUMENT "Unknown action")
    for err in (
        ClientError("UNKNOWN_ACTION", "unknown"),
        ClientError("INVALID_ARGUMENT", "Unknown action"),
    ):
        monkeypatch.setattr(ipc, "request", lambda *a, _e=err, **k: (_ for _ in ()).throw(_e))
        with pytest.raises(ClientError) as exc_info:
            update.run_update(no_skill=True)
        assert exc_info.value.error_code == "UPDATE_BLOCKED"
        assert "ghosthand daemon stop" in str(exc_info.value)

    # 3) Lock timeout after stop_if_idle succeeds
    monkeypatch.setattr(ipc, "request", lambda *a, **k: {"stopped": True})
    clock = iter([0.0, 0.1, 6.0])
    monkeypatch.setattr(update.time, "monotonic", lambda: next(clock))
    with pytest.raises(ClientError) as exc_info:
        update.run_update(no_skill=True)
    assert exc_info.value.error_code == "DAEMON_STOP_TIMEOUT"


def test_smoke_failure_never_resets_worktree_and_releases_lock(isolated_env, monkeypatch):
    _, _, state, repo, _ = isolated_env
    _patch_editable_info(monkeypatch, repo)
    stub = GitStub(repo, _default_git_responses())

    def on_merge(_args):
        stub.responses[("rev-parse", "HEAD")] = (0, f"{NEW_SHA}\n", "")

    stub.on_merge = on_merge
    monkeypatch.setattr(update, "_run_git", stub)
    monkeypatch.setattr(
        update,
        "_run_smoke_test",
        lambda _repo: (_ for _ in ()).throw(RuntimeError("ImportError: broken")),
    )

    with pytest.raises(ClientError) as exc_info:
        update.run_update(no_skill=True)
    assert exc_info.value.error_code == "UPDATE_FAILED"
    assert exc_info.value.details["stage"] == "smoke_test"
    assert exc_info.value.details["old_commit"] == OLD_SHA
    assert exc_info.value.details["target_commit"] == NEW_SHA
    assert exc_info.value.details["actual_commit"] == NEW_SHA
    recovery = exc_info.value.details["recovery"]
    assert OLD_SHA in recovery and NEW_SHA in recovery
    assert "git checkout" not in recovery
    # Never called git reset or git stash!
    assert not any(args[0] in ("reset", "stash") for args, _ in stub.calls)
    # Lock was released in finally.
    lock = ipc.try_lock(state / ipc.LOCK_FILE)
    assert lock is not None
    ipc.release_lock(lock)


def test_run_smoke_test_runs_with_repo_dir_cwd(tmp_path, monkeypatch):
    seen: dict[str, Any] = {}

    def fake_run(cmd, *, cwd, stdin, capture_output, text, encoding, errors, timeout, check):
        seen["cmd"] = list(cmd)
        seen["cwd"] = cwd
        return subprocess.CompletedProcess(cmd, 0, "ghosthand 0.2.0\n", "")

    monkeypatch.setattr(subprocess, "run", fake_run)
    assert update._run_smoke_test(tmp_path) == "0.2.0"
    assert seen["cmd"] == [sys.executable, "-m", "ghosthand.cli", "--version"]
    assert seen["cwd"] == str(tmp_path)


def test_run_git_passes_hardened_flags_and_empty_hooks_dir(tmp_path, monkeypatch):
    seen: dict[str, Any] = {}

    def fake_run(cmd, *, cwd, env, stdin, capture_output, text, encoding, errors, timeout, check):
        seen["cmd"] = list(cmd)
        seen["env"] = dict(env)
        hooks_arg = next(a for a in cmd if a.startswith("core.hooksPath="))
        hooks_path = Path(hooks_arg.split("=", 1)[1])
        seen["hooks_dir_existed_and_empty"] = hooks_path.is_dir() and list(hooks_path.iterdir()) == []
        seen["hooks_path"] = hooks_path
        return subprocess.CompletedProcess(cmd, 0, "ok\n", "")

    monkeypatch.setattr(subprocess, "run", fake_run)
    proc = update._run_git(tmp_path, ["status"], readonly=True, timeout=15.0)
    assert proc.returncode == 0
    assert "-c" in seen["cmd"] and "submodule.recurse=false" in seen["cmd"]
    assert seen["hooks_dir_existed_and_empty"] is True
    assert not seen["hooks_path"].exists()  # cleaned up after TemporaryDirectory exits
    assert seen["env"]["GIT_TERMINAL_PROMPT"] == "0"
    assert seen["env"]["GIT_OPTIONAL_LOCKS"] == "0"


# ---------------------------------------------------------------------------
# 6. Skill sync finalization during update
# ---------------------------------------------------------------------------


def test_update_skill_sync_modes_and_legacy_transition(isolated_env, monkeypatch, capsys):
    _, home, _, repo, _ = isolated_env
    _patch_editable_info(monkeypatch, repo)
    skill_file = home / ".agents" / "skills" / "ghosthand" / "SKILL.md"

    old_tpl = "---\nname: ghosthand\n---\nold official skill v1\n"
    new_tpl = "---\nname: ghosthand\n---\nnew official skill v2\n"
    tpl_state = {"text": old_tpl}
    monkeypatch.setattr(skill, "template", lambda: tpl_state["text"])
    monkeypatch.setattr(update, "_run_smoke_test", lambda _repo: "0.2.0")

    def run_simulated_update(argv: list[str]):
        tpl_state["text"] = old_tpl
        stub = GitStub(repo, _default_git_responses())

        def on_merge(_args):
            stub.responses[("rev-parse", "HEAD")] = (0, f"{NEW_SHA}\n", "")
            tpl_state["text"] = new_tpl

        stub.on_merge = on_merge
        monkeypatch.setattr(update, "_run_git", stub)
        rc = cli.main(argv)
        captured = capsys.readouterr()
        return rc, captured.out, captured.err

    # 1) Global skill NOT installed, default -> stays not_installed.
    rc, out, _ = run_simulated_update(["update"])
    assert rc == 0
    assert not skill_file.exists()
    assert "ghosthand skill install --project ." in out

    # 2) Global skill NOT installed, --with-skill -> installs new managed skill.
    rc, _, _ = run_simulated_update(["update", "--with-skill", "--json"])
    assert rc == 0
    assert skill_file.read_text(encoding="utf-8") == skill.render_managed(new_tpl)

    # 3) Installed unmodified outdated managed skill -> auto-updates without --force.
    skill_file.write_text(skill.render_managed(old_tpl), encoding="utf-8")
    rc, out, _ = run_simulated_update(["update", "--json"])
    assert rc == 0
    payload = json.loads(out)
    assert payload["skill"]["status"] == "updated"
    assert payload["template_changed"] is True
    assert skill_file.read_text(encoding="utf-8") == skill.render_managed(new_tpl)

    # 4) Historical unmarked official skill (no marker) -> seamlessly upgraded via legacy_template.
    skill_file.write_text(old_tpl, encoding="utf-8")
    rc, out, _ = run_simulated_update(["update", "--json"])
    assert rc == 0
    assert json.loads(out)["skill"]["status"] == "updated"
    assert skill_file.read_text(encoding="utf-8") == skill.render_managed(new_tpl)

    # 5) Locally modified skill without --force -> preserved, warning printed, update still exits 0.
    skill_file.write_text("my custom edits\n", encoding="utf-8")
    rc, out, _ = run_simulated_update(["update"])
    assert rc == 0
    assert skill_file.read_text(encoding="utf-8") == "my custom edits\n"
    assert "WARNING:" in out and "ghosthand skill install --force" in out

    # 6) Locally modified skill WITH --force -> overwritten.
    rc, out, _ = run_simulated_update(["update", "--force", "--json"])
    assert rc == 0
    assert json.loads(out)["skill"]["status"] == "updated"
    assert skill_file.read_text(encoding="utf-8") == skill.render_managed(new_tpl)

    # 7) --no-skill -> skipped without touching skill.
    skill_file.write_text("keep-untouched\n", encoding="utf-8")
    rc, out, _ = run_simulated_update(["update", "--no-skill", "--json"])
    assert rc == 0
    assert json.loads(out)["skill"]["status"] == "skipped"
    assert skill_file.read_text(encoding="utf-8") == "keep-untouched\n"


def test_update_already_up_to_date_skips_merge_and_daemon_stop(isolated_env, monkeypatch):
    _, home, _, repo, _ = isolated_env
    _patch_editable_info(monkeypatch, repo)
    skill_file = home / ".agents" / "skills" / "ghosthand" / "SKILL.md"
    skill_file.parent.mkdir(parents=True)
    skill_file.write_text(skill.render_managed("old managed skill\n"), encoding="utf-8")

    stub = GitStub(repo, _default_git_responses(fetch_head=OLD_SHA))
    monkeypatch.setattr(update, "_run_git", stub)
    monkeypatch.setattr(ipc, "request", lambda *a, **k: pytest.fail("must not stop daemon"))
    monkeypatch.setattr(ipc, "try_lock", lambda *a, **k: pytest.fail("must not acquire lock"))

    res = update.run_update()
    assert res["status"] == "up_to_date"
    assert res["daemon_stopped"] is False
    assert res["skill"]["status"] == "updated"
    assert skill_file.read_text(encoding="utf-8") == skill.render_managed()
    assert ["fetch", "origin", "refs/heads/main:refs/remotes/origin/main", "--no-tags"] in [
        args for args, _ in stub.calls
    ]
    assert not any(args[0] == "merge" for args, _ in stub.calls)

    # Legacy unmarked file matching current template gets stamped with marker while reporting up_to_date.
    skill_file.write_text(skill.template(), encoding="utf-8")
    res_backfill = update.run_update()
    assert res_backfill["status"] == "up_to_date"
    assert res_backfill["skill"]["status"] == "up_to_date"
    assert skill_file.read_text(encoding="utf-8") == skill.render_managed()


def test_update_detects_reference_md_changes_and_guards_modified_reference(
    isolated_env, monkeypatch, capsys
):
    _, home, _, repo, _ = isolated_env
    _patch_editable_info(monkeypatch, repo)
    skill_dir = home / ".agents" / "skills" / "ghosthand"
    skill_file = skill_dir / "SKILL.md"
    ref_file = skill_dir / "REFERENCE.md"

    unchanged_skill = "---\nname: ghosthand\n---\nsame concise skill\n"
    old_ref = "# Reference v1\nold details\n"
    new_ref = "# Reference v2\nnew details\n"
    bundle_state = {
        "SKILL.md": unchanged_skill,
        "REFERENCE.md": old_ref,
    }
    monkeypatch.setattr(skill, "templates", lambda: dict(bundle_state))
    monkeypatch.setattr(
        skill, "template", lambda filename="SKILL.md": bundle_state[filename]
    )
    monkeypatch.setattr(update, "_run_smoke_test", lambda _repo: "0.2.0")

    # Install baseline v1 bundle (both SKILL.md and REFERENCE.md).
    skill.install(home / ".agents" / "skills")

    def run_ref_update(argv: list[str]):
        bundle_state["REFERENCE.md"] = old_ref
        stub = GitStub(
            repo,
            _default_git_responses(
                diff_files="ghosthand/templates/skill/REFERENCE.md\n"
            ),
        )

        def on_merge(_args):
            stub.responses[("rev-parse", "HEAD")] = (0, f"{NEW_SHA}\n", "")
            bundle_state["REFERENCE.md"] = new_ref

        stub.on_merge = on_merge
        monkeypatch.setattr(update, "_run_git", stub)
        rc = cli.main(argv)
        captured = capsys.readouterr()
        return rc, captured.out, captured.err

    # 1) Only REFERENCE.md changed upstream -> template_changed=True and global Skill auto-updates.
    rc, out, _ = run_ref_update(["update", "--json"])
    assert rc == 0
    payload = json.loads(out)
    assert payload["template_changed"] is True
    assert payload["skill"]["status"] == "updated"
    assert "project_skill_hint" in payload
    assert skill_file.read_text(encoding="utf-8") == skill.render_managed(
        unchanged_skill
    )
    assert ref_file.read_text(encoding="utf-8") == skill.render_managed(new_ref)

    # 2) Locally modified REFERENCE.md without --force -> kept unchanged with warning naming REFERENCE.md.
    ref_file.write_text("user customized reference\n", encoding="utf-8")
    rc, out, _ = run_ref_update(["update"])
    assert rc == 0
    assert ref_file.read_text(encoding="utf-8") == "user customized reference\n"
    assert "WARNING:" in out and "REFERENCE.md" in out

    # 3) Locally modified REFERENCE.md WITH --force -> overwritten cleanly.
    rc, out, _ = run_ref_update(["update", "--force", "--json"])
    assert rc == 0
    assert json.loads(out)["skill"]["status"] == "updated"
    assert ref_file.read_text(encoding="utf-8") == skill.render_managed(new_ref)
