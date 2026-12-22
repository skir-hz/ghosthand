# pyright: standard
import base64
import io
import json
import os
import subprocess
import sys
import time

import pytest

from ghosthand import cli
from ghosthand.ipc import ClientError

SHA = "a" * 64


class FakeRequest:
    def __init__(self, monkeypatch, results=None):
        self.calls = []
        self.results = results or {}
        monkeypatch.setattr(cli, "request", self)

    def __call__(
        self,
        action,
        params=None,
        *,
        project_dir=None,
        env_file=None,
        start=True,
        on_event=None,
    ):
        self.calls.append(
            {
                "action": action,
                "params": params,
                "project_dir": project_dir,
                "env_file": env_file,
                "start": start,
                "on_event": on_event,
            }
        )
        result = self.results.get(action)
        if isinstance(result, Exception):
            raise result
        if callable(result):
            return result(params)
        return result


def set_stdin(monkeypatch, data: bytes):
    monkeypatch.setattr(sys, "stdin", io.TextIOWrapper(io.BytesIO(data)))


def test_cli_hot_path_imports_only_stdlib(tmp_path):
    script = r"""
import json, os, socket, sys, threading
from pathlib import Path
state = Path(sys.argv[1])
os.environ["GHOSTHAND_STATE_DIR"] = str(state)
from ghosthand import ipc
lock = ipc.try_lock(state / ipc.LOCK_FILE)
server = socket.create_server(("127.0.0.1", 0))
(state / ipc.STATE_FILE).write_text(json.dumps({"pid": os.getpid(), "port": server.getsockname()[1], "token": "t"}))
seen = []
def serve():
    conn, _ = server.accept()
    with conn, conn.makefile("rwb") as stream:
        seen.append(json.loads(stream.readline()))
        reply = {"ok": True, "result": {"entries": [{"path": "src", "type": "directory", "size": 0}], "truncated": False, "skipped_entries": 0}}
        stream.write(json.dumps(reply).encode() + b"\n")
        stream.flush()
threading.Thread(target=serve, daemon=True).start()
from ghosthand.cli import main
code = main(["ls", "-C", str(state)])
heavy = sorted(m for m in ("asyncssh", "pydantic", "mcp", "dotenv", "anyio", "ghosthand.daemon", "ghosthand.project", "ghosthand.settings", "ghosthand.errors", "ghosthand.install", "ghosthand.skill", "ghosthand.update", "ghosthand._git") if m in sys.modules)
print(json.dumps({"code": code, "heavy": heavy, "request": seen[0]}))
"""
    state = tmp_path / "state"
    state.mkdir()
    done = subprocess.run(
        [sys.executable, "-c", script, str(state)],
        capture_output=True,
        text=True,
        timeout=60,
        check=False,
    )
    assert done.returncode == 0, done.stderr
    lines = done.stdout.strip().splitlines()
    report = json.loads(lines[-1])
    assert report["heavy"] == []
    assert report["code"] == 0
    assert report["request"]["action"] == "ls" and report["request"]["token"] == "t"
    assert report["request"]["project_dir"] == str(state.resolve())
    assert "src/" in lines[0]


@pytest.mark.parametrize(
    "argv",
    [
        ["--json", "-C", "{dir}", "ls", "src"],
        ["ls", "src", "--json", "-C", "{dir}"],
        ["-C{dir}", "ls", "--json", "src"],
        ["--project-dir={dir}", "ls", "src", "--json"],
    ],
)
def test_global_options_before_or_after_subcommand(monkeypatch, capsys, tmp_path, argv):
    fake = FakeRequest(monkeypatch, {"ls": {"entries": [], "truncated": False, "skipped_entries": 0}})
    assert cli.main([a.replace("{dir}", str(tmp_path)) for a in argv]) == 0
    (call,) = fake.calls
    assert call["params"] == {"rel_path": "src", "max_entries": 100}
    assert call["project_dir"] == tmp_path.resolve()
    assert json.loads(capsys.readouterr().out)["entries"] == []


def test_default_project_dir_is_cwd(monkeypatch, tmp_path):
    monkeypatch.chdir(tmp_path)
    fake = FakeRequest(monkeypatch, {"ls": {"entries": [], "truncated": True, "skipped_entries": 2}})
    assert cli.main(["ls"]) == 0
    assert fake.calls[0]["project_dir"] == tmp_path.resolve()


def test_text_formatting_for_browse_commands(monkeypatch, capsys):
    FakeRequest(
        monkeypatch,
        {
            "ls": {
                "entries": [
                    {"path": "src", "type": "directory", "size": 4096},
                    {"path": "a.py", "type": "file", "size": 12},
                ],
                "truncated": True,
                "skipped_entries": 1,
            },
            "search": {"matches": [{"path": "a.py", "line": 3, "text": "x = 1"}], "truncated": True, "exit_code": 0},
            "read": {"path": "/srv/app/a.py", "content": "one\ntwo", "total_lines": 2, "sha256": SHA, "content_truncated": True},
        },
    )
    assert cli.main(["ls", "--max-entries", "2"]) == 0
    out = capsys.readouterr().out.splitlines()
    assert out[0].split() == ["directory", "-", "src/"]
    assert out[1].split() == ["file", "12", "a.py"]
    assert "raise --max-entries" in out[2] and "skipped_entries=1" in out[3]

    assert cli.main(["search", "x", "src", "--max-results", "1"]) == 0
    assert capsys.readouterr().out.splitlines() == [
        "a.py:3:x = 1",
        "[truncated at 1 matches; raise --max-results]",
    ]

    assert cli.main(["read", "a.py", "--end-line", "50"]) == 0
    out = capsys.readouterr().out.splitlines()
    assert out[0] == f"# path=/srv/app/a.py lines=1-2 (truncated) total_lines=2 sha256={SHA}"
    assert out[1:3] == ["one", "two"] and "continue with --start-line 2" in out[3]


def test_read_line_numbers_and_empty_range_header(monkeypatch, capsys):
    fake = FakeRequest(
        monkeypatch,
        {
            "read": {
                "path": "/srv/app/a.py",
                "content": "nine\r\nten\r\n",
                "total_lines": 12,
                "sha256": SHA,
                "content_truncated": False,
            }
        },
    )
    assert cli.main(["read", "a.py", "-n", "--start-line", "9", "--end-line", "10"]) == 0
    out = capsys.readouterr().out
    assert out.splitlines()[0] == f"# path=/srv/app/a.py lines=9-10 total_lines=12 sha256={SHA}"
    assert " 9 | nine\r\n10 | ten\r\n" in out or " 9 | nine\n10 | ten\n" in out

    # Out-of-range start_line prints lines=empty.
    fake.results["read"] = {
        "path": "/srv/app/a.py",
        "content": "",
        "total_lines": 5,
        "sha256": SHA,
        "content_truncated": False,
    }
    assert cli.main(["read", "a.py", "-n", "--start-line", "100", "--end-line", "200"]) == 0
    assert capsys.readouterr().out == f"# path=/srv/app/a.py lines=empty total_lines=5 sha256={SHA}\n"

    # Empty 0-line file also prints lines=empty.
    fake.results["read"] = {
        "path": "/srv/app/empty.txt",
        "content": "",
        "total_lines": 0,
        "sha256": SHA,
        "content_truncated": False,
    }
    assert cli.main(["read", "empty.txt"]) == 0
    assert capsys.readouterr().out == f"# path=/srv/app/empty.txt lines=empty total_lines=0 sha256={SHA}\n"


def test_search_no_matches_and_backend_failure(monkeypatch, capsys):
    fake = FakeRequest(monkeypatch, {"search": {"matches": [], "truncated": False, "exit_code": 1}})
    assert cli.main(["search", "zzz", "--include-hidden"]) == 0
    assert capsys.readouterr().out == "(no matches)\n"
    assert fake.calls[0]["params"]["include_hidden"] is True
    fake.results["search"] = {"matches": [], "truncated": False, "exit_code": 2, "stderr": "rg: bad"}
    assert cli.main(["search", "zzz"]) == 1
    captured = capsys.readouterr()
    assert captured.out == ""
    assert "rg: bad" in captured.err

    assert cli.main(["search", "zzz", "--json"]) == 1
    captured = capsys.readouterr()
    assert json.loads(captured.out) == fake.results["search"]
    assert captured.err == ""

    # Output-limit truncation does not print "(no matches)" and guides narrowing sub_path/pattern.
    fake.results["search"] = {
        "matches": [],
        "truncated": True,
        "output_truncated": True,
        "exit_code": 0,
    }
    assert cli.main(["search", "zzz"]) == 0
    assert capsys.readouterr().out == "[truncated at output limit; narrow sub_path or pattern]\n"


def test_search_regex_ignore_case_and_glob_options(monkeypatch, capsys):
    fake = FakeRequest(
        monkeypatch, {"search": {"matches": [], "truncated": False, "exit_code": 1}}
    )
    # Default omits globs and sets regex/ignore_case to False.
    assert cli.main(["search", "needle"]) == 0
    assert fake.calls[-1]["params"] == {
        "pattern": "needle",
        "sub_path": ".",
        "max_results": 50,
        "include_hidden": False,
        "regex": False,
        "ignore_case": False,
    }

    # Short flags -E, -i, and repeatable -g.
    assert (
        cli.main(
            [
                "search",
                r"foo\d+",
                "src",
                "-E",
                "-i",
                "-g",
                "*.py",
                "-g",
                "!test_*.py",
            ]
        )
        == 0
    )
    assert fake.calls[-1]["params"] == {
        "pattern": r"foo\d+",
        "sub_path": "src",
        "max_results": 50,
        "include_hidden": False,
        "regex": True,
        "ignore_case": True,
        "globs": ["*.py", "!test_*.py"],
    }

    # Long flags --regex, --ignore-case, --glob with leading-dash glob values.
    assert (
        cli.main(
            [
                "search",
                "pat",
                "--regex",
                "--ignore-case",
                "--glob",
                "-foo.py",
                "-g",
                "-bar.py",
            ]
        )
        == 0
    )
    assert fake.calls[-1]["params"]["regex"] is True
    assert fake.calls[-1]["params"]["ignore_case"] is True
    assert fake.calls[-1]["params"]["globs"] == ["-foo.py", "-bar.py"]

    # Combined short flags -Ei work.
    assert cli.main(["search", "-Ei", "pat"]) == 0
    assert fake.calls[-1]["params"]["regex"] is True
    assert fake.calls[-1]["params"]["ignore_case"] is True

    # Known option after -g/--glob is not swallowed as a value.
    calls = len(fake.calls)
    assert cli.main(["search", "pat", "-g", "-i"]) == 2
    assert cli.main(["search", "pat", "--glob", "--regex"]) == 2
    assert len(fake.calls) == calls
    capsys.readouterr()


def test_search_multi_path_and_pattern_option_cli(monkeypatch, capsys):
    fake = FakeRequest(
        monkeypatch, {"search": {"matches": [], "truncated": False, "exit_code": 1}}
    )

    # Multiple positional paths send paths=[...] and omit sub_path.
    assert cli.main(["search", "pat", "src", "face_rec.py"]) == 0
    assert fake.calls[-1]["params"] == {
        "pattern": "pat",
        "paths": ["src", "face_rec.py"],
        "max_results": 50,
        "include_hidden": False,
        "regex": False,
        "ignore_case": False,
    }
    assert "sub_path" not in fake.calls[-1]["params"]

    # -e / --pattern with dash-prefixed pattern and multiple paths (no -- required).
    assert cli.main(["search", "-e", "--no-require-git", "src", "a.py"]) == 0
    assert fake.calls[-1]["params"] == {
        "pattern": "--no-require-git",
        "paths": ["src", "a.py"],
        "max_results": 50,
        "include_hidden": False,
        "regex": False,
        "ignore_case": False,
    }

    # --pattern with single path sends sub_path (omits paths).
    assert cli.main(["search", "--pattern", "--no-column", "src"]) == 0
    assert fake.calls[-1]["params"] == {
        "pattern": "--no-column",
        "sub_path": "src",
        "max_results": 50,
        "include_hidden": False,
        "regex": False,
        "ignore_case": False,
    }

    # -e with no paths defaults to sub_path=".".
    assert cli.main(["search", "-e", "-x", "-Ei", "-g", "*.py"]) == 0
    assert fake.calls[-1]["params"] == {
        "pattern": "-x",
        "sub_path": ".",
        "max_results": 50,
        "include_hidden": False,
        "regex": True,
        "ignore_case": True,
        "globs": ["*.py"],
    }

    # Explicit = allows searching for a known flag name via -e=-i / --pattern=--regex.
    assert cli.main(["search", "-e=-i", "src"]) == 0
    assert fake.calls[-1]["params"]["pattern"] == "-i"
    assert fake.calls[-1]["params"]["sub_path"] == "src"

    # `--` separator works for leading-dash positional pattern with multiple paths and default path.
    assert cli.main(["search", "--", "--no-require-git", "src", "a.py"]) == 0
    assert fake.calls[-1]["params"]["pattern"] == "--no-require-git"
    assert fake.calls[-1]["params"]["paths"] == ["src", "a.py"]
    assert "sub_path" not in fake.calls[-1]["params"]

    assert cli.main(["search", "--", "--no-require-git"]) == 0
    assert fake.calls[-1]["params"]["pattern"] == "--no-require-git"
    assert fake.calls[-1]["params"]["sub_path"] == "."
    assert "paths" not in fake.calls[-1]["params"]

    # Intermixed options between pattern and sub_paths work seamlessly.
    assert cli.main(["search", "pat", "-i", "src"]) == 0
    assert fake.calls[-1]["params"] == {
        "pattern": "pat",
        "sub_path": "src",
        "max_results": 50,
        "include_hidden": False,
        "regex": False,
        "ignore_case": True,
    }
    assert cli.main(["search", "pat", "src1", "-g", "*.py", "-Ei", "src2"]) == 0
    assert fake.calls[-1]["params"] == {
        "pattern": "pat",
        "paths": ["src1", "src2"],
        "max_results": 50,
        "include_hidden": False,
        "regex": True,
        "ignore_case": True,
        "globs": ["*.py"],
    }
    capsys.readouterr()

    # Error cases: missing pattern, unknown flag without -e/--, known flag after -e/--pattern.
    calls = len(fake.calls)
    for missing in (["search"], ["search", "-i"]):
        assert cli.main(missing) == 1
        assert "ERROR [INVALID_ARGUMENT]" in capsys.readouterr().err
    assert cli.main(["search", "--json"]) == 1
    assert json.loads(capsys.readouterr().err)["error_code"] == "INVALID_ARGUMENT"

    for parse_err in (
        ["search", "--no-require-git", "src"],
        ["search", "-e"],
        ["search", "-e", "-i"],
        ["search", "--pattern", "--regex"],
        ["search", "-g", "-e"],
    ):
        assert cli.main(parse_err) == 2
        capsys.readouterr()
    assert len(fake.calls) == calls

    # --help documents -e/--pattern and multi-path usage.
    assert cli.main(["search", "--help"]) == 0
    help_text = capsys.readouterr().out
    assert "-e PATTERN, --pattern PATTERN" in help_text
    assert "[sub_path ...]" in help_text


def test_write_sources_and_powershell_stdin(monkeypatch, capsys, tmp_path):
    written = {"path": "/srv/app/a.txt", "bytes_written": 3, "sha256": SHA, "atomic_method": "rename"}
    fake = FakeRequest(monkeypatch, {"write": written})
    # PowerShell may send a UTF-8 BOM; it is stripped while CRLF and non-ASCII text are preserved.
    set_stdin(monkeypatch, "\ufeff中文\r\nline2\r\n".encode())
    assert cli.main(["write", "a.txt", "--stdin", "--sha256", SHA]) == 0
    assert fake.calls[-1]["params"] == {
        "rel_path": "a.txt",
        "content": "中文\r\nline2\r\n",
        "expected_sha256": SHA,
        "create_only": False,
    }
    assert capsys.readouterr().out.startswith("ok path=/srv/app/a.txt bytes_written=3")

    local = tmp_path / "local.txt"
    local.write_bytes("\ufeffkeep bom\n".encode())
    assert cli.main(["write", "a.txt", "--from-file", str(local), "--create-only"]) == 0
    assert fake.calls[-1]["params"]["content"] == "\ufeffkeep bom\n"
    assert fake.calls[-1]["params"]["create_only"] is True

    assert cli.main(["write", "a.txt", "--content", "inline"]) == 0
    assert fake.calls[-1]["params"]["content"] == "inline"

    assert cli.main(["write", "a.txt", "--from-file", str(tmp_path / "missing")]) == 1
    assert "ERROR [INVALID_ARGUMENT]" in capsys.readouterr().err
    set_stdin(monkeypatch, b"\xff\xfe")
    assert cli.main(["write", "a.txt", "--stdin"]) == 1
    assert cli.main(["write", "a.txt"]) == 2
    assert cli.main(["write", "a.txt", "--content", "x", "--sha256", SHA, "--create-only"]) == 2
    assert len(fake.calls) == 3


def test_patch_sources(monkeypatch, capsys, tmp_path):
    patched = {
        "path": "/srv/app/a.py",
        "bytes_written": 5,
        "sha256": SHA,
        "atomic_method": "posix_rename",
        "diff": "--- a/a.py\n+++ b/a.py\n",
        "diff_truncated": False,
    }
    fake = FakeRequest(monkeypatch, {"patch": patched})
    edits = [{"old_text": "a", "new_text": "b"}, {"old_text": "c", "new_text": ""}]
    set_stdin(monkeypatch, json.dumps(edits).encode() + b"\r\n")
    assert cli.main(["patch", "a.py", "--sha256", SHA, "--stdin"]) == 0
    assert fake.calls[-1]["params"] == {"rel_path": "a.py", "edits": edits, "expected_sha256": SHA}
    assert "+++ b/a.py" in capsys.readouterr().out

    edits_file = tmp_path / "edits.json"
    edits_file.write_bytes(b"\xef\xbb\xbf" + json.dumps(edits[:1]).encode())
    assert cli.main(["patch", "a.py", "--sha256", SHA, "--edits-file", str(edits_file)]) == 0
    assert fake.calls[-1]["params"]["edits"] == edits[:1]

    assert cli.main(["patch", "a.py", "--sha256", SHA, "--old", "x", "--new", ""]) == 0
    assert fake.calls[-1]["params"]["edits"] == [{"old_text": "x", "new_text": ""}]

    assert cli.main(["patch", "a.py", "--sha256", SHA, "--old", "x", "--delete"]) == 0
    assert fake.calls[-1]["params"]["edits"] == [{"old_text": "x", "new_text": ""}]

    calls = len(fake.calls)
    assert cli.main(["patch", "a.py", "--sha256", SHA, "--old", "x"]) == 1
    assert "--old/--old-b64 requires --new, --new-b64, or --delete" in capsys.readouterr().err
    assert cli.main(["patch", "a.py", "--sha256", SHA, "--old", "x", "--new", "y", "--delete"]) == 2
    assert cli.main(["patch", "a.py", "--sha256", SHA, "--stdin", "--delete"]) == 1
    assert "--delete requires --old" in capsys.readouterr().err
    assert cli.main(["patch", "a.py", "--sha256", SHA, "--stdin", "--new", "y"]) == 1
    assert "--new requires --old" in capsys.readouterr().err
    edits_file.write_text('{"old_text": "a"}')
    assert cli.main(["patch", "a.py", "--sha256", SHA, "--edits-file", str(edits_file), "--json"]) == 1
    assert json.loads(capsys.readouterr().err)["error_code"] == "INVALID_ARGUMENT"
    assert cli.main(["patch", "a.py", "--stdin"]) == 2
    assert len(fake.calls) == calls


def test_errors_text_and_json(monkeypatch, capsys):
    failure = ClientError("SHA256_CONFLICT", "SHA-256 conflict", {"current_sha256": SHA})
    fake = FakeRequest(monkeypatch, {"read": failure})
    assert cli.main(["read", "a.py"]) == 1
    captured = capsys.readouterr()
    assert captured.out == ""
    assert captured.err == (
        "ERROR [SHA256_CONFLICT]: SHA-256 conflict\n"
        f"[current_sha256={SHA}]\n"
    )
    assert cli.main(["read", "a.py", "--json"]) == 1
    payload = json.loads(capsys.readouterr().err)
    assert payload == {
        "error_code": "SHA256_CONFLICT",
        "message": "SHA-256 conflict",
        "details": {"current_sha256": SHA},
    }

    fake.results["read"] = ClientError(
        "SHA256_CONFLICT",
        "File disappeared",
        {"current_sha256": None, "path": "/srv/app/a.py", "target": "dev@h:22"},
    )
    assert cli.main(["read", "a.py"]) == 1
    err = capsys.readouterr().err
    assert "[current_sha256=missing path=/srv/app/a.py]" in err
    assert "target=" not in err

    fake.results["sudo"] = ClientError(
        "CONNECTION_FAILED",
        "SSH connection lost",
        {
            "target": "dev@h:22",
            "cwd": "/srv/app",
            "process_state": "unknown",
            "fields": ["argv"],
            "stdout": "half done\n",
            "stderr": "err line\n",
        },
    )
    assert cli.main(["sudo", "--", "/usr/bin/id"]) == 1
    err = capsys.readouterr().err
    assert "fields=argv cwd=/srv/app target=dev@h:22 process_state=unknown" in err
    assert "--- partial stdout ---\nhalf done\n" in err
    assert "--- partial stderr ---\nerr line\n" in err


def test_exec_command_sources_and_exit_codes(monkeypatch, capsys):
    result = {"stdout": "hi\n", "stderr": "", "exit_code": 0, "process_state": "exited", "duration_ms": 5, "timed_out": False}
    fake = FakeRequest(monkeypatch, {"exec": lambda params: dict(result)})
    assert cli.main(["exec", "--cwd", "src", "--timeout", "9", "ls", "-la", "--json"]) == 0
    assert fake.calls[-1]["params"] == {"command": "ls -la --json", "cwd": "src", "timeout": 9}
    assert capsys.readouterr().out == "hi\n"
    assert cli.main(["exec", "--", "echo", "-n", "x"]) == 0
    assert fake.calls[-1]["params"]["command"] == "echo -n x"
    capsys.readouterr()

    assert (
        cli.main(
            [
                "exec",
                "--argv",
                "--",
                "python3",
                "-c",
                "import sys; print(sys.argv[1:])",
                "a b",
                "c;d",
            ]
        )
        == 0
    )
    assert (
        fake.calls[-1]["params"]["command"]
        == "python3 -c 'import sys; print(sys.argv[1:])' 'a b' 'c;d'"
    )
    capsys.readouterr()

    set_stdin(monkeypatch, b"cd build && make 2>&1 | tail -n 5\r\nmake install\r\n")
    assert cli.main(["exec", "--stdin"]) == 0
    assert fake.calls[-1]["params"]["command"] == "cd build && make 2>&1 | tail -n 5\nmake install\n"
    capsys.readouterr()

    calls = len(fake.calls)
    assert cli.main(["exec"]) == 1
    assert cli.main(["exec", "--argv"]) == 1
    assert cli.main(["exec", "--stdin", "ls"]) == 1
    assert cli.main(["exec", "--stdin", "--argv", "--", "ls"]) == 2
    assert len(fake.calls) == calls
    capsys.readouterr()

    result.update(stdout="partial", stderr="boom\n", exit_code=3, stdout_truncated=True, output_id="f" * 32)
    assert cli.main(["exec", "false"]) == 3
    captured = capsys.readouterr()
    assert captured.err == "boom\n"
    out_lines = captured.out.splitlines()
    assert out_lines[0].startswith("[truncated stdout_truncated=true output_id=" + "f" * 32)
    assert out_lines[1] == "partial"
    assert out_lines[2].startswith("[exit_code=3 process_state=exited duration_ms=5")
    assert f"ghosthand output {'f' * 32}" in out_lines[0]
    assert f"ghosthand output {'f' * 32}" in out_lines[2]

    result.update(exit_code=None, timed_out=True, error_code="TIMEOUT", output_id=None)
    del result["output_id"]
    assert cli.main(["exec", "sleep 99"]) == 1
    assert "timed_out=true error_code=TIMEOUT" in capsys.readouterr().out
    assert cli.main(["exec", "--json", "sleep 99"]) == 1
    assert json.loads(capsys.readouterr().out)["error_code"] == "TIMEOUT"


def test_sudo_output_and_jobs(monkeypatch, capsys):
    job_id = "b" * 32
    log = "".join(f"line {i}\n" for i in range(30))

    def job_status(params):
        if "tail_lines" in params:
            lines = log.splitlines(keepends=True)
            tail = "".join(lines[-params["tail_lines"] :]) if params["tail_lines"] else ""
            return {
                "job_id": job_id,
                "state": "running",
                "exit_code": None,
                "content": tail,
                "offset": len(log) - len(tail),
                "next_offset": len(log),
                "available_chars": len(log),
                "log_truncated": False,
            }
        offset, length = params["offset"], min(params.get("length", 100), 100)
        page = log[offset : offset + length]
        return {
            "job_id": job_id,
            "state": "running",
            "exit_code": None,
            "content": page,
            "offset": offset,
            "next_offset": offset + len(page),
            "available_chars": len(log),
            "log_truncated": False,
        }

    fake = FakeRequest(
        monkeypatch,
        {
            "sudo": {"stdout": "root\n", "stderr": "", "exit_code": 0, "process_state": "exited", "duration_ms": 1, "timed_out": False},
            "output": {"stream": "stderr", "offset": 10, "content": "page", "next_offset": None, "cached_chars": 14, "total_chars": 14},
            "job_start": {"job_id": job_id, "state": "running", "cwd": "/srv/app"},
            "job_status": job_status,
            "job_kill": {"job_id": job_id, "state": "killed", "exit_code": None},
        },
    )
    assert cli.main(["sudo", "--timeout", "60", "--", "/usr/bin/id", "-u"]) == 0
    assert fake.calls[-1]["params"] == {"argv": ["/usr/bin/id", "-u"], "cwd": ".", "timeout": 60}
    assert cli.main(["sudo"]) == 1
    capsys.readouterr()

    assert cli.main(["output", "f" * 32, "--stream", "stderr", "--offset", "10"]) == 0
    assert fake.calls[-1]["params"] == {
        "output_id": "f" * 32,
        "stream": "stderr",
        "offset": 10,
        "omitted_only": False,
    }
    assert capsys.readouterr().out == (
        "# stream=stderr offset=10 next_offset=eof cached_chars=14 total_chars=14\n"
        "page\n[stream=stderr offset=10 next_offset=eof cached_chars=14 total_chars=14]\n"
    )

    fake.results["output"] = {
        "stream": "stdout",
        "offset": 0,
        "content": "chunk",
        "next_offset": 5,
        "cached_chars": 200,
        "total_chars": 500,
    }
    assert cli.main(["output", "f" * 32]) == 0
    assert "next_offset=5 cached_chars=200 total_chars=500 capture_truncated=true" in capsys.readouterr().out

    assert cli.main(["job", "start", "--cwd", "src", "--", "make", "-j4"]) == 0
    assert fake.calls[-1]["params"] == {"command": "make -j4", "cwd": "src"}
    assert f"job_id={job_id}" in capsys.readouterr().out

    assert cli.main(["job", "start", "--argv", "--", "echo", "a b", "c;d"]) == 0
    assert fake.calls[-1]["params"] == {"command": "echo 'a b' 'c;d'", "cwd": "."}
    capsys.readouterr()

    calls_before = len(fake.calls)
    assert cli.main(["job", "status", job_id, "--tail-lines", "3"]) == 0
    # Single RPC for --tail-lines!
    assert len(fake.calls) == calls_before + 1
    assert fake.calls[-1]["params"] == {"job_id": job_id, "tail_lines": 3}
    out = capsys.readouterr().out.splitlines()
    assert out[0].startswith(f"# job_id={job_id} state=running exit_code=- ")
    assert out[1:4] == ["line 27", "line 28", "line 29"]
    assert out[4].startswith(f"[job_id={job_id} state=running exit_code=- ")

    calls_before = len(fake.calls)
    for bad in (
        ["job", "status", job_id, "--tail-lines", "3", "--offset", "0"],
        ["job", "status", job_id, "--tail-lines", "3", "--offset", "10"],
        ["job", "status", job_id, "--tail-lines", "3", "--length", "100"],
    ):
        assert cli.main(bad) == 1
        assert "ERROR [INVALID_ARGUMENT]" in capsys.readouterr().err
    assert len(fake.calls) == calls_before

    assert cli.main(["job", "status", job_id, "--offset", "7", "--length", "6", "--json"]) == 0
    assert json.loads(capsys.readouterr().out)["content"] == "line 1"

    assert cli.main(["job", "kill", job_id]) == 0
    assert capsys.readouterr().out == f"job_id={job_id} state=killed exit_code=-\n"


def test_job_list_and_prune_cli(monkeypatch, capsys):
    job_id = "b" * 32
    fake = FakeRequest(
        monkeypatch,
        {
            "job_list": {
                "jobs": [
                    {
                        "job_id": job_id,
                        "state": "exited",
                        "exit_code": 0,
                        "duration_ms": 120,
                        "command": "echo   hello\nworld " + "x" * 100,
                    }
                ],
                "truncated": True,
                "total_jobs": 3,
            },
            "job_prune": {
                "pruned_job_ids": [job_id],
                "pruned_count": 1,
                "kept_count": 2,
                "running_count": 1,
                "freed_bytes": 1024,
            },
        },
    )
    assert cli.main(["job", "list", "--state", "finished", "--max-results", "1"]) == 0
    assert fake.calls[-1]["params"] == {"max_results": 1, "state": "finished"}
    out = capsys.readouterr().out.splitlines()
    assert job_id in out[0] and "exited" in out[0] and "120ms" in out[0] and "..." in out[0]
    assert "truncated" in out[1]

    fake.results["job_list"] = {"jobs": [], "truncated": False, "total_jobs": 0}
    assert cli.main(["job", "list"]) == 0
    assert capsys.readouterr().out == "(no jobs)\n"

    assert cli.main(["job", "prune", "--keep", "2", "--older-than-days", "7.5"]) == 0
    assert fake.calls[-1]["params"] == {
        "keep": 2,
        "older_than_days": 7.5,
        "prune_all": False,
    }
    assert capsys.readouterr().out == "pruned=1 kept=2 running=1 freed_bytes=1024\n"

    assert cli.main(["job", "prune", "--all", "--json"]) == 0
    assert fake.calls[-1]["params"] == {"prune_all": True}
    assert json.loads(capsys.readouterr().out)["pruned_count"] == 1

    calls = len(fake.calls)
    assert cli.main(["job", "prune", "--all", "--keep", "1"]) == 1
    assert "--all cannot be combined" in capsys.readouterr().err
    assert cli.main(["job", "prune", "--all", "--older-than-days", "1"]) == 1
    assert "--all cannot be combined" in capsys.readouterr().err
    assert len(fake.calls) == calls


def test_print_json_unescaped_utf8_and_legacy_console_fallback():
    data = {"msg": "中文😀", "ok": True}

    utf8_buf = io.BytesIO()
    utf8_stream = io.TextIOWrapper(utf8_buf, encoding="utf-8")
    cli._print_json(data, stream=utf8_stream)
    utf8_stream.flush()
    raw_utf8 = utf8_buf.getvalue().decode("utf-8")
    assert "中文😀" in raw_utf8
    assert json.loads(raw_utf8) == data

    # cp936 encodes Chinese directly and escapes only the emoji via JSON UTF-16 surrogate pair.
    cp936_buf = io.BytesIO()
    cp936_stream = io.TextIOWrapper(cp936_buf, encoding="cp936")
    cli._print_json(data, stream=cp936_stream)
    cp936_stream.flush()
    raw_cp936 = cp936_buf.getvalue().decode("cp936")
    assert "中文" in raw_cp936
    assert r"\ud83d\ude00" in raw_cp936
    assert r"\U" not in raw_cp936
    assert json.loads(raw_cp936) == data

    # cp1252 escapes Chinese and emoji cleanly as valid JSON escapes.
    cp1252_buf = io.BytesIO()
    cp1252_stream = io.TextIOWrapper(cp1252_buf, encoding="cp1252")
    cli._print_json(data, stream=cp1252_stream)
    cp1252_stream.flush()
    raw_cp1252 = cp1252_buf.getvalue().decode("cp1252")
    assert r"\u4e2d\u6587" in raw_cp1252
    assert r"\U" not in raw_cp1252
    assert json.loads(raw_cp1252) == data


def test_daemon_commands_without_running_daemon(monkeypatch, capsys):
    fake = FakeRequest(monkeypatch, {"daemon.status": ClientError("DAEMON_NOT_RUNNING", "not running")})
    assert cli.main(["daemon", "status"]) == 0
    assert capsys.readouterr().out == "daemon not running\n"
    assert cli.main(["daemon", "status", "--json"]) == 0
    assert json.loads(capsys.readouterr().out) == {"running": False}
    assert fake.calls[0]["start"] is False
    fake.results["daemon.reload"] = {"closed_sessions": 2, "idle_timeout_seconds": 1200}
    assert cli.main(["daemon", "reload"]) == 0
    assert capsys.readouterr().out == "daemon reloaded: closed 2 session(s)\n"


def test_read_default_window_eol_and_resume_footer(monkeypatch, capsys):
    fake = FakeRequest(
        monkeypatch,
        {
            "read": {
                "path": "/srv/app/win.py",
                "content": "line1\r\nline2\r\n",
                "end_line": 2,
                "total_lines": 500,
                "eol": "crlf",
                "sha256": SHA,
                "content_truncated": True,
            }
        },
    )
    assert cli.main(["read", "win.py", "--start-line", "1"]) == 0
    assert fake.calls[-1]["params"] == {"rel_path": "win.py", "start_line": 1}
    out = capsys.readouterr().out.splitlines()
    assert (
        out[0]
        == f"# path=/srv/app/win.py lines=1-2 (truncated) total_lines=500 sha256={SHA} eol=crlf"
    )
    assert (
        out[-1]
        == "[content truncated at output limit; raise --max-chars, continue with --start-line 3, or read a narrower range]"
    )

    fake.results["read"] = {
        "path": "/srv/app/lf.py",
        "content": "line5\npartial-line",
        "end_line": 10,
        "total_lines": 100,
        "eol": "lf",
        "sha256": SHA,
        "content_truncated": True,
    }
    assert cli.main(["read", "lf.py", "--start-line", "5"]) == 0
    out = capsys.readouterr().out.splitlines()
    assert "eol=" not in out[0]
    assert "continue with --start-line 10" in out[-1]


def test_read_single_oversized_line_truncation_hint(monkeypatch, capsys):
    FakeRequest(
        monkeypatch,
        {
            "read": {
                "path": "/srv/app/app.min.js",
                "content": "var a=1;" * 100,
                "end_line": 1,
                "total_lines": 5,
                "eol": "lf",
                "sha256": SHA,
                "content_truncated": True,
            }
        },
    )
    assert cli.main(["read", "app.min.js", "--start-line", "1"]) == 0
    out = capsys.readouterr().out.splitlines()
    assert out[0] == f"# path=/srv/app/app.min.js lines=1-1 (truncated) total_lines=5 sha256={SHA}"
    hint = out[-1]
    assert (
        hint
        == "[content truncated at output limit; line 1 exceeds output limit; raise --max-chars, skip with --start-line 2, or slice with ghosthand exec]"
    )
    assert "--start-line 1" not in hint


def test_leading_dash_values_for_patch_and_write(monkeypatch, capsys):
    fake = FakeRequest(
        monkeypatch,
        {
            "patch": {
                "path": "/srv/app/list.md",
                "bytes_written": 10,
                "sha256": SHA,
                "atomic_method": "rename",
                "diff": "",
            },
            "write": {
                "path": "/srv/app/note.txt",
                "bytes_written": 6,
                "sha256": SHA,
                "atomic_method": "rename",
            },
        },
    )
    assert (
        cli.main(
            [
                "patch",
                "list.md",
                "--sha256",
                SHA,
                "--old",
                "- item",
                "--new",
                "- item2",
            ]
        )
        == 0
    )
    assert fake.calls[-1]["params"]["edits"] == [
        {"old_text": "- item", "new_text": "- item2"}
    ]

    assert cli.main(["write", "note.txt", "--content", "-hello"]) == 0
    assert fake.calls[-1]["params"]["content"] == "-hello"

    # Known option after --old is not swallowed as its value.
    calls = len(fake.calls)
    assert cli.main(["patch", "list.md", "--sha256", SHA, "--old", "--new"]) == 2
    assert len(fake.calls) == calls
    capsys.readouterr()


def test_exec_omitted_offset_footer_and_stderr_hint(monkeypatch, capsys):
    oid = "e" * 32
    FakeRequest(
        monkeypatch,
        {
            "exec": {
                "stdout": "head...[truncated]...tail\n",
                "stderr": "err...[truncated]...end\n",
                "exit_code": 0,
                "process_state": "exited",
                "duration_ms": 42,
                "timed_out": False,
                "stdout_truncated": True,
                "stderr_truncated": True,
                "output_id": oid,
                "stdout_omitted_offset": 4000,
                "stdout_cached_chars": 50000,
                "stdout_total_chars": 60000,
                "stderr_omitted_offset": 2000,
                "stderr_cached_chars": 15000,
                "stderr_total_chars": 15000,
            }
        },
    )
    assert cli.main(["exec", "big"]) == 0
    out = capsys.readouterr().out
    assert (
        f"output_id={oid} (cached=50000/60000; read omitted: ghosthand output {oid} --offset 4000; "
        f"stderr cached=15000/15000; read omitted: ghosthand output {oid} --stream stderr --offset 2000)"
    ) in out


def test_exec_omitted_end_hint_and_output_omitted_only_cli(monkeypatch, capsys):
    oid = "d" * 32
    fake = FakeRequest(
        monkeypatch,
        {
            "exec": {
                "stdout": "head\n[... 40000 characters omitted ...]\ntail\n",
                "stderr": "err\n[... 8000 characters omitted ...]\nend\n",
                "exit_code": 0,
                "process_state": "exited",
                "duration_ms": 42,
                "timed_out": False,
                "stdout_truncated": True,
                "stderr_truncated": True,
                "output_id": oid,
                "stdout_omitted_offset": 4000,
                "stdout_omitted_end": 44000,
                "stdout_cached_chars": 50000,
                "stdout_total_chars": 60000,
                "stderr_omitted_offset": 2000,
                "stderr_omitted_end": 10000,
                "stderr_cached_chars": 15000,
                "stderr_total_chars": 15000,
            },
            "output": {
                "stream": "stdout",
                "offset": 4000,
                "content": "middle line\n",
                "next_offset": 12000,
                "cached_chars": 50000,
                "total_chars": 60000,
                "omitted_start": 4000,
                "omitted_end": 44000,
                "omitted_only": True,
            },
        },
    )
    assert cli.main(["exec", "big"]) == 0
    out = capsys.readouterr().out
    assert (
        f"output_id={oid} (cached=50000/60000; omitted=4000..44000; "
        f"read omitted: ghosthand output {oid} --omitted-only; "
        f"stderr cached=15000/15000; omitted=2000..10000; "
        f"read omitted: ghosthand output {oid} --stream stderr --omitted-only)"
    ) in out

    assert cli.main(["output", oid, "--omitted-only", "--length", "15000"]) == 0
    assert fake.calls[-1]["params"] == {
        "output_id": oid,
        "stream": "stdout",
        "offset": 0,
        "length": 15000,
        "omitted_only": True,
    }
    assert capsys.readouterr().out == (
        "# stream=stdout offset=4000 next_offset=12000 cached_chars=50000 total_chars=60000 "
        "omitted=4000..44000 omitted_only=true capture_truncated=true\n"
        "middle line\n"
        "[stream=stdout offset=4000 next_offset=12000 cached_chars=50000 total_chars=60000 "
        "omitted=4000..44000 omitted_only=true capture_truncated=true]\n"
    )

    assert cli.main(["output", oid, "--omitted-only", "--json"]) == 0
    payload = json.loads(capsys.readouterr().out)
    assert payload["omitted_start"] == 4000
    assert payload["omitted_end"] == 44000
    assert payload["omitted_only"] is True


def test_job_list_humanized_age_duration_and_size(monkeypatch, capsys):
    now = 1_700_000_000.0
    monkeypatch.setattr(cli.time, "time", lambda: now)
    FakeRequest(
        monkeypatch,
        {
            "job_list": {
                "jobs": [
                    {
                        "job_id": "1" * 32,
                        "state": "running",
                        "exit_code": None,
                        "duration_ms": 6800,
                        "log_size": 0,
                        "created_at": now - 12,
                        "command": "make",
                    },
                    {
                        "job_id": "2" * 32,
                        "state": "exited",
                        "exit_code": 0,
                        "duration_ms": 135_000,
                        "log_size": 27 * 1024,
                        "created_at": now - 300,
                        "command": "pytest",
                    },
                    {
                        "job_id": "3" * 32,
                        "state": "exited",
                        "exit_code": 1,
                        "duration_ms": 3_660_000,
                        "log_size": 2 * 1024 * 1024,
                        "created_at": now - 3 * 86400,
                        "command": "train",
                    },
                ],
                "truncated": False,
                "total_jobs": 3,
            }
        },
    )
    assert cli.main(["job", "list"]) == 0
    lines = capsys.readouterr().out.splitlines()
    assert "6.8s" in lines[0] and "       0B" in lines[0] and "12s ago" in lines[0]
    assert "2m15s" in lines[1] and "   27KiB" in lines[1] and "5m ago" in lines[1]
    assert "1h01m" in lines[2] and "  2.0MiB" in lines[2] and "3d ago" in lines[2]


def test_format_bytes_adaptive_iec_and_rollover():
    assert cli._format_bytes(None) == "-"
    assert cli._format_bytes(-1) == "-"
    assert cli._format_bytes(True) == "-"
    assert cli._format_bytes(False) == "-"
    assert cli._format_bytes("1024") == "-"
    assert cli._format_bytes(0) == "0B"
    assert cli._format_bytes(512) == "512B"
    assert cli._format_bytes(1023) == "1023B"
    assert cli._format_bytes(1024) == "1KiB"
    assert cli._format_bytes(811 * 1024) == "811KiB"
    assert cli._format_bytes(1023 * 1024) == "1023KiB"
    assert cli._format_bytes(1024 * 1024 - 1) == "1.0MiB"
    assert cli._format_bytes(1024 * 1024) == "1.0MiB"
    assert cli._format_bytes(int(12.4 * 1024 * 1024)) == "12.4MiB"
    assert cli._format_bytes(1024**3 - 1) == "1.0GiB"
    assert cli._format_bytes(1024**3) == "1.0GiB"
    assert cli._format_bytes(int(1.5 * 1024**3)) == "1.5GiB"


def test_daemon_status_cli_shows_idle_connection_and_config_error(monkeypatch, capsys):
    FakeRequest(
        monkeypatch,
        {
            "daemon.status": {
                "pid": 42,
                "port": 5555,
                "uptime_seconds": 90,
                "idle_seconds": 15,
                "idle_timeout_seconds": 1200,
                "config_path": "C:/cfg/config.toml",
                "config_error": "Unknown key(s) in user config: bad",
                "sessions": [
                    {
                        "project_dir": "D:/proj-a",
                        "target": "dev@a:22",
                        "sudo_enabled": True,
                        "connected": True,
                    },
                    {
                        "project_dir": "D:/proj-b",
                        "target": "dev@b:22",
                        "sudo_enabled": False,
                        "connected": False,
                    },
                ],
            }
        },
    )
    assert cli.main(["daemon", "status"]) == 0
    lines = capsys.readouterr().out.splitlines()
    assert "uptime=90s idle=15s idle_timeout=1200s" in lines[0]
    assert lines[1] == "WARNING: config_error=Unknown key(s) in user config: bad"
    assert "sudo=on" in lines[2] and lines[2].endswith("connected")
    assert "sudo=off" in lines[3] and lines[3].endswith("idle")


def test_non_project_subcommands_reject_project_dir_and_skill_subparsers(tmp_path, capsys):
    # After subcommand: argparse rejects -C on non-project subcommands.
    for argv in (
        ["daemon", "status", "-C", str(tmp_path)],
        ["install", "-C", str(tmp_path)],
        ["uninstall", "-C", str(tmp_path)],
        ["skill", "status", "-C", str(tmp_path)],
        ["skill", "--project", "status"],
    ):
        assert cli.main(argv) == 2
        capsys.readouterr()

    # Before subcommand: main rejects -C cleanly with INVALID_ARGUMENT.
    for argv in (
        ["-C", str(tmp_path), "daemon", "status"],
        ["-C", str(tmp_path), "install"],
        ["-C", str(tmp_path), "uninstall"],
        ["-C", str(tmp_path), "skill", "status"],
    ):
        assert cli.main(argv) == 1
        assert "ERROR [INVALID_ARGUMENT]" in capsys.readouterr().err


def test_init_dispatch_passes_through(tmp_path, capsys):
    target = tmp_path / "wsl-project"
    assert cli.main(["init", "wsl", str(target), "--distro", "Ubuntu-22.04", "--with-skill"]) == 0
    assert (target / ".ghosthand.env").is_file()
    assert (target / ".agents" / "skills" / "ghosthand" / "SKILL.md").is_file()
    assert "Initialized ghosthand (wsl)" in capsys.readouterr().out
    assert cli.main(["init", "--help"]) == 0
    assert "ghosthand init" in capsys.readouterr().out


def test_global_options_before_init_are_rejected(tmp_path, monkeypatch, capsys):
    monkeypatch.chdir(tmp_path)
    target = tmp_path / "proj"
    for argv in (
        ["-C", str(target), "init", "wsl"],
        [f"-C{target}", "init", "wsl", str(target)],
        ["--json", "init", "ssh", str(target)],
    ):
        assert cli.main(argv) == 1
        err = capsys.readouterr().err
        assert err.startswith("ERROR [INVALID_ARGUMENT]") and "ghosthand init <ssh|wsl> [target_dir]" in err
    assert list(tmp_path.iterdir()) == []


def test_real_daemon_spawn_status_and_stop(tmp_path):
    env = {
        **os.environ,
        "GHOSTHAND_STATE_DIR": str(tmp_path / "state"),
        "APPDATA": str(tmp_path / "config"),
        "XDG_CONFIG_HOME": str(tmp_path / "config"),
    }
    project = tmp_path / "plain"
    project.mkdir()

    def ghosthand(*args):
        return subprocess.run(
            [sys.executable, "-m", "ghosthand.cli", *args],
            capture_output=True,
            text=True,
            env=env,
            timeout=60,
            check=False,
        )

    try:
        first = ghosthand("-C", str(project), "ls")
        assert first.returncode == 1
        assert first.stderr.startswith("ERROR [CONFIG_MISSING]")
        status = json.loads(ghosthand("daemon", "status", "--json").stdout)
        assert status["running"] is True and status["sessions"] == []
        again = ghosthand("-C", str(project), "ls", "--json")
        assert json.loads(again.stderr)["error_code"] == "CONFIG_MISSING"
        assert json.loads(ghosthand("daemon", "status", "--json").stdout)["pid"] == status["pid"]
        assert ghosthand("daemon", "stop").stdout == "daemon stopped\n"
    finally:
        ghosthand("daemon", "stop")
    for _ in range(100):
        if not (tmp_path / "state" / "daemon.json").exists():
            break
        time.sleep(0.05)
    assert ghosthand("daemon", "status").stdout == "daemon not running\n"


def test_exec_and_job_start_from_file(monkeypatch, capsys, tmp_path):
    job_id = "c" * 32
    fake = FakeRequest(
        monkeypatch,
        {
            "exec": {
                "stdout": "你好\n",
                "stderr": "",
                "exit_code": 0,
                "process_state": "exited",
                "duration_ms": 4,
                "timed_out": False,
            },
            "job_start": {"job_id": job_id, "state": "running", "cwd": "/srv/app/sub"},
        },
    )
    script = tmp_path / "deploy.sh"
    # UTF-8 BOM + CRLF + Chinese characters + multiline shell commands (PowerShell 5.1 style).
    script.write_bytes(
        "\ufeffset -eu\r\necho '部署开始：中文参数'\r\npython3 -c \"print('完成')\"\r\n".encode(
            "utf-8"
        )
    )
    expected_cmd = "set -eu\necho '部署开始：中文参数'\npython3 -c \"print('完成')\"\n"

    assert cli.main(["exec", "--from-file", str(script), "--cwd", "sub", "--timeout", "45"]) == 0
    assert fake.calls[-1]["params"] == {
        "command": expected_cmd,
        "cwd": "sub",
        "timeout": 45,
    }
    assert capsys.readouterr().out == "你好\n"

    assert cli.main(["job", "start", "--from-file", str(script), "--cwd", "sub"]) == 0
    assert fake.calls[-1]["params"] == {"command": expected_cmd, "cwd": "sub"}
    assert f"job_id={job_id}" in capsys.readouterr().out

    assert cli.main(["job", "start", "--from-file", str(script)]) == 0
    assert fake.calls[-1]["params"] == {"command": expected_cmd, "cwd": "."}
    capsys.readouterr()

    calls_before = len(fake.calls)
    # Conflict with positional words / -- separator.
    for bad_1 in (
        ["exec", "--from-file", str(script), "echo", "hi"],
        ["exec", "--from-file", str(script), "--", "echo", "hi"],
        ["job", "start", "--from-file", str(script), "make"],
        ["exec", "--from-file", str(tmp_path / "missing.sh")],
    ):
        assert cli.main(bad_1) == 1
        assert "ERROR [INVALID_ARGUMENT]" in capsys.readouterr().err

    bad_bin = tmp_path / "bad.bin"
    bad_bin.write_bytes(b"\xff\xfe\x00not-utf8")
    assert cli.main(["exec", "--from-file", str(bad_bin)]) == 1
    assert "ERROR [INVALID_ARGUMENT]" in capsys.readouterr().err

    # Conflict with --stdin / --argv, and removed legacy --script-file alias rejected.
    for bad_2 in (
        ["exec", "--from-file", str(script), "--stdin"],
        ["exec", "--from-file", str(script), "--argv", "--", "ls"],
        ["job", "start", "--from-file", str(script), "--stdin"],
        ["job", "start", "--from-file", str(script), "--argv", "--", "ls"],
        ["exec", "--script-file", str(script)],
        ["job", "start", "--script-file", str(script)],
    ):
        assert cli.main(bad_2) == 2
        capsys.readouterr()
    assert len(fake.calls) == calls_before


def test_pull_and_push_cli(monkeypatch, capsys, tmp_path):
    monkeypatch.chdir(tmp_path)
    fake = FakeRequest(
        monkeypatch,
        {
            "pull": lambda params: {
                "path": f"/srv/app/{params['rel_path']}",
                "local_path": params["local_path"],
                "bytes_transferred": 4096,
                "sha256": SHA,
            },
            "push": lambda params: {
                "path": f"/srv/app/{params['rel_path']}",
                "local_path": params["local_path"],
                "bytes_transferred": 8192,
                "sha256": SHA,
                "atomic_method": "hardlink" if params.get("create_only") else "posix_rename",
            },
        },
    )

    # pull without local_path resolves cwd as absolute local_path.
    assert cli.main(["pull", "releases/app.tar.gz"]) == 0
    assert fake.calls[-1]["params"] == {
        "rel_path": "releases/app.tar.gz",
        "local_path": str(tmp_path.resolve()),
        "force": False,
    }
    assert capsys.readouterr().out == (
        f"ok path=/srv/app/releases/app.tar.gz local_path={tmp_path.resolve()} "
        f"bytes_transferred=4096 sha256={SHA}\n"
    )

    # pull with relative local_path and --force + --json.
    out_file = tmp_path / "sub" / "out.bin"
    assert cli.main(["pull", "data/model.bin", "sub/out.bin", "--force"]) == 0
    assert fake.calls[-1]["params"] == {
        "rel_path": "data/model.bin",
        "local_path": str(out_file.resolve()),
        "force": True,
    }
    assert capsys.readouterr().out == (
        f"ok path=/srv/app/data/model.bin local_path={out_file.resolve()} "
        f"bytes_transferred=4096 sha256={SHA}\n"
    )

    assert cli.main(["pull", "data/model.bin", str(out_file), "--json"]) == 0
    pulled_json = json.loads(capsys.readouterr().out)
    assert pulled_json["bytes_transferred"] == 4096
    assert pulled_json["local_path"] == str(out_file.resolve())

    # push with relative local_path, --sha256, --create-only, and --json.
    local_src = tmp_path / "build.bin"
    local_src.write_bytes(b"bin")
    assert cli.main(["push", "build.bin", "dist/build.bin"]) == 0
    assert fake.calls[-1]["params"] == {
        "local_path": str(local_src.resolve()),
        "rel_path": "dist/build.bin",
        "create_only": False,
    }
    assert capsys.readouterr().out == (
        f"ok local_path={local_src.resolve()} path=/srv/app/dist/build.bin "
        f"bytes_transferred=8192 sha256={SHA} atomic_method=posix_rename\n"
    )

    assert cli.main(["push", str(local_src), "dist/build.bin", "--sha256", SHA]) == 0
    assert fake.calls[-1]["params"] == {
        "local_path": str(local_src.resolve()),
        "rel_path": "dist/build.bin",
        "expected_sha256": SHA,
        "create_only": False,
    }
    capsys.readouterr()

    assert cli.main(["push", str(local_src), "dist/build.bin", "--create-only", "--json"]) == 0
    assert fake.calls[-1]["params"] == {
        "local_path": str(local_src.resolve()),
        "rel_path": "dist/build.bin",
        "create_only": True,
    }
    pushed_json = json.loads(capsys.readouterr().out)
    assert pushed_json["atomic_method"] == "hardlink"

    calls_before = len(fake.calls)
    assert (
        cli.main(
            ["push", str(local_src), "dist/build.bin", "--sha256", SHA, "--create-only"]
        )
        == 2
    )
    capsys.readouterr()
    assert cli.main(["pull", "data/model.bin", ""]) == 1
    assert "ERROR [INVALID_ARGUMENT]" in capsys.readouterr().err
    assert cli.main(["push", "", "dist/build.bin"]) == 1
    assert "ERROR [INVALID_ARGUMENT]" in capsys.readouterr().err
    assert len(fake.calls) == calls_before


def test_exec_max_output_chars_cli(monkeypatch, capsys):
    result = {
        "stdout": "ok\n",
        "stderr": "",
        "exit_code": 0,
        "process_state": "exited",
        "duration_ms": 3,
        "timed_out": False,
    }
    fake = FakeRequest(monkeypatch, {"exec": lambda _params: dict(result)})

    # Omitting --max-output-chars omits max_output_chars from RPC params.
    assert cli.main(["exec", "echo", "hi"]) == 0
    assert fake.calls[-1]["params"] == {"command": "echo hi", "cwd": ".", "timeout": 30}
    assert "max_output_chars" not in fake.calls[-1]["params"]
    capsys.readouterr()

    # Passing --max-output-chars forwards it cleanly alongside --cwd and --timeout.
    assert (
        cli.main(
            [
                "exec",
                "--cwd",
                "sub",
                "--timeout",
                "12",
                "--max-output-chars",
                "4000",
                "--",
                "ls",
                "-la",
            ]
        )
        == 0
    )
    assert fake.calls[-1]["params"] == {
        "command": "ls -la",
        "cwd": "sub",
        "timeout": 12,
        "max_output_chars": 4000,
    }
    assert capsys.readouterr().out == "ok\n"

    # Non-integer --max-output-chars is rejected by argparse before calling daemon.
    calls_before = len(fake.calls)
    assert cli.main(["exec", "--max-output-chars", "abc", "echo", "hi"]) == 2
    assert len(fake.calls) == calls_before
    capsys.readouterr()

    # --help documents --max-output-chars concisely.
    assert cli.main(["exec", "--help"]) == 0
    help_text = capsys.readouterr().out
    assert "--max-output-chars" in help_text
    assert "SSH_MAX_OUTPUT_CHARS" in help_text


def test_search_cli_timeout_and_empty_stderr_messages(monkeypatch, capsys):
    fake = FakeRequest(
        monkeypatch,
        {
            "search": {
                "matches": [],
                "truncated": False,
                "exit_code": None,
                "timed_out": True,
                "duration_ms": 30000,
                "process_state": "terminated",
                "stderr": "",
            }
        },
    )
    assert cli.main(["search", "needle"]) == 1
    captured = capsys.readouterr()
    assert captured.out == ""
    assert (
        captured.err
        == "ERROR [TIMEOUT]: Search timed out after 30000ms (process_state=terminated)\n"
    )

    # JSON mode keeps stderr empty and prints structured result to stdout.
    assert cli.main(["search", "needle", "--json"]) == 1
    captured = capsys.readouterr()
    assert captured.err == ""
    assert json.loads(captured.out)["timed_out"] is True

    # Non-timeout failure with empty stderr prints ERROR [SEARCH_FAILED].
    fake.results["search"] = {
        "matches": [],
        "truncated": False,
        "exit_code": 2,
        "timed_out": False,
        "stderr": "",
    }
    assert cli.main(["search", "needle"]) == 1
    captured = capsys.readouterr()
    assert captured.out == ""
    assert captured.err == "ERROR [SEARCH_FAILED]: Search exited with code 2\n"


def test_version_flag_fast_path_imports_only_stdlib_and_version_module(tmp_path):
    script = r"""
import json, subprocess as sp, sys
calls = []
orig_popen = sp.Popen
def fail_popen(*a, **k):
    calls.append((a, k))
    raise AssertionError("must not spawn subprocess")
sp.Popen = fail_popen
from ghosthand.cli import main
code = main(["--version"])
banned = sorted(
    m
    for m in (
        "asyncssh", "pydantic", "mcp", "dotenv", "anyio",
        "ghosthand.daemon", "ghosthand.project", "ghosthand.settings",
        "ghosthand.errors", "ghosthand.install", "ghosthand.skill",
        "ghosthand.update", "ghosthand._git",
    )
    if m in sys.modules
)
print(json.dumps({"code": code, "banned": banned, "has_version": "ghosthand._version" in sys.modules, "spawns": len(calls)}))
"""
    done = subprocess.run(
        [sys.executable, "-c", script],
        capture_output=True,
        text=True,
        timeout=60,
        check=False,
    )
    assert done.returncode == 0, done.stderr
    lines = done.stdout.strip().splitlines()
    assert lines[0].startswith("ghosthand ")
    report = json.loads(lines[-1])
    assert report == {"code": 0, "banned": [], "has_version": True, "spawns": 0}


def test_version_flags_argument_handling_and_passthrough(monkeypatch, capsys, tmp_path):
    from ghosthand._version import __version__

    fake = FakeRequest(
        monkeypatch,
        {
            "exec": {
                "stdout": "Python 3.13\n",
                "stderr": "",
                "exit_code": 0,
                "process_state": "exited",
                "duration_ms": 1,
                "timed_out": False,
            }
        },
    )

    for argv in (["-V"], ["--version"]):
        assert cli.main(argv) == 0
        assert capsys.readouterr().out == f"ghosthand {__version__}\n"

    for argv in (
        ["--version", "--json"],
        ["--json", "--version"],
        ["-V", "--json"],
        ["--json", "-V"],
    ):
        assert cli.main(argv) == 0
        assert json.loads(capsys.readouterr().out) == {
            "name": "ghosthand",
            "version": __version__,
        }

    # Reject -C/--project-dir and extra arguments/subcommands after -V/--version.
    for bad in (
        ["-C", str(tmp_path), "--version"],
        [f"--project-dir={tmp_path}", "-V"],
        ["--version", "-C", str(tmp_path)],
        ["--version", "ls"],
        ["--version", "init"],
        ["-V", "foo"],
        ["--version", "--json", "extra"],
    ):
        assert cli.main(bad) == 1
        err = capsys.readouterr().err
        assert "INVALID_ARGUMENT" in err

    # JSON error output when --json is combined with rejected -V arguments.
    assert cli.main(["--json", "-V", "ls"]) == 1
    assert json.loads(capsys.readouterr().err)["error_code"] == "INVALID_ARGUMENT"

    # Empty argv and `ls --version` still fail with exit code 2.
    assert cli.main([]) == 2
    capsys.readouterr()
    assert cli.main(["ls", "--version"]) == 2
    capsys.readouterr()

    # Root --help lists -V / --version.
    assert cli.main(["--help"]) == 0
    help_text = capsys.readouterr().out
    assert "-V, --version" in help_text

    # `exec -- python --version` passes --version straight to the remote command.
    assert cli.main(["exec", "--", "python", "--version"]) == 0
    assert fake.calls[-1]["params"]["command"] == "python --version"
    assert capsys.readouterr().out == "Python 3.13\n"


def test_version_subcommand_and_daemon_mismatch_warning(monkeypatch, capsys, tmp_path):
    from ghosthand import update
    from ghosthand._version import __version__

    # Reject -C with version and update.
    for bad in (
        ["-C", str(tmp_path), "version"],
        ["-C", str(tmp_path), "update", "--check"],
    ):
        assert cli.main(bad) == 1
        assert "ERROR [INVALID_ARGUMENT]" in capsys.readouterr().err
    for bad_after in (
        ["version", "-C", str(tmp_path)],
        ["update", "-C", str(tmp_path)],
    ):
        assert cli.main(bad_after) == 2
        capsys.readouterr()

    # Mismatched running daemon warns in both `ghosthand version` and `ghosthand daemon status`.
    sample_info = {
        "name": "ghosthand",
        "version": __version__,
        "code_version": __version__,
        "installed_version": __version__,
        "install_mode": "editable",
        "installer": "uv",
        "source_dir": str(tmp_path),
        "git_commit": "a" * 40,
        "python": "3.13.14",
        "executable": sys.executable,
        "launcher": None,
        "daemon": {
            "running": True,
            "pid": 999,
            "version": "0.0.9",
            "git_commit": "b" * 40,
            "mismatch": True,
        },
    }
    monkeypatch.setattr(update, "version_info", lambda: sample_info)
    assert cli.main(["version"]) == 0
    out = capsys.readouterr().out
    assert f"ghosthand {__version__}" in out
    assert "install_mode: editable (installer: uv)" in out
    assert "run 'ghosthand daemon stop'" in out

    assert cli.main(["version", "--json"]) == 0
    assert json.loads(capsys.readouterr().out) == sample_info

    # `daemon status` warns when daemon commit differs, and stays quiet when matching.
    from ghosthand import _git

    monkeypatch.setattr(_git, "read_git_commit", lambda repo_dir=None: "a" * 40)
    fake = FakeRequest(
        monkeypatch,
        {
            "daemon.status": {
                "pid": 42,
                "port": 5555,
                "uptime_seconds": 10,
                "idle_seconds": 2,
                "idle_timeout_seconds": 1200,
                "config_path": "C:/cfg/config.toml",
                "version": __version__,
                "git_commit": "b" * 40,
                "sessions": [],
            }
        },
    )
    assert cli.main(["daemon", "status"]) == 0
    assert "run 'ghosthand daemon stop'" in capsys.readouterr().out

    fake.results["daemon.status"]["git_commit"] = "a" * 40
    assert cli.main(["daemon", "status"]) == 0
    assert "run 'ghosthand daemon stop'" not in capsys.readouterr().out


def test_update_cli_option_validation(capsys):
    assert cli.main(["update", "--with-skill", "--no-skill"]) == 2
    capsys.readouterr()
    for bad in (["update", "--check", "--force"], ["update", "--no-skill", "--force"]):
        assert cli.main(bad) == 1
        assert "ERROR [INVALID_ARGUMENT]" in capsys.readouterr().err


def _b64(data: bytes | str) -> str:
    raw = data.encode() if isinstance(data, str) else data
    return base64.b64encode(raw).decode("ascii")


def test_exec_and_job_start_default_argv_and_shell_modes(monkeypatch, capsys):
    job_id = "d" * 32
    fake = FakeRequest(
        monkeypatch,
        {
            "exec": {
                "stdout": "ok\n",
                "stderr": "",
                "exit_code": 0,
                "process_state": "exited",
                "duration_ms": 2,
                "timed_out": False,
            },
            "job_start": {"job_id": job_id, "state": "running", "cwd": "/srv/app"},
        },
    )

    # Single word: default runs as raw shell string; --argv quotes even a single word.
    assert cli.main(["exec", "echo hi | wc -l"]) == 0
    assert fake.calls[-1]["params"]["command"] == "echo hi | wc -l"
    assert cli.main(["exec", "--", "echo hi | wc -l"]) == 0
    assert fake.calls[-1]["params"]["command"] == "echo hi | wc -l"
    assert cli.main(["exec", "--argv", "echo hi | wc -l"]) == 0
    assert fake.calls[-1]["params"]["command"] == "'echo hi | wc -l'"
    assert cli.main(["exec", "--shell", "echo hi | wc -l"]) == 0
    assert fake.calls[-1]["params"]["command"] == "echo hi | wc -l"

    # Multi-word: default POSIX-quotes each word (argv mode); --shell joins with spaces.
    assert cli.main(["exec", "--", "sh", "-c", 'ps aux | grep -iE "a|b"']) == 0
    assert fake.calls[-1]["params"]["command"] == 'sh -c \'ps aux | grep -iE "a|b"\''
    assert cli.main(["exec", "--", "python3", "-c", "print('a b')"]) == 0
    assert fake.calls[-1]["params"]["command"] == "python3 -c 'print('\"'\"'a b'\"'\"')'"
    assert cli.main(["exec", "--shell", "--", "echo", "a b", "|", "wc", "-c"]) == 0
    assert fake.calls[-1]["params"]["command"] == "echo a b | wc -c"

    # Same semantics for `job start`.
    assert cli.main(["job", "start", "python3 train.py > train.log 2>&1"]) == 0
    assert fake.calls[-1]["params"]["command"] == "python3 train.py > train.log 2>&1"
    assert cli.main(["job", "start", "--argv", "my script.sh"]) == 0
    assert fake.calls[-1]["params"]["command"] == "'my script.sh'"
    assert cli.main(["job", "start", "--", "sh", "-c", 'ps aux | grep -iE "a|b"']) == 0
    assert fake.calls[-1]["params"]["command"] == 'sh -c \'ps aux | grep -iE "a|b"\''
    assert cli.main(["job", "start", "--shell", "echo", "hi", "|", "cat"]) == 0
    assert fake.calls[-1]["params"]["command"] == "echo hi | cat"
    capsys.readouterr()

    # Empty positional command after flags / `--`.
    calls_before = len(fake.calls)
    for missing in (
        ["exec", "--"],
        ["exec", "--shell"],
        ["exec", "--shell", "--"],
        ["job", "start"],
        ["job", "start", "--argv"],
        ["job", "start", "--shell"],
    ):
        assert cli.main(missing) == 1
        assert "ERROR [INVALID_ARGUMENT]" in capsys.readouterr().err

    # Argparse mutual exclusions between --argv, --shell, --stdin, --stdin-b64, --command-b64, --from-file.
    for conflict in (
        ["exec", "--argv", "--shell", "ls"],
        ["exec", "--stdin", "--shell"],
        ["exec", "--stdin-b64", "--shell"],
        ["exec", "--stdin-b64", "--argv", "ls"],
        ["exec", "--stdin-b64", "--stdin"],
        ["exec", "--command-b64", _b64("ls"), "--shell"],
        ["exec", "--command-b64", _b64("ls"), "--argv"],
        ["exec", "--command-b64", _b64("ls"), "--stdin"],
        ["exec", "--command-b64", _b64("ls"), "--stdin-b64"],
        ["exec", "--command-b64", _b64("ls"), "--from-file", "x.sh"],
        ["job", "start", "--argv", "--shell", "make"],
        ["job", "start", "--stdin", "--shell"],
        ["job", "start", "--command-b64", _b64("make"), "--shell"],
        ["job", "start", "--command-b64", _b64("make"), "--stdin-b64"],
    ):
        assert cli.main(conflict) == 2
        capsys.readouterr()
    assert len(fake.calls) == calls_before


def test_write_base64_sources(monkeypatch, capsys):
    written = {
        "path": "/srv/app/zh.txt",
        "bytes_written": 12,
        "sha256": SHA,
        "atomic_method": "rename",
    }
    fake = FakeRequest(monkeypatch, {"write": written})

    # Exact UTF-8 bytes without trailing newline, plus BOM and CRLF preserved verbatim (strip_bom=False).
    exact_no_nl = "中文配置😀=1"
    set_stdin(monkeypatch, _b64(exact_no_nl).encode("ascii"))
    assert cli.main(["write", "zh.txt", "--stdin-b64"]) == 0
    assert fake.calls[-1]["params"] == {
        "rel_path": "zh.txt",
        "content": exact_no_nl,
        "create_only": False,
    }
    capsys.readouterr()

    bom_crlf = "\ufeff第一行\r\n第二行"
    wrapped_b64 = f"  {_b64(bom_crlf)[:8]}\r\n{_b64(bom_crlf)[8:]}  \r\n"
    set_stdin(monkeypatch, wrapped_b64.encode("ascii"))
    assert cli.main(["write", "zh.txt", "--stdin-b64", "--sha256", SHA]) == 0
    assert fake.calls[-1]["params"] == {
        "rel_path": "zh.txt",
        "content": bom_crlf,
        "expected_sha256": SHA,
        "create_only": False,
    }
    capsys.readouterr()

    # Empty Base64 (including whitespace-only stdin) writes an empty 0-byte file.
    set_stdin(monkeypatch, b"")
    assert cli.main(["write", "empty.txt", "--stdin-b64", "--create-only"]) == 0
    assert fake.calls[-1]["params"] == {
        "rel_path": "empty.txt",
        "content": "",
        "create_only": True,
    }
    set_stdin(monkeypatch, b"  \r\n\t ")
    assert cli.main(["write", "empty.txt", "--stdin-b64"]) == 0
    assert fake.calls[-1]["params"]["content"] == ""
    capsys.readouterr()

    # PowerShell 5.1 may prepend a UTF-8 BOM to piped stdin even for ASCII Base64.
    set_stdin(monkeypatch, b"\xef\xbb\xbf" + _b64("中文BOM测试").encode("ascii") + b"\r\n")
    assert cli.main(["write", "zh.txt", "--stdin-b64"]) == 0
    assert fake.calls[-1]["params"]["content"] == "中文BOM测试"
    capsys.readouterr()

    # Invalid Base64, non-ASCII Base64, and invalid UTF-8 bytes fail cleanly with INVALID_ARGUMENT.
    calls_before = len(fake.calls)
    for bad_stdin, expected_msg in (
        (b"abc\r\n", "stdin must be valid Base64"),
        (b"ab$c", "stdin must be valid Base64"),
        (b"====", "stdin must be valid Base64"),
        ("中文".encode(), "stdin must be ASCII Base64"),
        (b"\xef\xbb\xbf\xef\xbb\xbfaGVsbG8=", "stdin must be ASCII Base64"),
        (_b64(b"\xff\xfe\x80").encode("ascii"), "stdin must decode to valid UTF-8 text"),
    ):
        set_stdin(monkeypatch, bad_stdin)
        assert cli.main(["write", "zh.txt", "--stdin-b64"]) == 1
        err = capsys.readouterr().err
        assert "ERROR [INVALID_ARGUMENT]" in err and expected_msg in err

    # ASCII control chars treated as whitespace by str.split() (\x0b, \x0c, \x1c-\x1f) are rejected.
    for ctrl in ("\x0b", "\x0c", "\x1c", "\x1d", "\x1e", "\x1f"):
        for sample in (ctrl, f"aGVs{ctrl}bG8="):
            set_stdin(monkeypatch, sample.encode("ascii"))
            assert cli.main(["write", "zh.txt", "--stdin-b64"]) == 1
            err = capsys.readouterr().err
            assert "ERROR [INVALID_ARGUMENT]" in err
            assert "stdin must be valid Base64" in err

    # Mutual exclusions, dash-value normalization protection, and removed --content-b64 rejected.
    for bad_cli in (
        ["write", "zh.txt", "--stdin", "--stdin-b64"],
        ["write", "zh.txt", "--content", "a", "--stdin-b64"],
        ["write", "zh.txt", "--from-file", "f.txt", "--stdin-b64"],
        ["write", "zh.txt", "--content", "--stdin-b64"],
        ["write", "zh.txt", "--content-b64", _b64("b")],
    ):
        assert cli.main(bad_cli) == 2
        capsys.readouterr()
    assert len(fake.calls) == calls_before


def test_patch_base64_sources(monkeypatch, capsys):
    patched = {
        "path": "/srv/app/a.py",
        "bytes_written": 20,
        "sha256": SHA,
        "atomic_method": "posix_rename",
        "diff": "--- a/a.py\n+++ b/a.py\n",
        "diff_truncated": False,
    }
    fake = FakeRequest(monkeypatch, {"patch": patched})
    edits = [{"old_text": "旧标题", "new_text": "新标题 — 中文"}, {"old_text": "x", "new_text": ""}]
    json_with_bom = b"\xef\xbb\xbf" + json.dumps(edits, ensure_ascii=False).encode()

    # --stdin-b64 tolerates CRLF/whitespace in Base64 stream and strips UTF-8 BOM.
    b64_text = _b64(json_with_bom)
    set_stdin(monkeypatch, f"{b64_text[:12]}\r\n  {b64_text[12:]}\r\n".encode("ascii"))
    assert cli.main(["patch", "a.py", "--sha256", SHA, "--stdin-b64"]) == 0
    assert fake.calls[-1]["params"] == {
        "rel_path": "a.py",
        "edits": edits,
        "expected_sha256": SHA,
    }
    capsys.readouterr()

    calls_before = len(fake.calls)
    # Invalid Base64, non-ASCII Base64, invalid UTF-8, and invalid JSON (empty / non-array).
    for bad_stdin, expected_msg in (
        (b"bad!", "stdin must be valid Base64"),
        (b"bad=", "stdin must decode to valid UTF-8 text"),
        ("中文".encode(), "stdin must be ASCII Base64"),
        (b"", "Edits must be a JSON array"),
        (_b64("not json").encode("ascii"), "Edits must be a JSON array"),
        (
            _b64('{"old_text": "a", "new_text": "b"}').encode("ascii"),
            "Edits must be a JSON array",
        ),
    ):
        set_stdin(monkeypatch, bad_stdin)
        assert cli.main(["patch", "a.py", "--sha256", SHA, "--stdin-b64"]) == 1
        err = capsys.readouterr().err
        assert "ERROR [INVALID_ARGUMENT]" in err and expected_msg in err

    # Reject --new / --delete when --stdin-b64 is used.
    for bad_combo, expected_msg in (
        (
            ["patch", "a.py", "--sha256", SHA, "--stdin-b64", "--new", "y"],
            "--new requires --old",
        ),
        (
            ["patch", "a.py", "--sha256", SHA, "--stdin-b64", "--delete"],
            "--delete requires --old",
        ),
    ):
        set_stdin(monkeypatch, _b64("[]").encode("ascii"))
        assert cli.main(bad_combo) == 1
        assert expected_msg in capsys.readouterr().err

    # Mutual exclusions, dash-value normalization protection, and removed --edits-b64 rejected.
    for bad_cli in (
        ["patch", "a.py", "--sha256", SHA, "--stdin", "--stdin-b64"],
        ["patch", "a.py", "--sha256", SHA, "--edits-file", "e.json", "--stdin-b64"],
        ["patch", "a.py", "--sha256", SHA, "--old", "a", "--stdin-b64"],
        ["patch", "a.py", "--sha256", SHA, "--old", "--stdin-b64"],
        ["patch", "a.py", "--sha256", SHA, "--edits-b64", _b64("[]")],
    ):
        assert cli.main(bad_cli) == 2
        capsys.readouterr()
    assert len(fake.calls) == calls_before


def test_exec_and_job_start_base64_sources(monkeypatch, capsys):
    job_id = "e" * 32
    fake = FakeRequest(
        monkeypatch,
        {
            "exec": {
                "stdout": "完成\n",
                "stderr": "",
                "exit_code": 0,
                "process_state": "exited",
                "duration_ms": 3,
                "timed_out": False,
            },
            "job_start": {"job_id": job_id, "state": "running", "cwd": "/srv/app"},
        },
    )
    raw_script = "\ufeffset -eu\r\necho '中文部署脚本'\r\nprintf 'ok\\n'\r\n"
    expected_script = "set -eu\necho '中文部署脚本'\nprintf 'ok\\n'\n"
    script_b64 = _b64(raw_script)
    wrapped_b64 = f"{script_b64[:16]}\r\n{script_b64[16:]}\r\n"

    assert cli.main(["exec", "--command-b64", wrapped_b64, "--cwd", "sub"]) == 0
    assert fake.calls[-1]["params"] == {
        "command": expected_script,
        "cwd": "sub",
        "timeout": 30,
    }
    assert capsys.readouterr().out == "完成\n"

    set_stdin(monkeypatch, wrapped_b64.encode("ascii"))
    assert cli.main(["exec", "--stdin-b64"]) == 0
    assert fake.calls[-1]["params"]["command"] == expected_script
    capsys.readouterr()

    assert cli.main(["job", "start", "--command-b64", wrapped_b64, "--cwd", "sub"]) == 0
    assert fake.calls[-1]["params"] == {"command": expected_script, "cwd": "sub"}
    assert f"job_id={job_id}" in capsys.readouterr().out

    set_stdin(monkeypatch, wrapped_b64.encode("ascii"))
    assert cli.main(["job", "start", "--stdin-b64"]) == 0
    assert fake.calls[-1]["params"] == {"command": expected_script, "cwd": "."}
    capsys.readouterr()

    calls_before = len(fake.calls)
    # Conflict with positional words / `--` separator and invalid Base64 inputs.
    for bad in (
        ["exec", "--command-b64", script_b64, "echo", "hi"],
        ["exec", "--command-b64", script_b64, "--", "echo", "hi"],
        ["exec", "--command-b64", script_b64, "--"],
        ["exec", "--stdin-b64", "ls"],
        ["exec", "--stdin-b64", "--", "ls"],
        ["job", "start", "--command-b64", script_b64, "make"],
        ["job", "start", "--stdin-b64", "--", "make"],
        ["exec", "--command-b64", "not-valid-b64"],
        ["exec", "--command-b64", "中文"],
        ["exec", "--command-b64", _b64(b"\xff\xfe")],
        ["job", "start", "--command-b64", "not-valid-b64"],
    ):
        set_stdin(monkeypatch, script_b64.encode("ascii"))
        assert cli.main(bad) == 1
        assert "ERROR [INVALID_ARGUMENT]" in capsys.readouterr().err

    set_stdin(monkeypatch, "中文".encode())
    assert cli.main(["exec", "--stdin-b64"]) == 1
    assert "stdin must be ASCII Base64" in capsys.readouterr().err

    set_stdin(monkeypatch, b"bad===")
    assert cli.main(["job", "start", "--stdin-b64"]) == 1
    assert "stdin must be valid Base64" in capsys.readouterr().err
    assert len(fake.calls) == calls_before


def test_print_exec_flushes_stdout_before_stderr(monkeypatch):
    events: list[tuple[str, str]] = []

    class SpyStream:
        def __init__(self, name: str):
            self.name = name

        def write(self, text: str) -> int:
            events.append((f"{self.name}.write", text))
            return len(text)

        def flush(self) -> None:
            events.append((f"{self.name}.flush", ""))

    out_spy = SpyStream("stdout")
    err_spy = SpyStream("stderr")
    monkeypatch.setattr(sys, "stdout", out_spy)
    monkeypatch.setattr(sys, "stderr", err_spy)

    FakeRequest(
        monkeypatch,
        {
            "exec": {
                "stdout": "out-line\n",
                "stderr": "err-line\n",
                "exit_code": 0,
                "process_state": "exited",
                "duration_ms": 5,
                "timed_out": False,
            }
        },
    )
    assert cli.main(["exec", "cmd"]) == 0
    names = [name for name, _ in events]
    stdout_write_idx = names.index("stdout.write")
    stdout_flush_idx = names.index("stdout.flush")
    stderr_write_idx = names.index("stderr.write")
    assert stdout_write_idx < stdout_flush_idx < stderr_write_idx
    assert "".join(text for name, text in events if name == "stdout.write") == "out-line\n"
    assert "".join(text for name, text in events if name == "stderr.write") == "err-line\n"


def test_exec_merge_stderr_cli(monkeypatch, capsys):
    merged_result = {
        "stdout": "1:out\n2:err\n3:out\n",
        "stderr": "",
        "exit_code": 0,
        "process_state": "exited",
        "duration_ms": 4,
        "timed_out": False,
    }
    fake = FakeRequest(monkeypatch, {"exec": lambda _params: dict(merged_result)})

    # Omitted when flag is not passed (preserves backward compatibility).
    assert cli.main(["exec", "echo hi"]) == 0
    assert fake.calls[-1]["params"] == {"command": "echo hi", "cwd": ".", "timeout": 30}
    assert "merge_stderr" not in fake.calls[-1]["params"]
    capsys.readouterr()

    # Passed as merge_stderr=True when --merge-stderr is set.
    assert cli.main(["exec", "--merge-stderr", "echo hi; echo err >&2"]) == 0
    assert fake.calls[-1]["params"] == {
        "command": "echo hi; echo err >&2",
        "cwd": ".",
        "timeout": 30,
        "merge_stderr": True,
    }
    captured = capsys.readouterr()
    assert captured.out == "1:out\n2:err\n3:out\n"
    assert captured.err == ""

    # Works with --json as well.
    assert cli.main(["exec", "--merge-stderr", "--json", "--", "sh", "-c", "id"]) == 0
    assert fake.calls[-1]["params"] == {
        "command": "sh -c id",
        "cwd": ".",
        "timeout": 30,
        "merge_stderr": True,
    }
    assert json.loads(capsys.readouterr().out) == merged_result


def test_help_documents_remote_project_root_and_absolute_paths(capsys):
    for help_argv in (
        ["ls", "--help"],
        ["read", "--help"],
        ["write", "--help"],
        ["patch", "--help"],
        ["pull", "--help"],
        ["push", "--help"],
        ["exec", "--help"],
        ["job", "start", "--help"],
        ["sudo", "--help"],
    ):
        assert cli.main(help_argv) == 0
        text = capsys.readouterr().out
        assert "REMOTE_PROJECT_ROOT" in text
        assert "absolute POSIX path" in text

    assert cli.main(["exec", "--help"]) == 0
    exec_help = capsys.readouterr().out
    for flag in ("--merge-stderr", "--shell", "--argv", "--stdin-b64", "--command-b64"):
        assert flag in exec_help

    assert cli.main(["patch", "--help"]) == 0
    patch_help = capsys.readouterr().out
    for flag in ("--old-b64", "--new-b64", "--unified"):
        assert flag in patch_help
    compact_patch_help = " ".join(patch_help.split())
    assert "normalizes input CRLF to LF and matches LF remote files" in compact_patch_help
    assert "--old-b64/--new-b64" in compact_patch_help

    compact_exec_help = " ".join(exec_help.split())
    assert "pure ASCII or PowerShell 7 `pwsh` can pipe directly" in compact_exec_help
    assert "use --stdin-b64 for non-ASCII in Windows PowerShell 5.1" in compact_exec_help

    assert cli.main(["output", "--help"]) == 0
    output_help = capsys.readouterr().out
    compact_output_help = " ".join(output_help.split())
    assert "SSH_MAX_OUTPUT_CHARS" in compact_output_help
    assert "8000" in compact_output_help
    assert "200000" in compact_output_help

    assert cli.main(["job", "status", "--help"]) == 0
    job_status_help = capsys.readouterr().out
    compact_job_status_help = " ".join(job_status_help.split())
    assert "SSH_MAX_OUTPUT_CHARS" in compact_job_status_help
    assert "8000" in compact_job_status_help
    assert "200000" in compact_job_status_help

    assert cli.main(["read", "--help"]) == 0
    compact_read_help = " ".join(capsys.readouterr().out.split())
    assert "SSH_MAX_OUTPUT_CHARS" in compact_read_help
    assert "12000" in compact_read_help
    assert "200000" in compact_read_help

    assert "200000" in compact_exec_help
    assert "12000" in compact_exec_help


def test_patch_old_and_new_base64(monkeypatch, capsys, tmp_path):
    patched = {
        "path": "/srv/app/a.py",
        "bytes_written": 20,
        "sha256": SHA,
        "atomic_method": "posix_rename",
        "diff": "--- a/a.py\n+++ b/a.py\n",
        "diff_truncated": False,
    }
    fake = FakeRequest(monkeypatch, {"patch": patched})

    # --old-b64 + --new-b64 preserves exact UTF-8, Chinese, emoji, BOM, and CRLF verbatim.
    old_exact = "\ufeff旧标题😀\r\n第二行"
    new_exact = "\ufeff新标题🚀\r\n第二行\r\n"
    wrapped_old = f"  {_b64(old_exact)[:10]}\r\n{_b64(old_exact)[10:]}  "
    assert (
        cli.main(
            [
                "patch",
                "a.py",
                "--sha256",
                SHA,
                "--old-b64",
                wrapped_old,
                "--new-b64",
                _b64(new_exact),
            ]
        )
        == 0
    )
    assert fake.calls[-1]["params"] == {
        "rel_path": "a.py",
        "edits": [{"old_text": old_exact, "new_text": new_exact}],
        "expected_sha256": SHA,
    }
    capsys.readouterr()

    # Composable combinations: --old-b64 + --new (with leading dash), --old + --new-b64,
    # --old-b64 + --delete, and empty --new-b64 "".
    assert (
        cli.main(
            [
                "patch",
                "a.py",
                "--sha256",
                SHA,
                "--old-b64",
                _b64("- item1"),
                "--new",
                "- item2",
            ]
        )
        == 0
    )
    assert fake.calls[-1]["params"]["edits"] == [
        {"old_text": "- item1", "new_text": "- item2"}
    ]

    assert (
        cli.main(
            [
                "patch",
                "a.py",
                "--sha256",
                SHA,
                "--old",
                "- item1",
                "--new-b64",
                _b64("中文替换"),
            ]
        )
        == 0
    )
    assert fake.calls[-1]["params"]["edits"] == [
        {"old_text": "- item1", "new_text": "中文替换"}
    ]

    assert (
        cli.main(
            [
                "patch",
                "a.py",
                "--sha256",
                SHA,
                "--old-b64",
                _b64("remove me\r\n"),
                "--delete",
            ]
        )
        == 0
    )
    assert fake.calls[-1]["params"]["edits"] == [
        {"old_text": "remove me\r\n", "new_text": ""}
    ]

    assert (
        cli.main(
            [
                "patch",
                "a.py",
                "--sha256",
                SHA,
                "--old-b64",
                _b64("clear me"),
                "--new-b64",
                "",
            ]
        )
        == 0
    )
    assert fake.calls[-1]["params"]["edits"] == [
        {"old_text": "clear me", "new_text": ""}
    ]
    capsys.readouterr()

    # Validation errors (exit 1) without hitting daemon.
    calls_before = len(fake.calls)
    edits_file = tmp_path / "edits.json"
    edits_file.write_text("[]", encoding="utf-8")
    for bad_argv, expected_msg in (
        (
            ["patch", "a.py", "--sha256", SHA, "--old-b64", _b64("x")],
            "--old/--old-b64 requires --new, --new-b64, or --delete",
        ),
        (
            ["patch", "a.py", "--sha256", SHA, "--old-b64", "bad!", "--new", "y"],
            "--old-b64 must be valid Base64",
        ),
        (
            ["patch", "a.py", "--sha256", SHA, "--old-b64", "中文", "--new", "y"],
            "--old-b64 must be ASCII Base64",
        ),
        (
            [
                "patch",
                "a.py",
                "--sha256",
                SHA,
                "--old-b64",
                _b64(b"\xff\xfe"),
                "--delete",
            ],
            "--old-b64 must decode to valid UTF-8 text",
        ),
        (
            ["patch", "a.py", "--sha256", SHA, "--old", "x", "--new-b64", "bad!"],
            "--new-b64 must be valid Base64",
        ),
        (
            ["patch", "a.py", "--sha256", SHA, "--old", "x", "--new-b64", "中文"],
            "--new-b64 must be ASCII Base64",
        ),
        (
            [
                "patch",
                "a.py",
                "--sha256",
                SHA,
                "--old-b64",
                _b64("x"),
                "--new-b64",
                _b64(b"\x80\xfe"),
            ],
            "--new-b64 must decode to valid UTF-8 text",
        ),
        (
            ["patch", "a.py", "--sha256", SHA, "--stdin", "--new-b64", _b64("y")],
            "--new-b64 requires --old or --old-b64",
        ),
        (
            [
                "patch",
                "a.py",
                "--sha256",
                SHA,
                "--edits-file",
                str(edits_file),
                "--new-b64",
                _b64("y"),
            ],
            "--new-b64 requires --old or --old-b64",
        ),
    ):
        set_stdin(monkeypatch, b"[]")
        assert cli.main(bad_argv) == 1
        err = capsys.readouterr().err
        assert "ERROR [INVALID_ARGUMENT]" in err and expected_msg in err

    # Argparse mutual exclusions and dash-value normalization protection (exit 2).
    for bad_cli in (
        ["patch", "a.py", "--sha256", SHA, "--old", "a", "--old-b64", _b64("b"), "--new", "c"],
        ["patch", "a.py", "--sha256", SHA, "--old", "a", "--new", "b", "--new-b64", _b64("c")],
        ["patch", "a.py", "--sha256", SHA, "--old", "a", "--new-b64", _b64("c"), "--delete"],
        ["patch", "a.py", "--sha256", SHA, "--stdin", "--old-b64", _b64("a"), "--delete"],
        ["patch", "a.py", "--sha256", SHA, "--old", "--old-b64"],
        ["patch", "a.py", "--sha256", SHA, "--old", "--new-b64"],
        ["patch", "a.py", "--sha256", SHA, "--old", "--unified"],
    ):
        assert cli.main(bad_cli) == 2
        capsys.readouterr()
    assert len(fake.calls) == calls_before


def test_patch_unified_diff_mode(monkeypatch, capsys, tmp_path):
    patched = {
        "path": "/srv/app/a.py",
        "bytes_written": 30,
        "sha256": SHA,
        "atomic_method": "posix_rename",
        "diff": "--- a/a.py\n+++ b/a.py\n",
        "diff_truncated": False,
    }
    fake = FakeRequest(monkeypatch, {"patch": patched})

    # Standard git diff with headers and multiple hunks via --stdin.
    git_diff = (
        "\n"
        "diff --git a/a.py b/a.py\n"
        "old mode 100644\n"
        "new mode 100755\n"
        "index 1111111..2222222 100755\n"
        "--- a/a.py\n"
        "+++ b/a.py\n"
        "@@ -1,3 +1,3 @@ def first():\n"
        " def first():\n"
        "-    return 1\n"
        "+    return 2\n"
        " \n"
        "@@ -10,3 +10,4 @@ def second():\n"
        " def second():\n"
        "     x = '中文'\n"
        "+    y = '新增'\n"
        "     return x\n"
        "\n"
    )
    set_stdin(monkeypatch, b"\xef\xbb\xbf" + git_diff.encode("utf-8"))
    assert cli.main(["patch", "a.py", "--sha256", SHA, "--stdin", "--unified"]) == 0
    assert fake.calls[-1]["params"] == {
        "rel_path": "a.py",
        "edits": [
            {
                "old_text": "def first():\n    return 1\n\n",
                "new_text": "def first():\n    return 2\n\n",
            },
            {
                "old_text": "def second():\n    x = '中文'\n    return x\n",
                "new_text": "def second():\n    x = '中文'\n    y = '新增'\n    return x\n",
            },
        ],
        "expected_sha256": SHA,
    }
    capsys.readouterr()

    # Minimal @@ and @@ ... @@ headers + PowerShell CRLF without trailing newline -> LF with trailing newline.
    ps_diff = "@@\r\n alpha\r\n-beta\r\n+gamma\r\n@@ section @@\r\n keep\r\n-drop"
    set_stdin(monkeypatch, _b64(ps_diff).encode("ascii"))
    assert cli.main(["patch", "a.py", "--sha256", SHA, "--stdin-b64", "--unified"]) == 0
    assert fake.calls[-1]["params"]["edits"] == [
        {"old_text": "alpha\nbeta\n", "new_text": "alpha\ngamma\n"},
        {"old_text": "keep\ndrop\n", "new_text": "keep\n"},
    ]

    # --edits-file with diff -u headers and pure insertion with context.
    diff_file = tmp_path / "change.patch"
    diff_file.write_bytes(
        b"\xef\xbb\xbf"
        b"--- a.py\t2026-01-01\r\n"
        b"+++ a.py\t2026-01-02\r\n"
        b"@@ -1,2 +1,4 @@\r\n"
        b" header\r\n"
        b"+inserted1\r\n"
        b"+\r\n"
        b" footer\r\n"
    )
    assert (
        cli.main(
            [
                "patch",
                "a.py",
                "--sha256",
                SHA,
                "--edits-file",
                str(diff_file),
                "--unified",
            ]
        )
        == 0
    )
    assert fake.calls[-1]["params"]["edits"] == [
        {
            "old_text": "header\nfooter\n",
            "new_text": "header\ninserted1\n\nfooter\n",
        }
    ]

    # --stdin-b64 with context/removed/added lines containing --- / +++ / @@ and pure deletion.
    tricky_diff = (
        "@@ -1,6 +1,5 @@\n"
        " ---\n"
        " +++\n"
        " @@ -1,2 +1,2 @@\n"
        "--- old banner\n"
        "+++ new banner\n"
        "-@@ old marker\n"
        "+@@ new marker\n"
        "-removed line\n"
    )
    set_stdin(monkeypatch, _b64(tricky_diff).encode("ascii"))
    assert (
        cli.main(
            [
                "patch",
                "a.py",
                "--sha256",
                SHA,
                "--stdin-b64",
                "--unified",
            ]
        )
        == 0
    )
    assert fake.calls[-1]["params"]["edits"] == [
        {
            "old_text": (
                "---\n"
                "+++\n"
                "@@ -1,2 +1,2 @@\n"
                "-- old banner\n"
                "@@ old marker\n"
                "removed line\n"
            ),
            "new_text": (
                "---\n"
                "+++\n"
                "@@ -1,2 +1,2 @@\n"
                "++ new banner\n"
                "@@ new marker\n"
            ),
        }
    ]

    # `\ No newline at end of file` on removed line, added line, both, and context line.
    for diff_text, expected_old, expected_new in (
        (
            "@@ -1,2 +1,2 @@\n line1\n-old_end\n\\ No newline at end of file\n+new_end\n",
            "line1\nold_end",
            "line1\nnew_end\n",
        ),
        (
            "@@ -1,2 +1,2 @@\n line1\n-old_end\n+new_end\n\\ No newline at end of file\n",
            "line1\nold_end\n",
            "line1\nnew_end",
        ),
        (
            "@@ -1,2 +1,2 @@\n line1\n-old_end\n\\ No newline at end of file\n+new_end\n\\ No newline at end of file\n",
            "line1\nold_end",
            "line1\nnew_end",
        ),
        (
            "@@ -1,2 +1,2 @@\n-old1\n+new1\n tail_no_nl\n\\ No newline at end of file\n",
            "old1\ntail_no_nl",
            "new1\ntail_no_nl",
        ),
    ):
        set_stdin(monkeypatch, _b64(diff_text).encode("ascii"))
        assert (
            cli.main(
                [
                    "patch",
                    "a.py",
                    "--sha256",
                    SHA,
                    "--stdin-b64",
                    "--unified",
                ]
            )
            == 0
        )
        assert fake.calls[-1]["params"]["edits"] == [
            {"old_text": expected_old, "new_text": expected_new}
        ]
    capsys.readouterr()

    # Rejections: invalid unified diffs and invalid flag combinations.
    calls_before = len(fake.calls)
    for bad_diff, expected_msg in (
        ("", "Unified diff contains no @@ hunks"),
        ("\n\n", "Unified diff contains no @@ hunks"),
        (
            "diff --git a/a.py b/a.py\n--- a/a.py\n+++ b/a.py\n",
            "Unified diff contains no @@ hunks",
        ),
        (
            "@@ -0,0 +1,2 @@\n+added1\n+added2\n",
            "Unified diff hunk 1 has no context or removed lines (old_text cannot be empty)",
        ),
        (
            "@@\n a\n-b\n+c\n@@\n+only_added\n",
            "Unified diff hunk 2 has no context or removed lines (old_text cannot be empty)",
        ),
        (
            (
                "diff --git a/a.py b/a.py\n--- a/a.py\n+++ b/a.py\n@@ -1 +1 @@\n-a\n+b\n"
                "diff --git a/b.py b/b.py\n--- a/b.py\n+++ b/b.py\n@@ -1 +1 @@\n-c\n+d\n"
            ),
            "Unified diff must target a single file",
        ),
        (
            (
                "diff --git a/a.py b/a.py\nold mode 100644\nnew mode 100755\n"
                "diff --git a/b.py b/b.py\n@@ -1 +1 @@\n-c\n+d\n"
            ),
            "Unified diff must target a single file",
        ),
        ("random text\n@@\n-a\n+b\n", "Unexpected line before first @@ hunk"),
        ("@@\n a\n\n-b\n+c\n", "Unexpected empty line in unified diff hunk 1"),
        ("@@\n a\ngarbage\n-b\n+c\n", "Invalid line in unified diff hunk 1"),
        ("@@\n\\ No newline at end of file\n-a\n+b\n", "Unexpected no-newline marker"),
        (
            "@@\n-a\n\\ No newline at end of file\n\\ No newline at end of file\n+b\n",
            "Unexpected no-newline marker",
        ),
        ("@@ -1,2 +1,2\n-a\n+b\n", "Unexpected line before first @@ hunk"),
        # Truncated standard hunk must not silently delete lines.
        ("@@ -1 +1 @@\n-old\n", "line count mismatch"),
        # Extra lines beyond declared hunk count must be rejected.
        ("@@ -1 +1 @@\n-old\n+new\n extra\n", "exceeds declared line count"),
        # Concatenated diff -u targeting two files (without diff --git) must be rejected.
        (
            (
                "--- a/f1.py\n+++ b/f1.py\n@@ -1 +1 @@\n-a\n+b\n"
                "--- a/f2.py\n+++ b/f2.py\n@@ -1 +1 @@\n-c\n+d\n"
            ),
            "Unified diff must target a single file",
        ),
        # Duplicate --- header in preamble must be rejected.
        (
            "--- a/f1.py\n--- a/f2.py\n+++ b/f2.py\n@@ -1 +1 @@\n-a\n+b\n",
            "Unified diff must target a single file",
        ),
        # Strict validation of backslash marker: arbitrary \junk must not strip newline.
        ("@@ -1 +1 @@\n-old\n+new\n\\junk\n", "Invalid line in unified diff hunk 1"),
        # Malformed numeric hunk header must not silently degrade to bare @@.
        ("@@ -1,abc +1,1 @@\n-a\n+b\n", "Unexpected line before first @@ hunk"),
    ):
        set_stdin(monkeypatch, _b64(bad_diff).encode("ascii"))
        assert (
            cli.main(
                [
                    "patch",
                    "a.py",
                    "--sha256",
                    SHA,
                    "--stdin-b64",
                    "--unified",
                ]
            )
            == 1
        )
        err = capsys.readouterr().err
        assert "ERROR [INVALID_ARGUMENT]" in err and expected_msg in err

    # Reject combining --unified with --old, --old-b64, --new, --new-b64, or --delete.
    for bad_combo in (
        ["patch", "a.py", "--sha256", SHA, "--old", "a", "--new", "b", "--unified"],
        ["patch", "a.py", "--sha256", SHA, "--old", "a", "--delete", "--unified"],
        ["patch", "a.py", "--sha256", SHA, "--old", "a", "--unified"],
        [
            "patch",
            "a.py",
            "--sha256",
            SHA,
            "--old-b64",
            _b64("a"),
            "--new-b64",
            _b64("b"),
            "--unified",
        ],
        [
            "patch",
            "a.py",
            "--sha256",
            SHA,
            "--old-b64",
            _b64("a"),
            "--delete",
            "--unified",
        ],
        ["patch", "a.py", "--sha256", SHA, "--stdin", "--unified", "--new", "b"],
        [
            "patch",
            "a.py",
            "--sha256",
            SHA,
            "--stdin",
            "--unified",
            "--new-b64",
            _b64("b"),
        ],
        ["patch", "a.py", "--sha256", SHA, "--stdin", "--unified", "--delete"],
    ):
        set_stdin(monkeypatch, b"@@\n-a\n+b\n")
        assert cli.main(bad_combo) == 1
        err = capsys.readouterr().err
        assert "ERROR [INVALID_ARGUMENT]" in err and "--unified cannot be combined" in err
    assert len(fake.calls) == calls_before


def test_sudo_cli_stderr_notices_in_text_and_json_modes(monkeypatch, capsys):
    sudo_ok = {
        "stdout": "uid=0(root)\n",
        "stderr": "",
        "exit_code": 0,
        "process_state": "exited",
        "duration_ms": 12,
        "timed_out": False,
    }
    recorded_calls: list[dict[str, object]] = []

    def fake_request(action, params=None, *, project_dir=None, start=True, on_event=None):
        recorded_calls.append(
            {
                "action": action,
                "params": params,
                "project_dir": project_dir,
                "start": start,
                "on_event": on_event,
            }
        )
        if on_event is not None:
            on_event({"event": "sudo_approval_waiting", "timeout_seconds": 120})
            on_event({"event": "sudo_approved"})
        return dict(sudo_ok)

    monkeypatch.setattr(cli, "request", fake_request)

    # Text mode passes on_event and prints both notices to stderr while keeping stdout clean.
    assert cli.main(["sudo", "--", "/usr/bin/id"]) == 0
    captured = capsys.readouterr()
    assert captured.out == "uid=0(root)\n"
    assert captured.err.splitlines() == [
        "[ghosthand] waiting for Windows sudo approval (timeout 120s)...",
        "[ghosthand] sudo approved; running remote command...",
    ]
    assert recorded_calls[-1]["on_event"] is not None
    call_params = recorded_calls[-1]["params"]
    assert isinstance(call_params, dict) and "on_event" not in call_params

    # --json mode MUST NOT pass on_event and emits zero stderr notices on success.
    assert cli.main(["sudo", "--json", "--", "/usr/bin/id"]) == 0
    captured = capsys.readouterr()
    assert json.loads(captured.out) == sudo_ok
    assert captured.err == ""
    assert recorded_calls[-1]["on_event"] is None

    # --json mode on APPROVAL_CANCELLED keeps stderr 100% pure JSON.
    def fake_cancelled(action, params=None, *, project_dir=None, start=True, on_event=None):
        recorded_calls.append({"action": action, "params": params, "on_event": on_event})
        if on_event is not None:
            on_event({"event": "sudo_approval_waiting", "timeout_seconds": 120})
        raise ClientError(
            "APPROVAL_CANCELLED",
            "User cancelled sudo approval",
            {"process_state": "not_started"},
        )

    monkeypatch.setattr(cli, "request", fake_cancelled)

    assert cli.main(["sudo", "--json", "--", "/usr/bin/id"]) == 1
    captured = capsys.readouterr()
    assert captured.out == ""
    assert recorded_calls[-1]["on_event"] is None
    err_json = json.loads(captured.err)
    assert err_json["error_code"] == "APPROVAL_CANCELLED"
    assert err_json["details"]["process_state"] == "not_started"

    # Text mode on APPROVAL_CANCELLED prints only waiting notice + formatted error (no approved notice).
    assert cli.main(["sudo", "--", "/usr/bin/id"]) == 1
    captured = capsys.readouterr()
    assert captured.out == ""
    assert "[ghosthand] waiting for Windows sudo approval (timeout 120s)..." in captured.err
    assert "sudo approved" not in captured.err
    assert "ERROR [APPROVAL_CANCELLED]: User cancelled sudo approval" in captured.err


def test_sudo_cli_event_notice_flushes_and_handles_timeout_variants(monkeypatch):
    ops: list[tuple[str, str]] = []

    class SpyErr:
        def write(self, text: str) -> int:
            ops.append(("write", text))
            return len(text)

        def flush(self) -> None:
            ops.append(("flush", ""))

    monkeypatch.setattr(sys, "stderr", SpyErr())
    cli._print_sudo_event({"event": "sudo_approval_waiting", "timeout_seconds": 90})
    cli._print_sudo_event({"event": "sudo_approval_waiting", "timeout_seconds": True})
    cli._print_sudo_event({"event": "sudo_approval_waiting", "timeout_seconds": 0})
    cli._print_sudo_event({"event": "sudo_approval_waiting"})
    cli._print_sudo_event({"event": "sudo_approved"})
    cli._print_sudo_event({"event": "unknown_future_event"})

    written = "".join(text for kind, text in ops if kind == "write").splitlines()
    assert written == [
        "[ghosthand] waiting for Windows sudo approval (timeout 90s)...",
        "[ghosthand] waiting for Windows sudo approval...",
        "[ghosthand] waiting for Windows sudo approval...",
        "[ghosthand] waiting for Windows sudo approval...",
        "[ghosthand] sudo approved; running remote command...",
    ]
    assert sum(1 for kind, _ in ops if kind == "flush") == 5


def test_cli_main_preserves_raw_lf_and_remote_crlf_without_windows_translation(
    monkeypatch,
):
    class TrackingTextIOWrapper(io.TextIOWrapper):
        def __init__(self, *args, **kwargs):
            super().__init__(*args, **kwargs)
            self.reconfigure_calls: list[dict[str, object]] = []

        def reconfigure(self, **kwargs):
            self.reconfigure_calls.append(dict(kwargs))
            return super().reconfigure(**kwargs)

    def make_streams(*, encoding: str = "utf-8", newline: str | None = None):
        out_buf = io.BytesIO()
        err_buf = io.BytesIO()
        out_stream = TrackingTextIOWrapper(
            out_buf, encoding=encoding, errors="strict", newline=newline
        )
        err_stream = TrackingTextIOWrapper(
            err_buf, encoding=encoding, errors="strict", newline=newline
        )
        monkeypatch.setattr(sys, "stdout", out_stream)
        monkeypatch.setattr(sys, "stderr", err_stream)
        return out_buf, err_buf, out_stream, err_stream

    fake = FakeRequest(
        monkeypatch,
        {
            "exec": {
                "stdout": "a\nb\n",
                "stderr": "e1\ne2\n",
                "exit_code": 0,
                "process_state": "exited",
                "duration_ms": 2,
                "timed_out": False,
            }
        },
    )

    for initial_newline in (None, "\r\n"):
        # 1. Remote LF stays raw LF (no Windows \r\n translation) on both stdout and stderr.
        fake.results["exec"] = {
            "stdout": "a\nb\n",
            "stderr": "e1\ne2\n",
            "exit_code": 0,
            "process_state": "exited",
            "duration_ms": 2,
            "timed_out": False,
        }
        out_buf, err_buf, out_stream, err_stream = make_streams(newline=initial_newline)
        assert cli.main(["exec", "true"]) == 0
        out_stream.flush()
        err_stream.flush()
        assert out_stream.reconfigure_calls == [
            {"errors": "backslashreplace", "newline": "\n"}
        ]
        assert err_stream.reconfigure_calls == [
            {"errors": "backslashreplace", "newline": "\n"}
        ]
        assert out_buf.getvalue() == b"a\nb\n"
        assert err_buf.getvalue() == b"e1\ne2\n"

        # 2. Remote CRLF stays exact CRLF (no \r\r\n double-CR corruption).
        fake.results["exec"] = {
            "stdout": "a\r\nb\r\n",
            "stderr": "e1\r\ne2\r\n",
            "exit_code": 0,
            "process_state": "exited",
            "duration_ms": 2,
            "timed_out": False,
        }
        out_buf, err_buf, out_stream, err_stream = make_streams(newline=initial_newline)
        assert cli.main(["exec", "true"]) == 0
        out_stream.flush()
        err_stream.flush()
        assert out_buf.getvalue() == b"a\r\nb\r\n"
        assert err_buf.getvalue() == b"e1\r\ne2\r\n"

        # 3. --json output (success on stdout and error on stderr) emits clean LF bytes only.
        out_buf, err_buf, out_stream, err_stream = make_streams(newline=initial_newline)
        assert cli.main(["exec", "--json", "true"]) == 0
        out_stream.flush()
        raw_json = out_buf.getvalue()
        assert b"\n" in raw_json and b"\r\n" not in raw_json
        assert json.loads(raw_json.decode("utf-8"))["stdout"] == "a\r\nb\r\n"

        out_buf, err_buf, out_stream, err_stream = make_streams(newline=initial_newline)
        assert cli.main(["--json", "-V", "extra"]) == 1
        err_stream.flush()
        raw_err = err_buf.getvalue()
        assert b"\n" in raw_err and b"\r\n" not in raw_err
        assert json.loads(raw_err.decode("utf-8"))["error_code"] == "INVALID_ARGUMENT"

    # 4. Legacy cp1252 stream combines backslashreplace with raw LF preservation.
    fake.results["exec"] = {
        "stdout": "中文\nline2\n",
        "stderr": "",
        "exit_code": 0,
        "process_state": "exited",
        "duration_ms": 1,
        "timed_out": False,
    }
    out_buf, _, out_stream, _ = make_streams(encoding="cp1252", newline="\r\n")
    assert cli.main(["exec", "true"]) == 0
    out_stream.flush()
    assert out_buf.getvalue() == b"\\u4e2d\\u6587\nline2\n"


def test_output_subprocess_direct_local_read_never_starts_daemon(tmp_path, monkeypatch):
    state = tmp_path / "state"
    proj = tmp_path / "proj"
    sub = proj / "nested"
    sub.mkdir(parents=True)
    (proj / ".ghosthand.env").write_text(
        "SSH_HOST=direct.example\nSSH_USER=alice\nREMOTE_PROJECT_ROOT=/srv/app\n"
        "SSH_TARGET_NAME=prod-box\n",
        encoding="utf-8",
    )

    from ghosthand import ipc
    from ghosthand.exec_output import OutputCache, PagedOutputBuffer

    monkeypatch.setenv("GHOSTHAND_STATE_DIR", str(state))
    out_buf = PagedOutputBuffer(500)
    out_buf.append("".join(f"line-{i:03d}\n" for i in range(150)), final=True)
    err_buf = PagedOutputBuffer(500)
    err_buf.append("stderr-note\n", final=True)
    oid = OutputCache(storage_dir=ipc.output_cache_dir(proj)).store(
        {"stdout": out_buf, "stderr": err_buf}
    )

    env = {
        **os.environ,
        "GHOSTHAND_STATE_DIR": str(state),
        "APPDATA": str(tmp_path / "config"),
        "XDG_CONFIG_HOME": str(tmp_path / "config"),
    }

    def ghosthand(*args):
        return subprocess.run(
            [sys.executable, "-m", "ghosthand.cli", *args],
            capture_output=True,
            text=True,
            env=env,
            timeout=30,
            check=False,
        )

    done = ghosthand("-C", str(sub), "output", oid, "--omitted-only", "--json")
    assert done.returncode == 0, done.stderr
    assert done.stderr == ""
    payload = json.loads(done.stdout)
    assert payload["target"] == "prod-box"
    assert payload["output_id"] == oid
    assert payload["omitted_only"] is True
    assert payload["omitted_start"] < payload["omitted_end"]
    assert not (state / ipc.STATE_FILE).exists()

    missing = ghosthand("-C", str(sub), "output", "0" * 32, "--json")
    assert missing.returncode == 1
    assert missing.stdout == ""
    err_payload = json.loads(missing.stderr)
    assert err_payload["error_code"] == "OUTPUT_NOT_FOUND"
    assert err_payload["details"]["target"] == "prod-box"
    assert not (state / ipc.STATE_FILE).exists()
    assert json.loads(ghosthand("daemon", "status", "--json").stdout) == {
        "running": False
    }


def test_stat_cli_text_json_and_no_sha256(monkeypatch, capsys):
    fake = FakeRequest(
        monkeypatch,
        {
            "stat": lambda params: {
                "path": f"/srv/app/{params['rel_path']}",
                "type": "symlink" if params["rel_path"] == "link" else "file",
                "size": 1234,
                "permissions": 0o644,
                "mode": "0644",
                "uid": (
                    None
                    if params["rel_path"] == "nougid"
                    else (995 if params["rel_path"] == "owned" else 1000)
                ),
                "gid": (
                    None
                    if params["rel_path"] == "nougid"
                    else (994 if params["rel_path"] == "owned" else 1000)
                ),
                "user": "staticsites" if params["rel_path"] == "owned" else None,
                "group": "staticsites\x1b[32m\t" if params["rel_path"] == "owned" else None,
                "mtime": 1700000000.0,
                "sha256": SHA if params.get("include_sha256", True) and params["rel_path"] != "link" else None,
                **(
                    {"symlink_target": "target.txt", "target_type": "file"}
                    if params["rel_path"] == "link"
                    else {}
                ),
            }
        },
    )

    assert cli.main(["stat", "app.bin"]) == 0
    assert fake.calls[-1]["params"] == {"rel_path": "app.bin", "include_sha256": True}
    out = capsys.readouterr().out.strip()
    assert out == (
        f"path=/srv/app/app.bin type=file size=1234 mode=0644 uid=1000 gid=1000 "
        f"mtime=1700000000 sha256={SHA}"
    )

    assert cli.main(["stat", "owned", "--no-sha256"]) == 0
    out = capsys.readouterr().out.strip()
    assert out == (
        r"path=/srv/app/owned type=file size=1234 mode=0644 "
        r"uid=995(staticsites) gid=994(staticsites\t) mtime=1700000000"
    )
    assert "\x1b" not in out

    assert cli.main(["stat", "nougid", "--no-sha256"]) == 0
    out = capsys.readouterr().out.strip()
    assert "uid=- gid=-" in out

    assert cli.main(["stat", "app.bin", "--no-sha256"]) == 0
    assert fake.calls[-1]["params"] == {"rel_path": "app.bin", "include_sha256": False}
    out = capsys.readouterr().out.strip()
    assert "sha256=" not in out
    assert "mode=0644" in out

    assert cli.main(["stat", "link"]) == 0
    out = capsys.readouterr().out.strip()
    assert "type=symlink" in out
    assert "symlink_target=target.txt" in out
    assert "target_type=file" in out

    assert cli.main(["stat", "owned", "--json"]) == 0
    payload = json.loads(capsys.readouterr().out)
    assert payload["sha256"] == SHA
    assert payload["user"] == "staticsites"


def test_push_force_overwrite_mode_and_transfer_progress_cli(
    monkeypatch, capsys, tmp_path
):
    monkeypatch.chdir(tmp_path)
    src = tmp_path / "payload.bin"
    src.write_bytes(b"abc")

    emitted_events: list[dict[str, object]] = []

    def fake_request(action, params=None, *, project_dir=None, start=True, on_event=None):
        req_params = params or {}
        calls.append({"action": action, "params": req_params, "on_event": on_event})
        if on_event is not None:
            for ev in emitted_events:
                on_event(ev)
        if action == "pull":
            return {
                "path": f"/srv/app/{req_params['rel_path']}",
                "local_path": req_params["local_path"],
                "bytes_transferred": 1024,
                "sha256": SHA,
            }
        return {
            "path": f"/srv/app/{req_params['rel_path']}",
            "local_path": req_params["local_path"],
            "bytes_transferred": 3,
            "sha256": SHA,
            "atomic_method": "posix_rename",
        }

    calls: list[dict] = []
    monkeypatch.setattr(cli, "request", fake_request)

    # --force passes through normally; removed --overwrite alias is rejected.
    assert cli.main(["push", str(src), "dist/p.bin", "--force", "--mode", "0755"]) == 0
    assert calls[-1]["params"] == {
        "local_path": str(src.resolve()),
        "rel_path": "dist/p.bin",
        "create_only": False,
        "mode": 0o755,
    }
    assert calls[-1]["on_event"] is not None
    capsys.readouterr()

    # --mode accepts 3-digit octal and 0o prefix; rejects invalid modes pre-flight.
    assert cli.main(["push", str(src), "dist/p.bin", "--mode", "644"]) == 0
    assert calls[-1]["params"]["mode"] == 0o644
    assert cli.main(["push", str(src), "dist/p.bin", "--mode", "0o600"]) == 0
    assert calls[-1]["params"]["mode"] == 0o600
    capsys.readouterr()

    before = len(calls)
    for bad_mode in ("888", "abc", "10000", ""):
        assert cli.main(["push", str(src), "dist/p.bin", "--mode", bad_mode]) == 1
        assert "INVALID_ARGUMENT" in capsys.readouterr().err
    assert len(calls) == before

    # --force is mutually exclusive with --sha256 and --create-only; removed --overwrite rejected.
    for bad_combo in (
        ["push", str(src), "dist/p.bin", "--force", "--create-only"],
        ["push", str(src), "dist/p.bin", "--force", "--sha256", SHA],
        ["push", str(src), "dist/p.bin", "--overwrite"],
        ["push", str(src), "dist/p.bin", "--progress", "--no-progress"],
        ["pull", "dist/p.bin", "--progress", "--no-progress"],
    ):
        assert cli.main(bad_combo) == 2
        capsys.readouterr()

    # Small fast transfer suppresses stderr heartbeat unless --progress is given.
    emitted_events[:] = [
        {
            "event": "transfer_progress",
            "op": "push",
            "bytes_transferred": 512 * 1024,
            "total_bytes": 1024 * 1024,
            "elapsed_ms": 500,
        }
    ]
    assert cli.main(["push", str(src), "dist/p.bin"]) == 0
    io_out = capsys.readouterr()
    assert io_out.err == ""

    assert cli.main(["push", str(src), "dist/p.bin", "--progress"]) == 0
    io_out = capsys.readouterr()
    assert "[ghosthand] push: 0.5/1.0 MiB (50%)" in io_out.err

    # Large transfer prints automatically in text mode, but is disabled in --no-progress and --json.
    emitted_events[:] = [
        {
            "event": "transfer_progress",
            "op": "pull",
            "bytes_transferred": 12 * 1024 * 1024,
            "total_bytes": 24 * 1024 * 1024,
            "elapsed_ms": 2500,
        }
    ]
    assert cli.main(["pull", "dist/big.bin"]) == 0
    io_out = capsys.readouterr()
    assert "[ghosthand] pull: 12.0/24.0 MiB (50%)" in io_out.err

    assert cli.main(["pull", "dist/big.bin", "--no-progress"]) == 0
    assert calls[-1]["on_event"] is None
    assert capsys.readouterr().err == ""

    assert cli.main(["pull", "dist/big.bin", "--json"]) == 0
    assert calls[-1]["on_event"] is None
    io_out = capsys.readouterr()
    assert io_out.err == ""
    assert json.loads(io_out.out)["sha256"] == SHA


def test_sync_cli_options_text_json_and_progress(monkeypatch, capsys, tmp_path):
    src_dir = tmp_path / "dist"
    src_dir.mkdir()
    calls: list[dict] = []

    def fake_request(action, params=None, *, project_dir=None, start=True, on_event=None):
        req_params = params or {}
        calls.append({"action": action, "params": req_params, "on_event": on_event})
        if on_event is not None:
            on_event(
                {
                    "event": "transfer_progress",
                    "op": "sync",
                    "files_done": 4,
                    "files_total": 11,
                    "bytes_transferred": 12 * 1024 * 1024,
                    "total_bytes": 24 * 1024 * 1024,
                    "elapsed_ms": 3000,
                    "current_file": "assets/app.js",
                }
            )
        return {
            "path": f"/srv/app/{req_params['rel_path']}",
            "local_dir": req_params["local_dir"],
            "dry_run": req_params["dry_run"],
            "delete": req_params["delete"],
            "created": ["index.html"],
            "updated": ["assets/app.js"],
            "deleted": ["old.js"] if req_params["delete"] else [],
            "unchanged_count": 3,
            "skipped_symlinks": 1,
            "bytes_transferred": 0 if req_params["dry_run"] else 4096,
            "files_transferred": 0 if req_params["dry_run"] else 2,
            "duration_ms": 150,
        }

    monkeypatch.setattr(cli, "request", fake_request)

    assert (
        cli.main(
            [
                "sync",
                str(src_dir),
                "web/dist",
                "--delete",
                "--exclude",
                "*.map",
                "--exclude",
                "node_modules",
                "--chown",
                "www-data:www-data",
                "--mode",
                "0644",
            ]
        )
        == 0
    )
    assert calls[-1]["action"] == "sync"
    assert calls[-1]["params"] == {
        "local_dir": str(src_dir.resolve()),
        "rel_path": "web/dist",
        "delete": True,
        "dry_run": False,
        "excludes": ["*.map", "node_modules"],
        "chown": "www-data:www-data",
        "mode": 0o644,
        "concurrency": 4,
    }
    captured = capsys.readouterr()
    assert "[ghosthand] sync: 4/11 files, 12.0/24.0 MiB (50%) 4.0 MiB/s" in captured.err
    assert (
        "ok path=/srv/app/web/dist created=1 updated=1 deleted=1 unchanged=3 "
        "skipped_symlinks=1 bytes=4KiB duration=150ms"
    ) in captured.out
    assert "+ index.html" in captured.out
    assert "~ assets/app.js" in captured.out
    assert "- old.js" in captured.out

    # --concurrency forwards valid values and rejects out-of-range values before IPC.
    assert cli.main(["sync", str(src_dir), "web/dist", "--concurrency", "8", "--json"]) == 0
    assert calls[-1]["params"]["concurrency"] == 8
    capsys.readouterr()

    calls_before = len(calls)
    for bad_conc in ("0", "17", "-1"):
        assert cli.main(["sync", str(src_dir), "web/dist", "--concurrency", bad_conc]) == 1
        err_out = capsys.readouterr().err
        assert "INVALID_ARGUMENT" in err_out
        assert "concurrency" in err_out
    assert len(calls) == calls_before

    # sync --help documents guaranteed created -> updated -> deleted phase order and --concurrency.
    assert cli.main(["sync", "--help"]) == 0
    help_text = capsys.readouterr().out
    assert "created -> updated -> deleted" in help_text
    assert "--concurrency" in help_text

    # --dry-run + --json disables events and outputs clean JSON.
    assert cli.main(["sync", str(src_dir), "web/dist", "--dry-run", "--json"]) == 0
    assert calls[-1]["on_event"] is None
    captured = capsys.readouterr()
    assert captured.err == ""
    payload = json.loads(captured.out)
    assert payload["dry_run"] is True
    assert payload["created"] == ["index.html"]


def test_transfer_progress_adaptive_iec_units_and_rates(capsys):
    args = cli.build_parser().parse_args(["push", "a", "b", "--progress"])
    handler = cli._transfer_event_handler(args)
    assert handler is not None

    # Bytes scale (< 1024) with and without total, plus B/s rate.
    handler(
        {
            "event": "transfer_progress",
            "op": "push",
            "bytes_transferred": 512,
            "total_bytes": 800,
            "elapsed_ms": 1000,
        }
    )
    handler(
        {
            "event": "transfer_progress",
            "op": "pull",
            "bytes_transferred": 512,
            "total_bytes": None,
            "elapsed_ms": 2000,
        }
    )
    # KiB scale (< 1 MiB) with and without total, plus KiB/s rate.
    handler(
        {
            "event": "transfer_progress",
            "op": "push",
            "bytes_transferred": int(405.5 * 1024),
            "total_bytes": 811 * 1024,
            "elapsed_ms": 1000,
        }
    )
    handler(
        {
            "event": "transfer_progress",
            "op": "pull",
            "bytes_transferred": int(405.5 * 1024),
            "total_bytes": None,
            "elapsed_ms": 0,
        }
    )
    # MiB scale without total, plus MiB/s rate.
    handler(
        {
            "event": "transfer_progress",
            "op": "push",
            "bytes_transferred": 12 * 1024 * 1024,
            "total_bytes": None,
            "elapsed_ms": 2000,
        }
    )
    # GiB scale (>= 1 GiB) with and without total, plus GiB/s rate.
    handler(
        {
            "event": "transfer_progress",
            "op": "sync",
            "files_done": 1,
            "files_total": 2,
            "bytes_transferred": int(1.2 * 1024**3),
            "total_bytes": int(2.5 * 1024**3),
            "elapsed_ms": 1000,
        }
    )
    handler(
        {
            "event": "transfer_progress",
            "op": "pull",
            "bytes_transferred": int(1.2 * 1024**3),
            "total_bytes": None,
            "elapsed_ms": 500,
        }
    )

    err_lines = capsys.readouterr().err.splitlines()
    assert err_lines == [
        "[ghosthand] push: 512/800 B (64%) 512 B/s",
        "[ghosthand] pull: 512 B 256 B/s",
        "[ghosthand] push: 405.5/811.0 KiB (50%) 405.5 KiB/s",
        "[ghosthand] pull: 405.5 KiB",
        "[ghosthand] push: 12.0 MiB 6.0 MiB/s",
        "[ghosthand] sync: 1/2 files, 1.2/2.5 GiB (48%) 1.2 GiB/s",
        "[ghosthand] pull: 1.2 GiB 2.4 GiB/s",
    ]

    # L2: Boundaries right below 1 MiB / 1 GiB promote cleanly (never 1024.0 KiB), and negative counters are ignored.
    handler(
        {
            "event": "transfer_progress",
            "op": "push",
            "bytes_transferred": 1024 * 1024 - 1,
            "total_bytes": 1024 * 1024 - 1,
            "elapsed_ms": 1000,
        }
    )
    handler(
        {
            "event": "transfer_progress",
            "op": "push",
            "bytes_transferred": -5,
            "total_bytes": 100,
            "elapsed_ms": 1000,
        }
    )
    assert capsys.readouterr().err.splitlines() == [
        "[ghosthand] push: 1.0/1.0 MiB (100%) 1.0 MiB/s",
    ]
    # L1: SFTP v4+ name-only owners without numeric IDs still display sanitized names.
    assert cli._format_owner_id(None, "alice") == "alice"
    assert cli._format_owner_id(None, None) == "-"
    assert cli._format_owner_id(995, "staticsites") == "995(staticsites)"
    assert cli._format_owner_id(995, None) == "995"

    # Final progress heartbeat gating & deduplication:
    # 1. Default mode: short transfer without mid-transfer output stays silent on final=True.
    default_handler = cli._transfer_event_handler(
        cli.build_parser().parse_args(["sync", "a", "b"])
    )
    assert default_handler is not None
    default_handler(
        {
            "event": "transfer_progress",
            "op": "sync",
            "files_done": 3,
            "files_total": 3,
            "bytes_transferred": 345 * 1024,
            "total_bytes": 345 * 1024,
            "elapsed_ms": 600,
            "final": True,
        }
    )
    assert capsys.readouterr().err == ""

    # 2. Default mode: once a mid-transfer heartbeat prints, final=True closes cleanly at 100%,
    #    and a duplicate identical final=True is suppressed.
    default_handler(
        {
            "event": "transfer_progress",
            "op": "sync",
            "files_done": 0,
            "files_total": 3,
            "bytes_transferred": 200 * 1024,
            "total_bytes": 345 * 1024,
            "elapsed_ms": 2100,
        }
    )
    default_handler(
        {
            "event": "transfer_progress",
            "op": "sync",
            "files_done": 3,
            "files_total": 3,
            "bytes_transferred": 345 * 1024,
            "total_bytes": 345 * 1024,
            "elapsed_ms": 2300,
            "final": True,
        }
    )
    default_handler(
        {
            "event": "transfer_progress",
            "op": "sync",
            "files_done": 3,
            "files_total": 3,
            "bytes_transferred": 345 * 1024,
            "total_bytes": 345 * 1024,
            "elapsed_ms": 2350,
            "final": True,
        }
    )
    assert capsys.readouterr().err.splitlines() == [
        "[ghosthand] sync: 0/3 files, 200.0/345.0 KiB (58%) 95.2 KiB/s",
        "[ghosthand] sync: 3/3 files, 345.0/345.0 KiB (100%) 150.0 KiB/s",
    ]

    # 3. Explicit --progress prints the final 100% line even on fast transfers.
    forced_handler = cli._transfer_event_handler(
        cli.build_parser().parse_args(["sync", "a", "b", "--progress"])
    )
    assert forced_handler is not None
    forced_handler(
        {
            "event": "transfer_progress",
            "op": "sync",
            "files_done": 3,
            "files_total": 3,
            "bytes_transferred": 345 * 1024,
            "total_bytes": 345 * 1024,
            "elapsed_ms": 500,
            "final": True,
        }
    )
    assert capsys.readouterr().err.splitlines() == [
        "[ghosthand] sync: 3/3 files, 345.0/345.0 KiB (100%) 690.0 KiB/s",
    ]


def test_cli_output_limit_clamping_feedback_across_commands(monkeypatch, capsys):
    oid = "a" * 32
    job_id = "b" * 32

    # 1. exec non-truncated + clamped: stdout stays raw, stderr emits clamp note.
    fake = FakeRequest(
        monkeypatch,
        {
            "exec": {
                "stdout": "raw-output\n",
                "stderr": "",
                "exit_code": 0,
                "process_state": "exited",
                "duration_ms": 5,
                "timed_out": False,
                "stdout_truncated": False,
                "stderr_truncated": False,
                "output_limit": 200_000,
                "output_limit_clamped_from": 500_000,
            }
        },
    )
    assert cli.main(["exec", "--max-output-chars", "500000", "echo", "hi"]) == 0
    io_out = capsys.readouterr()
    assert io_out.out == "raw-output\n"
    assert (
        io_out.err
        == "[ghosthand] note: --max-output-chars 500000 clamped to 200000\n"
    )

    # 2. exec truncated + clamped: both top [truncated ...] and bottom [exit_code=...] show clamp; no stderr note.
    fake.results["exec"] = {
        "stdout": "head\n[... 50000 characters omitted ...]\ntail\n",
        "stderr": "",
        "exit_code": 0,
        "process_state": "exited",
        "duration_ms": 12,
        "timed_out": False,
        "stdout_truncated": True,
        "stderr_truncated": False,
        "output_id": oid,
        "stdout_omitted_offset": 1000,
        "stdout_omitted_end": 51000,
        "stdout_cached_chars": 200_000,
        "stdout_total_chars": 250_000,
        "output_limit": 200_000,
        "output_limit_clamped_from": 500_000,
    }
    assert cli.main(["exec", "--max-output-chars", "500000", "big"]) == 0
    io_out = capsys.readouterr()
    assert io_out.err == ""
    lines = io_out.out.splitlines()
    assert "output_limit=200000 (clamped from 500000)" in lines[0]
    assert "output_limit=200000 (clamped from 500000)" in lines[-1]

    # 3. output & job status clamped: both header and footer include page_limit=...(clamped_from=...).
    fake.results["output"] = {
        "stream": "stdout",
        "offset": 0,
        "content": "hello\n",
        "next_offset": None,
        "cached_chars": 6,
        "total_chars": 6,
        "page_limit": 200_000,
        "length_clamped_from": 300_000,
    }
    assert cli.main(["output", oid, "--length", "300000"]) == 0
    out_lines = capsys.readouterr().out.splitlines()
    assert "page_limit=200000(clamped_from=300000)" in out_lines[0]
    assert "page_limit=200000(clamped_from=300000)" in out_lines[-1]

    fake.results["job_status"] = {
        "job_id": job_id,
        "state": "exited",
        "exit_code": 0,
        "content": "done\n",
        "offset": 0,
        "next_offset": 5,
        "available_chars": 5,
        "log_truncated": False,
        "page_limit": 200_000,
        "length_clamped_from": 300_000,
    }
    assert cli.main(["job", "status", job_id, "--length", "300000"]) == 0
    job_lines = capsys.readouterr().out.splitlines()
    assert "page_limit=200000(clamped_from=300000)" in job_lines[0]
    assert "page_limit=200000(clamped_from=300000)" in job_lines[-1]

    # 4. Single-file and batch read: clamped/hard-cap shows clamp tag and never suggests raise --max-chars.
    fake.results["read"] = {
        "path": "/srv/app/huge.log",
        "content": "line1\nline2\n",
        "end_line": 2,
        "total_lines": 9999,
        "eol": "lf",
        "sha256": SHA,
        "content_truncated": True,
        "max_chars": 200_000,
        "max_chars_clamped_from": 500_000,
    }
    assert cli.main(["read", "huge.log", "--max-chars", "500000"]) == 0
    read_lines = capsys.readouterr().out.splitlines()
    assert "max_chars=200000(clamped_from=500000)" in read_lines[0]
    assert "raise --max-chars" not in read_lines[-1]
    assert "continue with --start-line 3" in read_lines[-1]

    fake.results["read_files"] = {
        "files": [
            {
                "ok": True,
                "path": "/srv/app/a.py",
                "requested_path": "a.py",
                "content": "a\n",
                "content_truncated": True,
                "budget_exhausted": True,
                "start_line": 1,
                "end_line": 1,
                "total_lines": 10,
                "eol": "lf",
                "sha256": SHA,
            },
            {
                "ok": True,
                "path": "/srv/app/b.py",
                "requested_path": "b.py",
                "content": "",
                "content_truncated": True,
                "budget_exhausted": True,
                "start_line": 1,
                "end_line": None,
                "total_lines": 10,
                "eol": "lf",
                "sha256": SHA,
            },
        ],
        "total_files": 2,
        "succeeded": 2,
        "failed": 0,
        "total_chars": 2,
        "max_chars": 200_000,
        "max_chars_clamped_from": 500_000,
        "truncated": True,
    }
    assert cli.main(["read", "a.py", "b.py", "--max-chars", "500000"]) == 0
    batch_out = capsys.readouterr().out
    batch_lines = batch_out.splitlines()
    assert "max_chars=200000(clamped_from=500000)" in batch_lines[0]
    assert "raise --max-chars" not in batch_out
    assert "read individually with ghosthand read a.py --start-line 2" in batch_out


def test_cli_hints_preserve_project_dir_and_quote_spaced_paths(
    monkeypatch, capsys, tmp_path
):
    oid = "c" * 32
    job_id = "d" * 32
    spaced_dir = tmp_path / "my targets" / "prod app"
    spaced_dir.mkdir(parents=True)
    proj_with_space = str(spaced_dir)
    rel_target_dir = tmp_path / ".local-targets" / "host1"
    rel_target_dir.mkdir(parents=True)
    monkeypatch.chdir(tmp_path)

    FakeRequest(
        monkeypatch,
        {
            "exec": {
                "stdout": "head\n[... 500 characters omitted ...]\ntail\n",
                "stderr": "",
                "exit_code": 0,
                "process_state": "exited",
                "duration_ms": 10,
                "timed_out": False,
                "stdout_truncated": True,
                "stderr_truncated": False,
                "output_id": oid,
                "stdout_omitted_offset": 100,
                "stdout_omitted_end": 600,
                "stdout_cached_chars": 1000,
                "stdout_total_chars": 1000,
            },
            "read_files": {
                "files": [
                    {
                        "ok": True,
                        "path": "/srv/app/my dir/a b.py",
                        "requested_path": "my dir/a b.py",
                        "content": "line1\n",
                        "content_truncated": True,
                        "budget_exhausted": True,
                        "start_line": 1,
                        "end_line": 1,
                        "total_lines": 20,
                        "eol": "lf",
                        "sha256": SHA,
                    },
                    {
                        "ok": True,
                        "path": "/srv/app/next file.py",
                        "requested_path": "next file.py",
                        "content": "",
                        "content_truncated": True,
                        "budget_exhausted": True,
                        "start_line": 1,
                        "end_line": None,
                        "total_lines": 5,
                        "eol": "lf",
                        "sha256": SHA,
                    },
                ],
                "total_files": 2,
                "succeeded": 2,
                "failed": 0,
                "total_chars": 6,
                "max_chars": 12000,
                "truncated": True,
            },
            "job_start": {
                "job_id": job_id,
                "state": "running",
                "cwd": "/srv/app",
            },
        },
    )

    assert cli.main(["-C", proj_with_space, "exec", "big"]) == 0
    exec_out = capsys.readouterr().out
    assert (
        f"ghosthand -C '{proj_with_space}' output {oid} --omitted-only" in exec_out
    )

    assert cli.main(["-C", proj_with_space, "read", "my dir/a b.py", "next file.py"]) == 0
    read_out = capsys.readouterr().out
    assert (
        f"ghosthand -C '{proj_with_space}' read 'my dir/a b.py' --start-line 2"
        in read_out
    )
    assert (
        f"ghosthand -C '{proj_with_space}' read 'next file.py' --start-line 1"
        in read_out
    )

    assert cli.main(["-C", ".local-targets/host1", "job", "start", "sleep", "5"]) == 0
    job_out = capsys.readouterr().out
    assert (
        f"[poll: ghosthand -C .local-targets/host1 job status {job_id} --tail-lines 50]"
        in job_out
    )


def test_quote_cli_arg_shell_safety_and_batch_oversized_line_hint(
    monkeypatch, capsys, tmp_path
):
    oid = "e" * 32
    job_id = "f" * 32

    # Literal single-quoting prevents shell expansion of $(), backticks, and leading @.
    assert cli._quote_cli_arg("src/app.py") == "src/app.py"
    assert cli._quote_cli_arg("a$(1+1)b") == "'a$(1+1)b'"
    assert cli._quote_cli_arg("a`nb") == "'a`nb'"
    assert cli._quote_cli_arg("@scope/pkg") == "'@scope/pkg'"
    assert cli._quote_cli_arg("D:\\work\\proj\\") == "D:\\work\\proj\\"
    # Empty, control chars, or ANSI sequences refuse copy-paste quoting.
    assert cli._quote_cli_arg("") is None
    assert cli._quote_cli_arg("bad\npath") is None
    assert cli._quote_cli_arg("bad\x1b[31mpath") is None

    # Platform-specific single-quote / double-quote / trailing-backslash handling.
    monkeypatch.setattr(cli.os, "name", "nt")
    assert cli._quote_cli_arg("it's ok.py") == "'it''s ok.py'"
    assert cli._quote_cli_arg("my dir\\sub") == "'my dir\\sub'"
    assert cli._quote_cli_arg("a$(1+1)b\\") == "'a$(1+1)b\\'"
    assert cli._quote_cli_arg("my dir\\sub\\") is None
    assert cli._quote_cli_arg('has"quote.py') is None

    monkeypatch.setattr(cli.os, "name", "posix")
    assert cli._quote_cli_arg("it's ok.py") == "'it'\"'\"'s ok.py'"
    assert cli._quote_cli_arg("my dir\\sub\\") == "'my dir\\sub\\'"
    assert cli._quote_cli_arg('has"quote.py') == "'has\"quote.py'"
    monkeypatch.undo()

    # Unquotable -C (control char) falls back to safe non-misleading hints without broken command.
    fake = FakeRequest(
        monkeypatch,
        {
            "exec": {
                "stdout": "head\n[... 500 characters omitted ...]\ntail\n",
                "stderr": "",
                "exit_code": 0,
                "process_state": "exited",
                "duration_ms": 10,
                "timed_out": False,
                "stdout_truncated": True,
                "stderr_truncated": False,
                "output_id": oid,
                "stdout_omitted_offset": 100,
                "stdout_omitted_end": 600,
                "stdout_cached_chars": 1000,
                "stdout_total_chars": 1000,
            },
            "job_start": {
                "job_id": job_id,
                "state": "running",
                "cwd": "/srv/app",
            },
            "read_files": {
                "files": [
                    {
                        "ok": True,
                        "path": "/srv/app/huge.min.js",
                        "requested_path": "huge.min.js",
                        "content": "x" * 200,
                        "content_truncated": True,
                        "budget_exhausted": True,
                        "start_line": 1,
                        "end_line": 1,
                        "total_lines": 5,
                        "eol": "lf",
                        "sha256": SHA,
                    },
                    {
                        "ok": True,
                        "path": "/srv/app/other.py",
                        "requested_path": "other.py",
                        "content": "",
                        "content_truncated": True,
                        "budget_exhausted": True,
                        "start_line": 1,
                        "end_line": None,
                        "total_lines": 5,
                        "eol": "lf",
                        "sha256": SHA,
                    },
                ],
                "total_files": 2,
                "succeeded": 2,
                "failed": 0,
                "total_chars": 200,
                "max_chars": 200_000,
                "max_chars_clamped_from": 300_000,
                "truncated": True,
            },
        },
    )

    # Unquotable -C falls back to safe non-misleading hints without broken command.
    if os.name == "nt":
        spaced_dir = tmp_path / "my dir" / "sub"
        spaced_dir.mkdir(parents=True)
        unquotable_dir = f"{spaced_dir}\\"
    else:
        bad_dir = tmp_path / "bad\ndir"
        bad_dir.mkdir(parents=True)
        unquotable_dir = str(bad_dir)

    assert cli.main(["-C", unquotable_dir, "exec", "big"]) == 0
    exec_out = capsys.readouterr().out
    assert f"read omitted: output {oid} --omitted-only (with same -C)" in exec_out
    assert unquotable_dir not in exec_out

    assert cli.main(["-C", unquotable_dir, "job", "start", "sleep", "5"]) == 0
    job_out = capsys.readouterr().out
    assert f"[poll: job status {job_id} --tail-lines 50 (with same -C)]" in job_out

    # Direct unit test of control-character unquotable -C in _cli_project_prefix / _print_exec.
    import argparse

    assert cli._cli_project_prefix(argparse.Namespace(project_dir="bad\ndir")) is None
    cli._print_exec(fake.results["exec"], prefix=None, same_flag="-C")
    direct_out = capsys.readouterr().out
    assert f"read omitted: output {oid} --omitted-only (with same -C)" in direct_out
    assert "bad\ndir" not in direct_out

    # Batch read where line 1 alone exceeds hard cap must NOT suggest reading individually from line 1.
    assert cli.main(["read", "huge.min.js", "other.py", "--max-chars", "300000"]) == 0
    batch_out = capsys.readouterr().out
    assert (
        "[content truncated at batch character budget; line 1 exceeds character budget; "
        "skip with --start-line 2 or slice with ghosthand exec]"
    ) in batch_out
    assert "read individually with ghosthand read huge.min.js --start-line 1" not in batch_out

    # Dynamic hard cap > 200_000 (max_chars_cap=300_000): 250_000 still suggests raise --max-chars,
    # whereas 300_000 does not.
    fake.results["read"] = {
        "path": "/srv/app/big.log",
        "content": "line1\nline2\n",
        "end_line": 2,
        "total_lines": 500,
        "eol": "lf",
        "sha256": SHA,
        "content_truncated": True,
        "max_chars": 250_000,
        "max_chars_cap": 300_000,
    }
    assert cli.main(["read", "big.log", "--max-chars", "250000"]) == 0
    assert "raise --max-chars" in capsys.readouterr().out

    fake.results["read"]["max_chars"] = 300_000
    assert cli.main(["read", "big.log", "--max-chars", "300000"]) == 0
    assert "raise --max-chars" not in capsys.readouterr().out


def test_sync_cli_displays_deleted_dirs_when_non_empty(monkeypatch, capsys, tmp_path):
    src_dir = tmp_path / "empty_src"
    src_dir.mkdir()
    FakeRequest(
        monkeypatch,
        {
            "sync": {
                "path": "/srv/app/dist",
                "local_dir": str(src_dir.resolve()),
                "dry_run": True,
                "delete": True,
                "created": [],
                "updated": [],
                "deleted": ["old/a.js"],
                "deleted_dirs": ["old/sub", "old"],
                "unchanged_count": 0,
                "skipped_symlinks": 0,
                "bytes_transferred": 0,
                "files_transferred": 0,
                "duration_ms": 40,
            }
        },
    )
    assert cli.main(["sync", str(src_dir), "dist", "--delete", "--dry-run"]) == 0
    out_lines = capsys.readouterr().out.splitlines()
    assert "deleted=1 deleted_dirs=2 unchanged=0" in out_lines[0]
    assert "- old/a.js" in out_lines
    assert "- old/sub/" in out_lines
    assert "- old/" in out_lines


@pytest.mark.skipif(os.name != "nt", reason="Windows PowerShell dual-shell quoting check")
def test_quote_cli_arg_windows_powershell_dual_shell_roundtrip():
    import shutil

    cases = [
        "a$(1+1)b",
        "a$(1+1)b\\",
        "my dir\\sub",
        "it's ok.py",
        "a`nb",
        "@scope/pkg",
        "D:\\work\\proj\\",
    ]
    shells = [exe for name in ("powershell.exe", "pwsh.exe") if (exe := shutil.which(name))]
    assert shells, "Expected at least powershell.exe or pwsh.exe on Windows"
    for shell_exe in shells:
        for raw in cases:
            quoted = cli._quote_cli_arg(raw)
            assert quoted is not None
            cmd = (
                f"& '{sys.executable}' -c "
                f"'import sys; print(repr(sys.argv[1:]))' {quoted} nextarg"
            )
            done = subprocess.run(
                [shell_exe, "-NoProfile", "-Command", cmd],
                capture_output=True,
                text=True,
                timeout=30,
                check=False,
            )
            assert done.returncode == 0, done.stderr
            assert done.stdout.strip() == repr([raw, "nextarg"]), (shell_exe, raw, quoted)


@pytest.mark.parametrize(
    "argv",
    [
        ["--json", "--env-file", "{env}", "ls", "src"],
        ["ls", "src", "--json", "--env-file", "{env}"],
        ["--env-file={env}", "ls", "src", "--json"],
        ["ls", "--env-file={env}", "src", "--json"],
    ],
)
def test_env_file_option_before_or_after_subcommand_and_relative_resolution(
    monkeypatch, capsys, tmp_path, argv
):
    monkeypatch.chdir(tmp_path)
    fake = FakeRequest(
        monkeypatch, {"ls": {"entries": [], "truncated": False, "skipped_entries": 0}}
    )
    rel_env = os.path.join("targets", "prod.env")
    assert cli.main([a.replace("{env}", rel_env) for a in argv]) == 0
    (call,) = fake.calls
    assert call["params"] == {"rel_path": "src", "max_entries": 100}
    assert call["project_dir"] is None
    assert call["env_file"] == (tmp_path / "targets" / "prod.env").resolve()
    assert json.loads(capsys.readouterr().out)["entries"] == []


def test_env_file_mutual_exclusion_and_non_project_rejections(tmp_path, capsys):
    env_path = str(tmp_path / "prod.env")
    # Mutual exclusion with -C/--project-dir in any order.
    for bad_combo in (
        ["-C", str(tmp_path), "--env-file", env_path, "ls"],
        ["--env-file", env_path, "-C", str(tmp_path), "ls"],
        ["-C", str(tmp_path), "ls", "--env-file", env_path],
        ["--env-file", env_path, "ls", "-C", str(tmp_path)],
        ["ls", "-C", str(tmp_path), "--env-file", env_path],
        ["--json", "-C", str(tmp_path), "--env-file", env_path, "ls"],
    ):
        assert cli.main(bad_combo) == 1
        err = capsys.readouterr().err
        if "--json" in bad_combo:
            payload = json.loads(err)
            assert payload["error_code"] == "INVALID_ARGUMENT"
            assert "cannot be combined" in payload["message"]
        else:
            assert "ERROR [INVALID_ARGUMENT]" in err
            assert "cannot be combined" in err

    # Rejected with -V/--version (before or after).
    for bad_ver in (
        ["--env-file", env_path, "-V"],
        [f"--env-file={env_path}", "--version"],
        ["-V", "--env-file", env_path],
        ["--version", f"--env-file={env_path}"],
    ):
        assert cli.main(bad_ver) == 1
        err = capsys.readouterr().err
        assert "ERROR [INVALID_ARGUMENT]" in err
        assert "--env-file" in err

    # Rejected before init.
    for bad_init in (
        ["--env-file", env_path, "init", "ssh"],
        [f"--env-file={env_path}", "init", "wsl", str(tmp_path / "p")],
    ):
        assert cli.main(bad_init) == 1
        assert "ERROR [INVALID_ARGUMENT]" in capsys.readouterr().err

    # Rejected on non-project commands (before -> exit 1 INVALID_ARGUMENT; after -> exit 2 argparse).
    for subcmd in (
        ["daemon", "status"],
        ["install"],
        ["uninstall"],
        ["skill", "status"],
        ["config", "path"],
        ["version"],
        ["update", "--check"],
    ):
        assert cli.main(["--env-file", env_path, *subcmd]) == 1
        err = capsys.readouterr().err
        assert "ERROR [INVALID_ARGUMENT]" in err
        assert "--env-file" in err

        assert cli.main([*subcmd, "--env-file", env_path]) == 2
        capsys.readouterr()


def test_env_file_with_normalize_dash_values_and_sudo(monkeypatch, capsys, tmp_path):
    env_path = tmp_path / "prod.env"
    fake = FakeRequest(
        monkeypatch,
        {
            "exec": {
                "stdout": "ok\n",
                "stderr": "",
                "exit_code": 0,
                "process_state": "exited",
                "duration_ms": 1,
                "timed_out": False,
            },
            "search": {"matches": [], "truncated": False, "exit_code": 1},
            "write": {
                "path": "/srv/a.txt",
                "bytes_written": 4,
                "sha256": SHA,
                "atomic_method": "rename",
            },
            "patch": {
                "path": "/srv/a.txt",
                "bytes_written": 4,
                "sha256": SHA,
                "atomic_method": "rename",
                "diff": "",
            },
            "sudo": {
                "stdout": "uid=0\n",
                "stderr": "",
                "exit_code": 0,
                "process_state": "exited",
                "duration_ms": 2,
                "timed_out": False,
            },
        },
    )

    # exec with --env-file (before, after, =) + leading-dash --input value
    assert cli.main(["exec", "--env-file", str(env_path), "--input", "-foo", "--", "cat"]) == 0
    assert fake.calls[-1]["env_file"] == env_path.resolve()
    assert fake.calls[-1]["params"]["stdin"] == "-foo"
    assert fake.calls[-1]["params"]["command"] == "cat"

    assert cli.main([f"--env-file={env_path}", "exec", "--input", "-bar", "--", "cat"]) == 0
    assert fake.calls[-1]["env_file"] == env_path.resolve()
    assert fake.calls[-1]["params"]["stdin"] == "-bar"

    # search with intermixed --env-file and leading-dash -e pattern
    assert cli.main(["search", "-e", "-flag", "--env-file", str(env_path), "src", "app.py"]) == 0
    assert fake.calls[-1]["env_file"] == env_path.resolve()
    assert fake.calls[-1]["params"]["pattern"] == "-flag"
    assert fake.calls[-1]["params"]["paths"] == ["src", "app.py"]

    assert cli.main(["search", "needle", f"--env-file={env_path}", "src"]) == 0
    assert fake.calls[-1]["env_file"] == env_path.resolve()
    assert fake.calls[-1]["params"]["sub_path"] == "src"

    # write & patch with --env-file + leading-dash values
    assert cli.main(["write", "a.txt", "--env-file", str(env_path), "--content", "-hello"]) == 0
    assert fake.calls[-1]["env_file"] == env_path.resolve()
    assert fake.calls[-1]["params"]["content"] == "-hello"

    assert (
        cli.main(
            [
                "--env-file",
                str(env_path),
                "patch",
                "a.txt",
                "--sha256",
                SHA,
                "--old",
                "-a",
                "--new",
                "-b",
            ]
        )
        == 0
    )
    assert fake.calls[-1]["env_file"] == env_path.resolve()
    assert fake.calls[-1]["params"]["edits"] == [{"old_text": "-a", "new_text": "-b"}]

    # sudo forwards env_file in both text and --json modes
    assert cli.main(["--env-file", str(env_path), "sudo", "--", "/usr/bin/id"]) == 0
    assert fake.calls[-1]["env_file"] == env_path.resolve()
    assert fake.calls[-1]["project_dir"] is None
    assert fake.calls[-1]["on_event"] is not None

    assert cli.main(["sudo", "--env-file", str(env_path), "--json", "--", "/usr/bin/id"]) == 0
    assert fake.calls[-1]["env_file"] == env_path.resolve()
    assert fake.calls[-1]["project_dir"] is None
    assert fake.calls[-1]["on_event"] is None
    capsys.readouterr()


def test_cli_hints_and_daemon_status_with_env_file(monkeypatch, capsys):
    oid = "c" * 32
    job_id = "d" * 32
    spaced_env = "D:/my targets/prod app.env"

    FakeRequest(
        monkeypatch,
        {
            "exec": {
                "stdout": "head\n[... 500 characters omitted ...]\ntail\n",
                "stderr": "",
                "exit_code": 0,
                "process_state": "exited",
                "duration_ms": 10,
                "timed_out": False,
                "stdout_truncated": True,
                "stderr_truncated": False,
                "output_id": oid,
                "stdout_omitted_offset": 100,
                "stdout_omitted_end": 600,
                "stdout_cached_chars": 1000,
                "stdout_total_chars": 1000,
            },
            "read": {
                "path": "/srv/app/huge.log",
                "mode": "tail",
                "content": "tail-line\n",
                "content_truncated": True,
                "file_size": 50000,
                "byte_offset": 40000,
                "bytes_read": 10000,
                "lines_returned": 1,
                "eol": "lf",
                "sha256": None,
                "max_chars": 12000,
            },
            "read_files": {
                "files": [
                    {
                        "ok": True,
                        "path": "/srv/app/a.py",
                        "requested_path": "a.py",
                        "content": "line1\n",
                        "content_truncated": True,
                        "budget_exhausted": True,
                        "start_line": 1,
                        "end_line": 1,
                        "total_lines": 20,
                        "eol": "lf",
                        "sha256": SHA,
                    },
                ],
                "total_files": 1,
                "succeeded": 1,
                "failed": 0,
                "total_chars": 6,
                "max_chars": 12000,
                "truncated": True,
            },
            "job_start": {"job_id": job_id, "state": "running", "cwd": "/srv/app"},
            "daemon.status": {
                "pid": 99,
                "port": 6666,
                "uptime_seconds": 10,
                "idle_seconds": 2,
                "idle_timeout_seconds": 1200,
                "config_path": "C:/cfg/config.toml",
                "sessions": [
                    {
                        "project_dir": "D:/targets",
                        "env_file": "D:/targets/prod.env",
                        "target": "deploy@prod:22",
                        "sudo_enabled": False,
                        "connected": True,
                    },
                ],
            },
        },
    )

    assert cli.main(["--env-file", spaced_env, "exec", "big"]) == 0
    assert (
        f"ghosthand --env-file '{spaced_env}' output {oid} --omitted-only"
        in capsys.readouterr().out
    )

    assert cli.main(["--env-file", spaced_env, "read", "a.py", "b.py"]) == 0
    assert (
        f"ghosthand --env-file '{spaced_env}' read a.py --start-line 2"
        in capsys.readouterr().out
    )

    assert cli.main(["--env-file", spaced_env, "job", "start", "sleep", "5"]) == 0
    assert (
        f"[poll: ghosthand --env-file '{spaced_env}' job status {job_id} --tail-lines 50]"
        in capsys.readouterr().out
    )

    # Unquotable --env-file falls back to `(with same --env-file)`.
    import argparse

    assert cli._cli_project_prefix(argparse.Namespace(env_file="bad\nfile.env")) is None
    unquotable_env = f"{spaced_env}\\" if os.name == "nt" else "bad\nfile.env"
    assert cli.main(["--env-file", unquotable_env, "exec", "big"]) == 0
    assert (
        f"read omitted: output {oid} --omitted-only (with same --env-file)"
        in capsys.readouterr().out
    )

    assert (
        cli.main(["--env-file", unquotable_env, "read", "huge.log", "--tail-lines", "5"])
        == 0
    )
    assert "ghosthand exec (with same --env-file)" in capsys.readouterr().out

    assert cli.main(["--env-file", unquotable_env, "job", "start", "sleep", "5"]) == 0
    assert (
        f"[poll: job status {job_id} --tail-lines 50 (with same --env-file)]"
        in capsys.readouterr().out
    )

    # Leading-dash --env-file and -C format hints with `=` so argparse accepts copy-pasted commands.
    assert (
        cli._cli_project_prefix(argparse.Namespace(env_file="-prod.env"))
        == " --env-file=-prod.env"
    )
    assert (
        cli._cli_project_prefix(argparse.Namespace(project_dir="-my-proj"))
        == " --project-dir=-my-proj"
    )
    assert cli.main(["--env-file=-prod.env", "exec", "big"]) == 0
    dash_out = capsys.readouterr().out
    assert f"ghosthand --env-file=-prod.env output {oid} --omitted-only" in dash_out
    parsed_hint = cli.build_parser().parse_args(
        ["--env-file=-prod.env", "output", oid, "--omitted-only"]
    )
    assert parsed_hint.env_file == "-prod.env"

    # daemon status prints env_file when present (match session line by content, not brittle index).
    assert cli.main(["daemon", "status"]) == 0
    status_lines = capsys.readouterr().out.splitlines()
    assert any(
        "env_file=D:/targets/prod.env" in line and line.endswith("connected")
        for line in status_lines
    )


def test_local_output_validates_project_dir_and_supports_env_file(tmp_path, monkeypatch, capsys):
    state = tmp_path / "state"
    proj = tmp_path / "proj"
    proj.mkdir()
    (proj / ".ghosthand.env").write_text(
        "SSH_HOST=parent.example\nSSH_USER=u\nREMOTE_PROJECT_ROOT=/srv/parent\n",
        encoding="utf-8",
    )
    custom_env = proj / "custom.env"
    custom_env.write_text(
        "SSH_HOST=custom.example\nSSH_USER=c\nREMOTE_PROJECT_ROOT=/srv/custom\n"
        "SSH_TARGET_NAME=custom-target\n",
        encoding="utf-8",
    )

    from ghosthand import ipc
    from ghosthand.exec_output import OutputCache, PagedOutputBuffer

    monkeypatch.setenv("GHOSTHAND_STATE_DIR", str(state))
    monkeypatch.setattr(ipc, "_spawn", lambda: pytest.fail("must not spawn daemon"))
    out_buf = PagedOutputBuffer(500)
    out_buf.append("custom-env-output\n", final=True)
    err_buf = PagedOutputBuffer(500)
    err_buf.append("", final=True)
    oid = OutputCache(
        storage_dir=ipc.output_cache_dir(proj, env_file=custom_env.resolve())
    ).store({"stdout": out_buf, "stderr": err_buf})

    # Local direct read with --env-file succeeds without starting daemon.
    assert cli.main(["--env-file", str(custom_env), "output", oid, "--json"]) == 0
    payload = json.loads(capsys.readouterr().out)
    assert payload["target"] == "custom-target"
    assert payload["content"] == "custom-env-output\n"

    # Default project cache is isolated from custom.env cache.
    assert cli.main(["-C", str(proj), "output", oid, "--json"]) == 1
    assert json.loads(capsys.readouterr().err)["error_code"] == "OUTPUT_NOT_FOUND"

    # Missing directory and regular file passed to -C fail cleanly with INVALID_ARGUMENT.
    assert cli.main(["-C", str(proj / "missing"), "output", oid, "--json"]) == 1
    missing_err = json.loads(capsys.readouterr().err)
    assert missing_err["error_code"] == "INVALID_ARGUMENT"
    assert "does not exist" in missing_err["message"]

    assert cli.main(["-C", str(custom_env), "output", oid, "--json"]) == 1
    file_err = json.loads(capsys.readouterr().err)
    assert file_err["error_code"] == "INVALID_ARGUMENT"
    assert "not a directory" in file_err["message"]
    assert "--env-file" in file_err["message"]


def test_cli_validates_project_dir_and_env_file_before_calling_request(
    tmp_path, monkeypatch, capsys
):
    from pathlib import Path

    fake = FakeRequest(monkeypatch, {"ls": {"entries": [], "truncated": False, "skipped_entries": 0}})
    regular_file = tmp_path / "not_a_dir.env"
    regular_file.write_text("SSH_HOST=x\n", encoding="utf-8")

    # -C / --project-dir invalid inputs must fail locally BEFORE calling request(...).
    for argv, snippet in (
        (["--project-dir=", "ls"], "must not be empty"),
        (["-C", "   ", "ls"], "must not be empty"),
        (["-C", "a\x00b", "ls"], "NUL"),
        (["-C", str(tmp_path / "does-not-exist"), "ls"], "does not exist"),
        (["-C", str(regular_file), "ls"], "--env-file"),
    ):
        assert cli.main(argv) == 1
        err = capsys.readouterr().err
        assert "ERROR [INVALID_ARGUMENT]" in err and snippet in err, (argv, err)

    # --env-file empty, whitespace-only, and NUL give distinct errors before calling request(...).
    for argv, snippet in (
        (["--env-file=", "ls"], "must not be empty"),
        (["--env-file", "   ", "ls"], "must not be empty"),
        (["--env-file", "a\x00b", "ls"], "must not contain NUL bytes"),
    ):
        assert cli.main(argv) == 1
        err = capsys.readouterr().err
        assert "ERROR [INVALID_ARGUMENT]" in err and snippet in err, (argv, err)

    # Path.resolve() OSError / ValueError wrapped into INVALID_ARGUMENT for both -C and --env-file.
    orig_resolve = Path.resolve

    def fail_resolve(self: Path, strict: bool = False) -> Path:
        if "bad?path" in str(self):
            raise OSError("illegal filename")
        return orig_resolve(self, strict=strict)

    monkeypatch.setattr(Path, "resolve", fail_resolve)
    assert cli.main(["-C", "bad?path", "ls"]) == 1
    assert "Invalid -C/--project-dir path" in capsys.readouterr().err
    assert cli.main(["--env-file", "bad?path", "ls"]) == 1
    assert "Invalid --env-file path" in capsys.readouterr().err

    assert fake.calls == []


def test_cli_pull_push_sync_reject_whitespace_nul_and_invalid_local_paths(
    monkeypatch, capsys
):
    from pathlib import Path

    fake = FakeRequest(monkeypatch, {})
    for argv, snippet in (
        (["sync", "   ", "/srv/app", "--delete"], "local_dir must not be empty"),
        (["sync", "", "/srv/app"], "local_dir must not be empty"),
        (["sync", "a\x00b", "/srv/app"], "local_dir must not contain NUL bytes"),
        (["push", "   ", "/srv/app/a.txt"], "local_path must not be empty"),
        (["push", "", "/srv/app/a.txt"], "local_path must not be empty"),
        (["push", "a\x00b", "/srv/app/a.txt"], "local_path must not contain NUL bytes"),
        (["pull", "/srv/app/a.txt", "   "], "local_path must not be empty"),
        (["pull", "/srv/app/a.txt", ""], "local_path must not be empty"),
        (["pull", "/srv/app/a.txt", "a\x00b"], "local_path must not contain NUL bytes"),
    ):
        assert cli.main(argv) == 1
        err = capsys.readouterr().err
        assert "ERROR [INVALID_ARGUMENT]" in err and snippet in err, (argv, err)

    orig_resolve = Path.resolve

    def fail_resolve(self: Path, strict: bool = False) -> Path:
        if "bad?local" in str(self):
            raise OSError("illegal path")
        return orig_resolve(self, strict=strict)

    monkeypatch.setattr(Path, "resolve", fail_resolve)
    for argv in (
        ["sync", "bad?local", "/srv/app"],
        ["push", "bad?local", "/srv/app/a.txt"],
        ["pull", "/srv/app/a.txt", "bad?local"],
    ):
        assert cli.main(argv) == 1
        err = capsys.readouterr().err
        assert "ERROR [INVALID_ARGUMENT]" in err and "Invalid local_" in err

    assert fake.calls == []
