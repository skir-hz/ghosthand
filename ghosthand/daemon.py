"""Local session daemon: authenticated NDJSON over 127.0.0.1, pooling one SSHProject per project root.

Started in the background by the ghosthand CLI (or `python -m ghosthand.daemon`). Sudo policy comes
only from the user-level config.toml: no CLI flag, environment variable, or project dotenv setting can
enable sudo. The location of config.toml follows APPDATA / XDG_CONFIG_HOME as seen when the daemon starts.
"""

from __future__ import annotations

import asyncio
import hmac
import json
import math
import os
import secrets
import sys
import time
from collections.abc import AsyncIterator
from contextlib import asynccontextmanager, suppress
from dataclasses import dataclass
from pathlib import Path
from typing import IO, Any

from . import events
from ._git import read_git_commit
from ._version import __version__
from .errors import GhosthandError
from .ipc import (
    LOCK_FILE,
    MAX_REQUEST_BYTES,
    STATE_FILE,
    canonical_path,
    output_cache_dir,
    read_state,
    release_lock,
    state_dir,
    try_lock,
    user_config_path,
)
from .project import SSHProject
from .remote_files import MAX_BATCH_READ_FILES
from .settings import Settings, config_fingerprint, file_fingerprint, find_project_dir

if sys.version_info >= (3, 11):
    import tomllib
else:
    import tomli as tomllib

DEFAULT_IDLE_TIMEOUT = 1200
_REQUEST_READ_TIMEOUT = 30.0
_SHUTDOWN_DRAIN_TIMEOUT = 3.0
_CONFIG_KEYS = frozenset({"enable_sudo", "sudo_projects", "idle_timeout_seconds"})
_REQUIRED = object()
_NONE = type(None)

# action -> (SSHProject method, {parameter: (accepted types, default)}); names mirror the MCP tool arguments.
_PROJECT_ACTIONS: dict[str, tuple[str, dict[str, tuple[tuple[type, ...], object]]]] = {
    "info": ("ssh_info", {}),
    "ls": ("ssh_ls", {"rel_path": ((str,), "."), "max_entries": ((int,), 100)}),
    "stat": (
        "ssh_stat",
        {"rel_path": ((str,), _REQUIRED), "include_sha256": ((bool,), True)},
    ),
    "search": (
        "ssh_search",
        {
            "pattern": ((str,), _REQUIRED),
            "sub_path": ((str,), "."),
            "max_results": ((int,), 50),
            "include_hidden": ((bool,), False),
            "regex": ((bool,), False),
            "ignore_case": ((bool,), False),
            "globs": ((list, _NONE), None),
            "paths": ((list, _NONE), None),
        },
    ),
    "read": (
        "ssh_read_file",
        {
            "rel_path": ((str,), _REQUIRED),
            "start_line": ((int,), 1),
            "end_line": ((int, _NONE), None),
            "tail_lines": ((int, _NONE), None),
            "tail_bytes": ((int, _NONE), None),
            "max_chars": ((int, _NONE), None),
        },
    ),
    "read_files": (
        "ssh_read_files",
        {
            "files": ((list,), _REQUIRED),
            "max_chars": ((int, _NONE), None),
        },
    ),
    "write": (
        "ssh_write_file",
        {
            "rel_path": ((str,), _REQUIRED),
            "content": ((str,), _REQUIRED),
            "expected_sha256": ((str, _NONE), None),
            "create_only": ((bool,), False),
        },
    ),
    "patch": (
        "ssh_patch_file",
        {
            "rel_path": ((str,), _REQUIRED),
            "edits": ((list,), _REQUIRED),
            "expected_sha256": ((str,), _REQUIRED),
        },
    ),
    "pull": (
        "download_file",
        {
            "rel_path": ((str,), _REQUIRED),
            "local_path": ((str,), _REQUIRED),
            "force": ((bool,), False),
        },
    ),
    "push": (
        "upload_file",
        {
            "local_path": ((str,), _REQUIRED),
            "rel_path": ((str,), _REQUIRED),
            "expected_sha256": ((str, _NONE), None),
            "create_only": ((bool,), False),
            "mode": ((int, _NONE), None),
        },
    ),
    "sync": (
        "sync_directory",
        {
            "local_dir": ((str,), _REQUIRED),
            "rel_path": ((str,), _REQUIRED),
            "delete": ((bool,), False),
            "dry_run": ((bool,), False),
            "excludes": ((list, _NONE), None),
            "chown": ((str, _NONE), None),
            "mode": ((int, _NONE), None),
            "concurrency": ((int,), 4),
        },
    ),
    "exec": (
        "ssh_exec",
        {
            "command": ((str,), _REQUIRED),
            "cwd": ((str,), "."),
            "timeout": ((int,), 30),
            "max_output_chars": ((int, _NONE), None),
            "merge_stderr": ((bool,), False),
            "stdin": ((str, _NONE), None),
        },
    ),
    "output": (
        "ssh_output",
        {
            "output_id": ((str,), _REQUIRED),
            "stream": ((str,), "stdout"),
            "offset": ((int,), 0),
            "length": ((int, _NONE), None),
            "omitted_only": ((bool,), False),
        },
    ),
    "job_start": ("ssh_job_start", {"command": ((str,), _REQUIRED), "cwd": ((str,), ".")}),
    "job_status": (
        "ssh_job_status",
        {
            "job_id": ((str,), _REQUIRED),
            "offset": ((int,), 0),
            "length": ((int, _NONE), None),
            "tail_lines": ((int, _NONE), None),
        },
    ),
    "job_kill": ("ssh_job_kill", {"job_id": ((str,), _REQUIRED)}),
    "job_list": (
        "ssh_job_list",
        {"max_results": ((int,), 50), "state": ((str,), "all")},
    ),
    "job_prune": (
        "ssh_job_prune",
        {
            "keep": ((int, _NONE), None),
            "older_than_days": ((int, float, _NONE), None),
            "prune_all": ((bool,), False),
        },
    ),
    "sudo": (
        "ssh_sudo_exec",
        {"argv": ((list,), _REQUIRED), "cwd": ((str,), "."), "timeout": ((int,), 30)},
    ),
}
# Read-only or abortable actions cancelled if the CLI client disconnects before receiving a reply.
# Mutating / non-idempotent actions (write, patch, push, non-dry-run sync, job_start, job_kill, job_prune,
# daemon.*) stay excluded so a late disconnect cannot abort them mid-commit; sync with dry_run=True is read-only
# and cancelled on disconnect.
_CANCELLABLE_ACTIONS = frozenset(
    {
        "info",
        "ls",
        "stat",
        "search",
        "read",
        "read_files",
        "pull",
        "exec",
        "output",
        "job_status",
        "job_list",
        "sudo",
    }
)
_LOCK_RETRY_ATTEMPTS = 13
_LOCK_RETRY_INTERVAL = 0.02


@dataclass(frozen=True)
class UserConfig:
    """Trusted user-level daemon policy; sudo_projects holds canonical (resolved, normcased) paths."""

    enable_sudo: bool = False
    sudo_projects: frozenset[str] = frozenset()
    idle_timeout_seconds: int = DEFAULT_IDLE_TIMEOUT

    def sudo_allowed(self, project_dir: Path) -> bool:
        return self.enable_sudo or canonical_path(project_dir) in self.sudo_projects


def load_user_config(path: Path) -> UserConfig:
    try:
        data = tomllib.loads(path.read_text(encoding="utf-8"))
    except FileNotFoundError:
        return UserConfig()
    except tomllib.TOMLDecodeError as exc:
        raise GhosthandError(
            "CONFIG_INVALID", f"Cannot parse user config {path}: {exc}"
        ) from exc
    except (OSError, UnicodeError) as exc:
        raise GhosthandError(
            "CONFIG_INVALID", f"Cannot read user config {path}: {exc}"
        ) from exc
    # Reject unknown keys so a typo cannot silently leave policy at an unexpected default.
    unknown = sorted(set(data) - _CONFIG_KEYS)
    if unknown:
        raise GhosthandError(
            "CONFIG_INVALID",
            f"Unknown key(s) in user config {path}: {', '.join(unknown)}; "
            "allowed keys are enable_sudo, sudo_projects, idle_timeout_seconds",
            fields=unknown,
        )
    enable = data.get("enable_sudo", False)
    if not isinstance(enable, bool):
        raise GhosthandError(
            "CONFIG_INVALID",
            f"Invalid enable_sudo in user config {path}: expected bool",
            fields=["enable_sudo"],
        )
    projects = data.get("sudo_projects", [])
    if not isinstance(projects, list) or not all(
        isinstance(item, str) and Path(item).expanduser().is_absolute()
        for item in projects
    ):
        raise GhosthandError(
            "CONFIG_INVALID",
            f"Invalid sudo_projects in user config {path}: expected list of absolute paths",
            fields=["sudo_projects"],
        )
    idle = data.get("idle_timeout_seconds", DEFAULT_IDLE_TIMEOUT)
    if isinstance(idle, bool) or not isinstance(idle, int) or idle < 1:
        raise GhosthandError(
            "CONFIG_INVALID",
            f"Invalid idle_timeout_seconds in user config {path}: expected int >= 1",
            fields=["idle_timeout_seconds"],
        )
    return UserConfig(
        enable_sudo=enable,
        sudo_projects=frozenset(
            canonical_path(Path(item).expanduser()) for item in projects
        ),
        idle_timeout_seconds=idle,
    )


def _arguments(action: str, params: object) -> dict[str, Any]:
    spec = _PROJECT_ACTIONS[action][1]
    if not isinstance(params, dict):
        raise GhosthandError("INVALID_ARGUMENT", "params must be an object")
    unknown = sorted(set(params) - set(spec))
    if unknown:
        raise GhosthandError(
            "INVALID_ARGUMENT", "Unknown parameters", fields=[str(n) for n in unknown]
        )
    arguments: dict[str, Any] = {}
    for name, (kinds, default) in spec.items():
        value = params.get(name, default)
        if (
            value is _REQUIRED
            or (isinstance(value, bool) and bool not in kinds)
            or not isinstance(value, kinds)
        ):
            raise GhosthandError(
                "INVALID_ARGUMENT", f"Missing or invalid parameter: {name}", fields=[name]
            )
        arguments[name] = value
    # Element checks the MCP layer gets from pydantic models.
    if action == "read":
        if (
            params.get("tail_lines") is not None
            or params.get("tail_bytes") is not None
        ) and (
            params.get("start_line") is not None
            or params.get("end_line") is not None
        ):
            raise GhosthandError(
                "INVALID_ARGUMENT",
                "tail_lines and tail_bytes cannot be combined with start_line or end_line",
                fields=["start_line", "end_line", "tail_lines", "tail_bytes"],
            )
        if arguments["max_chars"] is not None and arguments["max_chars"] < 100:
            raise GhosthandError(
                "INVALID_ARGUMENT",
                "max_chars must be an integer >= 100",
                fields=["max_chars"],
            )
    if action == "read_files":
        files = arguments["files"]
        if not 1 <= len(files) <= MAX_BATCH_READ_FILES:
            raise GhosthandError(
                "INVALID_ARGUMENT",
                f"files must contain between 1 and {MAX_BATCH_READ_FILES} items",
                fields=["files"],
            )
        for item in files:
            if (
                not isinstance(item, dict)
                or not (set(item) <= {"path", "start_line", "end_line"})
                or not isinstance(item.get("path"), str)
                or (
                    "start_line" in item
                    and (
                        isinstance(item["start_line"], bool)
                        or not isinstance(item["start_line"], int)
                        or item["start_line"] < 1
                    )
                )
                or (
                    "end_line" in item
                    and item["end_line"] is not None
                    and (
                        isinstance(item["end_line"], bool)
                        or not isinstance(item["end_line"], int)
                        or item["end_line"] < 1
                    )
                )
            ):
                raise GhosthandError(
                    "INVALID_ARGUMENT",
                    'files must be a list of {"path": str, "start_line"?: int >= 1, "end_line"?: int >= 1 | null}',
                    fields=["files"],
                )
        if arguments["max_chars"] is not None and arguments["max_chars"] < 100:
            raise GhosthandError(
                "INVALID_ARGUMENT",
                "max_chars must be an integer >= 100",
                fields=["max_chars"],
            )
    if action == "output" and arguments["stream"] not in ("stdout", "stderr"):
        raise GhosthandError(
            "INVALID_ARGUMENT", "stream must be stdout or stderr", fields=["stream"]
        )
    if action == "job_list" and arguments["state"] not in (
        "all",
        "running",
        "finished",
    ):
        raise GhosthandError(
            "INVALID_ARGUMENT",
            "state must be all, running, or finished",
            fields=["state"],
        )
    if action == "job_prune" and arguments["older_than_days"] is not None:
        try:
            finite = math.isfinite(arguments["older_than_days"])
        except OverflowError:
            finite = False
        if not finite:
            raise GhosthandError(
                "INVALID_ARGUMENT",
                "older_than_days must be finite",
                fields=["older_than_days"],
            )
    if (
        action == "search"
        and arguments["globs"] is not None
        and not all(isinstance(item, str) for item in arguments["globs"])
    ):
        raise GhosthandError(
            "INVALID_ARGUMENT", "globs must be a list of strings", fields=["globs"]
        )
    if action == "search" and arguments["paths"] is not None:
        if not arguments["paths"] or not all(
            isinstance(item, str) for item in arguments["paths"]
        ):
            raise GhosthandError(
                "INVALID_ARGUMENT",
                "paths must be a nonempty list of strings",
                fields=["paths"],
            )
        if arguments["sub_path"] != ".":
            raise GhosthandError(
                "INVALID_ARGUMENT",
                "Cannot combine paths with sub_path; pass either sub_path or paths",
                fields=["sub_path", "paths"],
            )
    if action == "sudo" and not all(isinstance(arg, str) for arg in arguments["argv"]):
        raise GhosthandError(
            "INVALID_ARGUMENT", "argv must be a list of strings", fields=["argv"]
        )
    if action == "sync":
        if arguments["excludes"] is not None and not all(
            isinstance(item, str) for item in arguments["excludes"]
        ):
            raise GhosthandError(
                "INVALID_ARGUMENT",
                "excludes must be a list of strings",
                fields=["excludes"],
            )
        if not 1 <= arguments["concurrency"] <= 16:
            raise GhosthandError(
                "INVALID_ARGUMENT",
                "concurrency must be an integer between 1 and 16",
                fields=["concurrency"],
            )
    if action == "patch" and not all(
        isinstance(edit, dict)
        and set(edit) == {"old_text", "new_text"}
        and all(isinstance(text, str) for text in edit.values())
        for edit in arguments["edits"]
    ):
        raise GhosthandError(
            "INVALID_ARGUMENT",
            'edits must be a list of {"old_text": str, "new_text": str}',
            fields=["edits"],
        )
    return arguments


def _ssh_config_fingerprint() -> tuple[int, int] | None:
    return file_fingerprint(Path.home() / ".ssh" / "config")


@dataclass(eq=False)
class ManagedSession:
    """Pooled project plus in-flight lease count; once retired it takes no new leases and closes when unused."""

    project: SSHProject
    env_fingerprint: tuple[tuple[int, int] | None, ...]
    config_fingerprint: tuple[int, int] | None
    ssh_config_fingerprint: tuple[int, int] | None = None
    leases: int = 0
    retired: bool = False
    close_task: asyncio.Task[None] | None = None


def _write_state(state: dict[str, Any]) -> None:
    path = state_dir() / STATE_FILE
    path.parent.mkdir(parents=True, exist_ok=True)
    temporary = path.with_name(f"{STATE_FILE}.{os.getpid()}.tmp")
    try:
        fd = os.open(temporary, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600)
        with os.fdopen(fd, "w", encoding="utf-8") as file:
            json.dump(state, file)
        attempts = 5 if os.name == "nt" else 1
        for attempt in range(attempts):
            try:
                os.replace(temporary, path)
                return
            except PermissionError:
                if attempt + 1 == attempts:
                    raise
                time.sleep(0.02)
    except BaseException:
        with suppress(OSError):
            temporary.unlink()
        raise


async def _wait_disconnect(reader: asyncio.StreamReader) -> None:
    """Return once the client closes or resets the socket (EOF or socket error)."""
    try:
        while await reader.read(4096):
            pass
    except OSError:
        pass


class Daemon:
    """Serves one NDJSON request per connection and pools SSHProject sessions by canonical project root."""

    def __init__(self, config_path: Path | None = None) -> None:
        self.config_path = config_path or user_config_path()
        self.token = secrets.token_urlsafe(32)
        self.port = 0
        self.started_at = time.time()
        self.version = __version__
        self.git_commit = read_git_commit()
        self.sessions: dict[tuple[Path, Path | None], ManagedSession] = {}
        # Sessions removed from the pool whose close has not finished; shutdown closes whatever is left here.
        self._retired: set[ManagedSession] = set()
        self._config = UserConfig()
        self._config_fingerprint: tuple[int, int] | None = None
        self._pool_lock = asyncio.Lock()
        self._stop = asyncio.Event()
        self._active = 0
        self._draining = False
        self._last_activity = time.monotonic()
        self._client_tasks: set[asyncio.Task[Any]] = set()

    def _user_config(self, *, force: bool = False) -> UserConfig:
        fingerprint = file_fingerprint(self.config_path)
        if force or fingerprint != self._config_fingerprint:
            # On parse failure keep the old fingerprint so every request reports CONFIG_INVALID until fixed.
            self._config = load_user_config(self.config_path)
            self._config_fingerprint = fingerprint
        return self._config

    def _unlink_state(self) -> None:
        state = read_state()
        if state is not None and state.get("token") == self.token:
            with suppress(FileNotFoundError):
                (state_dir() / STATE_FILE).unlink()

    def _retire(self, session_key: tuple[Path, Path | None]) -> ManagedSession:
        # Accepted trade-off: a retired session may briefly coexist with its replacement, and the two do not
        # share _write_lock / _sudo_slot, so in-flight work finishes undisturbed and new requests never wait for it.
        session = self.sessions.pop(session_key)
        session.retired = True
        self._retired.add(session)
        return session

    async def _close_session(self, session: ManagedSession) -> None:
        """Close a retired session exactly once; concurrent callers share one task that outlives their cancellation."""
        if session.close_task is None:
            session.close_task = asyncio.create_task(session.project.close())
            session.close_task.add_done_callback(
                lambda _: self._retired.discard(session)
            )
        await asyncio.shield(session.close_task)

    @asynccontextmanager
    async def _lease_project(
        self, start: Path | None, *, env_file: Path | None = None
    ) -> AsyncIterator[SSHProject]:
        """Yield the pooled project, keeping its session open until the last concurrent lease is released."""
        config = self._user_config()
        resolved_env: Path | None = None
        if env_file is not None:
            try:
                resolved_env = env_file.resolve()
            except (OSError, ValueError, RuntimeError) as exc:
                raise GhosthandError(
                    "CONFIG_INVALID", f"Invalid env file path: {env_file}"
                ) from exc
            root = resolved_env.parent
        else:
            assert start is not None
            try:
                exists = start.exists()
                is_dir = start.is_dir() if exists else False
            except (OSError, ValueError, RuntimeError) as exc:
                raise GhosthandError(
                    "INVALID_ARGUMENT", f"Invalid project_dir path: {start}"
                ) from exc
            if not exists:
                raise GhosthandError(
                    "INVALID_ARGUMENT",
                    f"Project directory does not exist: {start}",
                )
            if not is_dir:
                raise GhosthandError(
                    "INVALID_ARGUMENT",
                    f"Project directory is not a directory: {start} "
                    "(use --env-file for an env file path)",
                )
            try:
                root = find_project_dir(start)
            except (OSError, ValueError, RuntimeError) as exc:
                raise GhosthandError(
                    "INVALID_ARGUMENT", f"Invalid project_dir path: {start}"
                ) from exc
        session_key: tuple[Path, Path | None] = (root, resolved_env)
        old_session: ManagedSession | None = None
        leased: ManagedSession | None = None
        try:
            try:
                async with self._pool_lock:
                    try:
                        env_fingerprint = config_fingerprint(root, env_file=resolved_env)
                    except (OSError, ValueError, RuntimeError) as exc:
                        if resolved_env is not None:
                            raise GhosthandError(
                                "CONFIG_INVALID", f"Invalid env file path: {resolved_env}"
                            ) from exc
                        raise GhosthandError(
                            "INVALID_ARGUMENT", f"Invalid project_dir path: {root}"
                        ) from exc
                    session = self.sessions.get(session_key)
                    if session is not None:
                        ssh_fp = (
                            None
                            if session.project.settings.is_wsl
                            else _ssh_config_fingerprint()
                        )
                        if (
                            session.env_fingerprint != env_fingerprint
                            or session.config_fingerprint != self._config_fingerprint
                            or session.ssh_config_fingerprint != ssh_fp
                        ):
                            # Project dotenv, user config, or ~/.ssh/config changed: retire before rebuilding.
                            old_session = self._retire(session_key)
                            session = None
                    if session is None:
                        settings = Settings.from_env(
                            root, process_env=False, env_file=resolved_env
                        )
                        ssh_fp = None if settings.is_wsl else _ssh_config_fingerprint()
                        project = SSHProject(
                            settings,
                            sudo_enabled=config.sudo_allowed(root),
                            output_cache_dir=output_cache_dir(
                                root, env_file=resolved_env
                            ),
                        )
                        session = ManagedSession(
                            project,
                            env_fingerprint,
                            self._config_fingerprint,
                            ssh_fp,
                        )
                        self.sessions[session_key] = session
                    # Count the lease in the same critical section so no reload can see the session as idle.
                    session.leases += 1
                    leased = session
            finally:
                # Close outside _pool_lock; a busy old session is closed by its last lease instead.
                if old_session is not None and old_session.leases == 0:
                    await self._close_session(old_session)
            yield leased.project
        finally:
            if leased is not None:
                leased.leases -= 1
                if leased.retired and leased.leases == 0:
                    await self._close_session(leased)

    async def _close_sessions(self, *, force: bool = False) -> int:
        """Retire every pooled session and return how many; busy ones close on last release unless forced."""
        async with self._pool_lock:
            sessions = [self._retire(key) for key in list(self.sessions)]
        # Forced shutdown also covers sessions retired earlier that are still busy or closing.
        closing = (
            list(self._retired)
            if force
            else [session for session in sessions if session.leases == 0]
        )
        await asyncio.gather(*(self._close_session(session) for session in closing))
        return len(sessions)

    def _status(self) -> dict[str, Any]:
        config_error: str | None = None
        try:
            self._user_config()
        except GhosthandError as exc:
            config_error = str(exc)
        sessions: list[dict[str, Any]] = []
        for (root, env_file), session in self.sessions.items():
            conn = getattr(session.project, "_connection", None)
            entry: dict[str, Any] = {
                "project_dir": str(root),
                # Resolved user@distro / host once connected, configured target before.
                "target": session.project._effective_target(),
                "sudo_enabled": session.project.sudo_enabled,
                "connected": conn is not None and not conn.is_closed(),
            }
            if env_file is not None:
                entry["env_file"] = str(env_file)
            sessions.append(entry)
        payload: dict[str, Any] = {
            "pid": os.getpid(),
            "port": self.port,
            "started_at": self.started_at,
            "version": self.version,
            "git_commit": self.git_commit,
            "active_requests": max(0, self._active - 1),
            "uptime_seconds": round(time.time() - self.started_at),
            "idle_seconds": round(max(0.0, time.monotonic() - self._last_activity)),
            "idle_timeout_seconds": self._config.idle_timeout_seconds,
            "config_path": str(self.config_path),
            "executable": sys.executable,
            "sessions": sessions,
        }
        if config_error is not None:
            payload["config_error"] = config_error
        return payload

    async def _dispatch(self, request: dict[str, Any]) -> Any:
        if self._draining:
            raise GhosthandError("DAEMON_STOPPING", "Daemon is shutting down")
        action = request.get("action")
        if action == "daemon.status":
            return self._status()
        if action == "daemon.stop":
            self._draining = True
            # Remove daemon.json before returning so immediate follow-up clients don't race against the dying listener.
            self._unlink_state()
            return {"stopping": True}
        if action == "daemon.stop_if_idle":
            # Atomic on the single-threaded event loop: no await between checking _active and setting _draining.
            if self._active > 1:
                raise GhosthandError(
                    "DAEMON_BUSY",
                    "Daemon has active in-flight requests",
                    active_requests=self._active - 1,
                )
            self._draining = True
            self._unlink_state()
            return {"stopped": True}
        if action == "daemon.reload":
            # Validate config.toml before retiring healthy sessions.
            config = self._user_config(force=True)
            closed = await self._close_sessions()
            return {
                "closed_sessions": closed,
                "idle_timeout_seconds": config.idle_timeout_seconds,
            }
        if not isinstance(action, str) or action not in _PROJECT_ACTIONS:
            raise GhosthandError("INVALID_ARGUMENT", "Unknown action")
        project_dir = request.get("project_dir")
        env_file = request.get("env_file")
        if project_dir is not None and env_file is not None:
            raise GhosthandError(
                "INVALID_ARGUMENT", "project_dir and env_file cannot be combined"
            )
        if env_file is not None:
            if (
                not isinstance(env_file, str)
                or not env_file.strip()
                or "\0" in env_file
                or not Path(env_file).is_absolute()
            ):
                raise GhosthandError(
                    "INVALID_ARGUMENT", "env_file must be an absolute local path"
                )
            env_file_path: Path | None = Path(env_file)
            project_dir_path: Path | None = None
        else:
            if (
                not isinstance(project_dir, str)
                or not project_dir.strip()
                or "\0" in project_dir
                or not Path(project_dir).is_absolute()
            ):
                raise GhosthandError(
                    "INVALID_ARGUMENT", "project_dir must be an absolute local path"
                )
            env_file_path = None
            project_dir_path = Path(project_dir)
        arguments = _arguments(action, request.get("params", {}))
        async with self._lease_project(
            project_dir_path, env_file=env_file_path
        ) as project:
            try:
                return await getattr(project, _PROJECT_ACTIONS[action][0])(**arguments)
            except GhosthandError as exc:
                if action == "sudo" and exc.error_code == "SUDO_DISABLED":
                    if env_file_path is not None:
                        resolved_env = env_file_path.resolve()
                        project_root = resolved_env.parent
                        extra_details: dict[str, Any] = {
                            "config_path": str(self.config_path),
                            "project_dir": str(project_root),
                            "env_file": str(resolved_env),
                        }
                    else:
                        assert project_dir_path is not None
                        project_root = find_project_dir(project_dir_path)
                        extra_details = {
                            "config_path": str(self.config_path),
                            "project_dir": str(project_root),
                        }
                    raise GhosthandError(
                        "SUDO_DISABLED",
                        f"Desktop sudo approval is disabled for this project. Enable it in "
                        f"{self.config_path} by setting enable_sudo = true or adding "
                        f"{json.dumps(str(project_root))} to sudo_projects.",
                        **{
                            **exc.details,
                            **extra_details,
                        },
                    ) from exc
                raise

    async def _respond(
        self,
        request: object,
        *,
        on_event: events.EventCallback | None = None,
    ) -> dict[str, Any]:
        token = request.get("token") if isinstance(request, dict) else None
        if not isinstance(token, str) or not hmac.compare_digest(
            token.encode(), self.token.encode()
        ):
            return {
                "ok": False,
                "error": GhosthandError("AUTH_FAILED", "Invalid daemon token").payload(),
            }
        assert isinstance(request, dict)
        # Only enable progress frames after authentication and only when the client opted in.
        sink = on_event if request.get("events") is True else None
        try:
            with events.event_sink(sink):
                return {"ok": True, "result": await self._dispatch(request)}
        except GhosthandError as exc:
            return {"ok": False, "error": exc.payload()}
        except Exception as exc:  # noqa: BLE001
            # IPC trust boundary: report only the exception type so tracebacks and secrets never leak.
            error = GhosthandError(
                "INTERNAL_ERROR", f"Unexpected daemon error ({type(exc).__name__})"
            )
            return {"ok": False, "error": error.payload()}

    async def _respond_cancellable(
        self,
        request: dict[str, Any],
        reader: asyncio.StreamReader,
        *,
        on_event: events.EventCallback | None = None,
    ) -> dict[str, Any] | None:
        respond_task: asyncio.Task[Any] = asyncio.create_task(
            self._respond(request, on_event=on_event)
        )
        disconnect_task: asyncio.Task[Any] = asyncio.create_task(_wait_disconnect(reader))
        try:
            done, _ = await asyncio.wait(
                (respond_task, disconnect_task),
                return_when=asyncio.FIRST_COMPLETED,
            )
            if respond_task in done:
                return respond_task.result()
            respond_task.cancel()
            with suppress(asyncio.CancelledError):
                await respond_task
            return None
        finally:
            for task in (disconnect_task, respond_task):
                if not task.done():
                    task.cancel()
                    with suppress(asyncio.CancelledError):
                        await task
                else:
                    with suppress(asyncio.CancelledError):
                        task.result()

    async def _handle(
        self, reader: asyncio.StreamReader, writer: asyncio.StreamWriter
    ) -> None:
        current_task = asyncio.current_task()
        if current_task is not None:
            self._client_tasks.add(current_task)
        self._active += 1
        counts_as_activity = True
        stop = False
        write_lock = asyncio.Lock()
        finalized = False

        async def write_event(event: dict[str, Any]) -> None:
            # Progress frames never contain "ok" and cannot interleave with or follow the final response.
            if "ok" in event or not isinstance(event.get("event"), str):
                return
            async with write_lock:
                if finalized or writer.is_closing():
                    return
                with suppress(ConnectionError, OSError):
                    writer.write(json.dumps(event, ensure_ascii=False).encode() + b"\n")
                    await writer.drain()

        try:
            try:
                # readline raises ValueError when a line exceeds MAX_REQUEST_BYTES.
                raw_line = await asyncio.wait_for(
                    reader.readline(), timeout=_REQUEST_READ_TIMEOUT
                )
            except ValueError:
                self._last_activity = time.monotonic()
                response: dict[str, Any] | None = {
                    "ok": False,
                    "error": GhosthandError(
                        "INVALID_REQUEST", "Malformed or oversized request"
                    ).payload(),
                }
            except asyncio.TimeoutError:
                counts_as_activity = False
                response = (
                    None
                    if writer.is_closing()
                    else {
                        "ok": False,
                        "error": GhosthandError(
                            "INVALID_REQUEST", "Timed out waiting for request"
                        ).payload(),
                    }
                )
            except (ConnectionError, OSError):
                counts_as_activity = False
                response = None
            else:
                if not raw_line:
                    counts_as_activity = False
                    response = None
                else:
                    try:
                        request = json.loads(raw_line)
                    except ValueError:
                        self._last_activity = time.monotonic()
                        response = {
                            "ok": False,
                            "error": GhosthandError(
                                "INVALID_REQUEST", "Malformed or oversized request"
                            ).payload(),
                        }
                    else:
                        action = (
                            request.get("action") if isinstance(request, dict) else None
                        )
                        counts_as_activity = action != "daemon.status"
                        if counts_as_activity:
                            self._last_activity = time.monotonic()
                        raw_params = (
                            request.get("params") if isinstance(request, dict) else None
                        )
                        is_cancellable = isinstance(request, dict) and (
                            action in _CANCELLABLE_ACTIONS
                            or (
                                action == "sync"
                                and isinstance(raw_params, dict)
                                and raw_params.get("dry_run") is True
                            )
                        )
                        if is_cancellable:
                            response = await self._respond_cancellable(
                                request, reader, on_event=write_event
                            )
                        else:
                            response = await self._respond(
                                request, on_event=write_event
                            )
                        stop = (
                            response is not None
                            and response["ok"]
                            and action in ("daemon.stop", "daemon.stop_if_idle")
                        )
            async with write_lock:
                finalized = True
                if response is not None and not writer.is_closing():
                    with suppress(ConnectionError, OSError):
                        writer.write(
                            json.dumps(response, ensure_ascii=False).encode() + b"\n"
                        )
                        await writer.drain()
        finally:
            try:
                finalized = True
                writer.close()
                with suppress(ConnectionError, OSError, asyncio.TimeoutError):
                    await asyncio.wait_for(writer.wait_closed(), timeout=1.0)
            finally:
                self._active -= 1
                if counts_as_activity:
                    self._last_activity = time.monotonic()
                if current_task is not None:
                    self._client_tasks.discard(current_task)
        if stop:
            self._stop.set()

    async def _watch_idle(self) -> None:
        while True:
            with suppress(GhosthandError):
                self._user_config()
            timeout = self._config.idle_timeout_seconds
            idle = time.monotonic() - self._last_activity
            # Never exit mid-request; in-flight work keeps the daemon alive.
            if self._active == 0 and idle >= timeout:
                self._stop.set()
                return
            # Poll every second so a changed idle_timeout_seconds applies promptly.
            await asyncio.sleep(1.0)

    async def serve(self) -> None:
        """Listen on 127.0.0.1, publish daemon.json, and run until stopped or idle."""
        with suppress(GhosthandError):
            # An invalid config.toml still lets the daemon start; requests then report CONFIG_INVALID.
            self._user_config()
        server = await asyncio.start_server(
            self._handle, "127.0.0.1", 0, limit=MAX_REQUEST_BYTES
        )
        self.port = server.sockets[0].getsockname()[1]
        _write_state(
            {
                "pid": os.getpid(),
                "port": self.port,
                "token": self.token,
                "started_at": self.started_at,
                "version": self.version,
                "git_commit": self.git_commit,
            }
        )
        watcher = asyncio.create_task(self._watch_idle())
        try:
            await self._stop.wait()
        finally:
            watcher.cancel()
            with suppress(asyncio.CancelledError):
                await watcher
            self._unlink_state()
            server.close()
            # Python 3.12+ server.wait_closed() waits for all active handlers; cancel lingering
            # client tasks (half-open sockets or in-flight work) with a bounded drain so daemon.lock
            # is always released promptly.
            pending = [task for task in self._client_tasks if not task.done()]
            for task in pending:
                task.cancel()
            if pending:
                await asyncio.wait(pending, timeout=_SHUTDOWN_DRAIN_TIMEOUT)
            with suppress(asyncio.TimeoutError):
                await asyncio.wait_for(
                    server.wait_closed(), timeout=_SHUTDOWN_DRAIN_TIMEOUT
                )
            await self._close_sessions(force=True)
            self._unlink_state()


def _acquire_daemon_lock(path: Path) -> IO[bytes] | None:
    """Retry try_lock briefly so transient ipc.daemon_running() lock probes do not abort cold start."""
    for attempt in range(_LOCK_RETRY_ATTEMPTS):
        lock = try_lock(path)
        if lock is not None:
            return lock
        if attempt + 1 < _LOCK_RETRY_ATTEMPTS:
            time.sleep(_LOCK_RETRY_INTERVAL)
    return None


def main() -> int:
    """Run the daemon in the foreground; exits immediately if another daemon owns the state dir."""
    lock = _acquire_daemon_lock(state_dir() / LOCK_FILE)
    if lock is None:
        return 0
    try:
        # Holding the lock proves any daemon.json is from a crashed daemon; drop it so clients
        # polling during startup never connect to the stale port.
        with suppress(FileNotFoundError):
            (state_dir() / STATE_FILE).unlink()
        asyncio.run(Daemon().serve())
    finally:
        release_lock(lock)
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
