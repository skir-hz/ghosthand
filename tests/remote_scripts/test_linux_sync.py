"""Unit, wire-protocol and ownership tests for the embedded linux_sync.py receiver."""

from __future__ import annotations

import contextlib
import ctypes
import errno
import io
import json
import os
import stat
import subprocess
import sys
import threading
import unittest
from types import SimpleNamespace
from typing import Any, Optional
from unittest import mock

from _support import (
    IS_LINUX,
    IS_POSIX,
    PROCESS_TIMEOUT,
    SYNC_END,
    TempDirTestCase,
    fake_stdio,
    load_script,
    pack_sync_frame,
    spawn_script,
)

linux_sync = load_script("linux_sync")

# The dir_fd code path only exists on POSIX; the path-based fallback runs everywhere.
DIR_FD_MODES = (False, True) if linux_sync._USE_DIR_FD else (False,)

Reply = tuple  # (keyword, decoded JSON payload or None)


def file_frame(rel: Any, data: bytes = b"", *, is_new: bool = True, is_exec: bool = False) -> bytes:
    return pack_sync_frame(
        {"rel": rel, "size": len(data), "is_new": is_new, "is_exec": is_exec}, data
    )


def dirs_frame(*dirs: Any) -> bytes:
    return pack_sync_frame({"op": "dirs", "dirs": list(dirs)})


def parse_replies(raw: bytes) -> list[Reply]:
    replies: list[Reply] = []
    for line in raw.decode("ascii").splitlines():
        keyword, _, body = line.partition(" ")
        replies.append((keyword, json.loads(body) if body else None))
    return replies


def fake_accounts() -> Any:
    users = {
        "www-data": SimpleNamespace(pw_uid=33, pw_gid=34),
        "root": SimpleNamespace(pw_uid=0, pw_gid=0),
    }
    groups = {"www-data": SimpleNamespace(gr_gid=34)}
    by_uid = {user.pw_uid: user for user in users.values()}
    return mock.patch.dict(
        sys.modules,
        {
            "pwd": SimpleNamespace(getpwnam=users.__getitem__, getpwuid=by_uid.__getitem__),
            "grp": SimpleNamespace(getgrnam=groups.__getitem__),
        },
    )


class SyncTestCase(TempDirTestCase):
    def setUp(self) -> None:
        super().setUp()
        self.target = self.tmp / "app"

    def assert_sync_error(self, code: str, func: Any, *args: Any) -> str:
        with self.assertRaises(linux_sync._SyncErr) as caught:
            func(*args)
        self.assertEqual(caught.exception.code, code)
        return caught.exception.message

    def assert_no_temp_files(self) -> None:
        self.assertEqual([p.name for p in self.tmp.rglob("*") if p.name.endswith(".tmp")], [])


class ValidationTests(SyncTestCase):
    def test_is_safe_rel(self) -> None:
        for rel in ("a", "assets/app.js", ".hidden/x", "a..b/c", "中文/文件.txt"):
            with self.subTest(rel=rel):
                self.assertTrue(linux_sync._is_safe_rel(rel))
        for rel in (
            "",
            ".",
            "..",
            "../escape",
            "a/../b",
            "a/./b",
            "a//b",
            "a/",
            "/abs/path",
            "a\\b",
            "a/\0b",
            None,
            5,
            b"a",
            ["a"],
        ):
            with self.subTest(rel=rel):
                self.assertFalse(linux_sync._is_safe_rel(rel))

    def test_sync_err_attributes(self) -> None:
        err = linux_sync._SyncErr("SOME_CODE", "some message")
        self.assertEqual(
            (err.code, err.message, str(err)), ("SOME_CODE", "some message", "some message")
        )

    def test_validate_target(self) -> None:
        validate = linux_sync._validate_target
        validate(str(self.tmp))
        validate(str(self.tmp / "missing" / "nested"))
        self.assertFalse((self.tmp / "missing").exists())
        for bad in ("", "relative/dest", str(self.tmp) + "\0"):
            with self.subTest(target=bad):
                self.assert_sync_error("INVALID_ARGUMENT", validate, bad)
        plain = self.tmp / "plain"
        plain.write_bytes(b"")
        self.assert_sync_error("NOT_A_DIRECTORY", validate, str(plain))

    @unittest.skipUnless(IS_POSIX, "needs POSIX symlink and lstat semantics")
    def test_validate_target_symlinks_and_file_parent(self) -> None:
        validate = linux_sync._validate_target
        (self.tmp / "real").mkdir()
        os.symlink("real", str(self.tmp / "link"))
        self.assert_sync_error("INVALID_ARGUMENT", validate, str(self.tmp / "link"))
        # An existing directory reached through a symlinked ancestor stays allowed.
        (self.tmp / "real" / "sub").mkdir()
        validate(str(self.tmp / "link" / "sub"))
        # Below a regular file POSIX lstat reports ENOTDIR, which the baseline does not translate
        # to _SyncErr (main() turns it into IO_ERROR). Windows reports ENOENT; see below.
        (self.tmp / "plain").write_bytes(b"")
        with self.assertRaises(NotADirectoryError):
            validate(str(self.tmp / "plain" / "sub"))

    @unittest.skipIf(IS_POSIX, "POSIX lstat reports ENOTDIR below a regular file")
    def test_validate_target_file_parent_on_windows(self) -> None:
        (self.tmp / "plain").write_bytes(b"")
        self.assert_sync_error(
            "NOT_A_DIRECTORY", linux_sync._validate_target, str(self.tmp / "plain" / "sub")
        )

    def test_parse_chown(self) -> None:
        with fake_accounts():
            for spec, expected in (
                ("", None),
                ("www-data", (33, -1)),
                ("www-data:www-data", (33, 34)),
                ("www-data:", (33, 34)),
                ("33:", (33, 34)),
                (":www-data", (-1, 34)),
                ("1234", (1234, -1)),
                ("1234:5678", (1234, 5678)),
            ):
                with self.subTest(spec=spec):
                    self.assertEqual(linux_sync._parse_chown(spec), expected)
            for spec, text in (
                ("nosuchuser:www-data", "unknown user nosuchuser"),
                ("www-data:nosuchgroup", "unknown group nosuchgroup"),
                ("1234:", "unknown user 1234"),
                ("\u0661\u0662", "unknown user"),
            ):
                with self.subTest(spec=spec):
                    message = self.assert_sync_error(
                        "INVALID_ARGUMENT", linux_sync._parse_chown, spec
                    )
                    self.assertIn(text, message)

    def test_parse_chown_without_account_modules(self) -> None:
        with mock.patch.dict(sys.modules, {"pwd": None, "grp": None}):
            self.assertIsNone(linux_sync._parse_chown(""))
            self.assert_sync_error("IO_ERROR", linux_sync._parse_chown, "root")


class WireProtocolTests(SyncTestCase):
    """Runs the receiver as a real isolated subprocess, exactly one session per call."""

    def run_session(
        self,
        *frames: bytes,
        chown: str = "",
        mode: str = "",
        target: Optional[str] = None,
        end: bytes = SYNC_END,
    ) -> list[Reply]:
        # argv[1] is the bootstrap's compressed payload slot and is ignored by the receiver.
        proc = spawn_script("linux_sync", "unused", target or str(self.target), chown, mode)
        try:
            out, err = proc.communicate(b"".join(frames) + end, timeout=PROCESS_TIMEOUT)
        except subprocess.TimeoutExpired:
            proc.kill()
            proc.communicate()
            raise
        self.assertEqual(err, b"")
        replies = parse_replies(out)
        self.assertEqual(proc.returncode, 2 if replies[-1][0] == "ERR" else 0)
        self.assert_no_temp_files()
        return replies

    def assert_err(self, replies: list[Reply], code: str) -> None:
        self.assertEqual((replies[-1][0], replies[-1][1]["code"]), ("ERR", code))

    def test_ready_precedes_any_mutation_and_ok_is_streamed(self) -> None:
        proc = spawn_script("linux_sync", "unused", str(self.target), "", "")
        watchdog = threading.Timer(PROCESS_TIMEOUT, proc.kill)
        watchdog.start()
        self.addCleanup(watchdog.cancel)
        assert proc.stdin is not None and proc.stdout is not None
        self.assertEqual(proc.stdout.readline(), b"READY\n")
        self.assertFalse(self.target.exists())
        proc.stdin.write(file_frame("a.txt", b"abc"))
        proc.stdin.flush()
        self.assertEqual(proc.stdout.readline(), b'OK {"rel":"a.txt","bytes":3}\n')
        self.assertEqual((self.target / "a.txt").read_bytes(), b"abc")
        out, err = proc.communicate(SYNC_END, timeout=PROCESS_TIMEOUT)
        self.assertEqual((out, err, proc.returncode), (b'DONE {"files":1}\n', b"", 0))

    def test_new_tree(self) -> None:
        big = bytes(range(256)) * 2500  # 640 000 bytes, more than two 256 KiB reads.
        replies = self.run_session(
            dirs_frame("empty/nested", "assets", "assets"),
            file_frame("assets/big.bin", big),
            file_frame("run.sh", b"#!/bin/sh\n", is_exec=True),
            file_frame("assets/空.txt"),
        )
        self.assertEqual(
            replies,
            [
                ("READY", None),
                ("OK", {"rel": "assets/big.bin", "bytes": len(big)}),
                ("OK", {"rel": "run.sh", "bytes": 10}),
                ("OK", {"rel": "assets/空.txt", "bytes": 0}),
                ("DONE", {"files": 3}),
            ],
        )
        self.assertTrue((self.target / "empty" / "nested").is_dir())
        self.assertEqual((self.target / "assets" / "big.bin").read_bytes(), big)
        self.assertEqual((self.target / "assets" / "空.txt").read_bytes(), b"")
        if IS_POSIX:
            self.assertEqual(stat.S_IMODE((self.target / "run.sh").stat().st_mode), 0o755)
            self.assertEqual(stat.S_IMODE((self.target / "assets/big.bin").stat().st_mode), 0o644)

    def test_empty_session_does_not_create_target(self) -> None:
        self.assertEqual(self.run_session(), [("READY", None), ("DONE", {"files": 0})])
        self.assertFalse(self.target.exists())

    def test_is_new_never_overwrites(self) -> None:
        self.target.mkdir()
        (self.target / "a.txt").write_bytes(b"existing")
        replies = self.run_session(file_frame("first.txt", b"1"), file_frame("a.txt", b"new"))
        self.assertEqual([reply[0] for reply in replies], ["READY", "OK", "ERR"])
        self.assert_err(replies, "TARGET_EXISTS")
        self.assertEqual((self.target / "a.txt").read_bytes(), b"existing")
        self.assertEqual((self.target / "first.txt").read_bytes(), b"1")

    def test_overwrite_replaces_content_and_keeps_mode(self) -> None:
        self.target.mkdir()
        existing = self.target / "a.txt"
        existing.write_bytes(b"a much longer previous content")
        existing.chmod(0o600)
        inode = existing.stat().st_ino
        replies = self.run_session(
            file_frame("a.txt", b"v2", is_new=False, is_exec=True),
            file_frame("created.txt", b"c", is_new=False),
        )
        self.assertEqual(replies[-1], ("DONE", {"files": 2}))
        self.assertEqual(existing.read_bytes(), b"v2")
        self.assertEqual((self.target / "created.txt").read_bytes(), b"c")
        # A different inode proves replacement by rename instead of an in-place rewrite.
        self.assertNotEqual(existing.stat().st_ino, inode)
        if IS_POSIX:
            self.assertEqual(stat.S_IMODE(existing.stat().st_mode), 0o600)

    def test_explicit_mode(self) -> None:
        self.target.mkdir()
        (self.target / "old.txt").write_bytes(b"old")
        replies = self.run_session(
            file_frame("old.txt", b"o", is_new=False),
            file_frame("new.sh", b"n", is_exec=True),
            mode=str(0o640),
        )
        self.assertEqual(replies[-1], ("DONE", {"files": 2}))
        if IS_POSIX:
            for name in ("old.txt", "new.sh"):
                self.assertEqual(stat.S_IMODE((self.target / name).stat().st_mode), 0o640)

    def test_unsafe_relative_paths_rejected(self) -> None:
        for rel in ("../escape.txt", "/abs.txt", "a/../../escape.txt", "a\\b", "", None):
            for frame in (file_frame(rel, b"x"), dirs_frame(rel)):
                with self.subTest(rel=rel, frame=frame):
                    replies = self.run_session(frame)
                    self.assertEqual([reply[0] for reply in replies], ["READY", "ERR"])
                    self.assert_err(replies, "INVALID_ARGUMENT")
        self.assertEqual([path.name for path in self.tmp.rglob("*")], ["app"])

    def test_invalid_headers(self) -> None:
        for size in (-1, True, "3", None, 1.5):
            with self.subTest(size=size):
                replies = self.run_session(
                    pack_sync_frame({"rel": "a", "size": size, "is_new": True})
                )
                self.assert_err(replies, "INVALID_ARGUMENT")
        self.assert_err(self.run_session(end=b"\x7f\xff\xff\xff"), "INVALID_ARGUMENT")

    def test_truncated_stream_leaves_no_partial_file(self) -> None:
        truncated = file_frame("a.txt", b"0123456789")[:-4]
        replies = self.run_session(truncated, end=b"")
        self.assertEqual([reply[0] for reply in replies], ["READY", "ERR"])
        self.assert_err(replies, "IO_ERROR")
        self.assertIn("Unexpected EOF", replies[-1][1]["message"])
        self.assertEqual(list(self.target.iterdir()), [])

    def test_preflight_errors_come_instead_of_ready(self) -> None:
        plain = self.tmp / "plain"
        plain.write_bytes(b"")
        for target, code in (
            ("relative/dest", "INVALID_ARGUMENT"),
            (str(plain), "NOT_A_DIRECTORY"),
            (str(plain / "sub"), "IO_ERROR" if IS_POSIX else "NOT_A_DIRECTORY"),
        ):
            with self.subTest(target=target):
                replies = self.run_session(target=target)
                self.assertEqual(len(replies), 1)
                self.assert_err(replies, code)
        replies = self.run_session(chown="no-such-user-ghosthand")
        self.assertEqual(len(replies), 1)
        self.assert_err(replies, "INVALID_ARGUMENT" if IS_POSIX else "IO_ERROR")

    def test_path_segment_conflicts(self) -> None:
        self.target.mkdir()
        (self.target / "file").write_bytes(b"")
        (self.target / "dir").mkdir()
        for frame, code in (
            (dirs_frame("file/sub"), "INVALID_ARGUMENT"),
            (file_frame("file/x", b"x"), "INVALID_ARGUMENT"),
            (file_frame("missing/x", b"x"), "PATH_NOT_FOUND"),
            (file_frame("dir", b"x", is_new=False), "INVALID_ARGUMENT"),
        ):
            with self.subTest(frame=frame):
                self.assert_err(self.run_session(frame), code)

    @unittest.skipUnless(IS_POSIX, "symlinks need extra privileges on Windows")
    def test_symlink_segments_rejected(self) -> None:
        outside = self.tmp / "outside"
        outside.mkdir()
        self.target.mkdir()
        os.symlink(str(outside), str(self.target / "link"))
        (outside / "victim").write_bytes(b"keep")
        os.symlink(str(outside / "victim"), str(self.target / "leaf"))
        for frame in (
            dirs_frame("link/sub"),
            file_frame("link/x", b"x"),
            file_frame("leaf", b"x", is_new=False),
        ):
            with self.subTest(frame=frame):
                self.assert_err(self.run_session(frame), "INVALID_ARGUMENT")
        self.assertEqual([path.name for path in outside.iterdir()], ["victim"])
        self.assertEqual((outside / "victim").read_bytes(), b"keep")

    @unittest.skipUnless(IS_POSIX, "chown is POSIX only")
    def test_chown_to_self(self) -> None:
        replies = self.run_session(
            dirs_frame("sub"), file_frame("sub/a", b"x"), chown=f"{os.getuid()}:{os.getgid()}"
        )
        self.assertEqual(replies[-1], ("DONE", {"files": 1}))


class OwnershipTests(SyncTestCase):
    """Runs the receiver in-process with recorded fchown/fchmod/commit calls, on both path strategies."""

    def setUp(self) -> None:
        super().setUp()
        self.target.mkdir()
        self.ops: list[tuple[Any, ...]] = []

    def run_receiver(
        self,
        *frames: bytes,
        use_dir_fd: bool,
        chown: str = "",
        mode: str = "",
        existing: Optional[tuple[int, int, int]] = None,
        fchown_error: Optional[Any] = None,
        extra: tuple[Any, ...] = (),
    ) -> list[Reply]:
        """existing=(mode, uid, gid) fakes the lstat result of files named *.txt."""
        ops = self.ops = []
        real_lstat, real_link, real_replace = os.lstat, os.link, os.replace

        def fake_lstat(path: Any, **kwargs: Any) -> Any:
            result = real_lstat(path, **kwargs)
            if existing is None or not os.fspath(path).endswith(".txt"):
                return result
            return SimpleNamespace(
                st_mode=stat.S_IFREG | existing[0], st_uid=existing[1], st_gid=existing[2]
            )

        def fchown(_fd: int, uid: int, gid: int) -> None:
            ops.append(("fchown", uid, gid))
            if fchown_error is not None:
                error = fchown_error(uid, gid)
                if error is not None:
                    raise error

        def link(src: str, dst: str, **kwargs: Any) -> None:
            ops.append(("link", os.path.basename(dst)))
            real_link(src, dst, **kwargs)

        def replace(src: str, dst: str, **kwargs: Any) -> None:
            ops.append(("replace", os.path.basename(dst)))
            real_replace(src, dst, **kwargs)

        stdout = io.BytesIO()
        with contextlib.ExitStack() as stack:
            for patcher in (
                fake_accounts(),
                mock.patch.object(sys, "argv", ["-c", "unused", str(self.target), chown, mode]),
                mock.patch.object(linux_sync, "_USE_DIR_FD", use_dir_fd),
                mock.patch.object(os, "lstat", fake_lstat),
                mock.patch.object(os, "fchown", fchown, create=True),
                mock.patch.object(
                    os, "fchmod", lambda _fd, value: ops.append(("fchmod", value)), create=True
                ),
                mock.patch.object(
                    os,
                    "lchown",
                    lambda path, uid, gid: ops.append(("lchown", os.path.basename(path), uid, gid)),
                    create=True,
                ),
                mock.patch.object(os, "link", link),
                mock.patch.object(os, "replace", replace),
                *extra,
                fake_stdio(io.BytesIO(b"".join(frames) + SYNC_END), stdout),
            ):
                stack.enter_context(patcher)
            with contextlib.suppress(SystemExit):
                linux_sync.main()
        self.assert_no_temp_files()
        return parse_replies(stdout.getvalue())

    def for_each_strategy(self) -> Any:
        for use_dir_fd in DIR_FD_MODES:
            with self.subTest(use_dir_fd=use_dir_fd):
                for name in ("a.txt", "sub/b.txt"):
                    with contextlib.suppress(FileNotFoundError):
                        (self.target / name).unlink()
                with contextlib.suppress(FileNotFoundError):
                    (self.target / "sub").rmdir()
                yield use_dir_fd

    def test_chown_and_mode_are_applied_before_commit(self) -> None:
        for use_dir_fd in self.for_each_strategy():
            replies = self.run_receiver(
                dirs_frame("sub"),
                file_frame("a.txt", b"aaa"),
                file_frame("sub/b.txt", b"bbb"),
                use_dir_fd=use_dir_fd,
                chown="www-data:www-data",
                mode=str(0o640),
            )
            self.assertEqual(replies[-1], ("DONE", {"files": 2}))
            expected = [
                ("fchown", 33, 34),
                ("fchmod", 0o640),
                ("link", "a.txt"),
                ("fchown", 33, 34),
                ("fchmod", 0o640),
                ("link", "b.txt"),
            ]
            # Directories follow at the end: through descriptors, or lchown on the fallback path.
            if use_dir_fd:
                expected += [("fchown", 33, 34)] * 2
            else:
                expected += [("lchown", "app", 33, 34), ("lchown", "sub", 33, 34)]
            self.assertEqual(self.ops, expected)

    def overwrite(self, use_dir_fd: bool, **kwargs: Any) -> list[Reply]:
        (self.target / "a.txt").write_bytes(b"old")
        return self.run_receiver(
            file_frame("a.txt", b"new", is_new=False), use_dir_fd=use_dir_fd, **kwargs
        )

    def test_overwrite_preserves_owner_and_special_bits(self) -> None:
        for use_dir_fd in self.for_each_strategy():
            self.overwrite(use_dir_fd, existing=(0o4755, 37, 43))
            self.assertEqual(
                self.ops, [("fchown", 37, 43), ("fchmod", 0o4755), ("replace", "a.txt")]
            )

    def test_setid_stripped_when_owner_cannot_be_preserved(self) -> None:
        for code in (errno.EPERM, errno.EOPNOTSUPP, errno.EINVAL, errno.ENOSYS):
            for use_dir_fd in self.for_each_strategy():
                replies = self.overwrite(
                    use_dir_fd,
                    existing=(0o6755, 999, 999),
                    fchown_error=lambda _uid, _gid, code=code: OSError(code, "denied"),
                )
                self.assertEqual(replies[-1], ("DONE", {"files": 1}))
                self.assertIn(("fchmod", 0o755), self.ops)

    def test_unexpected_preserve_error_aborts(self) -> None:
        for use_dir_fd in self.for_each_strategy():
            replies = self.overwrite(
                use_dir_fd,
                existing=(0o644, 999, 999),
                fchown_error=lambda _uid, _gid: OSError(errno.EIO, "disk"),
            )
            self.assertEqual((replies[-1][0], replies[-1][1]["code"]), ("ERR", "IO_ERROR"))
            self.assertEqual((self.target / "a.txt").read_bytes(), b"old")

    def test_setid_stripped_when_chown_changes_owner(self) -> None:
        for use_dir_fd in self.for_each_strategy():
            self.overwrite(use_dir_fd, existing=(0o4755, 37, 43), chown="root")
            # The unspecified group keeps its existing value on the replacement file.
            self.assertEqual(self.ops[:2], [("fchown", 0, 43), ("fchmod", 0o755)])
            self.overwrite(use_dir_fd, existing=(0o6755, 37, 43), chown="www-data:www-data")
            self.assertEqual(self.ops[:2], [("fchown", 33, 34), ("fchmod", 0o755)])

    def test_setid_kept_when_chown_is_a_no_op_or_mode_is_explicit(self) -> None:
        for use_dir_fd in self.for_each_strategy():
            self.overwrite(use_dir_fd, existing=(0o4755, 0, 43), chown="root")
            self.assertEqual(self.ops[:2], [("fchown", 0, 43), ("fchmod", 0o4755)])
            self.overwrite(use_dir_fd, existing=(0o755, 37, 43), chown="root", mode=str(0o4711))
            self.assertEqual(self.ops[:2], [("fchown", 0, 43), ("fchmod", 0o4711)])

    def test_partial_chown_falls_back_to_requested_ids(self) -> None:
        for use_dir_fd in self.for_each_strategy():
            replies = self.overwrite(
                use_dir_fd,
                existing=(0o4755, 37, 43),
                chown="root",
                fchown_error=lambda _uid, gid: (
                    OSError(errno.EPERM, "group denied") if gid == 43 else None
                ),
            )
            self.assertEqual(replies[-1], ("DONE", {"files": 1}))
            self.assertEqual(
                self.ops[:3], [("fchown", 0, 43), ("fchown", 0, -1), ("fchmod", 0o755)]
            )

    def test_denied_chown_never_commits(self) -> None:
        for use_dir_fd in self.for_each_strategy():
            replies = self.run_receiver(
                file_frame("a.txt", b"new"),
                use_dir_fd=use_dir_fd,
                chown="www-data:www-data",
                fchown_error=lambda _uid, _gid: OSError(errno.EPERM, "denied"),
            )
            self.assertEqual((replies[-1][0], replies[-1][1]["code"]), ("ERR", "PERMISSION_DENIED"))
            self.assertEqual(list(self.target.iterdir()), [])

    def test_new_file_without_atomic_support_fails(self) -> None:
        def no_link(*_args: Any, **_kwargs: Any) -> None:
            raise OSError(errno.EOPNOTSUPP, "Operation not supported")

        for use_dir_fd in self.for_each_strategy():
            replies = self.run_receiver(
                file_frame("a.txt", b"new"),
                use_dir_fd=use_dir_fd,
                extra=(
                    mock.patch.object(os, "link", no_link),
                    mock.patch.object(linux_sync, "_load_renameat2", lambda: None),
                ),
            )
            self.assertEqual(
                (replies[-1][0], replies[-1][1]["code"]), ("ERR", "ATOMIC_UNSUPPORTED")
            )
            self.assertEqual(list(self.target.iterdir()), [])
            self.assertNotIn(("replace", "a.txt"), self.ops)


class CommitNewAtomicTests(SyncTestCase):
    UNSUPPORTED = frozenset(
        {errno.EPERM, errno.EOPNOTSUPP, errno.ENOSYS, errno.EXDEV, errno.EMLINK}
    )

    def commit(self, renameat2: Any) -> None:
        linux_sync._commit_new_atomic(
            str(self.tmp / "tmp"),
            str(self.tmp / "dest"),
            pfd=None,
            renameat2=renameat2,
            unsupported_errnos=self.UNSUPPORTED,
            rel="dest",
        )

    def test_renameat2_errno_mapping(self) -> None:
        def failing(code: int) -> Any:
            def call(*_args: Any) -> int:
                ctypes.set_errno(code)
                return -1

            return call

        with mock.patch.object(os, "link", side_effect=OSError(errno.EPERM, "x")):
            for code, expected in (
                (errno.EEXIST, "TARGET_EXISTS"),
                (errno.EINVAL, "ATOMIC_UNSUPPORTED"),
                (errno.ENOSYS, "ATOMIC_UNSUPPORTED"),
            ):
                with self.subTest(errno=errno.errorcode[code]):
                    self.assert_sync_error(expected, self.commit, failing(code))
            with self.assertRaises(OSError) as caught:
                self.commit(failing(errno.ENOSPC))
            self.assertEqual(caught.exception.errno, errno.ENOSPC)

    def test_unrelated_link_errors_do_not_reach_renameat2(self) -> None:
        renameat2 = mock.Mock(return_value=0)
        io_error = mock.patch.object(os, "link", side_effect=OSError(errno.EIO, "x"))
        with io_error, self.assertRaises(OSError):
            self.commit(renameat2)
        with mock.patch.object(os, "link", side_effect=FileExistsError(errno.EEXIST, "x")):
            self.assert_sync_error("TARGET_EXISTS", self.commit, renameat2)
        renameat2.assert_not_called()

    @unittest.skipUnless(IS_LINUX, "renameat2 is Linux only")
    def test_real_renameat2_fallback(self) -> None:
        renameat2 = linux_sync._load_renameat2()
        if renameat2 is None:
            self.skipTest("libc has no renameat2 wrapper")
        tmp, dest = self.tmp / "tmp", self.tmp / "dest"
        with mock.patch.object(os, "link", side_effect=OSError(errno.EPERM, "x")):
            tmp.write_bytes(b"one")
            self.commit(renameat2)
            self.assertEqual((dest.read_bytes(), tmp.exists()), (b"one", False))
            tmp.write_bytes(b"two")
            self.assert_sync_error("TARGET_EXISTS", self.commit, renameat2)
        self.assertEqual((dest.read_bytes(), tmp.read_bytes()), (b"one", b"two"))


if __name__ == "__main__":
    unittest.main()
