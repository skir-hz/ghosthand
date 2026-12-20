"""Session lifecycle, lock coordination, and MCP tool entrypoints for a remote project."""

from __future__ import annotations

import asyncio
import logging
import os
from collections.abc import AsyncGenerator, Awaitable, Callable
from contextlib import asynccontextmanager, suppress
from pathlib import Path, PurePosixPath
from typing import Annotated, Any, Literal, TypeVar
from uuid import uuid4

import anyio
import asyncssh
from pydantic import Field

from . import remote_exec, remote_files, remote_info, remote_jobs, remote_sync, sudo
from .backend import RemoteConnection, RemoteFileSystem
from .errors import (
    FS_ERRORS,
    MISSING_PATH,
    NOT_A_DIRECTORY,
    PERMISSION_ERRORS,
    RECONNECT_ERRORS,
    GhosthandError,
)
from .exec_output import OutputCache
from .settings import Settings
from .ssh_config import Endpoint
from .wsl_backend import open_wsl_session

logger = logging.getLogger("ghosthand")
_CLOSE_WAIT_TIMEOUT = 5.0

T = TypeVar("T")


class SSHProject:
    """Single multiplexed SSH/WSL session + persistent filesystem channel scoped to REMOTE_PROJECT_ROOT."""

    def __init__(
        self,
        settings: Settings | None = None,
        *,
        sudo_enabled: bool | None = None,
        output_cache_dir: Path | None = None,
    ):
        self._settings: Settings | None = None
        self._slots: asyncio.Semaphore | None = None
        if settings is not None:
            self.settings = settings
        # Lock order: _write_lock / _sudo_slot -> _connection_lock (never acquire in reverse).
        self._connection_lock = asyncio.Lock()
        self._write_lock = asyncio.Lock()
        # MCP mode (None): opt-in from process env only (never project .env) so untrusted repos cannot enable sudo.
        # Daemon mode passes the user-level config.toml decision explicitly.
        self.sudo_enabled = (
            os.environ.get("SSH_MCP_ENABLE_SUDO") == "1"
            if sudo_enabled is None
            else sudo_enabled
        )
        self._sudo_slot = asyncio.Lock()
        self._connection: RemoteConnection | None = None
        self._jumps: list[asyncssh.SSHClientConnection] = []
        self._sftp: RemoteFileSystem | None = None
        self._root: PurePosixPath | None = None
        self._resolved_target: str | None = None
        self._resolved_wsl: tuple[str, str, int] | None = None
        self.outputs = OutputCache(storage_dir=output_cache_dir)
        # Bounded (8-entry) append-only raw log prefix cache shared across ssh_job_status polls.
        self._job_logs: dict[str, bytes] = {}

    @property
    def settings(self) -> Settings:
        if self._settings is None:
            cfg = Settings.from_env()
            self._settings = cfg
            self.__dict__["settings"] = cfg
        return self._settings

    @settings.setter
    def settings(self, value: Settings) -> None:
        self._settings = value
        self.__dict__["settings"] = value

    @property
    def _exec_slots(self) -> asyncio.Semaphore:
        if self._slots is None:
            self._slots = asyncio.Semaphore(self.settings.max_concurrent_exec)
        return self._slots

    def _effective_target(self, cfg: Settings | None = None) -> str | None:
        # Inspect __dict__ to avoid triggering lazy Settings.from_env() during error formatting.
        cfg = cfg if cfg is not None else self.__dict__.get("settings")
        if cfg is None:
            return None
        if cfg.target_name:
            return cfg.target_name
        return self._resolved_target or cfg.target

    def _with_target(self, result: dict[str, Any]) -> dict[str, Any]:
        target = self._effective_target()
        if target is not None:
            result["target"] = target
        return result

    def _request_details(
        self, location: str, path: Any, *, load: bool = False
    ) -> dict[str, Any]:
        cfg = self.__dict__.get("settings")
        if load and cfg is None:
            with suppress(GhosthandError, OSError):
                cfg = self.settings
        target = self._effective_target(cfg)
        return {"request_id": uuid4().hex[:12], "target": target, location: path}

    @asynccontextmanager
    async def _request(
        self, location: str, path: str
    ) -> AsyncGenerator[dict[str, Any]]:
        details = self._request_details(location, path)

        def current_details() -> dict[str, Any]:
            target = self._effective_target()
            if target is not None:
                details["target"] = target
            return details

        def transport_label() -> str:
            cfg = self.__dict__.get("settings")
            return "WSL" if cfg is not None and cfg.is_wsl else "SSH"

        try:
            details["target"] = self._effective_target(self.settings)
            yield details
        except GhosthandError as exc:
            exc.details = {**current_details(), **exc.details}
            raise
        except MISSING_PATH as exc:
            raise GhosthandError(
                "PATH_NOT_FOUND",
                "File or directory does not exist",
                **current_details(),
            ) from exc
        except NOT_A_DIRECTORY as exc:
            raise GhosthandError(
                "NOT_A_DIRECTORY",
                "Path is not a directory",
                **current_details(),
            ) from exc
        except asyncssh.HostKeyNotVerifiable as exc:
            raise GhosthandError(
                "HOST_KEY_FAILED",
                "SSH host key verification failed",
                **current_details(),
            ) from exc
        except (
            asyncssh.PermissionDenied,
            asyncssh.KeyImportError,
            asyncssh.KeyEncryptionError,
        ) as exc:
            raise GhosthandError(
                "AUTH_FAILED",
                "SSH authentication or private key loading failed",
                **current_details(),
            ) from exc
        except PERMISSION_ERRORS as exc:
            raise GhosthandError(
                "PERMISSION_DENIED",
                "Remote file access denied",
                **current_details(),
            ) from exc
        except asyncio.TimeoutError as exc:
            raise GhosthandError(
                "TIMEOUT",
                f"{transport_label()} operation timed out",
                **current_details(),
            ) from exc
        except RECONNECT_ERRORS + (asyncssh.ChannelOpenError,) as exc:
            raise GhosthandError(
                "CONNECTION_FAILED",
                f"{transport_label()} connection or channel failed",
                **current_details(),
            ) from exc
        except FS_ERRORS as exc:
            raise GhosthandError(
                "IO_ERROR", "Remote file operation failed", **current_details()
            ) from exc

    async def _close(self) -> None:
        sftp, connection = self._sftp, self._connection
        self._sftp = None
        self._connection = None
        self._root = None
        self._resolved_target = None
        self._resolved_wsl = None
        connections: list[RemoteConnection] = [*self._jumps]
        self._jumps = []
        if connection is not None:
            connections.append(connection)
        # Close target before jump tunnels; shield teardown so cancellation cannot leak connections/subprocesses.
        connections.reverse()
        with anyio.CancelScope(shield=True):
            if sftp is not None:
                with suppress(Exception):
                    sftp.exit()
            for conn in connections:
                with suppress(Exception):
                    conn.close()
            if sftp is not None:
                with (
                    anyio.move_on_after(_CLOSE_WAIT_TIMEOUT, shield=True),
                    suppress(Exception),
                ):
                    await sftp.wait_closed()
            for conn in connections:
                with (
                    anyio.move_on_after(_CLOSE_WAIT_TIMEOUT, shield=True),
                    suppress(Exception),
                ):
                    await conn.wait_closed()

    async def close(self) -> None:
        """Close the active SSH/WSL session, filesystem channel, and jump tunnels; later calls reconnect lazily."""
        async with self._connection_lock:
            await self._close()

    async def _connect(
        self, endpoint: Endpoint, *, target: bool
    ) -> asyncssh.SSHClientConnection:
        cfg = self.settings
        # Disable ~/.ssh/config re-parsing, ambient forwarding, and GSS/X.509; client_keys=() keeps AsyncSSH default key discovery when no explicit key is configured.
        connect_kwargs: dict[str, Any] = {
            "port": endpoint.port,
            "username": endpoint.user,
            "known_hosts": cfg.known_hosts,
            "client_keys": () if endpoint.keys is None else list(endpoint.keys) or None,
            "config": None,
            "agent_forwarding": False,
            "x11_forwarding": False,
            "gss_kex": False,
            "x509_trusted_certs": None,
            "keepalive_interval": cfg.keepalive_interval,
            "connect_timeout": 15,
        }
        if self._jumps:
            connect_kwargs["tunnel"] = self._jumps[-1]
        # Isolate target password/passphrase so jump hops never receive target credentials.
        if target:
            if cfg.key_passphrase:
                connect_kwargs["passphrase"] = cfg.key_passphrase
            if cfg.password:
                connect_kwargs["password"] = cfg.password
        logger.info(
            "Connecting AsyncSSH to %s@%s:%d",
            endpoint.user,
            endpoint.host,
            endpoint.port,
        )
        try:
            if endpoint.port != 22:
                # AsyncSSH normally retries a missing port-specific key against port 22.
                # shortcut: calls private _match to enforce exact [host]:port lookup, replace if AsyncSSH adds a strict option.
                connect_kwargs["known_hosts"] = asyncssh.read_known_hosts(
                    cfg.known_hosts
                )._match
            return await asyncssh.connect(endpoint.host, **connect_kwargs)
        except FileNotFoundError as exc:
            raise GhosthandError(
                "CONFIG_INVALID",
                "SSH known_hosts or key file does not exist",
            ) from exc
        except (
            asyncssh.PermissionDenied,
            asyncssh.HostKeyNotVerifiable,
            asyncssh.KeyImportError,
            asyncssh.KeyEncryptionError,
            asyncio.TimeoutError,
        ):
            raise
        except (OSError, asyncssh.Error) as exc:
            raise GhosthandError("CONNECTION_FAILED", "SSH connection failed") from exc
        except ValueError as exc:
            raise GhosthandError(
                "CONFIG_INVALID", "SSH connection configuration is invalid"
            ) from exc

    @asynccontextmanager
    async def _session(
        self,
    ) -> AsyncGenerator[tuple[RemoteConnection, RemoteFileSystem, PurePosixPath]]:
        async with self._connection_lock:
            if (
                self._connection is None
                or self._connection.is_closed()
                or self._sftp is None
                or self._root is None
            ):
                await self._close()
                cfg = self.settings
                try:
                    if cfg.is_wsl:
                        if os.name != "nt":
                            raise GhosthandError(
                                "CONFIG_INVALID",
                                "WSL targets are only supported when running on Windows",
                            )
                        wsl_conn, wsl_fs, wsl_root = await open_wsl_session(cfg)
                        self._connection = wsl_conn
                        self._sftp = wsl_fs
                        self._root = wsl_root
                        self._resolved_wsl = (
                            wsl_conn.resolved_distro,
                            wsl_conn.resolved_user,
                            wsl_conn.resolved_uid,
                        )
                        self._resolved_target = (
                            f"wsl:{wsl_conn.resolved_user}@{wsl_conn.resolved_distro}"
                        )
                    else:
                        target = Endpoint(
                            cfg.host,
                            cfg.user,
                            cfg.port,
                            (cfg.key,) if cfg.key else cfg.identity_files,
                        )
                        for jump in cfg.jumps:
                            self._jumps.append(await self._connect(jump, target=False))
                        ssh_conn = await self._connect(target, target=True)
                        self._connection = ssh_conn
                        sftp_client = await ssh_conn.start_sftp_client()
                        self._sftp = sftp_client
                        ssh_root = PurePosixPath(
                            await sftp_client.realpath(str(cfg.root))
                        )
                        self._root = ssh_root
                        if not ssh_root.is_absolute() or not await sftp_client.isdir(
                            str(ssh_root)
                        ):
                            raise GhosthandError(
                                "PATH_NOT_FOUND",
                                "REMOTE_PROJECT_ROOT must resolve to a directory",
                            )
                except BaseException:
                    # Tear down partial jump chains or bootstrapped WSL agents on error or cancellation.
                    await self._close()
                    raise
            assert (
                self._connection is not None
                and self._sftp is not None
                and self._root is not None
            )
            connection, sftp, root = self._connection, self._sftp, self._root
        try:
            yield connection, sftp, root
        except RECONNECT_ERRORS:
            async with self._connection_lock:
                # Only close if no concurrent caller has already replaced the broken session.
                if self._connection is connection:
                    await self._close()
            raise

    async def _run_idempotent(
        self,
        operation: Callable[
            [RemoteConnection, RemoteFileSystem, PurePosixPath],
            Awaitable[T],
        ],
    ) -> T:
        """Execute a read-only operation, transparently reconnecting once if transport drops."""
        for attempt in range(2):
            try:
                async with self._session() as (connection, sftp, root):
                    return await operation(connection, sftp, root)
            except RECONNECT_ERRORS as exc:
                if attempt == 1:
                    raise
                logger.warning("SSH session lost (%s); reconnecting", exc)
        raise RuntimeError("Unreachable")

    async def ssh_info(self) -> dict[str, Any]:
        """Show read-only remote host, user, root directory, path policy, sudo status, and toolchain overview."""
        async with self._request("path", ".") as details:
            return self._with_target(await remote_info.gather_info(self, details))

    async def ssh_exec(
        self,
        command: str,
        cwd: str = ".",
        timeout: int = 30,
        max_output_chars: Annotated[int, Field(strict=True, ge=100)] | None = None,
        merge_stderr: Annotated[bool, Field(strict=True)] = False,
        stdin: str | None = None,
    ) -> dict[str, Any]:
        """Run a non-interactive shell command with optional UTF-8 stdin; use ssh_output when an output_id is returned."""
        async with self._request("cwd", cwd) as details:
            return self._with_target(
                await remote_exec.execute(
                    self,
                    details,
                    command,
                    cwd,
                    timeout,
                    max_output_chars=max_output_chars,
                    merge_stderr=merge_stderr,
                    stdin=stdin,
                )
            )

    async def ssh_job_start(self, command: str, cwd: str = ".") -> dict[str, Any]:
        """Explicitly start a persistent background shell job. Never retry automatically."""
        async with self._request("cwd", cwd) as details:
            return self._with_target(
                await remote_jobs.perform(
                    self,
                    details,
                    "start",
                    uuid4().hex,
                    command=command,
                    cwd=cwd,
                )
            )

    async def ssh_job_status(
        self,
        job_id: str,
        offset: int = 0,
        length: Annotated[int, Field(strict=True, ge=1)] | None = None,
        tail_lines: int | None = None,
    ) -> dict[str, Any]:
        """Read job state and merged redacted log by character offset or trailing lines. Poll using next_offset."""
        async with self._request("job_id", job_id) as details:
            return self._with_target(
                await remote_jobs.perform(
                    self,
                    details,
                    "status",
                    job_id,
                    offset=offset,
                    length=length,
                    tail_lines=tail_lines,
                )
            )

    async def ssh_job_kill(self, job_id: str) -> dict[str, Any]:
        """Request verified group termination. Check status after uncertain delivery."""
        async with self._request("job_id", job_id) as details:
            return self._with_target(
                await remote_jobs.perform(self, details, "kill", job_id)
            )

    async def ssh_job_list(
        self,
        max_results: int = 50,
        state: Literal["all", "running", "finished"] = "all",
    ) -> dict[str, Any]:
        """List persistent background jobs for the current project."""
        async with self._request("cwd", ".") as details:
            return self._with_target(
                await remote_jobs.list_jobs(
                    self, details, max_results=max_results, state=state
                )
            )

    async def ssh_job_prune(
        self,
        keep: Annotated[int, Field(strict=True, ge=0)] | None = None,
        older_than_days: Annotated[int, Field(strict=True, ge=0)]
        | Annotated[float, Field(strict=True, ge=0, allow_inf_nan=False)]
        | None = None,
        prune_all: Annotated[bool, Field(strict=True)] = False,
    ) -> dict[str, Any]:
        """Prune finished background job records for the current project. Running jobs are never deleted."""
        async with self._request("cwd", ".") as details:
            return self._with_target(
                await remote_jobs.prune_jobs(
                    self,
                    details,
                    keep=keep,
                    older_than_days=older_than_days,
                    prune_all=prune_all,
                )
            )

    async def ssh_output(
        self,
        output_id: str,
        stream: Literal["stdout", "stderr"] = "stdout",
        offset: int = 0,
        length: Annotated[int, Field(strict=True, ge=1)] | None = None,
        omitted_only: bool = False,
    ) -> dict[str, Any]:
        """Read cached ssh_exec output by stream and character offset; follow next_offset."""
        async with self._request("output_id", output_id) as details:
            page = self.outputs.page(
                output_id,
                stream,
                offset,
                length,
                self.settings.output_limit,
                omitted_only=omitted_only,
            )
            return self._with_target({**details, **page})

    async def ssh_sudo_exec(
        self, argv: list[str], cwd: str = ".", timeout: int = 30
    ) -> dict[str, Any]:
        async with self._request("cwd", cwd) as details:
            return self._with_target(
                await sudo.execute(self, details, argv, cwd, timeout)
            )

    async def ssh_search(
        self,
        pattern: str,
        sub_path: str = ".",
        max_results: int = 50,
        include_hidden: bool = False,
        regex: bool = False,
        ignore_case: bool = False,
        globs: list[str] | None = None,
        paths: list[str] | None = None,
    ) -> dict[str, Any]:
        """Search literal or regex text across one or more paths with optional case-insensitive matching and glob filters while honoring ignore rules."""
        initial_path = (
            paths[0]
            if isinstance(paths, list) and paths and isinstance(paths[0], str)
            else sub_path
        )
        async with self._request("path", initial_path) as details:
            return self._with_target(
                await remote_exec.search(
                    self,
                    details,
                    pattern,
                    sub_path,
                    max_results,
                    include_hidden,
                    regex=regex,
                    ignore_case=ignore_case,
                    globs=globs,
                    paths=paths,
                )
            )

    async def ssh_ls(
        self, rel_path: str = ".", max_entries: int = 100
    ) -> dict[str, Any]:
        """List immediate directory entries with types, returning project-relative paths inside REMOTE_PROJECT_ROOT or absolute paths for explicit absolute paths / allowlisted roots."""
        async with self._request("path", rel_path) as details:
            return self._with_target(
                await remote_files.list_directory(self, details, rel_path, max_entries)
            )

    async def ssh_stat(
        self,
        rel_path: str,
        include_sha256: Annotated[bool, Field(strict=True)] = True,
    ) -> dict[str, Any]:
        """Return remote metadata (type, size, mode, uid, gid, mtime, symlink info, and optional SHA-256 for regular files)."""
        async with self._request("path", rel_path) as details:
            return self._with_target(
                await remote_files.stat_path(
                    self, details, rel_path, include_sha256=include_sha256
                )
            )

    async def ssh_read_file(
        self,
        rel_path: str,
        start_line: Annotated[int, Field(strict=True, ge=1)] = 1,
        end_line: Annotated[int, Field(strict=True, ge=1)] | None = None,
        tail_lines: Annotated[int, Field(strict=True, ge=1)] | None = None,
        tail_bytes: Annotated[int, Field(strict=True, ge=1)] | None = None,
        max_chars: Annotated[int, Field(strict=True, ge=100)] | None = None,
    ) -> dict[str, Any]:
        """Read a 1-based inclusive line range (with full-file SHA-256 and line count) or the tail of a file by lines/bytes."""
        async with self._request("path", rel_path) as details:
            return self._with_target(
                await remote_files.read_file(
                    self,
                    details,
                    rel_path,
                    start_line,
                    end_line,
                    tail_lines=tail_lines,
                    tail_bytes=tail_bytes,
                    max_chars=max_chars,
                )
            )

    async def ssh_read_files(
        self,
        files: Annotated[
            list[remote_files.ReadFileSpec],
            Field(min_length=1, max_length=remote_files.MAX_BATCH_READ_FILES),
        ],
        max_chars: Annotated[int, Field(strict=True, ge=100)] | None = None,
    ) -> dict[str, Any]:
        """Read multiple UTF-8 files in one request (up to 20 files) with a shared character budget, per-file SHA-256, and partial-failure reporting."""
        initial_path = (
            files[0]["path"]
            if isinstance(files, list)
            and files
            and isinstance(files[0], dict)
            and isinstance(files[0].get("path"), str)
            else "."
        )
        async with self._request("path", initial_path) as details:
            return self._with_target(
                await remote_files.read_files(
                    self,
                    details,
                    files,
                    max_chars=max_chars,
                )
            )

    async def ssh_write_file(
        self,
        rel_path: str,
        content: str,
        expected_sha256: str | None = None,
        create_only: bool = False,
    ) -> dict[str, Any]:
        """Write UTF-8 atomically with optional SHA-256 or create-only protection."""
        async with self._request("path", rel_path) as details:
            try:
                encoded = content.encode("utf-8")
            except UnicodeEncodeError:
                raise GhosthandError(
                    "INVALID_ARGUMENT", "Content must be valid UTF-8"
                ) from None
            return self._with_target(
                await remote_files.update_file(
                    self,
                    details,
                    rel_path,
                    encoded,
                    expected_sha256,
                    create_only,
                )
            )

    async def ssh_patch_file(
        self,
        rel_path: str,
        edits: Annotated[list[remote_files.TextEdit], Field(min_length=1)],
        expected_sha256: str,
    ) -> dict[str, Any]:
        """Atomically apply ordered unique text replacements to an existing UTF-8 file matching the required SHA-256."""
        async with self._request("path", rel_path) as details:
            return self._with_target(
                await remote_files.update_file(
                    self, details, rel_path, edits, expected_sha256, False
                )
            )

    async def download_file(
        self, rel_path: str, local_path: str, force: bool = False
    ) -> dict[str, Any]:
        """Stream a remote regular file atomically to a local path with SHA-256 verification."""
        async with self._request("path", rel_path) as details:
            return self._with_target(
                await remote_files.download_file(
                    self, details, rel_path, local_path, force=force
                )
            )

    async def upload_file(
        self,
        local_path: str,
        rel_path: str,
        expected_sha256: str | None = None,
        create_only: bool = False,
        mode: int | None = None,
    ) -> dict[str, Any]:
        """Stream a local regular file atomically to a remote path with optional SHA-256, create-only guard, or explicit mode."""
        async with self._request("path", rel_path) as details:
            return self._with_target(
                await remote_files.upload_file(
                    self,
                    details,
                    local_path,
                    rel_path,
                    expected_sha256,
                    create_only,
                    mode=mode,
                )
            )

    async def sync_directory(
        self,
        local_dir: str,
        rel_path: str,
        delete: bool = False,
        dry_run: bool = False,
        excludes: list[str] | None = None,
        chown: str | None = None,
        mode: int | None = None,
        concurrency: int = 4,
    ) -> dict[str, Any]:
        """Incrementally sync a local directory to a remote directory with SHA-256 diffing and atomic replacement."""
        async with self._request("path", rel_path) as details:
            return self._with_target(
                await remote_sync.sync_directory(
                    self,
                    details,
                    local_dir,
                    rel_path,
                    delete=delete,
                    dry_run=dry_run,
                    excludes=excludes,
                    chown=chown,
                    mode=mode,
                    concurrency=concurrency,
                )
            )
