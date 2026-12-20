"""FastMCP server wiring, strict argument validation, and structured error/summary formatting."""

from __future__ import annotations

import json
import re
import types
from collections.abc import Callable
from contextlib import asynccontextmanager
from typing import Annotated, Any, Union, get_args, get_origin

from mcp.server.fastmcp import FastMCP
from mcp.server.fastmcp.exceptions import ToolError
from mcp.server.fastmcp.tools import Tool
from mcp.server.fastmcp.utilities.func_metadata import FuncMetadata
from mcp.types import CallToolResult, TextContent
from pydantic import ValidationError

from .errors import GhosthandError
from .project import SSHProject

TOOL_DESCRIPTIONS = {
    "ssh_sudo_exec": (
        "Run one remote command as root. Pass argv as an argument array whose first item "
        "is the absolute path to the executable. Only this tool requires the MCP server "
        "process to run on Windows with an interactive desktop. A server process running "
        "on Linux or WSL cannot display the approval window. Each approval covers one "
        "command. Ask the user to review the command in the local Windows approval window "
        "and enter their password only there. Never include the password in chat, tool "
        "arguments, or the command. If the result reports process_state=unknown, run a "
        "read-only check of the remote state before deciding whether to retry. Never "
        "retry automatically."
    ),
}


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


def _summarize_result(name: str, payload: dict[str, Any]) -> str:
    # Compact single-line text summary used when SSH_MCP_COMPAT_FULL_CONTENT is disabled.
    if name == "ssh_info":
        uid = "-" if payload.get("uid") is None else payload["uid"]
        sudo_state = "on" if payload.get("sudo_enabled") else "off"
        target = _sanitize_display(str(payload["target"]))
        transport = _sanitize_display(str(payload["transport"]))
        mode_part = (
            f"mode={_sanitize_display(str(payload['mode']))} "
            if payload.get("mode")
            else ""
        )
        root = _sanitize_display(str(payload["root"]))
        user = _sanitize_display(str(payload["user"]))
        os_text = _sanitize_display(str(payload["os"] or "-"))
        return (
            f"target={target} transport={transport} {mode_part}"
            f"root={root} root_writable={payload['root_writable']} "
            f"user={user} uid={uid} "
            f"os={os_text} sudo={sudo_state}"
        )
    if name in ("ssh_exec", "ssh_sudo_exec"):
        extras: list[str] = []
        if "error_code" in payload:
            extras.append(f"error_code={payload['error_code']}")
        if payload.get("stdout_truncated"):
            extras.append("stdout_truncated=true")
        if payload.get("stderr_truncated"):
            extras.append("stderr_truncated=true")
        if payload.get("output_limit_clamped_from") is not None:
            extras.append(
                f"output_limit={payload.get('output_limit')}(clamped_from={payload['output_limit_clamped_from']})"
            )
        if "output_id" in payload:
            extras.append(f"output_id={payload['output_id']}")
        suffix = "".join(f" {item}" for item in extras)
        return (
            f"target={payload['target']} cwd={payload['cwd']} "
            f"exit_code={payload['exit_code']} process_state={payload['process_state']} "
            f"timed_out={payload['timed_out']} duration_ms={payload['duration_ms']}{suffix}"
        )
    if name == "ssh_job_list":
        return (
            f"target={payload['target']} jobs={len(payload['jobs'])} "
            f"total_jobs={payload['total_jobs']} truncated={payload['truncated']}"
        )
    if name == "ssh_job_prune":
        return (
            f"target={payload['target']} pruned_count={payload['pruned_count']} "
            f"kept_count={payload['kept_count']} running_count={payload['running_count']} "
            f"freed_bytes={payload['freed_bytes']}"
        )
    if name == "ssh_job_status":
        clamp_part = (
            f" page_limit={payload.get('page_limit')}(clamped_from={payload['length_clamped_from']})"
            if payload.get("length_clamped_from") is not None
            else ""
        )
        return (
            f"target={payload['target']} job_id={payload['job_id']} "
            f"state={payload['state']} exit_code={payload['exit_code']} "
            f"next_offset={payload['next_offset']} available_chars={payload['available_chars']} "
            f"log_truncated={payload['log_truncated']}{clamp_part}"
        )
    if name.startswith("ssh_job_"):
        return (
            f"target={payload['target']} job_id={payload['job_id']} "
            f"state={payload['state']} exit_code={payload['exit_code']}"
        )
    if name == "ssh_output":
        clamp_part = (
            f" page_limit={payload.get('page_limit')}(clamped_from={payload['length_clamped_from']})"
            if payload.get("length_clamped_from") is not None
            else ""
        )
        return (
            f"target={payload['target']} output_id={payload['output_id']} "
            f"stream={payload['stream']} offset={payload['offset']} "
            f"next_offset={payload['next_offset']} cached_chars={payload['cached_chars']} "
            f"total_chars={payload['total_chars']}{clamp_part}"
        )
    if name == "ssh_ls":
        return (
            f"target={payload['target']} path={payload['path']} "
            f"entries={len(payload['entries'])} truncated={payload['truncated']} "
            f"skipped_entries={payload['skipped_entries']}"
        )
    if name == "ssh_stat":
        def _fmt_owner(raw_id: object, raw_name: object) -> str:
            name = raw_name if isinstance(raw_name, str) and raw_name else None
            if raw_id is not None and name is not None:
                return f"{_sanitize_display(str(raw_id))}({_sanitize_display(name)})"
            if raw_id is not None:
                return _sanitize_display(str(raw_id))
            if name is not None:
                return _sanitize_display(name)
            return "-"

        uid_text = _fmt_owner(payload.get("uid"), payload.get("user"))
        gid_text = _fmt_owner(payload.get("gid"), payload.get("group"))
        parts = [
            f"target={_sanitize_display(str(payload['target']))}",
            f"path={_sanitize_display(str(payload['path']))}",
            f"type={_sanitize_display(str(payload['type']))}",
            f"size={payload['size']}",
            f"mode={payload['mode']}",
            f"uid={uid_text}",
            f"gid={gid_text}",
        ]
        if payload.get("sha256") is not None:
            parts.append(f"sha256={_sanitize_display(str(payload['sha256']))}")
        if payload.get("symlink_target") is not None:
            parts.append(
                f"symlink_target={_sanitize_display(str(payload['symlink_target']))}"
            )
        return " ".join(parts)
    if name == "ssh_search":
        return (
            f"target={payload['target']} path={payload['path']} "
            f"matches={len(payload['matches'])} truncated={payload['truncated']} "
            f"exit_code={payload['exit_code']}"
        )
    if name == "ssh_read_file":
        clamp_part = (
            f" max_chars={payload.get('max_chars')}(clamped_from={payload['max_chars_clamped_from']})"
            if payload.get("max_chars_clamped_from") is not None
            else ""
        )
        if payload.get("mode") == "tail":
            return (
                f"target={payload['target']} path={payload['path']} "
                f"mode=tail file_size={payload['file_size']} "
                f"byte_offset={payload['byte_offset']} "
                f"lines_returned={payload['lines_returned']} "
                f"content_truncated={payload['content_truncated']}{clamp_part}"
            )
        return (
            f"target={payload['target']} path={payload['path']} "
            f"total_lines={payload['total_lines']} sha256={payload['sha256']} "
            f"content_truncated={payload['content_truncated']}{clamp_part}"
        )
    if name == "ssh_read_files":
        max_chars_part = (
            f"max_chars={payload['max_chars']}(clamped_from={payload['max_chars_clamped_from']})"
            if payload.get("max_chars_clamped_from") is not None
            else f"max_chars={payload['max_chars']}"
        )
        return (
            f"target={payload['target']} total_files={payload['total_files']} "
            f"succeeded={payload['succeeded']} failed={payload['failed']} "
            f"total_chars={payload['total_chars']} {max_chars_part} "
            f"truncated={payload['truncated']}"
        )
    if name in ("ssh_write_file", "ssh_patch_file"):
        return (
            f"target={payload['target']} path={payload['path']} "
            f"bytes_written={payload['bytes_written']} sha256={payload['sha256']} "
            f"atomic_method={payload['atomic_method']}"
        )
    return json.dumps(payload, ensure_ascii=False)


class GhosthandMCP(FastMCP):
    def __init__(self, project: SSHProject, **kwargs: Any):
        self.project = project
        super().__init__("ghosthand", **kwargs)

    async def call_tool(self, name: str, arguments: dict[str, Any]):  # pyright: ignore[reportIncompatibleMethodOverride]
        try:
            # FastMCP otherwise parses string arguments as JSON before model validation.
            if name == "ssh_patch_file" and isinstance(arguments.get("edits"), str):
                raise ValidationError.from_exception_data(
                    name, [{"type": "list_type", "loc": ("edits",), "input": None}]
                )
            if name == "ssh_search" and isinstance(arguments.get("paths"), str):
                raise ValidationError.from_exception_data(
                    name, [{"type": "list_type", "loc": ("paths",), "input": None}]
                )
            if name == "ssh_sudo_exec" and isinstance(arguments.get("argv"), str):
                raise ValidationError.from_exception_data(
                    name, [{"type": "list_type", "loc": ("argv",), "input": None}]
                )
            if (
                name == "ssh_job_status"
                and arguments.get("tail_lines") is not None
                and (
                    arguments.get("offset") is not None
                    or arguments.get("length") is not None
                )
            ):
                job_id = arguments.get("job_id")
                details = self.project._request_details(
                    "job_id",
                    job_id if isinstance(job_id, str) else None,
                    load=True,
                )
                details["fields"] = [
                    field
                    for field in ("offset", "length", "tail_lines")
                    if arguments.get(field) is not None
                ]
                raise GhosthandError(
                    "INVALID_ARGUMENT",
                    "tail_lines cannot be combined with offset or length",
                    **details,
                )
            if name == "ssh_job_status" and isinstance(arguments.get("length"), str):
                raise ValidationError.from_exception_data(
                    name, [{"type": "int_type", "loc": ("length",), "input": None}]
                )
            if name == "ssh_output" and isinstance(arguments.get("length"), str):
                raise ValidationError.from_exception_data(
                    name, [{"type": "int_type", "loc": ("length",), "input": None}]
                )
            if name == "ssh_job_prune":
                for field_name, err_type in (
                    ("keep", "int_type"),
                    ("older_than_days", "float_type"),
                    ("prune_all", "bool_type"),
                ):
                    if isinstance(arguments.get(field_name), str):
                        raise ValidationError.from_exception_data(
                            name,
                            [{"type": err_type, "loc": (field_name,), "input": None}],
                        )
            if name == "ssh_exec" and isinstance(
                arguments.get("max_output_chars"), str
            ):
                raise ValidationError.from_exception_data(
                    name,
                    [{"type": "int_type", "loc": ("max_output_chars",), "input": None}],
                )
            if name == "ssh_exec" and isinstance(arguments.get("merge_stderr"), str):
                raise ValidationError.from_exception_data(
                    name,
                    [{"type": "bool_type", "loc": ("merge_stderr",), "input": None}],
                )
            if name == "ssh_stat" and isinstance(arguments.get("include_sha256"), str):
                raise ValidationError.from_exception_data(
                    name,
                    [{"type": "bool_type", "loc": ("include_sha256",), "input": None}],
                )
            if name == "ssh_read_files":
                if isinstance(arguments.get("files"), str):
                    raise ValidationError.from_exception_data(
                        name, [{"type": "list_type", "loc": ("files",), "input": None}]
                    )
                if isinstance(arguments.get("max_chars"), str):
                    raise ValidationError.from_exception_data(
                        name,
                        [{"type": "int_type", "loc": ("max_chars",), "input": None}],
                    )
            if name == "ssh_read_file":
                for int_field in (
                    "start_line",
                    "end_line",
                    "tail_lines",
                    "tail_bytes",
                    "max_chars",
                ):
                    if isinstance(arguments.get(int_field), str):
                        raise ValidationError.from_exception_data(
                            name,
                            [{"type": "int_type", "loc": (int_field,), "input": None}],
                        )
                if (
                    arguments.get("tail_lines") is not None
                    or arguments.get("tail_bytes") is not None
                ) and (
                    arguments.get("start_line") is not None
                    or arguments.get("end_line") is not None
                ):
                    rel_path = arguments.get("rel_path")
                    details = self.project._request_details(
                        "path",
                        rel_path if isinstance(rel_path, str) else None,
                        load=True,
                    )
                    details["fields"] = [
                        "start_line",
                        "end_line",
                        "tail_lines",
                        "tail_bytes",
                    ]
                    raise GhosthandError(
                        "INVALID_ARGUMENT",
                        "tail_lines and tail_bytes cannot be combined with start_line or end_line",
                        **details,
                    )
            result = await super().call_tool(name, arguments)
        except (GhosthandError, ToolError, ValidationError) as exc:
            # Convert GhosthandError and Pydantic ValidationError into structured MCP errors without leaking raw inputs or tracebacks.
            cause = (
                exc
                if isinstance(exc, (GhosthandError, ValidationError))
                else exc.__cause__
            )
            if isinstance(cause, GhosthandError):
                payload = cause.payload()
            elif isinstance(cause, ValidationError):
                location, parameter, default = {
                    "ssh_info": ("path", "path", "."),
                    "ssh_exec": ("cwd", "cwd", "."),
                    "ssh_sudo_exec": ("cwd", "cwd", "."),
                    "ssh_job_start": ("cwd", "cwd", "."),
                    "ssh_job_status": ("job_id", "job_id", None),
                    "ssh_job_kill": ("job_id", "job_id", None),
                    "ssh_job_list": ("cwd", "cwd", "."),
                    "ssh_job_prune": ("cwd", "cwd", "."),
                    "ssh_output": ("output_id", "output_id", None),
                    "ssh_search": ("path", "sub_path", "."),
                    "ssh_ls": ("path", "rel_path", "."),
                    "ssh_stat": ("path", "rel_path", None),
                    "ssh_read_files": ("path", "files", None),
                }.get(name, ("path", "rel_path", None))
                if name == "ssh_read_files":
                    raw_files = arguments.get("files")
                    first_path = (
                        raw_files[0].get("path")
                        if isinstance(raw_files, list)
                        and raw_files
                        and isinstance(raw_files[0], dict)
                        else None
                    )
                    value = first_path if isinstance(first_path, str) else None
                else:
                    value = arguments.get(parameter, default)
                details = self.project._request_details(
                    location, value if isinstance(value, str) else None, load=True
                )
                details["fields"] = [
                    list(error["loc"]) for error in cause.errors(include_input=False)
                ]
                payload = GhosthandError(
                    "INVALID_ARGUMENT", "Invalid tool arguments", **details
                ).payload()
            else:
                raise
            return CallToolResult(
                content=[
                    TextContent(
                        type="text", text=json.dumps(payload, ensure_ascii=False)
                    )
                ],
                structuredContent=payload,
                isError=True,
            )

        if not isinstance(result, tuple) or not isinstance(result[1], dict):
            return result
        payload = result[1]
        cfg = self.project.__dict__.get("settings")
        compat_full = cfg.compat_full_content if cfg is not None else True
        text = (
            json.dumps(payload, ensure_ascii=False)
            if compat_full
            else _summarize_result(name, payload)
        )
        return CallToolResult(
            content=[TextContent(type="text", text=text)],
            structuredContent=payload,
            # ssh_sudo_exec returns error_code in normal payloads for TIMEOUT, SUDO_NOT_STARTED, or missing-exit-code CONNECTION_FAILED; mark isError while preserving structuredContent.
            isError=name == "ssh_sudo_exec" and "error_code" in payload,
        )


def _accepts_raw_str(annotation: Any) -> bool:
    if annotation is str:
        return True
    origin = get_origin(annotation)
    if origin is Annotated:
        args = get_args(annotation)
        return bool(args) and _accepts_raw_str(args[0])
    if origin in (Union, types.UnionType):
        return any(_accepts_raw_str(arg) for arg in get_args(annotation))
    return False


class _StrictFuncMetadata(FuncMetadata):
    """Preserve raw string arguments for str-accepting fields without JSON pre-parsing."""

    def pre_parse_json(self, data: dict[str, Any]) -> dict[str, Any]:
        preserved: dict[str, Any] = {}
        remaining: dict[str, Any] = {}
        fields = self.arg_model.model_fields
        for field_name, value in data.items():
            field_info = fields.get(field_name)
            if (
                field_info is not None
                and isinstance(value, str)
                and _accepts_raw_str(field_info.annotation)
            ):
                preserved[field_name] = value
            else:
                remaining[field_name] = value
        parsed = super().pre_parse_json(remaining)
        parsed.update(preserved)
        return parsed


def create_server(project: SSHProject | None = None) -> FastMCP:
    target = project if project is not None else SSHProject()

    @asynccontextmanager
    async def lifespan(_server: FastMCP):
        try:
            yield
        finally:
            await target.close()

    tools = []
    functions: list[Callable[..., Any]] = [
        target.ssh_info,
        target.ssh_exec,
        target.ssh_output,
        target.ssh_job_start,
        target.ssh_job_status,
        target.ssh_job_kill,
        target.ssh_job_list,
        target.ssh_job_prune,
        target.ssh_search,
        target.ssh_ls,
        target.ssh_stat,
        target.ssh_read_file,
        target.ssh_read_files,
        target.ssh_write_file,
        target.ssh_patch_file,
    ]
    if target.sudo_enabled:
        functions.append(target.ssh_sudo_exec)
    for fn in functions:
        tool = Tool.from_function(fn, description=TOOL_DESCRIPTIONS.get(fn.__name__))
        model = tool.fn_metadata.arg_model
        # Reject unknown tool arguments strictly instead of silently ignoring typos in client calls.
        model.model_config["extra"] = "forbid"
        model.model_rebuild(force=True)
        tool.fn_metadata = _StrictFuncMetadata(
            arg_model=model,
            output_schema=tool.fn_metadata.output_schema,
            output_model=tool.fn_metadata.output_model,
            wrap_output=tool.fn_metadata.wrap_output,
        )
        tool.parameters = model.model_json_schema(by_alias=True)
        tools.append(tool)
    return GhosthandMCP(target, tools=tools, lifespan=lifespan)
