"""Standalone Linux helper invoked over SSH with a single JSON request on stdin."""

from __future__ import annotations

import hashlib
import json
import os
import re
import select
import shutil
import signal
import stat
import subprocess
import sys
import time
from contextlib import suppress
from pathlib import Path
from typing import Any

LOG_LIMIT = 256 * 1024
JOB_ID_RE = re.compile(r"^[0-9a-f]{32}$")


def identity(pid: int, *, live: bool = False) -> list[int] | None:
    # Split after the last ') ' because comm can contain spaces/parens; return (pid, pgrp, sid, starttime) to guard against PID reuse.
    try:
        fields = Path(f"/proc/{pid}/stat").read_bytes().rsplit(b") ", 1)[1].split()
    except (FileNotFoundError, ProcessLookupError):
        return None
    if live and fields[0] == b"Z":
        return None
    return [pid, int(fields[2]), int(fields[3]), int(fields[19])]


def _inaccessible_to_self(proc_dir: Path, my_uid: int | None) -> bool:
    """Return True if proc_dir may belong to the current user (False if vanished or another uid)."""
    try:
        st_uid = os.stat(proc_dir).st_uid
    except (FileNotFoundError, ProcessLookupError):
        return False
    except OSError:
        return True
    return my_uid is None or st_uid == my_uid


def _group_has_live_process(
    pgid: int, proc_root: Path = Path("/proc")
) -> bool | None:
    # Verify /proc is mounted and both self and WNOWAIT-pinned leader stat files are readable.
    try:
        (proc_root / str(os.getpid()) / "stat").read_bytes()
        (proc_root / str(pgid) / "stat").read_bytes()
        with os.scandir(proc_root) as entries:
            pids = [entry.name for entry in entries if entry.name.isdecimal()]
    except OSError:
        return None
    getuid: Any = getattr(os, "getuid", None)
    my_uid: int | None = getuid() if getuid is not None else None
    saw_inaccessible = False
    for pid_name in pids:
        proc_dir = proc_root / pid_name
        try:
            raw = (proc_dir / "stat").read_bytes()
        except (FileNotFoundError, ProcessLookupError):
            continue
        except OSError:
            if _inaccessible_to_self(proc_dir, my_uid):
                saw_inaccessible = True
            continue
        try:
            fields = raw.rsplit(b") ", 1)[1].split()
            if len(fields) < 3 or int(fields[2]) != pgid:
                continue
        except (ValueError, IndexError):
            continue
        if not fields[0].startswith(b"Z"):
            return True
        # Main thread is a zombie, but sibling threads in the same thread group may still be running.
        task_dir = proc_dir / "task"
        try:
            with os.scandir(task_dir) as task_entries:
                tids = [entry.name for entry in task_entries if entry.name.isdecimal()]
        except (FileNotFoundError, ProcessLookupError):
            if proc_dir.exists():
                saw_inaccessible = True
            continue
        except OSError:
            if _inaccessible_to_self(proc_dir, my_uid):
                saw_inaccessible = True
            continue
        for tid_name in tids:
            tid_dir = task_dir / tid_name
            try:
                t_raw = (tid_dir / "stat").read_bytes()
            except (FileNotFoundError, ProcessLookupError):
                if tid_dir.exists():
                    saw_inaccessible = True
                continue
            except OSError:
                if _inaccessible_to_self(proc_dir, my_uid):
                    saw_inaccessible = True
                continue
            try:
                t_fields = t_raw.rsplit(b") ", 1)[1].split()
            except IndexError:
                continue
            if t_fields and not t_fields[0].startswith(b"Z"):
                return True
    if saw_inaccessible:
        return None
    return False


def save(directory: Path, record: dict[str, Any]) -> None:
    # Atomic write-and-replace so concurrent status polls never read a partial state file.
    tmp = directory / "state.tmp"
    tmp.write_text(json.dumps(record))
    tmp.replace(directory / "state")


def inspect(directory: Path) -> dict[str, Any]:
    record = json.loads((directory / "state").read_bytes())
    if record["state"] == "running" and (
        record["boot"] != Path("/proc/sys/kernel/random/boot_id").read_text()
        or identity(record["monitor"][0], live=True) != record["monitor"]
        or identity(record["leader"][0]) != record["leader"]
    ):
        # Re-read state once before marking lost in case the monitor just recorded a normal exit.
        latest = json.loads((directory / "state").read_bytes())
        if latest["state"] != "running":
            return latest
        record["state"] = "lost"
    return record


# Known POSIX-compatible shells supporting `-c` and `shlex.join` quoting (matches remote_exec.py).
_POSIX_SHELLS = frozenset(
    {
        "sh",
        "dash",
        "bash",
        "zsh",
        "ash",
        "ksh",
        "ksh93",
        "mksh",
        "pdksh",
        "yash",
        "oksh",
    }
)


def _job_shell() -> str:
    shell = os.environ.get("SHELL", "").strip()
    if (
        shell.startswith("/")
        and os.path.basename(shell) in _POSIX_SHELLS
        and os.path.isfile(shell)
        and os.access(shell, os.X_OK)
    ):
        return shell
    return "/bin/sh"


def supervise(
    directory: Path, command: str, cwd: str, ready: int, job_umask: int
) -> None:
    # Detach into a fresh session with stdio on /dev/null so the monitor survives SSH/WSL channel teardown.
    os.setsid()
    with open(os.devnull, "r+b") as null:
        for fd in (0, 1, 2):
            os.dup2(null.fileno(), fd)
    started = time.monotonic()
    with (directory / "log").open("xb", buffering=0) as log:
        # Popen has no umask argument before Python 3.9. This process has no other threads.
        private_umask = os.umask(job_umask)
        try:
            child = subprocess.Popen(
                # As an argument, the command would be visible to a "pkill -f" that it runs itself.
                [_job_shell(), "-c", 'eval "unset GHOSTHAND_COMMAND;$GHOSTHAND_COMMAND"'],
                env={**os.environ, "GHOSTHAND_COMMAND": command},
                stdout=subprocess.PIPE,
                stderr=subprocess.STDOUT,
                start_new_session=True,
            )
        finally:
            os.umask(private_umask)
        assert child.stdout is not None
        pipe = child.stdout.fileno()
        os.set_blocking(pipe, False)
        leader = identity(child.pid)
        # Verify child became its own pgrp and session leader (pid == pgrp == sid) so killpg targets only this job.
        assert leader and leader[:3] == [child.pid] * 3
        record: dict[str, Any] = {
            "state": "running",
            "exit_code": None,
            "started": started,
            "created_at": time.time(),
            "finished_at": None,
            "duration_ms": None,
            "cwd": cwd,
            "command": command[:2000],
            "monitor": identity(os.getpid()),
            "leader": leader,
            "boot": Path("/proc/sys/kernel/random/boot_id").read_text(),
        }
        save(directory, record)
        # Unblock ssh_job_start only after initial state is persisted on disk.
        with suppress(BrokenPipeError):
            os.write(ready, b"1")
        os.close(ready)
        deadline = None
        escalated = False
        eof = False
        while True:
            if not eof:
                data = None
                if select.select([pipe], [], [], 0.05)[0]:
                    data = os.read(pipe, 65536)
                if data:
                    # One extra byte records overflow while bounding the raw file.
                    log.write(data[: max(0, LOG_LIMIT + 1 - log.tell())])
                eof = data == b""
            else:
                time.sleep(0.05)
            # WNOWAIT pins the group leader's PID until the last group check and signal.
            if finished := os.waitid(
                os.P_PID, child.pid, os.WEXITED | os.WNOHANG | os.WNOWAIT
            ):
                live = _group_has_live_process(child.pid)
                if live is None:
                    record["state"] = "lost"
                    break
                if not live:
                    # Drain queued output without waiting for descendants outside the group.
                    while select.select([pipe], [], [], 0)[0]:
                        chunk = os.read(pipe, 65536)
                        if not chunk:
                            break
                        log.write(chunk[: max(0, LOG_LIMIT + 1 - log.tell())])
                        if log.tell() > LOG_LIMIT:
                            break
                    record["exit_code"] = (
                        finished.si_status
                        if finished.si_code == os.CLD_EXITED
                        else -finished.si_status
                    )
                    record["state"] = "killed" if deadline is not None else "exited"
                    break
            now = time.monotonic()
            if (deadline is None and (directory / "stop").exists()) or (
                deadline is not None and now >= deadline and not escalated
            ):
                current = inspect(directory)
                if current["state"] != "running" or current["leader"] != leader:
                    record["state"] = "lost"
                    break
                # Two-phase stop: SIGTERM first, escalate to SIGKILL after 1s, mark lost if still alive 1s later.
                try:
                    os.killpg(
                        child.pid,
                        signal.SIGTERM if deadline is None else signal.SIGKILL,
                    )
                except ProcessLookupError:
                    continue  # Observe the group's natural exit on the next pass.
                escalated = deadline is not None
                deadline = now + 1
            if escalated and deadline is not None and now >= deadline:
                record["state"] = "lost"
                break
        record["duration_ms"] = round((time.monotonic() - started) * 1000)
        record["finished_at"] = time.time()
        save(directory, record)


def _check_store_dir(path: Path) -> None:
    # Refuse symlinked, non-owned, or group/world-accessible job store directories.
    info = path.lstat()
    if (
        not stat.S_ISDIR(info.st_mode)
        or info.st_uid != os.getuid()
        or info.st_mode & 0o077
    ):
        raise PermissionError("Job store must be private")


def _created_at(directory: Path, record: dict[str, Any]) -> float:
    created = record.get("created_at")
    if isinstance(created, (int, float)) and not isinstance(created, bool):
        return float(created)
    return (directory / "state").stat().st_mtime


def _valid_job_entry(entry: Path) -> bool:
    if not JOB_ID_RE.fullmatch(entry.name):
        return False
    if not stat.S_ISDIR(entry.lstat().st_mode):
        return False
    return stat.S_ISREG((entry / "state").lstat().st_mode)


def _regular_file_bytes(directory: Path) -> int:
    total = 0
    for root_dir, _dirs, files in os.walk(directory, followlinks=False):
        root_path = Path(root_dir)
        for name in files:
            with suppress(FileNotFoundError, OSError):
                info = (root_path / name).lstat()
                if stat.S_ISREG(info.st_mode):
                    total += info.st_size
    return total


def _list_jobs(project: Path, request: dict[str, Any]) -> dict[str, Any]:
    state_filter = request.get("state", "all")
    max_results = int(request.get("max_results", 50))
    items: list[dict[str, Any]] = []
    for entry in project.iterdir():
        try:
            if not _valid_job_entry(entry):
                continue
            record = inspect(entry)
            job_state = record["state"]
            if state_filter == "running" and job_state != "running":
                continue
            if state_filter == "finished" and job_state == "running":
                continue
            duration_ms = (
                round((time.monotonic() - record["started"]) * 1000)
                if job_state == "running"
                else record.get("duration_ms")
            )
            log_size = 0
            with suppress(FileNotFoundError, OSError):
                log_info = (entry / "log").lstat()
                if stat.S_ISREG(log_info.st_mode):
                    log_size = log_info.st_size
            items.append(
                {
                    "job_id": entry.name,
                    "state": job_state,
                    "exit_code": record.get("exit_code"),
                    "duration_ms": duration_ms,
                    "log_size": log_size,
                    "created_at": _created_at(entry, record),
                    "finished_at": record.get("finished_at"),
                    "cwd": record.get("cwd"),
                    "command": record.get("command"),
                }
            )
        except (FileNotFoundError, OSError, ValueError, KeyError):
            continue
    items.sort(
        key=lambda item: (
            0 if item["state"] == "running" else 1,
            -item["created_at"],
            item["job_id"],
        )
    )
    return {
        "jobs": items[:max_results],
        "truncated": len(items) > max_results,
        "total_jobs": len(items),
    }


def _prune_jobs(project: Path, request: dict[str, Any]) -> dict[str, Any]:
    keep = request.get("keep")
    older_than_days = request.get("older_than_days")
    prune_all = bool(request.get("prune_all", False))
    running_count = 0
    finished: list[tuple[float, str, Path]] = []
    for entry in project.iterdir():
        try:
            if not _valid_job_entry(entry):
                continue
            record = inspect(entry)
            if record["state"] == "running":
                running_count += 1
                continue
            finished.append((_created_at(entry, record), entry.name, entry))
        except (FileNotFoundError, OSError, ValueError, KeyError):
            continue
    finished.sort(key=lambda row: (-row[0], row[1]))
    selected: list[tuple[float, str, Path]] = []
    kept_count = 0
    if prune_all:
        selected = finished
    else:
        cutoff = (
            time.time() - older_than_days * 86400
            if older_than_days is not None
            else None
        )
        keep_limit = (
            keep
            if keep is not None
            else (None if older_than_days is not None else 20)
        )
        for idx, row in enumerate(finished):
            job_created_at = row[0]
            if (keep_limit is not None and idx >= keep_limit) or (
                cutoff is not None and job_created_at < cutoff
            ):
                selected.append(row)
            else:
                kept_count += 1
    pruned_ids: list[str] = []
    freed_bytes = 0
    for _created, job_name, entry in selected:
        try:
            if not _valid_job_entry(entry):
                continue
            if inspect(entry)["state"] == "running":
                running_count += 1
                continue
            dir_bytes = _regular_file_bytes(entry)
            shutil.rmtree(entry)
            pruned_ids.append(job_name)
            freed_bytes += dir_bytes
        except FileNotFoundError:
            continue
    return {
        "pruned_job_ids": pruned_ids,
        "pruned_count": len(pruned_ids),
        "kept_count": kept_count,
        "running_count": running_count,
        "freed_bytes": freed_bytes,
    }


def main() -> None:
    request = json.load(sys.stdin)
    # Lock down job metadata/logs to 0700/0600, then restore original umask inside the spawned child.
    job_umask = os.umask(0o077)
    action = request["action"]
    base = Path.home() / ".ghosthand-jobs"
    project = base / hashlib.sha256(os.fsencode(request["root"])).hexdigest()
    for path in (base, project):
        if action == "start":
            path.mkdir(mode=0o700, exist_ok=True)
            _check_store_dir(path)
        else:
            try:
                _check_store_dir(path)
            except FileNotFoundError:
                if action == "list":
                    print(
                        json.dumps(
                            {"jobs": [], "truncated": False, "total_jobs": 0}
                        )
                    )
                elif action == "prune":
                    print(
                        json.dumps(
                            {
                                "pruned_job_ids": [],
                                "pruned_count": 0,
                                "kept_count": 0,
                                "running_count": 0,
                                "freed_bytes": 0,
                            }
                        )
                    )
                else:
                    print(json.dumps({"error": "JOB_NOT_FOUND"}))
                return
    if action == "list":
        print(json.dumps(_list_jobs(project, request)))
        return
    if action == "prune":
        print(json.dumps(_prune_jobs(project, request)))
        return
    directory = project / request["job_id"]
    if action == "start":
        os.chdir(request["cwd"])
        actual_cwd = Path.cwd()
        # Re-verify cwd after chdir to catch TOCTOU symlink swaps.
        if actual_cwd != Path(request["cwd"]):
            raise ValueError("cwd moved during startup")
        if request.get("restrict_to_root", True):
            cwd_roots = request.get("cwd_roots")
            allowed_roots = (
                cwd_roots if cwd_roots is not None else [request["root"]]
            )
            parents = (actual_cwd, *actual_cwd.parents)
            if not any(Path(allowed) in parents for allowed in allowed_roots):
                raise ValueError("cwd moved outside allowed roots")
        directory.mkdir()
        reader, writer = os.pipe()
        if os.fork() == 0:
            os.close(reader)
            try:
                supervise(
                    directory, request["command"], request["cwd"], writer, job_umask
                )
            finally:
                # Bypass parent stdio flushing and atexit handlers in the forked monitor.
                os._exit(0)
        os.close(writer)
        if not os.read(reader, 1):
            raise RuntimeError("Job monitor did not initialize")
        os.close(reader)
    elif not (directory / "state").exists():
        print(json.dumps({"error": "JOB_NOT_FOUND"}))
        return
    record = inspect(directory)
    if action == "kill" and record["state"] == "running":
        (directory / "stop").touch()
        until = time.monotonic() + 3
        while record["state"] == "running" and time.monotonic() < until:
            time.sleep(0.05)
            record = inspect(directory)
    result = {key: record[key] for key in ("state", "exit_code", "duration_ms")}
    if result["state"] == "running":
        result["duration_ms"] = round((time.monotonic() - record["started"]) * 1000)
    if action == "status":
        log = directory / "log"
        result.update(log_path=str(log), log_size=log.stat().st_size)
    print(json.dumps(result))


if __name__ == "__main__":
    main()
