"""Remote shell execution, process-group cancellation, and ripgrep/git literal search."""

from __future__ import annotations

import asyncio
import logging
import re
import shlex
from contextlib import suppress
from pathlib import PurePosixPath
from time import monotonic
from typing import Any
from uuid import uuid4

import anyio
import asyncssh
from asyncssh.constants import FILEXFER_TYPE_DIRECTORY, FILEXFER_TYPE_REGULAR

from .backend import ProjectContext, RemoteConnection, RemoteFileSystem
from .errors import GhosthandError
from .exec_output import OutputBuffer, PagedOutputBuffer, collect_streams, drain_stream
from .remote_files import (
    parse_read_path,
    parse_write_path,
    resolve_cwd_path,
    resolve_read_path,
)
from .settings import resolve_output_limit

_SEARCH_BACKEND_UNAVAILABLE = 69  # EX_UNAVAILABLE
_SEARCH_GREP_GLOBS_UNSUPPORTED = 70
_CANCEL_GROUP_TIMEOUT = 8.0
logger = logging.getLogger("ghosthand")
_MAX_MATCH_TEXT = 500
_TRUNCATED_PREFIX = "...[truncated] "
_TRUNCATED_SUFFIX = " ...[truncated]"
# POSIX awk filter (gawk/mawk compatible) that separates the NUL/colon header from
# match text and keeps a match-centered window of _MAX_MATCH_TEXT Unicode chars on the remote host.
# On byte-oriented awks (e.g. mawk or C locale), pure ASCII lines use the exact byte window while
# multibyte UTF-8 lines compute an exact _MAX_MATCH_TEXT UTF-8 character window without splitting sequences.
_SEARCH_AWK_WINDOW = shlex.quote(
    " ".join(
        (
            'BEGIN { nul = "\\0"; icase = (ENVIRON["GHOSTHAND_ICASE"] == "1");',
            'pat = ENVIRON["GHOSTHAND_PATTERN"]; lpat = icase ? tolower(pat) : pat; plen = length(pat);',
            f'max = {_MAX_MATCH_TEXT}; byte_mode = (length("\\344\\270\\255") == 3);',
            'cont_re = byte_mode ? "[\\200-\\277]" : "";',
            "if (byte_mode) { ptmp = pat; pchars = plen - gsub(cont_re, \"\", ptmp) } else pchars = plen;",
            f'pre = "{_TRUNCATED_PREFIX}"; suf = "{_TRUNCATED_SUFFIX}" }}',
            "{ p1 = index($0, nul); if (!p1) { print; next }",
            'rest = substr($0, p1 + 1); pn = index(rest, nul); pc = index(rest, ":");',
            "p2 = (pn && (!pc || pn < pc)) ? pn : pc; if (!p2) { print; next }",
            "hdr = substr($0, 1, p1 + p2); txt = substr(rest, p2 + 1); n = length(txt);",
            'if (n > 0 && substr(txt, n, 1) == "\\r") { txt = substr(txt, 1, n - 1); n-- }',
            'if (n <= max) { printf "%s%s\\n", hdr, txt; next }',
            "if (byte_mode) {",
            'tmp = txt; n_cont = gsub(cont_re, "", tmp);',
            'if (n - n_cont <= max) { printf "%s%s\\n", hdr, txt; next }',
            "if (n_cont > 0) {",
            "pos = (plen > 0) ? (icase ? index(tolower(txt), lpat) : index(txt, pat)) : 0;",
            "if (!pos || pchars >= max) {",
            "s = pos ? pos : 1; e = s - 1; k = 0;",
            'while (e < n && k < max) { e++; k++; while (e < n) { c = substr(txt, e + 1, 1); if (c >= "\\200" && c <= "\\277") e++; else break } }',
            "} else {",
            "lneed = int((max - pchars) / 2); rneed = max - pchars - lneed;",
            's = pos; lgot = 0; while (s > 1 && lgot < lneed) { s--; c = substr(txt, s, 1); if (c < "\\200" || c > "\\277") lgot++ }',
            "e = pos + plen - 1; rwant = rneed + (lneed - lgot); rgot = 0;",
            'while (e < n && rgot < rwant) { e++; rgot++; while (e < n) { c = substr(txt, e + 1, 1); if (c >= "\\200" && c <= "\\277") e++; else break } }',
            'rem = max - pchars - lgot - rgot; while (s > 1 && rem > 0) { s--; c = substr(txt, s, 1); if (c < "\\200" || c > "\\277") rem-- }',
            "}",
            "win = substr(txt, s, e - s + 1);",
            'out = (s > 1 ? pre : "") win (e < n ? suf : "");',
            'printf "%s%s\\n", hdr, out; next } }',
            "pos = (plen > 0) ? (icase ? index(tolower(txt), lpat) : index(txt, pat)) : 0;",
            "if (!pos) start = 1;",
            "else if (plen >= max) start = pos;",
            "else { start = pos - int((max - plen) / 2);",
            "if (start < 1) start = 1; if (start > n - max + 1) start = n - max + 1 }",
            "win = substr(txt, start, max);",
            'out = (start > 1 ? pre : "") win (start + max - 1 < n ? suf : "");',
            'printf "%s%s\\n", hdr, out }',
        )
    )
)
# Zero-NUL single-pass awk filter (gawk/mawk/busybox-awk compatible) for portable `grep -n` fallback.
# Splits `line:text` on the first ':', applies the same _MAX_MATCH_TEXT match-centered UTF-8-safe
# windowing as _SEARCH_AWK_WINDOW, and frames output with `<GH_F><GH_SEP><line>:<window>` without
# any NUL bytes (BusyBox 1.30.1 awk truncates strings at '\0') and without '!' or `ident (...)`.
_SEARCH_AWK_GREP_WINDOW = shlex.quote(
    " ".join(
        (
            'BEGIN { icase = (ENVIRON["GHOSTHAND_ICASE"] == "1");',
            'pat = ENVIRON["GHOSTHAND_PATTERN"]; lpat = icase ? tolower(pat) : pat; plen = length(pat);',
            f'max = {_MAX_MATCH_TEXT}; byte_mode = (length("\\344\\270\\255") == 3);',
            'cont_re = byte_mode ? "[\\200-\\277]" : "";',
            'if (byte_mode) { ptmp = pat; pchars = plen - gsub(cont_re, "", ptmp) } else pchars = plen;',
            f'pre = "{_TRUNCATED_PREFIX}"; suf = "{_TRUNCATED_SUFFIX}";',
            'fn = ENVIRON["GH_F"]; sep = ENVIRON["GH_SEP"] }',
            '{ pc = index($0, ":"); if (pc == 0) { next }',
            "ln = substr($0, 1, pc - 1); txt = substr($0, pc + 1); n = length(txt);",
            'if (n > 0 && substr(txt, n, 1) == "\\r") { txt = substr(txt, 1, n - 1); n-- }',
            'if (n <= max) { printf "%s%s%s:%s\\n", fn, sep, ln, txt; next }',
            "if (byte_mode) {",
            'tmp = txt; n_cont = gsub(cont_re, "", tmp);',
            'if (n - n_cont <= max) { printf "%s%s%s:%s\\n", fn, sep, ln, txt; next }',
            "if (n_cont > 0) {",
            "pos = (plen > 0) ? (icase ? index(tolower(txt), lpat) : index(txt, pat)) : 0;",
            "if (pos == 0 || pchars >= max) {",
            "s = pos ? pos : 1; e = s - 1; k = 0;",
            'while (e < n && k < max) { e++; k++; while (e < n) { c = substr(txt, e + 1, 1); if (c >= "\\200" && c <= "\\277") e++; else break } }',
            "} else {",
            "lneed = int((max - pchars) / 2); rneed = max - pchars - lneed;",
            's = pos; lgot = 0; while (s > 1 && lgot < lneed) { s--; c = substr(txt, s, 1); if (c < "\\200" || c > "\\277") lgot++ }',
            "e = pos + plen - 1; rwant = rneed + (lneed - lgot); rgot = 0;",
            'while (e < n && rgot < rwant) { e++; rgot++; while (e < n) { c = substr(txt, e + 1, 1); if (c >= "\\200" && c <= "\\277") e++; else break } }',
            'rem = max - pchars - lgot - rgot; while (s > 1 && rem > 0) { s--; c = substr(txt, s, 1); if (c < "\\200" || c > "\\277") rem-- }',
            "}",
            "win = substr(txt, s, e - s + 1);",
            'out = (s > 1 ? pre : "") win; if (e < n) out = out suf;',
            'printf "%s%s%s:%s\\n", fn, sep, ln, out; next } }',
            "pos = (plen > 0) ? (icase ? index(tolower(txt), lpat) : index(txt, pat)) : 0;",
            "if (pos == 0) start = 1;",
            "else if (plen >= max) start = pos;",
            "else { start = pos - int((max - plen) / 2);",
            "if (start < 1) start = 1; if (start > n - max + 1) start = n - max + 1 }",
            "win = substr(txt, start, max);",
            'out = (start > 1 ? pre : "") win; if (start + max - 1 < n) out = out suf;',
            'printf "%s%s%s:%s\\n", fn, sep, ln, out }',
        )
    )
)
# POSIX awk filter (gawk/mawk compatible) that checks whether a single file is emitted
# by `rg --files -0` while capturing its exit status without early exit (avoiding SIGPIPE).
_SEARCH_AWK_SINGLE_FILE = shlex.quote(
    r'BEGIN { RS = "\0"; scope = ENVIRON["GHOSTHAND_SCOPE"]; found = 0; rc = 2; seen = 0 } '
    "$0 == scope { found = 1 } "
    '$0 ~ /^__RC__=[0-9]+$/ { rc = substr($0, 8) + 0; seen = 1 } '
    "END { print found, (seen ? rc : 2) }"
)
# Exit codes: 0 = group gone, 1 = still live after SIGTERM+SIGKILL, 2 = ps/probe failed.
# Single-line without '!' or newlines so shlex.quote stays safe across sh/bash/zsh/fish/csh/tcsh login shells.
# Prefer pure-POSIX /proc/[pid]/stat scanning on Linux to avoid procps `ps -eo` dependency, falling back to `ps`
# when /proc is unavailable, and probe fractional `sleep 0.1` with integer `sleep 1` fallback for minimal BusyBox.
_CANCEL_GROUP = (
    'group=$1; '
    'active() { '
    'if [ -r /proc/self/stat ] && [ -r "/proc/$$/stat" ]; then '
    'for sf in /proc/[0-9]*/stat; do '
    '[ -r "$sf" ] || continue; '
    'st=""; '
    'while IFS= read -r sl || [ -n "$sl" ]; do st="$st $sl"; done <"$sf" 2>/dev/null; '
    'case "$st" in *") "*) ;; *) continue ;; esac; '
    'st=${st##*) }; set -- $st; '
    'if [ "$3" = "$group" ]; then '
    'case "$1" in '
    'Z*|X*) '
    'pd=${sf%/stat}; '
    'for tf in "$pd"/task/[0-9]*/stat; do '
    '[ -r "$tf" ] || continue; '
    'ts=""; '
    'while IFS= read -r tl || [ -n "$tl" ]; do ts="$ts $tl"; done <"$tf" 2>/dev/null; '
    'case "$ts" in *") "*) ;; *) continue ;; esac; '
    'ts=${ts##*) }; set -- $ts; '
    'case "$1" in Z*|X*) ;; *) return 0 ;; esac; '
    'done ;; '
    '*) return 0 ;; '
    'esac; '
    'fi; '
    'done; return 1; '
    'fi; '
    'listing=$(ps -eo pgid=,stat=) || return 2; '
    'printf "%s\\n" "$listing" | awk -v group="$group" '
    '"\\$2 ~ /^Z/ { next } \\$1 == group { live = 1 } END { exit (live ? 0 : 1) }"; '
    '}; '
    'gh_step=""; gh_tries="1 2 3 4 5"; '
    'wait_group() { '
    'if [ -z "$gh_step" ]; then '
    'if sleep 0.1 >/dev/null 2>&1; then gh_step=0.1; gh_tries="1 2 3 4 5"; '
    'elif sleep 1 >/dev/null 2>&1; then gh_step=1; gh_tries="1 2"; '
    'else exit 2; fi; '
    'fi; '
    'for delay in $gh_tries; do '
    'active; case $? in 0) ;; 1) exit 0;; *) exit 2;; esac; '
    'sleep "$gh_step" >/dev/null 2>&1 || exit 2; '
    'done; '
    '}; '
    'active; case $? in 0) ;; 1) exit 0;; *) exit 2;; esac; '
    'kill -TERM "-$group" 2>/dev/null; wait_group; '
    'kill -KILL "-$group" 2>/dev/null; wait_group; '
    'active; case $? in 1) exit 0;; 0) exit 1;; *) exit 2;; esac'
)
# Isolated Python fallback for starting a new session/process group when `setsid --wait` is unavailable.
# Single-line without '!' or newlines so the outer prelude stays csh/tcsh-safe.
_EXEC_PYTHON_LAUNCHER = shlex.quote(
    "import subprocess,sys;"
    'p=subprocess.Popen(["/bin/sh","-c",sys.argv[1],"sh",sys.argv[2]],start_new_session=True);'
    "rc=p.wait();sys.exit(128-rc if rc<0 else rc)"
)
# Pure-POSIX /proc/self/stat verification before reporting $$ as the process-group ID so cancel_group
# can never signal a shared session/process group if an unusual environment broke setsid isolation.
_EXEC_PROC_PGID_CHECK = (
    'gh_cmd=$1; '
    'if [ -r /proc/self/stat ]; then '
    'gh_st=""; '
    'while IFS= read -r gh_sl || [ -n "$gh_sl" ]; do gh_st="$gh_st $gh_sl"; done </proc/self/stat; '
    'case "$gh_st" in *") "*) ;; *) exit 125 ;; esac; '
    'gh_st=${gh_st##*) }; set -- $gh_st; '
    '[ "$3" = "$$" ] && [ "$4" = "$$" ] || exit 125; '
    'elif [ -d /proc ]; then exit 125; '
    'fi; '
    'set -- "$gh_cmd"; '
)


async def run_command(
    project: ProjectContext,
    connection: RemoteConnection,
    command: str,
    cwd: PurePosixPath,
    timeout: int,
    *,
    search: bool = False,
    max_output_chars: int | None = None,
    merge_stderr: bool = False,
    stdin: str | None = None,
) -> dict[str, Any]:
    limit, clamped_from = resolve_output_limit(
        project.settings.output_limit, max_output_chars
    )
    streams = (
        None
        if search
        else {
            "stdout": PagedOutputBuffer(limit),
            "stderr": PagedOutputBuffer(limit),
        }
    )
    stdout = OutputBuffer(limit) if streams is None else streams["stdout"]
    stderr = OutputBuffer(limit) if streams is None else streams["stderr"]

    process = None
    group = None

    async def run() -> int | None:
        nonlocal process, group
        # Wait for the isolated process group ID before starting the command.
        redir = " 2>&1" if merge_stderr and not search else ""
        # Use the remote POSIX-compatible login shell when available and executable, else fall back to /bin/sh.
        # Kept identical to linux_job._POSIX_SHELLS so exec and job start share the same shell policy.
        posix_shell_exec = (
            'sh_bin=/bin/sh; '
            'case "${SHELL:-}" in /*) '
            'case "${SHELL##*/}" in '
            'sh|dash|bash|zsh|ash|ksh|ksh93|mksh|pdksh|yash|oksh) '
            '[ -f "$SHELL" ] && [ -x "$SHELL" ] && sh_bin=$SHELL ;; '
            'esac ;; esac; '
            f'exec "$sh_bin" -c "$1"{redir}'
        )
        shell_exec = 'exec /bin/sh -c "$1"' if search else posix_shell_exec
        if stdin is None:
            ready_marker: str | None = None
            wrapper = (
                f"{_EXEC_PROC_PGID_CHECK}"
                'printf "%s\\n" "$$" >&2; '
                'IFS= read -r start && [ "$start" = start ] || exit 125; '
                f"{shell_exec}"
            )
        else:
            # Two-step stderr handshake guarantees `read -r start` finishes before any stdin bytes are sent.
            ready_marker = f"GH-STDIN-{uuid4().hex}"
            wrapper = (
                f"{_EXEC_PROC_PGID_CHECK}"
                'printf "%s\\n" "$$" >&2; '
                'IFS= read -r start && [ "$start" = start ] || exit 125; '
                f'printf "%s\\n" "{ready_marker}" >&2; '
                f"{shell_exec}"
            )
        # 3-tier isolated process-group launch with zero extra SSH round-trips:
        #   Tier 1: util-linux `setsid --wait` (keeps session leader alive until command exits)
        #   Tier 2: `python3 -I` with `subprocess.Popen(..., start_new_session=True)`
        #   Tier 3: plain/BusyBox `setsid` in a foreground non-leader child (`set +m`, no tail-exec)
        # On WSL, scope tool lookup to `clean_path` inside $(...) so Windows binaries (e.g. python3.exe)
        # are never chosen while leaving the user's command PATH untouched.
        # Keep `gh_run <q_wrapper> sh "$1"` at the tail so wrapper is quoted once and shlex.split(prelude)[-3] stays wrapper.
        q_cwd = shlex.quote(str(cwd))
        clean_path = getattr(connection, "clean_path", None)
        if clean_path:
            q_clean = shlex.quote(clean_path)
            find_setsid = f"$(PATH={q_clean}; command -v setsid 2>/dev/null)"
            find_py = f"$(PATH={q_clean}; command -v python3 2>/dev/null)"
        else:
            find_setsid = "$(command -v setsid 2>/dev/null)"
            find_py = "$(command -v python3 2>/dev/null)"
        prelude = (
            f'cd -P {q_cwd} && [ "$PWD" = {q_cwd} ] || exit 125; '
            "gh_run() { "
            f"gh_setsid={find_setsid}; "
            'if [ -n "$gh_setsid" ] && "$gh_setsid" --wait /bin/sh -c : </dev/null >/dev/null 2>&1; then '
            'exec "$gh_setsid" --wait /bin/sh -c "$1" "$2" "$3"; '
            f'elif gh_py={find_py} && [ -n "$gh_py" ]; then '
            f'exec "$gh_py" -I -c {_EXEC_PYTHON_LAUNCHER} "$1" "$3"; '
            'elif [ -n "$gh_setsid" ]; then '
            'set +m; gh_rc=0; "$gh_setsid" /bin/sh -c "$1" "$2" "$3" || gh_rc=$?; exit "$gh_rc"; '
            "else exit 125; fi; "
            "}; "
            f'gh_run {shlex.quote(wrapper)} sh "$1"'
        )
        launch_cmd = f"/bin/sh -c {shlex.quote(prelude)} sh {shlex.quote(command)}"
        process = await connection.create_process(
            launch_cmd,
            request_pty=False,
            encoding="utf-8",
            errors="replace",
        )
        header = (await process.stderr.readline()).rstrip("\r\n")
        # Reject PID <= 1 or non-numeric output so cancel_group can never signal init or process group 0.
        if not header.isascii() or not header.isdecimal() or int(header) <= 1:
            raise GhosthandError(
                "EXEC_START_FAILED",
                "Could not start an isolated remote process group",
            )
        group = int(header)
        process.stdin.write("start\n")
        if ready_marker is None:
            process.stdin.write_eof()
            return await collect_streams(process, stdout, stderr)
        await drain_stream(process.stdin)
        ack = (await process.stderr.readline()).rstrip("\r\n")
        if ack != ready_marker:
            raise GhosthandError(
                "EXEC_START_FAILED",
                "Could not initialize remote process stdin",
            )
        return await collect_streams(process, stdout, stderr, stdin_data=stdin)

    async def cancel_group() -> str:
        # Use clean_path on WSL so ps/awk/kill resolve to Linux binaries instead of Windows tools;
        # invoke /bin/sh explicitly with PATH inside the script so non-POSIX login shells (csh/tcsh/fish) work.
        clean_path = getattr(connection, "clean_path", None)
        script = (
            f"PATH={shlex.quote(clean_path)}; export PATH; {_CANCEL_GROUP}"
            if clean_path
            else _CANCEL_GROUP
        )
        control = await connection.create_process(
            f"/bin/sh -c {shlex.quote(script)} sh {group}",
            request_pty=False,
        )
        try:
            control.stdin.write_eof()
            await control.wait_closed()
            if control.returncode == 0:
                return "terminated"
            if control.returncode == 1:
                return "still_running"
            return "unknown"
        finally:
            control.close()
            aclose = getattr(control, "aclose", None)
            if aclose is not None:
                with anyio.move_on_after(3, shield=True), suppress(Exception):
                    await aclose()

    async with project._exec_slots:
        started = monotonic()
        timed_out = False
        interrupted = False
        try:
            exit_code = await asyncio.wait_for(run(), timeout)
            state = "exited" if exit_code is not None else "unknown"
        except BaseException as exc:
            interrupted = True
            state = "unknown"
            # Kill the Linux process group BEFORE closing wsl.exe in finally; killing wsl.exe alone orphans Linux children.
            if group is not None:
                with anyio.move_on_after(_CANCEL_GROUP_TIMEOUT, shield=True) as scope:
                    try:
                        state = await cancel_group()
                    except (
                        asyncssh.Error,
                        asyncio.TimeoutError,
                        OSError,
                        GhosthandError,
                    ) as cancel_exc:
                        logger.warning(
                            "Failed to cancel remote process group (%s)",
                            type(cancel_exc).__name__,
                        )
                if scope.cancelled_caught:
                    logger.warning("Timed out waiting to cancel remote process group")
            if not isinstance(exc, asyncio.TimeoutError):
                raise
            # Re-raise external cancellation if it arrived while cancel_group was shielded.
            await anyio.lowlevel.checkpoint_if_cancelled()
            exit_code = None
            timed_out = True
        finally:
            if process is not None:
                if group is None:
                    # Release the wrapper's blocking read if startup failed before sending 'start'.
                    with suppress(Exception):
                        process.stdin.write_eof()
                if interrupted:
                    terminate = getattr(process, "terminate", None)
                    if callable(terminate):
                        with suppress(Exception):
                            terminate()
                process.close()
                # Reap WSL subprocesses under a shielded timeout; AsyncSSH processes only need close().
                aclose = getattr(process, "aclose", None)
                if aclose is not None:
                    with anyio.move_on_after(3, shield=True), suppress(Exception):
                        await aclose()

    if streams is not None:
        for stream in streams.values():
            stream.append("", final=True)

    result = {
        "exit_code": exit_code,
        "stdout": stdout.head if search else stdout.display(),
        "stderr": stderr.display(),
        "stdout_truncated": stdout.total > limit,
        "stderr_truncated": stderr.total > limit,
        "duration_ms": round((monotonic() - started) * 1000),
        "timed_out": timed_out,
        "process_state": state,
    }
    if not search:
        result["output_limit"] = limit
        if clamped_from is not None:
            result["output_limit_clamped_from"] = clamped_from
    if streams is not None and (stdout.total > limit or stderr.total > limit):
        result["output_id"] = project.outputs.store(streams)
        for name, stream_buf in streams.items():
            if stream_buf.total > limit:
                result[f"{name}_total_chars"] = stream_buf.total
                result[f"{name}_cached_chars"] = stream_buf.capture.tell()
                omitted = stream_buf.omitted_range()
                if omitted is not None:
                    result[f"{name}_omitted_offset"] = omitted[0]
                    result[f"{name}_omitted_end"] = omitted[1]
    return result


def with_exec_details(
    result: dict[str, Any], details: dict[str, Any]
) -> dict[str, Any]:
    payload = {**result, **details}
    if result["timed_out"]:
        payload["error_code"] = "TIMEOUT"
    return payload


async def execute(
    project: ProjectContext,
    details: dict[str, Any],
    command: str,
    cwd: str,
    timeout: int,
    max_output_chars: int | None = None,
    merge_stderr: bool = False,
    stdin: str | None = None,
) -> dict[str, Any]:
    settings = project.settings
    restrict = settings.effective_restrict_to_root
    writable_roots = settings.writable_roots
    path = parse_write_path(cwd, writable_roots, restrict=restrict)
    if timeout < 1 or not command.strip() or "\0" in command:
        raise GhosthandError(
            "INVALID_ARGUMENT",
            "Provide a nonempty command and a positive timeout",
        )
    if not isinstance(merge_stderr, bool):
        raise GhosthandError("INVALID_ARGUMENT", "merge_stderr must be a boolean")
    if stdin is not None and not isinstance(stdin, str):
        raise GhosthandError("INVALID_ARGUMENT", "stdin must be a string")
    resolve_output_limit(settings.output_limit, max_output_chars)
    settings.check_command(command)
    async with project._session() as (connection, sftp, root):
        details["cwd"] = str(path if path.is_absolute() else root / path)
        directory, _ = await resolve_cwd_path(
            sftp, root, writable_roots, cwd, restrict=restrict
        )
        details["cwd"] = str(directory)
        if not await sftp.isdir(str(directory)):
            raise GhosthandError("PATH_NOT_FOUND", "cwd must be a directory")
        result = await run_command(
            project,
            connection,
            command,
            directory,
            timeout,
            max_output_chars=max_output_chars,
            merge_stderr=merge_stderr,
            stdin=stdin,
        )
    return with_exec_details(result, details)


def _wrap_search_window(
    producer: str,
    needle: str,
    *,
    regex: bool = False,
    ignore_case: bool = False,
) -> str:
    # Truncate long matching lines around the match on the remote host while preserving
    # the producer's POSIX exit status (0/1/2) AND propagating any non-zero awk exit status
    # without bash pipefail.
    awk_pat = "''" if regex else needle
    icase_env = "GHOSTHAND_ICASE=1 " if (not regex and ignore_case) else ""
    return (
        f'exec 3>&1; rc=$( ( {{ {producer}; echo "P$?" >&4; }} | '
        f"{{ {icase_env}GHOSTHAND_PATTERN={awk_pat} awk {_SEARCH_AWK_WINDOW} >&3; "
        'arc=$?; [ "$arc" -eq 0 ] || echo "A$arc" >&4; } ) 4>&1 ); '
        'gh_p=""; gh_a=""; '
        'for gh_tok in $rc; do case "$gh_tok" in A*) gh_a=${gh_tok#A};; P*) gh_p=${gh_tok#P};; esac; done; '
        'if [ -n "$gh_a" ]; then exit "$gh_a"; fi; '
        'exit "${gh_p:-2}"'
    )


def _escape_git_glob(text: str) -> str:
    return "".join(f"\\{ch}" if ch in "\\*?[]" else ch for ch in text)


_MAX_GLOB_BRACE_DEPTH = 16


def _glob_to_regex(pattern: str) -> re.Pattern[str]:
    n = len(pattern)

    def _scan_char_class(idx: int) -> int:
        j = idx + 1
        if j < n and pattern[j] in ("!", "^"):
            j += 1
        if j < n and pattern[j] == "]":
            j += 1
        while j < n and pattern[j] != "]":
            if pattern[j] == "\\" and j + 1 < n:
                j += 2
            else:
                j += 1
        return j

    # Single O(N) pre-pass pairing balanced `{...}` groups and top-level commas so
    # unmatched opening braces never trigger quadratic rescans.
    brace_map: dict[int, tuple[int, list[int]]] = {}
    brace_stack: list[tuple[int, list[int]]] = []
    bracket_map: dict[int, int] = {}
    idx = 0
    while idx < n:
        c = pattern[idx]
        if c == "\\":
            idx += 2 if idx + 1 < n else 1
        elif c == "[":
            close_bracket = _scan_char_class(idx)
            if close_bracket < n:
                bracket_map[idx] = close_bracket
                idx = close_bracket + 1
            else:
                idx += 1
        elif c == "{":
            brace_stack.append((idx, []))
            idx += 1
        elif c == "," and brace_stack:
            brace_stack[-1][1].append(idx)
            idx += 1
        elif c == "}" and brace_stack:
            open_idx, commas = brace_stack.pop()
            brace_map[open_idx] = (idx, commas)
            idx += 1
        else:
            idx += 1

    def _compile_glob_segment(start: int, end: int, depth: int = 0) -> str:
        out: list[str] = []
        i = start
        while i < end:
            ch = pattern[i]
            if ch == "\\":
                if i + 1 < end:
                    out.append(re.escape(pattern[i + 1]))
                    i += 2
                else:
                    out.append(r"\\")
                    i += 1
            elif ch == "*":
                if i + 1 < end and pattern[i + 1] == "*":
                    if i + 2 < end and pattern[i + 2] == "/":
                        out.append("(?:.*/)?")
                        i += 3
                    else:
                        out.append(".*")
                        i += 2
                else:
                    out.append("[^/]*")
                    i += 1
            elif ch == "?":
                out.append("[^/]")
                i += 1
            elif ch == "[":
                j = bracket_map.get(i)
                if j is None or j >= end:
                    out.append(r"\[")
                    i += 1
                else:
                    body = pattern[i + 1 : j]
                    if body.startswith("!"):
                        body = "^" + body[1:]
                    if body.startswith("^"):
                        out.append(f"[{body}/]")
                    else:
                        out.append(f"[{body}]")
                    i = j + 1
            elif ch == "{" and depth < _MAX_GLOB_BRACE_DEPTH and i in brace_map:
                close_brace, commas = brace_map[i]
                if close_brace < end:
                    branches: list[tuple[int, int]] = []
                    b_start = i + 1
                    for comma in commas:
                        branches.append((b_start, comma))
                        b_start = comma + 1
                    branches.append((b_start, close_brace))
                    # Align with ripgrep's globset: ignore empty branches when non-empty
                    # alternatives exist (e.g. `{2,}` matches only `2`, while `{}` matches empty).
                    non_empty = [(s, e) for s, e in branches if s < e]
                    if non_empty:
                        compiled = "|".join(
                            _compile_glob_segment(s, e, depth + 1)
                            for s, e in non_empty
                        )
                        out.append(f"(?:{compiled})")
                    i = close_brace + 1
                else:
                    out.append(r"\{")
                    i += 1
            else:
                out.append(re.escape(ch))
                i += 1
        return "".join(out)

    return re.compile(rf"\A{_compile_glob_segment(0, n)}\Z")


def _glob_match(pattern: str, text: str) -> bool:
    try:
        return _glob_to_regex(pattern).match(text) is not None
    except re.error:
        return False


def _normalize_glob(raw: str) -> tuple[str, bool, bool]:
    """Return (cleaned_pattern, anchored, dir_only) for a glob body without leading '!'."""
    rooted = raw.startswith("/")
    pat = raw.lstrip("/")
    dir_only = pat.endswith("/")
    pat_clean = pat.rstrip("/")
    anchored = rooted or ("/" in pat_clean)
    return pat_clean, anchored, dir_only


def _glob_matches_file(rel: PurePosixPath, raw: str) -> bool:
    pat_clean, anchored, dir_only = _normalize_glob(raw)
    if not pat_clean:
        return False
    if dir_only:
        effective = f"{pat_clean}/**" if anchored else f"**/{pat_clean}/**"
    else:
        effective = pat_clean if anchored else f"**/{pat_clean}"
    return _glob_match(effective, rel.as_posix())


def _dir_scope_excluded(
    rel: PurePosixPath, *, is_file: bool, globs: list[str]
) -> bool:
    if rel == PurePosixPath(".") or not globs:
        return False
    parts = rel.parts[:-1] if is_file else rel.parts
    for i in range(1, len(parts) + 1):
        directory = PurePosixPath(*parts[:i]).as_posix()
        excluded = False
        for raw in globs:
            is_neg = raw.startswith("!")
            body = raw[1:] if is_neg else raw
            pat_clean, anchored, _dir_only = _normalize_glob(body)
            if not pat_clean:
                continue
            effective = pat_clean if anchored else f"**/{pat_clean}"
            if _glob_match(effective, directory):
                excluded = is_neg
        if excluded:
            return True
    return False


def _git_grep_pathspecs(
    rel: PurePosixPath,
    is_file: bool,
    effective_hidden: bool,
    globs: list[str],
) -> list[str]:
    positive_raw = [g for g in globs if not g.startswith("!")]
    negative_raw = [g[1:] for g in globs if g.startswith("!")]
    rel_str = str(rel)
    excludes: list[str] = (
        []
        if effective_hidden
        else [":(glob,exclude)**/.*", ":(glob,exclude)**/.*/**"]
    )
    for body in negative_raw:
        pat_clean, anchored, dir_only = _normalize_glob(body)
        if not pat_clean:
            continue
        base = pat_clean if anchored else f"**/{pat_clean}"
        if dir_only:
            excludes.append(f":(glob,exclude){base}/**")
        elif base.endswith("/**"):
            excludes.append(f":(glob,exclude){base}")
        else:
            excludes.append(f":(glob,exclude){base}")
            excludes.append(f":(glob,exclude){base}/**")

    if not positive_raw:
        # :(literal) prevents git pathspec metacharacters in sub_path from acting as globs.
        return [f":(literal){rel_str}", *excludes]

    if rel == PurePosixPath("."):
        positives: list[str] = []
        for raw in positive_raw:
            pat_clean, anchored, dir_only = _normalize_glob(raw)
            if not pat_clean:
                continue
            base = pat_clean if anchored else f"**/{pat_clean}"
            if dir_only:
                positives.append(f":(glob){base}/**")
            else:
                positives.append(f":(glob){base}")
        if not positives:
            return [f":(literal){rel_str}", f":(literal,exclude){rel_str}"]
        return [*positives, *excludes]

    if is_file:
        if any(_glob_matches_file(rel, raw) for raw in positive_raw):
            return [f":(literal){rel_str}", *excludes]
        return [f":(literal){rel_str}", f":(literal,exclude){rel_str}"]

    # rel is a subdirectory: scope every positive glob beneath escaped rel.
    esc_rel = _escape_git_glob(rel_str)
    rel_prefix = f"{rel_str}/"
    positives = []
    for raw in positive_raw:
        rooted = raw.startswith("/")
        pat_clean, anchored, dir_only = _normalize_glob(raw)
        if not pat_clean:
            continue
        if not anchored:
            if dir_only:
                if any(_glob_match(pat_clean, part) for part in rel.parts):
                    positives.append(f":(glob){esc_rel}/**")
                else:
                    positives.append(f":(glob){esc_rel}/**/{pat_clean}/**")
            else:
                positives.append(f":(glob){esc_rel}/**/{pat_clean}")
        elif pat_clean == rel_str:
            positives.append(f":(glob){esc_rel}/**")
        elif pat_clean.startswith(rel_prefix):
            suffix = pat_clean[len(rel_prefix) :]
            if dir_only:
                positives.append(f":(glob){esc_rel}/{suffix}/**")
            else:
                positives.append(f":(glob){esc_rel}/{suffix}")
        elif rooted:
            continue
        else:
            if dir_only:
                positives.append(f":(glob){esc_rel}/{pat_clean}/**")
            else:
                positives.append(f":(glob){esc_rel}/{pat_clean}")

    if not positives:
        return [f":(literal){rel_str}", f":(literal,exclude){rel_str}"]
    return [*positives, *excludes]


def _truncate_match_text(
    text: str,
    pattern: str,
    *,
    partial_eof: bool = False,
    regex: bool = False,
    ignore_case: bool = False,
) -> str:
    text = text.removesuffix("\r")
    has_left = text.startswith(_TRUNCATED_PREFIX)
    if has_left:
        text = text[len(_TRUNCATED_PREFIX) :]
    has_right = text.endswith(_TRUNCATED_SUFFIX)
    if has_right:
        text = text[: -len(_TRUNCATED_SUFFIX)]
    if len(text) > _MAX_MATCH_TEXT:
        n = len(text)
        idx = -1
        match_len = len(pattern)
        if pattern:
            if regex:
                try:
                    found = re.search(
                        pattern, text, re.IGNORECASE if ignore_case else 0
                    )
                except re.error:
                    found = None
                if found is not None:
                    idx = found.start()
                    match_len = found.end() - found.start()
            elif ignore_case:
                idx = text.lower().find(pattern.lower())
            else:
                idx = text.find(pattern)
        if idx < 0:
            start = 0
        elif match_len >= _MAX_MATCH_TEXT:
            start = idx
        else:
            start = idx - (_MAX_MATCH_TEXT - match_len) // 2
            start = max(0, min(start, n - _MAX_MATCH_TEXT))
        end = start + _MAX_MATCH_TEXT
        has_left = has_left or start > 0
        has_right = has_right or end < n
        text = text[start:end]
    if partial_eof:
        has_right = True
    prefix = _TRUNCATED_PREFIX if has_left else ""
    suffix = _TRUNCATED_SUFFIX if has_right else ""
    return f"{prefix}{text}{suffix}"


# Probe optional rg / git grep flags inline in pure POSIX sh (no external grep) so legacy
# ripgrep (< 13, lacking --no-require-git) and git (< 2.19, lacking --no-column) stay compatible
# with zero extra SSH round-trips.
_RG_CAPABILITY_PROBE = (
    'rg_help=$(rg --help 2>&1); rg_cfg=""; rg_req=""; '
    'case "$rg_help" in *--no-config*) rg_cfg=--no-config;; esac; '
    'case "$rg_help" in *--no-require-git*) rg_req=--no-require-git;; esac; '
)
_GIT_GREP_CAPABILITY_PROBE = (
    'git_nocol=""; '
    """case "$(git grep -h 2>&1)" in *--column*|*'--[no-]column'*) git_nocol=--no-column;; esac; """
)
# Probe real grep -I (BusyBox 1.30.1 accepts -I as a no-op and still matches text before NUL),
# -Z (--null filename separator), and awk NUL-byte preservation (BusyBox awk truncates at '\0')
# with zero extra SSH round-trips.
_GREP_CAPABILITY_PROBE = (
    "gh_gbin=0; gh_gi=''; "
    "if printf 'a\\n' | grep -I -F -e a >/dev/null 2>&1; then "
    "printf 'a\\000b\\n' | grep -I -F -e a >/dev/null 2>&1; "
    "[ $? -eq 1 ] && gh_gbin=1 && gh_gi=-I; fi; "
    "gh_awknul=0; "
    "printf 'a\\0001:x\\n' | "
    """awk 'BEGIN{n="\\0"}{if(index($0,n)==2) ok=1} END{exit (ok?0:1)}' >/dev/null 2>&1 && gh_awknul=1; """
    "gh_gz=0; "
    'if [ "$gh_awknul" -eq 1 ] && printf \'ok\\n\' | grep -Z -n -H -F -e ok 2>/dev/null | '
    """awk 'BEGIN{n=0} index($0,"\\0"){n=1} END{exit (n?0:1)}'; then gh_gz=1; fi; """
    "gh_binchk=0; "
    'if [ "$gh_gbin" -eq 0 ] && command -v tr >/dev/null 2>&1 && command -v wc >/dev/null 2>&1; then '
    "gh_binchk=1; fi; "
)


def _build_grep_search_branch(
    target: str,
    *,
    is_file: bool,
    effective_hidden: bool,
    exclude_dotgit: bool,
    grep_mode: str,
    grep_icase: str,
    needle: str,
    regex: bool,
    ignore_case: bool,
    frame_sep: str,
) -> str:
    q_target = shlex.quote(target)
    q_sep = shlex.quote(frame_sep)
    awk_pat = "''" if regex else needle
    icase_val = "1" if (not regex and ignore_case) else "0"
    icase_env = "GHOSTHAND_ICASE=1 " if (not regex and ignore_case) else ""
    if is_file:
        # Single-file search always runs the zero-NUL single-pass awk window+framer (gawk/mawk/busybox-awk safe).
        return (
            f"{_GREP_CAPABILITY_PROBE}"
            f"( f={q_target}; "
            'if [ "$gh_gbin" -eq 0 ] && [ -r "$f" ]; then '
            '[ "$gh_binchk" -eq 1 ] || exit 2; '
            'n1=$(LC_ALL=C wc -c < "$f" 2>/dev/null) || exit 2; '
            'case "$n1" in *[0-9]*) ;; *) exit 2;; esac; '
            'brc=$( ( { LC_ALL=C tr -d \'\\000\' < "$f" 2>/dev/null; echo "T$?" >&7; } | '
            '{ n2=$(LC_ALL=C wc -c 2>/dev/null); wrc=$?; set -- $n2; echo "W$wrc" >&7; echo "N$1" >&7; } ) 7>&1 ); '
            'gh_t=""; gh_w=""; gh_n2=""; '
            'for gh_tok in $brc; do case "$gh_tok" in T*) gh_t=${gh_tok#T};; W*) gh_w=${gh_tok#W};; N*) gh_n2=${gh_tok#N};; esac; done; '
            '[ "$gh_t" = "0" ] && [ "$gh_w" = "0" ] || exit 2; '
            'case "$gh_n2" in *[0-9]*) ;; *) exit 2;; esac; '
            "[ $((n1 + 0)) -eq $((gh_n2 + 0)) ] || exit 1; "
            "fi; "
            "exec 5>&1; "
            f'rc=$( ( {{ grep -n ${{gh_gi:+"$gh_gi"}} {grep_mode}{grep_icase} -e {needle} -- "$f"; echo "P$?" >&6; }} | '
            f'{{ GH_F="$f" GH_SEP={q_sep} {icase_env}GHOSTHAND_PATTERN={awk_pat} awk {_SEARCH_AWK_GREP_WINDOW} >&5; '
            'arc=$?; [ "$arc" -eq 0 ] || echo "A$arc" >&6; } ) 6>&1 ); '
            'gh_p=""; gh_a=""; '
            'for gh_tok in $rc; do case "$gh_tok" in A*) gh_a=${gh_tok#A};; P*) gh_p=${gh_tok#P};; esac; done; '
            'if [ -n "$gh_a" ]; then exit "$gh_a"; fi; '
            'exit "${gh_p:-2}" )'
        )
    if not effective_hidden:
        find_prune = "-path '*/.*' -prune -o "
    elif exclude_dotgit:
        find_prune = "-path '*/.git' -prune -o "
    else:
        find_prune = ""
    fast_batch = shlex.quote(
        f'grep -Z -n -H -I {grep_mode}{grep_icase} -e "$GH_PAT" -- "$@" >&5; '
        "case $? in 0) echo M;; 1) ;; *) exit 1;; esac"
    )
    fast_producer = (
        f"( GH_PAT={needle}; export GH_PAT; exec 5>&1; "
        f"gh_sig=$( find {q_target} {find_prune}-type f -exec /bin/sh -c {fast_batch} sh {{}} + 3>&- 4>&-; "
        "[ $? -eq 0 ] || echo E ); "
        'case "$gh_sig" in *E*) exit 2;; *M*) exit 0;; *) exit 1;; esac )'
    )
    fast_cmd = _wrap_search_window(
        fast_producer, needle, regex=regex, ignore_case=ignore_case
    )
    portable_batch = shlex.quote(
        "gh_m=0; gh_e=0; "
        'for f in "$@"; do '
        'if [ "$GH_GBIN" -eq 0 ] && [ -r "$f" ]; then '
        'if [ "$GH_BINCHK" -eq 0 ]; then gh_e=1; continue; fi; '
        'n1=$(LC_ALL=C wc -c < "$f" 2>/dev/null) || { gh_e=1; continue; }; '
        'case "$n1" in *[0-9]*) ;; *) gh_e=1; continue;; esac; '
        'brc=$( ( { LC_ALL=C tr -d \'\\000\' < "$f" 2>/dev/null; echo "T$?" >&7; } | '
        '{ n2=$(LC_ALL=C wc -c 2>/dev/null); wrc=$?; set -- $n2; echo "W$wrc" >&7; echo "N$1" >&7; } ) 7>&1 ); '
        'gh_t=""; gh_w=""; gh_n2=""; '
        'for gh_tok in $brc; do case "$gh_tok" in T*) gh_t=${gh_tok#T};; W*) gh_w=${gh_tok#W};; N*) gh_n2=${gh_tok#N};; esac; done; '
        'if [ "$gh_t" = "0" ] && [ "$gh_w" = "0" ]; then '
        'case "$gh_n2" in *[0-9]*) ;; *) gh_e=1; continue;; esac; '
        'else gh_e=1; continue; fi; '
        "[ $((n1 + 0)) -eq $((gh_n2 + 0)) ] || continue; "
        "fi; "
        f'rc=$( ( {{ grep -n ${{GH_GI:+"$GH_GI"}} {grep_mode}{grep_icase} -e "$GH_PAT" -- "$f"; echo "P$?" >&6; }} | '
        f'{{ GH_F="$f" awk {_SEARCH_AWK_GREP_WINDOW} >&5; '
        'arc=$?; [ "$arc" -eq 0 ] || echo "A$arc" >&6; } ) 6>&1 ); '
        'gh_p=""; gh_a=""; '
        'for gh_tok in $rc; do case "$gh_tok" in A*) gh_a=${gh_tok#A};; P*) gh_p=${gh_tok#P};; esac; done; '
        'if [ -n "$gh_a" ]; then gh_e=1; '
        'else case "$gh_p" in 0) gh_m=1;; 1) ;; *) gh_e=1;; esac; fi; '
        "done; "
        '[ "$gh_m" -eq 1 ] && echo M; exit "$gh_e"'
    )
    portable_cmd = (
        f"( GH_PAT={needle}; GH_GBIN=$gh_gbin; GH_BINCHK=$gh_binchk; GH_GI=$gh_gi; "
        f"GH_SEP={q_sep}; GHOSTHAND_PATTERN={awk_pat}; GHOSTHAND_ICASE={icase_val}; "
        "export GH_PAT GH_GBIN GH_BINCHK GH_GI GH_SEP GHOSTHAND_PATTERN GHOSTHAND_ICASE; "
        "exec 5>&1; "
        f"gh_sig=$( find {q_target} {find_prune}-type f -exec /bin/sh -c {portable_batch} sh {{}} +; "
        "[ $? -eq 0 ] || echo E ); "
        'case "$gh_sig" in *E*) exit 2;; *M*) exit 0;; *) exit 1;; esac )'
    )
    return (
        f"{_GREP_CAPABILITY_PROBE}"
        'if [ "$gh_gbin" -eq 1 ] && [ "$gh_gz" -eq 1 ] && [ "$gh_awknul" -eq 1 ]; then '
        f"{fast_cmd}; "
        f"else {portable_cmd}; fi"
    )


def _check_search_backend_exit(exit_code: int | None) -> None:
    if exit_code == _SEARCH_BACKEND_UNAVAILABLE:
        raise GhosthandError(
            "SEARCH_BACKEND_MISSING",
            "Remote search requires ripgrep (rg), Git, or grep",
        )
    if exit_code == _SEARCH_GREP_GLOBS_UNSUPPORTED:
        raise GhosthandError(
            "SEARCH_BACKEND_MISSING",
            "Remote search with globs requires ripgrep (rg) or Git (grep fallback does not support globs)",
        )


def _rg_single_file_producer(
    rg: str, rg_opts: str, needle: str, q_parent: str, scope: str
) -> str:
    # Explicit rg file paths bypass ignore/glob rules; probe only the parent dir
    # at depth 1 so subdirectories are never traversed and ignore/glob semantics stay intact.
    return (
        f'( chk=$( {{ rg ${{rg_cfg:+"$rg_cfg"}} {rg_opts} --max-depth 1 --files -0 {q_parent}; '
        r"""printf '\0__RC__=%s\0' "$?"; } | """
        f"GHOSTHAND_SCOPE={scope} awk {_SEARCH_AWK_SINGLE_FILE} ); "
        'case "$chk" in '
        f'"1 0") {rg} -- {needle} {scope} ;; '
        '"0 0"|"0 1") exit 1 ;; '
        '"0 "*) exit "${chk#0 }" ;; '
        '"1 "*) exit "${chk#1 }" ;; '
        "*) exit 2 ;; esac )"
    )


def _build_search_command(
    connection: RemoteConnection,
    root: PurePosixPath,
    resolved: PurePosixPath,
    *,
    is_absolute: bool,
    kind: int,
    needle: str,
    include_hidden: bool,
    regex: bool,
    ignore_case: bool,
    active_globs: list[str],
    frame_sep: str | None = None,
) -> tuple[str, PurePosixPath]:
    fixed = "" if regex else " -F"
    icase = " -i" if ignore_case else ""
    glob_opts = "".join(f" -g {shlex.quote(g)}" for g in active_globs)
    rg = f'rg ${{rg_cfg:+"$rg_cfg"}} --color=never --null -n -H{fixed}{icase}'
    if not is_absolute:
        rel = resolved.relative_to(root)
        effective_hidden = include_hidden or any(
            part.startswith(".") and part not in (".", "..") for part in rel.parts
        )
        hidden = " --hidden" if effective_hidden else ""
        git_exclude = (
            " -g '!.git/'" if effective_hidden and ".git" not in rel.parts else ""
        )
        rg_opts = f'${{rg_req:+"$rg_req"}}{hidden}{glob_opts}{git_exclude}'
        if rel == PurePosixPath("."):
            rg_producer = f"{rg} {rg_opts} -- {needle} ."
        elif _dir_scope_excluded(
            rel, is_file=(kind == FILEXFER_TYPE_REGULAR), globs=active_globs
        ):
            rg_producer = "false"
        elif kind == FILEXFER_TYPE_DIRECTORY:
            scope = shlex.quote(f"./{rel}")
            rg_producer = f"{rg} {rg_opts} -- {needle} {scope}"
        else:
            parent = "." if rel.parent == PurePosixPath(".") else f"./{rel.parent}"
            q_parent = shlex.quote(parent)
            scope = shlex.quote(f"./{rel}")
            rg_producer = _rg_single_file_producer(
                rg, rg_opts, needle, q_parent, scope
            )
        git_rel = rel
        search_cwd = root
        grep_target = "." if rel == PurePosixPath(".") else f"./{rel}"
        exclude_dotgit = effective_hidden and ".git" not in rel.parts
    else:
        effective_hidden = include_hidden or any(
            part.startswith(".") and part not in (".", "..") for part in resolved.parts
        )
        hidden = " --hidden" if effective_hidden else ""
        exclude_dotgit = effective_hidden and ".git" not in resolved.parts
        git_exclude = " -g '!.git/'" if exclude_dotgit else ""
        rg_opts = f'${{rg_req:+"$rg_req"}}{hidden}{glob_opts}{git_exclude}'
        if kind == FILEXFER_TYPE_DIRECTORY:
            rg_producer = f"{rg} {rg_opts} -- {needle} ."
            git_rel = PurePosixPath(".")
            search_cwd = resolved
            grep_target = "."
        else:
            target_file = shlex.quote(f"./{resolved.name}")
            git_rel = PurePosixPath(resolved.name)
            search_cwd = resolved.parent
            grep_target = f"./{resolved.name}"
            rg_producer = _rg_single_file_producer(
                rg, rg_opts, needle, ".", target_file
            )
    rg_command = _wrap_search_window(
        rg_producer, needle, regex=regex, ignore_case=ignore_case
    )
    git_mode = "-E" if regex else "-F"
    git_icase = " -i" if ignore_case else ""
    git_pathspecs = " ".join(
        shlex.quote(spec)
        for spec in _git_grep_pathspecs(
            git_rel,
            is_file=(kind == FILEXFER_TYPE_REGULAR),
            effective_hidden=effective_hidden,
            globs=active_globs,
        )
    )
    git_grep = (
        'git grep --no-index --exclude-standard --no-color ${git_nocol:+"$git_nocol"} '
        f"--null -n {git_mode}{git_icase} -I -e {needle} -- {git_pathspecs}"
    )
    git = _wrap_search_window(git_grep, needle, regex=regex, ignore_case=ignore_case)
    if active_globs:
        grep_branch = f"exit {_SEARCH_GREP_GLOBS_UNSUPPORTED}"
    else:
        grep_branch = _build_grep_search_branch(
            grep_target,
            is_file=(kind == FILEXFER_TYPE_REGULAR),
            effective_hidden=effective_hidden,
            exclude_dotgit=exclude_dotgit,
            grep_mode=git_mode,
            grep_icase=git_icase,
            needle=needle,
            regex=regex,
            ignore_case=ignore_case,
            frame_sep=frame_sep or f"__GHSEP_{uuid4().hex[:12]}__",
        )
    # Prefer Linux rg/git/grep on WSL rather than Windows binaries on DrvFs PATH.
    clean_path = getattr(connection, "clean_path", None)
    path_setup = f"export PATH={shlex.quote(clean_path)}; " if clean_path else ""
    command = (
        f"{path_setup}"
        f"if command -v rg >/dev/null 2>&1; then {_RG_CAPABILITY_PROBE}{rg_command}; "
        f"elif command -v git >/dev/null 2>&1; then {_GIT_GREP_CAPABILITY_PROBE}{git}; "
        f"elif command -v grep >/dev/null 2>&1; then {grep_branch}; "
        f"else exit {_SEARCH_BACKEND_UNAVAILABLE}; fi"
    )
    return command, search_cwd


def _parse_search_output(
    output: str,
    *,
    output_truncated: bool,
    root: PurePosixPath,
    resolved: PurePosixPath,
    is_absolute: bool,
    kind: int,
    pattern: str,
    regex: bool,
    ignore_case: bool,
    max_results: int,
    matches: list[dict[str, Any]],
    seen_matches: set[tuple[str, int]] | None = None,
    frame_sep: str | None = None,
) -> None:
    # Collect up to max_results+1 records to detect truncation; normalize rg (path\0line:text),
    # git grep (path\0line\0text), and zero-NUL portable grep (path<frame_sep>line:text).
    # Partition by the record separator BEFORE splitting on '\n' so filenames containing LF remain intact.
    active_sep = (
        frame_sep
        if (frame_sep and "\0" not in output and frame_sep in output)
        else "\0"
    )
    while output and len(matches) <= max_results:
        filename, separator, record = output.partition(active_sep)
        row, newline, output = record.partition("\n")
        if not separator:
            break
        partial_eof = not newline
        if partial_eof and not output_truncated:
            break
        line, sep, text = row.replace("\0", ":", 1).partition(":")
        # Skip malformed or non-UTF-8 (replacement-char) filenames from remote output.
        if (
            sep
            and line.isdecimal()
            and "\\" not in filename
            and "\ufffd" not in filename
        ):
            if not is_absolute:
                match_path: str | None = str(PurePosixPath(filename))
            elif kind == FILEXFER_TYPE_REGULAR:
                match_path = str(resolved)
            else:
                rel_match = PurePosixPath(filename)
                if ".." in rel_match.parts or (
                    rel_match.is_absolute() and not rel_match.is_relative_to(resolved)
                ):
                    match_path = None
                else:
                    match_path = str(resolved / rel_match)
            if match_path is not None:
                line_no = int(line)
                if seen_matches is not None:
                    canon_path = (
                        str(PurePosixPath(match_path))
                        if is_absolute
                        else str(root / match_path)
                    )
                    key = (canon_path, line_no)
                    if key in seen_matches:
                        if partial_eof:
                            break
                        continue
                    seen_matches.add(key)
                matches.append(
                    {
                        "path": match_path,
                        "line": line_no,
                        "text": _truncate_match_text(
                            text,
                            pattern,
                            partial_eof=partial_eof,
                            regex=regex,
                            ignore_case=ignore_case,
                        ),
                    }
                )
        if partial_eof:
            break


async def search(
    project: ProjectContext,
    details: dict[str, Any],
    pattern: str,
    sub_path: str,
    max_results: int,
    include_hidden: bool,
    *,
    regex: bool = False,
    ignore_case: bool = False,
    globs: list[str] | None = None,
    paths: list[str] | None = None,
) -> dict[str, Any]:
    restrict = project.settings.effective_restrict_to_root
    read_roots = project.settings.all_read_roots
    if paths is not None:
        raw_paths: object = paths
        if not isinstance(raw_paths, list) or not raw_paths:
            raise GhosthandError(
                "INVALID_ARGUMENT",
                "paths must be a nonempty list of path strings",
                fields=["paths"],
            )
        target_paths: list[str] = []
        for item in raw_paths:
            if not isinstance(item, str):
                raise GhosthandError(
                    "INVALID_ARGUMENT",
                    "paths must be a nonempty list of path strings",
                    fields=["paths"],
                )
            target_paths.append(item)
        if sub_path != ".":
            raise GhosthandError(
                "INVALID_ARGUMENT",
                "Cannot combine paths with sub_path; pass either sub_path or paths",
                fields=["sub_path", "paths"],
            )
    else:
        target_paths = [sub_path]

    parsed_targets: list[tuple[str, PurePosixPath]] = []
    for raw_target in target_paths:
        details["path"] = raw_target
        parsed_targets.append(
            (raw_target, parse_read_path(raw_target, read_roots, restrict=restrict))
        )
    details["path"] = target_paths[0]

    if not pattern or "\0" in pattern or "\n" in pattern or max_results < 1:
        raise GhosthandError(
            "INVALID_ARGUMENT",
            "Provide a nonempty single-line pattern and a positive max_results",
        )
    active_globs: list[str] = []
    if globs is not None:
        raw_globs: object = globs
        if not isinstance(raw_globs, list):
            raise GhosthandError(
                "INVALID_ARGUMENT",
                "globs must be a list of nonempty single-line glob strings",
                fields=["globs"],
            )
        for item in raw_globs:
            if (
                not isinstance(item, str)
                or not item
                or item == "!"
                or "\0" in item
                or "\n" in item
            ):
                raise GhosthandError(
                    "INVALID_ARGUMENT",
                    "Each glob must be a nonempty single-line pattern and not '!' alone",
                    fields=["globs"],
                )
            body = item.removeprefix("!")
            if ".." in body.lstrip("/").split("/"):
                raise GhosthandError(
                    "INVALID_ARGUMENT",
                    "Each glob must not contain '..' path segments",
                    fields=["globs"],
                )
            active_globs.append(item)
    needle = shlex.quote(pattern)

    async def _op(
        connection: RemoteConnection,
        sftp: RemoteFileSystem,
        root: PurePosixPath,
    ) -> dict[str, Any]:
        details.pop("paths", None)
        resolved_targets: list[tuple[PurePosixPath, bool, int]] = []
        seen_targets: set[PurePosixPath] = set()
        for raw_target, parsed in parsed_targets:
            details["path"] = str(parsed if parsed.is_absolute() else root / parsed)
            resolved, is_absolute = await resolve_read_path(
                sftp, root, read_roots, raw_target, restrict=restrict
            )
            details["path"] = str(resolved)
            kind = (await sftp.stat(str(resolved))).type
            if kind not in (FILEXFER_TYPE_REGULAR, FILEXFER_TYPE_DIRECTORY):
                raise GhosthandError(
                    "INVALID_ARGUMENT",
                    "Search target must be a regular file or directory"
                    if paths is not None
                    else "sub_path must be a regular file or directory",
                )
            if resolved not in seen_targets:
                seen_targets.add(resolved)
                resolved_targets.append((resolved, is_absolute, kind))

        details["path"] = str(resolved_targets[0][0])
        frame_sep = f"__GHSEP_{uuid4().hex[:12]}__"
        if paths is None:
            resolved, is_absolute, kind = resolved_targets[0]
            command, search_cwd = _build_search_command(
                connection,
                root,
                resolved,
                is_absolute=is_absolute,
                kind=kind,
                needle=needle,
                include_hidden=include_hidden,
                regex=regex,
                ignore_case=ignore_case,
                active_globs=active_globs,
                frame_sep=frame_sep,
            )
            result = await run_command(
                project, connection, command, search_cwd, timeout=30, search=True
            )
            _check_search_backend_exit(result["exit_code"])
            output = result.pop("stdout")
            truncated = result.pop("stdout_truncated")
            matches: list[dict[str, Any]] = []
            _parse_search_output(
                output,
                output_truncated=truncated,
                root=root,
                resolved=resolved,
                is_absolute=is_absolute,
                kind=kind,
                pattern=pattern,
                regex=regex,
                ignore_case=ignore_case,
                max_results=max_results,
                matches=matches,
                frame_sep=frame_sep,
            )
            if not matches and not truncated and result["exit_code"] == 0:
                result["exit_code"] = 1
            result["matches"] = matches[:max_results]
            result["output_truncated"] = truncated
            result["truncated"] = truncated or len(matches) > max_results
            return result

        details["paths"] = [str(r) for r, _, _ in resolved_targets]
        matches = []
        seen_matches: set[tuple[str, int]] = set()
        total_duration_ms = 0
        any_output_truncated = False
        any_stderr_truncated = False
        stderr_buf = OutputBuffer(project.settings.output_limit)
        stderr_ended_with_newline = True
        failed_result: dict[str, Any] | None = None
        last_process_state = "exited"

        for resolved, is_absolute, kind in resolved_targets:
            details["path"] = str(resolved)
            command, search_cwd = _build_search_command(
                connection,
                root,
                resolved,
                is_absolute=is_absolute,
                kind=kind,
                needle=needle,
                include_hidden=include_hidden,
                regex=regex,
                ignore_case=ignore_case,
                active_globs=active_globs,
                frame_sep=frame_sep,
            )
            target_result = await run_command(
                project, connection, command, search_cwd, timeout=30, search=True
            )
            _check_search_backend_exit(target_result["exit_code"])
            total_duration_ms += target_result["duration_ms"]
            last_process_state = target_result["process_state"]
            target_output = target_result.pop("stdout")
            target_truncated = target_result.pop("stdout_truncated")
            any_output_truncated = any_output_truncated or target_truncated
            any_stderr_truncated = (
                any_stderr_truncated or target_result["stderr_truncated"]
            )
            if target_result["stderr"]:
                if stderr_buf.total > 0 and not stderr_ended_with_newline:
                    stderr_buf.append("\n")
                stderr_buf.append(target_result["stderr"])
                stderr_ended_with_newline = target_result["stderr"].endswith("\n")
            _parse_search_output(
                target_output,
                output_truncated=target_truncated,
                root=root,
                resolved=resolved,
                is_absolute=is_absolute,
                kind=kind,
                pattern=pattern,
                regex=regex,
                ignore_case=ignore_case,
                max_results=max_results,
                matches=matches,
                seen_matches=seen_matches,
                frame_sep=frame_sep,
            )
            if target_result["exit_code"] not in (0, 1):
                failed_result = target_result
                break
            if len(matches) > max_results:
                break

        truncated = any_output_truncated or len(matches) > max_results
        if failed_result is not None:
            final_exit_code = failed_result["exit_code"]
            timed_out = failed_result["timed_out"]
            process_state = failed_result["process_state"]
        else:
            details["path"] = str(resolved_targets[0][0])
            final_exit_code = 0 if (matches or truncated) else 1
            timed_out = False
            process_state = last_process_state

        return {
            "exit_code": final_exit_code,
            "stderr": stderr_buf.display(),
            "stderr_truncated": any_stderr_truncated or stderr_buf.total > stderr_buf.limit,
            "duration_ms": total_duration_ms,
            "timed_out": timed_out,
            "process_state": process_state,
            "matches": matches[:max_results],
            "output_truncated": any_output_truncated,
            "truncated": truncated,
        }

    result = await project._run_idempotent(_op)
    return with_exec_details(result, details)
