"""Host-side orchestration for persistent background Linux jobs and incremental log paging."""

from __future__ import annotations

import functools
import json
import math
import re
import shlex
from pathlib import Path, PurePosixPath
from typing import Any

from .backend import ProjectContext, RemoteConnection, RemoteFileSystem
from .errors import GhosthandError
from .exec_output import OUTPUT_PAGE_CHARS, RedactedOutputBuffer
from .linux_job import LOG_LIMIT
from .remote_files import parse_write_path, resolve_cwd_path
from .settings import resolve_output_limit

# Single-line POSIX sh facade without "'", "!", or "\" so shlex.quote stays safe across
# sh/bash/zsh/fish/csh login shells; WSLConnection.run() already injects clean_path.
_JOB_BOOTSTRAP_SCRIPT = (
    "command -v python3 >/dev/null 2>&1 "
    "|| { echo GH_JOB_ERR=NO_PYTHON3 >&2; exit 127; }; "
    'exec python3 -I -c "'
    "import sys; "
    "(print(sys.argv[1], file=sys.stderr), sys.exit(126)) "
    "if sys.version_info < (3, 9) else None; "
    "s=sys.stdin.read(int(sys.stdin.readline())); "
    'exec(compile(s, sys.argv[2], sys.argv[3]), {sys.argv[4]: sys.argv[5]})" '
    "GH_JOB_ERR=OLD_PYTHON3 linux_job.py exec __name__ __main__"
)
_JOB_BOOTSTRAP_CMD = f"/bin/sh -c {shlex.quote(_JOB_BOOTSTRAP_SCRIPT)}"


@functools.lru_cache(maxsize=1)
def _linux_job_source() -> str:
    return Path(__file__).with_name("linux_job.py").read_text(encoding="utf-8")


async def _run_helper(
    connection: RemoteConnection, request: dict[str, Any]
) -> dict[str, Any]:
    # Pipe length-prefixed linux_job.py followed by JSON on stdin so argv stays tiny and shell-safe.
    source = _linux_job_source()
    reply = await connection.run(
        _JOB_BOOTSTRAP_CMD,
        input=f"{len(source)}\n{source}{json.dumps(request)}",
        encoding="utf-8",
        timeout=15,
    )
    if reply.exit_status != 0 or not isinstance(reply.stdout, str):
        raw_stderr = getattr(reply, "stderr", None)
        if isinstance(raw_stderr, bytes):
            stderr_text = raw_stderr.decode("utf-8", errors="replace")
        elif isinstance(raw_stderr, str):
            stderr_text = raw_stderr
        else:
            stderr_text = ""
        if reply.exit_status == 127 and "GH_JOB_ERR=NO_PYTHON3" in stderr_text:
            raise GhosthandError(
                "JOB_UNAVAILABLE",
                "Remote background jobs require python3 (3.9+), which was not found on the remote host",
            )
        if reply.exit_status == 126 and "GH_JOB_ERR=OLD_PYTHON3" in stderr_text:
            raise GhosthandError(
                "JOB_UNAVAILABLE",
                "Remote background jobs require Python 3.9 or newer on the remote host",
            )
        raise GhosthandError(
            "JOB_UNAVAILABLE", "Job helper failed; check status before retrying"
        )
    try:
        result = json.loads(reply.stdout)
    except ValueError as exc:
        raise GhosthandError(
            "JOB_UNAVAILABLE", "Invalid job helper response"
        ) from exc
    if not isinstance(result, dict):
        raise GhosthandError("JOB_UNAVAILABLE", "Invalid job helper response")
    return result


def _align_log_page_end(content: str, offset: int, raw_end: int) -> int:
    """Align a non-EOF log page end to the rightmost LF or standalone CR without splitting CRLF."""
    last_nl = content.rfind("\n", offset, raw_end)
    search_start = max(offset, last_nl + 1)
    search_end = raw_end
    last_cr = -1
    while search_end > search_start:
        cr_idx = content.rfind("\r", search_start, search_end)
        if cr_idx < 0:
            break
        if cr_idx + 1 >= len(content) or content[cr_idx + 1] != "\n":
            last_cr = cr_idx
            break
        search_end = cr_idx
    split_at = max(last_nl, last_cr)
    if split_at >= offset:
        return split_at + 1
    if (
        raw_end - offset > 1
        and content[raw_end - 1] == "\r"
        and content[raw_end] == "\n"
    ):
        return raw_end - 1
    return raw_end


async def perform(
    project: ProjectContext,
    details: dict[str, Any],
    action: str,
    job_id: str,
    *,
    command: str = "",
    cwd: str = ".",
    offset: int = 0,
    length: int | None = None,
    tail_lines: int | None = None,
) -> dict[str, Any]:
    if not re.fullmatch("[0-9a-f]{32}", job_id):
        raise GhosthandError(
            "INVALID_ARGUMENT",
            "Invalid job_id (expected 32 lowercase hex characters)",
        )
    if isinstance(offset, bool) or not isinstance(offset, int) or offset < 0:
        raise GhosthandError("INVALID_ARGUMENT", "Invalid log range")
    if tail_lines is not None:
        if (
            isinstance(tail_lines, bool)
            or not isinstance(tail_lines, int)
            or tail_lines < 0
        ):
            raise GhosthandError("INVALID_ARGUMENT", "Invalid log range")
        if offset != 0 or length is not None:
            raise GhosthandError(
                "INVALID_ARGUMENT",
                "tail_lines cannot be combined with offset or length",
            )
    if action == "start" and (not command.strip() or "\0" in command):
        raise GhosthandError("INVALID_ARGUMENT", "Provide a nonempty shell command")
    settings = project.settings
    if length is None:
        page_chars = min(OUTPUT_PAGE_CHARS, settings.output_limit)
        clamped_from: int | None = None
    else:
        page_chars, clamped_from = resolve_output_limit(
            settings.output_limit, length, min_value=1, param_name="length"
        )
    restrict = settings.effective_restrict_to_root
    writable_roots = settings.writable_roots
    path = parse_write_path(cwd, writable_roots, restrict=restrict)
    if action == "start":
        settings.check_command(command)
    details["job_id"] = job_id

    async def _op(
        connection: RemoteConnection,
        sftp: RemoteFileSystem,
        root: PurePosixPath,
    ) -> dict[str, Any]:
        request: dict[str, Any] = {"action": action, "job_id": job_id, "root": str(root)}
        if action == "start":
            details["cwd"] = str(path if path.is_absolute() else root / path)
            directory, canonical_writable = await resolve_cwd_path(
                sftp, root, writable_roots, cwd, restrict=restrict
            )
            details["cwd"] = str(directory)
            if not await sftp.isdir(str(directory)):
                raise GhosthandError("PATH_NOT_FOUND", "cwd must be a directory")
            request.update(
                command=command,
                cwd=str(directory),
                restrict_to_root=restrict,
            )
            if restrict:
                request["cwd_roots"] = [
                    str(root),
                    *(str(allowed) for allowed in canonical_writable),
                ]
        result = await _run_helper(connection, request)
        if result.get("error"):
            raise GhosthandError("JOB_NOT_FOUND", "Job ID is unknown or expired")
        if action == "status":
            log_prefixes = project._job_logs
            log_path = str(result.pop("log_path"))
            # Read up to LOG_LIMIT+1 bytes so the extra byte signals raw log overflow.
            size = min(result.pop("log_size"), LOG_LIMIT + 1)
            raw = log_prefixes.get(log_path, b"")
            if len(raw) < size:
                async with sftp.open(log_path, "rb", encoding=None) as log:
                    raw += await log.read(size - len(raw), offset=len(raw))
            # Another poll may have finished a longer read of this append-only log.
            raw = max(raw, log_prefixes.pop(log_path, b""), key=len)
            # shortcut: fixed 8-job in-memory log prefix cache, switch to LRU if many concurrent jobs are polled simultaneously.
            if len(log_prefixes) >= 8:
                del log_prefixes[next(iter(log_prefixes))]
            log_prefixes[log_path] = raw
            truncated = len(raw) > LOG_LIMIT
            text = raw[:LOG_LIMIT].decode("utf-8", "replace")
            if result["state"] in ("running", "lost") and not truncated:
                # Publish complete lines without cutting at a trailing '\r' that may be the first half of CRLF.
                last_nl = text.rfind("\n")
                last_cr = text.rfind("\r", 0, max(0, len(text) - 1))
                text = text[: max(last_nl, last_cr) + 1]
            # 4x bound prevents OutputBuffer truncation from firing when [REDACTED] expands short secrets.
            output = RedactedOutputBuffer(LOG_LIMIT * 4)
            output.append(text, final=True)
            content = output.display()
            if tail_lines is not None:
                if tail_lines == 0:
                    tail = ""
                    tail_truncated = False
                else:
                    lines = content.splitlines(keepends=True)
                    selected = lines[-tail_lines:]
                    cap = min(settings.output_limit, OUTPUT_PAGE_CHARS * 2)
                    kept: list[str] = []
                    total_len = 0
                    tail_truncated = False
                    for line in reversed(selected):
                        if total_len + len(line) > cap:
                            tail_truncated = True
                            if not kept:
                                kept.append(line[-cap:])
                            break
                        kept.append(line)
                        total_len += len(line)
                    kept.reverse()
                    tail = "".join(kept)
                result.update(
                    content=tail,
                    offset=len(content) - len(tail),
                    next_offset=len(content),
                    available_chars=len(content),
                    log_truncated=truncated or tail_truncated,
                )
            else:
                if offset > len(content):
                    raise GhosthandError(
                        "INVALID_ARGUMENT", "Offset exceeds available log"
                    )
                raw_end = min(offset + page_chars, len(content))
                if raw_end < len(content):
                    end = _align_log_page_end(content, offset, raw_end)
                else:
                    end = raw_end
                page = content[offset:end]
                result.update(
                    content=page,
                    offset=offset,
                    next_offset=end,
                    available_chars=len(content),
                    log_truncated=truncated,
                    page_limit=page_chars,
                )
                if clamped_from is not None:
                    result["length_clamped_from"] = clamped_from
        return {**details, **result}

    if action == "status":
        return await project._run_idempotent(_op)
    async with project._session() as (connection, sftp, root):
        return await _op(connection, sftp, root)


async def list_jobs(
    project: ProjectContext,
    details: dict[str, Any],
    *,
    max_results: int = 50,
    state: str = "all",
) -> dict[str, Any]:
    if (
        isinstance(max_results, bool)
        or not 1 <= max_results <= 500
        or state not in ("all", "running", "finished")
    ):
        raise GhosthandError(
            "INVALID_ARGUMENT",
            "Expected 1 <= max_results <= 500 and state in ('all', 'running', 'finished')",
        )

    async def _op(
        connection: RemoteConnection,
        _sftp: RemoteFileSystem,
        root: PurePosixPath,
    ) -> dict[str, Any]:
        details["cwd"] = str(root)
        result = await _run_helper(
            connection,
            {
                "action": "list",
                "root": str(root),
                "max_results": max_results,
                "state": state,
            },
        )
        for job in result.get("jobs", ()):
            cmd = job.get("command")
            if isinstance(cmd, str):
                redactor = RedactedOutputBuffer(max(len(cmd) * 4, 256))
                redactor.append(cmd, final=True)
                job["command"] = redactor.display()
        return {**details, **result}

    return await project._run_idempotent(_op)


async def prune_jobs(
    project: ProjectContext,
    details: dict[str, Any],
    *,
    keep: int | None = None,
    older_than_days: float | None = None,
    prune_all: bool = False,
) -> dict[str, Any]:
    if prune_all and (keep is not None or older_than_days is not None):
        raise GhosthandError(
            "INVALID_ARGUMENT",
            "prune_all cannot be combined with keep or older_than_days",
        )
    if keep is not None and (isinstance(keep, bool) or keep < 0):
        raise GhosthandError("INVALID_ARGUMENT", "keep must be >= 0")
    if older_than_days is not None:
        if isinstance(older_than_days, bool) or not isinstance(
            older_than_days, (int, float)
        ):
            raise GhosthandError(
                "INVALID_ARGUMENT", "older_than_days must be a finite number >= 0"
            )
        try:
            finite = math.isfinite(older_than_days)
        except OverflowError:
            finite = False
        if not finite or older_than_days < 0:
            raise GhosthandError(
                "INVALID_ARGUMENT", "older_than_days must be a finite number >= 0"
            )

    async with project._session() as (connection, _sftp, root):
        details["cwd"] = str(root)
        result = await _run_helper(
            connection,
            {
                "action": "prune",
                "root": str(root),
                "keep": keep,
                "older_than_days": older_than_days,
                "prune_all": prune_all,
            },
        )
        pruned_suffixes = tuple(
            f"/{job_id}/log" for job_id in result.get("pruned_job_ids", ())
        )
        if pruned_suffixes:
            for key in [k for k in project._job_logs if k.endswith(pruned_suffixes)]:
                project._job_logs.pop(key, None)
        return {**details, **result}
