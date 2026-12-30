"""Unit tests for the embedded linux_job.py helper plus its real process-group integration run."""

from __future__ import annotations

import contextlib
import io
import json
import os
import shutil
import subprocess
import sys
import unittest
from collections.abc import Iterator
from pathlib import Path
from types import SimpleNamespace
from typing import Any
from unittest import mock

from _support import IS_LINUX, SCRIPTS_DIR, TempDirTestCase, load_script

linux_job = load_script("linux_job")

FIXTURE = Path(__file__).resolve().parent / "fixtures" / "linux_jobs.py"
SELF_PID = os.getpid()
MY_UID = 1000
OTHER_UID = 2000


class ReachedMkdir(Exception):
    """Raised by the patched Path.mkdir once cwd validation has passed."""


class StartCwdTests(TempDirTestCase):
    def setUp(self) -> None:
        super().setUp()
        self.root = self.tmp / "proj"
        self.writable = self.tmp / "writable"
        self.outside = self.tmp / "outside"
        for directory in (self.root, self.writable, self.outside):
            directory.mkdir()
        # Registered after the temp dir cleanup, so the cwd is restored before removal.
        self.addCleanup(os.chdir, os.getcwd())

    def start(self, cwd: Path, *, chdir_target: Path | None = None, **fields: Any) -> None:
        request = {
            "action": "start",
            "job_id": "a" * 32,
            "root": str(self.root),
            "cwd": str(cwd),
            "command": "true",
            **fields,
        }
        real_chdir = os.chdir

        def fake_mkdir(path: Path, *_args: Any, **_kwargs: Any) -> None:
            # Stop right after cwd validation, before the job directory exists or os.fork runs.
            if path.name == request["job_id"]:
                raise ReachedMkdir

        with contextlib.ExitStack() as stack:
            for patcher in (
                mock.patch.object(linux_job, "_check_store_dir", lambda _path: None),
                mock.patch.object(Path, "home", classmethod(lambda _cls: self.tmp)),
                mock.patch.object(os, "umask", lambda _mask: 0o022),
                mock.patch.object(sys, "stdin", io.StringIO(json.dumps(request))),
                mock.patch.object(os, "chdir", lambda path: real_chdir(chdir_target or path)),
                mock.patch.object(Path, "mkdir", fake_mkdir),
            ):
                stack.enter_context(patcher)
            linux_job.main()

    def test_unrestricted_accepts_outside_cwd(self) -> None:
        with self.assertRaises(ReachedMkdir):
            self.start(self.outside, restrict_to_root=False)

    def test_swapped_cwd_detected_even_when_unrestricted(self) -> None:
        with self.assertRaisesRegex(ValueError, "cwd moved during startup"):
            self.start(self.writable, chdir_target=self.outside, restrict_to_root=False)

    def test_cwd_roots(self) -> None:
        roots = [str(self.root), str(self.writable)]
        with self.assertRaises(ReachedMkdir):
            self.start(self.writable, restrict_to_root=True, cwd_roots=roots)
        with self.assertRaisesRegex(ValueError, "cwd moved outside allowed roots"):
            self.start(self.outside, restrict_to_root=True, cwd_roots=roots)

    def test_defaults_restrict_to_root(self) -> None:
        with self.assertRaises(ReachedMkdir):
            self.start(self.root)
        with self.assertRaisesRegex(ValueError, "cwd moved outside allowed roots"):
            self.start(self.outside)


class JobShellTests(unittest.TestCase):
    def test_whitelist_and_fallback(self) -> None:
        existing = {
            "/bin/bash",
            "/usr/bin/zsh",
            "/usr/sbin/nologin",
            "/bin/false",
            "/bin/true",
            "/usr/bin/fish",
            "/bin/csh",
            "/opt/noexec/bash",
        }
        cases = {
            "  /bin/bash  ": "/bin/bash",
            "/usr/bin/zsh": "/usr/bin/zsh",
        }
        for invalid in (
            "",
            "   ",
            "bash",
            "./bash",
            "/nonexistent/bash",
            "/usr/sbin/nologin",
            "/bin/false",
            "/bin/true",
            "/usr/bin/fish",
            "/bin/csh",
            "/opt/noexec/bash",
        ):
            cases[invalid] = "/bin/sh"

        def access(path: str, mode: int) -> bool:
            return mode == os.X_OK and path in existing and "noexec" not in path

        with contextlib.ExitStack() as stack:
            stack.enter_context(mock.patch.object(os.path, "isfile", existing.__contains__))
            stack.enter_context(mock.patch.object(os, "access", access))
            for value, expected in cases.items():
                with self.subTest(shell=value), mock.patch.dict(os.environ, {"SHELL": value}):
                    self.assertEqual(linux_job._job_shell(), expected)
            with mock.patch.dict(os.environ):
                os.environ.pop("SHELL", None)
                self.assertEqual(linux_job._job_shell(), "/bin/sh")


def write_stat(path: Path, pid: int, state: str, pgrp: int, comm: str = "proc") -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_bytes(
        f"{pid} ({comm}) {state} 1 {pgrp} {pgrp} 0 -1 0 0 0 0 0 0 0 20 0 1 0 100\n".encode()
    )


class GroupLiveProcessTests(TempDirTestCase):
    def setUp(self) -> None:
        super().setUp()
        self.proc = self.tmp / "proc"
        self.proc.mkdir()
        self.add(SELF_PID, "R", SELF_PID)

    def add(self, pid: int, state: str, pgrp: int, comm: str = "proc") -> None:
        """Write a single-threaded process: its stat file and the matching task entry."""
        write_stat(self.proc / str(pid) / "stat", pid, state, pgrp, comm)
        write_stat(self.proc / str(pid) / "task" / str(pid) / "stat", pid, state, pgrp, comm)

    def live(self, pgid: int) -> bool | None:
        return linux_job._group_has_live_process(pgid, proc_root=self.proc)

    @contextlib.contextmanager
    def restricted(
        self,
        unreadable: tuple[Path, ...] = (),
        owners: dict[Path, int | Exception] | None = None,
    ) -> Iterator[None]:
        """Deny reads/listing of the given paths and fake the owner (or stat error) of others."""
        real_read, real_stat, real_scandir = Path.read_bytes, os.stat, os.scandir

        def read_bytes(path: Path) -> bytes:
            if path in unreadable:
                raise PermissionError("EACCES")
            return real_read(path)

        def scandir(path: Any) -> Any:
            if Path(path) in unreadable:
                raise PermissionError("EACCES")
            return real_scandir(path)

        def fake_stat(path: Any, *args: Any, **kwargs: Any) -> Any:
            owner = (owners or {}).get(Path(path)) if not isinstance(path, int) else None
            if isinstance(owner, Exception):
                raise owner
            if owner is not None:
                return SimpleNamespace(st_uid=owner)
            return real_stat(path, *args, **kwargs)

        with contextlib.ExitStack() as stack:
            for patcher in (
                mock.patch.object(os, "getuid", lambda: MY_UID, create=True),
                mock.patch.object(Path, "read_bytes", read_bytes),
                mock.patch.object(os, "stat", fake_stat),
                mock.patch.object(os, "scandir", scandir),
            ):
                stack.enter_context(patcher)
            yield

    def test_untrusted_proc_views_are_unknown(self) -> None:
        self.add(500, "Z", 500)
        empty = self.tmp / "empty"
        empty.mkdir()
        self.assertIsNone(linux_job._group_has_live_process(500, proc_root=empty))
        self.assertIsNone(self.live(999))
        with self.restricted(unreadable=(self.proc,)):
            self.assertIsNone(self.live(500))
        with self.restricted(unreadable=(self.proc / "500" / "stat",)):
            self.assertIsNone(self.live(500))

    def test_live_child(self) -> None:
        self.add(500, "Z", 500)
        self.add(501, "S", 500)
        (self.proc / "self").mkdir()
        (self.proc / "cpuinfo").write_text("processor: 0\n")
        self.assertIs(self.live(500), True)

    def test_zombie_only(self) -> None:
        self.add(500, "Z", 500)
        self.add(600, "S", 600)
        self.assertIs(self.live(500), False)

    def test_weird_comm(self) -> None:
        for state, expected in (("S", True), ("Z", False)):
            self.add(700, state, 700, comm="my ) weird (proc) ) name")
            self.assertIs(self.live(700), expected)

    def test_vanished_and_malformed_entries_ignored(self) -> None:
        self.add(800, "Z", 800)
        (self.proc / "801").mkdir()
        for pid, raw in (
            (802, b"corrupt-without-paren"),
            (803, b"803 (short) S 1\n"),
            (804, b"804 (badint) S 1 notanint\n"),
        ):
            (self.proc / str(pid)).mkdir()
            (self.proc / str(pid) / "stat").write_bytes(raw)
        self.add(805, "S", 800)
        self.assertIs(self.live(800), True)
        (self.proc / "805" / "stat").unlink()
        self.assertIs(self.live(800), False)

    def test_permission_boundaries(self) -> None:
        self.add(500, "Z", 500)
        self.add(501, "S", 501)
        blocked = self.proc / "501"
        cases: tuple[tuple[str, int | Exception, bool | None], ...] = (
            ("same user", MY_UID, None),
            ("other user", OTHER_UID, False),
            ("owner unknown", PermissionError("denied"), None),
            ("vanished", FileNotFoundError("gone"), False),
        )
        for label, owner, expected in cases:
            with self.subTest(label), self.restricted((blocked / "stat",), {blocked: owner}):
                self.assertIs(self.live(500), expected)
        # A confirmed live member wins over an unreadable same-user process.
        self.add(502, "S", 500)
        with self.restricted((blocked / "stat",), {blocked: MY_UID}):
            self.assertIs(self.live(500), True)

    def test_multithreaded_zombie_leader(self) -> None:
        self.add(500, "Z", 500)
        self.add(510, "Z", 500)
        task = self.proc / "510" / "task"
        for state, expected in (("S", True), ("R", True), ("Z", False)):
            with self.subTest(sibling=state):
                write_stat(task / "511" / "stat", 511, state, 500)
                self.assertIs(self.live(500), expected)
        with self.restricted((task,), {self.proc / "510": MY_UID}):
            self.assertIsNone(self.live(500))
        with self.restricted((task / "511" / "stat",), {self.proc / "510": MY_UID}):
            self.assertIsNone(self.live(500))
        # A missing task directory below a still existing process means a restricted procfs.
        shutil.rmtree(task)
        self.assertIsNone(self.live(500))


class SuperviseTests(TempDirTestCase):
    def test_marks_lost_when_proc_unreadable(self) -> None:
        job_dir = self.tmp / ("a" * 32)
        job_dir.mkdir()
        child = SimpleNamespace(pid=4321, stdout=SimpleNamespace(fileno=lambda: 99))
        real_read_text = Path.read_text

        def read_text(path: Path, *args: Any, **kwargs: Any) -> str:
            if path.as_posix() == "/proc/sys/kernel/random/boot_id":
                return "boot-id-1\n"
            return real_read_text(path, *args, **kwargs)

        with contextlib.ExitStack() as stack:
            for name, value in (
                ("setsid", lambda: None),
                ("dup2", lambda _src, _dst: 0),
                ("set_blocking", lambda _fd, _flag: None),
                ("write", lambda _fd, data: len(data)),
                ("read", lambda _fd, _size: b""),
                ("close", lambda _fd: None),
                ("waitid", lambda *_args: SimpleNamespace(si_code=1, si_status=0)),
                ("P_PID", 1),
                ("WEXITED", 4),
                ("WNOHANG", 1),
                ("WNOWAIT", 0x1000000),
                ("CLD_EXITED", 1),
            ):
                stack.enter_context(mock.patch.object(os, name, value, create=True))
            popen = stack.enter_context(
                mock.patch.object(linux_job.subprocess, "Popen", return_value=child)
            )
            stack.enter_context(
                mock.patch.object(linux_job.select, "select", lambda *_a: ([99], [], []))
            )
            stack.enter_context(
                mock.patch.object(
                    linux_job, "identity", lambda pid, live=False: [pid, pid, pid, 100]
                )
            )
            stack.enter_context(
                mock.patch.object(linux_job, "_group_has_live_process", lambda _pgid: None)
            )
            stack.enter_context(mock.patch.object(Path, "read_text", read_text))
            linux_job.supervise(job_dir, "make needle", "/workspace", ready=42, job_umask=0o022)
        # "pkill -f" in a command must not match the shell of its own job.
        self.assertNotIn("needle", " ".join(popen.call_args.args[0]))
        self.assertEqual(popen.call_args.kwargs["env"]["GHOSTHAND_COMMAND"], "make needle")
        saved = json.loads((job_dir / "state").read_text())
        self.assertEqual(saved["state"], "lost")
        self.assertIsNone(saved["exit_code"])
        self.assertIsNotNone(saved["finished_at"])


class IntegrationTests(unittest.TestCase):
    def test_job_lifecycle(self) -> None:
        """Run the fixture on this Linux host, or inside the WSL distro named by the variable."""
        if IS_LINUX:
            command = [sys.executable, str(FIXTURE)]
        else:
            distro = os.environ.get("GHOSTHAND_JOB_TEST_WSL")
            if os.name != "nt" or not distro:
                self.skipTest("set GHOSTHAND_JOB_TEST_WSL for the Linux process-group test")
            wsl = ["wsl.exe", "-d", distro, "--exec"]
            path = subprocess.run(
                [*wsl, "wslpath", "-a", FIXTURE.as_posix()],
                stdout=subprocess.PIPE,
                encoding="utf-8",
                timeout=30,
                check=True,
            ).stdout.strip()
            command = [*wsl, "python3", path]
        source = (SCRIPTS_DIR / "linux_job.py").read_bytes()
        result = subprocess.run(
            command,
            input=source,
            stdout=subprocess.PIPE,
            stderr=subprocess.STDOUT,
            timeout=45,
            check=False,
        )
        self.assertEqual(result.returncode, 0, result.stdout.decode("utf-8", "replace"))


if __name__ == "__main__":
    unittest.main()
