"""Thin stdlib-only `ghosthand` CLI: forwards project commands to the local daemon and formats results.

Only the standard library and `ghosthand.ipc` are imported on the client hot path;
other modules (`daemon`, `init`, `install`, `skill`, `update`) are imported lazily by their own subcommands.
"""

from __future__ import annotations

import argparse
import base64
import binascii
import io
import json
import os
import re
import shlex
import sys
import time
from collections.abc import Callable, Sequence
from pathlib import Path
from typing import Any, Literal, TextIO

from .ipc import ClientError, daemon_running, output_cache_dir, request

_DEFAULT_REQUEST = request
_MAX_OUTPUT_OVERRIDE_CHARS = 200_000
_SAFE_CLI_ARG_RE = re.compile(r"^[A-Za-z0-9._/:\\+=@-]+$")
_B64_WS = str.maketrans("", "", " \t\r\n")
_TARGET_ERROR_CODES = frozenset(
    {"CONNECTION_FAILED", "AUTH_FAILED", "HOST_KEY_FAILED", "TIMEOUT"}
)
_EXEC_VALUE_OPTIONS = frozenset(
    {
        "-C",
        "--project-dir",
        "--env-file",
        "--timeout",
        "--max-output-chars",
        "--input",
        "--input-file",
        "--command-b64",
        "--from-file",
        "--cwd",
    }
)
_EXEC_KNOWN_OPTIONS = _EXEC_VALUE_OPTIONS | frozenset(
    {
        "-h",
        "--help",
        "--json",
        "--merge-stderr",
        "--input-stdin",
        "--input-stdin-b64",
        "--stdin",
        "--stdin-b64",
        "--argv",
        "--shell",
    }
)
_VALUE_OPTIONS_BY_CMD: dict[str, tuple[frozenset[str], frozenset[str]]] = {
    "exec": (
        frozenset({"--input"}),
        _EXEC_KNOWN_OPTIONS,
    ),
    "search": (
        frozenset({"-g", "--glob", "-e", "--pattern"}),
        frozenset(
            {
                "-h",
                "--help",
                "-C",
                "--project-dir",
                "--env-file",
                "--json",
                "--max-results",
                "--include-hidden",
                "-E",
                "--regex",
                "-i",
                "--ignore-case",
                "-g",
                "--glob",
                "-e",
                "--pattern",
            }
        ),
    ),
    "write": (
        frozenset({"--content"}),
        frozenset(
            {
                "-h",
                "--help",
                "-C",
                "--project-dir",
                "--env-file",
                "--json",
                "--stdin",
                "--stdin-b64",
                "--from-file",
                "--content",
                "--sha256",
                "--create-only",
            }
        ),
    ),
    "patch": (
        frozenset({"--old", "--new"}),
        frozenset(
            {
                "-h",
                "--help",
                "-C",
                "--project-dir",
                "--env-file",
                "--json",
                "--sha256",
                "--stdin",
                "--stdin-b64",
                "--edits-file",
                "--old",
                "--old-b64",
                "--new",
                "--new-b64",
                "--delete",
                "--unified",
            }
        ),
    ),
}
_UNIFIED_STD_HUNK_RE = re.compile(
    r"^@@ -(\d+)(?:,(\d+))? \+(\d+)(?:,(\d+))? @@(?:.*)?$"
)
_UNIFIED_BARE_HUNK_RE = re.compile(r"^@@(?:\s+(?![-+]\d).*@@.*|\s*)$")
_UNIFIED_NO_NEWLINE_MARKER = r"\ No newline at end of file"
_UNIFIED_PREAMBLE_PREFIXES = (
    "diff --git ",
    "index ",
    "old mode ",
    "new mode ",
    "--- ",
    "+++ ",
)
_SEARCH_VALUE_OPTIONS = frozenset(
    {
        "-C",
        "--project-dir",
        "--env-file",
        "-e",
        "--pattern",
        "-g",
        "--glob",
        "--max-results",
    }
)
_SEARCH_FLAG_OPTIONS = frozenset(
    {"-h", "--help", "--json", "--include-hidden", "-E", "--regex", "-i", "--ignore-case"}
)


_ANSI_ESCAPE_RE = re.compile(
    r"\x1b(?:\[[0-?]*[ -/]*[@-~]|\][^\x07\x1b]*(?:\x07|\x1b\\))"
)
_CONTROL_CHAR_RE = re.compile(r"[\x00-\x1f\x7f-\x9f]")


def _escape_control(match: re.Match[str]) -> str:
    ch = match.group(0)
    if ch == "\n":
        return "\\n"
    if ch == "\r":
        return "\\r"
    if ch == "\t":
        return "\\t"
    return f"\\x{ord(ch):02x}"


def _sanitize_display(text: str) -> str:
    return _CONTROL_CHAR_RE.sub(_escape_control, _ANSI_ESCAPE_RE.sub("", text))


def _quote_cli_arg(value: str) -> str | None:
    if (
        not value
        or _CONTROL_CHAR_RE.search(value) is not None
        or _ANSI_ESCAPE_RE.search(value) is not None
    ):
        return None
    if (
        not value.startswith("@")
        and _SAFE_CLI_ARG_RE.fullmatch(value) is not None
    ):
        return value
    if os.name == "nt":
        # Windows PowerShell 5.1 cannot reliably pass embedded '"' or whitespace+trailing '\' to native EXEs.
        if '"' in value or (value.endswith("\\") and any(ch.isspace() for ch in value)):
            return None
        return "'" + value.replace("'", "''") + "'"
    if "'" not in value:
        return f"'{value}'"
    return shlex.quote(value)


def _cli_project_flag(args: argparse.Namespace) -> str:
    return "--env-file" if hasattr(args, "env_file") else "-C"


def _cli_project_prefix(args: argparse.Namespace) -> str | None:
    if hasattr(args, "env_file"):
        raw = str(args.env_file)
        quoted = _quote_cli_arg(raw)
        if quoted is None:
            return None
        if raw.startswith("-"):
            return f" --env-file={quoted}"
        return f" --env-file {quoted}"
    if hasattr(args, "project_dir"):
        raw = str(args.project_dir)
        quoted = _quote_cli_arg(raw)
        if quoted is None:
            return None
        if raw.startswith("-"):
            return f" --project-dir={quoted}"
        return f" -C {quoted}"
    return ""


def _can_raise_max_chars(
    max_chars: int | None,
    clamped_from: int | None,
    hard_cap: int | None = None,
) -> bool:
    if clamped_from is not None:
        return False
    if max_chars is None:
        return True
    effective_cap = (
        hard_cap
        if isinstance(hard_cap, int)
        and not isinstance(hard_cap, bool)
        and hard_cap > _MAX_OUTPUT_OVERRIDE_CHARS
        else _MAX_OUTPUT_OVERRIDE_CHARS
    )
    return max_chars < effective_cap


class _ArgumentParser(argparse.ArgumentParser):
    """Work around CPython argparse stripping literal `--` from single-value options (e.g. --input=--)."""

    def _get_values(
        self, action: argparse.Action, arg_strings: list[str]
    ) -> Any:
        if (
            action.option_strings
            and action.nargs in (None, argparse.OPTIONAL)
            and arg_strings == ["--"]
        ):
            value = self._get_value(action, "--")
            self._check_value(action, value)
            return value
        return super()._get_values(action, arg_strings)


def _project_dir(args: argparse.Namespace) -> Path:
    if hasattr(args, "project_dir"):
        raw = str(args.project_dir)
        if "\0" in raw:
            raise ClientError(
                "INVALID_ARGUMENT", "-C/--project-dir must not contain NUL bytes"
            )
        if not raw or not raw.strip():
            raise ClientError("INVALID_ARGUMENT", "-C/--project-dir must not be empty")
        try:
            resolved = Path(raw).resolve()
            exists = resolved.exists()
            is_dir = resolved.is_dir() if exists else False
        except (OSError, ValueError, RuntimeError) as exc:
            raise ClientError(
                "INVALID_ARGUMENT", f"Invalid -C/--project-dir path: {raw}"
            ) from exc
        if not exists:
            raise ClientError(
                "INVALID_ARGUMENT", f"Project directory does not exist: {resolved}"
            )
        if not is_dir:
            raise ClientError(
                "INVALID_ARGUMENT",
                f"Project directory is not a directory: {resolved} "
                "(use --env-file for an env file path)",
            )
        return resolved
    return Path.cwd().resolve()


def _env_file(args: argparse.Namespace) -> Path | None:
    raw = getattr(args, "env_file", None)
    if raw is None:
        return None
    text = str(raw)
    if "\0" in text:
        raise ClientError(
            "INVALID_ARGUMENT", "--env-file path must not contain NUL bytes"
        )
    if not text or not text.strip():
        raise ClientError("INVALID_ARGUMENT", "--env-file path must not be empty")
    try:
        return Path(text).resolve()
    except (OSError, ValueError, RuntimeError) as exc:
        raise ClientError(
            "INVALID_ARGUMENT", f"Invalid --env-file path: {text}"
        ) from exc


def _call(
    args: argparse.Namespace,
    action: str,
    *,
    on_event: Callable[[dict[str, Any]], None] | None = None,
    **params: Any,
) -> Any:
    # Omit unset options so the daemon applies the same defaults as the MCP tools.
    filtered = {name: value for name, value in params.items() if value is not None}
    env_file = _env_file(args)
    target_kwargs: dict[str, Any] = (
        {"env_file": env_file}
        if env_file is not None
        else {"project_dir": _project_dir(args)}
    )
    if on_event is not None:
        return request(action, filtered, on_event=on_event, **target_kwargs)
    return request(action, filtered, **target_kwargs)


def _wants_json(args: argparse.Namespace) -> bool:
    return bool(getattr(args, "json", False))


def _json_console_safe(text: str, encoding: str) -> str:
    try:
        text.encode(encoding)
        return text
    except UnicodeEncodeError:
        pass
    out: list[str] = []
    for ch in text:
        try:
            ch.encode(encoding)
        except UnicodeEncodeError:
            out.append(json.dumps(ch, ensure_ascii=True)[1:-1])
        else:
            out.append(ch)
    return "".join(out)


def _print_json(value: Any, *, stream: TextIO | None = None) -> None:
    out = stream or sys.stdout
    text = json.dumps(value, ensure_ascii=False, indent=2)
    encoding = getattr(out, "encoding", None)
    if encoding:
        text = _json_console_safe(text, encoding)
    print(text, file=out)


def _write_text(text: str, *, stream: TextIO | None = None) -> None:
    out = stream or sys.stdout
    out.write(text)
    if text and not text.endswith("\n"):
        out.write("\n")


def _read_stdin_text() -> str:
    data = sys.stdin.buffer.read()
    try:
        # PowerShell may prepend a UTF-8 BOM when piping text to native commands.
        return data.decode("utf-8-sig")
    except UnicodeDecodeError:
        raise ClientError("INVALID_ARGUMENT", "stdin must be UTF-8 text") from None


def _decode_b64_utf8(raw: str, *, source: str, strip_bom: bool = False) -> str:
    if not raw.isascii():
        raise ClientError("INVALID_ARGUMENT", f"{source} must be ASCII Base64")
    # Strip only standard Base64 layout whitespace so ASCII control separators fail validation.
    compact = raw.translate(_B64_WS)
    try:
        decoded = base64.b64decode(compact.encode("ascii"), validate=True)
    except (ValueError, binascii.Error):
        raise ClientError("INVALID_ARGUMENT", f"{source} must be valid Base64") from None
    try:
        return decoded.decode("utf-8-sig" if strip_bom else "utf-8")
    except UnicodeDecodeError:
        raise ClientError(
            "INVALID_ARGUMENT", f"{source} must decode to valid UTF-8 text"
        ) from None


def _read_stdin_b64(*, strip_bom: bool = False) -> str:
    # PowerShell may prepend a UTF-8 BOM even when piping ASCII Base64 to native commands.
    data = sys.stdin.buffer.read().removeprefix(b"\xef\xbb\xbf")
    try:
        raw = data.decode("ascii")
    except UnicodeDecodeError:
        raise ClientError("INVALID_ARGUMENT", "stdin must be ASCII Base64") from None
    return _decode_b64_utf8(raw, source="stdin", strip_bom=strip_bom)


def _read_local_text(path: str, *, strip_bom: bool = False) -> str:
    try:
        data = Path(path).read_bytes()
    except OSError as exc:
        raise ClientError(
            "INVALID_ARGUMENT", f"Cannot read local file {path}: {exc.strerror}"
        ) from None
    try:
        return data.decode("utf-8-sig" if strip_bom else "utf-8")
    except UnicodeDecodeError:
        raise ClientError(
            "INVALID_ARGUMENT", f"Local file {path} must be UTF-8 text"
        ) from None


def _command_text(args: argparse.Namespace) -> str:
    raw_words = list(args.command)
    words = raw_words[1:] if raw_words[:1] == ["--"] else raw_words
    stdin_b64 = bool(getattr(args, "stdin_b64", False))
    command_b64 = getattr(args, "command_b64", None)
    from_file = getattr(args, "from_file", None)
    if (
        getattr(args, "subcommand", None) == "exec"
        and (args.stdin or stdin_b64)
        and raw_words
    ):
        raise ClientError(
            "INVALID_ARGUMENT",
            "--stdin/--stdin-b64 supplies the shell command itself and cannot be combined with command arguments; "
            "to pipe stdin data into a command, use --input-stdin or --input-stdin-b64 "
            "(e.g. `... | ghosthand exec --input-stdin-b64 -- python3 -`)",
        )
    has_source = bool(
        args.stdin or stdin_b64 or command_b64 is not None or from_file is not None
    )
    if (has_source and raw_words) or (not has_source and not words):
        raise ClientError(
            "INVALID_ARGUMENT",
            "Provide the shell command either as arguments, via --stdin/--stdin-b64, via --command-b64, or via --from-file",
        )
    if args.stdin:
        # PowerShell terminates piped lines with CRLF; a trailing CR breaks POSIX shell parsing.
        return _read_stdin_text().replace("\r\n", "\n")
    if stdin_b64:
        return _read_stdin_b64(strip_bom=True).replace("\r\n", "\n")
    if command_b64 is not None:
        return _decode_b64_utf8(
            command_b64, source="--command-b64", strip_bom=True
        ).replace("\r\n", "\n")
    if from_file is not None:
        return _read_local_text(from_file, strip_bom=True).replace("\r\n", "\n")
    if getattr(args, "argv", False):
        return shlex.join(words)
    if getattr(args, "shell", False):
        return " ".join(words)
    if len(words) == 1:
        return words[0]
    return shlex.join(words)


def _exit_code(result: dict[str, Any]) -> int:
    # Propagate the remote exit status; timeouts, unknown status, and error codes map to 1.
    code = result.get("exit_code")
    if isinstance(code, int) and 0 < code <= 255:
        return code
    return 0 if code == 0 and "error_code" not in result else 1


def _exec_truncation_notes(
    result: dict[str, Any], *, prefix: str | None = "", same_flag: str = "-C"
) -> list[str]:
    notes: list[str] = []
    for stream in ("stdout", "stderr"):
        if result.get(f"{stream}_truncated"):
            notes.append(f"{stream}_truncated=true")
    clamped_from = result.get("output_limit_clamped_from")
    if notes and clamped_from is not None:
        notes.append(
            f"output_limit={result.get('output_limit')} (clamped from {clamped_from})"
        )
    oid = result.get("output_id")
    if oid:
        hints: list[str] = []
        cmd_head = f"ghosthand{prefix} output" if prefix is not None else "output"
        same_c = "" if prefix is not None else f" (with same {same_flag})"
        for stream in ("stdout", "stderr"):
            if not result.get(f"{stream}_truncated"):
                continue
            omitted = result.get(f"{stream}_omitted_offset")
            omitted_end = result.get(f"{stream}_omitted_end")
            cached = result.get(f"{stream}_cached_chars")
            total = result.get(f"{stream}_total_chars")
            stream_flag = " --stream stderr" if stream == "stderr" else ""
            if omitted is not None:
                parts: list[str] = []
                stream_prefix = "stderr " if stream == "stderr" else ""
                if cached is not None and total is not None:
                    parts.append(f"{stream_prefix}cached={cached}/{total}")
                    stream_prefix = ""
                if omitted_end is not None:
                    parts.append(f"{stream_prefix}omitted={omitted}..{omitted_end}")
                    parts.append(
                        f"read omitted: {cmd_head} {oid}{stream_flag} --omitted-only{same_c}"
                    )
                else:
                    parts.append(
                        f"read omitted: {cmd_head} {oid}{stream_flag} --offset {omitted}{same_c}"
                    )
                hints.append("; ".join(parts))
            else:
                hints.append(f"read all: {cmd_head} {oid}{stream_flag}{same_c}")
        if hints:
            notes.append(f"output_id={oid} ({'; '.join(hints)})")
        else:
            notes.append(
                f"output_id={oid} (read all: {cmd_head} {oid} [--stream stderr]{same_c})"
            )
    return notes


def _print_exec(
    result: dict[str, Any], *, prefix: str | None = "", same_flag: str = "-C"
) -> None:
    truncation_notes = _exec_truncation_notes(
        result, prefix=prefix, same_flag=same_flag
    )
    if truncation_notes:
        sys.stdout.write(f"[truncated {' '.join(truncation_notes)}]\n")
    stdout = result.get("stdout") or ""
    sys.stdout.write(stdout)
    sys.stdout.flush()
    if result.get("stderr"):
        _write_text(result["stderr"], stream=sys.stderr)
    clamped_from = result.get("output_limit_clamped_from")
    if not truncation_notes and clamped_from is not None:
        print(
            f"[ghosthand] note: --max-output-chars {clamped_from} clamped to {result.get('output_limit')}",
            file=sys.stderr,
        )
    notes: list[str] = []
    if result.get("timed_out"):
        notes.append("timed_out=true")
    if "error_code" in result:
        notes.append(f"error_code={result['error_code']}")
    notes.extend(truncation_notes)
    if notes or result.get("exit_code") != 0:
        if stdout and not stdout.endswith("\n"):
            sys.stdout.write("\n")
        print(
            f"[exit_code={result.get('exit_code')} process_state={result.get('process_state')} "
            f"duration_ms={result.get('duration_ms')}{''.join(' ' + n for n in notes)}]"
        )


def _cmd_info(args: argparse.Namespace) -> int:
    result = _call(args, "info")
    if _wants_json(args):
        _print_json(result)
        return 0
    target = _sanitize_display(str(result.get("target") or "-"))
    transport = _sanitize_display(str(result.get("transport") or "-"))
    distro_part = (
        f" wsl_distro={_sanitize_display(str(result['wsl_distro']))}"
        if result.get("wsl_distro")
        else ""
    )
    mode_part = (
        f" mode={_sanitize_display(str(result['mode']))}"
        if result.get("mode")
        else ""
    )
    raw_root = result.get("root") or "-"
    root = _sanitize_display(str(raw_root))
    configured = result.get("configured_root")
    cfg_part = (
        f" configured_root={_sanitize_display(str(configured))}"
        if configured and configured != raw_root
        else ""
    )
    writable = "yes" if result.get("root_writable") else "no"
    exists_part = ",exists=no" if result.get("root_exists") is False else ""
    sudo_flag = "on" if result.get("sudo_enabled") else "off"
    print(
        f"target={target} transport={transport}{distro_part}{mode_part} root={root}{cfg_part} "
        f"(writable={writable}{exists_part}) sudo={sudo_flag}"
    )

    host = _sanitize_display(str(result.get("hostname") or "-"))
    user = _sanitize_display(str(result.get("user") or "-"))
    uid = result.get("uid")
    uid_text = "-" if uid is None else str(uid)
    os_text = _sanitize_display(str(result.get("os") or "-"))
    shell_text = _sanitize_display(str(result.get("shell") or "-"))
    print(f"host={host} user={user}(uid={uid_text}) os={os_text} shell={shell_text}")

    policy = "restricted" if result.get("restrict_to_root") else "unrestricted"
    ro = [_sanitize_display(str(item)) for item in (result.get("readonly_roots") or [])]
    rw = [_sanitize_display(str(item)) for item in (result.get("writable_roots") or [])]
    ro_part = f" readonly_roots={','.join(ro)}" if ro else ""
    rw_part = f" writable_roots={','.join(rw)}" if rw else ""
    tools = result.get("tools") or {}
    tools_text = ",".join(
        f"{name}:{'y' if tools.get(name) else 'n'}"
        for name in ("rg", "git", "grep", "python3", "sudo")
    )
    print(
        f"policy={policy}{ro_part}{rw_part} output_limit={result.get('output_limit')} "
        f"tools={tools_text}"
    )
    hint = result.get("hint")
    if isinstance(hint, str) and hint:
        print(f"hint: {_sanitize_display(hint)}")
    return 0


def _cmd_ls(args: argparse.Namespace) -> int:
    result = _call(args, "ls", rel_path=args.path, max_entries=args.max_entries)
    if _wants_json(args):
        _print_json(result)
        return 0
    for entry in result["entries"]:
        size = entry.get("size")
        size_text = "-" if size is None or entry["type"] == "directory" else str(size)
        suffix = "/" if entry["type"] == "directory" else ""
        print(f"{entry['type']:<9} {size_text:>10}  {entry['path']}{suffix}")
    if result.get("truncated"):
        print(f"[truncated at {args.max_entries} entries; raise --max-entries]")
    if result.get("skipped_entries"):
        print(f"[skipped_entries={result['skipped_entries']}]")
    return 0


def _format_mtime(mtime: object) -> str:
    if not isinstance(mtime, (int, float)) or isinstance(mtime, bool):
        return "-"
    if isinstance(mtime, int) or float(mtime).is_integer():
        return str(int(mtime))
    return f"{mtime:.3f}".rstrip("0").rstrip(".")


def _format_owner_id(raw_id: object, raw_name: object) -> str:
    name = raw_name if isinstance(raw_name, str) and raw_name else None
    if raw_id is not None and name is not None:
        return f"{_sanitize_display(str(raw_id))}({_sanitize_display(name)})"
    if raw_id is not None:
        return _sanitize_display(str(raw_id))
    if name is not None:
        return _sanitize_display(name)
    return "-"


def _cmd_stat(args: argparse.Namespace) -> int:
    result = _call(
        args,
        "stat",
        rel_path=args.path,
        include_sha256=not args.no_sha256,
    )
    if _wants_json(args):
        _print_json(result)
        return 0
    size_text = "-" if result.get("size") is None else str(result["size"])
    mode_text = "-" if result.get("mode") is None else str(result["mode"])
    uid_text = _format_owner_id(result.get("uid"), result.get("user"))
    gid_text = _format_owner_id(result.get("gid"), result.get("group"))
    mtime_text = _format_mtime(result.get("mtime"))
    parts = [
        f"path={_sanitize_display(str(result['path']))}",
        f"type={_sanitize_display(str(result['type']))}",
        f"size={size_text}",
        f"mode={mode_text}",
        f"uid={uid_text}",
        f"gid={gid_text}",
        f"mtime={mtime_text}",
    ]
    if result.get("sha256") is not None:
        parts.append(f"sha256={_sanitize_display(str(result['sha256']))}")
    if result.get("symlink_target") is not None:
        parts.append(f"symlink_target={_sanitize_display(str(result['symlink_target']))}")
    if result.get("target_type") is not None:
        parts.append(f"target_type={_sanitize_display(str(result['target_type']))}")
    print(" ".join(parts))
    return 0


def _cmd_search(args: argparse.Namespace) -> int:
    terms = ([args.pattern] if args.pattern is not None else []) + list(args.sub_paths)
    if args.pattern_opt is not None:
        pattern = args.pattern_opt
        target_paths = terms or ["."]
    else:
        if not terms:
            raise ClientError(
                "INVALID_ARGUMENT",
                "Provide a search pattern (positional or via -e/--pattern)",
            )
        pattern = terms[0]
        target_paths = terms[1:] or ["."]
    path_params: dict[str, Any] = (
        {"sub_path": target_paths[0]}
        if len(target_paths) == 1
        else {"paths": target_paths}
    )
    result = _call(
        args,
        "search",
        pattern=pattern,
        max_results=args.max_results,
        include_hidden=args.include_hidden,
        regex=args.regex,
        ignore_case=args.ignore_case,
        globs=args.globs,
        **path_params,
    )
    if _wants_json(args):
        _print_json(result)
    else:
        for match in result["matches"]:
            print(f"{match['path']}:{match['line']}:{match['text']}")
        if (
            not result["matches"]
            and not result.get("truncated")
            and result.get("exit_code") in (0, 1)
        ):
            print("(no matches)")
        if result.get("truncated"):
            if (
                result.get("output_truncated")
                and len(result["matches"]) < args.max_results
            ):
                print("[truncated at output limit; narrow sub_path or pattern]")
            else:
                print(
                    f"[truncated at {args.max_results} matches; raise --max-results]"
                )
    # rg/grep convention: 0 = matches, 1 = none; anything else is a search failure.
    if result.get("exit_code") not in (0, 1):
        if not _wants_json(args):
            stderr = result.get("stderr") or ""
            if stderr:
                _write_text(stderr, stream=sys.stderr)
            elif result.get("timed_out"):
                print(
                    f"ERROR [TIMEOUT]: Search timed out after {result.get('duration_ms')}ms "
                    f"(process_state={result.get('process_state')})",
                    file=sys.stderr,
                )
            else:
                print(
                    f"ERROR [SEARCH_FAILED]: Search exited with code {result.get('exit_code')}",
                    file=sys.stderr,
                )
        return 1
    return 0


def _print_read_range_item(
    item: dict[str, Any],
    *,
    start_line: int,
    end_line_arg: int | None,
    line_numbers: bool,
    prefix: str | None = "",
    same_flag: str = "-C",
    max_chars: int | None = None,
    clamped_from: int | None = None,
    hard_cap: int | None = None,
    show_clamp: bool = True,
) -> None:
    item_start = item.get("start_line", start_line)
    if item_start > item["total_lines"]:
        shown_end: int | None = None
        lines_label = "empty"
    else:
        if "end_line" in item:
            shown_end = item["end_line"]
        else:
            default_end = (
                item_start + 199 if end_line_arg is None else end_line_arg
            )
            shown_end = min(default_end, item["total_lines"])
        if shown_end is None:
            lines_label = (
                "empty (truncated)" if item.get("content_truncated") else "empty"
            )
        elif item.get("content_truncated"):
            lines_label = f"{item_start}-{shown_end} (truncated)"
        else:
            lines_label = f"{item_start}-{shown_end}"
    eol = item.get("eol")
    eol_suffix = f" eol={eol}" if eol in ("crlf", "mixed") else ""
    budget_suffix = " budget_exhausted=true" if item.get("budget_exhausted") else ""
    clamp_suffix = (
        f" max_chars={max_chars}(clamped_from={clamped_from})"
        if show_clamp and clamped_from is not None
        else ""
    )
    print(
        f"# path={item['path']} lines={lines_label} "
        f"total_lines={item['total_lines']} sha256={item['sha256']}"
        f"{eol_suffix}{budget_suffix}{clamp_suffix}"
    )
    raw_content = item["content"]
    content = raw_content
    if line_numbers and content:
        lines = list(io.StringIO(content, newline=""))
        width = len(str(item_start + len(lines) - 1))
        content = "".join(
            f"{line_no:>{width}} | {line}"
            for line_no, line in enumerate(lines, item_start)
        )
    _write_text(content)
    if item.get("content_truncated"):
        can_raise_max_chars = _can_raise_max_chars(
            max_chars, clamped_from, hard_cap
        )
        exec_cmd = (
            f"ghosthand{prefix} exec"
            if prefix is not None
            else f"ghosthand exec (with same {same_flag})"
        )
        if item.get("budget_exhausted"):
            requested = item.get("requested_path") or item["path"]
            quoted_req = _quote_cli_arg(str(requested))
            if shown_end is not None:
                resume = (
                    shown_end + 1 if raw_content.endswith(("\n", "\r")) else shown_end
                )
                if resume == item_start and not can_raise_max_chars:
                    print(
                        f"[content truncated at batch character budget; line {shown_end} exceeds character budget; "
                        f"skip with --start-line {shown_end + 1} or slice with {exec_cmd}]"
                    )
                elif prefix is not None and quoted_req is not None:
                    if can_raise_max_chars:
                        print(
                            f"[content truncated at batch character budget; raise --max-chars or read individually with ghosthand{prefix} read {quoted_req} --start-line {resume}]"
                        )
                    else:
                        print(
                            f"[content truncated at batch character budget; read individually with ghosthand{prefix} read {quoted_req} --start-line {resume}]"
                        )
                elif can_raise_max_chars:
                    print(
                        f"[content truncated at batch character budget; raise --max-chars or read individually with --start-line {resume}]"
                    )
                else:
                    print(
                        f"[content truncated at batch character budget; read individually with --start-line {resume}]"
                    )
            elif prefix is not None and quoted_req is not None:
                print(
                    f"[content skipped: batch character budget exhausted; read individually with ghosthand{prefix} read {quoted_req} --start-line {item_start}]"
                )
            else:
                print(
                    f"[content skipped: batch character budget exhausted; read individually with --start-line {item_start}]"
                )
        elif shown_end is not None:
            resume = (
                shown_end + 1 if raw_content.endswith(("\n", "\r")) else shown_end
            )
            if resume == item_start:
                if can_raise_max_chars:
                    print(
                        f"[content truncated at output limit; line {shown_end} exceeds output limit; "
                        f"raise --max-chars, skip with --start-line {shown_end + 1}, or slice with {exec_cmd}]"
                    )
                else:
                    print(
                        f"[content truncated at output limit; line {shown_end} exceeds output limit; "
                        f"skip with --start-line {shown_end + 1} or slice with {exec_cmd}]"
                    )
            else:
                if can_raise_max_chars:
                    print(
                        f"[content truncated at output limit; raise --max-chars, continue with --start-line {resume}, or read a narrower range]"
                    )
                else:
                    print(
                        f"[content truncated at output limit; continue with --start-line {resume} or read a narrower range]"
                    )
        else:
            if can_raise_max_chars:
                print(
                    "[content truncated at output limit; raise --max-chars or read a narrower line range]"
                )
            else:
                print(
                    "[content truncated at output limit; read a narrower line range]"
                )


def _cmd_read(args: argparse.Namespace) -> int:
    tail_mode = args.tail_lines is not None or args.tail_bytes is not None
    paths = list(args.paths)
    prefix = _cli_project_prefix(args)
    same_flag = _cli_project_flag(args)

    if len(paths) > 1:
        if tail_mode:
            raise ClientError(
                "INVALID_ARGUMENT",
                "--tail-lines/--tail-bytes only supports a single file path",
            )
        if args.max_chars is not None and args.max_chars < 100:
            raise ClientError("INVALID_ARGUMENT", "--max-chars must be >= 100")
        item_range: dict[str, Any] = {}
        if args.start_line is not None:
            item_range["start_line"] = args.start_line
        if args.end_line is not None:
            item_range["end_line"] = args.end_line
        files = [{"path": p, **item_range} for p in paths]
        result = _call(args, "read_files", files=files, max_chars=args.max_chars)
        if _wants_json(args):
            _print_json(result)
            return 0 if result.get("failed", 0) == 0 else 1
        start_line = 1 if args.start_line is None else args.start_line
        batch_max_chars = result.get("max_chars")
        batch_clamped_from = result.get("max_chars_clamped_from")
        batch_hard_cap = result.get("max_chars_cap")
        for index, item in enumerate(result["files"]):
            if index > 0:
                print()
            if not item.get("ok"):
                clamp_suffix = (
                    f" max_chars={batch_max_chars}(clamped_from={batch_clamped_from})"
                    if index == 0 and batch_clamped_from is not None
                    else ""
                )
                print(
                    f"# path={item['path']} error={item['error_code']} message={item['message']}{clamp_suffix}"
                )
            else:
                _print_read_range_item(
                    item,
                    start_line=start_line,
                    end_line_arg=args.end_line,
                    line_numbers=args.line_numbers,
                    prefix=prefix,
                    same_flag=same_flag,
                    max_chars=batch_max_chars,
                    clamped_from=batch_clamped_from,
                    hard_cap=batch_hard_cap,
                    show_clamp=(index == 0),
                )
        return 0 if result.get("failed", 0) == 0 else 1

    path = paths[0]
    if args.max_chars is not None and args.max_chars < 100:
        raise ClientError("INVALID_ARGUMENT", "--max-chars must be >= 100")
    if tail_mode:
        if args.tail_lines is not None and args.tail_bytes is not None:
            raise ClientError(
                "INVALID_ARGUMENT",
                "--tail-lines and --tail-bytes are mutually exclusive",
            )
        if args.start_line is not None or args.end_line is not None or args.line_numbers:
            raise ClientError(
                "INVALID_ARGUMENT",
                "--tail-lines/--tail-bytes cannot be combined with --start-line, --end-line, or -n/--line-numbers",
            )
        if args.tail_lines is not None and args.tail_lines < 1:
            raise ClientError("INVALID_ARGUMENT", "--tail-lines must be >= 1")
        if args.tail_bytes is not None and args.tail_bytes < 1:
            raise ClientError("INVALID_ARGUMENT", "--tail-bytes must be >= 1")
        result = _call(
            args,
            "read",
            rel_path=path,
            tail_lines=args.tail_lines,
            tail_bytes=args.tail_bytes,
            max_chars=args.max_chars,
        )
        if _wants_json(args):
            _print_json(result)
            return 0
        eol = result.get("eol")
        eol_suffix = f" eol={eol}" if eol in ("crlf", "mixed") else ""
        trunc_suffix = " truncated=true" if result.get("content_truncated") else ""
        max_chars = result.get("max_chars")
        clamped_from = result.get("max_chars_clamped_from")
        clamp_suffix = (
            f" max_chars={max_chars}(clamped_from={clamped_from})"
            if clamped_from is not None
            else ""
        )
        print(
            f"# path={result['path']} mode=tail lines={result['lines_returned']} "
            f"byte_offset={result['byte_offset']}/{result['file_size']} "
            f"sha256=none{eol_suffix}{trunc_suffix}{clamp_suffix}"
        )
        _write_text(result["content"])
        if result.get("content_truncated"):
            can_raise_max_chars = _can_raise_max_chars(
                max_chars, clamped_from, result.get("max_chars_cap")
            )
            exec_cmd = (
                f"ghosthand{prefix} exec"
                if prefix is not None
                else f"ghosthand exec (with same {same_flag})"
            )
            if can_raise_max_chars:
                print(
                    f"[tail content truncated (output limit or 4 MiB scan cap reached); showing newest content; "
                    f"raise --max-chars, use smaller --tail-lines/--tail-bytes, or inspect with {exec_cmd}]"
                )
            else:
                print(
                    f"[tail content truncated (output limit or 4 MiB scan cap reached); showing newest content; "
                    f"use smaller --tail-lines/--tail-bytes or inspect with {exec_cmd}]"
                )
        return 0

    start_line = 1 if args.start_line is None else args.start_line
    result = _call(
        args,
        "read",
        rel_path=path,
        start_line=start_line,
        end_line=args.end_line,
        max_chars=args.max_chars,
    )
    if _wants_json(args):
        _print_json(result)
        return 0
    _print_read_range_item(
        result,
        start_line=start_line,
        end_line_arg=args.end_line,
        line_numbers=args.line_numbers,
        prefix=prefix,
        same_flag=same_flag,
        max_chars=result.get("max_chars"),
        clamped_from=result.get("max_chars_clamped_from"),
        hard_cap=result.get("max_chars_cap"),
    )
    return 0


def _print_update(result: dict[str, Any]) -> None:
    print(
        f"ok path={result['path']} bytes_written={result['bytes_written']} "
        f"sha256={result['sha256']} atomic_method={result['atomic_method']}"
    )


def _cmd_write(args: argparse.Namespace) -> int:
    if args.stdin:
        content = _read_stdin_text()
    elif args.stdin_b64:
        content = _read_stdin_b64()
    elif args.from_file is not None:
        content = _read_local_text(args.from_file)
    else:
        content = args.content
    result = _call(
        args,
        "write",
        rel_path=args.path,
        content=content,
        expected_sha256=args.sha256,
        create_only=args.create_only,
    )
    if _wants_json(args):
        _print_json(result)
    else:
        _print_update(result)
    return 0


def _parse_unified_hunk_header(line: str) -> tuple[bool, int | None, int | None]:
    std = _UNIFIED_STD_HUNK_RE.match(line)
    if std is not None:
        old_count = int(std.group(2)) if std.group(2) is not None else 1
        new_count = int(std.group(4)) if std.group(4) is not None else 1
        return True, old_count, new_count
    if _UNIFIED_BARE_HUNK_RE.match(line):
        return True, None, None
    return False, None, None


def _parse_unified_diff(text: str) -> list[dict[str, str]]:
    """Parse a single-file unified diff into exact-match patch edit objects."""
    lines = text.replace("\r\n", "\n").split("\n")
    while lines and lines[-1] == "":
        _ = lines.pop()

    edits: list[dict[str, str]] = []
    in_hunk = False
    seen_diff_header = False
    seen_old_header = False
    seen_new_header = False
    expected_old: int | None = None
    expected_new: int | None = None
    old_lines: list[str] = []
    new_lines: list[str] = []
    last_tag: str | None = None

    def flush_hunk() -> None:
        nonlocal expected_old, expected_new, old_lines, new_lines, last_tag
        hunk_num = len(edits) + 1
        if expected_old is not None and expected_new is not None and (
            len(old_lines) != expected_old or len(new_lines) != expected_new
        ):
            raise ClientError(
                "INVALID_ARGUMENT",
                f"Unified diff hunk {hunk_num} line count mismatch "
                f"(expected -{expected_old} +{expected_new}, got -{len(old_lines)} +{len(new_lines)})",
            )
        old_text = "".join(old_lines)
        if not old_text:
            raise ClientError(
                "INVALID_ARGUMENT",
                f"Unified diff hunk {hunk_num} has no context or removed lines (old_text cannot be empty)",
            )
        edits.append({"old_text": old_text, "new_text": "".join(new_lines)})
        expected_old = None
        expected_new = None
        old_lines = []
        new_lines = []
        last_tag = None

    for line in lines:
        is_hunk, next_old, next_new = _parse_unified_hunk_header(line)
        if not in_hunk:
            if line == "":
                continue
            if is_hunk:
                in_hunk = True
                expected_old = next_old
                expected_new = next_new
                continue
            if line.startswith("diff --git "):
                if seen_diff_header or seen_old_header or seen_new_header:
                    raise ClientError(
                        "INVALID_ARGUMENT", "Unified diff must target a single file"
                    )
                seen_diff_header = True
                continue
            if line.startswith("--- "):
                if seen_old_header:
                    raise ClientError(
                        "INVALID_ARGUMENT", "Unified diff must target a single file"
                    )
                seen_old_header = True
                continue
            if line.startswith("+++ "):
                if seen_new_header:
                    raise ClientError(
                        "INVALID_ARGUMENT", "Unified diff must target a single file"
                    )
                seen_new_header = True
                continue
            if line.startswith(_UNIFIED_PREAMBLE_PREFIXES):
                continue
            raise ClientError(
                "INVALID_ARGUMENT",
                f"Unexpected line before first @@ hunk: {line!r}",
            )

        if is_hunk:
            flush_hunk()
            expected_old = next_old
            expected_new = next_new
            continue
        if line.startswith("diff --git "):
            raise ClientError(
                "INVALID_ARGUMENT", "Unified diff must target a single file"
            )
        if line == "":
            raise ClientError(
                "INVALID_ARGUMENT",
                f"Unexpected empty line in unified diff hunk {len(edits) + 1} (empty context lines must start with a space)",
            )
        tag = line[0]
        if tag == "\\":
            if line != _UNIFIED_NO_NEWLINE_MARKER:
                raise ClientError(
                    "INVALID_ARGUMENT",
                    f"Invalid line in unified diff hunk {len(edits) + 1}: {line!r}",
                )
            if last_tag == "-":
                old_lines[-1] = old_lines[-1][:-1]
            elif last_tag == "+":
                new_lines[-1] = new_lines[-1][:-1]
            elif last_tag == " ":
                old_lines[-1] = old_lines[-1][:-1]
                new_lines[-1] = new_lines[-1][:-1]
            else:
                raise ClientError(
                    "INVALID_ARGUMENT",
                    f"Unexpected no-newline marker in unified diff hunk {len(edits) + 1}",
                )
            last_tag = None
            continue
        if (
            expected_old is not None
            and expected_new is not None
            and len(old_lines) == expected_old
            and len(new_lines) == expected_new
        ):
            if line.startswith(_UNIFIED_PREAMBLE_PREFIXES):
                raise ClientError(
                    "INVALID_ARGUMENT", "Unified diff must target a single file"
                )
            raise ClientError(
                "INVALID_ARGUMENT",
                f"Unified diff hunk {len(edits) + 1} exceeds declared line count (-{expected_old} +{expected_new})",
            )
        if tag == " ":
            body = line[1:] + "\n"
            old_lines.append(body)
            new_lines.append(body)
            last_tag = " "
        elif tag == "-":
            old_lines.append(line[1:] + "\n")
            last_tag = "-"
        elif tag == "+":
            new_lines.append(line[1:] + "\n")
            last_tag = "+"
        else:
            raise ClientError(
                "INVALID_ARGUMENT",
                f"Invalid line in unified diff hunk {len(edits) + 1}: {line!r}",
            )

    if in_hunk:
        flush_hunk()
    if not edits:
        raise ClientError("INVALID_ARGUMENT", "Unified diff contains no @@ hunks")
    return edits


def _cmd_patch(args: argparse.Namespace) -> int:
    has_old = args.old is not None or args.old_b64 is not None
    has_replacement = args.delete or args.new is not None or args.new_b64 is not None
    if args.unified and (has_old or has_replacement):
        raise ClientError(
            "INVALID_ARGUMENT",
            "--unified cannot be combined with --old, --old-b64, --new, --new-b64, or --delete",
        )
    if has_old:
        if not has_replacement:
            raise ClientError(
                "INVALID_ARGUMENT",
                "--old/--old-b64 requires --new, --new-b64, or --delete",
            )
        old_text = (
            _decode_b64_utf8(args.old_b64, source="--old-b64")
            if args.old_b64 is not None
            else args.old
        )
        if args.delete:
            new_text = ""
        elif args.new_b64 is not None:
            new_text = _decode_b64_utf8(args.new_b64, source="--new-b64")
        else:
            new_text = args.new
        edits: Any = [{"old_text": old_text, "new_text": new_text}]
    else:
        if args.new is not None:
            raise ClientError("INVALID_ARGUMENT", "--new requires --old or --old-b64")
        if args.new_b64 is not None:
            raise ClientError(
                "INVALID_ARGUMENT", "--new-b64 requires --old or --old-b64"
            )
        if args.delete:
            raise ClientError(
                "INVALID_ARGUMENT", "--delete requires --old or --old-b64"
            )
        if args.stdin:
            text = _read_stdin_text()
        elif args.stdin_b64:
            text = _read_stdin_b64(strip_bom=True)
        else:
            text = _read_local_text(args.edits_file, strip_bom=True)
        if args.unified:
            edits = _parse_unified_diff(text)
        else:
            try:
                edits = json.loads(text)
            except ValueError:
                edits = None
            if not isinstance(edits, list):
                raise ClientError(
                    "INVALID_ARGUMENT",
                    'Edits must be a JSON array of {"old_text": ..., "new_text": ...} objects',
                )
    result = _call(
        args, "patch", rel_path=args.path, edits=edits, expected_sha256=args.sha256
    )
    if _wants_json(args):
        _print_json(result)
        return 0
    _print_update(result)
    _write_text(result.get("diff") or "")
    if result.get("diff_truncated"):
        print("[diff truncated]")
    return 0


def _parse_octal_mode(raw: str) -> int:
    text = raw.strip()
    if text.startswith(("0o", "0O")):
        text = text[2:]
    if not text or not all(ch in "01234567" for ch in text):
        raise ClientError(
            "INVALID_ARGUMENT",
            f"Invalid octal mode {raw!r} (expected e.g. 0644 or 755)",
        )
    value = int(text, 8)
    if not 0 <= value <= 0o7777:
        raise ClientError(
            "INVALID_ARGUMENT",
            f"Mode {raw!r} is out of range (expected 0000..7777)",
        )
    return value


def _select_iec_unit(value: float) -> tuple[str, int]:
    """Select an IEC binary unit accounting for 1-decimal display rollover (never 1024.0 KiB/MiB)."""
    if value < 1024:
        return "B", 1
    if value < 1024**2 and round(value / 1024, 1) < 1024.0:
        return "KiB", 1024
    if value < 1024**3 and round(value / (1024**2), 1) < 1024.0:
        return "MiB", 1024**2
    return "GiB", 1024**3


def _transfer_event_handler(
    args: argparse.Namespace,
) -> Callable[[dict[str, Any]], None] | None:
    if _wants_json(args) or getattr(args, "no_progress", False):
        return None
    force_show = bool(getattr(args, "progress", False))
    shown_any = False
    last_progress_key: tuple[object, ...] | None = None

    def _on_event(event: dict[str, Any]) -> None:
        nonlocal shown_any, last_progress_key
        if event.get("event") != "transfer_progress":
            return
        op = str(event.get("op") or "transfer")
        transferred = event.get("bytes_transferred")
        if not isinstance(transferred, int) or isinstance(transferred, bool) or transferred < 0:
            return
        raw_total = event.get("total_bytes")
        total = (
            raw_total
            if isinstance(raw_total, int)
            and not isinstance(raw_total, bool)
            and raw_total >= 0
            else None
        )
        raw_elapsed = event.get("elapsed_ms")
        elapsed_ms = (
            raw_elapsed
            if isinstance(raw_elapsed, (int, float))
            and not isinstance(raw_elapsed, bool)
            and raw_elapsed >= 0
            else 0
        )
        is_final = event.get("final") is True
        if is_final:
            # Only emit the closing 100% line when --progress was requested or a mid-transfer heartbeat already printed.
            if not force_show and not shown_any:
                return
        elif (
            not force_show
            and elapsed_ms < 2000
            and (total is None or total < 5 * 1024 * 1024)
        ):
            return
        files_done = event.get("files_done") if op == "sync" else None
        files_total = event.get("files_total") if op == "sync" else None
        progress_key = (op, files_done, files_total, transferred, total)
        if is_final and shown_any and progress_key == last_progress_key:
            return
        scale_ref = total if (total is not None and total > 0) else transferred
        unit, divisor = _select_iec_unit(scale_ref)

        if total is not None and total > 0:
            pct = min(100, round(transferred * 100 / total))
            if divisor == 1:
                size_part = f"{transferred}/{total} B ({pct}%)"
            else:
                size_part = (
                    f"{transferred / divisor:.1f}/{total / divisor:.1f} {unit} ({pct}%)"
                )
        elif divisor == 1:
            size_part = f"{transferred} B"
        else:
            size_part = f"{transferred / divisor:.1f} {unit}"

        speed_part = ""
        if elapsed_ms > 0 and transferred > 0:
            bytes_per_sec = transferred / (elapsed_ms / 1000)
            rate_unit, rate_div = _select_iec_unit(bytes_per_sec)
            if rate_div == 1:
                speed_part = f" {bytes_per_sec:.0f} B/s"
            else:
                speed_part = f" {bytes_per_sec / rate_div:.1f} {rate_unit}/s"
        if op == "sync":
            files_part = (
                f"{files_done}/{files_total} files, "
                if isinstance(files_done, int)
                and not isinstance(files_done, bool)
                and isinstance(files_total, int)
                and not isinstance(files_total, bool)
                else ""
            )
            print(
                f"[ghosthand] sync: {files_part}{size_part}{speed_part}",
                file=sys.stderr,
                flush=True,
            )
        else:
            print(
                f"[ghosthand] {op}: {size_part}{speed_part}",
                file=sys.stderr,
                flush=True,
            )
        shown_any = True
        last_progress_key = progress_key

    return _on_event


def _cmd_pull(args: argparse.Namespace) -> int:
    if args.local_path is None:
        local_path = str(Path.cwd().resolve())
    else:
        raw_local = args.local_path
        if "\0" in raw_local:
            raise ClientError(
                "INVALID_ARGUMENT", "local_path must not contain NUL bytes"
            )
        if not raw_local or not raw_local.strip():
            raise ClientError("INVALID_ARGUMENT", "local_path must not be empty")
        try:
            candidate = Path(raw_local)
            local_path = (
                str(candidate.parent.resolve() / candidate.name)
                if candidate.is_symlink()
                else str(candidate.resolve())
            )
        except (OSError, ValueError, RuntimeError) as exc:
            raise ClientError(
                "INVALID_ARGUMENT", f"Invalid local_path: {raw_local}"
            ) from exc
    result = _call(
        args,
        "pull",
        on_event=_transfer_event_handler(args),
        rel_path=args.remote_path,
        local_path=local_path,
        force=args.force,
    )
    if _wants_json(args):
        _print_json(result)
    else:
        print(
            f"ok path={result['path']} local_path={result['local_path']} "
            f"bytes_transferred={result['bytes_transferred']} sha256={result['sha256']}"
        )
    return 0


def _cmd_push(args: argparse.Namespace) -> int:
    raw_local = args.local_path
    if "\0" in raw_local:
        raise ClientError("INVALID_ARGUMENT", "local_path must not contain NUL bytes")
    if not raw_local or not raw_local.strip():
        raise ClientError("INVALID_ARGUMENT", "local_path must not be empty")
    mode = _parse_octal_mode(args.mode) if args.mode is not None else None
    try:
        local_path = str(Path(raw_local).resolve())
    except (OSError, ValueError, RuntimeError) as exc:
        raise ClientError(
            "INVALID_ARGUMENT", f"Invalid local_path: {raw_local}"
        ) from exc
    result = _call(
        args,
        "push",
        on_event=_transfer_event_handler(args),
        local_path=local_path,
        rel_path=args.remote_path,
        expected_sha256=args.sha256,
        create_only=args.create_only,
        mode=mode,
    )
    if _wants_json(args):
        _print_json(result)
    else:
        print(
            f"ok local_path={result['local_path']} path={result['path']} "
            f"bytes_transferred={result['bytes_transferred']} sha256={result['sha256']} "
            f"atomic_method={result['atomic_method']}"
        )
    return 0


def _cmd_sync(args: argparse.Namespace) -> int:
    raw_local_dir = args.local_dir
    if "\0" in raw_local_dir:
        raise ClientError("INVALID_ARGUMENT", "local_dir must not contain NUL bytes")
    if not raw_local_dir or not raw_local_dir.strip():
        raise ClientError("INVALID_ARGUMENT", "local_dir must not be empty")
    if not 1 <= args.concurrency <= 16:
        raise ClientError(
            "INVALID_ARGUMENT",
            "concurrency must be an integer between 1 and 16",
        )
    mode = _parse_octal_mode(args.mode) if args.mode is not None else None
    try:
        local_dir = str(Path(raw_local_dir).resolve())
    except (OSError, ValueError, RuntimeError) as exc:
        raise ClientError(
            "INVALID_ARGUMENT", f"Invalid local_dir: {raw_local_dir}"
        ) from exc
    result = _call(
        args,
        "sync",
        on_event=_transfer_event_handler(args),
        local_dir=local_dir,
        rel_path=args.remote_dir,
        delete=args.delete,
        dry_run=args.dry_run,
        excludes=args.excludes,
        chown=args.chown,
        mode=mode,
        concurrency=args.concurrency,
    )
    if _wants_json(args):
        _print_json(result)
        return 0
    prefix = "dry-run" if result.get("dry_run") else "ok"
    created = result.get("created") or []
    updated = result.get("updated") or []
    deleted = result.get("deleted") or []
    deleted_dirs = result.get("deleted_dirs") or []
    deleted_dirs_part = (
        f" deleted_dirs={len(deleted_dirs)}" if deleted_dirs else ""
    )
    skipped = result.get("skipped_symlinks") or 0
    skipped_part = f" skipped_symlinks={skipped}" if skipped else ""
    print(
        f"{prefix} path={_sanitize_display(str(result['path']))} created={len(created)} updated={len(updated)} "
        f"deleted={len(deleted)}{deleted_dirs_part} unchanged={result.get('unchanged_count', 0)}{skipped_part} "
        f"bytes={_format_bytes(result.get('bytes_transferred'))} "
        f"duration={_format_duration(result.get('duration_ms'))}"
    )
    changes = [
        *(f"+ {_sanitize_display(str(p))}" for p in created),
        *(f"~ {_sanitize_display(str(p))}" for p in updated),
        *(f"- {_sanitize_display(str(p))}" for p in deleted),
        *(f"- {_sanitize_display(str(d))}/" for d in deleted_dirs),
    ]
    limit = 20
    for line in changes[:limit]:
        print(line)
    if len(changes) > limit:
        print(f"[... {len(changes) - limit} more changes]")
    return 0


def _exec_stdin_data(args: argparse.Namespace) -> str | None:
    if args.input_text is not None:
        return args.input_text
    if args.input_stdin:
        return _read_stdin_text()
    if args.input_stdin_b64:
        return _read_stdin_b64()
    if args.input_file is not None:
        return _read_local_text(args.input_file)
    return None


def _cmd_exec(args: argparse.Namespace) -> int:
    if (args.stdin or args.stdin_b64) and (args.input_stdin or args.input_stdin_b64):
        raise ClientError(
            "INVALID_ARGUMENT",
            "Cannot read both the command and --input-stdin/--input-stdin-b64 from local stdin",
        )
    command = _command_text(args)
    stdin_data = _exec_stdin_data(args)
    result = _call(
        args,
        "exec",
        command=command,
        cwd=args.cwd,
        timeout=args.timeout,
        max_output_chars=args.max_output_chars,
        merge_stderr=True if args.merge_stderr else None,
        stdin=stdin_data,
    )
    if _wants_json(args):
        _print_json(result)
    else:
        _print_exec(
            result,
            prefix=_cli_project_prefix(args),
            same_flag=_cli_project_flag(args),
        )
    return _exit_code(result)


def _print_sudo_event(event: dict[str, Any]) -> None:
    kind = event.get("event")
    if kind == "sudo_approval_waiting":
        timeout = event.get("timeout_seconds")
        if isinstance(timeout, int) and not isinstance(timeout, bool) and timeout > 0:
            print(
                f"[ghosthand] waiting for Windows sudo approval (timeout {timeout}s)...",
                file=sys.stderr,
                flush=True,
            )
        else:
            print(
                "[ghosthand] waiting for Windows sudo approval...",
                file=sys.stderr,
                flush=True,
            )
    elif kind == "sudo_approved":
        print(
            "[ghosthand] sudo approved; running remote command...",
            file=sys.stderr,
            flush=True,
        )


def _cmd_sudo(args: argparse.Namespace) -> int:
    argv = list(args.argv)
    if argv[:1] == ["--"]:
        argv = argv[1:]
    if not argv:
        raise ClientError(
            "INVALID_ARGUMENT", "Usage: ghosthand sudo [--cwd .] -- /abs/path [args...]"
        )
    params = {
        name: value
        for name, value in (
            ("argv", argv),
            ("cwd", args.cwd),
            ("timeout", args.timeout),
        )
        if value is not None
    }
    env_file = _env_file(args)
    target_kwargs: dict[str, Any] = (
        {"env_file": env_file}
        if env_file is not None
        else {"project_dir": _project_dir(args)}
    )
    if _wants_json(args):
        result = request("sudo", params, **target_kwargs)
        _print_json(result)
    else:
        result = request(
            "sudo",
            params,
            on_event=_print_sudo_event,
            **target_kwargs,
        )
        _print_exec(
            result,
            prefix=_cli_project_prefix(args),
            same_flag=_cli_project_flag(args),
        )
    return _exit_code(result)


def _read_output_locally(args: argparse.Namespace) -> dict[str, Any]:
    """Read a persisted output page directly from disk when no background daemon is running."""
    import warnings
    from uuid import uuid4

    with warnings.catch_warnings():
        # Suppress third-party import-time warnings (e.g. asyncssh CryptographyDeprecationWarning)
        # so CLI stderr stays clean and --json error payloads remain valid JSON.
        warnings.filterwarnings("ignore", module=r"^asyncssh(\.|$)")
        from .errors import GhosthandError
        from .exec_output import OutputCache
        from .settings import Settings, find_project_dir

    details: dict[str, Any] = {
        "request_id": uuid4().hex[:12],
        "target": None,
        "output_id": args.output_id,
    }
    stream: Literal["stdout", "stderr"]
    if args.stream == "stdout":
        stream = "stdout"
    elif args.stream == "stderr":
        stream = "stderr"
    else:
        raise ClientError(
            "INVALID_ARGUMENT",
            "stream must be stdout or stderr",
            {**details, "fields": ["stream"]},
        )
    try:
        env_file = _env_file(args)
        if env_file is not None:
            resolved_env = env_file.resolve()
            cfg = Settings.from_env(
                resolved_env.parent, process_env=False, env_file=resolved_env
            )
            details["target"] = cfg.target
            cache = OutputCache(
                storage_dir=output_cache_dir(
                    resolved_env.parent, env_file=resolved_env
                )
            )
        else:
            start_dir = _project_dir(args)
            if not start_dir.exists():
                raise ClientError(
                    "INVALID_ARGUMENT",
                    f"Project directory does not exist: {start_dir}",
                    details,
                )
            if not start_dir.is_dir():
                raise ClientError(
                    "INVALID_ARGUMENT",
                    f"Project directory is not a directory: {start_dir} "
                    "(use --env-file for an env file path)",
                    details,
                )
            project_root = find_project_dir(start_dir)
            cfg = Settings.from_env(project_root, process_env=False)
            details["target"] = cfg.target
            cache = OutputCache(storage_dir=output_cache_dir(project_root))
        page = cache.page(
            args.output_id,
            stream=stream,
            offset=0 if args.offset is None else args.offset,
            length=args.length,
            limit=cfg.output_limit,
            omitted_only=bool(args.omitted_only),
        )
    except GhosthandError as exc:
        raise ClientError(
            exc.error_code, str(exc), {**details, **exc.details}
        ) from exc
    return {**details, **page}


def _cmd_output(args: argparse.Namespace) -> int:
    if request is _DEFAULT_REQUEST and not daemon_running():
        result = _read_output_locally(args)
    else:
        result = _call(
            args,
            "output",
            output_id=args.output_id,
            stream=args.stream,
            offset=args.offset,
            length=args.length,
            omitted_only=args.omitted_only,
        )
    if _wants_json(args):
        _print_json(result)
        return 0
    next_offset = "eof" if result["next_offset"] is None else result["next_offset"]
    extras: list[str] = []
    if "omitted_start" in result and "omitted_end" in result:
        extras.append(f"omitted={result['omitted_start']}..{result['omitted_end']}")
    if args.omitted_only or result.get("omitted_only"):
        extras.append("omitted_only=true")
    if result["cached_chars"] < result["total_chars"]:
        extras.append("capture_truncated=true")
    if result.get("length_clamped_from") is not None:
        extras.append(
            f"page_limit={result.get('page_limit')}(clamped_from={result['length_clamped_from']})"
        )
    suffix = "".join(f" {item}" for item in extras)
    meta = (
        f"stream={result['stream']} offset={result['offset']} next_offset={next_offset} "
        f"cached_chars={result['cached_chars']} total_chars={result['total_chars']}{suffix}"
    )
    print(f"# {meta}")
    _write_text(result["content"])
    print(f"[{meta}]")
    return 0


def _cmd_job_start(args: argparse.Namespace) -> int:
    result = _call(args, "job_start", command=_command_text(args), cwd=args.cwd)
    if _wants_json(args):
        _print_json(result)
        return 0
    print(f"job_id={result['job_id']} state={result.get('state')} cwd={result.get('cwd')}")
    prefix = _cli_project_prefix(args)
    if prefix is not None:
        print(
            f"[poll: ghosthand{prefix} job status {result['job_id']} --tail-lines 50]"
        )
    else:
        same_flag = _cli_project_flag(args)
        print(
            f"[poll: job status {result['job_id']} --tail-lines 50 (with same {same_flag})]"
        )
    return 0


def _cmd_job_status(args: argparse.Namespace) -> int:
    if args.tail_lines is not None:
        if args.offset is not None or args.length is not None:
            raise ClientError(
                "INVALID_ARGUMENT",
                "--tail-lines cannot be combined with --offset or --length",
            )
        if args.tail_lines < 0:
            raise ClientError("INVALID_ARGUMENT", "--tail-lines must be >= 0")
        result = _call(
            args, "job_status", job_id=args.job_id, tail_lines=args.tail_lines
        )
    else:
        result = _call(
            args,
            "job_status",
            job_id=args.job_id,
            offset=0 if args.offset is None else args.offset,
            length=args.length,
        )
    if _wants_json(args):
        _print_json(result)
        return 0
    exit_code = "-" if result.get("exit_code") is None else result["exit_code"]
    truncated = " log_truncated=true" if result.get("log_truncated") else ""
    clamp_part = (
        f" page_limit={result.get('page_limit')}(clamped_from={result['length_clamped_from']})"
        if result.get("length_clamped_from") is not None
        else ""
    )
    meta = (
        f"job_id={result['job_id']} state={result.get('state')} exit_code={exit_code} "
        f"next_offset={result.get('next_offset')} available_chars={result.get('available_chars')}{truncated}{clamp_part}"
    )
    print(f"# {meta}")
    _write_text(result.get("content") or "")
    print(f"[{meta}]")
    return 0


def _cmd_job_kill(args: argparse.Namespace) -> int:
    result = _call(args, "job_kill", job_id=args.job_id)
    if _wants_json(args):
        _print_json(result)
    else:
        exit_code = "-" if result.get("exit_code") is None else result["exit_code"]
        print(
            f"job_id={result['job_id']} state={result.get('state')} exit_code={exit_code}"
        )
    return 0


def _format_age(created_at: object, now: float) -> str:
    if not isinstance(created_at, (int, float)) or isinstance(created_at, bool):
        return "-"
    seconds = max(0, int(now - created_at))
    if seconds < 60:
        return f"{seconds}s ago"
    if seconds < 3600:
        return f"{seconds // 60}m ago"
    if seconds < 86400:
        return f"{seconds // 3600}h ago"
    return f"{seconds // 86400}d ago"


def _format_duration(duration_ms: object) -> str:
    if not isinstance(duration_ms, (int, float)) or isinstance(duration_ms, bool):
        return "-"
    ms = max(0, int(duration_ms))
    if ms < 1000:
        return f"{ms}ms"
    seconds = ms / 1000
    if seconds < 60:
        return f"{seconds:.1f}s"
    total_seconds = int(seconds)
    minutes, rem_s = divmod(total_seconds, 60)
    if minutes < 60:
        return f"{minutes}m{rem_s:02d}s"
    hours, rem_m = divmod(minutes, 60)
    return f"{hours}h{rem_m:02d}m"


def _format_bytes(size: object) -> str:
    if not isinstance(size, int) or isinstance(size, bool) or size < 0:
        return "-"
    if size < 1024:
        return f"{size}B"
    if size < 1024**2:
        kib = round(size / 1024)
        return "1.0MiB" if kib >= 1024 else f"{kib}KiB"
    if size < 1024**3:
        mib = size / (1024**2)
        return "1.0GiB" if round(mib, 1) >= 1024.0 else f"{mib:.1f}MiB"
    return f"{size / (1024**3):.1f}GiB"


def _cmd_job_list(args: argparse.Namespace) -> int:
    result = _call(
        args, "job_list", max_results=args.max_results, state=args.state
    )
    if _wants_json(args):
        _print_json(result)
        return 0
    jobs = result["jobs"]
    if not jobs:
        print("(no jobs)")
        return 0
    now = time.time()
    for item in jobs:
        exit_text = "-" if item.get("exit_code") is None else str(item["exit_code"])
        duration_text = _format_duration(item.get("duration_ms"))
        size_text = _format_bytes(item.get("log_size"))
        age_text = _format_age(item.get("created_at"), now)
        cmd = item.get("command")
        if isinstance(cmd, str):
            preview = " ".join(cmd.split())
            if len(preview) > 80:
                preview = preview[:77] + "..."
        else:
            preview = "-"
        print(
            f"{item['job_id']}  {item['state']:<7}  exit={exit_text:<4}  "
            f"{duration_text:>8}  {size_text:>8}  {age_text:>8}  {preview}"
        )
    if result.get("truncated"):
        print(
            f"[truncated at {len(jobs)} of {result.get('total_jobs', len(jobs))} jobs; raise --max-results]"
        )
    return 0


def _cmd_job_prune(args: argparse.Namespace) -> int:
    if args.prune_all and (args.keep is not None or args.older_than_days is not None):
        raise ClientError(
            "INVALID_ARGUMENT",
            "--all cannot be combined with --keep or --older-than-days",
        )
    result = _call(
        args,
        "job_prune",
        keep=args.keep,
        older_than_days=args.older_than_days,
        prune_all=args.prune_all,
    )
    if _wants_json(args):
        _print_json(result)
        return 0
    print(
        f"pruned={result['pruned_count']} kept={result['kept_count']} "
        f"running={result['running_count']} freed_bytes={result['freed_bytes']}"
    )
    return 0


def _daemon_request(action: str) -> Any:
    try:
        return request(action, start=False)
    except ClientError as exc:
        if exc.error_code == "DAEMON_NOT_RUNNING":
            return None
        raise


def _print_daemon_status(result: dict[str, Any]) -> None:
    idle_part = (
        f" idle={result['idle_seconds']}s"
        if "idle_seconds" in result
        else ""
    )
    version_part = f" version={result['version']}" if result.get("version") else ""
    print(
        f"running pid={result['pid']} port={result['port']} uptime={result['uptime_seconds']}s"
        f"{idle_part} idle_timeout={result['idle_timeout_seconds']}s config={result['config_path']}{version_part}"
    )
    if result.get("config_error"):
        print(f"WARNING: config_error={result['config_error']}")
    for session in result["sessions"]:
        sudo = "on" if session["sudo_enabled"] else "off"
        env_part = (
            f"  env_file={session['env_file']}" if session.get("env_file") else ""
        )
        conn_part = (
            f"  {'connected' if session['connected'] else 'idle'}"
            if "connected" in session
            else ""
        )
        print(
            f"  {session['project_dir']}{env_part}  target={session['target']}  sudo={sudo}{conn_part}"
        )
    from ._git import read_git_commit
    from ._version import __version__

    has_version = isinstance(result.get("version"), str)
    daemon_ver = result.get("version") if has_version else None
    daemon_commit = (
        result.get("git_commit")
        if isinstance(result.get("git_commit"), str)
        else None
    )
    if (not has_version) or ((daemon_ver, daemon_commit) != (__version__, read_git_commit())):
        print(
            "WARNING: running daemon version/commit differs from installed code; "
            "run 'ghosthand daemon stop'"
        )


def _cmd_daemon(args: argparse.Namespace) -> int:
    if args.daemon_command == "run":
        from .daemon import main as run_daemon

        return run_daemon()
    if args.daemon_command == "start":
        result = request("daemon.status", start=True)
        if _wants_json(args):
            _print_json({"running": True, **result})
        else:
            _print_daemon_status(result)
        return 0
    result = _daemon_request(f"daemon.{args.daemon_command}")
    if _wants_json(args):
        _print_json({"running": False} if result is None else {"running": True, **result})
        return 0
    if result is None:
        print("daemon not running")
    elif args.daemon_command == "status":
        _print_daemon_status(result)
    elif args.daemon_command == "stop":
        print("daemon stopped")
    else:
        print(f"daemon reloaded: closed {result['closed_sessions']} session(s)")
    return 0


def _emit_report(args: argparse.Namespace, reports: list[dict[str, Any]]) -> None:
    if _wants_json(args):
        _print_json(reports[0] if len(reports) == 1 else reports)
    else:
        for report in reports:
            print(report["message"])


def _cmd_install(args: argparse.Namespace) -> int:
    from . import install as installer
    from . import skill

    global_skills = skill.global_skills_dir()
    if args.with_skill:
        # Fail on Skill conflicts before touching ~/.local/bin or the user PATH.
        skill.preflight_install(global_skills, force=args.force)
    reports = [installer.install()]
    if args.with_skill:
        reports.append(skill.install(global_skills, force=args.force))
    _emit_report(args, reports)
    return 0


def _cmd_uninstall(args: argparse.Namespace) -> int:
    from . import install as installer

    _emit_report(args, [installer.uninstall()])
    return 0


def _cmd_skill(args: argparse.Namespace) -> int:
    from . import skill

    if args.dir is not None:
        skills_dir = Path(args.dir).absolute()
    elif args.project is not None:
        skills_dir = skill.project_skills_dir(Path(args.project).absolute())
    else:
        skills_dir = skill.global_skills_dir()
    if args.skill_command == "install":
        report = skill.install(skills_dir, force=args.force)
    elif args.skill_command == "status":
        report = skill.status(skills_dir)
    else:
        report = skill.uninstall(skills_dir)
    _emit_report(args, [report])
    return 0


def _cmd_config(args: argparse.Namespace) -> int:
    from . import install

    if args.config_command == "path":
        info = install.config_path_info()
        if _wants_json(args):
            _print_json(info)
        else:
            print(info["path"])
        return 0
    result = install.open_user_config()
    if _wants_json(args):
        _print_json(result)
        return 0
    if result.get("created"):
        print(f"Created default config (sudo disabled): {result['path']}")
    print(f"Opened {result['path']}")
    return 0


def _cmd_version(args: argparse.Namespace) -> int:
    from . import update

    info = update.version_info()
    if _wants_json(args):
        _print_json(info)
        return 0
    print(f"{info['name']} {info['version']}")
    installer = f" (installer: {info['installer']})" if info.get("installer") else ""
    print(f"install_mode: {info['install_mode']}{installer}")
    if info.get("installed_version") is not None:
        print(f"installed_version: {info['installed_version']}")
    if info.get("source_dir"):
        print(f"source_dir: {info['source_dir']}")
    if info.get("git_commit"):
        print(f"git_commit: {info['git_commit']}")
    print(f"python: {info['python']} ({info['executable']})")
    if info.get("launcher"):
        print(f"launcher: {info['launcher']}")
    daemon = info["daemon"]
    if daemon.get("running"):
        ver = daemon.get("version") or "unknown"
        commit = daemon.get("git_commit")
        commit_part = f", git_commit={commit[:8]}" if isinstance(commit, str) else ""
        print(f"daemon: running (pid={daemon.get('pid')}, version={ver}{commit_part})")
        if daemon.get("mismatch"):
            print(
                "WARNING: running daemon version/commit differs from installed code; "
                "run 'ghosthand daemon stop'"
            )
    else:
        print("daemon: not running")
    return 0


def _cmd_update(args: argparse.Namespace) -> int:
    if args.force and (args.check or args.no_skill):
        raise ClientError(
            "INVALID_ARGUMENT",
            "--force cannot be combined with --check or --no-skill",
        )
    from . import update

    result = update.run_update(
        check=args.check,
        with_skill=args.with_skill,
        no_skill=args.no_skill,
        force=args.force,
    )
    if _wants_json(args):
        _print_json(result)
        return 0
    if result.get("check"):
        print(
            f"status={result['status']} ancestry={result['ancestry']} "
            f"branch={result['branch'] or 'detached'} dirty={str(result['dirty']).lower()}"
        )
        print(f"current_sha={result['current_sha']}")
        print(f"target_sha={result['target_sha']}")
        if result.get("blockers"):
            print(f"blockers={','.join(result['blockers'])}")
        return 0
    if result["status"] == "up_to_date":
        print(
            f"ghosthand {result['new_version']} is already up to date "
            f"({result['new_commit'][:8]})"
        )
    else:
        print(
            f"Updated ghosthand: {result['old_version']} ({result['old_commit'][:8]}) "
            f"-> {result['new_version']} ({result['new_commit'][:8]})"
        )
        if result.get("daemon_stopped"):
            print(
                "Stopped background daemon (it will restart automatically on the next command)."
            )
    skill_info = result.get("skill")
    if isinstance(skill_info, dict):
        if skill_info.get("warning"):
            print(f"WARNING: {skill_info['warning']}")
        elif skill_info.get("status") not in (None, "not_installed"):
            print(skill_info["message"])
    if result.get("template_changed"):
        print(
            "Note: Skill templates (SKILL.md / REFERENCE.md) changed; sync project-level Skills with "
            "`ghosthand skill install --project .` in each project directory."
        )
    return 0


def build_parser() -> argparse.ArgumentParser:
    # Shared options with SUPPRESS defaults so they work before or after the subcommand
    # without a subparser resetting a value given earlier.
    json_only = _ArgumentParser(add_help=False)
    json_only.add_argument(
        "--json",
        action="store_true",
        default=argparse.SUPPRESS,
        help="print the raw structured JSON result",
    )
    common = _ArgumentParser(add_help=False, parents=[json_only])
    common.add_argument(
        "-C",
        "--project-dir",
        metavar="DIR",
        default=argparse.SUPPRESS,
        help="local project directory; .ghosthand.env is searched upward from it (default: .; mutually exclusive with --env-file)",
    )
    common.add_argument(
        "--env-file",
        metavar="PATH",
        default=argparse.SUPPRESS,
        help="explicit dotenv config file to load (reads only this file without .env merge; mutually exclusive with -C/--project-dir)",
    )
    parser = _ArgumentParser(
        prog="ghosthand",
        parents=[common],
        description="Operate a remote SSH / local WSL project configured by .ghosthand.env "
        "through a background session daemon.",
        epilog="Run `ghosthand <command> --help` for command options.",
    )
    parser.add_argument(
        "-V",
        "--version",
        action="store_true",
        default=argparse.SUPPRESS,
        help="print ghosthand version and exit",
    )
    commands = parser.add_subparsers(dest="subcommand", required=True, metavar="<command>")

    def add(
        group: Any,
        name: str,
        summary: str,
        handler: Callable[[argparse.Namespace], int] | None = None,
        *,
        project: bool = True,
    ) -> argparse.ArgumentParser:
        sub = group.add_parser(
            name,
            parents=[common if project else json_only],
            help=summary,
            description=summary,
        )
        sub.set_defaults(_project_command=project)
        if handler is not None:
            sub.set_defaults(handler=handler)
        return sub

    def add_command_input(sub: argparse.ArgumentParser) -> None:
        mode = sub.add_mutually_exclusive_group()
        mode.add_argument(
            "--stdin",
            action="store_true",
            help="read the shell command from stdin (pure ASCII or PowerShell 7 `pwsh` can pipe directly; use --stdin-b64 for non-ASCII in Windows PowerShell 5.1)",
        )
        mode.add_argument(
            "--stdin-b64",
            action="store_true",
            help="read an ASCII Base64-encoded UTF-8 shell command from stdin",
        )
        mode.add_argument(
            "--command-b64",
            metavar="BASE64",
            help="inline ASCII Base64-encoded UTF-8 shell command",
        )
        mode.add_argument(
            "--from-file",
            dest="from_file",
            metavar="LOCAL_PATH",
            help="read the shell command/script from a local UTF-8 file",
        )
        mode.add_argument(
            "--argv",
            action="store_true",
            help="POSIX-quote trailing words as an argv vector (even a single word)",
        )
        mode.add_argument(
            "--shell",
            action="store_true",
            help="join trailing words with spaces for remote shell parsing",
        )
        sub.add_argument(
            "--cwd",
            default=".",
            help="remote working directory: relative to REMOTE_PROJECT_ROOT or an absolute POSIX path unless restricted by config (default: .)",
        )
        sub.add_argument(
            "command",
            nargs=argparse.REMAINDER,
            help="command (put options before it; 1 word runs as a shell string, 2+ words are POSIX-quoted as argv unless --shell is set)",
        )

    def add_skill_scope(sub: argparse.ArgumentParser) -> None:
        scope = sub.add_mutually_exclusive_group()
        scope.add_argument(
            "-g",
            "--global",
            dest="global_scope",
            action="store_true",
            help="~/.agents/skills (default)",
        )
        scope.add_argument(
            "--project",
            nargs="?",
            const=".",
            metavar="DIR",
            help="<DIR>/.agents/skills (default DIR: .)",
        )
        scope.add_argument(
            "--dir",
            metavar="PATH",
            help="custom skills directory: <PATH>/ghosthand/ (SKILL.md + REFERENCE.md)",
        )

    add(
        commands,
        "info",
        "Show remote host, user, root, and toolchain overview",
        _cmd_info,
    )

    sub = add(commands, "ls", "List a remote directory", _cmd_ls)
    sub.add_argument(
        "path",
        nargs="?",
        default=".",
        help="remote directory: relative to REMOTE_PROJECT_ROOT or an absolute POSIX path unless restricted by config (default: .)",
    )
    sub.add_argument(
        "--max-entries",
        type=int,
        default=100,
        help="maximum entries to return, 1-500 (default: 100)",
    )

    sub = add(
        commands,
        "stat",
        "Show metadata (and optional SHA-256) for a remote path",
        _cmd_stat,
    )
    sub.add_argument(
        "path",
        help="remote path: relative to REMOTE_PROJECT_ROOT or an absolute POSIX path unless restricted by config",
    )
    sub.add_argument(
        "--no-sha256",
        action="store_true",
        help="skip computing SHA-256 for regular files",
    )

    sub = add(commands, "search", "Search text with rg / git grep", _cmd_search)
    sub.add_argument(
        "-e",
        "--pattern",
        dest="pattern_opt",
        metavar="PATTERN",
        default=None,
        help="literal text (or regex with -E/--regex) to search for (use for leading-dash patterns)",
    )
    sub.add_argument(
        "pattern",
        nargs="?",
        default=None,
        help="literal text (or regex with -E/--regex) to search for (omit when using -e/--pattern)",
    )
    sub.add_argument(
        "sub_paths",
        nargs="*",
        metavar="sub_path",
        help="zero or more remote files or directories to search within (default: .)",
    )
    sub.add_argument(
        "--max-results", type=int, default=50, help="maximum matches to return (default: 50)"
    )
    sub.add_argument(
        "--include-hidden",
        action="store_true",
        help="include hidden files and directories (auto-enabled when sub_path is hidden)",
    )
    sub.add_argument(
        "-E",
        "--regex",
        action="store_true",
        help="interpret pattern as a regular expression",
    )
    sub.add_argument(
        "-i",
        "--ignore-case",
        action="store_true",
        help="case-insensitive search",
    )
    sub.add_argument(
        "-g",
        "--glob",
        dest="globs",
        action="append",
        metavar="GLOB",
        help="filter files by glob pattern; repeatable, prefix with ! to exclude",
    )

    sub = add(
        commands,
        "read",
        "Read one or more UTF-8 files (line range with full-file sha256), or the tail of a single file",
        _cmd_read,
    )
    sub.add_argument(
        "paths",
        nargs="+",
        metavar="path",
        help="remote file path(s): relative to REMOTE_PROJECT_ROOT or absolute POSIX path(s) unless restricted by config (up to 20 files per batch)",
    )
    sub.add_argument(
        "--start-line",
        type=int,
        default=None,
        help="1-based start line inclusive (default: 1; mutually exclusive with --tail-lines/--tail-bytes)",
    )
    sub.add_argument(
        "--end-line",
        type=int,
        default=None,
        help="end line inclusive (default: start_line + 199; mutually exclusive with --tail-lines/--tail-bytes)",
    )
    sub.add_argument(
        "--max-chars",
        type=int,
        default=None,
        metavar="N",
        help="character budget >= 100 for single-file or multi-file reads (default: SSH_MAX_OUTPUT_CHARS, default 12000; explicit override up to max(SSH_MAX_OUTPUT_CHARS, 200000), clamped with notice if exceeded)",
    )
    sub.add_argument(
        "--tail-lines",
        type=int,
        default=None,
        metavar="N",
        help="read the last N lines of a single file (bypasses 32 MiB limit; mutually exclusive with --tail-bytes/--start-line/--end-line/-n)",
    )
    sub.add_argument(
        "--tail-bytes",
        type=int,
        default=None,
        metavar="N",
        help="read the last N bytes of a single file, up to 4 MiB (bypasses 32 MiB limit; mutually exclusive with --tail-lines/--start-line/--end-line/-n)",
    )
    sub.add_argument(
        "-n",
        "--line-numbers",
        action="store_true",
        help="prefix each line with its 1-based line number (text output; line-range mode only)",
    )

    sub = add(commands, "write", "Atomically write a whole UTF-8 file", _cmd_write)
    sub.add_argument(
        "path",
        help="remote file path: relative to REMOTE_PROJECT_ROOT or an absolute POSIX path unless restricted by config",
    )
    source = sub.add_mutually_exclusive_group(required=True)
    source.add_argument("--stdin", action="store_true", help="read content from stdin")
    source.add_argument(
        "--stdin-b64",
        action="store_true",
        help="read ASCII Base64-encoded UTF-8 content from stdin (exact bytes)",
    )
    source.add_argument("--from-file", metavar="LOCAL_PATH", help="read content from a local file")
    source.add_argument("--content", metavar="TEXT", help="inline content (short text only)")
    guard = sub.add_mutually_exclusive_group()
    guard.add_argument("--sha256", help="expected current sha256 (optimistic lock)")
    guard.add_argument("--create-only", action="store_true", help="fail if the file exists")

    sub = add(commands, "patch", "Apply exact unique text replacements", _cmd_patch)
    sub.add_argument(
        "path",
        help="remote file path: relative to REMOTE_PROJECT_ROOT or an absolute POSIX path unless restricted by config",
    )
    sub.add_argument("--sha256", required=True, help="current sha256 from `ghosthand read`")
    edits = sub.add_mutually_exclusive_group(required=True)
    edits.add_argument(
        "--stdin",
        action="store_true",
        help="read a JSON edits array (or unified diff with --unified) from stdin",
    )
    edits.add_argument(
        "--stdin-b64",
        action="store_true",
        help="read an ASCII Base64-encoded UTF-8 JSON edits array (or unified diff with --unified) from stdin",
    )
    edits.add_argument(
        "--edits-file",
        metavar="LOCAL_PATH",
        help="read a JSON edits array (or unified diff with --unified) from a local file",
    )
    edits.add_argument(
        "--old",
        metavar="TEXT",
        help="single edit: exact text to replace (with --new, --new-b64, or --delete)",
    )
    edits.add_argument(
        "--old-b64",
        metavar="BASE64",
        help="single edit: inline ASCII Base64-encoded UTF-8 exact text to replace (with --new, --new-b64, or --delete)",
    )
    replacement = sub.add_mutually_exclusive_group()
    replacement.add_argument("--new", metavar="TEXT", help="single edit: replacement text")
    replacement.add_argument(
        "--new-b64",
        metavar="BASE64",
        help="single edit: inline ASCII Base64-encoded UTF-8 replacement text",
    )
    replacement.add_argument(
        "--delete",
        action="store_true",
        help="single edit: delete --old/--old-b64 text (equivalent to --new '')",
    )
    sub.add_argument(
        "--unified",
        action="store_true",
        help="parse --stdin/--stdin-b64/--edits-file input as a single-file unified diff instead of JSON (normalizes input CRLF to LF and matches LF remote files; for remote CRLF files, use JSON edits or --old-b64/--new-b64)",
    )

    sub = add(
        commands,
        "pull",
        "Download a remote file atomically to local disk",
        _cmd_pull,
    )
    sub.add_argument(
        "remote_path",
        help="remote file path: relative to REMOTE_PROJECT_ROOT or an absolute POSIX path unless restricted by config",
    )
    sub.add_argument(
        "local_path",
        nargs="?",
        default=None,
        help="local file or directory destination (default: current directory)",
    )
    sub.add_argument(
        "--force",
        action="store_true",
        help="overwrite an existing local destination file",
    )
    pull_progress = sub.add_mutually_exclusive_group()
    pull_progress.add_argument(
        "--progress",
        action="store_true",
        help="always print periodic progress heartbeats to stderr (text mode)",
    )
    pull_progress.add_argument(
        "--no-progress",
        action="store_true",
        help="suppress progress heartbeats on stderr",
    )

    sub = add(
        commands,
        "push",
        "Upload a local file atomically to the remote project",
        _cmd_push,
    )
    sub.add_argument("local_path", help="local source file path")
    sub.add_argument(
        "remote_path",
        help="remote file path: relative to REMOTE_PROJECT_ROOT or an absolute POSIX path unless restricted by config",
    )
    push_guard = sub.add_mutually_exclusive_group()
    push_guard.add_argument("--sha256", help="expected current sha256 (optimistic lock)")
    push_guard.add_argument(
        "--create-only", action="store_true", help="fail if the file exists"
    )
    push_guard.add_argument(
        "--force",
        dest="force",
        action="store_true",
        help="explicitly overwrite an existing remote regular file (default behavior; mutually exclusive with --sha256 and --create-only)",
    )
    sub.add_argument(
        "--mode",
        metavar="OCTAL",
        default=None,
        help="explicit remote file permissions in octal, e.g. 0644 or 755",
    )
    push_progress = sub.add_mutually_exclusive_group()
    push_progress.add_argument(
        "--progress",
        action="store_true",
        help="always print periodic progress heartbeats to stderr (text mode)",
    )
    push_progress.add_argument(
        "--no-progress",
        action="store_true",
        help="suppress progress heartbeats on stderr",
    )

    sub = add(
        commands,
        "sync",
        "Incrementally sync a local directory to a remote directory",
        _cmd_sync,
    )
    sub.description = (
        "Incrementally sync a local directory to a remote directory in three guaranteed phases: "
        "created -> updated -> deleted (new files are atomically committed before existing files "
        "are overwritten, and obsolete files are deleted last, except case-colliding obsolete "
        "filenames removed pre-upload when --delete is enabled)."
    )
    sub.add_argument("local_dir", help="local source directory path")
    sub.add_argument(
        "remote_dir",
        help="remote destination directory: relative to REMOTE_PROJECT_ROOT or an absolute POSIX path unless restricted by config",
    )
    sub.add_argument(
        "--delete",
        action="store_true",
        help="delete remote files not present locally (excluded patterns are preserved)",
    )
    sub.add_argument(
        "--dry-run",
        action="store_true",
        help="preview planned changes without modifying remote files",
    )
    sub.add_argument(
        "--exclude",
        dest="excludes",
        action="append",
        metavar="GLOB",
        default=None,
        help="exclude files/directories matching GLOB (repeatable, e.g. '*.map', 'node_modules')",
    )
    sub.add_argument(
        "--chown",
        metavar="OWNER",
        default=None,
        help="change ownership of synced files/directories (USER, USER:GROUP, USER:, or :GROUP; never follows symlinks)",
    )
    sub.add_argument(
        "--mode",
        metavar="OCTAL",
        default=None,
        help="explicit remote permissions in octal for uploaded files, e.g. 0644 or 755",
    )
    sub.add_argument(
        "--concurrency",
        type=int,
        metavar="N",
        default=4,
        help="bounded SFTP fallback and delete concurrency, range 1..16 (default: 4)",
    )
    sync_progress = sub.add_mutually_exclusive_group()
    sync_progress.add_argument(
        "--progress",
        action="store_true",
        help="always print periodic progress heartbeats to stderr (text mode)",
    )
    sync_progress.add_argument(
        "--no-progress",
        action="store_true",
        help="suppress progress heartbeats on stderr",
    )

    sub = add(commands, "exec", "Run a non-interactive shell command", _cmd_exec)
    sub.epilog = (
        "PowerShell tip: pure ASCII commands (including $, {{...}}, quotes, pipes) and PowerShell 7 "
        "(`pwsh`) can pipe directly via --stdin; use --stdin-b64 or --command-b64 for non-ASCII "
        "commands in Windows PowerShell 5.1. To feed stdin data into a command (e.g. `python3 -`), "
        "use --input-stdin-b64, --input-stdin, --input-file, or --input."
    )
    sub.add_argument("--timeout", type=int, default=30, help="seconds (default: 30)")
    sub.add_argument(
        "--max-output-chars",
        type=int,
        default=None,
        help="per-stream preview cap >= 100 (default: SSH_MAX_OUTPUT_CHARS, default 12000; explicit override up to max(SSH_MAX_OUTPUT_CHARS, 200000), clamped with notice if exceeded)",
    )
    sub.add_argument(
        "--merge-stderr",
        action="store_true",
        help="merge remote stderr into stdout chronologically (2>&1)",
    )
    stdin_input = sub.add_mutually_exclusive_group()
    stdin_input.add_argument(
        "--input",
        dest="input_text",
        metavar="TEXT",
        default=None,
        help="inline UTF-8 stdin data for the remote command",
    )
    stdin_input.add_argument(
        "--input-stdin",
        action="store_true",
        help="read UTF-8 stdin data for the remote command from local stdin",
    )
    stdin_input.add_argument(
        "--input-stdin-b64",
        action="store_true",
        help="read ASCII Base64-encoded UTF-8 stdin data for the remote command from local stdin (exact bytes)",
    )
    stdin_input.add_argument(
        "--input-file",
        metavar="LOCAL_PATH",
        default=None,
        help="read UTF-8 stdin data for the remote command from a local file",
    )
    add_command_input(sub)

    sub = add(commands, "output", "Page through truncated exec output", _cmd_output)
    sub.add_argument("output_id", help="output_id returned by a truncated exec call")
    sub.add_argument(
        "--stream",
        choices=("stdout", "stderr"),
        default="stdout",
        help="stream to read: stdout or stderr (default: stdout)",
    )
    sub.add_argument(
        "--offset", type=int, default=0, help="character offset into cached output (default: 0)"
    )
    sub.add_argument(
        "--length",
        type=int,
        help="maximum characters to return per page (default: min(8000, SSH_MAX_OUTPUT_CHARS), default 8000; explicit override up to max(SSH_MAX_OUTPUT_CHARS, 200000), clamped with notice if exceeded)",
    )
    sub.add_argument(
        "--omitted-only",
        action="store_true",
        help="read only the omitted middle range without repeating the displayed head/tail",
    )

    job = add(commands, "job", "Manage persistent background jobs")
    jobs = job.add_subparsers(dest="job_command", required=True, metavar="<action>")
    add_command_input(add(jobs, "start", "Start a background job (never retried)", _cmd_job_start))
    sub = add(jobs, "status", "Show job state and log page", _cmd_job_status)
    sub.add_argument("job_id", help="32-hex job ID returned by job start/list")
    sub.add_argument(
        "--offset",
        type=int,
        default=None,
        help="character offset into the redacted log (default: 0; mutually exclusive with --tail-lines)",
    )
    sub.add_argument(
        "--length",
        type=int,
        default=None,
        help="maximum characters to return per page (default: min(8000, SSH_MAX_OUTPUT_CHARS), default 8000; explicit override up to max(SSH_MAX_OUTPUT_CHARS, 200000), clamped with notice if exceeded; mutually exclusive with --tail-lines)",
    )
    sub.add_argument(
        "--tail-lines",
        type=int,
        metavar="N",
        help="show only the last N log lines (mutually exclusive with --offset/--length)",
    )
    sub = add(jobs, "kill", "Terminate a job's process group", _cmd_job_kill)
    sub.add_argument("job_id", help="32-hex job ID to terminate")
    sub = add(jobs, "list", "List background jobs for the current project", _cmd_job_list)
    sub.add_argument(
        "--state",
        choices=("all", "running", "finished"),
        default="all",
        help="filter by job state (default: all)",
    )
    sub.add_argument(
        "--max-results",
        type=int,
        default=50,
        help="maximum jobs to return, 1-500 (default: 50)",
    )
    sub = add(
        jobs,
        "prune",
        "Remove finished background job records (default: keep newest 20; running jobs are never deleted)",
        _cmd_job_prune,
    )
    sub.add_argument(
        "--keep",
        type=int,
        metavar="N",
        help="keep at most the newest N finished jobs (default: 20 when --older-than-days is unset)",
    )
    sub.add_argument(
        "--older-than-days",
        type=float,
        metavar="DAYS",
        help="remove finished jobs older than DAYS days",
    )
    sub.add_argument(
        "--all",
        dest="prune_all",
        action="store_true",
        help="remove all finished jobs (mutually exclusive with --keep/--older-than-days; running jobs are never deleted)",
    )

    sub = add(commands, "sudo", "Run one command as root after desktop approval", _cmd_sudo)
    sub.add_argument(
        "--cwd",
        default=".",
        help="remote working directory: relative to REMOTE_PROJECT_ROOT or an absolute POSIX path unless restricted by config (default: .)",
    )
    sub.add_argument("--timeout", type=int, default=30, help="seconds (default: 30)")
    sub.add_argument("argv", nargs=argparse.REMAINDER, help="-- /abs/path [args...]")

    # Dispatched before argparse in main(); registered here so it appears in --help.
    commands.add_parser(
        "init",
        add_help=False,
        help="Initialize .ghosthand.env (and optional AGENTS.md/.gitignore; see `ghosthand init --help`)",
    )

    daemon = add(
        commands,
        "daemon",
        "Inspect or control the background daemon",
        _cmd_daemon,
        project=False,
    )
    daemon.add_argument(
        "daemon_command",
        choices=("start", "status", "stop", "reload", "run"),
        help="start: ensure background daemon is running; "
        "status: show daemon and sessions; stop: shut down daemon; "
        "reload: reload config.toml and close sessions; run: run daemon in foreground",
    )

    sub = add(
        commands,
        "install",
        "Put the ghosthand launcher on the user PATH",
        _cmd_install,
        project=False,
    )
    sub.add_argument("--with-skill", action="store_true", help="also install the global Skill")
    sub.add_argument("--force", action="store_true", help="overwrite a modified global Skill")
    add(
        commands,
        "uninstall",
        "Stop the daemon and remove the global launcher",
        _cmd_uninstall,
        project=False,
    )

    skill_parser = add(
        commands,
        "skill",
        "Manage the ghosthand Agent Skill",
        project=False,
    )
    skill_commands = skill_parser.add_subparsers(
        dest="skill_command", required=True, metavar="<action>"
    )
    skill_install = add(
        skill_commands,
        "install",
        "Install or update the ghosthand Skill",
        _cmd_skill,
        project=False,
    )
    add_skill_scope(skill_install)
    skill_install.add_argument(
        "--force", action="store_true", help="overwrite a modified Skill on install"
    )
    skill_status = add(
        skill_commands,
        "status",
        "Check whether the ghosthand Skill is installed and up to date",
        _cmd_skill,
        project=False,
    )
    add_skill_scope(skill_status)
    skill_uninstall = add(
        skill_commands,
        "uninstall",
        "Remove the installed ghosthand Skill",
        _cmd_skill,
        project=False,
    )
    add_skill_scope(skill_uninstall)

    config_parser = add(
        commands,
        "config",
        "Locate or open user-level config.toml for manual editing",
        project=False,
    )
    config_commands = config_parser.add_subparsers(
        dest="config_command", required=True, metavar="<action>"
    )
    add(
        config_commands,
        "path",
        "Print the resolved path to user-level config.toml",
        _cmd_config,
        project=False,
    )
    add(
        config_commands,
        "open",
        "Create default config.toml if missing and open it in an editor",
        _cmd_config,
        project=False,
    )

    add(
        commands,
        "version",
        "Show version, installation details, and daemon status",
        _cmd_version,
        project=False,
    )
    update_parser = add(
        commands,
        "update",
        "Check for or apply a fast-forward update (editable Git install)",
        _cmd_update,
        project=False,
    )
    update_parser.add_argument(
        "--check",
        action="store_true",
        help="read-only check against origin/main without fetching or modifying files",
    )
    update_skill_mode = update_parser.add_mutually_exclusive_group()
    update_skill_mode.add_argument(
        "--with-skill",
        action="store_true",
        help="install the global Skill if missing (and sync if already installed)",
    )
    update_skill_mode.add_argument(
        "--no-skill",
        action="store_true",
        help="skip global Skill synchronization after update",
    )
    update_parser.add_argument(
        "--force",
        action="store_true",
        help="overwrite a locally modified global Skill (cannot combine with --check or --no-skill)",
    )
    return parser


def _skip_global_options(argv: list[str]) -> list[str]:
    index = 0
    while index < len(argv):
        token = argv[index]
        if token in ("-C", "--project-dir", "--env-file"):
            index += 2
        elif (
            token == "--json"
            or token.startswith(("--project-dir=", "--env-file="))
            or (token.startswith("-C") and len(token) > 2)
        ):
            index += 1
        else:
            break
    return argv[index:]


def _normalize_dash_values(arguments: list[str]) -> list[str]:
    """Allow leading-dash values after -e/--pattern/-g/--glob/--old/--new/--content/--input without requiring `=`."""
    rest = _skip_global_options(arguments)
    if not rest or rest[0] not in _VALUE_OPTIONS_BY_CMD:
        return arguments
    cmd = rest[0]
    value_opts, known_opts = _VALUE_OPTIONS_BY_CMD[cmd]
    start = len(arguments) - len(rest) + 1
    out = list(arguments[:start])
    index = start
    while index < len(arguments):
        token = arguments[index]
        if token == "--":
            out.extend(arguments[index:])
            break
        if token in value_opts and index + 1 < len(arguments):
            nxt = arguments[index + 1]
            opt_name = nxt.split("=", 1)[0]
            if (
                nxt.startswith("-")
                and nxt != "--"
                and opt_name not in known_opts
                and not (nxt.startswith("-C") and len(nxt) > 2)
            ):
                out.append(f"{token}={nxt}")
                index += 2
                continue
            if cmd == "exec" and not nxt.startswith("-"):
                out.extend((token, nxt))
                index += 2
                continue
        if cmd == "exec":
            # Stop before the REMAINDER command so flags inside the remote command are never rewritten.
            if token in _EXEC_VALUE_OPTIONS and token not in value_opts:
                if index + 1 < len(arguments):
                    out.extend((token, arguments[index + 1]))
                    index += 2
                    continue
                out.append(token)
                index += 1
                continue
            opt_name = token.split("=", 1)[0]
            if (
                token in known_opts
                or opt_name in _EXEC_VALUE_OPTIONS
                or (token.startswith("-C") and len(token) > 2)
            ):
                out.append(token)
                index += 1
                continue
            out.extend(arguments[index:])
            break
        out.append(token)
        index += 1
    if cmd == "search":
        # Allow intermixed recognized search flags between pattern and sub_paths (e.g. `search pat -i src`).
        opt_tokens: list[str] = []
        pos_tokens: list[str] = []
        idx = start
        while idx < len(out):
            tok = out[idx]
            if tok == "--":
                pos_tokens.extend(out[idx:])
                break
            if tok in _SEARCH_VALUE_OPTIONS:
                opt_tokens.append(tok)
                if idx + 1 < len(out):
                    opt_tokens.append(out[idx + 1])
                    idx += 2
                    continue
                idx += 1
                continue
            opt_name = tok.split("=", 1)[0]
            if (
                tok in _SEARCH_FLAG_OPTIONS
                or opt_name in _SEARCH_VALUE_OPTIONS
                or (tok.startswith(("-C", "-e", "-g")) and len(tok) > 2)
                or (
                    tok.startswith("-")
                    and not tok.startswith("--")
                    and len(tok) > 2
                    and set(tok[1:]) <= {"E", "i"}
                )
            ):
                opt_tokens.append(tok)
                idx += 1
                continue
            pos_tokens.append(tok)
            idx += 1
        return [*out[:start], *opt_tokens, *pos_tokens]
    return out


def _format_error_details(exc: ClientError) -> list[str]:
    details = exc.details
    if not details:
        return []
    message = str(exc)
    meta: list[str] = []
    if "current_sha256" in details:
        current = details["current_sha256"]
        meta.append(f"current_sha256={'missing' if current is None else current}")
    fields = details.get("fields")
    if isinstance(fields, list) and fields:
        meta.append(f"fields={','.join(str(field) for field in fields)}")
    for key in ("path", "cwd"):
        value = details.get(key)
        if isinstance(value, str) and value and value not in message:
            meta.append(f"{key}={value}")
    if exc.error_code in _TARGET_ERROR_CODES:
        target = details.get("target")
        if isinstance(target, str) and target and target not in message:
            meta.append(f"target={target}")
    process_state = details.get("process_state")
    if isinstance(process_state, str) and process_state:
        meta.append(f"process_state={process_state}")
    lines: list[str] = []
    if meta:
        lines.append(f"[{' '.join(meta)}]")
    for stream_name in ("stdout", "stderr"):
        text = details.get(stream_name)
        if isinstance(text, str) and text:
            lines.append(f"--- partial {stream_name} ---")
            lines.append(text.rstrip("\r\n"))
    recovery = details.get("recovery")
    if isinstance(recovery, str) and recovery and recovery not in message:
        lines.append(f"Recovery: {recovery}")
    return lines


def _fail(args: argparse.Namespace | None, exc: ClientError) -> int:
    if args is not None and _wants_json(args):
        _print_json(exc.payload(), stream=sys.stderr)
    else:
        print(f"ERROR [{exc.error_code}]: {exc}", file=sys.stderr)
        for line in _format_error_details(exc):
            print(line, file=sys.stderr)
    return 1


def main(argv: Sequence[str] | None = None) -> int:
    """Console entry point for `ghosthand`."""
    arguments = list(sys.argv[1:] if argv is None else argv)
    for stream in (sys.stdout, sys.stderr):
        # Remote text may not fit a legacy console/pipe code page; preserve remote LF without Windows CRLF translation.
        if isinstance(stream, io.TextIOWrapper):
            stream.reconfigure(errors="backslashreplace", newline="\n")
    rest = _skip_global_options(arguments)
    if rest[:1] in (["-V"], ["--version"]):
        prefix = arguments[: len(arguments) - len(rest)]
        trailing = rest[1:]
        wants_json = "--json" in prefix or "--json" in trailing
        json_ns = argparse.Namespace(json=wants_json)
        has_project_dir = any(
            tok in ("-C", "--project-dir")
            or tok.startswith("--project-dir=")
            or (tok.startswith("-C") and len(tok) > 2)
            for tok in (*prefix, *trailing)
        )
        has_env_file = any(
            tok == "--env-file" or tok.startswith("--env-file=")
            for tok in (*prefix, *trailing)
        )
        if has_project_dir or has_env_file or any(tok != "--json" for tok in prefix):
            if has_project_dir and has_env_file:
                flag_label = "-C/--project-dir and --env-file are"
            elif has_env_file:
                flag_label = "--env-file is"
            else:
                flag_label = "-C/--project-dir is"
            return _fail(
                json_ns,
                ClientError(
                    "INVALID_ARGUMENT",
                    f"{flag_label} not supported with `-V/--version`",
                ),
            )
        extras = [tok for tok in trailing if tok != "--json"]
        if extras:
            return _fail(
                json_ns,
                ClientError(
                    "INVALID_ARGUMENT",
                    f"Unexpected argument(s) after `{rest[0]}`: {' '.join(extras)}",
                ),
            )
        from ._version import __version__

        if wants_json:
            _print_json({"name": "ghosthand", "version": __version__})
        else:
            print(f"ghosthand {__version__}")
        return 0
    if rest[:1] == ["init"]:
        if arguments[:1] != ["init"]:
            # init has its own target_dir; silently ignoring -C would write into cwd.
            return _fail(
                None,
                ClientError(
                    "INVALID_ARGUMENT",
                    "Global options are not supported with init; "
                    "use `ghosthand init <ssh|wsl> [target_dir]`",
                ),
            )
        from .init import main as init_main

        return init_main(rest[1:], prog="ghosthand init")
    try:
        args = build_parser().parse_args(_normalize_dash_values(arguments))
    except SystemExit as exc:
        return exc.code if isinstance(exc.code, int) else 1
    if not getattr(args, "_project_command", True):
        if hasattr(args, "project_dir") and hasattr(args, "env_file"):
            return _fail(
                args,
                ClientError(
                    "INVALID_ARGUMENT",
                    f"-C/--project-dir and --env-file are not supported with `{args.subcommand}`",
                ),
            )
        if hasattr(args, "project_dir"):
            return _fail(
                args,
                ClientError(
                    "INVALID_ARGUMENT",
                    f"-C/--project-dir is not supported with `{args.subcommand}`",
                ),
            )
        if hasattr(args, "env_file"):
            return _fail(
                args,
                ClientError(
                    "INVALID_ARGUMENT",
                    f"--env-file is not supported with `{args.subcommand}`",
                ),
            )
    if hasattr(args, "project_dir") and hasattr(args, "env_file"):
        return _fail(
            args,
            ClientError(
                "INVALID_ARGUMENT",
                "-C/--project-dir and --env-file cannot be combined",
            ),
        )
    try:
        return args.handler(args)
    except ClientError as exc:
        return _fail(args, exc)
    except KeyboardInterrupt:
        return 130


if __name__ == "__main__":
    raise SystemExit(main())
