"""Environment and project dotenv configuration for SSH and WSL targets."""

from __future__ import annotations

import json
import os
import re
import stat as stat_mod
from collections.abc import Mapping
from dataclasses import dataclass
from pathlib import Path, PurePosixPath
from typing import Literal

from dotenv import dotenv_values

from .errors import GhosthandError
from .ssh_config import Endpoint, resolve_alias
from .validation import (
    _WINDOWS_PATH_RE,
    _WSL_DISTRO_FORBIDDEN,  # noqa: F401
    _WSL_USER_RE,
    _valid_wsl_distro,
)

OUTPUT_LIMIT = 12_000
MAX_OUTPUT_OVERRIDE_CHARS = 200_000
# Project dotenv files in precedence order; the first marks the project root for upward search.
PROJECT_ENV_FILES = (".ghosthand.env", ".env")


def resolve_output_limit(
    default_limit: int,
    requested: int | None,
    *,
    min_value: int = 100,
    param_name: str = "max_output_chars",
) -> tuple[int, int | None]:
    """Resolve an effective character limit and optional clamped-from value.

    Returns (effective_limit, clamped_from), where clamped_from is None unless requested
    exceeded max(default_limit, MAX_OUTPUT_OVERRIDE_CHARS).
    """
    if requested is None:
        return default_limit, None
    if (
        isinstance(requested, bool)
        or not isinstance(requested, int)
        or requested < min_value
    ):
        raise GhosthandError(
            "INVALID_ARGUMENT",
            f"{param_name} must be an integer >= {min_value}",
            fields=[param_name],
        )
    hard_cap = max(default_limit, MAX_OUTPUT_OVERRIDE_CHARS)
    if requested > hard_cap:
        return hard_cap, requested
    return requested, None


def find_project_dir(start: Path | None = None) -> Path:
    """Return the nearest resolved directory at or above start containing .ghosthand.env, else resolved start."""
    base = (start or Path.cwd()).resolve()
    for directory in (base, *base.parents):
        if (directory / PROJECT_ENV_FILES[0]).is_file():
            return directory
    return base


def file_fingerprint(
    path: Path, *, regular_only: bool = False
) -> tuple[int, int] | None:
    """Cheap change marker (mtime_ns, size) for a config path; None when missing (or non-regular if regular_only)."""
    try:
        st = path.stat()
    except FileNotFoundError:
        return None
    if regular_only and not stat_mod.S_ISREG(st.st_mode):
        return None
    return st.st_mtime_ns, st.st_size


def config_fingerprint(
    project_dir: Path, env_file: Path | None = None
) -> tuple[tuple[int, int] | None, ...]:
    """Fingerprint of the project dotenv files (or explicit env_file) so long-lived sessions can detect edits."""
    if env_file is not None:
        return (file_fingerprint(env_file, regular_only=True),)
    return tuple(
        file_fingerprint(project_dir / name, regular_only=True)
        for name in PROJECT_ENV_FILES
    )


@dataclass(frozen=True)
class Settings:
    """Configuration loaded from process environment and project dotenv files."""

    host: str
    user: str
    root: PurePosixPath
    known_hosts: str
    port: int = 22
    key: str | None = None
    key_passphrase: str | None = None
    password: str | None = None
    keepalive_interval: int = 30
    max_concurrent_exec: int = 4
    output_limit: int = OUTPUT_LIMIT
    target_name: str | None = None
    compat_full_content: bool = True
    jumps: tuple[Endpoint, ...] = ()
    identity_files: tuple[str, ...] | None = None
    command_blacklist: tuple[re.Pattern[str], ...] = ()
    readonly_roots: tuple[PurePosixPath, ...] = ()
    writable_roots: tuple[PurePosixPath, ...] = ()
    restrict_to_root: bool = False
    wsl_distro: str | None = None
    wsl_user: str | None = None
    mode: Literal["remote-workspace", "ops-target"] = "remote-workspace"
    mode_explicit: bool = False
    project_dir: Path | None = None
    env_file: Path | None = None

    @property
    def is_wsl(self) -> bool:
        return self.wsl_distro is not None

    @property
    def effective_restrict_to_root(self) -> bool:
        return (
            self.restrict_to_root
            or bool(self.readonly_roots)
            or bool(self.writable_roots)
        )

    @property
    def all_read_roots(self) -> tuple[PurePosixPath, ...]:
        return self.readonly_roots + self.writable_roots

    def check_command(self, command: str) -> None:
        if any(rule.search(command) for rule in self.command_blacklist):
            raise GhosthandError("COMMAND_BLOCKED", "Command blocked by local policy")

    @property
    def target(self) -> str:
        if self.target_name:
            return self.target_name
        if self.wsl_distro is not None:
            return (
                f"wsl:{self.wsl_user}@{self.wsl_distro}"
                if self.wsl_user
                else f"wsl:{self.wsl_distro}"
            )
        return f"{self.user}@{self.host}:{self.port}"

    @classmethod
    def from_env(
        cls,
        cwd: Path | None = None,
        *,
        process_env: bool = True,
        env_file: Path | None = None,
    ) -> Settings:
        """Load settings from an explicit env_file or the project found upward from cwd.

        process_env=False ignores process environment variables so a shared daemon
        configures each project only from its own dotenv file(s).
        """
        project_values: dict[str, str] = {}
        resolved_env: Path | None = None
        if env_file is not None:
            try:
                resolved_env = env_file.resolve()
                exists = resolved_env.exists()
                is_file = resolved_env.is_file() if exists else False
            except (OSError, ValueError, RuntimeError) as exc:
                raise GhosthandError(
                    "CONFIG_INVALID", f"Invalid env file path: {env_file}"
                ) from exc
            if not exists:
                raise GhosthandError(
                    "CONFIG_MISSING", f"Env file not found: {resolved_env}"
                )
            if not is_file:
                raise GhosthandError(
                    "CONFIG_INVALID",
                    f"Env file path is not a regular file: {resolved_env}",
                )
            try:
                values = dotenv_values(
                    resolved_env, encoding="utf-8", interpolate=False
                )
            except (OSError, UnicodeError) as exc:
                raise GhosthandError(
                    "CONFIG_INVALID", f"Cannot read {resolved_env.name} as UTF-8"
                ) from exc
            for name, value in values.items():
                if value is not None:
                    project_values.setdefault(name, value)
            base_dir = resolved_env.parent
        else:
            base_dir = find_project_dir(cwd)
            # Precedence: process env > .ghosthand.env > .env; disable interpolation so '$' in secrets stays literal.
            for filename in PROJECT_ENV_FILES:
                env_path = base_dir / filename
                if env_path.is_file():
                    try:
                        values = dotenv_values(
                            env_path, encoding="utf-8", interpolate=False
                        )
                    except (OSError, UnicodeError) as exc:
                        raise GhosthandError(
                            "CONFIG_INVALID", f"Cannot read {filename} as UTF-8"
                        ) from exc
                    for name, value in values.items():
                        if value is not None:
                            project_values.setdefault(name, value)

        environ: Mapping[str, str] = os.environ if process_env else {}

        def get(name: str, default: str = "") -> str:
            return environ.get(name) or project_values.get(name, default)

        def missing_hint(pronoun: str) -> str:
            if resolved_env is not None:
                if process_env:
                    return f"Set {pronoun} via environment variables or in {resolved_env}"
                return (
                    f"Set {pronoun} in {resolved_env} "
                    "(CLI daemon ignores process environment variables)"
                )
            if process_env:
                return (
                    f"Set {pronoun} via environment variables or .ghosthand.env / .env "
                    "in the current project directory"
                )
            return (
                f"Set {pronoun} in .ghosthand.env or .env in the project directory "
                "(or pass --env-file <path>; CLI daemon ignores process environment variables)"
            )

        host, user, root = (
            get(name).strip()
            for name in ("SSH_HOST", "SSH_USER", "REMOTE_PROJECT_ROOT")
        )
        alias = get("SSH_HOST_ALIAS").strip()
        wsl_distro = get("WSL_DISTRO").strip()
        wsl_user = get("WSL_USER").strip()

        if wsl_user and not wsl_distro:
            raise GhosthandError("CONFIG_INVALID", "WSL_USER requires WSL_DISTRO")
        if wsl_distro:
            conflicts = [
                name
                for name, value in (
                    ("SSH_HOST", host),
                    ("SSH_HOST_ALIAS", alias),
                    ("SSH_USER", user),
                )
                if value
            ]
            if conflicts:
                hint = "; use WSL_USER instead of SSH_USER" if user else ""
                raise GhosthandError(
                    "CONFIG_INVALID",
                    f"WSL_DISTRO is mutually exclusive with {', '.join(conflicts)}{hint}",
                )
            if not _valid_wsl_distro(wsl_distro):
                raise GhosthandError(
                    "CONFIG_INVALID",
                    "WSL_DISTRO must be '*' or a valid WSL distribution name",
                )
            if wsl_user and not _WSL_USER_RE.fullmatch(wsl_user):
                raise GhosthandError(
                    "CONFIG_INVALID", "WSL_USER must be a valid Linux username"
                )
            if not root:
                raise GhosthandError(
                    "CONFIG_MISSING",
                    f"Missing required configuration: REMOTE_PROJECT_ROOT. {missing_hint('it')}",
                )
        else:
            if host and alias:
                raise GhosthandError(
                    "CONFIG_INVALID",
                    "SSH_HOST and SSH_HOST_ALIAS are mutually exclusive",
                )
            missing = [
                name
                for name, value in (
                    ("SSH_HOST, SSH_HOST_ALIAS, or WSL_DISTRO", host or alias),
                    ("SSH_USER", user or alias),
                    ("REMOTE_PROJECT_ROOT", root),
                )
                if not value
            ]
            if missing:
                raise GhosthandError(
                    "CONFIG_MISSING",
                    f"Missing required SSH configuration: {', '.join(missing)}. "
                    f"{missing_hint('them')}",
                )

        if not root.startswith("/") or "\0" in root:
            if wsl_distro and _WINDOWS_PATH_RE.match(root):
                raise GhosthandError(
                    "CONFIG_INVALID",
                    "REMOTE_PROJECT_ROOT must be a Linux POSIX path inside WSL "
                    "(e.g. /home/user/project), not a Windows or \\\\wsl.localhost path",
                )
            raise GhosthandError(
                "CONFIG_INVALID",
                "REMOTE_PROJECT_ROOT must be an absolute POSIX path (e.g. /srv/project)",
            )

        def get_int(name: str, default: int) -> int:
            try:
                return int(get(name) or default)
            except ValueError:
                raise GhosthandError(
                    "CONFIG_INVALID", f"{name} must be an integer"
                ) from None

        max_concurrent_exec = get_int("SSH_MAX_CONCURRENT_EXEC", 4)
        if max_concurrent_exec < 1:
            raise GhosthandError(
                "CONFIG_INVALID", "SSH_MAX_CONCURRENT_EXEC must be >= 1"
            )

        output_limit = get_int("SSH_MAX_OUTPUT_CHARS", OUTPUT_LIMIT)
        if output_limit < 100:
            raise GhosthandError(
                "CONFIG_INVALID", "SSH_MAX_OUTPUT_CHARS must be >= 100"
            )

        command_blacklist: list[re.Pattern[str]] = []
        try:
            rules: object = json.loads(get("SSH_COMMAND_BLACKLIST").strip() or "[]")
            if not isinstance(rules, list):
                raise TypeError
            for rule in rules:
                if not isinstance(rule, str) or not rule.strip():
                    raise ValueError
                command_blacklist.append(re.compile(rule))
        except (TypeError, ValueError, re.error, OverflowError, RecursionError):
            raise GhosthandError(
                "CONFIG_INVALID",
                "SSH_COMMAND_BLACKLIST must be a JSON array of nonempty valid regex strings",
            ) from None

        def parse_posix_roots(name: str) -> tuple[PurePosixPath, ...]:
            parsed_roots: list[PurePosixPath] = []
            try:
                raw_roots: object = json.loads(get(name).strip() or "[]")
                if not isinstance(raw_roots, list):
                    raise TypeError
                for item in raw_roots:
                    if (
                        not isinstance(item, str)
                        or not item.startswith("/")
                        or "\0" in item
                        or "\\" in item
                    ):
                        raise ValueError
                    parsed_root = PurePosixPath(item)
                    if ".." in parsed_root.parts:
                        raise ValueError
                    parsed_roots.append(parsed_root)
            except (TypeError, ValueError, OverflowError, RecursionError):
                raise GhosthandError(
                    "CONFIG_INVALID",
                    f"{name} must be a JSON array of absolute POSIX paths without '..'",
                ) from None
            return tuple(parsed_roots)

        def parse_optional_bool(name: str) -> bool | None:
            raw = get(name).strip().lower()
            if not raw:
                return None
            if raw in ("1", "true", "yes", "on"):
                return True
            if raw in ("0", "false", "no", "off"):
                return False
            raise GhosthandError(
                "CONFIG_INVALID",
                f"{name} must be a boolean (1/0, true/false, yes/no, on/off)",
            )

        readonly_roots = parse_posix_roots("SSH_READONLY_ROOTS")
        writable_roots = parse_posix_roots("SSH_WRITABLE_ROOTS")
        explicit_restrict = parse_optional_bool("SSH_RESTRICT_TO_ROOT")
        if explicit_restrict is False and (readonly_roots or writable_roots):
            raise GhosthandError(
                "CONFIG_INVALID",
                "SSH_RESTRICT_TO_ROOT=0 cannot be combined with SSH_READONLY_ROOTS or SSH_WRITABLE_ROOTS",
            )
        restrict_to_root = bool(explicit_restrict)

        target_name = get("SSH_TARGET_NAME").strip() or None
        compat_opt = parse_optional_bool("SSH_MCP_COMPAT_FULL_CONTENT")
        compat_full_content = True if compat_opt is None else compat_opt

        raw_mode = get("GHOSTHAND_MODE").strip().lower()
        mode: Literal["remote-workspace", "ops-target"]
        if not raw_mode or raw_mode == "remote-workspace":
            mode = "remote-workspace"
        elif raw_mode == "ops-target":
            mode = "ops-target"
        else:
            raise GhosthandError(
                "CONFIG_INVALID",
                "GHOSTHAND_MODE must be 'remote-workspace' or 'ops-target'",
            )

        if wsl_distro:
            return cls(
                host="",
                user=wsl_user,
                root=PurePosixPath(root),
                known_hosts="",
                max_concurrent_exec=max_concurrent_exec,
                output_limit=output_limit,
                target_name=target_name,
                compat_full_content=compat_full_content,
                command_blacklist=tuple(command_blacklist),
                readonly_roots=readonly_roots,
                writable_roots=writable_roots,
                restrict_to_root=restrict_to_root,
                wsl_distro=wsl_distro,
                wsl_user=wsl_user or None,
                mode=mode,
                mode_explicit=bool(raw_mode),
                project_dir=base_dir,
                env_file=resolved_env,
            )

        port = get_int("SSH_PORT", 22)
        if not 1 <= port <= 65535:
            raise GhosthandError(
                "CONFIG_INVALID", "SSH_PORT must be between 1 and 65535"
            )

        keepalive_interval = get_int("SSH_KEEPALIVE_INTERVAL", 30)
        if keepalive_interval < 0:
            raise GhosthandError(
                "CONFIG_INVALID", "SSH_KEEPALIVE_INTERVAL must be >= 0"
            )

        known_hosts = get("SSH_KNOWN_HOSTS").strip() or "~/.ssh/known_hosts"
        key = get("SSH_KEY_PATH").strip()

        jumps = ()
        identity_files = None
        if alias:
            # Pass port=None when SSH_PORT is unset so ~/.ssh/config Port is not masked by default 22.
            endpoint, jumps = resolve_alias(
                alias, user, port if get("SSH_PORT") else None
            )
            host, user, port = endpoint.host, endpoint.user, endpoint.port
            identity_files = endpoint.keys

        return cls(
            command_blacklist=tuple(command_blacklist),
            readonly_roots=readonly_roots,
            writable_roots=writable_roots,
            restrict_to_root=restrict_to_root,
            jumps=jumps,
            identity_files=identity_files,
            host=host,
            user=user,
            root=PurePosixPath(root),
            known_hosts=str(Path(known_hosts).expanduser()),
            port=port,
            key=str(Path(key).expanduser()) if key else None,
            key_passphrase=get("SSH_KEY_PASSPHRASE") or None,
            password=get("SSH_PASSWORD") or None,
            keepalive_interval=keepalive_interval,
            max_concurrent_exec=max_concurrent_exec,
            output_limit=output_limit,
            target_name=target_name,
            compat_full_content=compat_full_content,
            mode=mode,
            mode_explicit=bool(raw_mode),
            project_dir=base_dir,
            env_file=resolved_env,
        )
