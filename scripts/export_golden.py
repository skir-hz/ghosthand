#!/usr/bin/env python3
"""Export golden data from the frozen Python baseline into testdata/golden/*.json.

Runs strictly read-only against the Python checkout: bytecode writing is disabled, every temporary
file lives in the system temp directory, and nothing is ever connected to or executed remotely.
Remote command strings are captured by driving the real baseline functions with fake connections
instead of re-implementing their f-strings here.

File layout: {"source_commit", "generator", "cases": {<group>: [<case>, ...]}}.
Run it with an interpreter that has the baseline's dependencies installed, e.g. its .venv.
"""

from __future__ import annotations

import sys

# Must precede every baseline/third-party import so no __pycache__ appears in the baseline checkout.
sys.dont_write_bytecode = True

import argparse
import asyncio
import base64
import contextlib
import hashlib
import io
import json
import logging
import os
import re
import shlex
import subprocess
import tempfile
from collections.abc import AsyncIterator
from pathlib import Path, PurePosixPath
from types import SimpleNamespace
from typing import Any, Callable
from unittest import mock

GENERATOR = "scripts/export_golden.py"
REPO_ROOT = Path(__file__).resolve().parents[1]
STANDALONE_SCRIPTS = ("linux_job.py", "linux_sync.py", "wsl_fs.py")

FIXED_HEX = "0123456789abcdef0123456789abcdef"
CLEAN_PATH = "/usr/local/bin:/usr/bin:/bin"
# zlib output differs between zlib builds, so the compressed linux_sync.py argv is a fixed token here.
LINUX_SYNC_PAYLOAD = "LINUX_SYNC_ZLIB_B64"

Cases = dict[str, list[dict[str, Any]]]


# --------------------------------------------------------------------------------------------------
# Baseline access
# --------------------------------------------------------------------------------------------------


def git(repo: Path, *args: str) -> bytes:
    return subprocess.run(
        ["git", "--no-optional-locks", "-C", str(repo), *args],
        check=True,
        capture_output=True,
    ).stdout


def verify_baseline(repo: Path, expected: str) -> None:
    head = git(repo, "rev-parse", "--short", "HEAD").decode("ascii").strip()
    full = git(repo, "rev-parse", "HEAD").decode("ascii").strip()
    if not re.fullmatch(r"[0-9a-f]{7,40}", expected) or not full.startswith(expected):
        sys.exit(f"error: {repo} is at {head}, expected {expected} (see --expected-commit)")
    dirty = git(repo, "status", "--porcelain", "--", "ghosthand").decode("utf-8", "replace")
    if dirty.strip():
        sys.exit(f"error: {repo}/ghosthand has local changes; the baseline must be clean")


def import_baseline(repo: Path) -> SimpleNamespace:
    sys.path.insert(0, str(repo))
    import ghosthand  # pyright: ignore[reportMissingImports]
    from ghosthand import (  # pyright: ignore[reportMissingImports]
        cli,
        errors,
        exec_output,
        init,
        ipc,
        remote_exec,
        remote_files,
        remote_info,
        remote_jobs,
        remote_sync,
        settings,
        sudo,
        sync_stream,
        unified_diff,
        wsl_backend,
    )

    if Path(str(ghosthand.__file__)).resolve().parent != (repo / "ghosthand").resolve():
        sys.exit(f"error: imported ghosthand from {ghosthand.__file__}, not from {repo}")
    return SimpleNamespace(
        cli=cli,
        errors=errors,
        exec_output=exec_output,
        init=init,
        ipc=ipc,
        remote_exec=remote_exec,
        remote_files=remote_files,
        remote_info=remote_info,
        remote_jobs=remote_jobs,
        remote_sync=remote_sync,
        settings=settings,
        sudo=sudo,
        sync_stream=sync_stream,
        unified_diff=unified_diff,
        wsl_backend=wsl_backend,
    )


# --------------------------------------------------------------------------------------------------
# Encoding helpers
# --------------------------------------------------------------------------------------------------

Segments = list[tuple[str, int]]
# (stream, offset, length, limit, omitted_only)
OutputRequest = tuple[str, int, Any, int, bool]


def seg(*parts: str | tuple[str, int]) -> Segments:
    """Describe a possibly huge input as (text, repeat) pairs."""
    return [part if isinstance(part, tuple) else (part, 1) for part in parts]


def join_segments(segments: Segments) -> str:
    return "".join(text * repeat for text, repeat in segments)


def dump_segments(segments: Segments) -> list[dict[str, Any]]:
    return [{"text": text, "repeat": repeat} for text, repeat in segments]


def text_value(text: str) -> dict[str, Any]:
    """Expected text: always runes + sha256 of the UTF-8 bytes, plus the text itself when small."""
    value: dict[str, Any] = {
        "runes": len(text),
        "sha256": hashlib.sha256(text.encode("utf-8")).hexdigest(),
    }
    if len(text) <= 4096:
        value["text"] = text
    return value


def split_chunks(text: str, width: int) -> list[str]:
    """Split by Unicode code points; width 0 means one single chunk."""
    if width == 0:
        return [text]
    return [text[i : i + width] for i in range(0, len(text), width)]


def error_value(exc: Any) -> dict[str, Any]:
    payload = exc.payload()
    return {
        "error_code": payload["error_code"],
        "message": payload["message"],
        "details": payload["details"],
    }


_ESCAPE_RAW = re.compile("[\x7f-\x9f\u200b-\u200f\u2028-\u202e\u2060-\u2069\ufeff]")


def dump_json(data: dict[str, Any]) -> bytes:
    text = json.dumps(data, ensure_ascii=False, indent=2)
    # Keep CJK readable, but never emit raw C1, bidi, zero-width, or line-separator characters.
    text = _ESCAPE_RAW.sub(lambda match: f"\\u{ord(match[0]):04x}", text)
    return (text + "\n").encode("utf-8")


# --------------------------------------------------------------------------------------------------
# Fake connections used to capture remote command strings
# --------------------------------------------------------------------------------------------------


class _Captured(Exception):
    """Abort a baseline coroutine right after its remote command was recorded."""


class _FakeProcess:
    def __init__(self, stderr_lines: list[str], *, fail_read: bool = False) -> None:
        self._stderr_lines = stderr_lines
        self.returncode = 0
        self.stdin = SimpleNamespace(write=lambda _data: None, write_eof=lambda: None)
        self.stdout = SimpleNamespace(read=self._fail if fail_read else self._eof)
        self.stderr = SimpleNamespace(read=self._eof, readline=self._readline)

    async def _fail(self, _size: int = -1) -> str:
        raise _Captured

    async def _eof(self, _size: int = -1) -> str:
        return ""

    async def _readline(self) -> str:
        return self._stderr_lines.pop(0)

    async def wait_closed(self) -> None:
        return None

    def close(self) -> None:
        return None


class _FakeConnection:
    def __init__(
        self, clean_path: str | None = None, processes: list[_FakeProcess] | None = None
    ) -> None:
        if clean_path is not None:
            self.clean_path = clean_path
        self.commands: list[str] = []
        self.inputs: list[str | None] = []
        self._processes = processes if processes is not None else []

    async def create_process(self, command: str, **_kwargs: Any) -> _FakeProcess:
        self.commands.append(command)
        if not self._processes:
            raise _Captured
        return self._processes.pop(0)

    async def run(self, command: str, *, input: str | None = None, **_kwargs: Any) -> Any:
        self.commands.append(command)
        self.inputs.append(input)
        raise _Captured


def _hex_factory(*values: str) -> Callable[[], Any]:
    remaining = list(values)
    return lambda: SimpleNamespace(hex=remaining.pop(0))


def _drive(coro: Any) -> None:
    with contextlib.suppress(_Captured):
        asyncio.run(coro)


def _fake_project(**extra: Any) -> Any:
    return SimpleNamespace(
        settings=SimpleNamespace(output_limit=12_000),
        _exec_slots=asyncio.Semaphore(1),
        **extra,
    )


def capture_run_command(gh: SimpleNamespace, command: str, cwd: str, **options: Any) -> str:
    clean_path = options.pop("clean_path", None)
    process = _FakeProcess(["4321\n", f"GH-STDIN-{FIXED_HEX}\n"])
    connection = _FakeConnection(clean_path, [process])
    with mock.patch.object(gh.remote_exec, "uuid4", _hex_factory(FIXED_HEX)):
        _drive(
            gh.remote_exec.run_command(
                _fake_project(), connection, command, PurePosixPath(cwd), 30, **options
            )
        )
    assert len(connection.commands) == 1
    return connection.commands[0]


def capture_cancel_group(gh: SimpleNamespace, group: int, clean_path: str | None) -> str:
    # A stream failure after the group header makes run_command cancel the remote process group.
    failing = _FakeProcess([f"{group}\n"], fail_read=True)
    connection = _FakeConnection(clean_path, [failing, _FakeProcess([])])
    _drive(
        gh.remote_exec.run_command(
            _fake_project(), connection, "true", PurePosixPath("/srv/app"), 30
        )
    )
    assert len(connection.commands) == 2
    return connection.commands[1]


def capture_info(gh: SimpleNamespace, root: str, clean_path: str | None) -> str:
    connection = _FakeConnection(clean_path)

    async def run_idempotent(op: Any) -> Any:
        return await op(connection, None, PurePosixPath(root))

    project = SimpleNamespace(
        settings=SimpleNamespace(root=PurePosixPath(root)), _run_idempotent=run_idempotent
    )
    _drive(gh.remote_info.gather_info(project, {}))
    return connection.commands[0]


def capture_sudo(
    gh: SimpleNamespace, directory: str, argv: list[str], *, require_password: bool
) -> str:
    connection = _FakeConnection()
    fs = SimpleNamespace(isdir=mock.AsyncMock(return_value=True))
    root = PurePosixPath("/srv/app")

    @contextlib.asynccontextmanager
    async def session() -> AsyncIterator[Any]:
        yield connection, fs, root

    settings_kwargs: dict[str, Any] = {}
    if not require_password:
        # Only WSL distributions already running as uid 0 skip `sudo -S`.
        settings_kwargs["wsl_distro"] = "Ubuntu-22.04"
    project = SimpleNamespace(
        sudo_enabled=True,
        settings=gh.settings.Settings("sudo.example", "dev", root, "", **settings_kwargs),
        _sudo_slot=asyncio.Lock(),
        _session=session,
        _resolved_wsl=("Ubuntu-22.04", "root", 0),
    )
    with (
        mock.patch.object(gh.sudo, "uuid4", _hex_factory("a" * 32, "b" * 32, "c" * 32)),
        mock.patch.object(gh.sudo, "_approve_sudo", mock.AsyncMock(return_value=b"")),
        mock.patch.object(
            gh.sudo,
            "resolve_cwd_path",
            mock.AsyncMock(return_value=(PurePosixPath(directory), False)),
        ),
    ):
        _drive(gh.sudo.execute(project, {}, argv, directory, 30))
    return connection.commands[0]


def capture_wsl(gh: SimpleNamespace, make_coro: Callable[[], Any], *hexes: str) -> list[str]:
    """Record the full wsl.exe argv of one subprocess launch."""
    recorded: list[list[str]] = []

    async def fake_exec(*args: str, **_kwargs: Any) -> Any:
        recorded.append(list(args))
        raise _Captured

    with (
        mock.patch.object(gh.wsl_backend, "uuid4", _hex_factory(*hexes)),
        mock.patch.object(gh.wsl_backend, "find_wsl_exe", lambda: "wsl.exe"),
        mock.patch.object(gh.wsl_backend.asyncio, "create_subprocess_exec", fake_exec),
    ):
        _drive(make_coro())
    return recorded[0]


def _wsl_connection(gh: SimpleNamespace, distro: str, user: str | None) -> Any:
    return gh.wsl_backend.WSLConnection(
        "wsl.exe",
        distro,
        user,
        SimpleNamespace(is_closed=lambda: False),
        resolved_distro=distro,
        resolved_user=user or "dev",
        resolved_uid=1000,
        clean_path=CLEAN_PATH,
        drvfs_mounts=("/mnt/c",),
    )


# --------------------------------------------------------------------------------------------------
# scripts.json
# --------------------------------------------------------------------------------------------------


def build_scripts(gh: SimpleNamespace, repo: Path, commit: str) -> Cases:
    def unquote(symbol: str) -> str:
        (raw,) = shlex.split(getattr(gh.remote_exec, symbol))
        return raw

    # These two scripts are locals of coroutines, so take them from the captured launch commands.
    sudo_argv = shlex.split(capture_sudo(gh, "/srv/app", ["/usr/bin/id"], require_password=True))
    wsl_argv = capture_wsl(
        gh, lambda: _wsl_connection(gh, "Ubuntu-22.04", None).create_process("true"), FIXED_HEX
    )

    inline: list[tuple[str, str, str]] = [
        ("sync_manifest.py", "remote_sync._REMOTE_MANIFEST_PY", gh.remote_sync._REMOTE_MANIFEST_PY),
        (
            "sync_manifest_bootstrap.sh",
            "remote_sync._REMOTE_MANIFEST_SH",
            gh.remote_sync._REMOTE_MANIFEST_SH,
        ),
        ("sync_chown.py", "remote_sync._REMOTE_CHOWN_PY", gh.remote_sync._REMOTE_CHOWN_PY),
        (
            "sync_chown_bootstrap.sh",
            "remote_sync._REMOTE_CHOWN_SH",
            gh.remote_sync._REMOTE_CHOWN_SH,
        ),
        ("search_window.awk", "remote_exec._SEARCH_AWK_WINDOW", unquote("_SEARCH_AWK_WINDOW")),
        (
            "search_grep_window.awk",
            "remote_exec._SEARCH_AWK_GREP_WINDOW",
            unquote("_SEARCH_AWK_GREP_WINDOW"),
        ),
        (
            "search_single_file.awk",
            "remote_exec._SEARCH_AWK_SINGLE_FILE",
            unquote("_SEARCH_AWK_SINGLE_FILE"),
        ),
        ("cancel_group.sh", "remote_exec._CANCEL_GROUP", gh.remote_exec._CANCEL_GROUP),
        (
            "exec_python_launcher.py",
            "remote_exec._EXEC_PYTHON_LAUNCHER",
            unquote("_EXEC_PYTHON_LAUNCHER"),
        ),
        (
            "exec_proc_pgid_check.sh",
            "remote_exec._EXEC_PROC_PGID_CHECK",
            gh.remote_exec._EXEC_PROC_PGID_CHECK,
        ),
        (
            "probe_rg_caps.sh",
            "remote_exec._RG_CAPABILITY_PROBE",
            gh.remote_exec._RG_CAPABILITY_PROBE,
        ),
        (
            "probe_git_grep_caps.sh",
            "remote_exec._GIT_GREP_CAPABILITY_PROBE",
            gh.remote_exec._GIT_GREP_CAPABILITY_PROBE,
        ),
        (
            "probe_grep_caps.sh",
            "remote_exec._GREP_CAPABILITY_PROBE",
            gh.remote_exec._GREP_CAPABILITY_PROBE,
        ),
        (
            "remote_sha256.sh",
            "remote_files._REMOTE_SHA256_SCRIPT",
            gh.remote_files._REMOTE_SHA256_SCRIPT,
        ),
        (
            "remote_owner.sh",
            "remote_files._REMOTE_OWNER_ONLY_SCRIPT",
            gh.remote_files._REMOTE_OWNER_ONLY_SCRIPT,
        ),
        (
            "remote_stat_sha256_owner.sh",
            "remote_files._REMOTE_STAT_SHA256_OWNER_SCRIPT",
            gh.remote_files._REMOTE_STAT_SHA256_OWNER_SCRIPT,
        ),
        ("remote_info_probe.sh", "remote_info._PROBE_SCRIPT", gh.remote_info._PROBE_SCRIPT),
        (
            "job_bootstrap.sh",
            "remote_jobs._JOB_BOOTSTRAP_SCRIPT",
            gh.remote_jobs._JOB_BOOTSTRAP_SCRIPT,
        ),
        (
            "sync_bundle_bootstrap.sh",
            "sync_stream._REMOTE_BUNDLE_SH",
            gh.sync_stream._REMOTE_BUNDLE_SH,
        ),
        ("wsl_fs_bootstrap.sh", "wsl_backend._BOOTSTRAP", gh.wsl_backend._BOOTSTRAP),
        (
            "wsl_process_wrapper.sh",
            "wsl_backend.WSLConnection.create_process",
            wsl_argv[wsl_argv.index("-c") + 1],
        ),
        ("sudo_gate.sh", "sudo.execute gate", sudo_argv[sudo_argv.index("-c") + 1]),
    ]
    entries = [(name, source, text.encode("utf-8")) for name, source, text in inline]
    for name in STANDALONE_SCRIPTS:
        # Read committed blobs: core.autocrlf may have rewritten the baseline worktree to CRLF.
        path = f"ghosthand/{name}"
        entries.append((name, path, git(repo, "cat-file", "blob", f"{commit}:{path}")))

    cases = []
    for name, source, data in sorted(entries):
        if b"\r" in data:
            sys.exit(f"error: {source} contains a carriage return")
        cases.append(
            {
                "name": name,
                "source": source,
                "bytes": len(data),
                "sha256": hashlib.sha256(data).hexdigest(),
                "text": data.decode("utf-8"),
            }
        )
    return {"scripts": cases}


# --------------------------------------------------------------------------------------------------
# redaction.json
# --------------------------------------------------------------------------------------------------


def build_redaction(gh: SimpleNamespace) -> Cases:
    out = gh.exec_output
    begin, end = "-----BEGIN OPENSSH PRIVATE KEY-----", "-----END OPENSSH PRIVATE KEY-----"
    rsa_begin, rsa_end = "-----BEGIN RSA PRIVATE KEY-----", "-----END RSA PRIVATE KEY-----"
    ordinary = "passwordless=yes mysecret=value BearerCount=2\r\n"
    spaces = " \t" * 90
    inputs: list[tuple[str, str]] = [
        ("empty", ""),
        ("plain_lines", "hello\nworld\r\n中文日志\n"),
        ("non_matches", ordinary),
    ]
    prefixes = {
        "aws_secret_access_key": "AWS_SECRET_ACCESS_KEY=",
        "openai_api_key": "OPENAI_API_KEY=",
        "anthropic_api_key": "ANTHROPIC_API_KEY=",
        "json_github_token": ' "GITHUB_TOKEN":',
        "api_token": "API_TOKEN: ",
        "access_token": "'access_token' = ",
        "authorization_bearer": "Authorization: Bearer ",
        "authorization_basic": "Authorization: Basic ",
        "json_authorization_basic": '"authorization": basic\t',
        "bearer_tab": "x Bearer\t",
        "long_whitespace_before_equals": "db_password" + " " * 180 + "=",
        "client_secret": "CLIENT_SECRET=",
        "app_secret_key": "app_secret_key:",
    }
    inputs += [
        (f"prefix_{name}", f'{ordinary}{prefix}"synthetic value"\r\nnext')
        for name, prefix in prefixes.items()
    ]
    inputs += [
        (
            "empty_prompts_and_late_value",
            f"fake Password:\r\nBearer {spaces}\nSECRET={spaces}value\nPassword:{spaces}",
        ),
        ("empty_password_prompt", "Password:\r\nnext line\n"),
        ("empty_bearer", "Bearer   \nnext line\n"),
        ("field_name_split_by_newline", "password\n=visible\n"),
        ("non_ascii_boundary", "密password=synthetic\n密码=可见\n"),
        ("dotted_and_dashed_boundary", "x.password=one\nx-api_token=two\nx1password=three\n"),
        ("two_fields_on_one_line", "user=dev password=one token=two\nafter\n"),
        ("carriage_return_ends_hidden_line", "password=one\rvisible\n"),
        # ANSI stripping, including sequences that would otherwise split a credential name.
        ("ansi_csi_in_field_name", "pass\x1b[31mword\x1b[0m=synthetic\nok\n"),
        ("ansi_charset_escape_in_field_name", "passwo\x1b(Brd=synthetic\n"),
        ("ansi_osc_st_terminated", "Bea\x1b]8;;url\x1b\\rer token\n"),
        ("ansi_osc_bel_terminated", "\x1b]0;window title\x07pass\x1b]0;t\x07word=synthetic\n"),
        ("ansi_osc_c1_st_terminated", "\x9d0;title\x9cBearer token\n"),
        ("ansi_c1_csi", "\x9b1mpass\x9b0mword=synthetic\n"),
        ("ansi_unterminated_csi_reset_by_newline", "a\x1b[31\nb\n"),
        ("ansi_unterminated_osc_reset_by_newline", "a\x1b]0;title\nb\n"),
        ("ansi_non_ascii_aborts_escape", "a\x1b[31中b\x1b中c\n"),
        ("bell_and_backspace_dropped", "a\x07b\x08c\n"),
        ("esc_at_eof", "tail\x1b"),
        # PEM private keys.
        ("pem_standard", f"before\n{rsa_begin}\nAAAA\nBBBB\n{rsa_end}\nafter\n"),
        ("pem_openssh_inline", f"x {begin}synthetic{end} GITHUB_TOKEN=synthetic\nnext\n"),
        (
            "pem_pgp_block",
            "-----BEGIN PGP PRIVATE KEY BLOCK-----\nxx\n-----END PGP PRIVATE KEY BLOCK-----\nok\n",
        ),
        ("pem_plain", "-----BEGIN PRIVATE KEY-----\nxx\n-----END PRIVATE KEY-----\nok\n"),
        ("pem_mismatched_end_keeps_hiding", f"{begin}\nxx\n{rsa_end}\nyy\n{end}\nok\n"),
        ("pem_two_blocks", f"{begin}\nx\n{end}\nmid\n{rsa_begin}\ny\n{rsa_end}\nend\n"),
        ("pem_public_key_visible", "-----BEGIN PUBLIC KEY-----\nxx\n-----END PUBLIC KEY-----\n"),
        ("pem_certificate_visible", "-----BEGIN CERTIFICATE-----\nxx\n-----END CERTIFICATE-----\n"),
        (
            "pem_ansi_interrupted",
            f"-----BEGIN OPEN\x1b[0mSSH PRIVATE KEY-----\nsecret\n-----END \x1b[1m{end[9:]}\nok\n",
        ),
        ("pem_unterminated_at_eof", f"diagnostic {begin}\nunterminated-secret\nmore\n"),
        ("pem_redraw_inside_block", f"{begin}\rframe\nsecret\r\nmore\rredraw\n{end}\n旧\r完成\r"),
        ("pem_partial_header_at_eof", "text -----BEGIN OPENSSH PRIV"),
        ("pem_long_label_not_matched", f"-----BEGIN {'A' * 70} PRIVATE KEY-----\nvisible\n"),
        (
            "terminal_redraws_and_credentials",
            "历史\r\n进度 10%\r\x1b[2K进度 100%\r\n"
            "pass\x1b[31mwo\x1b(Brd=synthetic\x1b[0m\n"
            "Bea\x1b]8;;url\x1b\\rer token\n"
            "-----BEGIN OPEN\x1b[0mSSH PRIVATE KEY-----\rframe\nsecret\n"
            f"{end}\n旧\r完成\r",
        ),
    ]

    widths = [0, 1, 7]
    limit = 2_000
    cases = []
    for name, text in inputs:
        per_width = []
        for width in widths:
            redacted = out.RedactedOutputBuffer(limit)
            terminal = out.TerminalOutputBuffer(limit)
            paged = out.PagedOutputBuffer(limit)
            for buffer in (redacted, terminal, paged):
                for chunk in split_chunks(text, width):
                    buffer.append(chunk)
                buffer.append("", final=True)
            per_width.append(
                {
                    "redacted": {"display": redacted.display(), "total": redacted.total},
                    "terminal": {"display": terminal.display(), "total": terminal.total},
                    "paged": {
                        "display": paged.display(),
                        "total": paged.total,
                        "capture": paged.capture.getvalue(),
                    },
                }
            )
        if any(result != per_width[0] for result in per_width):
            sys.exit(f"error: redaction case {name} depends on chunk boundaries")
        cases.append(
            {
                "name": name,
                "input": text,
                "limit": limit,
                "chunk_widths": widths,
                "expected": per_width[0],
            }
        )
    return {"buffers": cases}


# --------------------------------------------------------------------------------------------------
# pagination.json
# --------------------------------------------------------------------------------------------------


def _buffer_result(buffer: Any) -> dict[str, Any]:
    omitted = buffer.omitted_range()
    result = {
        "display": text_value(buffer.display()),
        "total": buffer.total,
        "omitted_range": list(omitted) if omitted is not None else None,
    }
    if hasattr(buffer, "capture"):
        result["capture"] = text_value(buffer.capture.getvalue())
    return result


def _build_output_buffers(gh: SimpleNamespace) -> list[dict[str, Any]]:
    lines = "".join(f"line-{i:04d}: payload\n" for i in range(200))
    digits = "".join(str(i % 10) for i in range(500))
    cjk_lines = "".join(f"第{i:03d}行：数据\n" for i in range(120))
    long_head = "H" * 200 + "\n" + "".join(f"t-{i:03d}\n" for i in range(60))
    long_tail = "".join(f"h-{i:03d}\n" for i in range(60)) + "T" * 200 + "\n"
    specs: list[tuple[str, int, Segments]] = [
        ("empty", 100, seg("")),
        ("under_limit", 100, seg("short\n")),
        ("exact_limit", 100, seg(("a", 100))),
        ("one_over_limit", 100, seg(("a", 101))),
        ("digits_40_60_split", 100, seg(digits)),
        ("single_line_40_60_split_large", 12_000, seg(("x", 50_000))),
        *((f"multiline_limit_{n}", n, seg(lines)) for n in (100, 140, 200, 500, 1000)),
        ("cjk_multiline", 200, seg(cjk_lines)),
        ("cjk_single_line", 100, seg(("汉", 1_000))),
        ("cjk_exact_limit", 100, seg(("汉", 100))),
        ("astral_runes", 100, seg(("😀", 300))),
        ("long_head_line", 120, seg(long_head)),
        ("long_tail_line", 120, seg(long_tail)),
        ("tail_starts_right_after_newline", 100, seg(("a", 300), "\n", ("b", 38))),
        ("only_newlines", 100, seg(("\n", 500))),
        ("omitted_digit_count_grows_marker", 100, seg(("z", 1_037))),
        ("limit_smaller_than_marker", 20, seg(("q", 500))),
    ]
    cases = []
    for name, limit, segments in specs:
        text = join_segments(segments)
        results = []
        for width in (0, 7):
            buffer = gh.exec_output.OutputBuffer(limit)
            for chunk in split_chunks(text, width):
                buffer.append(chunk)
            results.append(_buffer_result(buffer))
        assert results[0] == results[1], name
        cases.append(
            {
                "name": name,
                "limit": limit,
                "input": dump_segments(segments),
                "chunk_widths": [0, 7],
                "expected": results[0],
            }
        )
    return cases


def _build_stream_buffers(gh: SimpleNamespace) -> Cases:
    # Chunks are explicit here because an oversized frame starts streaming at a chunk boundary.
    frame = [seg(("甲", 8192))] * 8 + [seg(("甲", 1))]
    specs: list[tuple[str, int, list[Segments]]] = [
        ("cr_redraw_keeps_last_frame", 1000, [seg("10%\r20%\r"), seg("100%\ndone")]),
        ("crlf_preserved", 1000, [seg("a\r\nb\r"), seg("\nc\r\n")]),
        ("cr_crlf_keeps_last_frame", 1000, [seg("old\rnew\r\r\nnext\n")]),
        ("trailing_cr_keeps_frame", 1000, [seg("old\r完成\r")]),
        ("empty_redraw_lines", 1000, [seg("\r\r\n\n\rx\n")]),
        ("frame_at_limit_is_discarded", 1000, [seg(("a", 65_536)), seg("\rnew\n")]),
        ("frame_over_limit_is_streamed", 1000, [seg(("a", 65_537)), seg("\rnew\n")]),
        ("cjk_oversized_frame_then_redraw", 1000, [*frame, seg("\rold\r完成")]),
    ]

    def run(factory: Any, limit: int, chunks: list[Segments]) -> dict[str, Any]:
        buffer = factory(limit)
        for chunk in chunks:
            buffer.append(join_segments(chunk))
        buffer.append("", final=True)
        return _buffer_result(buffer)

    def build(factory: Any, items: list[tuple[str, int, list[Segments]]]) -> list[dict[str, Any]]:
        return [
            {
                "name": name,
                "limit": limit,
                "chunks": [dump_segments(chunk) for chunk in chunks],
                "expected": run(factory, limit, chunks),
            }
            for name, limit, chunks in items
        ]

    paged_specs: list[tuple[str, int, list[Segments]]] = [
        *specs,
        ("capture_at_cap", 12_000, [seg(("0123456789abcdefghi\n", 10_000))]),
        ("capture_capped_at_200k", 12_000, [seg(("L payload line!!\n", 15_000))]),
        ("capture_capped_with_large_limit", 550_000, [seg(("a", 240_000))]),
        ("capture_cap_counts_runes", 12_000, [seg(("乙", 205_000), ":tail")]),
        (
            "capture_after_redaction",
            1000,
            [seg("GITHUB_TOKEN=synthetic\n"), seg(("ok line\n", 400))],
        ),
    ]
    return {
        "terminal_output_buffer": build(gh.exec_output.TerminalOutputBuffer, specs),
        "paged_output_buffer": build(gh.exec_output.PagedOutputBuffer, paged_specs),
    }


def _build_output_pages(gh: SimpleNamespace) -> list[dict[str, Any]]:
    rows = "".join(f"row-{i:04d} ok\n" for i in range(300))
    huge = seg(("L payload line!!\n", 15_000))
    specs: list[tuple[str, int, Segments, Segments, list[OutputRequest]]] = [
        (
            "normal_paging_aligns_to_newline",
            12_000,
            seg(rows),
            seg("short stderr\n"),
            [
                ("stdout", 0, 1_000, 12_000, False),
                ("stdout", 996, 1_000, 12_000, False),
                ("stdout", 5, 100, 12_000, False),
                ("stdout", 0, None, 12_000, False),
                ("stdout", 0, None, 500, False),
                ("stdout", 0, 1, 12_000, False),
                ("stdout", 3_590, 50, 12_000, False),
                ("stdout", 3_600, 50, 12_000, False),
                ("stdout", 999_999, 50, 12_000, False),
                ("stdout", 0, 250_000, 12_000, False),
                ("stderr", 0, None, 12_000, False),
                ("stderr", 0, 1_000, 12_000, True),
            ],
        ),
        (
            "long_single_line_falls_back_to_raw_slices",
            12_000,
            seg(("z", 25_000)),
            seg(""),
            [
                ("stdout", 0, 10_000, 12_000, False),
                ("stdout", 10_000, 10_000, 12_000, False),
                ("stdout", 20_000, 10_000, 12_000, False),
                ("stdout", 0, 50_000, 12_000, False),
                ("stderr", 0, None, 12_000, False),
            ],
        ),
        (
            "cjk_offsets_count_runes",
            200,
            seg(("汉字行\n", 300)),
            seg(""),
            [("stdout", 0, 101, 200, False), ("stdout", 4, 9, 200, False)],
        ),
        (
            "omitted_only_middle_range",
            2_000,
            seg(("item value 0001\n", 2_500)),
            seg("short stderr\n"),
            [
                ("stdout", 0, 1_000, 2_000, True),
                ("stdout", 5_000, 1_000, 2_000, True),
                ("stdout", 5_001, 1_000, 2_000, True),
                ("stdout", 38_000, 5_000, 2_000, True),
                ("stdout", 39_999, 1_000, 2_000, True),
                ("stdout", 0, 1_000, 2_000, False),
                ("stderr", 7, 1_000, 2_000, True),
            ],
        ),
        (
            "capture_cap_bounds_every_page",
            12_000,
            huge,
            seg(""),
            [
                ("stdout", 0, 200_000, 12_000, False),
                ("stdout", 0, 250_000, 12_000, False),
                ("stdout", 199_990, None, 12_000, False),
                ("stdout", 200_000, None, 12_000, False),
                ("stdout", 300_000, None, 12_000, False),
                ("stdout", 195_000, 12_000, 12_000, True),
                ("stdout", 200_000, 12_000, 12_000, True),
            ],
        ),
        (
            "invalid_requests",
            12_000,
            seg("x\n"),
            seg(""),
            [
                ("stdout", -1, None, 12_000, False),
                ("stdout", 0, 0, 12_000, False),
                ("stdout", 0, -5, 12_000, False),
            ],
        ),
    ]
    cases = []
    for name, buffer_limit, stdout, stderr, requests in specs:
        streams = {}
        for stream_name, segments in (("stdout", stdout), ("stderr", stderr)):
            buffer = gh.exec_output.PagedOutputBuffer(buffer_limit)
            buffer.append(join_segments(segments), final=True)
            streams[stream_name] = buffer
        cache = gh.exec_output.OutputCache()
        output_id = cache.store(streams)
        pages = []
        for stream_name, offset, length, limit, omitted_only in requests:
            page: dict[str, Any] = {
                "stream": stream_name,
                "offset": offset,
                "length": length,
                "limit": limit,
                "omitted_only": omitted_only,
            }
            try:
                result = cache.page(
                    output_id, stream_name, offset, length, limit, omitted_only=omitted_only
                )
            except gh.errors.GhosthandError as exc:
                page["error"] = error_value(exc)
            else:
                page["result"] = {**result, "content": text_value(result["content"])}
            pages.append(page)
        cases.append(
            {
                "name": name,
                "buffer_limit": buffer_limit,
                "stdout": dump_segments(stdout),
                "stderr": dump_segments(stderr),
                "pages": pages,
            }
        )
    return cases


def _build_output_limits(gh: SimpleNamespace) -> list[dict[str, Any]]:
    cases = []
    for default, requested, min_value, param_name in (
        (12_000, None, 100, "max_output_chars"),
        (12_000, 100, 100, "max_output_chars"),
        (12_000, 99, 100, "max_output_chars"),
        (12_000, 0, 100, "max_output_chars"),
        (12_000, -1, 100, "max_output_chars"),
        (12_000, 50_000, 100, "max_output_chars"),
        (12_000, 200_000, 100, "max_output_chars"),
        (12_000, 200_001, 100, "max_output_chars"),
        (300_000, None, 100, "max_output_chars"),
        (300_000, 250_000, 100, "max_output_chars"),
        (300_000, 300_001, 100, "max_output_chars"),
        (12_000, 1, 1, "length"),
        (12_000, 0, 1, "length"),
        (12_000, 250_000, 1, "length"),
    ):
        case: dict[str, Any] = {
            "default_limit": default,
            "requested": requested,
            "min_value": min_value,
            "param_name": param_name,
        }
        try:
            limit, clamped_from = gh.settings.resolve_output_limit(
                default, requested, min_value=min_value, param_name=param_name
            )
        except gh.errors.GhosthandError as exc:
            case["error"] = error_value(exc)
        else:
            case["limit"] = limit
            case["clamped_from"] = clamped_from
        cases.append(case)
    return cases


def _build_truncate_match(gh: SimpleNamespace) -> list[dict[str, Any]]:
    rx = gh.remote_exec
    pre, suf = rx._TRUNCATED_PREFIX, rx._TRUNCATED_SUFFIX
    core = "x" * 500
    special = r"""needle.*'"\$%s"""
    long_pattern = "P" * 580
    specs: list[tuple[str, str, str, dict[str, bool]]] = [
        ("short_strips_cr", "hello needle\r", "needle", {}),
        ("exact_500", "a" * 494 + "needle\r", "needle", {}),
        ("match_near_start", "xxneedle" + "y" * 800 + "\r", "needle", {}),
        ("match_centered", "a" * 700 + "needle" + "b" * 700, "needle", {}),
        ("match_centered_odd_budget", "a" * 700 + "seven77" + "b" * 700, "seven77", {}),
        ("match_near_end", "a" * 800 + "needlezz\r", "needle", {}),
        ("special_characters_literal", "l" * 650 + special + "r" * 650, special, {}),
        ("pattern_longer_than_window", "a" * 120 + long_pattern + "b" * 120, long_pattern, {}),
        ("pattern_longer_than_window_at_start", long_pattern + "tail", long_pattern, {}),
        ("pattern_absent", "q" * 700, "absent", {}),
        ("cjk_window_counts_runes", "甲" * 700 + "目标" + "乙" * 700, "目标", {}),
        ("left_marker_kept", pre + core, "x", {}),
        ("right_marker_kept", core + suf, "x", {}),
        ("right_marker_kept_with_cr", core + suf + "\r", "x", {}),
        ("both_markers_kept", pre + core + suf, "x", {}),
        ("partial_eof_right_marker_once", core + suf, "x", {"partial_eof": True}),
        ("partial_eof_both_markers_once", pre + core + suf, "x", {"partial_eof": True}),
        ("partial_eof_adds_right_marker", pre + core, "x", {"partial_eof": True}),
        ("partial_eof_short", "short", "short", {"partial_eof": True}),
        ("partial_eof_match_near_tail", "a" * 700 + "needle", "needle", {"partial_eof": True}),
        ("ignore_case_literal", "a" * 700 + "NeEdLe" + "b" * 700, "needle", {"ignore_case": True}),
        ("case_sensitive_miss", "a" * 700 + "NeEdLe" + "b" * 700, "needle", {}),
        ("regex", "a" * 700 + "foo1234bar" + "b" * 700, r"foo\d{4}bar", {"regex": True}),
        (
            "regex_ignore_case",
            "a" * 700 + "FOO9876BAR" + "b" * 700,
            r"foo\d{4}bar",
            {"regex": True, "ignore_case": True},
        ),
        ("regex_match_longer_than_window", "a" * 50 + "z" * 700 + "b" * 50, "z+", {"regex": True}),
        ("invalid_regex_falls_back", "q" * 700 + "match", "[unclosed", {"regex": True}),
        ("empty_text", "", "x", {}),
    ]
    cases = []
    for name, text, pattern, flags in specs:
        options = {"partial_eof": False, "regex": False, "ignore_case": False, **flags}
        cases.append(
            {
                "name": name,
                "text": text,
                "pattern": pattern,
                **options,
                "expected": rx._truncate_match_text(text, pattern, **options),
            }
        )
    return cases


def _build_log_page_ends(gh: SimpleNamespace) -> list[dict[str, Any]]:
    # raw_end is always < len(content): callers only align pages that do not reach the end.
    return [
        {
            "name": name,
            "content": content,
            "offset": offset,
            "raw_end": raw_end,
            "expected": gh.remote_jobs._align_log_page_end(content, offset, raw_end),
        }
        for name, content, offset, raw_end in (
            ("last_lf", "aa\nbb\ncc\n", 0, 7),
            ("lf_exactly_at_end", "aa\nbb\ncc\n", 0, 6),
            ("no_newline", "abcdefgh", 0, 5),
            ("lf_before_offset_ignored", "aa\nbbbbbb", 3, 7),
            ("standalone_cr", "10%\r20%\r30%", 0, 9),
            ("cr_after_lf_wins", "a\nbb\rcc", 0, 6),
            ("lf_after_cr_wins", "a\rbb\ncc", 0, 6),
            ("crlf_kept_together", "aa\r\nbb\r\ncc", 0, 7),
            ("crlf_at_raw_end_backs_off", "abcdef\r\ngh", 0, 7),
            ("crlf_with_single_char_page", "\r\nab", 0, 1),
            ("cjk", "中文\n日志\n尾部", 0, 7),
        )
    ]


def build_pagination(gh: SimpleNamespace) -> Cases:
    return {
        "output_buffer": _build_output_buffers(gh),
        **_build_stream_buffers(gh),
        "output_cache_page": _build_output_pages(gh),
        "resolve_output_limit": _build_output_limits(gh),
        "truncate_match_text": _build_truncate_match(gh),
        "align_log_page_end": _build_log_page_ends(gh),
    }


# --------------------------------------------------------------------------------------------------
# glob.json
# --------------------------------------------------------------------------------------------------


def build_glob(gh: SimpleNamespace) -> Cases:
    rx = gh.remote_exec
    many_open = "{" * 2_000
    glob_match: list[tuple[str, list[str]]] = [
        ("*.py", ["a.py", "sub/a.py", ".py", "a.pyc"]),
        ("**/*.py", ["a.py", "x/y/a.py", "a.txt"]),
        ("src/**", ["src/a", "src/a/b", "src", "srcs/a"]),
        ("src/**/test_*.py", ["src/test_a.py", "src/x/y/test_b.py", "src/x/b.py"]),
        ("a**b", ["ab", "a/x/b", "axb"]),
        ("a?c", ["abc", "a/c", "ac", "a中c"]),
        ("**/{templates,tests}", ["templates", "tests", "x/templates", "src", "templates2"]),
        ("**/{a,{templates,tests}}", ["a", "x/templates", "sub/tests", "b"]),
        ("{a,b{1,2}}.{py,ts}", ["a.py", "b1.ts", "b2.py", "b.py"]),
        ("templates{2,}", ["templates2", "templates", "templates3"]),
        ("templates{,2}", ["templates2", "templates"]),
        ("templates{}", ["templates", "templates2"]),
        ("x{,}y", ["xy", "x,y"]),
        ("{one}", ["one", "{one}"]),
        (r"\{templates,tests\}", ["{templates,tests}", "templates", "tests"]),
        (r"{a\,b,c}", ["a,b", "c", "a"]),
        (r"\*.py", ["*.py", "a.py"]),
        (r"a\?b", ["a?b", "axb"]),
        ("trailing\\", ["trailing\\", "trailing"]),
        ("{templates", ["{templates", "templates"]),
        ("{a,{b,c}", ["{a,b", "{a,c", "a"]),
        ("a}b", ["a}b", "ab"]),
        ("a,b", ["a,b", "a"]),
        ("[{,}]", ["{", ",", "}", "a"]),
        ("{[a,b],c}", ["a", ",", "c", "d"]),
        ("{[}],c}", ["}", "c"]),
        ("[abc]x", ["ax", "dx"]),
        ("[a-c]x", ["bx", "dx"]),
        ("[!a]x", ["bx", "ax", "/x"]),
        ("[^a]x", ["bx", "ax", "/x"]),
        ("[]a]x", ["]x", "ax", "bx"]),
        ("[!]a]x", ["bx", "]x", "ax"]),
        (r"[\]a]x", ["]x", "ax"]),
        ("[abc", ["[abc", "a"]),
        ("[z-a]", ["z", "a", "[z-a]"]),
        ("a.b+c(d)$", ["a.b+c(d)$", "aXb+c(d)$"]),
        ("line", ["line\n", "line"]),
        ("", ["", "a"]),
        ("{" * 16 + "a,b" + "}" * 16, ["a", "b", "{a,b}"]),
        ("{" * 17 + "a,b" + "}" * 17, ["a", "b", "{a,b}"]),
        ("{" * 25 + "a,b" + "}" * 25, ["a", "{" * 9 + "a,b" + "}" * 9]),
        (many_open, [many_open, "x"]),
    ]
    normalize = ["*.py", "/top.txt", "sub/*.ts", "vendor/", "/vendor/", "//a//", "/", "a/b/", "**"]
    matches_file = [
        ("src/app.py", "*.{py,ts}"),
        ("src/app.py", "*.md"),
        ("src/app.py", "/app.py"),
        ("src/app.py", "/src/app.py"),
        ("src/app.py", "src/*.py"),
        ("src/app.py", "src/"),
        ("src/app.py", "/src/"),
        ("a/src/app.py", "/src/"),
        ("a/src/app.py", "src/"),
        ("a/src/app.py", "src/*.py"),
        ("app.py", "/"),
        ("a/b/c.txt", "a/**"),
        ("a/b/c.txt", "**/b/*"),
    ]
    dir_scope: list[tuple[str, bool, list[str]]] = [
        (".", False, ["!templates/"]),
        ("templates", False, []),
        ("templates", False, ["!templates/"]),
        ("templates/a.py", True, ["!templates/"]),
        ("templates/a.py", True, ["!templates/", "*.py"]),
        ("templates/a.py", True, ["*.py", "!templates/"]),
        ("templates", False, ["!templates/", "templates/"]),
        ("templates/a.py", True, ["!templates/", "templates/"]),
        ("templates", False, ["!templates/**", "*.py"]),
        ("templates/sub", False, ["!templates/**", "*.py"]),
        ("templates/sub/a.py", True, ["!templates/**", "*.py"]),
        ("a/templates/b.py", True, ["!templates/"]),
        ("a/templates/b.py", True, ["!/templates/"]),
        ("ghosthand/templates", False, ["!templates{2,}/"]),
        ("ghosthand/templates2", False, ["!templates{2,}/"]),
        ("a/b/c", False, ["!a", "a/b"]),
        ("a.py", True, ["!a.py"]),
        ("src", False, ["!/", "!"]),
    ]
    pathspecs: list[tuple[str, bool, bool, list[str]]] = [
        (".", False, False, []),
        ("a:b", True, True, []),
        (
            ".",
            False,
            True,
            ["*.py", "/top.txt", "sub/*.ts", "!vendor/", "!/root_only.py"],
        ),
        (".", False, False, ["docs/", "!docs/**", "!*.min.js"]),
        (".", False, True, ["/"]),
        ("a[1]", False, True, ["*.py", "a[1]/*.ts", "nested/*.js", "/other/*.md"]),
        ("sub", False, True, ["/other/*.py"]),
        ("sub", False, True, ["sub/", "gen/", "/sub", "sub/deep/", "x/y/"]),
        ("a/b", False, False, ["b/", "!a/b/skip"]),
        ("src/app.py", True, True, ["*.py", "!test_*.py"]),
        ("src/app.py", True, True, ["*.md", "/app.py"]),
        ("中文 目录", False, True, ["*.md"]),
    ]
    sync_parts: list[tuple[str, str]] = [
        ("a/b/c", "a/**/c"),
        ("a/c", "a/**/c"),
        ("a/b/c", "a/*"),
        ("a/b/c", "**"),
        ("a", "**/a"),
        ("a/b", "a/b/**"),
        ("a/b", "a/**/**/b"),
        ("a/B", "a/b"),
        ("x1", "x[0-9]"),
        ("xa", "x[!0-9]"),
        ("x[", "x["),
        ("a.b", "a?b"),
    ]
    exclude_sets = {
        "common": ["*.map", "node_modules", "dist/*.tmp", "**/*.pyc", "logs/"],
        "double_star_suffix": ["node_modules/**"],
        "backslashes": ["dist\\*.tmp", ".\\build\\"],
        "rooted_and_dot": ["/secret.txt", "./tmp", "/", ""],
        "nested_dir_only": ["a/b/", "x/**/cache/"],
        "none": [],
    }
    exclude_paths: list[tuple[str, bool]] = [
        ("app.js.map", False),
        ("assets/app.js.map", False),
        ("assets/app.js", False),
        ("node_modules", True),
        ("node_modules/pkg/index.js", False),
        ("sub/node_modules/a.js", False),
        ("dist/a.tmp", False),
        ("dist/sub/a.tmp", False),
        ("mod.pyc", False),
        ("a/b/mod.pyc", False),
        ("logs", True),
        ("logs", False),
        ("logs/app.log", False),
        ("build/out.o", False),
        ("secret.txt", False),
        ("sub/secret.txt", False),
        ("tmp/x", False),
        ("a/b", False),
        ("a/b", True),
        ("a/b/c", False),
        ("x/1/2/cache/f", False),
    ]
    return {
        "glob_match": [
            {"pattern": pattern, "text": text, "expected": rx._glob_match(pattern, text)}
            for pattern, texts in glob_match
            for text in texts
        ],
        "normalize_glob": [
            dict(zip(("raw", "pattern", "anchored", "dir_only"), (raw, *rx._normalize_glob(raw))))
            for raw in normalize
        ],
        "glob_matches_file": [
            {
                "path": path,
                "glob": raw,
                "expected": rx._glob_matches_file(PurePosixPath(path), raw),
            }
            for path, raw in matches_file
        ],
        "dir_scope_excluded": [
            {
                "path": path,
                "is_file": is_file,
                "globs": globs,
                "expected": rx._dir_scope_excluded(
                    PurePosixPath(path), is_file=is_file, globs=globs
                ),
            }
            for path, is_file, globs in dir_scope
        ],
        "escape_git_glob": [
            {"text": text, "expected": rx._escape_git_glob(text)}
            for text in ("plain/path", "a[1]", "w*ld?", "back\\slash", "{a,b}", "中 文")
        ],
        "git_grep_pathspecs": [
            {
                "path": path,
                "is_file": is_file,
                "effective_hidden": hidden,
                "globs": globs,
                "expected": rx._git_grep_pathspecs(PurePosixPath(path), is_file, hidden, globs),
            }
            for path, is_file, hidden, globs in pathspecs
        ],
        "sync_glob_match_parts": [
            {
                "path": path,
                "pattern": pattern,
                "expected": gh.remote_sync._glob_match_parts(path.split("/"), pattern.split("/")),
            }
            for path, pattern in sync_parts
        ],
        "sync_matches_exclude": [
            {
                "patterns": patterns,
                "path": path,
                "is_dir": is_dir,
                "expected": gh.remote_sync._matches_exclude(path, is_dir, patterns),
            }
            for patterns in exclude_sets.values()
            for path, is_dir in exclude_paths
        ],
    }


# --------------------------------------------------------------------------------------------------
# unified_diff.json
# --------------------------------------------------------------------------------------------------


def _build_parse_unified(gh: SimpleNamespace) -> list[dict[str, Any]]:
    marker = "\\ No newline at end of file\n"
    git_diff = (
        "\ndiff --git a/a.py b/a.py\nold mode 100644\nnew mode 100755\n"
        "index 1111111..2222222 100755\n--- a/a.py\n+++ b/a.py\n"
        "@@ -1,3 +1,3 @@ def first():\n def first():\n-    return 1\n+    return 2\n \n"
        "@@ -10,3 +10,4 @@ def second():\n def second():\n     x = '中文'\n"
        "+    y = '新增'\n     return x\n\n"
    )
    two_files = "diff --git a/{0} b/{0}\n--- a/{0}\n+++ b/{0}\n@@ -1 +1 @@\n-a\n+b\n"
    plain_two = "--- a/{0}\n+++ b/{0}\n@@ -1 +1 @@\n-a\n+b\n"
    specs = [
        ("git_diff_multi_hunk_cjk_trailing_blank_lines", git_diff),
        (
            "bare_hunks_crlf_without_final_newline",
            "@@\r\n alpha\r\n-beta\r\n+gamma\r\n@@ section @@\r\n keep\r\n-drop",
        ),
        (
            "crlf_diff_u_headers",
            "--- a.py\t2026-01-01\r\n+++ a.py\t2026-01-02\r\n@@ -1,2 +1,4 @@\r\n"
            " header\r\n+inserted1\r\n+\r\n footer\r\n",
        ),
        (
            "body_lines_look_like_headers",
            "@@ -1,6 +1,5 @@\n ---\n +++\n @@ -1,2 +1,2 @@\n--- old banner\n"
            "+++ new banner\n-@@ old marker\n+@@ new marker\n-removed line\n",
        ),
        ("single_line_counts", "@@ -5 +5 @@\n-old\n+new\n"),
        ("pure_deletion", "@@ -1,2 +1 @@\n keep\n-drop\n"),
        ("no_newline_on_removed", f"@@ -1,2 +1,2 @@\n line1\n-old_end\n{marker}+new_end\n"),
        ("no_newline_on_added", f"@@ -1,2 +1,2 @@\n line1\n-old_end\n+new_end\n{marker}"),
        (
            "no_newline_on_both",
            f"@@ -1,2 +1,2 @@\n line1\n-old_end\n{marker}+new_end\n{marker}",
        ),
        ("no_newline_on_context", f"@@ -1,2 +1,2 @@\n-old1\n+new1\n tail\n{marker}"),
        ("reject_empty", ""),
        ("reject_only_blank_lines", "\n\n"),
        ("reject_headers_without_hunk", "diff --git a/a.py b/a.py\n--- a/a.py\n+++ b/a.py\n"),
        ("reject_pure_insertion", "@@ -0,0 +1,2 @@\n+added1\n+added2\n"),
        ("reject_second_hunk_only_added", "@@\n a\n-b\n+c\n@@\n+only_added\n"),
        ("reject_two_git_files", two_files.format("a.py") + two_files.format("b.py")),
        (
            "reject_two_git_headers_in_preamble",
            "diff --git a/a.py b/a.py\nold mode 100644\ndiff --git a/b.py b/b.py\n@@ -1 +1 @@\n-c\n+d\n",
        ),
        ("reject_two_plain_files", plain_two.format("f1.py") + plain_two.format("f2.py")),
        (
            "reject_duplicate_old_header",
            "--- a/f1.py\n--- a/f2.py\n+++ b/f2.py\n@@ -1 +1 @@\n-a\n+b\n",
        ),
        (
            "reject_duplicate_new_header",
            "--- a/f1.py\n+++ b/f1.py\n+++ b/f2.py\n@@ -1 +1 @@\n-a\n+b\n",
        ),
        ("reject_text_before_hunk", "random text\n@@\n-a\n+b\n"),
        ("reject_empty_context_line", "@@\n a\n\n-b\n+c\n"),
        ("reject_unknown_tag", "@@\n a\ngarbage\n-b\n+c\n"),
        ("reject_marker_first", f"@@\n{marker}-a\n+b\n"),
        ("reject_duplicate_marker", f"@@\n-a\n{marker}{marker}+b\n"),
        ("reject_other_backslash_line", "@@ -1 +1 @@\n-old\n+new\n\\junk\n"),
        ("reject_unclosed_hunk_header", "@@ -1,2 +1,2\n-a\n+b\n"),
        ("reject_malformed_hunk_numbers", "@@ -1,abc +1,1 @@\n-a\n+b\n"),
        ("reject_count_too_small", "@@ -1 +1 @@\n-old\n"),
        ("reject_count_exceeded", "@@ -1 +1 @@\n-old\n+new\n extra\n"),
    ]
    cases = []
    for name, text in specs:
        case: dict[str, Any] = {"name": name, "input": text}
        try:
            case["edits"] = gh.unified_diff.parse_unified_diff(text)
        except gh.ipc.ClientError as exc:
            case["error"] = error_value(exc)
        if name.startswith("reject_") != ("error" in case):
            sys.exit(f"error: unexpected unified diff outcome for {name}")
        cases.append(case)
    return cases


def _build_apply_patch(gh: SimpleNamespace) -> list[dict[str, Any]]:
    def edit(old: str, new: str) -> dict[str, str]:
        return {"old_text": old, "new_text": new}

    bom = b"\xef\xbb\xbf"
    many = "".join(f"line {i}\n" for i in range(40))
    specs: list[tuple[str, bytes, list[dict[str, str]], str, int]] = [
        ("single_edit", b"a\nb\nc\n", [edit("b\n", "B\n")], "/srv/app/a.txt", 12_000),
        (
            "sequential_edits_see_previous_result",
            b"one\ntwo\nthree\n",
            [edit("one", "uno"), edit("uno\ntwo", "1\n2"), edit("three\n", "")],
            "/srv/app/a.txt",
            12_000,
        ),
        (
            "bom_stripped_and_reemitted",
            bom + "标题\n正文\n".encode(),
            [edit("标题\n", "新标题\n")],
            "/srv/app/中文.txt",
            12_000,
        ),
        ("no_final_newline", b"a\nb", [edit("b", "c")], "rel/b.txt", 12_000),
        ("final_newline_added", b"a\nb", [edit("b", "b\n")], "rel/b.txt", 12_000),
        ("crlf_file", b"a\r\nb\r\n", [edit("b\r\n", "c\r\n")], "/srv/app/w.txt", 12_000),
        ("no_op_edit", b"a\n", [edit("a", "a")], "/srv/app/a.txt", 12_000),
        ("delete_everything", b"a\n", [edit("a\n", "")], "/srv/app/a.txt", 12_000),
        (
            "unicode_line_separator_is_not_a_line",
            "a\u2028b\nc\n".encode(),
            [edit("c", "d")],
            "/s",
            12_000,
        ),
        ("diff_truncated", many.encode(), [edit(many, many.upper())], "/srv/app/a.txt", 100),
        ("diff_exactly_at_limit", b"a\n", [edit("a", "b")], "/f", 34),
        ("diff_one_over_limit", b"a\n", [edit("a", "b")], "/f", 33),
        ("binary_nul", b"a\x00b", [edit("a", "b")], "/srv/app/a.bin", 12_000),
        ("non_utf8", b"\xff\xfeab", [edit("a", "b")], "/srv/app/a.bin", 12_000),
        ("missing_match", b"abc\n", [edit("zzz", "y")], "/srv/app/a.txt", 12_000),
        ("missing_match_second_edit", b"abc\n", [edit("a", "x"), edit("a", "y")], "/f", 12_000),
        ("eol_mismatch_crlf_file", b"a\r\nb\r\n", [edit("a\nb\n", "x\n")], "/f", 12_000),
        ("eol_mismatch_crlf_edit", b"a\nb\n", [edit("a\r\nb", "x")], "/f", 12_000),
        ("multiple_matches", b"x x x\n", [edit("x", "y")], "/f", 12_000),
        ("overlapping_matches", b"aaaa\n", [edit("aa", "b")], "/f", 12_000),
    ]
    cases = []
    for name, original, edits, path, limit in specs:
        case: dict[str, Any] = {
            "name": name,
            "path": path,
            "limit": limit,
            "original_b64": base64.b64encode(original).decode("ascii"),
            "edits": edits,
        }
        try:
            data, preview = gh.remote_files._apply_patch(
                bytearray(original), edits, PurePosixPath(path), limit
            )
        except gh.errors.GhosthandError as exc:
            case["error"] = error_value(exc)
        else:
            case["data_b64"] = base64.b64encode(data).decode("ascii")
            case.update(preview)
        cases.append(case)
    return cases


def build_unified_diff(gh: SimpleNamespace) -> Cases:
    return {
        "parse_unified_diff": _build_parse_unified(gh),
        "apply_patch": _build_apply_patch(gh),
    }


# --------------------------------------------------------------------------------------------------
# dotenv.json
# --------------------------------------------------------------------------------------------------


def _pairs(values: dict[str, str | None]) -> list[dict[str, Any]]:
    return [{"key": key, "value": value} for key, value in values.items()]


def _build_dotenv_values(gh: SimpleNamespace, tmp: Path) -> list[dict[str, Any]]:
    specs = [
        ("empty", ""),
        ("basic", "A=1\nB=two words\nC=\n"),
        ("export_prefix", "export A=1\n  export   B=2\nexportC=3\n"),
        ("single_quotes", "A='x y # z'\nB='it\\'s'\nC='raw \\n $HOME'\n"),
        ("double_quotes", 'A="x y # z"\nB="say \\"hi\\""\nC="line1\\nline2\\ttab"\n'),
        ("escapes_unquoted", "A=a\\nb\nB=C:\\path\\to\n"),
        ("escapes_double_quoted_backslash", 'A="C:\\\\keys\\\\id"\nB="\\\\n"\nC="\\x"\n'),
        ("inline_comments", "A=1 # note\nB=1#not-comment\nC='q' # note\nD= # only comment\n"),
        ("full_line_comments_and_blanks", "# head\n\nA=1\n   # indented\n#B=2\n"),
        ("multiline_quoted", "A=\"one\ntwo\"\nB='three\nfour'\nC=5\n"),
        ("valueless_keys", "A\nexport B\nC=1\n"),
        ("no_interpolation", 'HOME_COPY=$HOME\nB=${A}\nC="${A:-x}"\nPW=pa$$word\n'),
        ("whitespace_around_equals", "A = 1\nB\t=\t2 \n  C=3  \n"),
        ("duplicate_keys_last_wins", "A=1\nB=2\nA=3\n"),
        ("quoted_key", "'A B'=1\n"),
        ("crlf", "A=1\r\nB='x'\r\nC=\r\n"),
        ("no_final_newline", "A=1\nB=2"),
        ("unicode", "名称=值\nA=中文 值 # 注释\n"),
        ("invalid_line_skipped", "A=1\n=bad\nB='unterminated\nC=3\n"),
        ("text_after_closing_quote", "A='x'y\nB=2\n"),
        ("leading_bom_ignored", "\ufeffA=1\nB=2\n"),
        ("equals_in_value", 'A=b=c==\nJSON=\'["a","b"]\'\n'),
        ("dotted_and_dashed_keys", "a.b=1\nc-d=2\n"),
    ]
    cases = []
    path = tmp / "values.env"
    for name, content in specs:
        path.write_bytes(content.encode("utf-8"))
        values = gh.settings.dotenv_values(path, encoding="utf-8", interpolate=False)
        cases.append({"name": name, "content": content, "values": _pairs(values)})
    return cases


def _build_dotenv_format(gh: SimpleNamespace, tmp: Path) -> list[dict[str, Any]]:
    cases = []
    path = tmp / "format.env"
    for value in (
        "plain",
        "/srv/my project",
        "has#hash",
        "it's",
        'say "hi"',
        "C:\\Users\\dev\\key",
        "tab\there",
        "中文 路径",
        "$HOME/${X}",
        "a=b",
        "",
    ):
        formatted = gh.init._format_dotenv_value(value)
        path.write_bytes(f"K={formatted}\n".encode())
        parsed = gh.settings.dotenv_values(path, encoding="utf-8", interpolate=False)["K"]
        if parsed != value:
            sys.exit(f"error: dotenv round trip failed for {value!r}")
        cases.append({"value": value, "formatted": formatted})
    return cases


_SSH = "SSH_HOST=ssh.example\nSSH_USER=dev\nREMOTE_PROJECT_ROOT=/srv/app\n"
_WSL = "WSL_DISTRO=Ubuntu-22.04\nREMOTE_PROJECT_ROOT=/home/dev/app\n"


def _settings_specs() -> list[dict[str, Any]]:
    main, fallback = ".ghosthand.env", ".env"

    def ssh(extra: str) -> dict[str, str]:
        return {main: _SSH + extra}

    def wsl(extra: str) -> dict[str, str]:
        return {main: _WSL + extra}

    specs: list[dict[str, Any]] = [
        # Merge precedence and upward search.
        {"name": "minimal_ssh", "files": ssh("")},
        {"name": "dotenv_only", "files": {fallback: _SSH}},
        {
            "name": "main_file_wins_and_empty_overrides",
            "files": {
                main: "SSH_HOST=main.example\nSSH_USER=main\nSSH_PASSWORD=\nSSH_PORT=\n",
                fallback: "SSH_HOST=fallback.example\nSSH_USER=fb\nSSH_PASSWORD=synthetic\n"
                "REMOTE_PROJECT_ROOT=/fallback\nSSH_PORT=2222\n",
            },
        },
        {
            "name": "valueless_key_does_not_override",
            "files": {main: _SSH + "SSH_PORT\n", fallback: "SSH_PORT=2222\n"},
        },
        {
            "name": "empty_wsl_distro_switches_to_ssh",
            "files": {main: "WSL_DISTRO=\nSSH_HOST=ssh.example\nSSH_USER=dev\n", fallback: _WSL},
        },
        {
            "name": "process_env_ignored",
            "files": ssh(""),
            "process_environ": {"SSH_HOST": "process.example", "SSH_PORT": "2200"},
        },
        {
            "name": "process_env_wins_when_enabled",
            "files": ssh("SSH_PORT=2222\n"),
            "process_env": True,
            "process_environ": {"SSH_HOST": "process.example", "SSH_USER": ""},
        },
        {
            "name": "upward_search_uses_nearest_main_file",
            "files": {
                main: _SSH,
                fallback: "SSH_PORT=2222\n",
                "sub/.env": "SSH_PORT=9999\nSSH_HOST=ignored.example\n",
            },
            "cwd": "sub/deep",
        },
        {
            "name": "upward_search_stops_at_first_main_file",
            "files": {main: _SSH, "sub/.ghosthand.env": _WSL},
            "cwd": "sub/deep",
        },
        {
            "name": "explicit_env_file_ignores_project_files",
            "files": {main: _SSH, fallback: "SSH_PORT=2222\n", "targets/w.env": _WSL},
            "env_file": "targets/w.env",
        },
        {"name": "explicit_env_file_missing", "files": ssh(""), "env_file": "nope.env"},
        {
            "name": "explicit_env_file_is_directory",
            "files": {"dir/x.txt": ""},
            "env_file": "dir",
        },
        {
            "name": "explicit_env_file_missing_values",
            "files": {"t.env": "WSL_DISTRO=Ubuntu-22.04\n"},
            "env_file": "t.env",
        },
        # Typed fields.
        {
            "name": "all_ssh_fields",
            "files": ssh(
                "SSH_PORT=2222\nSSH_KEY_PATH=~/.ssh/key\nSSH_KEY_PASSPHRASE=synthetic\n"
                "SSH_PASSWORD='p#w $x'\nSSH_KNOWN_HOSTS=~/hosts\nSSH_KEEPALIVE_INTERVAL=0\n"
                "SSH_MAX_CONCURRENT_EXEC=9\nSSH_MAX_OUTPUT_CHARS=100\nSSH_TARGET_NAME= prod \n"
                'SSH_COMMAND_BLACKLIST=\'["rm -rf","a{2,4}"]\'\n'
                'SSH_READONLY_ROOTS=\'["/var/log","/etc/./app/"]\'\n'
                'SSH_WRITABLE_ROOTS=["/srv/data"]\nGHOSTHAND_MODE=OPS-TARGET\n'
                "SSH_MCP_COMPAT_FULL_CONTENT=no\n"
            ),
        },
        {"name": "wsl_with_user", "files": wsl("WSL_USER=alice\nSSH_PORT=2222\n")},
        {
            "name": "wsl_default_distro",
            "files": {main: "WSL_DISTRO=*\nREMOTE_PROJECT_ROOT=/home/dev/app\n"},
        },
        *(
            {"name": f"restrict_to_root_{raw}", "files": ssh(f"SSH_RESTRICT_TO_ROOT={raw}\n")}
            for raw in ("1", "TRUE", "yes", "on", "0", "false", "No", "off", "maybe")
        ),
        {
            "name": "explicit_mode_remote_workspace",
            "files": ssh("GHOSTHAND_MODE=remote-workspace\n"),
        },
        {"name": "root_is_normalized", "files": {main: _SSH.replace("/srv/app", "/srv//app/./")}},
        # Errors.
        {"name": "missing_everything", "files": {main: ""}},
        {"name": "missing_everything_with_process_env", "files": {main: ""}, "process_env": True},
        {"name": "missing_root_wsl", "files": {main: "WSL_DISTRO=Ubuntu-22.04\n"}},
        {"name": "wsl_user_without_distro", "files": ssh("WSL_USER=alice\n")},
        {"name": "wsl_and_ssh_host", "files": wsl("SSH_HOST=ssh.example\n")},
        {"name": "wsl_and_ssh_user_hint", "files": wsl("SSH_HOST_ALIAS=x\nSSH_USER=dev\n")},
        {"name": "host_and_alias", "files": ssh("SSH_HOST_ALIAS=x\n")},
        *(
            {
                "name": f"invalid_distro_{index}",
                "files": {main: f"WSL_DISTRO='{raw}'\nREMOTE_PROJECT_ROOT=/x\n"},
            }
            for index, raw in enumerate(("-d", "a b", "a/b", "a*"))
        ),
        {"name": "invalid_wsl_user", "files": wsl("WSL_USER=1bad\n")},
        {
            "name": "wsl_windows_root",
            "files": {main: "WSL_DISTRO=*\nREMOTE_PROJECT_ROOT='C:\\work'\n"},
        },
        {"name": "relative_root", "files": {main: _SSH.replace("/srv/app", "srv/app")}},
        {"name": "invalid_port_text", "files": ssh("SSH_PORT=abc\n")},
        {"name": "invalid_port_range", "files": ssh("SSH_PORT=70000\n")},
        {"name": "invalid_keepalive", "files": ssh("SSH_KEEPALIVE_INTERVAL=-1\n")},
        {"name": "invalid_concurrency", "files": ssh("SSH_MAX_CONCURRENT_EXEC=0\n")},
        {"name": "invalid_output_limit", "files": ssh("SSH_MAX_OUTPUT_CHARS=99\n")},
        *(
            {
                "name": f"invalid_blacklist_{index}",
                "files": ssh(f"SSH_COMMAND_BLACKLIST='{raw}'\n"),
            }
            for index, raw in enumerate(('"text"', "[1]", '[" "]', '["("]', "{", "[["))
        ),
        *(
            {"name": f"invalid_roots_{index}", "files": ssh(f"SSH_WRITABLE_ROOTS='{raw}'\n")}
            for index, raw in enumerate(
                ('["rel"]', '["/a/../b"]', '"/a"', "[1]", '["/a\\\\\\\\b"]')
            )
        ),
        {
            "name": "restrict_false_conflicts_with_roots",
            "files": ssh("SSH_RESTRICT_TO_ROOT=0\nSSH_READONLY_ROOTS='[\"/a\"]'\n"),
        },
        {"name": "invalid_mode", "files": ssh("GHOSTHAND_MODE=other\n")},
    ]
    return specs


def _build_settings(gh: SimpleNamespace, tmp: Path) -> list[dict[str, Any]]:
    home = tmp / "home"
    home.mkdir()

    def normalize(text: str, project: Path) -> str:
        # Placeholders keep host paths out of the golden data and make it platform-neutral.
        for path, token in ((project, "<PROJECT>"), (home, "<HOME>")):
            text = re.sub(
                re.escape(str(path)) + r"[^\s'\"]*",
                lambda match, p=str(path), t=token: t + match[0][len(p) :].replace("\\", "/"),
                text,
            )
        return text

    cases = []
    for index, spec in enumerate(_settings_specs()):
        project = tmp / f"project-{index}"
        for rel, content in spec["files"].items():
            target = project / rel
            target.parent.mkdir(parents=True, exist_ok=True)
            target.write_bytes(content.encode("utf-8"))
        cwd = project / spec.get("cwd", ".")
        cwd.mkdir(parents=True, exist_ok=True)
        env_file = spec.get("env_file")
        case: dict[str, Any] = {
            "name": spec["name"],
            "files": spec["files"],
            "cwd": spec.get("cwd", "."),
            "env_file": env_file,
            "process_env": spec.get("process_env", False),
            "process_environ": spec.get("process_environ", {}),
        }
        environ = {"HOME": str(home), "USERPROFILE": str(home), **case["process_environ"]}
        with mock.patch.dict(os.environ, environ, clear=True):
            try:
                settings = gh.settings.Settings.from_env(
                    cwd,
                    process_env=case["process_env"],
                    env_file=project / env_file if env_file is not None else None,
                )
            except gh.errors.GhosthandError as exc:
                error = error_value(exc)
                error["message"] = normalize(error["message"], project)
                case["error"] = error
            else:

                def path_text(value: Any, base: Path = project) -> str | None:
                    return None if value is None else normalize(str(value), base)

                case["settings"] = {
                    "target": settings.target,
                    "host": settings.host,
                    "user": settings.user,
                    "port": settings.port,
                    "root": str(settings.root),
                    "known_hosts": path_text(settings.known_hosts),
                    "key": path_text(settings.key),
                    "key_passphrase": settings.key_passphrase,
                    "password": settings.password,
                    "keepalive_interval": settings.keepalive_interval,
                    "max_concurrent_exec": settings.max_concurrent_exec,
                    "output_limit": settings.output_limit,
                    "target_name": settings.target_name,
                    "compat_full_content": settings.compat_full_content,
                    "command_blacklist": [rule.pattern for rule in settings.command_blacklist],
                    "readonly_roots": [str(root) for root in settings.readonly_roots],
                    "writable_roots": [str(root) for root in settings.writable_roots],
                    "restrict_to_root": settings.restrict_to_root,
                    "effective_restrict_to_root": settings.effective_restrict_to_root,
                    "wsl_distro": settings.wsl_distro,
                    "wsl_user": settings.wsl_user,
                    "mode": settings.mode,
                    "mode_explicit": settings.mode_explicit,
                    "project_dir": path_text(settings.project_dir),
                    "env_file": path_text(settings.env_file),
                }
        if spec["name"].startswith("invalid_") and "error" not in case:
            sys.exit(f"error: settings case {spec['name']} was unexpectedly accepted")
        cases.append(case)
    return cases


def _build_env_templates(gh: SimpleNamespace) -> list[dict[str, Any]]:
    render = gh.init._render_env_template
    inline = "# head\nA=1\n# B=2\n#C=3\nA=again\n  D=4\nplain text\n"
    cases = [
        {
            "name": name,
            "template": template,
            "updates": updates,
            "comment_out": sorted(comment_out),
            "expected": render(template, updates=updates, comment_out=comment_out),
        }
        for name, template, updates, comment_out in (
            ("update_first_match_only", inline, {"A": "new value"}, set()),
            ("uncomment_on_update", inline, {"B": "x", "C": "y"}, set()),
            ("comment_out", inline, {}, {"A", "B", "D"}),
            ("append_missing_key", inline, {"NEW": "it's # quoted"}, {"A"}),
            ("crlf_template", inline.replace("\n", "\r\n"), {"A": "1"}, set()),
            ("empty_template", "", {"A": "1"}, set()),
        )
    ]
    for mode, updates, comment_out in (
        ("ssh", {}, set()),
        (
            "ssh",
            {"SSH_HOST": "ssh.example", "SSH_USER": "dev", "REMOTE_PROJECT_ROOT": "/srv/my app"},
            set(),
        ),
        ("ssh", {"SSH_HOST_ALIAS": "prod"}, {"SSH_HOST", "SSH_USER"}),
        ("wsl", {}, set()),
        ("wsl", {"WSL_DISTRO": "*", "WSL_USER": "alice", "GHOSTHAND_MODE": "ops-target"}, set()),
    ):
        name = f"templates/{mode}/.ghosthand.env.example"
        template = gh.init.read_template(mode, ".ghosthand.env.example")
        cases.append(
            {
                "name": f"managed_{mode}_{len(cases)}",
                "template_file": name,
                "updates": updates,
                "comment_out": sorted(comment_out),
                "expected": render(template, updates=updates, comment_out=comment_out),
            }
        )
    return cases


def build_dotenv(gh: SimpleNamespace, tmp: Path) -> Cases:
    # from_env() searches upward for .ghosthand.env; never let it pick up a real one above temp.
    for directory in (tmp, *tmp.parents):
        if (directory / ".ghosthand.env").exists():
            sys.exit(f"error: {directory} contains .ghosthand.env; set TMPDIR/TEMP elsewhere")
    return {
        "dotenv_values": _build_dotenv_values(gh, tmp),
        "format_dotenv_value": _build_dotenv_format(gh, tmp),
        "settings_from_env": _build_settings(gh, tmp),
        "render_env_template": _build_env_templates(gh),
    }


# --------------------------------------------------------------------------------------------------
# remote_commands.json
# --------------------------------------------------------------------------------------------------


def _build_exec_commands(gh: SimpleNamespace) -> list[dict[str, Any]]:
    specs: list[dict[str, Any]] = [
        {"name": "basic", "command": "echo hi"},
        {"name": "quotes_and_cjk", "command": "printf '%s' \"it's 中文\"", "cwd": "/srv/it's 目录"},
        {"name": "multiline", "command": 'set -e\necho "$HOME"\n'},
        {"name": "merge_stderr", "command": "make", "merge_stderr": True},
        {"name": "stdin", "command": "python3 -", "stdin": "print(1)\n"},
        {"name": "stdin_merge_stderr", "command": "cat", "stdin": "", "merge_stderr": True},
        {"name": "search", "command": "rg -- x .", "search": True},
        {"name": "wsl_clean_path", "command": "echo hi", "clean_path": CLEAN_PATH},
        {"name": "wsl_clean_path_quoted", "command": "ls", "clean_path": "/opt/my tools:/bin"},
    ]
    cases = []
    for spec in specs:
        options = {
            key: value for key, value in spec.items() if key not in ("name", "command", "cwd")
        }
        cwd = spec.get("cwd", "/srv/app")
        launch = capture_run_command(gh, spec["command"], cwd, **options)
        prelude = shlex.split(launch)[2]
        cases.append(
            {
                "name": spec["name"],
                "command": spec["command"],
                "cwd": cwd,
                "search": spec.get("search", False),
                "merge_stderr": spec.get("merge_stderr", False),
                "ready_marker": f"GH-STDIN-{FIXED_HEX}" if "stdin" in spec else None,
                "clean_path": spec.get("clean_path"),
                "launch": launch,
                "prelude": prelude,
                # The baseline guarantees `gh_run <wrapper> sh "$1"` stays at the prelude's tail.
                "wrapper": shlex.split(prelude)[-3],
            }
        )
    return cases


def _build_search_commands(gh: SimpleNamespace) -> list[dict[str, Any]]:
    regular, directory = (
        gh.remote_exec.FILEXFER_TYPE_REGULAR,
        gh.remote_exec.FILEXFER_TYPE_DIRECTORY,
    )
    root = "/srv/app"
    frame_sep = f"__GHSEP_{FIXED_HEX[:12]}__"
    specs: list[dict[str, Any]] = [
        {"name": "root_dir", "resolved": root},
        {"name": "sub_dir", "resolved": f"{root}/src/a b"},
        {"name": "single_file", "resolved": f"{root}/src/app.py", "is_file": True},
        {"name": "single_file_in_root", "resolved": f"{root}/app.py", "is_file": True},
        {"name": "absolute_dir", "resolved": "/var/log", "is_absolute": True},
        {
            "name": "absolute_file",
            "resolved": "/var/log/sys log",
            "is_absolute": True,
            "is_file": True,
        },
        {"name": "hidden", "resolved": root, "include_hidden": True},
        {"name": "hidden_sub_dir_implies_hidden", "resolved": f"{root}/.github"},
        {"name": "dot_git_dir", "resolved": f"{root}/.git/hooks"},
        {"name": "regex_ignore_case", "resolved": root, "regex": True, "ignore_case": True},
        {"name": "literal_ignore_case", "resolved": root, "ignore_case": True},
        {
            "name": "literal_ignore_case_file",
            "resolved": f"{root}/a.txt",
            "is_file": True,
            "ignore_case": True,
        },
        {"name": "special_pattern", "resolved": root, "pattern": '-it\'s "$x" 中文'},
        {"name": "globs", "resolved": root, "globs": ["*.{py,ts}", "!vendor/", "/top.txt"]},
        {"name": "globs_sub_dir", "resolved": f"{root}/src", "globs": ["src/*.py", "!*_test.py"]},
        {"name": "globs_exclude_scope", "resolved": f"{root}/vendor", "globs": ["!vendor/"]},
        {
            "name": "globs_file",
            "resolved": f"{root}/src/app.py",
            "is_file": True,
            "globs": ["*.py"],
        },
        {"name": "wsl_clean_path", "resolved": root, "clean_path": CLEAN_PATH},
    ]
    cases = []
    for spec in specs:
        case: dict[str, Any] = {
            "name": spec["name"],
            "root": root,
            "resolved": spec["resolved"],
            "is_absolute": spec.get("is_absolute", False),
            "is_file": spec.get("is_file", False),
            "pattern": spec.get("pattern", "needle"),
            "include_hidden": spec.get("include_hidden", False),
            "regex": spec.get("regex", False),
            "ignore_case": spec.get("ignore_case", False),
            "globs": spec.get("globs", []),
            "clean_path": spec.get("clean_path"),
            "frame_sep": frame_sep,
        }
        command, search_cwd = gh.remote_exec._build_search_command(
            _FakeConnection(case["clean_path"]),
            PurePosixPath(root),
            PurePosixPath(case["resolved"]),
            is_absolute=case["is_absolute"],
            kind=regular if case["is_file"] else directory,
            needle=shlex.quote(case["pattern"]),
            include_hidden=case["include_hidden"],
            regex=case["regex"],
            ignore_case=case["ignore_case"],
            active_globs=case["globs"],
            frame_sep=frame_sep,
        )
        case["command"] = command
        case["search_cwd"] = str(search_cwd)
        cases.append(case)
    return cases


def _build_file_commands(gh: SimpleNamespace) -> list[dict[str, Any]]:
    cases = []
    for path, clean_path, sha256, uid, gid in (
        ("/srv/app/a.txt", None, True, None, None),
        ("/srv/app/it's 中文.txt", CLEAN_PATH, True, None, None),
        ("/srv/app/a.txt", None, True, 1000, 1000),
        ("/srv/app/it's 中文.txt", CLEAN_PATH, True, 0, None),
        ("/srv/app/a.txt", None, False, 1000, 1001),
        ("/srv/app/a.txt", CLEAN_PATH, False, None, 33),
    ):
        connection = _FakeConnection(clean_path)
        _drive(
            gh.remote_files._remote_stat_probe(
                connection,
                None,
                path,
                attrs=SimpleNamespace(),
                include_sha256=sha256,
                uid=uid,
                gid=gid,
            )
        )
        cases.append(
            {
                "path": path,
                "clean_path": clean_path,
                "include_sha256": sha256,
                "uid": uid,
                "gid": gid,
                "command": connection.commands[0],
            }
        )
    return cases


def _build_job_commands(gh: SimpleNamespace) -> list[dict[str, Any]]:
    connection = _FakeConnection()
    request = {"action": "status", "job_id": FIXED_HEX, "root": "/srv/中文"}
    _drive(gh.remote_jobs._run_helper(connection, request))
    payload = connection.inputs[0] or ""
    source = gh.remote_jobs._linux_job_source()
    header, body = payload.split("\n", 1)
    assert body.startswith(source)
    return [
        {
            "command": gh.remote_jobs._JOB_BOOTSTRAP_CMD,
            "request": request,
            # stdin is "<character count>\n" + linux_job.py source + JSON request.
            "stdin_header": header + "\n",
            "stdin_request": body[len(source) :],
        }
    ]


def _build_sync_commands(gh: SimpleNamespace) -> Cases:
    manifest, chown, bundle = [], [], []
    for target, clean_path in (("/srv/app/dist", None), ("/srv/it's 中文", CLEAN_PATH)):
        connection = _FakeConnection(clean_path)
        files = {"a.txt": SimpleNamespace(size=3), "子/b.bin": SimpleNamespace(size=0)}
        _drive(gh.remote_sync._probe_remote_manifest(connection, None, target, files))
        manifest.append(
            {
                "target_dir": target,
                "clean_path": clean_path,
                "files": {name: entry.size for name, entry in files.items()},
                "command": connection.commands[0],
                "stdin": connection.inputs[0],
            }
        )
    for owner, clean_path in (("www-data:www-data", None), (":33", CLEAN_PATH)):
        connection = _FakeConnection(clean_path)
        paths = ["/srv/app/a.txt", "/srv/app/中 文"]
        _drive(gh.remote_sync._run_remote_chown(connection, owner, paths))
        chown.append(
            {
                "owner": owner,
                "clean_path": clean_path,
                "paths": paths,
                "command": connection.commands[0],
                "stdin": connection.inputs[0],
            }
        )
    for target, clean_path, owner, mode in (
        ("/srv/app/dist", None, None, None),
        ("/srv/it's 中文", None, "www-data:", 0o640),
        ("/srv/app/dist", CLEAN_PATH, None, 0),
    ):
        connection = _FakeConnection(clean_path)
        with mock.patch.object(gh.sync_stream, "_linux_sync_b64", lambda: LINUX_SYNC_PAYLOAD):
            _drive(
                gh.sync_stream.stream_upload_bundle(
                    connection,
                    target,
                    True,
                    [],
                    [],
                    [],
                    {},
                    chown=owner,
                    mode=mode,
                    total_transfer_bytes=0,
                    started=0.0,
                )
            )
        bundle.append(
            {
                "target_dir": target,
                "clean_path": clean_path,
                "chown": owner,
                "mode": mode,
                "payload": LINUX_SYNC_PAYLOAD,
                "command": connection.commands[0],
            }
        )
    return {"sync_manifest": manifest, "sync_chown": chown, "sync_bundle": bundle}


def _build_wsl_commands(gh: SimpleNamespace) -> Cases:
    wsl = gh.wsl_backend
    args_cases = [
        {
            "distro": distro,
            "user": user,
            "command": command,
            "args": wsl._wsl_args("wsl.exe", distro, user, *command),
        }
        for distro, user, command in (
            ("Ubuntu-22.04", None, ["/bin/true"]),
            ("Ubuntu-22.04", "alice", ["/bin/sh", "-c", "echo hi"]),
            ("*", None, ["/bin/true"]),
            ("*", "root", ["/bin/true"]),
        )
    ]
    env_cases = []
    for environ in (
        {"PATH": "x"},
        {"PATH": "x", "WSLENV": "SECRET/u", "WSL_UTF8": "0"},
        {"WslEnv": "A/p", "KEEP": "1"},
    ):
        with mock.patch.object(wsl.os, "environ", environ):
            env_cases.append({"environ": environ, "expected": wsl._wsl_env()})

    launches = []
    for distro, user in (("Ubuntu-22.04", None), ("*", "alice")):
        connection = _wsl_connection(gh, distro, user)
        settings = gh.settings.Settings(
            "", user or "", PurePosixPath("/home/dev/app"), "", wsl_distro=distro, wsl_user=user
        )
        for kind, command, coro in (
            ("create_process", "echo 'hi'", lambda: connection.create_process("echo 'hi'")),
            ("run", "command -v rg", lambda: connection.run("command -v rg")),
            ("open_session", None, lambda: wsl.open_wsl_session(settings)),
        ):
            launches.append(
                {
                    "kind": kind,
                    "distro": distro,
                    "user": user,
                    "command": command,
                    "clean_path": CLEAN_PATH if kind == "run" else None,
                    "sentinel": f"GH-WSL-START-{FIXED_HEX}" if kind == "create_process" else None,
                    "args": capture_wsl(gh, coro, FIXED_HEX),
                }
            )
    return {"wsl_args": args_cases, "wsl_env": env_cases, "wsl_launch": launches}


def _build_cli_commands(gh: SimpleNamespace, tmp: Path) -> list[dict[str, Any]]:
    """Run the real CLI parser and record the shell command `exec`/`job start` would send."""
    bom = b"\xef\xbb\xbf"
    script = "set -e\r\necho 中文\r\n"
    b64 = base64.b64encode(script.encode()).decode("ascii")
    b64_bom = base64.b64encode(bom + script.encode()).decode("ascii")
    source = tmp / "script.sh"
    source.write_bytes(bom + script.encode())
    specs: list[tuple[str, list[str], bytes]] = [
        ("single_word_is_shell_text", ["exec", "--", "echo hi | wc -c"], b""),
        ("multi_word_is_quoted", ["exec", "--", "echo", "a b", "it's", "$HOME"], b""),
        ("multi_word_without_separator", ["exec", "ls", "-la"], b""),
        ("argv_single_word", ["exec", "--argv", "--", "my tool"], b""),
        ("argv_multi_word", ["exec", "--argv", "--", "printf", "%s\n", "", "中文"], b""),
        ("shell_joins_with_spaces", ["exec", "--shell", "--", "echo", "$HOME", "&&", "ls"], b""),
        ("argument_crlf_not_normalized", ["exec", "--", "echo a\r\necho b"], b""),
        ("stdin_crlf_normalized", ["exec", "--stdin"], script.encode()),
        ("stdin_bom_stripped", ["exec", "--stdin"], bom + script.encode()),
        ("stdin_b64", ["exec", "--stdin-b64"], b64.encode() + b"\r\n"),
        ("stdin_b64_with_bom", ["exec", "--stdin-b64"], bom + b64_bom.encode()),
        ("command_b64", ["exec", "--command-b64", b64], b""),
        ("from_file", ["exec", "--from-file", str(source)], b""),
        ("lone_cr_kept", ["exec", "--stdin"], b"a\rb\r\nc"),
        ("job_start", ["job", "start", "--", "sleep", "10"], b""),
        ("error_no_command", ["exec"], b""),
        ("error_only_separator", ["exec", "--"], b""),
        ("error_two_sources", ["exec", "--command-b64", b64, "--", "ls"], b""),
        ("error_stdin_with_words", ["exec", "--stdin", "--", "cat"], b""),
        ("error_stdin_not_utf8", ["exec", "--stdin"], b"\xff"),
        ("error_bad_base64", ["exec", "--command-b64", "***"], b""),
    ]
    cases = []
    for name, argv, stdin in specs:
        case: dict[str, Any] = {
            "name": name,
            "argv": ["<SCRIPT_FILE>" if arg == str(source) else arg for arg in argv],
            "stdin_b64": base64.b64encode(stdin).decode("ascii"),
        }
        if str(source) in argv:
            case["script_file_b64"] = base64.b64encode(source.read_bytes()).decode("ascii")
        fake_stdin = SimpleNamespace(buffer=io.BytesIO(stdin), isatty=lambda: False)
        with mock.patch.object(sys, "stdin", fake_stdin):
            args = gh.cli.build_parser().parse_args(argv)
            try:
                case["command"] = gh.cli._command_text(args)
            except gh.ipc.ClientError as exc:
                case["error"] = error_value(exc)
        if name.startswith("error_") != ("error" in case):
            sys.exit(f"error: unexpected CLI command outcome for {name}")
        cases.append(case)
    return cases


def build_remote_commands(gh: SimpleNamespace, tmp: Path) -> Cases:
    sudo_cases = []
    for require_password in (True, False):
        for cwd, argv in (
            ("/srv/app", ["/usr/bin/systemctl", "restart", "app"]),
            ("/srv/it's 中文", ["/bin/echo", "", "a b", "$HOME", "x\ny"]),
        ):
            sudo_cases.append(
                {
                    "require_password": require_password,
                    "cwd": cwd,
                    "argv": argv,
                    "auth_marker": "GH-AUTH-" + "a" * 32,
                    "ready_marker": "GH-READY-" + "b" * 32,
                    "release_token": "c" * 32,
                    "command": capture_sudo(gh, cwd, argv, require_password=require_password),
                }
            )
    return {
        "exec": _build_exec_commands(gh),
        "cancel_group": [
            {
                "group": group,
                "clean_path": clean_path,
                "command": capture_cancel_group(gh, group, clean_path),
            }
            for group, clean_path in ((4321, None), (4321, CLEAN_PATH), (77, "/opt/my tools:/bin"))
        ],
        "search": _build_search_commands(gh),
        "stat_probe": _build_file_commands(gh),
        "info": [
            {
                "root": root,
                "clean_path": clean_path,
                "command": capture_info(gh, root, clean_path),
            }
            for root, clean_path in (("/srv/app", None), ("/srv/it's 中文", CLEAN_PATH))
        ],
        "job": _build_job_commands(gh),
        **_build_sync_commands(gh),
        "sudo": sudo_cases,
        **_build_wsl_commands(gh),
        "cli_command_text": _build_cli_commands(gh, tmp),
    }


# --------------------------------------------------------------------------------------------------


def main() -> None:
    parser = argparse.ArgumentParser(description=(__doc__ or "").splitlines()[0])
    parser.add_argument("--python-repo", type=Path, default=REPO_ROOT.parent / "ghosthand")
    parser.add_argument("--out-dir", type=Path, default=REPO_ROOT / "testdata" / "golden")
    parser.add_argument(
        "--expected-commit",
        default="573afd5",
        help="baseline commit HEAD must match; also recorded as source_commit",
    )
    options = parser.parse_args()
    repo = options.python_repo.resolve()
    out_dir = options.out_dir.resolve()
    if out_dir == repo or repo in out_dir.parents:
        sys.exit("error: --out-dir must be outside the read-only Python repository")
    verify_baseline(repo, options.expected_commit)
    logging.disable(logging.CRITICAL)

    with tempfile.TemporaryDirectory(prefix="ghosthand-golden-") as raw_tmp:
        tmp = Path(raw_tmp).resolve()
        os.environ["GHOSTHAND_STATE_DIR"] = str(tmp / "state")
        gh = import_baseline(repo)
        files: dict[str, Cases] = {
            "scripts.json": build_scripts(gh, repo, options.expected_commit),
            "redaction.json": build_redaction(gh),
            "pagination.json": build_pagination(gh),
            "glob.json": build_glob(gh),
            "unified_diff.json": build_unified_diff(gh),
            "dotenv.json": build_dotenv(gh, tmp),
            "remote_commands.json": build_remote_commands(gh, tmp),
        }
        encoded = {
            name: dump_json(
                {"source_commit": options.expected_commit, "generator": GENERATOR, "cases": cases}
            )
            for name, cases in files.items()
        }
        # JSON escapes backslashes, so a raw Windows path alone would never match.
        leaks = {str(tmp), json.dumps(str(tmp))[1:-1], tmp.as_posix(), tmp.name}
        for name, data in encoded.items():
            if any(leak.encode() in data for leak in leaks):
                sys.exit(f"error: {name} leaks a temporary path")

    out_dir.mkdir(parents=True, exist_ok=True)
    for name, data in encoded.items():
        (out_dir / name).write_bytes(data)
        count = sum(len(group) for group in files[name].values())
        print(f"{name}: {count} cases, {len(data)} bytes")


if __name__ == "__main__":
    main()
