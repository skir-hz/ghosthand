"""Single-file unified diff parsing for `ghosthand patch --unified`."""

from __future__ import annotations

import re

from .ipc import ClientError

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


def _parse_unified_hunk_header(line: str) -> tuple[bool, int | None, int | None]:
    std = _UNIFIED_STD_HUNK_RE.match(line)
    if std is not None:
        old_count = int(std.group(2)) if std.group(2) is not None else 1
        new_count = int(std.group(4)) if std.group(4) is not None else 1
        return True, old_count, new_count
    if _UNIFIED_BARE_HUNK_RE.match(line):
        return True, None, None
    return False, None, None


def parse_unified_diff(text: str) -> list[dict[str, str]]:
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
