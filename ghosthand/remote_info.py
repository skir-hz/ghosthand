"""Lightweight read-only remote host, user, root, and toolchain probe."""

from __future__ import annotations

import asyncio
import re
import shlex
from contextlib import suppress
from pathlib import Path, PurePosixPath
from typing import TYPE_CHECKING, Any, Literal

import anyio

from .backend import ProjectContext, RemoteConnection, RemoteFileSystem
from .errors import GhosthandError
from .exec_output import OutputBuffer, collect_streams

if TYPE_CHECKING:
    from .settings import Settings

_PROBE_OUTPUT_LIMIT = 16_384
_TOOL_NAMES = ("rg", "git", "grep", "python3", "sudo")
_MANIFEST_MARKERS = (
    "pyproject.toml",
    "package.json",
    "Cargo.toml",
    "go.mod",
    "pom.xml",
    "build.gradle",
    "build.gradle.kts",
    "composer.json",
    "Gemfile",
    "CMakeLists.txt",
    "Makefile",
    "setup.py",
)
_SOURCE_DIR_MARKERS = (
    "src",
    "app",
    "pkg",
    "cmd",
    "lib",
    "web",
    "frontend",
    "backend",
)
_PROBE_KEYS = frozenset(
    {
        "hostname",
        "user",
        "uid",
        "gid",
        "os_pretty",
        "kernel",
        "shell",
        "root_exists",
        "root_writable",
        *(f"tool_{name}" for name in _TOOL_NAMES),
    }
)
# Pure POSIX sh probe: no python3/awk/sed/grep dependency, single-line without "'" or "!"
# so shlex.quote produces a universal token safe across sh/bash/zsh/fish/csh login shells.
_PROBE_SCRIPT = (
    "r=$1; "
    'h=$(hostname 2>/dev/null || true); [ -n "$h" ] || h=$(uname -n 2>/dev/null || true); '
    'u=$(id -un 2>/dev/null || true); [ -n "$u" ] || u=$(whoami 2>/dev/null || true); '
    "uid=$(id -u 2>/dev/null || true); "
    "gid=$(id -g 2>/dev/null || true); "
    'os_pretty=""; '
    "for f in /etc/os-release /usr/lib/os-release; do "
    'if [ -r "$f" ]; then '
    'while IFS= read -r line || [ -n "$line" ]; do '
    'case "$line" in PRETTY_NAME=*) os_pretty=${line#PRETTY_NAME=}; break ;; esac; '
    'done < "$f"; '
    '[ -n "$os_pretty" ] && break; '
    "fi; "
    "done; "
    'k=$(uname -srm 2>/dev/null || true); [ -n "$k" ] || k=$(uname -a 2>/dev/null || true); '
    '[ -d "$r" ] && re=1 || re=0; '
    '[ -w "$r" ] && rw=1 || rw=0; '
    "command -v rg >/dev/null 2>&1 && t_rg=1 || t_rg=0; "
    "command -v git >/dev/null 2>&1 && t_git=1 || t_git=0; "
    "command -v grep >/dev/null 2>&1 && t_grep=1 || t_grep=0; "
    "command -v python3 >/dev/null 2>&1 && t_py=1 || t_py=0; "
    "command -v sudo >/dev/null 2>&1 && t_sudo=1 || t_sudo=0; "
    'printf "hostname=%s\\000user=%s\\000uid=%s\\000gid=%s\\000os_pretty=%s\\000kernel=%s\\000'
    "shell=%s\\000root_exists=%s\\000root_writable=%s\\000"
    'tool_rg=%s\\000tool_git=%s\\000tool_grep=%s\\000tool_python3=%s\\000tool_sudo=%s\\000" '
    '"$h" "$u" "$uid" "$gid" "$os_pretty" "$k" "${SHELL:-}" '
    '"$re" "$rw" "$t_rg" "$t_git" "$t_grep" "$t_py" "$t_sudo"'
)


def _unquote_os_release(raw: str) -> str:
    value = raw.strip()
    if len(value) >= 2 and value[0] == value[-1] and value[0] in ('"', "'"):
        quote = value[0]
        inner = value[1:-1]
        if quote == '"':
            inner = re.sub(r'\\([\\"$`])', r"\1", inner)
        return inner.strip()
    return value


def _parse_int(raw: str) -> int | None:
    return (
        int(raw)
        if 0 < len(raw) <= 20 and raw.isascii() and raw.isdecimal()
        else None
    )


def _parse_probe_output(raw_stdout: str | bytes | None) -> dict[str, str]:
    if isinstance(raw_stdout, bytes):
        text = raw_stdout.decode("utf-8", errors="replace")
    elif isinstance(raw_stdout, str):
        text = raw_stdout
    else:
        text = ""
    parsed: dict[str, str] = {}
    for record in text.split("\0"):
        if not record:
            continue
        key, sep, value = record.partition("=")
        if sep and key in _PROBE_KEYS:
            if key in parsed:
                raise GhosthandError("IO_ERROR", "Remote info probe failed")
            parsed[key] = value.strip()
    if parsed.keys() != _PROBE_KEYS:
        raise GhosthandError("IO_ERROR", "Remote info probe failed")
    return parsed


def _path_matches(path: Path, kind: Literal["file", "dir", "any"]) -> bool:
    try:
        if kind == "file":
            return path.is_file()
        if kind == "dir":
            return path.is_dir()
        return path.exists()
    except OSError:
        return False


def _ops_target_hint(
    settings: Settings, resolved_root: PurePosixPath
) -> str | None:
    if (
        settings.mode_explicit
        or settings.mode != "remote-workspace"
        or settings.project_dir is None
    ):
        return None
    project_dir = settings.project_dir
    env_name = (
        settings.env_file.name if settings.env_file is not None else ".ghosthand.env"
    )
    has_manifest = any(
        _path_matches(project_dir / name, "file") for name in _MANIFEST_MARKERS
    )
    if str(resolved_root) == "/":
        has_git = _path_matches(project_dir / ".git", "any")
        has_src_dir = any(
            _path_matches(project_dir / name, "dir") for name in _SOURCE_DIR_MARKERS
        )
        if has_manifest or has_git or has_src_dir:
            return (
                "GHOSTHAND_MODE is unset (default: remote-workspace) with root=/ in a local repository; "
                "if you develop locally and use the remote host for deployment/ops, "
                f"set GHOSTHAND_MODE=ops-target in {env_name}"
            )
    elif has_manifest:
        return (
            "GHOSTHAND_MODE is unset (default: remote-workspace) in a directory with local project files; "
            "if you develop locally and use the remote host only for deployment/ops, "
            f"set GHOSTHAND_MODE=ops-target in {env_name}"
        )
    return None


async def gather_info(
    project: ProjectContext, details: dict[str, Any]
) -> dict[str, Any]:
    """Probe remote host identity, root writability, and installed helper tools in one round-trip."""
    settings = project.settings
    details["path"] = str(settings.root)

    async def _op(
        connection: RemoteConnection,
        _sftp: RemoteFileSystem,
        root: PurePosixPath,
    ) -> dict[str, Any]:
        details["path"] = str(root)
        clean_path = getattr(connection, "clean_path", None)
        path_prefix = (
            f"PATH={shlex.quote(clean_path)} "
            if isinstance(clean_path, str) and clean_path
            else ""
        )
        probe_cmd = (
            f"{path_prefix}sh -c {shlex.quote(_PROBE_SCRIPT)} sh {shlex.quote(str(root))}"
        )
        stdout_buf = OutputBuffer(_PROBE_OUTPUT_LIMIT)
        stderr_buf = OutputBuffer(_PROBE_OUTPUT_LIMIT)
        process = await connection.create_process(
            probe_cmd,
            request_pty=False,
            encoding="utf-8",
            errors="replace",
        )
        try:
            process.stdin.write_eof()
            exit_code = await asyncio.wait_for(
                collect_streams(process, stdout_buf, stderr_buf),
                timeout=10,
            )
        finally:
            process.close()
            aclose = getattr(process, "aclose", None)
            if aclose is not None:
                with anyio.move_on_after(3, shield=True), suppress(Exception):
                    await aclose()
        if exit_code != 0 or stdout_buf.total > _PROBE_OUTPUT_LIMIT:
            raise GhosthandError("IO_ERROR", "Remote info probe failed")
        parsed = _parse_probe_output(stdout_buf.head)

        uid = _parse_int(parsed.get("uid", ""))
        gid = _parse_int(parsed.get("gid", ""))
        user = parsed.get("user", "")
        resolved_wsl = project._resolved_wsl if settings.is_wsl else None
        if resolved_wsl is not None:
            if not user:
                user = resolved_wsl[1]
            if uid is None and resolved_wsl[2] >= 0:
                uid = resolved_wsl[2]

        os_pretty = _unquote_os_release(parsed.get("os_pretty", ""))
        kernel = parsed.get("kernel", "")
        os_summary = (
            f"{os_pretty} ({kernel})"
            if os_pretty and kernel
            else (os_pretty or kernel)
        )

        result: dict[str, Any] = {
            **details,
            "transport": "wsl" if settings.is_wsl else "ssh",
            "mode": settings.mode,
            "mode_explicit": settings.mode_explicit,
            "configured_root": str(settings.root),
            "root": str(root),
            "root_exists": parsed.get("root_exists") == "1",
            "root_writable": parsed.get("root_writable") == "1",
            "restrict_to_root": settings.effective_restrict_to_root,
            "readonly_roots": [str(p) for p in settings.readonly_roots],
            "writable_roots": [str(p) for p in settings.writable_roots],
            "sudo_enabled": bool(project.sudo_enabled),
            "output_limit": settings.output_limit,
            "hostname": parsed.get("hostname", ""),
            "user": user,
            "uid": uid,
            "gid": gid,
            "is_root": uid == 0,
            "os": os_summary,
            "kernel": kernel,
            "shell": parsed.get("shell", ""),
            "tools": {
                name: parsed.get(f"tool_{name}") == "1" for name in _TOOL_NAMES
            },
        }
        if resolved_wsl is not None:
            result["wsl_distro"] = resolved_wsl[0]
        hint = _ops_target_hint(settings, root)
        if hint is not None:
            result["hint"] = hint
        return result

    return await project._run_idempotent(_op)
