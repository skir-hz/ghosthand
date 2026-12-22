"""Stdlib-only version inspection and safe editable-install self-update for ghosthand.

Imported lazily only by `ghosthand version` and `ghosthand update`; never imported on the CLI hot path.
"""

from __future__ import annotations

import importlib.metadata
import importlib.util
import json
import os
import platform
import re
import shutil
import subprocess
import sys
import sysconfig
import tempfile
import time
import urllib.parse
import urllib.request
from collections.abc import Mapping
from dataclasses import dataclass
from pathlib import Path
from typing import Any

from . import install as installer_mod
from . import ipc, skill
from ._git import read_git_commit, resolve_git_dir
from ._version import __version__
from .ipc import ClientError

_OFFICIAL_REPO = "skir-hz/ghosthand"
_OFFICIAL_HTTPS_RE = re.compile(
    r"^https://github\.com/skir-hz/ghosthand(?:\.git)?$",
    re.IGNORECASE,
)
_OFFICIAL_SSH_SCP_RE = re.compile(
    r"^git@github\.com:skir-hz/ghosthand(?:\.git)?$",
    re.IGNORECASE,
)
_OFFICIAL_SSH_URI_RE = re.compile(
    r"^ssh://git@github\.com/skir-hz/ghosthand(?:\.git)?$",
    re.IGNORECASE,
)
_COMMIT_RE = re.compile(r"^[0-9a-fA-F]{40}(?:[0-9a-fA-F]{24})?$")
_URL_CRED_RE = re.compile(r"([a-zA-Z][a-zA-Z0-9+.-]*://)([^/\s@]+)@")
_URL_TOKEN_RE = re.compile(r"[a-zA-Z][a-zA-Z0-9+.-]*://[^\s]+")
_URL_TRAILING_DELIMS = "'\"<>()[]{},;:"
_SCP_CRED_RE = re.compile(r"(?<![/\w])([^/\s:@]+:[^/\s@]+)@([A-Za-z0-9.-]+:)")

_GIT_READONLY_TIMEOUT = 15.0
_GIT_NETWORK_TIMEOUT = 60.0
_SMOKE_TIMEOUT = 10.0
_LOCK_WAIT_TIMEOUT = 5.0
_LOCK_POLL_INTERVAL = 0.05
_GIT_SOURCE_MODES = frozenset({"editable", "source_uninstalled"})


@dataclass(frozen=True)
class InstallInfo:
    """Detected installation source and environment metadata for the running ghosthand package."""

    install_mode: str
    installed_version: str | None
    installer: str | None
    source_dir: Path | None
    git_commit: str | None


def _redact_url_tail(url: str) -> str:
    q_pos = url.find("?")
    h_pos = url.find("#")
    if q_pos == -1 and h_pos == -1:
        return url
    if h_pos != -1 and (q_pos == -1 or h_pos < q_pos):
        return f"{url[:h_pos]}#***"
    base = url[:q_pos]
    return f"{base}?***#***" if h_pos != -1 else f"{base}?***"


def redact_url(text: str, *, standalone: bool = False) -> str:
    """Strip embedded credentials, query strings, and fragments from URLs before surfacing them."""
    redacted = _URL_CRED_RE.sub(
        lambda m: (
            m.group(0)
            if m.group(1).lower() == "ssh://" and m.group(2) == "git"
            else f"{m.group(1)}***@"
        ),
        text,
    )
    if standalone:
        if re.match(r"^[a-zA-Z][a-zA-Z0-9+.-]*://", redacted):
            redacted = _redact_url_tail(redacted)
    else:

        def _redact_token(match: re.Match[str]) -> str:
            token = match.group(0)
            if "?" not in token and "#" not in token:
                return token
            core = token.rstrip(_URL_TRAILING_DELIMS)
            trailer = token[len(core) :]
            if "?" not in core and "#" not in core:
                return token
            return f"{_redact_url_tail(core)}{trailer}"

        redacted = _URL_TOKEN_RE.sub(_redact_token, redacted)
    return _SCP_CRED_RE.sub(r"***@\2", redacted)


def is_official_url(url: str) -> bool:
    """Return True only for exact official skir-hz/ghosthand HTTPS or SSH URLs."""
    cleaned = url.strip()
    return bool(
        _OFFICIAL_HTTPS_RE.fullmatch(cleaned)
        or _OFFICIAL_SSH_SCP_RE.fullmatch(cleaned)
        or _OFFICIAL_SSH_URI_RE.fullmatch(cleaned)
    )


def _package_dir() -> Path:
    return Path(__file__).resolve().parent


def _in_venv() -> bool:
    return Path(sys.prefix).resolve() != Path(sys.base_prefix).resolve()


def _is_externally_managed() -> bool:
    prefix = Path(sys.prefix).resolve()
    candidates = [
        prefix / "EXTERNALLY-MANAGED",
        prefix
        / "lib"
        / f"python{sys.version_info.major}.{sys.version_info.minor}"
        / "EXTERNALLY-MANAGED",
    ]
    if not _in_venv():
        stdlib = sysconfig.get_path("stdlib")
        if stdlib:
            candidates.append(Path(stdlib) / "EXTERNALLY-MANAGED")
    return any(path.is_file() for path in candidates)


def _is_subpath(child: Path, parent: Path) -> bool:
    child_norm = os.path.normcase(str(child.resolve()))
    parent_norm = os.path.normcase(str(parent.resolve()))
    try:
        return os.path.commonpath([child_norm, parent_norm]) == parent_norm
    except ValueError:
        return False


def _file_url_to_path(url: str) -> Path | None:
    parsed = urllib.parse.urlparse(url)
    if parsed.scheme.lower() != "file":
        return None
    if parsed.netloc and parsed.netloc.lower() != "localhost":
        raw = urllib.request.url2pathname(f"//{parsed.netloc}{parsed.path}")
    else:
        raw = urllib.request.url2pathname(parsed.path)
    if not raw:
        return None
    return Path(raw)


def _has_pip() -> bool:
    return importlib.util.find_spec("pip") is not None


def _has_uv() -> bool:
    return shutil.which("uv") is not None


def _detect_installer(recorded: str | None) -> str | None:
    rec = recorded.strip().lower() if recorded else None
    has_pip = _has_pip()
    has_uv = _has_uv()
    if rec == "uv":
        return "uv" if (has_uv or not has_pip) else "pip"
    if rec == "pip":
        return "pip" if (has_pip or not has_uv) else "uv"
    if has_pip:
        return "pip"
    if has_uv:
        return "uv"
    return None


def _read_dist_text(dist: importlib.metadata.Distribution, filename: str) -> str | None:
    try:
        return dist.read_text(filename)
    except OSError:
        return None


def _find_distribution() -> importlib.metadata.Distribution | None:
    try:
        dist = importlib.metadata.distribution("ghosthand")
    except importlib.metadata.PackageNotFoundError:
        return None
    # `python -m ghosthand.cli` invoked from the repo root puts cwd on sys.path[0], so
    # importlib.metadata finds local `ghosthand.egg-info` before site-packages `.dist-info`,
    # hiding `direct_url.json` and `INSTALLER`. Prefer the installed site-packages metadata.
    if (
        _read_dist_text(dist, "direct_url.json") is None
        and _read_dist_text(dist, "INSTALLER") is None
    ):
        dist_path = getattr(dist, "_path", None)
        if dist_path is not None and str(dist_path).endswith(".egg-info"):
            search_paths = list(
                dict.fromkeys(
                    p
                    for p in (
                        sysconfig.get_path("purelib"),
                        sysconfig.get_path("platlib"),
                    )
                    if p
                )
            )
            if search_paths:
                for candidate in importlib.metadata.distributions(path=search_paths):
                    name = candidate.metadata.get("Name")
                    if isinstance(name, str) and name.lower() == "ghosthand":
                        return candidate
                if not any(
                    _is_subpath(Path(dist_path), Path(site_dir))
                    for site_dir in search_paths
                ):
                    return None
    return dist


def detect_installation() -> InstallInfo:
    """Classify how ghosthand is installed based on package metadata and sys.prefix (never cwd)."""
    pkg_dir = _package_dir()
    dist = _find_distribution()
    if dist is None:
        candidate = pkg_dir.parent
        source_dir = candidate if (candidate / "pyproject.toml").is_file() else None
        commit = read_git_commit(source_dir) if source_dir is not None else None
        return InstallInfo(
            install_mode="source_uninstalled",
            installed_version=None,
            installer=_detect_installer(None),
            source_dir=source_dir,
            git_commit=commit,
        )

    installed_version = dist.version
    installer = _detect_installer(_read_dist_text(dist, "INSTALLER"))
    prefix = Path(sys.prefix)

    if (prefix / "uv-receipt.toml").is_file():
        return InstallInfo("uv_tool", installed_version, installer or "uv", None, None)
    if (prefix / "pipx_metadata.json").is_file():
        return InstallInfo("pipx", installed_version, installer, None, None)

    direct_url_raw = _read_dist_text(dist, "direct_url.json")
    direct_url: dict[str, Any] | None = None
    if direct_url_raw:
        try:
            parsed = json.loads(direct_url_raw)
        except ValueError:
            parsed = None
        if isinstance(parsed, dict):
            direct_url = parsed

    if direct_url is not None and "vcs_info" in direct_url:
        return InstallInfo("vcs", installed_version, installer, None, None)

    in_venv = _in_venv()
    externally_managed = _is_externally_managed()

    if direct_url is not None and "dir_info" in direct_url and isinstance(
        direct_url.get("url"), str
    ):
        local_path = _file_url_to_path(direct_url["url"])
        resolved_local = local_path.resolve() if local_path is not None else None
        dir_info = direct_url.get("dir_info")
        is_editable = isinstance(dir_info, dict) and dir_info.get("editable") is True
        live_checkout = (
            is_editable
            and resolved_local is not None
            and _is_subpath(pkg_dir, resolved_local)
        )
        commit = (
            read_git_commit(resolved_local)
            if live_checkout and resolved_local is not None
            else None
        )
        if not in_venv or externally_managed:
            return InstallInfo("system", installed_version, installer, resolved_local, commit)
        if (
            live_checkout
            and resolved_local is not None
            and resolve_git_dir(resolved_local) is not None
        ):
            return InstallInfo("editable", installed_version, installer, resolved_local, commit)
        return InstallInfo("local_non_git", installed_version, installer, resolved_local, None)

    if not in_venv or externally_managed:
        return InstallInfo("system", installed_version, installer, None, None)
    return InstallInfo("pypi", installed_version, installer, None, None)


def _suggested_upgrade_command(info: InstallInfo) -> str:
    exe = sys.executable
    if info.install_mode == "uv_tool":
        return "uv tool upgrade ghosthand"
    if info.install_mode == "pipx":
        return "pipx upgrade ghosthand"
    if info.install_mode == "vcs":
        vcs_url = f"git+https://github.com/{_OFFICIAL_REPO}.git"
        if info.installer == "uv":
            return f'uv pip install --python "{exe}" --upgrade "{vcs_url}"'
        return f'"{exe}" -m pip install --upgrade "{vcs_url}"'
    if info.install_mode == "pypi":
        if info.installer == "uv":
            return f'uv pip install --python "{exe}" --upgrade ghosthand'
        return f'"{exe}" -m pip install --upgrade ghosthand'
    if info.install_mode == "source_uninstalled":
        target = str(info.source_dir or ".")
        if info.installer == "uv":
            return f'uv pip install --python "{exe}" -e "{target}"'
        return f'"{exe}" -m pip install -e "{target}"'
    if info.install_mode == "local_non_git":
        target = str(info.source_dir or "<repo-dir>")
        if info.installer == "uv":
            return f'uv pip install --python "{exe}" -e "{target}"'
        return f'"{exe}" -m pip install -e "{target}"'
    # system / externally managed
    if info.installer == "uv":
        return "uv tool upgrade ghosthand"
    return "Install ghosthand in a dedicated virtual environment (or use `uv tool upgrade ghosthand` / `pipx upgrade ghosthand`)"


def _suggested_editable_reinstall_command(installer: str | None) -> str:
    exe = sys.executable
    if installer == "uv":
        return f'uv pip install --python "{exe}" -e .'
    return f'"{exe}" -m pip install -e .'


def _launcher_path() -> str | None:
    target = installer_mod.bin_dir() / installer_mod._LAUNCHER
    if target.is_file() or target.is_symlink():
        return str(target)
    return None


def daemon_mismatch(
    status: dict[str, Any],
    code_version: str,
    git_commit: str | None,
    *,
    install_mode: str | None = None,
) -> bool:
    has_version = isinstance(status.get("version"), str)
    if not has_version or status.get("version") != code_version:
        return True
    if install_mode is not None and install_mode not in _GIT_SOURCE_MODES:
        return False
    daemon_commit = (
        status.get("git_commit") if isinstance(status.get("git_commit"), str) else None
    )
    return daemon_commit != git_commit


def version_info() -> dict[str, Any]:
    """Collect version, installation source, pure-Python Git commit, and daemon summary."""
    info = detect_installation()
    daemon_summary: dict[str, Any]
    try:
        raw_status = ipc.request("daemon.status", start=False)
    except ClientError as exc:
        if exc.error_code == "DAEMON_NOT_RUNNING":
            daemon_summary = {"running": False}
        else:
            raise
    else:
        status = raw_status if isinstance(raw_status, dict) else {}
        has_version = isinstance(status.get("version"), str)
        daemon_ver = status.get("version") if has_version else None
        daemon_commit = (
            status.get("git_commit") if isinstance(status.get("git_commit"), str) else None
        )
        daemon_summary = {
            "running": True,
            "pid": status.get("pid"),
            "version": daemon_ver,
            "git_commit": daemon_commit,
            "mismatch": daemon_mismatch(
                status,
                __version__,
                info.git_commit,
                install_mode=info.install_mode,
            ),
        }
    return {
        "name": "ghosthand",
        "version": __version__,
        "code_version": __version__,
        "installed_version": info.installed_version,
        "install_mode": info.install_mode,
        "installer": info.installer,
        "source_dir": str(info.source_dir) if info.source_dir is not None else None,
        "git_commit": info.git_commit,
        "python": platform.python_version(),
        "executable": sys.executable,
        "launcher": _launcher_path(),
        "daemon": daemon_summary,
    }


def _run_git(
    repo_dir: Path,
    args: list[str],
    *,
    readonly: bool,
    timeout: float,
) -> subprocess.CompletedProcess[str]:
    env = dict(os.environ)
    env["GIT_TERMINAL_PROMPT"] = "0"
    if readonly:
        env["GIT_OPTIONAL_LOCKS"] = "0"
    with tempfile.TemporaryDirectory(prefix="ghosthand-git-hooks-") as empty_hooks:
        cmd = [
            "git",
            "-c",
            "submodule.recurse=false",
            "-c",
            f"core.hooksPath={empty_hooks}",
            *args,
        ]
        try:
            return subprocess.run(
                cmd,
                cwd=str(repo_dir),
                env=env,
                stdin=subprocess.DEVNULL,
                capture_output=True,
                text=True,
                encoding="utf-8",
                errors="replace",
                timeout=timeout,
                check=False,
            )
        except FileNotFoundError as exc:
            raise ClientError(
                "GIT_NOT_FOUND", "git executable not found on PATH"
            ) from exc
        except subprocess.TimeoutExpired as exc:
            raise ClientError(
                "UPDATE_TIMEOUT",
                f"git {' '.join(args[:2])} timed out after {int(timeout)}s",
            ) from exc


def _validate_origin_urls(repo_dir: Path) -> tuple[str, str]:
    raw_proc = _run_git(
        repo_dir,
        ["config", "--get", "remote.origin.url"],
        readonly=True,
        timeout=_GIT_READONLY_TIMEOUT,
    )
    expanded_proc = _run_git(
        repo_dir,
        ["remote", "get-url", "origin"],
        readonly=True,
        timeout=_GIT_READONLY_TIMEOUT,
    )
    raw_url = raw_proc.stdout.strip()
    expanded_url = expanded_proc.stdout.strip()
    if raw_proc.returncode != 0 or expanded_proc.returncode != 0 or not raw_url or not expanded_url:
        raise ClientError(
            "UPDATE_UNTRUSTED_SOURCE",
            "Git remote 'origin' is missing or unreadable; refusing to update",
        )
    if not is_official_url(raw_url) or not is_official_url(expanded_url):
        safe_raw = redact_url(raw_url, standalone=True)
        safe_expanded = redact_url(expanded_url, standalone=True)
        raise ClientError(
            "UPDATE_UNTRUSTED_SOURCE",
            f"Refusing to update from non-official or rewritten origin URL "
            f"(raw={safe_raw}, resolved={safe_expanded}); "
            f"expected official https://github.com/{_OFFICIAL_REPO}[.git] or git@github.com:{_OFFICIAL_REPO}[.git]",
            {"raw_url": safe_raw, "expanded_url": safe_expanded},
        )
    return raw_url, expanded_url


def _git_operation_in_progress(repo_dir: Path) -> bool:
    git_dir = resolve_git_dir(repo_dir)
    if git_dir is None:
        return False
    markers = (
        "MERGE_HEAD",
        "REBASE_HEAD",
        "CHERRY_PICK_HEAD",
        "REVERT_HEAD",
        "rebase-merge",
        "rebase-apply",
    )
    return any((git_dir / name).exists() for name in markers)


def _current_branch(repo_dir: Path) -> str | None:
    proc = _run_git(
        repo_dir,
        ["symbolic-ref", "--quiet", "--short", "HEAD"],
        readonly=True,
        timeout=_GIT_READONLY_TIMEOUT,
    )
    if proc.returncode != 0:
        return None
    branch = proc.stdout.strip()
    return branch or None


def _current_head(repo_dir: Path) -> str:
    proc = _run_git(
        repo_dir,
        ["rev-parse", "HEAD"],
        readonly=True,
        timeout=_GIT_READONLY_TIMEOUT,
    )
    sha = proc.stdout.strip()
    if proc.returncode != 0 or not _COMMIT_RE.fullmatch(sha):
        raise ClientError(
            "UPDATE_BLOCKED",
            f"Cannot determine current Git HEAD: {redact_url(proc.stderr.strip())}",
        )
    return sha.lower()


def _is_worktree_dirty(repo_dir: Path) -> bool:
    proc = _run_git(
        repo_dir,
        ["status", "--porcelain", "--untracked-files=normal"],
        readonly=True,
        timeout=_GIT_READONLY_TIMEOUT,
    )
    if proc.returncode != 0:
        raise ClientError(
            "UPDATE_BLOCKED",
            f"Cannot inspect Git worktree status: {redact_url(proc.stderr.strip())}",
        )
    return bool(proc.stdout.strip())


def _is_ancestor(repo_dir: Path, ancestor: str, descendant: str) -> bool:
    proc = _run_git(
        repo_dir,
        ["merge-base", "--is-ancestor", ancestor, descendant],
        readonly=True,
        timeout=_GIT_READONLY_TIMEOUT,
    )
    return proc.returncode == 0


def _require_editable_repo(info: InstallInfo) -> Path:
    if info.install_mode != "editable" or info.source_dir is None:
        suggested = _suggested_upgrade_command(info)
        raise ClientError(
            "UPDATE_UNSUPPORTED",
            f"In-place `ghosthand update` requires an editable Git checkout in a dedicated venv "
            f"(detected install_mode={info.install_mode}). Suggested upgrade: {suggested}",
            {
                "install_mode": info.install_mode,
                "installer": info.installer,
                "suggested_command": suggested,
            },
        )
    return info.source_dir


def _collect_blockers(
    branch: str | None, dirty: bool, op_in_progress: bool
) -> list[str]:
    blockers: list[str] = []
    if op_in_progress:
        blockers.append("git_operation_in_progress")
    if branch is None:
        blockers.append("detached_head")
    elif branch != "main":
        blockers.append(f"not_on_main:{branch}")
    if dirty:
        blockers.append("dirty_worktree")
    return blockers


def _parse_ls_remote_main(stdout: str) -> str | None:
    for line in stdout.splitlines():
        parts = line.strip().split()
        if len(parts) >= 2 and parts[1] == "refs/heads/main" and _COMMIT_RE.fullmatch(parts[0]):
            return parts[0].lower()
    return None


def check_update() -> dict[str, Any]:
    """Read-only update check via `git ls-remote origin refs/heads/main` (no fetch, no daemon stop)."""
    info = detect_installation()
    repo_dir = _require_editable_repo(info)
    _validate_origin_urls(repo_dir)

    current_sha = _current_head(repo_dir)
    branch = _current_branch(repo_dir)
    dirty = _is_worktree_dirty(repo_dir)
    op_in_progress = _git_operation_in_progress(repo_dir)
    blockers = _collect_blockers(branch, dirty, op_in_progress)

    ls_proc = _run_git(
        repo_dir,
        ["ls-remote", "origin", "refs/heads/main"],
        readonly=True,
        timeout=_GIT_READONLY_TIMEOUT,
    )
    if ls_proc.returncode != 0:
        raise ClientError(
            "UPDATE_CHECK_FAILED",
            f"Failed to query origin/main: {redact_url(ls_proc.stderr.strip()) or 'git ls-remote failed'}",
        )
    target_sha = _parse_ls_remote_main(ls_proc.stdout)
    if target_sha is None:
        raise ClientError(
            "UPDATE_CHECK_FAILED",
            "Remote origin did not report refs/heads/main",
        )

    if target_sha == current_sha:
        status = "up_to_date"
        ancestry = "equal"
    else:
        cat_proc = _run_git(
            repo_dir,
            ["cat-file", "-e", f"{target_sha}^{{commit}}"],
            readonly=True,
            timeout=_GIT_READONLY_TIMEOUT,
        )
        if cat_proc.returncode == 0:
            if _is_ancestor(repo_dir, "HEAD", target_sha):
                status = "behind"
                ancestry = "behind"
            elif _is_ancestor(repo_dir, target_sha, "HEAD"):
                status = "local_ahead"
                ancestry = "local_ahead"
            else:
                status = "diverged"
                ancestry = "diverged"
        else:
            status = "remote_changed"
            ancestry = "unknown"

    return {
        "check": True,
        "status": status,
        "ancestry": ancestry,
        "branch": branch,
        "current_sha": current_sha,
        "target_sha": target_sha,
        "dirty": dirty,
        "blockers": blockers,
        "source_dir": str(repo_dir),
    }


def _load_toml(text: str) -> dict[str, Any]:
    if sys.version_info >= (3, 11):
        import tomllib
    else:
        import tomli as tomllib
    data = tomllib.loads(text)
    if not isinstance(data, dict):
        raise TypeError("TOML root must be a table")
    return data


def _packaging_snapshot(data: dict[str, Any]) -> dict[str, Any]:
    raw_project = data.get("project")
    project: dict[str, Any] = raw_project if isinstance(raw_project, dict) else {}
    raw_tool = data.get("tool")
    tool: dict[str, Any] = raw_tool if isinstance(raw_tool, dict) else {}
    return {
        "build-system": data.get("build-system"),
        "project.dependencies": project.get("dependencies"),
        "project.optional-dependencies": project.get("optional-dependencies"),
        "project.requires-python": project.get("requires-python"),
        "project.scripts": project.get("scripts"),
        "project.gui-scripts": project.get("gui-scripts"),
        "project.entry-points": project.get("entry-points"),
        "tool.setuptools": tool.get("setuptools"),
    }


def _check_packaging_changes(
    repo_dir: Path, pinned_sha: str, installer: str | None
) -> None:
    diff_proc = _run_git(
        repo_dir,
        ["diff", "--name-only", "HEAD", pinned_sha],
        readonly=True,
        timeout=_GIT_READONLY_TIMEOUT,
    )
    if diff_proc.returncode != 0:
        raise ClientError(
            "UPDATE_BLOCKED",
            f"Cannot inspect incoming changes: {redact_url(diff_proc.stderr.strip())}",
        )
    changed_files = {
        line.strip().replace("\\", "/")
        for line in diff_proc.stdout.splitlines()
        if line.strip()
    }
    reinstall_cmd = _suggested_editable_reinstall_command(installer)
    dev_hint = ' (or add `"[dev]"` on development machines)'

    if "MANIFEST.in" in changed_files:
        raise ClientError(
            "UPDATE_BLOCKED",
            f"Incoming update modifies MANIFEST.in; update manually and reinstall: "
            f"`git pull --ff-only origin main` then `{reinstall_cmd}`{dev_hint}",
            {
                "reason": "manifest_changed",
                "changed_files": ["MANIFEST.in"],
                "installer": installer,
                "suggested_command": reinstall_cmd,
            },
        )

    if "pyproject.toml" not in changed_files:
        return

    show_proc = _run_git(
        repo_dir,
        ["show", f"{pinned_sha}:pyproject.toml"],
        readonly=True,
        timeout=_GIT_READONLY_TIMEOUT,
    )
    if show_proc.returncode != 0:
        raise ClientError(
            "UPDATE_BLOCKED",
            f"Cannot inspect target pyproject.toml; update manually with `{reinstall_cmd}`{dev_hint}",
            {
                "reason": "pyproject_unreadable",
                "installer": installer,
                "suggested_command": reinstall_cmd,
            },
        )
    try:
        current_toml = _load_toml((repo_dir / "pyproject.toml").read_text(encoding="utf-8"))
        target_toml = _load_toml(show_proc.stdout)
    except Exception as exc:
        raise ClientError(
            "UPDATE_BLOCKED",
            f"Cannot parse pyproject.toml ({type(exc).__name__}); update manually with `{reinstall_cmd}`{dev_hint}",
            {
                "reason": "pyproject_parse_failed",
                "installer": installer,
                "suggested_command": reinstall_cmd,
            },
        ) from exc

    current_snap = _packaging_snapshot(current_toml)
    target_snap = _packaging_snapshot(target_toml)
    changed_keys = [
        key for key in current_snap if current_snap[key] != target_snap[key]
    ]
    if changed_keys:
        raise ClientError(
            "UPDATE_BLOCKED",
            f"Incoming update changes packaging metadata in pyproject.toml "
            f"({', '.join(changed_keys)}); pull and reinstall manually: "
            f"`git pull --ff-only origin main` then `{reinstall_cmd}`{dev_hint}",
            {
                "reason": "packaging_changed",
                "changed_keys": changed_keys,
                "installer": installer,
                "suggested_command": reinstall_cmd,
            },
        )


def _acquire_exclusive_daemon_lock() -> tuple[Any, bool]:
    """Acquire daemon.lock directly or via atomic `daemon.stop_if_idle` without auto-restarting."""
    lock_path = ipc.state_dir() / ipc.LOCK_FILE
    handle = ipc.try_lock(lock_path)
    if handle is not None:
        return handle, False

    daemon_stopped = False
    try:
        ipc.request("daemon.stop_if_idle", start=False)
    except ClientError as exc:
        if exc.error_code == "DAEMON_BUSY":
            active = exc.details.get("active_requests")
            count = f" ({active} active)" if active is not None else ""
            raise ClientError(
                "DAEMON_BUSY",
                f"Cannot update while the daemon has active in-flight requests{count}; "
                "wait for them to finish and retry",
                exc.details,
            ) from exc
        if exc.error_code == "UNKNOWN_ACTION" or (
            exc.error_code == "INVALID_ARGUMENT"
            and "unknown action" in str(exc).lower()
        ):
            raise ClientError(
                "UPDATE_BLOCKED",
                "Running daemon does not support safe idle shutdown (older version). "
                "Confirm no ghosthand tasks are running, run `ghosthand daemon stop`, then retry `ghosthand update`.",
            ) from exc
        if exc.error_code not in ("DAEMON_NOT_RUNNING", "DAEMON_STOPPING"):
            raise
    else:
        daemon_stopped = True

    deadline = time.monotonic() + _LOCK_WAIT_TIMEOUT
    while time.monotonic() < deadline:
        handle = ipc.try_lock(lock_path)
        if handle is not None:
            return handle, daemon_stopped
        time.sleep(_LOCK_POLL_INTERVAL)
    raise ClientError(
        "DAEMON_STOP_TIMEOUT",
        f"Timed out after {int(_LOCK_WAIT_TIMEOUT)}s waiting for the ghosthand daemon to release its lock; "
        "run `ghosthand daemon stop` and retry",
    )


def _run_smoke_test(repo_dir: Path) -> str:
    """Verify the updated package imports and reports its version cleanly."""
    try:
        proc = subprocess.run(
            [sys.executable, "-m", "ghosthand.cli", "--version"],
            cwd=str(repo_dir),
            stdin=subprocess.DEVNULL,
            capture_output=True,
            text=True,
            encoding="utf-8",
            errors="replace",
            timeout=_SMOKE_TIMEOUT,
            check=False,
        )
    except (OSError, subprocess.TimeoutExpired) as exc:
        raise RuntimeError(f"smoke test failed to run: {exc}") from exc
    out = proc.stdout.strip()
    if proc.returncode != 0 or not out.startswith("ghosthand "):
        detail = proc.stderr.strip() or out or f"exit code {proc.returncode}"
        raise RuntimeError(f"smoke test failed: {detail}")
    return out[len("ghosthand ") :].strip()


def _sync_global_skill(
    *,
    old_templates: Mapping[str, str] | None,
    with_skill: bool,
    no_skill: bool,
    force: bool,
) -> tuple[dict[str, Any], bool]:
    if no_skill:
        return {"status": "skipped", "message": "Skill sync skipped (--no-skill)"}, False

    new_templates = skill.templates()
    template_changed = (
        old_templates is not None
        and skill.templates_differ(old_templates, new_templates)
    )
    global_dir = skill.global_skills_dir()
    try:
        current = skill.status(global_dir, legacy_templates=old_templates)
    except ClientError as exc:
        return {
            "status": "error",
            "warning": f"Could not inspect global Skill: {exc}",
            "message": f"Skill check failed: {exc}",
        }, template_changed

    state = current["status"]
    if state in ("symlink", "conflict"):
        return {
            "path": current["path"],
            "status": state,
            "warning": current["message"],
            "message": current["message"],
        }, template_changed

    if state == "not_installed":
        if not with_skill:
            return current, template_changed
        try:
            report = skill.install(
                global_dir, force=force, legacy_templates=old_templates
            )
        except ClientError as exc:
            return {
                "path": current["path"],
                "status": "error",
                "warning": f"Could not install global Skill: {exc}",
                "message": f"Skill install failed: {exc}",
            }, template_changed
        return report, template_changed

    if state == "up_to_date":
        # Re-run install() so legacy unmarked files matching the templates get stamped with the marker.
        try:
            report = skill.install(
                global_dir, force=False, legacy_templates=old_templates
            )
        except ClientError as exc:
            return {
                "path": current["path"],
                "status": "error",
                "warning": f"Could not stamp global Skill marker: {exc}",
                "message": f"Skill sync failed: {exc}",
            }, template_changed
        return report, template_changed

    if state == "outdated":
        try:
            report = skill.install(
                global_dir, force=False, legacy_templates=old_templates
            )
        except ClientError as exc:
            return {
                "path": current["path"],
                "status": "error",
                "warning": f"Could not update global Skill: {exc}",
                "message": f"Skill update failed: {exc}",
            }, template_changed
        return report, template_changed

    # state == "modified"
    if not force:
        raw_files = current.get("files")
        skill_dir = Path(str(current["path"])).parent
        modified_paths = (
            [
                str(skill_dir / name)
                for name in skill.SKILL_FILES
                if raw_files.get(name) == "modified"  # pyright: ignore[reportUnknownMemberType]
            ]
            if isinstance(raw_files, dict)
            else []
        )
        target_label = ", ".join(modified_paths) if modified_paths else str(current["path"])
        warning = (
            f"Global Skill at {target_label} was modified locally and was kept unchanged; "
            "run `ghosthand skill install --force` to overwrite it."
        )
        return {
            "path": current["path"],
            "status": "modified_skipped",
            "warning": warning,
            "message": f"Skill modified (skipped): {target_label}",
        }, template_changed

    try:
        report = skill.install(global_dir, force=True, legacy_templates=old_templates)
    except ClientError as exc:
        return {
            "path": current["path"],
            "status": "error",
            "warning": f"Could not overwrite global Skill: {exc}",
            "message": f"Skill update failed: {exc}",
        }, template_changed
    return report, template_changed


def run_update(
    *,
    check: bool = False,
    with_skill: bool = False,
    no_skill: bool = False,
    force: bool = False,
) -> dict[str, Any]:
    """Check or apply a fast-forward update for an editable Git installation of ghosthand."""
    if with_skill and no_skill:
        raise ClientError(
            "INVALID_ARGUMENT", "--with-skill and --no-skill are mutually exclusive"
        )
    if force and (check or no_skill):
        raise ClientError(
            "INVALID_ARGUMENT", "--force cannot be combined with --check or --no-skill"
        )
    if check:
        return check_update()

    # Step 1: read-only preflight
    info = detect_installation()
    repo_dir = _require_editable_repo(info)
    _validate_origin_urls(repo_dir)

    if _git_operation_in_progress(repo_dir):
        raise ClientError(
            "UPDATE_BLOCKED",
            "A Git merge, rebase, or cherry-pick is in progress; resolve it before updating",
        )
    branch = _current_branch(repo_dir)
    if branch is None:
        raise ClientError(
            "UPDATE_BLOCKED",
            "Repository is on a detached HEAD; switch to `main` before updating",
        )
    if branch != "main":
        raise ClientError(
            "UPDATE_BLOCKED",
            f"Repository is on branch `{branch}`; switch to `main` before updating",
        )
    if _is_worktree_dirty(repo_dir):
        raise ClientError(
            "UPDATE_BLOCKED",
            "Repository has uncommitted changes or untracked files; clean or commit them before updating",
        )
    current_sha = _current_head(repo_dir)

    # Step 2: pre-update Skill baseline and explicit --with-skill symlink/conflict preflight
    old_templates: dict[str, str] | None = None
    if not no_skill:
        old_templates = skill.templates()
        if with_skill:
            skill.preflight_writable(skill.global_skills_dir())

    # Step 3: fetch and semantic preflight (before touching worktree or stopping daemon)
    fetch_proc = _run_git(
        repo_dir,
        ["fetch", "origin", "refs/heads/main:refs/remotes/origin/main", "--no-tags"],
        readonly=False,
        timeout=_GIT_NETWORK_TIMEOUT,
    )
    if fetch_proc.returncode != 0:
        raise ClientError(
            "UPDATE_FETCH_FAILED",
            f"Failed to fetch origin/main: {redact_url(fetch_proc.stderr.strip()) or 'git fetch failed'}",
        )
    fh_proc = _run_git(
        repo_dir,
        ["rev-parse", "FETCH_HEAD"],
        readonly=True,
        timeout=_GIT_READONLY_TIMEOUT,
    )
    pinned_sha = fh_proc.stdout.strip().lower()
    if fh_proc.returncode != 0 or not _COMMIT_RE.fullmatch(pinned_sha):
        raise ClientError(
            "UPDATE_FETCH_FAILED",
            "Could not resolve FETCH_HEAD after fetching origin/main",
        )

    if pinned_sha == current_sha:
        skill_report, template_changed = _sync_global_skill(
            old_templates=old_templates,
            with_skill=with_skill,
            no_skill=no_skill,
            force=force,
        )
        result: dict[str, Any] = {
            "status": "up_to_date",
            "old_version": __version__,
            "new_version": __version__,
            "old_commit": current_sha,
            "new_commit": current_sha,
            "daemon_stopped": False,
            "source_dir": str(repo_dir),
            "skill": skill_report,
            "template_changed": template_changed,
        }
        return result

    if not _is_ancestor(repo_dir, "HEAD", pinned_sha):
        if _is_ancestor(repo_dir, pinned_sha, "HEAD"):
            raise ClientError(
                "UPDATE_DIVERGED",
                "Local `main` is ahead of `origin/main`; cannot fast-forward",
                {
                    "current_sha": current_sha,
                    "target_sha": pinned_sha,
                    "ancestry": "local_ahead",
                },
            )
        shallow_proc = _run_git(
            repo_dir,
            ["rev-parse", "--is-shallow-repository"],
            readonly=True,
            timeout=_GIT_READONLY_TIMEOUT,
        )
        if shallow_proc.returncode == 0 and shallow_proc.stdout.strip() == "true":
            raise ClientError(
                "UPDATE_BLOCKED",
                "Shallow clone cannot verify fast-forward ancestry; run `git fetch --unshallow` first",
                {"current_sha": current_sha, "target_sha": pinned_sha},
            )
        raise ClientError(
            "UPDATE_DIVERGED",
            "Local `main` has diverged from `origin/main`; cannot fast-forward",
            {
                "current_sha": current_sha,
                "target_sha": pinned_sha,
                "ancestry": "diverged",
            },
        )

    _check_packaging_changes(repo_dir, pinned_sha, info.installer)

    # Step 4: atomic idle daemon shutdown + hold daemon.lock across merge & smoke test
    lock, daemon_stopped = _acquire_exclusive_daemon_lock()
    try:
        # Step 5: re-verify pre-write invariants, fast-forward merge, verify HEAD, smoke test
        if (
            _git_operation_in_progress(repo_dir)
            or _current_branch(repo_dir) != "main"
            or _current_head(repo_dir) != current_sha
            or _is_worktree_dirty(repo_dir)
        ):
            raise ClientError(
                "UPDATE_BLOCKED",
                "Repository state changed before merge; aborting update without modifying files",
            )

        merge_proc = _run_git(
            repo_dir,
            [
                "merge",
                "--ff-only",
                "--no-autostash",
                "--no-overwrite-ignore",
                pinned_sha,
            ],
            readonly=False,
            timeout=_GIT_NETWORK_TIMEOUT,
        )
        if merge_proc.returncode != 0:
            actual = read_git_commit(repo_dir)
            raise ClientError(
                "UPDATE_FAILED",
                f"Fast-forward merge failed (worktree was not reset): "
                f"{redact_url(merge_proc.stderr.strip()) or 'git merge failed'}",
                {
                    "stage": "merge",
                    "old_commit": current_sha,
                    "target_commit": pinned_sha,
                    "actual_commit": actual,
                    "recovery": f"Inspect `git status` in {repo_dir} before retrying.",
                },
            )

        actual_commit = _current_head(repo_dir)
        if actual_commit != pinned_sha:
            raise ClientError(
                "UPDATE_FAILED",
                f"Post-merge HEAD ({actual_commit}) does not match expected commit ({pinned_sha})",
                {
                    "stage": "verify_head",
                    "old_commit": current_sha,
                    "target_commit": pinned_sha,
                    "actual_commit": actual_commit,
                    "recovery": f"Inspect `git log -n 5` in {repo_dir}.",
                },
            )

        try:
            new_version = _run_smoke_test(repo_dir)
        except RuntimeError as exc:
            raise ClientError(
                "UPDATE_FAILED",
                f"Updated to {pinned_sha[:8]}, but verification failed (worktree was not reset): {exc}",
                {
                    "stage": "smoke_test",
                    "old_commit": current_sha,
                    "target_commit": pinned_sha,
                    "actual_commit": actual_commit,
                    "recovery": (
                        f"Inspect the failure in {repo_dir} (previous_commit={current_sha}, "
                        f"current HEAD={actual_commit}); the worktree was left untouched for manual recovery."
                    ),
                },
            ) from exc
    finally:
        ipc.release_lock(lock)

    # Step 6: Skill sync finalization (after daemon.lock is released)
    skill_report, template_changed = _sync_global_skill(
        old_templates=old_templates,
        with_skill=with_skill,
        no_skill=no_skill,
        force=force,
    )
    result = {
        "status": "updated",
        "old_version": __version__,
        "new_version": new_version,
        "old_commit": current_sha,
        "new_commit": pinned_sha,
        "daemon_stopped": daemon_stopped,
        "source_dir": str(repo_dir),
        "skill": skill_report,
        "template_changed": template_changed,
    }
    if template_changed:
        result["project_skill_hint"] = (
            "Project-level Skills can be synced with `ghosthand skill install --project .` in each project directory."
        )
    return result
