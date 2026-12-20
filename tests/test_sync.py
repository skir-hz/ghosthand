# pyright: standard
import asyncio
import json
import os
import shlex
import stat
import sys
from contextlib import asynccontextmanager, suppress
from dataclasses import replace
from hashlib import sha256
from pathlib import Path, PurePosixPath
from types import SimpleNamespace
from unittest.mock import AsyncMock, Mock

import asyncssh
import pytest
from asyncssh.constants import (
    FILEXFER_TYPE_DIRECTORY,
    FILEXFER_TYPE_REGULAR,
    FILEXFER_TYPE_SYMLINK,
)
from test_transfer import _PosixMountedFileClient

from ghosthand import events, wsl_fs
from ghosthand.errors import GhosthandError
from ghosthand.project import SSHProject
from ghosthand.remote_sync import _matches_exclude
from ghosthand.settings import Settings
from ghosthand.wsl_backend import WSLFileClient


class _SyncMountedClient(_PosixMountedFileClient):
    """Extends _PosixMountedFileClient with readlink and rmdir for full WSL sync roundtrips."""

    async def readlink(self, path: str) -> str:
        return await self._client.readlink(self._to_local(path))

    async def rmdir(self, path: str) -> None:
        await self._client.rmdir(self._to_local(path))


def test_exclude_glob_matching():
    patterns = ["*.map", "node_modules", "dist/*.tmp", "**/*.pyc", "logs/"]
    assert _matches_exclude("app.js.map", False, patterns) is True
    assert _matches_exclude("assets/app.js.map", False, patterns) is True
    assert _matches_exclude("assets/app.js", False, patterns) is False
    assert _matches_exclude("node_modules", True, patterns) is True
    assert _matches_exclude("node_modules/pkg/index.js", False, patterns) is True
    assert _matches_exclude("sub/node_modules/a.js", False, patterns) is True
    assert _matches_exclude("dist/a.tmp", False, patterns) is True
    assert _matches_exclude("dist/sub/a.tmp", False, patterns) is False
    assert _matches_exclude("mod.pyc", False, patterns) is True
    assert _matches_exclude("a/b/mod.pyc", False, patterns) is True
    assert _matches_exclude("logs", True, patterns) is True
    assert _matches_exclude("logs/app.log", False, patterns) is True
    assert _matches_exclude("logs", False, patterns) is False
    assert _matches_exclude("node_modules/a/b.js", False, ["node_modules/**"]) is True


async def test_sync_validation_guards_before_connect(remote, tmp_path):
    project, connect, _, _ = remote
    src = tmp_path / "src"
    src.mkdir()
    a_file = tmp_path / "not_a_dir.txt"
    a_file.write_text("hi", encoding="utf-8")

    # Invalid local_dir
    for bad_local in ("", "relative/dir", str(tmp_path / "missing"), str(a_file)):
        with pytest.raises(GhosthandError) as err:
            await project.sync_directory(bad_local, "dist")
        assert err.value.error_code in ("INVALID_ARGUMENT", "PATH_NOT_FOUND")

    # Invalid chown formats
    for bad_chown in ("", "-root", "root:grp:extra", "bad user", "user;rm -rf /", ":"):
        with pytest.raises(GhosthandError) as err:
            await project.sync_directory(str(src), "dist", chown=bad_chown)
        assert err.value.error_code == "INVALID_ARGUMENT"

    # Invalid mode
    for bad_mode in (-1, 0o10000, True):
        with pytest.raises(GhosthandError) as err:
            await project.sync_directory(str(src), "dist", mode=bad_mode)  # type: ignore[arg-type]
        assert err.value.error_code == "INVALID_ARGUMENT"

    # Invalid concurrency
    for bad_conc in (0, -1, 17, True, False, "4"):
        with pytest.raises(GhosthandError) as err:
            await project.sync_directory(str(src), "dist", concurrency=bad_conc)  # type: ignore[arg-type]
        assert err.value.error_code == "INVALID_ARGUMENT"

    # Readonly root is rejected pre-flight for sync
    project.settings = replace(
        project.settings, readonly_roots=(PurePosixPath("/var/log"),)
    )
    with pytest.raises(GhosthandError) as ro_err:
        await project.sync_directory(str(src), "/var/log/dist")
    assert ro_err.value.error_code == "PATH_OUTSIDE_ROOT"

    # restrict_to_root=True blocks absolute paths pre-flight
    project.settings = replace(project.settings, restrict_to_root=True)
    with pytest.raises(GhosthandError) as strict_err:
        await project.sync_directory(str(src), "/srv/other")
    assert strict_err.value.error_code == "PATH_OUTSIDE_ROOT"

    connect.assert_not_awaited()


async def test_sync_incremental_delete_dry_run_exclude_and_wsl_roundtrip(
    tmp_path, monkeypatch
):
    remote_root = tmp_path / "remote_root"
    local_dir = tmp_path / "local_dist"
    remote_root.mkdir()
    local_dir.mkdir()

    # Populate local_dist
    (local_dir / "index.html").write_bytes(b"<h1>v1</h1>")
    (local_dir / "assets").mkdir()
    (local_dir / "assets" / "app.js").write_bytes(b"console.log(1)\n")
    (local_dir / "assets" / "app.js.map").write_bytes(b"sourcemap")
    (local_dir / "node_modules").mkdir()
    (local_dir / "node_modules" / "dep.js").write_bytes(b"dep")

    # Pre-seed remote with an excluded persistent file that --delete must preserve, plus an obsolete dir/file.
    remote_dist = remote_root / "dist"
    remote_dist.mkdir()
    (remote_dist / "index.html").write_bytes(b"<h1>v1</h1>")
    (remote_dist / "assets").mkdir()
    (remote_dist / "assets" / "app.js").write_bytes(b"old js")
    (remote_dist / "keep.map").write_bytes(b"remote-excluded-keep")
    (remote_dist / "obsolete" / "nested").mkdir(parents=True)
    (remote_dist / "obsolete" / "nested" / "old.txt").write_bytes(b"bye")

    script = Path(wsl_fs.__file__).resolve()
    proc = await asyncio.create_subprocess_exec(
        sys.executable,
        "-I",
        str(script),
        stdin=asyncio.subprocess.PIPE,
        stdout=asyncio.subprocess.PIPE,
        stderr=asyncio.subprocess.PIPE,
    )
    raw_client = WSLFileClient(proc)
    await raw_client.hello(str(remote_root))
    mounted = _SyncMountedClient(raw_client, remote_root)
    conn = SimpleNamespace(
        is_closed=mounted.is_closed,
        close=mounted.exit,
        wait_closed=mounted.wait_closed,
        resolved_distro="Ubuntu-22.04",
        resolved_user="alice",
        resolved_uid=1000,
        clean_path="/usr/bin:/bin",
        drvfs_mounts=("/mnt/c",),
    )
    monkeypatch.setattr(
        "ghosthand.project.os", SimpleNamespace(name="nt", environ=os.environ)
    )
    monkeypatch.setattr(
        "ghosthand.project.open_wsl_session",
        AsyncMock(return_value=(conn, mounted, PurePosixPath("/root"))),
    )
    project = SSHProject(Settings("", "", PurePosixPath("/root"), "", wsl_distro="*"))
    try:
        # 1. Dry-run plans changes accurately without mutating remote files.
        plan = await project.sync_directory(
            str(local_dir),
            "dist",
            delete=True,
            dry_run=True,
            excludes=["*.map", "node_modules"],
        )
        assert plan["dry_run"] is True
        assert plan["created"] == []
        assert plan["updated"] == ["assets/app.js"]
        assert plan["deleted"] == ["obsolete/nested/old.txt"]
        assert plan["unchanged_count"] == 1
        assert plan["bytes_transferred"] == 0
        assert plan["files_transferred"] == 0
        assert (remote_dist / "assets" / "app.js").read_text(encoding="utf-8") == "old js"
        assert (remote_dist / "obsolete" / "nested" / "old.txt").exists()

        # 2. Real sync applies updates, deletes extra files + prunes empty dirs, preserves excluded remote files.
        monkeypatch.setattr("ghosthand.remote_sync._PROGRESS_FILE_INTERVAL", 0.0)
        progress_events: list[dict[str, object]] = []
        with events.event_sink(progress_events.append):
            res = await project.sync_directory(
                str(local_dir),
                "dist",
                delete=True,
                excludes=["*.map", "node_modules"],
            )
        assert res["dry_run"] is False
        assert res["created"] == []
        assert res["updated"] == ["assets/app.js"]
        assert res["deleted"] == ["obsolete/nested/old.txt"]
        assert res["unchanged_count"] == 1
        assert res["files_transferred"] == 1
        assert res["bytes_transferred"] == len(b"console.log(1)\n")
        assert (remote_dist / "assets" / "app.js").read_text(encoding="utf-8") == "console.log(1)\n"
        assert not (remote_dist / "assets" / "app.js.map").exists()
        assert not (remote_dist / "node_modules").exists()
        assert (remote_dist / "keep.map").read_text(encoding="utf-8") == "remote-excluded-keep"
        assert not (remote_dist / "obsolete").exists()
        assert any(
            ev.get("event") == "transfer_progress"
            and ev.get("op") == "sync"
            and ev.get("files_done") == 1
            and ev.get("files_total") == 1
            for ev in progress_events
        )

        # 3. Second sync is a zero-transfer no-op.
        noop = await project.sync_directory(
            str(local_dir),
            "dist",
            delete=True,
            excludes=["*.map", "node_modules"],
        )
        assert noop["created"] == []
        assert noop["updated"] == []
        assert noop["deleted"] == []
        assert noop["unchanged_count"] == 2
        assert noop["bytes_transferred"] == 0
        assert noop["files_transferred"] == 0

        # 4. Syncing into a brand-new remote directory creates the target directory tree.
        fresh = await project.sync_directory(
            str(local_dir), "new_release/v2", excludes=["*.map", "node_modules"]
        )
        assert fresh["created"] == ["assets/app.js", "index.html"]
        assert (remote_root / "new_release" / "v2" / "index.html").read_text(
            encoding="utf-8"
        ) == "<h1>v1</h1>"
    finally:
        await project.close()


async def test_sync_fast_manifest_conflicts_chown_and_permissions(
    remote, mock_files, remote_root, tmp_path
):
    project, _, connection, sftp = remote
    local_dir = tmp_path / "app"
    local_dir.mkdir()
    (local_dir / "same.txt").write_bytes(b"same")
    (local_dir / "new.txt").write_bytes(b"brand-new")
    (local_dir / "sub").mkdir()
    (local_dir / "sub" / "file.txt").write_bytes(b"nested")

    # 1. Conflict: remote symlink where local has regular file -> INVALID_ARGUMENT without writing.
    manifest_symlink_conflict = {
        "files": {
            "new.txt": {"type": "symlink", "size": 5, "sha256": None},
        },
        "dirs": [],
    }
    sftp.lstat.return_value = asyncssh.SFTPAttrs(type=FILEXFER_TYPE_DIRECTORY)
    connection.run = AsyncMock(
        return_value=SimpleNamespace(
            exit_status=0, stdout=json.dumps(manifest_symlink_conflict), stderr=""
        )
    )
    with pytest.raises(GhosthandError, match="symlink") as err:
        await project.sync_directory(str(local_dir), "target")
    assert err.value.error_code == "INVALID_ARGUMENT"
    sftp.open.assert_not_called()

    # 2. Conflict: remote file where local needs a directory -> INVALID_ARGUMENT.
    manifest_dir_conflict = {
        "files": {
            "sub": {"type": "file", "size": 10, "sha256": sha256(b"0123456789").hexdigest()},
        },
        "dirs": [],
    }
    connection.run.return_value = SimpleNamespace(
        exit_status=0, stdout=json.dumps(manifest_dir_conflict), stderr=""
    )
    with pytest.raises(GhosthandError, match="conflicts with local directory") as err:
        await project.sync_directory(str(local_dir), "target")
    assert err.value.error_code == "INVALID_ARGUMENT"

    # 3. Conflict: remote directory where local has a file -> INVALID_ARGUMENT.
    manifest_file_conflict = {
        "files": {},
        "dirs": ["new.txt"],
    }
    connection.run.return_value = SimpleNamespace(
        exit_status=0, stdout=json.dumps(manifest_file_conflict), stderr=""
    )
    with pytest.raises(GhosthandError, match="conflicts with local file") as err:
        await project.sync_directory(str(local_dir), "target")
    assert err.value.error_code == "INVALID_ARGUMENT"

    # 4. Target itself is a symlink -> INVALID_ARGUMENT.
    sftp.lstat.return_value = asyncssh.SFTPAttrs(type=FILEXFER_TYPE_SYMLINK)
    with pytest.raises(GhosthandError, match="symlink") as err:
        await project.sync_directory(str(local_dir), "target")
    assert err.value.error_code == "INVALID_ARGUMENT"

    # 5. Fast manifest + chown + default 0o644 permissions on newly created files.
    manifest_ok = {
        "files": {
            "same.txt": {
                "type": "file",
                "size": 4,
                "sha256": sha256(b"same").hexdigest(),
            }
        },
        "dirs": [],
    }
    run_calls: list[tuple[str, str | None]] = []

    async def fake_run(cmd: str, *, input: str | None = None, encoding: str = "utf-8"):
        _ = encoding
        run_calls.append((cmd, input))
        if len(run_calls) == 1:
            return SimpleNamespace(exit_status=0, stdout=json.dumps(manifest_ok), stderr="")
        return SimpleNamespace(exit_status=0, stdout="", stderr="")

    connection.run = AsyncMock(side_effect=fake_run)
    created_dirs: set[str] = {remote_root, f"{remote_root}/target"}

    async def fake_lstat(path: str) -> asyncssh.SFTPAttrs:
        if path in created_dirs:
            return asyncssh.SFTPAttrs(type=FILEXFER_TYPE_DIRECTORY)
        raise asyncssh.SFTPNoSuchFile(path)

    async def fake_mkdir(path: str) -> None:
        created_dirs.add(path)

    mock_files(sftp)
    sftp.lstat.side_effect = fake_lstat
    sftp.mkdir.side_effect = fake_mkdir

    res = await project.sync_directory(
        str(local_dir), "target", chown="www-data:www-data"
    )
    assert res["created"] == ["new.txt", "sub/file.txt"]
    assert res["unchanged_count"] == 1
    assert sftp.chmod.await_count == 2
    assert all(call.args[1] == 0o644 for call in sftp.chmod.await_args_list)
    # Second connection.run call is chown receiving NUL-delimited touched paths on stdin.
    assert len(run_calls) == 2
    chown_cmd, chown_stdin = run_calls[1]
    assert "www-data:www-data" in chown_cmd
    assert chown_stdin is not None
    touched = [p for p in chown_stdin.split("\0") if p]
    assert touched == [
        f"{remote_root}/target",
        f"{remote_root}/target/sub",
        f"{remote_root}/target/new.txt",
        f"{remote_root}/target/sub/file.txt",
    ]

    # 6. chown permission denied maps to PERMISSION_DENIED.
    run_calls.clear()

    async def failing_chown(cmd: str, *, input: str | None = None, encoding: str = "utf-8"):
        _ = encoding, cmd, input
        if not run_calls:
            run_calls.append(("manifest", None))
            return SimpleNamespace(exit_status=0, stdout=json.dumps(manifest_ok), stderr="")
        return SimpleNamespace(
            exit_status=1, stdout="", stderr="chown: changing ownership: Operation not permitted"
        )

    connection.run = AsyncMock(side_effect=failing_chown)
    with pytest.raises(GhosthandError) as perm_err:
        await project.sync_directory(str(local_dir), "target", chown="root:root")
    assert perm_err.value.error_code == "PERMISSION_DENIED"


async def test_sync_skips_local_symlinks_and_counts_them(
    remote, mock_files, remote_root, tmp_path, monkeypatch
):
    project, _, _, sftp = remote
    local_dir = tmp_path / "with_link"
    local_dir.mkdir()
    real_file = local_dir / "real.txt"
    real_file.write_text("ok", encoding="utf-8")

    # Create a real symlink when OS allows, otherwise simulate DirEntry.is_symlink().
    link_file = local_dir / "sym.txt"
    try:
        link_file.symlink_to(real_file)
    except OSError:
        link_file.write_text("placeholder", encoding="utf-8")
        real_scandir = os.scandir

        class _FakeEntry:
            def __init__(self, inner):
                self._inner = inner
                self.name = inner.name
                self.path = inner.path

            def is_symlink(self) -> bool:
                return self.name == "sym.txt" or self._inner.is_symlink()

            def stat(self, *, follow_symlinks: bool = True):
                return self._inner.stat(follow_symlinks=follow_symlinks)

        class _FakeScandir:
            def __init__(self, path):
                self._it = real_scandir(path)

            def __enter__(self):
                return [_FakeEntry(e) for e in self._it]

            def __exit__(self, *args):
                self._it.close()

        monkeypatch.setattr(os, "scandir", _FakeScandir)

    sftp.lstat.side_effect = lambda p: (
        asyncssh.SFTPAttrs(type=FILEXFER_TYPE_DIRECTORY)
        if p == remote_root
        else (_ for _ in ()).throw(asyncssh.SFTPNoSuchFile(p))
    )
    mock_files(sftp)
    res = await project.sync_directory(str(local_dir), "out", dry_run=True)
    assert res["created"] == ["real.txt"]
    assert res["skipped_symlinks"] == 1


async def test_sync_rejects_terminal_symlink_inside_writable_root_and_unsafe_manifest_paths(
    remote, tmp_path
):
    from ghosthand.remote_sync import _is_safe_rel_path

    assert _is_safe_rel_path("a/b.txt") is True
    assert _is_safe_rel_path("../escape.txt") is False
    assert _is_safe_rel_path("/abs/path") is False
    assert _is_safe_rel_path("a\\b") is False
    assert _is_safe_rel_path(".") is False
    assert _is_safe_rel_path("a//b") is False

    project, _, _, sftp = remote
    local_dir = tmp_path / "src"
    local_dir.mkdir()
    (local_dir / "a.txt").write_text("hi", encoding="utf-8")

    project.settings = replace(
        project.settings, writable_roots=(PurePosixPath("/srv/web"),)
    )
    sftp.realpath.side_effect = lambda p: (
        "/srv/web" if p in ("/srv/web", "/srv/web/alias") else p
    )
    sftp.lstat.side_effect = lambda p: (
        asyncssh.SFTPAttrs(type=FILEXFER_TYPE_SYMLINK)
        if p == "/srv/web/alias"
        else asyncssh.SFTPAttrs(type=FILEXFER_TYPE_DIRECTORY)
    )
    sftp.stat.side_effect = lambda _p: asyncssh.SFTPAttrs(type=FILEXFER_TYPE_DIRECTORY)

    with pytest.raises(GhosthandError) as exc_info:
        await project.sync_directory(str(local_dir), "/srv/web/alias", delete=True)
    assert exc_info.value.error_code == "INVALID_ARGUMENT"
    assert "symlink" in str(exc_info.value).lower()


def test_cancel_group_script_is_single_line_csh_safe():
    from ghosthand.remote_exec import _CANCEL_GROUP

    assert "\n" not in _CANCEL_GROUP
    assert "!" not in _CANCEL_GROUP


class _SubprocessWrapper:
    """Adapt asyncio.subprocess.Process to AsyncSSH's binary process contract for streaming bundle tests."""

    def __init__(self, proc: asyncio.subprocess.Process) -> None:
        self._proc = proc
        self.stdout = proc.stdout
        self.stderr = proc.stderr
        assert proc.stdin is not None
        inner_stdin = proc.stdin

        def _write_eof() -> None:
            if inner_stdin.can_write_eof():
                inner_stdin.write_eof()
            else:
                inner_stdin.close()

        self.stdin = SimpleNamespace(
            write=inner_stdin.write,
            drain=inner_stdin.drain,
            write_eof=_write_eof,
        )

    @property
    def returncode(self) -> int | None:
        return self._proc.returncode

    def close(self) -> None:
        if self._proc.stdin is not None and not self._proc.stdin.is_closing():
            with suppress(Exception):
                self._proc.stdin.close()
        if self._proc.returncode is None:
            with suppress(ProcessLookupError):
                self._proc.terminate()

    async def wait_closed(self) -> None:
        await self._proc.wait()


def _make_local_bundle_launcher(
    remote_root: str,
    local_root: Path,
    *,
    env: dict[str, str] | None = None,
    prelude: str = "",
):
    """Build a fake connection.create_process that executes the real compressed linux_sync.py locally."""

    async def _create_process(cmd: str, **kwargs):
        assert kwargs.get("request_pty") is False
        assert kwargs.get("encoding") is None
        tokens = shlex.split(cmd)
        # Layout: [PATH=...,] /bin/sh -c <script> _ <b64> <target_dir> <chown> <mode>
        dash_c = tokens.index("-c")
        b64 = tokens[dash_c + 3]
        raw_target = tokens[dash_c + 4]
        chown_arg = tokens[dash_c + 5]
        mode_arg = tokens[dash_c + 6]
        assert raw_target == remote_root or raw_target.startswith(remote_root + "/")
        rel_target = raw_target[len(remote_root) :].lstrip("/")
        mapped_target = str(local_root / rel_target if rel_target else local_root)
        runner = (
            f"{prelude}\nimport base64, sys, zlib\nexec(zlib.decompress(base64.b64decode(sys.argv[1])))"
            if prelude
            else "import base64, sys, zlib; exec(zlib.decompress(base64.b64decode(sys.argv[1])))"
        )
        proc = await asyncio.create_subprocess_exec(
            sys.executable,
            "-c",
            runner,
            b64,
            mapped_target,
            chown_arg,
            mode_arg,
            stdin=asyncio.subprocess.PIPE,
            stdout=asyncio.subprocess.PIPE,
            stderr=asyncio.subprocess.PIPE,
            env=env,
        )
        return _SubprocessWrapper(proc)

    return _create_process


async def test_sync_sftp_strict_three_phases_bounded_concurrency_and_lstat_pruning(
    remote, remote_root, tmp_path
):
    project, _, connection, sftp = remote
    # Force SFTP fallback path by declining streaming bundle handshake.
    connection.create_process = AsyncMock(side_effect=NotImplementedError("no exec"))

    local_dir = tmp_path / "site"
    local_dir.mkdir()
    # Intentionally choose names where lexicographically updated ('a_index.html') < created ('z_new_*.js')
    # and deleted ('0_old.js') < both, so any lexicographical upload/delete would violate 3-phase ordering.
    (local_dir / "a_index.html").write_bytes(b"<html>v2</html>")
    (local_dir / "b_main.html").write_bytes(b"<main>v2</main>")
    (local_dir / "existing_dir").mkdir()
    (local_dir / "existing_dir" / "z_new_1.js").write_bytes(b"new1")
    (local_dir / "new_a").mkdir()
    (local_dir / "new_a" / "z_new_2.js").write_bytes(b"new2")
    (local_dir / "new_a" / "deep").mkdir()
    (local_dir / "new_a" / "deep" / "z_new_3.js").write_bytes(b"new3")
    (local_dir / "new_b").mkdir()
    (local_dir / "new_b" / "z_new_4.js").write_bytes(b"new4")

    manifest = {
        "files": {
            "0_old.js": {"type": "file", "size": 3, "sha256": sha256(b"old").hexdigest()},
            "a_index.html": {"type": "file", "size": 15, "sha256": sha256(b"<html>v1</html>").hexdigest()},
            "b_main.html": {"type": "file", "size": 15, "sha256": sha256(b"<main>v1</main>").hexdigest()},
            "obsolete/gone.js": {"type": "file", "size": 4, "sha256": sha256(b"gone").hexdigest()},
        },
        "dirs": ["existing_dir", "obsolete"],
    }
    connection.run = AsyncMock(
        return_value=SimpleNamespace(exit_status=0, stdout=json.dumps(manifest), stderr="")
    )

    target = f"{remote_root}/web"
    known_dirs = {remote_root, target, f"{target}/existing_dir", f"{target}/obsolete"}
    known_files = {
        f"{target}/a_index.html",
        f"{target}/b_main.html",
        f"{target}/0_old.js",
        f"{target}/obsolete/gone.js",
    }
    lstat_calls: list[str] = []
    mkdir_calls: list[str] = []
    timeline: list[tuple[str, str]] = []
    in_flight = 0
    max_in_flight = 0

    async def fake_lstat(path: str) -> asyncssh.SFTPAttrs:
        lstat_calls.append(path)
        if path in known_dirs:
            return asyncssh.SFTPAttrs(type=FILEXFER_TYPE_DIRECTORY)
        if path in known_files:
            return asyncssh.SFTPAttrs(type=FILEXFER_TYPE_REGULAR, permissions=0o644)
        raise asyncssh.SFTPNoSuchFile(path)

    async def fake_mkdir(path: str) -> None:
        mkdir_calls.append(path)
        known_dirs.add(path)

    @asynccontextmanager
    async def fake_open(path: str, mode: str, **_kwargs):
        nonlocal in_flight, max_in_flight
        assert mode == "xb"
        in_flight += 1
        max_in_flight = max(max_in_flight, in_flight)
        try:
            async def _write(data: bytes) -> int:
                await asyncio.sleep(0.02)
                return len(data)

            yield SimpleNamespace(write=_write)
        finally:
            in_flight -= 1

    async def fake_rename(src: str, dst: str) -> None:
        _ = src
        rel = dst[len(target) + 1 :]
        timeline.append(("created", rel))
        known_files.add(dst)

    async def fake_posix_rename(src: str, dst: str) -> None:
        _ = src
        rel = dst[len(target) + 1 :]
        timeline.append(("updated", rel))
        known_files.add(dst)

    async def fake_remove(path: str) -> None:
        rel = path[len(target) + 1 :]
        timeline.append(("deleted", rel))
        known_files.discard(path)

    async def fake_rmdir(path: str) -> None:
        rel = path[len(target) + 1 :]
        timeline.append(("rmdir", rel))
        known_dirs.discard(path)

    sftp.lstat.side_effect = fake_lstat
    sftp.mkdir.side_effect = fake_mkdir
    sftp.open.side_effect = fake_open
    sftp.rename.side_effect = fake_rename
    sftp.posix_rename.side_effect = fake_posix_rename
    sftp.remove.side_effect = fake_remove
    sftp.rmdir = AsyncMock(side_effect=fake_rmdir)

    res = await project.sync_directory(
        str(local_dir), "web", delete=True, concurrency=3
    )

    assert res["created"] == [
        "existing_dir/z_new_1.js",
        "new_a/deep/z_new_3.js",
        "new_a/z_new_2.js",
        "new_b/z_new_4.js",
    ]
    assert res["updated"] == ["a_index.html", "b_main.html"]
    assert res["deleted"] == ["0_old.js", "obsolete/gone.js"]

    # Strict phase ordering: all created -> all updated -> all deleted -> rmdir.
    phases = [kind for kind, _ in timeline]
    last_created = max(i for i, k in enumerate(phases) if k == "created")
    first_updated = min(i for i, k in enumerate(phases) if k == "updated")
    last_updated = max(i for i, k in enumerate(phases) if k == "updated")
    first_deleted = min(i for i, k in enumerate(phases) if k == "deleted")
    last_deleted = max(i for i, k in enumerate(phases) if k == "deleted")
    first_rmdir = min(i for i, k in enumerate(phases) if k == "rmdir")
    assert last_created < first_updated
    assert last_updated < first_deleted
    assert last_deleted < first_rmdir

    # Bounded concurrency actually ran concurrently (up to 3).
    assert 2 <= max_in_flight <= 3

    # Existing remote dir was verified (not mkdir'd) to block post-manifest symlink substitution,
    # while Phase 1 created files still skipped pre-upload lstat.
    assert f"{target}/existing_dir" in lstat_calls
    assert f"{target}/existing_dir" not in mkdir_calls
    for created_rel in res["created"]:
        assert f"{target}/{created_rel}" not in lstat_calls
    # Phase 2 updated files still lstat'd to verify regular file and preserve metadata.
    for updated_rel in res["updated"]:
        assert f"{target}/{updated_rel}" in lstat_calls
    # Depth-0 dirs ('new_a', 'new_b') created before depth-1 ('new_a/deep').
    assert mkdir_calls.index(f"{target}/new_a") < mkdir_calls.index(f"{target}/new_a/deep")


async def test_sync_sftp_concurrent_failure_cancels_siblings_and_cleans_tmp(
    remote, remote_root, tmp_path
):
    project, _, connection, sftp = remote
    connection.create_process = AsyncMock(side_effect=NotImplementedError)

    local_dir = tmp_path / "src"
    local_dir.mkdir()
    for i in range(4):
        (local_dir / f"f{i}.txt").write_bytes(f"data-{i}".encode())

    connection.run = AsyncMock(
        return_value=SimpleNamespace(
            exit_status=0, stdout=json.dumps({"files": {}, "dirs": []}), stderr=""
        )
    )
    target = f"{remote_root}/out"
    sftp.lstat.side_effect = lambda p: (
        asyncssh.SFTPAttrs(type=FILEXFER_TYPE_DIRECTORY)
        if p in (remote_root, target)
        else (_ for _ in ()).throw(asyncssh.SFTPNoSuchFile(p))
    )

    opened_tmps: list[str] = []
    removed_tmps: list[str] = []
    started_count = 0
    all_started = asyncio.Event()

    @asynccontextmanager
    async def fake_open(path: str, mode: str, **_kwargs):
        nonlocal started_count
        assert mode == "xb"
        opened_tmps.append(path)
        idx = len(opened_tmps)
        started_count += 1
        if started_count >= 3:
            all_started.set()

        async def _write(data: bytes) -> int:
            await all_started.wait()
            if idx == 1:
                raise GhosthandError("IO_ERROR", "simulated write failure")
            await asyncio.sleep(5)
            return len(data)

        yield SimpleNamespace(write=_write)

    sftp.open.side_effect = fake_open
    sftp.remove.side_effect = lambda p: removed_tmps.append(p)

    with pytest.raises(GhosthandError, match="simulated write failure"):
        await project.sync_directory(str(local_dir), "out", concurrency=4)

    assert len(opened_tmps) >= 3
    assert set(opened_tmps) == set(removed_tmps)


async def test_sync_streaming_bundle_end_to_end_three_phases_and_progress(
    remote, remote_root, tmp_path, monkeypatch
):
    project, _, connection, sftp = remote
    local_dir = tmp_path / "local_site"
    remote_backing = tmp_path / "remote_fs"
    local_dir.mkdir()
    remote_target = remote_backing / "site"
    remote_target.mkdir(parents=True)

    # Seed remote: one file to update ('a_index.html'), one unchanged, one obsolete file & dir to delete.
    (remote_target / "a_index.html").write_bytes(b"old-index")
    (remote_target / "same.txt").write_bytes(b"same-content")
    (remote_target / "obsolete_dir").mkdir()
    (remote_target / "obsolete_dir" / "old.js").write_bytes(b"obsolete")

    # Seed local: updated 'a_index.html', unchanged 'same.txt', new empty file, new multi-chunk (>256 KiB) file,
    # and new nested asset file.
    big_payload = (b"0123456789abcdef" * 20000)  # 320 KiB (> 256 KiB chunk size)
    (local_dir / "a_index.html").write_bytes(b"new-index-v2")
    (local_dir / "same.txt").write_bytes(b"same-content")
    (local_dir / "empty.txt").write_bytes(b"")
    (local_dir / "static").mkdir()
    (local_dir / "static" / "bundle.bin").write_bytes(big_payload)
    (local_dir / "static" / "sub").mkdir()
    (local_dir / "static" / "sub" / "z_app.js").write_bytes(b"console.log('ok')\n")

    manifest = {
        "files": {
            "a_index.html": {
                "type": "file",
                "size": len(b"old-index"),
                "sha256": sha256(b"old-index").hexdigest(),
            },
            "same.txt": {
                "type": "file",
                "size": len(b"same-content"),
                "sha256": sha256(b"same-content").hexdigest(),
            },
            "obsolete_dir/old.js": {
                "type": "file",
                "size": len(b"obsolete"),
                "sha256": sha256(b"obsolete").hexdigest(),
            },
        },
        "dirs": ["obsolete_dir"],
    }
    connection.run = AsyncMock(
        return_value=SimpleNamespace(exit_status=0, stdout=json.dumps(manifest), stderr="")
    )
    connection.create_process = AsyncMock(
        side_effect=_make_local_bundle_launcher(remote_root, remote_backing)
    )

    sftp.lstat.side_effect = lambda p: (
        asyncssh.SFTPAttrs(type=FILEXFER_TYPE_DIRECTORY)
        if p in (remote_root, f"{remote_root}/site")
        else (_ for _ in ()).throw(asyncssh.SFTPNoSuchFile(p))
    )

    deleted_paths: list[str] = []
    rmdired_paths: list[str] = []

    async def fake_remove(path: str) -> None:
        rel = path[len(f"{remote_root}/site/") :]
        deleted_paths.append(rel)
        (remote_target / rel).unlink()

    async def fake_rmdir(path: str) -> None:
        rel = path[len(f"{remote_root}/site/") :]
        rmdired_paths.append(rel)
        (remote_target / rel).rmdir()

    sftp.remove.side_effect = fake_remove
    sftp.rmdir = AsyncMock(side_effect=fake_rmdir)

    monkeypatch.setattr("ghosthand.remote_sync._PROGRESS_FILE_INTERVAL", 0.0)
    progress_events: list[dict[str, object]] = []
    with events.event_sink(progress_events.append):
        res = await project.sync_directory(
            str(local_dir), "site", delete=True, mode=0o644
        )

    assert res["created"] == ["empty.txt", "static/bundle.bin", "static/sub/z_app.js"]
    assert res["updated"] == ["a_index.html"]
    assert res["deleted"] == ["obsolete_dir/old.js"]
    assert res["unchanged_count"] == 1
    assert res["files_transferred"] == 4
    assert res["transfer_mode"] == "stream"
    assert any(
        ev.get("event") == "transfer_progress"
        and ev.get("op") == "sync"
        and ev.get("final") is True
        and ev.get("files_done") == 4
        and ev.get("files_total") == 4
        for ev in progress_events
    )
    assert res["bytes_transferred"] == (
        len(b"new-index-v2") + len(big_payload) + len(b"console.log('ok')\n")
    )

    # Zero SFTP open/mkdir calls were used for uploads/dirs; streaming bundle handled everything.
    sftp.open.assert_not_called()
    sftp.mkdir.assert_not_called()

    # Exact contents committed on disk and zero orphan .tmp files.
    assert (remote_target / "a_index.html").read_bytes() == b"new-index-v2"
    assert (remote_target / "same.txt").read_bytes() == b"same-content"
    assert (remote_target / "empty.txt").read_bytes() == b""
    assert (remote_target / "static" / "bundle.bin").read_bytes() == big_payload
    assert (remote_target / "static" / "sub" / "z_app.js").read_bytes() == b"console.log('ok')\n"
    assert deleted_paths == ["obsolete_dir/old.js"]
    assert rmdired_paths == ["obsolete_dir"]
    assert not (remote_target / "obsolete_dir").exists()
    assert not list(remote_target.rglob("*.tmp"))

    # Progress events reflect strict created -> updated commit order.
    committed_order = [
        ev["current_file"]
        for ev in progress_events
        if ev.get("event") == "transfer_progress"
        and ev.get("op") == "sync"
        and isinstance(ev.get("current_file"), str)
    ]
    assert committed_order[-1] == "a_index.html"
    assert committed_order.index("static/sub/z_app.js") < committed_order.index("a_index.html")


async def test_sync_streaming_bundle_pre_ready_fallback_and_single_file_skip(
    remote, mock_files, remote_root, tmp_path
):
    project, _, connection, sftp = remote
    local_dir = tmp_path / "src"
    local_dir.mkdir()
    (local_dir / "a.txt").write_bytes(b"aaa")
    (local_dir / "b.txt").write_bytes(b"bbb")

    manifest_empty = {"files": {}, "dirs": []}
    connection.run = AsyncMock(
        return_value=SimpleNamespace(
            exit_status=0, stdout=json.dumps(manifest_empty), stderr=""
        )
    )
    mock_files(sftp)
    sftp.lstat.side_effect = lambda p: (
        asyncssh.SFTPAttrs(type=FILEXFER_TYPE_DIRECTORY)
        if p in (remote_root, f"{remote_root}/out")
        else (_ for _ in ()).throw(asyncssh.SFTPNoSuchFile(p))
    )

    # 1. Remote exits 127 before READY (no python3): cleanly falls back to SFTP.
    no_py_proc = SimpleNamespace(
        stdin=SimpleNamespace(write=Mock(), write_eof=Mock()),
        stdout=SimpleNamespace(readline=AsyncMock(return_value=b"")),
        stderr=SimpleNamespace(read=AsyncMock(return_value=b"")),
        wait_closed=AsyncMock(),
        returncode=127,
        close=Mock(),
    )
    connection.create_process = AsyncMock(return_value=no_py_proc)
    res = await project.sync_directory(str(local_dir), "out")
    assert res["files_transferred"] == 2
    assert res["transfer_mode"] == "sftp"
    assert connection.create_process.await_count == 1
    assert sftp.rename.await_count == 2

    # 2. Single-file sync does not invoke create_process at all.
    connection.create_process.reset_mock()
    sftp.rename.reset_mock()
    manifest_one_left = {
        "files": {
            "a.txt": {"type": "file", "size": 3, "sha256": sha256(b"aaa").hexdigest()}
        },
        "dirs": [],
    }
    connection.run.return_value = SimpleNamespace(
        exit_status=0, stdout=json.dumps(manifest_one_left), stderr=""
    )
    res_single = await project.sync_directory(str(local_dir), "out")
    assert res_single["created"] == ["b.txt"]
    assert res_single["transfer_mode"] == "sftp"
    connection.create_process.assert_not_awaited()
    assert sftp.rename.await_count == 1

    # 3. Dry-run and no-op sync report transfer_mode="none".
    res_dry = await project.sync_directory(str(local_dir), "out", dry_run=True)
    assert res_dry["transfer_mode"] == "none"
    connection.run.return_value = SimpleNamespace(
        exit_status=0,
        stdout=json.dumps(
            {
                "files": {
                    "a.txt": {"type": "file", "size": 3, "sha256": sha256(b"aaa").hexdigest()},
                    "b.txt": {"type": "file", "size": 3, "sha256": sha256(b"bbb").hexdigest()},
                },
                "dirs": [],
            }
        ),
        stderr="",
    )
    res_noop = await project.sync_directory(str(local_dir), "out")
    assert res_noop["transfer_mode"] == "none"


async def test_sync_streaming_bundle_errors_no_fallback_and_size_change_abort(
    remote, remote_root, tmp_path
):
    project, _, connection, sftp = remote
    local_dir = tmp_path / "src"
    remote_backing = tmp_path / "remote_fs"
    local_dir.mkdir()
    remote_target = remote_backing / "site"
    remote_target.mkdir(parents=True)
    (local_dir / "a.txt").write_bytes(b"hello")
    (local_dir / "b.txt").write_bytes(b"world")

    # 1. Concurrent external creation of an is_new=True file raises TARGET_EXISTS (no SFTP fallback, no .tmp).
    (remote_target / "a.txt").write_bytes(b"created-concurrently")
    connection.run = AsyncMock(
        return_value=SimpleNamespace(
            exit_status=0, stdout=json.dumps({"files": {}, "dirs": []}), stderr=""
        )
    )
    connection.create_process = AsyncMock(
        side_effect=_make_local_bundle_launcher(remote_root, remote_backing)
    )
    sftp.lstat.side_effect = lambda p: (
        asyncssh.SFTPAttrs(type=FILEXFER_TYPE_DIRECTORY)
        if p in (remote_root, f"{remote_root}/site")
        else (_ for _ in ()).throw(asyncssh.SFTPNoSuchFile(p))
    )

    with pytest.raises(GhosthandError) as err:
        await project.sync_directory(str(local_dir), "site")
    assert err.value.error_code == "TARGET_EXISTS"
    sftp.open.assert_not_called()
    assert (remote_target / "a.txt").read_bytes() == b"created-concurrently"
    assert not list(remote_target.rglob("*.tmp"))

    # 2. Local file growing mid-stream (after frame header sent) aborts BEFORE commit and leaves no .tmp.
    (remote_target / "a.txt").unlink()
    real_open = __import__("anyio").open_file

    class _GrowingReader:
        def __init__(self, inner, path):
            self._inner = inner
            self._path = path

        async def read(self, n=-1):
            data = await self._inner.read(n)
            if Path(self._path).name == "b.txt" and data:
                return data + b"!"
            return data

        async def aclose(self):
            await self._inner.aclose()

    async def _growing_open_file(path, mode="r", *args, **kwargs):
        fh = await real_open(path, mode, *args, **kwargs)
        return _GrowingReader(fh, path)

    with pytest.MonkeyPatch.context() as mp:
        mp.setattr("ghosthand.remote_sync.anyio.open_file", _growing_open_file)
        with pytest.raises(GhosthandError, match="changed size") as size_err:
            await project.sync_directory(str(local_dir), "site")
    assert size_err.value.error_code == "IO_ERROR"
    assert not (remote_target / "b.txt").exists()
    assert not list(remote_target.rglob("*.tmp"))

    # 3. Local file shrinking mid-stream (EOF before expected_size) aborts BEFORE commit and leaves no .tmp.
    (remote_target / "a.txt").unlink(missing_ok=True)

    class _ShrinkingReader:
        def __init__(self, inner, path):
            self._inner = inner
            self._path = path
            self._sent = False

        async def read(self, n=-1):
            if Path(self._path).name == "b.txt":
                if not self._sent:
                    self._sent = True
                    return b"wo"
                return b""
            return await self._inner.read(n)

        async def aclose(self):
            await self._inner.aclose()

    async def _shrinking_open_file(path, mode="r", *args, **kwargs):
        fh = await real_open(path, mode, *args, **kwargs)
        return _ShrinkingReader(fh, path)

    with pytest.MonkeyPatch.context() as mp:
        mp.setattr("ghosthand.remote_sync.anyio.open_file", _shrinking_open_file)
        with pytest.raises(GhosthandError, match="changed size") as shrink_err:
            await project.sync_directory(str(local_dir), "site")
    assert shrink_err.value.error_code == "IO_ERROR"
    assert not (remote_target / "b.txt").exists()
    assert not list(remote_target.rglob("*.tmp"))


async def test_sync_streaming_bundle_chown_fchown_fchmod_and_setuid_stripping(
    remote, remote_root, tmp_path
):
    project, _, connection, sftp = remote
    local_dir = tmp_path / "src"
    remote_backing = tmp_path / "remote_fs"
    local_dir.mkdir()
    remote_target = remote_backing / "app"
    remote_target.mkdir(parents=True)
    (local_dir / "a.txt").write_bytes(b"aaa")
    (local_dir / "sub").mkdir()
    (local_dir / "sub" / "b.txt").write_bytes(b"bbb")

    # Provide fake pwd/grp modules and spy os.fchown/os.fchmod/os.lchown inside the receiver subprocess.
    fake_mod_dir = tmp_path / "fake_posix"
    fake_mod_dir.mkdir()
    (fake_mod_dir / "pwd.py").write_text(
        "from types import SimpleNamespace\n"
        "USERS = {'www-data': SimpleNamespace(pw_uid=33, pw_gid=33)}\n"
        "def getpwnam(name):\n"
        "    if name not in USERS: raise KeyError(name)\n"
        "    return USERS[name]\n"
        "def getpwuid(uid):\n"
        "    for u in USERS.values():\n"
        "        if u.pw_uid == uid: return u\n"
        "    raise KeyError(uid)\n",
        encoding="utf-8",
    )
    (fake_mod_dir / "grp.py").write_text(
        "from types import SimpleNamespace\n"
        "GROUPS = {'www-data': SimpleNamespace(gr_gid=33)}\n"
        "def getgrnam(name):\n"
        "    if name not in GROUPS: raise KeyError(name)\n"
        "    return GROUPS[name]\n",
        encoding="utf-8",
    )
    sub_env = {**os.environ, "PYTHONPATH": str(fake_mod_dir)}

    sftp.lstat.side_effect = lambda p: (
        asyncssh.SFTPAttrs(type=FILEXFER_TYPE_DIRECTORY)
        if p in (remote_root, f"{remote_root}/app")
        else (_ for _ in ()).throw(asyncssh.SFTPNoSuchFile(p))
    )
    manifest = {"files": {}, "dirs": []}
    connection.run = AsyncMock(
        return_value=SimpleNamespace(exit_status=0, stdout=json.dumps(manifest), stderr="")
    )

    # 1. Invalid/nonexistent chown user fails loudly BEFORE READY (never falls back to SFTP).
    connection.create_process = AsyncMock(
        side_effect=_make_local_bundle_launcher(
            remote_root, remote_backing, env=sub_env
        )
    )
    with pytest.raises(GhosthandError, match="unknown user") as bad_user:
        await project.sync_directory(str(local_dir), "app", chown="nosuchuser:www-data")
    assert bad_user.value.error_code == "INVALID_ARGUMENT"
    sftp.open.assert_not_called()

    # 2. Valid chown + mode applies fchown -> fchmod BEFORE atomic commit and lchowns dirs on EOF.
    log_path = tmp_path / "ops_log.jsonl"
    spy_prelude = f"""
import json, os
_LOG = {str(log_path)!r}
def _rec(op, *args):
    with open(_LOG, "a", encoding="utf-8") as fh:
        fh.write(json.dumps([op, *args]) + "\\n")
_real_link = os.link
_real_replace = os.replace
os.fchown = lambda fd, uid, gid: _rec("fchown", uid, gid)
os.fchmod = lambda fd, mode: _rec("fchmod", oct(mode))
os.lchown = lambda path, uid, gid: _rec("lchown", os.path.basename(path), uid, gid)
def _spy_link(src, dst):
    _rec("commit", os.path.basename(dst))
    return _real_link(src, dst)
def _spy_replace(src, dst):
    _rec("commit", os.path.basename(dst))
    return _real_replace(src, dst)
os.link = _spy_link
os.replace = _spy_replace
"""
    connection.create_process = AsyncMock(
        side_effect=_make_local_bundle_launcher(
            remote_root, remote_backing, env=sub_env, prelude=spy_prelude
        )
    )
    res = await project.sync_directory(
        str(local_dir), "app", chown="www-data:www-data", mode=0o640
    )
    assert res["files_transferred"] == 2
    # Only the manifest probe used connection.run; chown needed zero extra SSH round-trips.
    assert connection.run.await_count == 2  # 1 from test #1 + 1 from test #2
    ops = [json.loads(line) for line in log_path.read_text(encoding="utf-8").splitlines()]
    assert ops == [
        ["fchown", 33, 33],
        ["fchmod", "0o640"],
        ["commit", "a.txt"],
        ["fchown", 33, 33],
        ["fchmod", "0o640"],
        ["commit", "b.txt"],
        ["lchown", "app", 33, 33],
        ["lchown", "sub", 33, 33],
    ]

    # 3. Overwriting an existing setuid file when fchown raises EPERM strips S_ISUID|S_ISGID.
    log_path2 = tmp_path / "ops_log2.jsonl"
    (local_dir / "a.txt").write_bytes(b"aaa-v2")
    (local_dir / "sub" / "b.txt").write_bytes(b"bbb-v2")
    setuid_prelude = f"""
import errno, json, os, stat
_LOG = {str(log_path2)!r}
def _rec(op, *args):
    with open(_LOG, "a", encoding="utf-8") as fh:
        fh.write(json.dumps([op, *args]) + "\\n")
_real_lstat = os.lstat
def _fake_lstat(path):
    st = _real_lstat(path)
    if os.path.basename(path) in ("a.txt", "b.txt"):
        class _St:
            st_mode = stat.S_IFREG | 0o4755
            st_uid = 999
            st_gid = 999
        return _St()
    return st
os.lstat = _fake_lstat
def _deny_fchown(fd, uid, gid):
    raise PermissionError(errno.EPERM, "Operation not permitted")
os.fchown = _deny_fchown
os.fchmod = lambda fd, mode: _rec("fchmod", oct(mode))
"""
    connection.run.return_value = SimpleNamespace(
        exit_status=0,
        stdout=json.dumps(
            {
                "files": {
                    "a.txt": {"type": "file", "size": 3, "sha256": sha256(b"aaa").hexdigest()},
                    "sub/b.txt": {"type": "file", "size": 3, "sha256": sha256(b"bbb").hexdigest()},
                },
                "dirs": ["sub"],
            }
        ),
        stderr="",
    )
    connection.create_process = AsyncMock(
        side_effect=_make_local_bundle_launcher(
            remote_root, remote_backing, env=sub_env, prelude=setuid_prelude
        )
    )
    res_setuid = await project.sync_directory(str(local_dir), "app")
    assert res_setuid["updated"] == ["a.txt", "sub/b.txt"]
    ops2 = [json.loads(line) for line in log_path2.read_text(encoding="utf-8").splitlines()]
    assert ops2 == [["fchmod", "0o755"], ["fchmod", "0o755"]]
    assert stat.S_ISUID not in (0o755,)  # setuid/setgid stripped to 0o755


async def test_sync_review_regressions_setid_on_chown_atomic_unsupported_and_sftp_guards(
    remote, remote_root, tmp_path, monkeypatch
):
    project, _, connection, sftp = remote
    local_dir = tmp_path / "src"
    remote_backing = tmp_path / "remote_fs"
    local_dir.mkdir()
    remote_target = remote_backing / "app"
    remote_target.mkdir(parents=True)
    (local_dir / "a.txt").write_bytes(b"aaa-v2")
    (local_dir / "b.txt").write_bytes(b"bbb-v2")
    (remote_target / "a.txt").write_bytes(b"aaa")
    (remote_target / "b.txt").write_bytes(b"bbb")

    fake_mod_dir = tmp_path / "fake_posix_reg"
    fake_mod_dir.mkdir()
    (fake_mod_dir / "pwd.py").write_text(
        "from types import SimpleNamespace\n"
        "USERS = {'root': SimpleNamespace(pw_uid=0, pw_gid=0)}\n"
        "def getpwnam(name):\n"
        "    if name not in USERS: raise KeyError(name)\n"
        "    return USERS[name]\n",
        encoding="utf-8",
    )
    (fake_mod_dir / "grp.py").write_text(
        "def getgrnam(name): raise KeyError(name)\n",
        encoding="utf-8",
    )
    sub_env = {**os.environ, "PYTHONPATH": str(fake_mod_dir)}

    sftp.lstat.side_effect = lambda p: (
        asyncssh.SFTPAttrs(type=FILEXFER_TYPE_DIRECTORY)
        if p in (remote_root, f"{remote_root}/app")
        else (_ for _ in ()).throw(asyncssh.SFTPNoSuchFile(p))
    )
    connection.run = AsyncMock(
        return_value=SimpleNamespace(
            exit_status=0,
            stdout=json.dumps(
                {
                    "files": {
                        "a.txt": {"type": "file", "size": 3, "sha256": sha256(b"aaa").hexdigest()},
                        "b.txt": {"type": "file", "size": 3, "sha256": sha256(b"bbb").hexdigest()},
                    },
                    "dirs": [],
                }
            ),
            stderr="",
        )
    )

    # H1: Changing ownership via --chown without --mode strips inherited setuid/setgid bits.
    log_h1 = tmp_path / "h1.jsonl"
    h1_prelude = f"""
import json, os, stat
_LOG = {str(log_h1)!r}
def _rec(op, *args):
    with open(_LOG, "a", encoding="utf-8") as fh:
        fh.write(json.dumps([op, *args]) + "\\n")
_real_lstat = os.lstat
def _fake_lstat(path):
    st = _real_lstat(path)
    if os.path.basename(path) in ("a.txt", "b.txt"):
        class _St:
            st_mode = stat.S_IFREG | 0o4755
            st_uid = 37
            st_gid = 43
        return _St()
    return st
os.lstat = _fake_lstat
os.fchown = lambda fd, uid, gid: _rec("fchown", uid, gid)
os.fchmod = lambda fd, mode: _rec("fchmod", oct(mode))
os.lchown = lambda path, uid, gid: _rec("lchown", uid, gid)
"""
    connection.create_process = AsyncMock(
        side_effect=_make_local_bundle_launcher(
            remote_root, remote_backing, env=sub_env, prelude=h1_prelude
        )
    )
    await project.sync_directory(str(local_dir), "app", chown="root")
    h1_ops = [json.loads(line) for line in log_h1.read_text(encoding="utf-8").splitlines()]
    assert ["fchown", 0, 43] in h1_ops
    assert ["fchmod", "0o755"] in h1_ops
    assert ["fchmod", "0o4755"] not in h1_ops

    # H2: When os.link is unsupported and renameat2 is unavailable, is_new fails ATOMIC_UNSUPPORTED
    # without falling back to non-atomic os.replace (preserving any competing file).
    (remote_target / "a.txt").unlink()
    (remote_target / "b.txt").unlink()
    connection.run.return_value = SimpleNamespace(
        exit_status=0,
        stdout=json.dumps({"files": {}, "dirs": []}),
        stderr="",
    )
    h2_prelude = """
import errno, os, sys
def _no_link(src, dst, **kwargs):
    raise OSError(errno.EOPNOTSUPP, "Operation not supported")
os.link = _no_link
sys.platform = "win32"
"""
    connection.create_process = AsyncMock(
        side_effect=_make_local_bundle_launcher(
            remote_root, remote_backing, env=sub_env, prelude=h2_prelude
        )
    )
    with pytest.raises(GhosthandError) as h2_err:
        await project.sync_directory(str(local_dir), "app")
    assert h2_err.value.error_code == "ATOMIC_UNSUPPORTED"
    assert not (remote_target / "a.txt").exists()
    assert not list(remote_target.rglob("*.tmp"))

    # M2: Stalled READY handshake times out cleanly and falls back to SFTP without hanging.
    monkeypatch.setattr("ghosthand.remote_sync._BUNDLE_HANDSHAKE_TIMEOUT", 0.05)

    async def _silent_readline():
        await asyncio.sleep(5)
        return b""

    stalled_proc = SimpleNamespace(
        stdin=SimpleNamespace(write=lambda _d: None, write_eof=lambda: None),
        stdout=SimpleNamespace(readline=_silent_readline),
        stderr=SimpleNamespace(read=AsyncMock(return_value=b"")),
        wait_closed=AsyncMock(),
        returncode=None,
        close=lambda: None,
    )
    connection.create_process = AsyncMock(return_value=stalled_proc)

    # M5: SFTP fallback rejects mid-sync source content/size change before commit or delete.
    (local_dir / "b.txt").unlink()
    real_open = __import__("anyio").open_file

    class _MutatedReader:
        def __init__(self, inner):
            self._inner = inner

        async def read(self, n=-1):
            data = await self._inner.read(n)
            return data + b"EXTRA" if data else data

        async def aclose(self):
            await self._inner.aclose()

    async def _mutated_open_file(path, mode="r", *args, **kwargs):
        return _MutatedReader(await real_open(path, mode, *args, **kwargs))

    removed_tmps: list[str] = []

    @asynccontextmanager
    async def _dummy_sftp_open(path: str, mode: str, **_kwargs):
        async def _w(data: bytes) -> int:
            return len(data)

        yield SimpleNamespace(write=_w)

    sftp.open.side_effect = _dummy_sftp_open
    sftp.remove.side_effect = lambda p: removed_tmps.append(p)
    sftp.rename = AsyncMock()
    with pytest.MonkeyPatch.context() as mp:
        mp.setattr("ghosthand.remote_sync.anyio.open_file", _mutated_open_file)
        with pytest.raises(GhosthandError, match="changed") as m5_err:
            await project.sync_directory(str(local_dir), "app", delete=True)
    assert m5_err.value.error_code == "IO_ERROR"
    sftp.rename.assert_not_awaited()
    assert len(removed_tmps) == 1 and removed_tmps[0].endswith(".tmp")

    # OpenSSH SFTP realpath may return a missing trailing component without raising;
    # _resolve_sync_target must fall back to walking ancestors when stat(parent) raises SFTPNoSuchFile.
    async def _openssh_realpath(p: str) -> str:
        if p in ("/tmp/gh-missing-parent", "/tmp", "/"):
            return p
        raise asyncssh.SFTPNoSuchFile(p)

    async def _openssh_stat(p: str) -> asyncssh.SFTPAttrs:
        if p == "/tmp":
            return asyncssh.SFTPAttrs(type=FILEXFER_TYPE_DIRECTORY)
        raise asyncssh.SFTPNoSuchFile(p)

    sftp.realpath = AsyncMock(side_effect=_openssh_realpath)
    sftp.stat = AsyncMock(side_effect=_openssh_stat)
    from ghosthand.remote_sync import _resolve_sync_target

    resolved_dir, exists = await _resolve_sync_target(
        sftp,
        PurePosixPath(remote_root),
        PurePosixPath("/tmp/gh-missing-parent/site"),
        (),
        restrict=False,
    )
    assert resolved_dir == PurePosixPath("/tmp/gh-missing-parent/site")
    assert exists is False


def test_linux_sync_standalone_module_and_compressed_payload(tmp_path):
    import base64
    import zlib

    from ghosthand import linux_sync, sync_stream

    assert linux_sync._is_safe_rel("assets/app.js") is True
    assert linux_sync._is_safe_rel("../escape") is False
    assert linux_sync._is_safe_rel("/abs/path") is False
    assert linux_sync._is_safe_rel("a\\b") is False
    assert linux_sync._is_safe_rel("a/\0b") is False

    target = tmp_path / "dest"
    target.mkdir()
    linux_sync._validate_target(str(target))
    with pytest.raises(linux_sync._SyncErr) as err:
        linux_sync._validate_target("relative/dest")
    assert err.value.code == "INVALID_ARGUMENT"

    payload = sync_stream._linux_sync_b64()
    assert payload.isascii()
    assert len(payload) < 16 * 1024
    source = zlib.decompress(base64.b64decode(payload)).decode("utf-8")
    compile(source, "linux_sync.py", "exec")


async def test_sync_stream_detects_same_length_content_tamper_before_commit(
    remote, remote_root, tmp_path, monkeypatch
):
    project, _, connection, sftp = remote
    local_dir = tmp_path / "src"
    remote_backing = tmp_path / "remote_fs"
    local_dir.mkdir()
    remote_target = remote_backing / "app"
    remote_target.mkdir(parents=True)
    (local_dir / "a.txt").write_bytes(b"aaaa")
    (local_dir / "b.txt").write_bytes(b"bbbb")

    sftp.lstat.side_effect = lambda p: (
        asyncssh.SFTPAttrs(type=FILEXFER_TYPE_DIRECTORY)
        if p in (remote_root, f"{remote_root}/app")
        else (_ for _ in ()).throw(asyncssh.SFTPNoSuchFile(p))
    )
    connection.run = AsyncMock(
        return_value=SimpleNamespace(
            exit_status=0,
            stdout=json.dumps({"files": {}, "dirs": []}),
            stderr="",
        )
    )
    connection.create_process = AsyncMock(
        side_effect=_make_local_bundle_launcher(remote_root, remote_backing)
    )

    real_open = __import__("anyio").open_file

    class _SameLengthTamperedReader:
        def __init__(self, inner):
            self._inner = inner

        async def read(self, n=-1):
            data = await self._inner.read(n)
            return b"XXXX" if data == b"bbbb" else data

        async def aclose(self):
            await self._inner.aclose()

    async def _tampering_open(path, mode="r", *args, **kwargs):
        fh = await real_open(path, mode, *args, **kwargs)
        if Path(path).name == "b.txt":
            return _SameLengthTamperedReader(fh)
        return fh

    monkeypatch.setattr("ghosthand.sync_stream.anyio.open_file", _tampering_open)
    with pytest.raises(GhosthandError, match="changed content during sync") as err:
        await project.sync_directory(str(local_dir), "app")
    assert err.value.error_code == "IO_ERROR"
    # b.txt must not be committed with tampered bytes and no .tmp files should remain.
    assert not (remote_target / "b.txt").exists()
    assert not list(remote_target.rglob("*.tmp"))


async def test_sync_reports_deleted_dirs_in_dry_run_and_actual_execution(
    tmp_path, monkeypatch
):
    remote_root = tmp_path / "remote_root"
    local_dir = tmp_path / "empty_local"
    remote_root.mkdir()
    local_dir.mkdir()

    # Remote destination has nested empty directories and an obsolete file under one of them.
    target = remote_root / "site"
    (target / "old" / "nested").mkdir(parents=True)
    (target / "old" / "nested" / "stale.txt").write_bytes(b"old")
    (target / "empty_only").mkdir()

    script = Path(wsl_fs.__file__).resolve()
    proc = await asyncio.create_subprocess_exec(
        sys.executable,
        "-I",
        str(script),
        stdin=asyncio.subprocess.PIPE,
        stdout=asyncio.subprocess.PIPE,
        stderr=asyncio.subprocess.PIPE,
    )
    raw_client = WSLFileClient(proc)
    await raw_client.hello(str(remote_root))
    mounted = _SyncMountedClient(raw_client, remote_root)
    conn = SimpleNamespace(
        is_closed=mounted.is_closed,
        close=mounted.exit,
        wait_closed=mounted.wait_closed,
        resolved_distro="Ubuntu-22.04",
        resolved_user="alice",
        resolved_uid=1000,
        clean_path="/usr/bin:/bin",
        drvfs_mounts=("/mnt/c",),
    )
    monkeypatch.setattr(
        "ghosthand.project.os", SimpleNamespace(name="nt", environ=os.environ)
    )
    monkeypatch.setattr(
        "ghosthand.project.open_wsl_session",
        AsyncMock(return_value=(conn, mounted, PurePosixPath("/root"))),
    )
    project = SSHProject(Settings("", "", PurePosixPath("/root"), "", wsl_distro="*"))
    try:
        plan = await project.sync_directory(
            str(local_dir), "site", delete=True, dry_run=True
        )
        assert plan["deleted"] == ["old/nested/stale.txt"]
        assert plan["deleted_dirs"] == ["old/nested", "empty_only", "old"]
        assert (target / "empty_only").is_dir()

        actual = await project.sync_directory(
            str(local_dir), "site", delete=True, dry_run=False
        )
        assert actual["deleted"] == ["old/nested/stale.txt"]
        assert actual["deleted_dirs"] == ["old/nested", "empty_only", "old"]
        assert not (target / "empty_only").exists()
        assert not (target / "old").exists()
    finally:
        await project.close()


async def test_sync_stream_empty_file_sha256_mismatch_aborts(
    remote, remote_root, tmp_path
):
    from ghosthand.sync_stream import SyncLocalEntry, stream_upload_bundle

    _, _, connection, _ = remote
    empty_file = tmp_path / "empty.txt"
    empty_file.write_bytes(b"")
    remote_backing = tmp_path / "remote_fs"
    (remote_backing / "app").mkdir(parents=True)
    connection.create_process = AsyncMock(
        side_effect=_make_local_bundle_launcher(remote_root, remote_backing)
    )
    bad_entry = SyncLocalEntry(
        rel_path="empty.txt",
        local_path=empty_file,
        size=0,
        sha256="0" * 64,
        is_executable=False,
    )
    with pytest.raises(GhosthandError, match="changed content during sync") as err:
        await stream_upload_bundle(
            connection,
            f"{remote_root}/app",
            True,
            [],
            ["empty.txt"],
            [],
            {"empty.txt": bad_entry},
            chown=None,
            mode=None,
            total_transfer_bytes=0,
            started=0.0,
        )
    assert err.value.error_code == "IO_ERROR"
    assert not (remote_backing / "app" / "empty.txt").exists()


async def test_rmdir_non_empty_errors_mapped_and_excluded_from_deleted_dirs(
    remote, remote_root, tmp_path
):
    import errno

    from ghosthand.wsl_backend import _raise_fs_error

    # 1. wsl_fs._map_os_error maps ENOTEMPTY -> "not_empty" and wsl_backend maps back to host errno.ENOTEMPTY.
    mapped = wsl_fs._map_os_error(OSError(errno.ENOTEMPTY, "Directory not empty"))
    assert mapped["error"] == "not_empty"
    with pytest.raises(OSError) as raised:
        _raise_fs_error(mapped)
    assert raised.value.errno == errno.ENOTEMPTY

    # 2. remote_sync ignores both OSError(ENOTEMPTY) and asyncssh SFTPDirNotEmpty (if defined)
    #    and excludes non-removed directories from deleted_dirs.
    project, _, connection, sftp = remote
    local_dir = tmp_path / "empty_src"
    local_dir.mkdir()
    sftp.lstat.side_effect = lambda p: (
        asyncssh.SFTPAttrs(type=FILEXFER_TYPE_DIRECTORY)
        if p in (remote_root, f"{remote_root}/site")
        else (_ for _ in ()).throw(asyncssh.SFTPNoSuchFile(p))
    )
    connection.run = AsyncMock(
        return_value=SimpleNamespace(
            exit_status=0,
            stdout=json.dumps({"files": {}, "dirs": ["busy_wsl", "busy_sftp", "ok_empty"]}),
            stderr="",
        )
    )
    dir_not_empty_cls = getattr(asyncssh, "SFTPDirNotEmpty", asyncssh.SFTPFailure)

    async def fake_rmdir(path: str) -> None:
        if path.endswith("/busy_wsl"):
            raise OSError(errno.ENOTEMPTY, "Directory not empty")
        if path.endswith("/busy_sftp"):
            raise dir_not_empty_cls("Directory not empty")

    sftp.rmdir = AsyncMock(side_effect=fake_rmdir)
    res = await project.sync_directory(str(local_dir), "site", delete=True)
    assert res["deleted_dirs"] == ["ok_empty"]



