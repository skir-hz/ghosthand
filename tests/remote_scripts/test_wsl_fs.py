"""Unit, in-process RPC and subprocess loopback tests for the embedded wsl_fs.py helper."""

from __future__ import annotations

import base64
import contextlib
import ctypes
import errno
import io
import os
import stat
import unittest
from types import SimpleNamespace
from typing import Any
from unittest import mock

from _support import (
    IS_LINUX,
    IS_POSIX,
    RemoteError,
    TempDirTestCase,
    WslFsClient,
    fake_stdio,
    load_script,
    missing_attr,
    pack_wsl_frame,
)

wsl_fs = load_script("wsl_fs")

MOUNTS = ["/mnt/c", "/mnt/d", "/usr/lib/wsl/drivers"]


def identity_realpath() -> Any:
    return mock.patch.object(os.path, "realpath", lambda path: path)


def fake_stat_result(**overrides: Any) -> SimpleNamespace:
    fields: dict[str, Any] = {
        "st_mode": 0o100640,
        "st_size": 128,
        "st_mtime": 1700000500.5,
        "st_uid": 1001,
        "st_gid": 1002,
    }
    fields.update(overrides)
    return SimpleNamespace(**fields)


class ErrorMappingTests(unittest.TestCase):
    def test_map_os_error_kinds(self) -> None:
        expected = {
            errno.ENOENT: "not_found",
            errno.ENOTDIR: "not_dir",
            errno.EEXIST: "exists",
            errno.ENOTEMPTY: "not_empty",
            errno.EBUSY: "io",
            errno.EACCES: "permission",
            errno.EPERM: "permission",
            errno.EIO: "io",
            errno.ENOSPC: "io",
        }
        for code, kind in expected.items():
            with self.subTest(errno=errno.errorcode[code]):
                self.assertEqual(
                    wsl_fs._map_os_error(OSError(code, "boom")),
                    {"error": kind, "message": "boom", "errno": code},
                )

    def test_map_os_error_without_errno_uses_text(self) -> None:
        self.assertEqual(
            wsl_fs._map_os_error(OSError("plain")),
            {"error": "io", "message": "plain", "errno": None},
        )


class FrameTests(unittest.TestCase):
    def test_round_trip_and_clean_eof(self) -> None:
        buf = io.BytesIO()
        wsl_fs._write_frame(buf, {"op": "x", "name": "中文"}, b"\x00\xff")
        self.assertEqual(buf.getvalue(), pack_wsl_frame({"op": "x", "name": "中文"}, b"\x00\xff"))
        buf.seek(0)
        self.assertEqual(wsl_fs._read_frame(buf), ({"op": "x", "name": "中文"}, b"\x00\xff"))
        self.assertIsNone(wsl_fs._read_frame(buf))

    def test_truncated_frames_raise(self) -> None:
        frame = pack_wsl_frame({"op": "x"}, b"payload")
        for cut in range(1, len(frame)):
            with self.subTest(cut=cut), self.assertRaises(EOFError):
                wsl_fs._read_frame(io.BytesIO(frame[:cut]))

    def test_non_object_metadata_rejected(self) -> None:
        with self.assertRaises(TypeError):
            wsl_fs._read_frame(io.BytesIO(b"\x00\x00\x00\x02[]\x00\x00\x00\x00"))


class MountAndPathTests(unittest.TestCase):
    def test_under_mounts(self) -> None:
        for path, expected in (
            ("/mnt/c", True),
            ("/mnt/c/Windows/System32", True),
            ("/mnt/c/../c/x", True),
            ("/mnt/c/../../home", False),
            ("/mnt/custom/bin", False),
            ("/home/dev", False),
        ):
            with self.subTest(path=path):
                self.assertIs(wsl_fs._under_mounts(path, MOUNTS), expected)
        self.assertTrue(wsl_fs._under_mounts("/anything", ["/"]))
        self.assertFalse(wsl_fs._under_mounts("/mnt/c", []))

    def test_build_clean_path(self) -> None:
        for value, expected in (
            ("/usr/local/bin:/mnt/c/Windows:/usr/bin:/mnt/d/tools", "/usr/local/bin:/usr/bin"),
            (":/usr/bin::", "/usr/bin"),
            ("/mnt/c/Windows", wsl_fs._DEFAULT_LINUX_PATH),
            ("", wsl_fs._DEFAULT_LINUX_PATH),
        ):
            with self.subTest(value=value), mock.patch.dict(os.environ, {"PATH": value}):
                self.assertEqual(wsl_fs._build_clean_path(MOUNTS), expected)

    def test_read_drvfs_mounts_unescapes_octal(self) -> None:
        table = (
            "/dev/sdc / ext4 rw 0 0\n"
            "C:\\134 /mnt/c 9p rw 0 0\n"
            "D: /mnt/my\\040disk/ drvfs rw 0 0\n"
            "short line\n"
        )
        with mock.patch.object(wsl_fs, "open", lambda *_a, **_k: io.StringIO(table), create=True):
            self.assertEqual(wsl_fs._read_drvfs_mounts(), ["/mnt/c", "/mnt/my disk"])

        def denied(*_a: Any, **_k: Any) -> Any:
            raise PermissionError(errno.EACCES, "denied")

        with mock.patch.object(wsl_fs, "open", denied, create=True):
            self.assertEqual(wsl_fs._read_drvfs_mounts(), [])


class RenameNoReplaceTests(unittest.TestCase):
    def setUp(self) -> None:
        # os.replace would overwrite silently, so no path may ever fall back to it.
        patcher = mock.patch.object(os, "replace")
        self.replace = patcher.start()
        self.addCleanup(patcher.stop)
        self.addCleanup(lambda: self.replace.assert_not_called())
        realpath = identity_realpath()
        realpath.start()
        self.addCleanup(realpath.stop)

    def test_link_unsupported(self) -> None:
        for code in (errno.EOPNOTSUPP, errno.ENOSYS, errno.EXDEV, errno.EINVAL):
            with self.subTest(errno=errno.errorcode[code]):
                self.assertTrue(wsl_fs._link_unsupported(OSError(code, "x"), "/home/f", MOUNTS))
        eperm = OSError(errno.EPERM, "x")
        self.assertTrue(wsl_fs._link_unsupported(eperm, "/mnt/c/file.txt", MOUNTS))
        self.assertFalse(wsl_fs._link_unsupported(eperm, "/home/dev/file.txt", MOUNTS))
        self.assertFalse(wsl_fs._link_unsupported(OSError(errno.EEXIST, "x"), "/mnt/c/f", MOUNTS))

    def test_hardlink_path_unlinks_source(self) -> None:
        renameat2 = mock.Mock()
        with mock.patch.object(os, "link") as link, mock.patch.object(os, "unlink") as unlink:
            wsl_fs._rename_noreplace("/home/a", "/home/b", renameat2, MOUNTS)
        link.assert_called_once_with("/home/a", "/home/b")
        unlink.assert_called_once_with("/home/a")
        renameat2.assert_not_called()

    def test_unsupported_link_without_renameat2(self) -> None:
        for code in (errno.EOPNOTSUPP, errno.EPERM):
            unsupported = mock.patch.object(os, "link", side_effect=OSError(code, "x"))
            with self.subTest(code=code), unsupported, self.assertRaises(NotImplementedError):
                wsl_fs._rename_noreplace("/mnt/c/a", "/mnt/c/b", None, MOUNTS)

    def test_drvfs_eperm_uses_renameat2_noreplace(self) -> None:
        renameat2 = mock.Mock(return_value=0)
        with mock.patch.object(os, "link", side_effect=OSError(errno.EPERM, "x")):
            wsl_fs._rename_noreplace("/mnt/c/a", "/mnt/c/b", renameat2, MOUNTS)
        renameat2.assert_called_once_with(-100, b"/mnt/c/a", -100, b"/mnt/c/b", 1)

    def test_renameat2_errno_mapping(self) -> None:
        def failing(code: int) -> Any:
            def call(*_args: Any) -> int:
                ctypes.set_errno(code)
                return -1

            return call

        with mock.patch.object(os, "link", side_effect=OSError(errno.EPERM, "x")):
            with self.assertRaises(FileExistsError):
                wsl_fs._rename_noreplace("/mnt/c/a", "/mnt/c/b", failing(errno.EEXIST), MOUNTS)
            with self.assertRaises(NotImplementedError):
                wsl_fs._rename_noreplace("/mnt/c/a", "/mnt/c/b", failing(errno.EINVAL), MOUNTS)

    def test_real_errors_propagate(self) -> None:
        for code, dst, expected in (
            (errno.EPERM, "/home/dev/b", PermissionError),
            (errno.EEXIST, "/mnt/c/b", FileExistsError),
        ):
            renameat2 = mock.Mock(return_value=0)
            failing_link = mock.patch.object(os, "link", side_effect=OSError(code, "x"))
            with self.subTest(dst=dst), failing_link, self.assertRaises(expected):
                wsl_fs._rename_noreplace("/src", dst, renameat2, MOUNTS)
            renameat2.assert_not_called()


class StatInfoTests(TempDirTestCase):
    @contextlib.contextmanager
    def posix(self, pwd: Any, grp: Any) -> Any:
        with contextlib.ExitStack() as stack:
            for name, value in (("os", SimpleNamespace(name="posix")), ("pwd", pwd), ("grp", grp)):
                stack.enter_context(mock.patch.object(wsl_fs, name, value))
            yield

    def test_names_resolved_or_none(self) -> None:
        pwd = mock.Mock()
        pwd.getpwuid.side_effect = lambda uid: {1001: SimpleNamespace(pw_name="alice")}[uid]
        grp = mock.Mock()
        grp.getgrgid.side_effect = lambda gid: {1002: SimpleNamespace(gr_name="devs")}[gid]
        with self.posix(pwd, grp):
            self.assertEqual(
                wsl_fs._stat_info(fake_stat_result()),
                {
                    "type": 1,
                    "size": 128,
                    "permissions": 0o640,
                    "mtime": 1700000500.5,
                    "uid": 1001,
                    "gid": 1002,
                    "user": "alice",
                    "group": "devs",
                },
            )
            unmapped = wsl_fs._stat_info(fake_stat_result(st_uid=9999, st_gid=9998))
        self.assertEqual((unmapped["uid"], unmapped["gid"]), (9999, 9998))
        self.assertIsNone(unmapped["user"])
        self.assertIsNone(unmapped["group"])

    def test_include_names_false_skips_lookups(self) -> None:
        pwd, grp = mock.Mock(), mock.Mock()
        with self.posix(pwd, grp):
            info = wsl_fs._stat_info(fake_stat_result(), include_names=False)
        self.assertEqual((info["uid"], info["gid"]), (1001, 1002))
        self.assertNotIn("user", info)
        self.assertNotIn("group", info)
        pwd.getpwuid.assert_not_called()
        grp.getgrgid.assert_not_called()

    def test_missing_pwd_grp_modules(self) -> None:
        with self.posix(None, None):
            info = wsl_fs._stat_info(fake_stat_result())
        self.assertIsNone(info["user"])
        self.assertIsNone(info["group"])

    def test_windows_omits_ownership(self) -> None:
        with mock.patch.object(wsl_fs, "os", SimpleNamespace(name="nt")):
            info = wsl_fs._stat_info(fake_stat_result())
        self.assertEqual(set(info), {"type", "size", "permissions", "mtime"})

    def test_file_types(self) -> None:
        with self.posix(None, None):
            for mode, kind in (
                (stat.S_IFREG, 1),
                (stat.S_IFDIR, 2),
                (stat.S_IFLNK, 3),
                (stat.S_IFIFO, 5),
            ):
                with self.subTest(kind=kind):
                    info = wsl_fs._stat_info(fake_stat_result(st_mode=mode | 0o4755))
                    self.assertEqual((info["type"], info["permissions"]), (kind, 0o4755))

    def test_real_mtime_is_float(self) -> None:
        path = self.tmp / "sample.txt"
        path.write_text("hello", encoding="utf-8")
        info = wsl_fs._stat_info(path.stat())
        self.assertIsInstance(info["mtime"], float)
        self.assertGreater(info["mtime"], 0)


def run_ops(
    *requests: dict[str, Any], mounts: tuple[str, ...] = (), **os_attrs: Any
) -> list[dict[str, Any]]:
    """Drive wsl_fs.main() over BytesIO; os_attrs replace os functions (None removes them)."""
    stdout = io.BytesIO()
    with contextlib.ExitStack() as stack:
        stack.enter_context(
            fake_stdio(io.BytesIO(b"".join(pack_wsl_frame(req) for req in requests)), stdout)
        )
        stack.enter_context(mock.patch.object(wsl_fs, "_read_drvfs_mounts", lambda: list(mounts)))
        stack.enter_context(identity_realpath())
        for name, impl in os_attrs.items():
            stack.enter_context(
                missing_attr(os, name)
                if impl is None
                else mock.patch.object(os, name, impl, create=True)
            )
        wsl_fs.main()
    stdout.seek(0)
    replies: list[dict[str, Any]] = []
    while (frame := wsl_fs._read_frame(stdout)) is not None:
        replies.append(frame[0])
    return replies


def deny_by_path(path: str) -> None:
    if path.startswith(("/mnt/c/", "/home/denied")):
        raise PermissionError(errno.EPERM, "denied")


class InProcessRpcTests(TempDirTestCase):
    def test_chown(self) -> None:
        calls: list[tuple[str, int, int]] = []

        def chown(path: str, uid: int, gid: int) -> None:
            calls.append((path, uid, gid))
            deny_by_path(path)

        replies = run_ops(
            {"op": "chown", "path": "/home/ok", "uid": 1001, "gid": 2002},
            {"op": "chown", "path": "/home/uid_only", "uid": 1001, "gid": None},
            {"op": "chown", "path": "/mnt/c/file", "uid": 1001, "gid": 2002},
            {"op": "chown", "path": "/home/denied", "uid": 0, "gid": 0},
            {"op": "chown", "path": "/home/bool", "uid": True, "gid": 0},
            mounts=("/mnt/c",),
            chown=chown,
        )
        self.assertEqual(
            calls,
            [
                ("/home/ok", 1001, 2002),
                ("/home/uid_only", 1001, -1),
                ("/mnt/c/file", 1001, 2002),
                ("/home/denied", 0, 0),
            ],
        )
        self.assertEqual(replies[:2], [{"ok": True}, {"ok": True}])
        self.assertEqual(
            [reply["error"] for reply in replies[2:]], ["unsupported", "permission", "io"]
        )

    def test_open_fchown_fchmod_close(self) -> None:
        paths: dict[int, str] = {}
        chowns: list[tuple[int, int, int]] = []
        chmods: list[tuple[int, int]] = []
        closed: list[int] = []

        def fake_open(path: str, _flags: int, _mode: int = 0o777) -> int:
            fd = 100 + len(paths)
            paths[fd] = path
            return fd

        def fchown(fd: int, uid: int, gid: int) -> None:
            chowns.append((fd, uid, gid))
            deny_by_path(paths[fd])

        def fchmod(fd: int, mode: int) -> None:
            chmods.append((fd, mode))
            deny_by_path(paths[fd])

        replies = run_ops(
            {"op": "open", "path": "/home/ok", "mode": "xb"},
            {"op": "open", "path": "/mnt/c/file", "mode": "xb"},
            {"op": "open", "path": "/home/denied", "mode": "xb"},
            {"op": "fchown", "fh": 1, "uid": 1001, "gid": 2002},
            {"op": "fchown", "fh": 1, "uid": 1001, "gid": None},
            {"op": "fchmod", "fh": 1, "mode": 0o4755},
            {"op": "fchown", "fh": 2, "uid": 1001, "gid": 2002},
            {"op": "fchmod", "fh": 2, "mode": 0o640},
            {"op": "fchown", "fh": 3, "uid": 0, "gid": 0},
            {"op": "fchmod", "fh": 3, "mode": 0o640},
            {"op": "close_fh", "fh": 1},
            {"op": "close_fh", "fh": 1},
            {"op": "fchmod", "fh": 1, "mode": 0o640},
            mounts=("/mnt/c",),
            open=fake_open,
            close=closed.append,
            fchown=fchown,
            fchmod=fchmod,
        )
        self.assertEqual([reply["fh"] for reply in replies[:3]], [1, 2, 3])
        self.assertEqual(
            chowns, [(100, 1001, 2002), (100, 1001, -1), (101, 1001, 2002), (102, 0, 0)]
        )
        self.assertEqual(chmods, [(100, 0o4755), (101, 0o640), (102, 0o640)])
        self.assertEqual(replies[3:6], [{"ok": True}] * 3)
        self.assertEqual(
            [reply["error"] for reply in replies[6:10]],
            ["unsupported", "unsupported", "permission", "permission"],
        )
        self.assertEqual(replies[10:12], [{"ok": True}] * 2)
        self.assertEqual(replies[12]["error"], "io")
        # The explicit close happens once; handles left open are closed when stdin ends.
        self.assertEqual(closed, [100, 101, 102])

    def test_missing_ownership_functions_are_unsupported(self) -> None:
        self.assertEqual(
            run_ops(
                {"op": "chown", "path": "/home/any", "uid": 1000, "gid": 1000},
                {"op": "fchown", "fh": 1, "uid": 1000, "gid": 1000},
                {"op": "fchmod", "fh": 1, "mode": 0o644},
                chown=None,
                fchown=None,
                fchmod=None,
            ),
            [
                {"error": "unsupported", "message": f"{name} is not supported"}
                for name in ("chown", "fchown", "fchmod")
            ],
        )

    def test_chmod_eperm_depends_on_mount(self) -> None:
        replies = run_ops(
            {"op": "chmod", "path": "/mnt/c/file", "mode": 0o644},
            {"op": "chmod", "path": "/home/denied", "mode": 0o644},
            mounts=("/mnt/c",),
            chmod=lambda path, _mode: deny_by_path(path),
        )
        self.assertEqual([reply["error"] for reply in replies], ["unsupported", "permission"])

    def test_link_error_mapping(self) -> None:
        calls: list[tuple[str, str]] = []
        errors = {
            "/mnt/c/dst": errno.EPERM,
            "/home/denied": errno.EPERM,
            "/home/no-hardlinks": errno.EOPNOTSUPP,
            "/home/existing": errno.EEXIST,
            "/mnt/c/existing": errno.EEXIST,
        }

        def link(src: str, dst: str) -> None:
            calls.append((src, dst))
            if dst in errors:
                raise OSError(errors[dst], "link failed")

        targets = ["/home/ok", *errors]
        replies = run_ops(
            *({"op": "link", "src": "/home/src", "dst": dst} for dst in targets),
            mounts=("/mnt/c",),
            link=link,
        )
        self.assertEqual(calls, [("/home/src", dst) for dst in targets])
        self.assertEqual(replies[0], {"ok": True})
        self.assertEqual(
            [reply["error"] for reply in replies[1:]],
            ["unsupported", "permission", "unsupported", "exists", "exists"],
        )

    def test_stat_readlink_rmdir(self) -> None:
        sample = self.tmp / "sample.txt"
        sample.write_text("hello", encoding="utf-8")
        empty = self.tmp / "empty"
        empty.mkdir()
        stat_reply, link_reply, rmdir_reply = run_ops(
            {"op": "stat", "path": str(sample)},
            {"op": "readlink", "path": "/fake/link"},
            {"op": "rmdir", "path": str(empty)},
            readlink=lambda path: f"target-of:{path}",
        )
        self.assertEqual((stat_reply["ok"], stat_reply["type"], stat_reply["size"]), (True, 1, 5))
        self.assertIsInstance(stat_reply["mtime"], float)
        self.assertEqual(link_reply, {"ok": True, "target": "target-of:/fake/link"})
        self.assertEqual(rmdir_reply, {"ok": True})
        self.assertFalse(empty.exists())

    def test_invalid_requests_keep_the_loop_alive(self) -> None:
        replies = run_ops(
            {"op": "nope"},
            {"op": "stat"},
            {"op": "open", "path": "/x", "mode": "wb"},
            {"op": "scandir", "max_entries": True},
            {"op": "scandir", "max_entries": -1},
            {"op": "isdir", "path": str(self.tmp)},
        )
        self.assertEqual([reply.get("error") for reply in replies], ["io"] * 5 + [None])
        self.assertEqual(replies[0]["message"], "Unknown op: nope")
        self.assertEqual(replies[-1], {"ok": True, "value": True})


class LoopbackTests(TempDirTestCase):
    def setUp(self) -> None:
        super().setUp()
        self.client = WslFsClient()
        self.addCleanup(self.client.close)

    def path(self, name: str) -> str:
        return str(self.tmp / name)

    def assert_remote_error(self, kind: str, op: str, **fields: Any) -> None:
        with self.assertRaises(RemoteError) as caught:
            self.client.call(op, **fields)
        self.assertEqual(caught.exception.kind, kind)

    def scandir(self, **fields: Any) -> tuple[list[bytes], int]:
        reply = self.client.call("scandir", str(self.tmp).encode("utf-8"), **fields)
        names = [base64.b64decode(entry["name_b64"]) for entry in reply["entries"]]
        return names, reply["skipped_entries"]

    def test_hello_and_clean_exit(self) -> None:
        hello = self.client.call("hello", root=str(self.tmp))
        self.assertEqual(hello["root"], os.path.realpath(str(self.tmp)))
        self.assertTrue(hello["root_isdir"])
        self.assertTrue(hello["clean_path"])
        self.assertIsInstance(hello["drvfs_mounts"], list)
        if IS_POSIX:
            self.assertEqual(hello["uid"], os.getuid())
        self.assertFalse(self.client.call("hello", root=self.path("missing"))["root_isdir"])
        self.assertEqual(self.client.close(), (0, b""))

    def test_directories(self) -> None:
        call = self.client.call
        sub = self.path("sub")
        call("mkdir", path=sub)
        self.assertTrue(call("isdir", path=sub)["value"])
        self.assertFalse(call("isfile", path=sub)["value"])
        self.assertEqual(call("stat", path=sub)["type"], 2)
        self.assert_remote_error("exists", "mkdir", path=sub)
        (self.tmp / "sub" / "child").write_bytes(b"")
        self.assert_remote_error("not_empty", "rmdir", path=sub)
        call("remove", path=os.path.join(sub, "child"))
        call("rmdir", path=sub)
        self.assertFalse(call("isdir", path=sub)["value"])
        self.assert_remote_error("not_found", "rmdir", path=sub)

    def test_chunked_io_and_offset_read(self) -> None:
        call = self.client.call
        big = self.path("big.bin")
        payload = bytes(range(256)) * 640  # 160 KiB, more than two 64 KiB chunks.
        chunk = 64 * 1024
        fh = call("open", path=big, mode="xb", permissions=0o600)["fh"]
        for start in range(0, len(payload), chunk):
            part = payload[start : start + chunk]
            self.assertEqual(call("write", part, fh=fh)["written"], len(part))
        call("close_fh", fh=fh)
        self.assert_remote_error("exists", "open", path=big, mode="xb")
        self.assertEqual((self.tmp / "big.bin").read_bytes(), payload)

        self.assertTrue(call("isfile", path=big)["value"])
        for op in ("stat", "lstat"):
            info = call(op, path=big)
            self.assertEqual((info["type"], info["size"]), (1, len(payload)))
            self.assertIsInstance(info["mtime"], float)
            if IS_POSIX:
                self.assertEqual(info["permissions"], 0o600)
                self.assertEqual((info["uid"], info["gid"]), (os.getuid(), os.getgid()))

        fh = call("open", path=big, mode="rb")["fh"]
        received = []
        while data := self.client.call_raw("read", fh=fh, size=chunk)[1]:
            received.append(data)
        self.assertEqual([len(part) for part in received], [chunk, chunk, chunk // 2])
        self.assertEqual(b"".join(received), payload)
        read = self.client.call_raw
        self.assertEqual(read("read", fh=fh, size=16, offset=32)[1], payload[32:48])
        self.assertEqual(read("read", fh=fh, size=16)[1], payload[48:64])
        self.assertEqual(read("read", fh=fh, size=99, offset=len(payload) - 32)[1], payload[-32:])
        self.assertEqual(read("read", fh=fh, offset=0)[1], payload)
        call("close_fh", fh=fh)
        self.assert_remote_error("io", "read", fh=fh, size=1)

    def test_missing_paths(self) -> None:
        missing = self.path("does_not_exist")
        for op in ("realpath", "stat", "lstat", "remove"):
            with self.subTest(op=op):
                self.assert_remote_error("not_found", op, path=missing)
        self.assert_remote_error("not_found", "open", path=missing, mode="rb")
        self.assertEqual(
            self.client.call("realpath", path=str(self.tmp))["path"],
            os.path.realpath(str(self.tmp)),
        )

    def test_bounded_scandir(self) -> None:
        expected = {f"f{i}-中文.txt".encode() for i in range(6)}
        for name in expected:
            (self.tmp / name.decode()).write_bytes(b"x")
        names, skipped = self.scandir()
        self.assertEqual((set(names), len(names), skipped), (expected, 6, 0))
        # One entry beyond the bound is returned so callers can detect truncation.
        names, skipped = self.scandir(max_entries=3)
        self.assertEqual((len(names), skipped), (4, 0))
        self.assertLessEqual(set(names), expected)
        self.assertEqual(len(self.scandir(max_entries=6)[0]), 6)

    def test_hardlink_commit(self) -> None:
        src, dst = self.path("src.tmp"), self.path("dst.bin")
        (self.tmp / "src.tmp").write_bytes(b"content")
        self.client.call("link", src=src, dst=dst)
        self.assertTrue(os.path.samefile(src, dst))
        self.client.call("remove", path=src)
        self.assertEqual((self.tmp / "dst.bin").read_bytes(), b"content")

        (self.tmp / "src.tmp").write_bytes(b"other")
        self.assert_remote_error("exists", "link", src=src, dst=dst)
        self.assertEqual((self.tmp / "dst.bin").read_bytes(), b"content")
        self.assert_remote_error("not_found", "link", src=self.path("nope"), dst=self.path("x"))

    def test_rename_and_remove(self) -> None:
        call = self.client.call
        src, dst, moved = (self.path(name) for name in ("src.bin", "dst.bin", "moved.bin"))
        (self.tmp / "src.bin").write_bytes(b"source")
        (self.tmp / "dst.bin").write_bytes(b"destination")
        self.assert_remote_error("exists", "rename", src=src, dst=dst)
        self.assertEqual((self.tmp / "src.bin").read_bytes(), b"source")
        self.assertEqual((self.tmp / "dst.bin").read_bytes(), b"destination")

        call("rename", src=src, dst=moved)
        self.assertFalse(os.path.exists(src))
        self.assertEqual((self.tmp / "moved.bin").read_bytes(), b"source")

        call("posix_rename", src=moved, dst=dst)
        self.assertFalse(os.path.exists(moved))
        self.assertEqual((self.tmp / "dst.bin").read_bytes(), b"source")

        call("chmod", path=dst, mode=0o644)
        if IS_POSIX:
            self.assertEqual(call("stat", path=dst)["permissions"], 0o644)
        call("remove", path=dst)
        self.assert_remote_error("not_found", "stat", path=dst)

    @unittest.skipUnless(IS_POSIX, "symlinks need extra privileges on Windows")
    def test_symlinks(self) -> None:
        call = self.client.call
        (self.tmp / "real").write_bytes(b"data")
        link = self.path("link")
        os.symlink("real", link)
        self.assertEqual(call("readlink", path=link)["target"], "real")
        self.assertEqual(call("lstat", path=link)["type"], 3)
        self.assertEqual(call("stat", path=link)["type"], 1)
        self.assertEqual(call("realpath", path=link)["path"], self.path("real"))

    @unittest.skipUnless(IS_LINUX, "needs byte-transparent file names")
    def test_non_utf8_names(self) -> None:
        raw_names = {b"ok", b"bad\xff"}
        for name in raw_names:
            with open(os.path.join(os.fsencode(str(self.tmp)), name), "wb"):
                pass
        names, skipped = self.scandir()
        self.assertEqual((set(names), skipped), (raw_names, 0))
        self.assertEqual(self.scandir(max_entries=10), ([b"ok"], 1))

    @unittest.skipUnless(IS_POSIX, "fchmod/fchown are POSIX only")
    def test_handle_mode_and_owner(self) -> None:
        call = self.client.call
        fh = call("open", path=self.path("f"), mode="xb")["fh"]
        call("fchown", fh=fh, uid=os.getuid(), gid=None)
        call("fchmod", fh=fh, mode=0o751)
        call("close_fh", fh=fh)
        self.assertEqual(call("stat", path=self.path("f"))["permissions"], 0o751)


if __name__ == "__main__":
    unittest.main()
