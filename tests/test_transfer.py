# pyright: standard
import asyncio
import errno
import os
import sys
from contextlib import asynccontextmanager
from hashlib import sha256
from pathlib import Path, PurePosixPath
from types import SimpleNamespace
from typing import cast
from unittest.mock import AsyncMock

import anyio
import asyncssh
import pytest
from asyncssh.constants import (
    FILEXFER_TYPE_DIRECTORY,
    FILEXFER_TYPE_REGULAR,
    FILEXFER_TYPE_SYMLINK,
)

from ghosthand import wsl_fs
from ghosthand.errors import GhosthandError
from ghosthand.project import SSHProject
from ghosthand.settings import Settings
from ghosthand.wsl_backend import WSLFileClient


def _make_binary_payload(size: int = 600 * 1024 + 137) -> bytes:
    # Includes NUL bytes, non-UTF-8 sequences, CRLF, and Windows EOF marker (0x1a).
    seed = b"\x00\xff\xfe\x80\r\n\x1a\x00binary-\xe4\xb8\xad\xe6\x96\x87-"
    repeats = (size // len(seed)) + 1
    return (seed * repeats)[:size]


async def test_download_file_streams_large_binary_without_size_cap(
    remote, mock_files, remote_root, tmp_path, monkeypatch
):
    project, _, _, sftp = remote
    payload = _make_binary_payload()
    monkeypatch.setattr("ghosthand.remote_files.MAX_FILE_BYTES", 64)
    events, _ = mock_files(sftp, payload)

    dest = tmp_path / "nested" / "sub" / "artifact.bin"
    result = await project.download_file("releases/artifact.bin", str(dest))

    assert result["path"] == f"{remote_root}/releases/artifact.bin"
    assert result["local_path"] == str(dest)
    assert result["bytes_transferred"] == len(payload)
    assert result["sha256"] == sha256(payload).hexdigest()
    assert result["target"] == "developer@example.com:22"
    assert dest.read_bytes() == payload
    assert list(dest.parent.glob(".ghosthand-pull-*.tmp")) == []
    events.open.assert_called_once_with(f"{remote_root}/releases/artifact.bin", "rb")


async def test_download_file_into_existing_directory_and_force_overwrite(
    remote, mock_files, remote_root, tmp_path
):
    project, connect, _, sftp = remote
    first_payload = b"\x00first\xffpayload"
    second_payload = b"\x00second\xfepayload-longer"
    mock_files(sftp, first_payload)

    out_dir = tmp_path / "downloads"
    out_dir.mkdir()
    result = await project.download_file("sub/pkg.tar.gz", str(out_dir))
    resolved_dest = out_dir / "pkg.tar.gz"
    assert result["path"] == f"{remote_root}/sub/pkg.tar.gz"
    assert result["local_path"] == str(resolved_dest)
    assert resolved_dest.read_bytes() == first_payload

    # Without force=True, existing file (direct or via directory resolution) fails pre-flight.
    connect.reset_mock()
    for target in (resolved_dest, out_dir):
        with pytest.raises(GhosthandError, match="already exists") as exc:
            await project.download_file("sub/pkg.tar.gz", str(target))
        assert exc.value.error_code == "TARGET_EXISTS"
    assert resolved_dest.read_bytes() == first_payload

    # With force=True, existing destination is replaced atomically.
    mock_files(sftp, second_payload)
    overwritten = await project.download_file(
        "sub/pkg.tar.gz", str(resolved_dest), force=True
    )
    assert overwritten["bytes_transferred"] == len(second_payload)
    assert overwritten["sha256"] == sha256(second_payload).hexdigest()
    assert resolved_dest.read_bytes() == second_payload
    assert list(out_dir.glob(".ghosthand-pull-*.tmp")) == []


@pytest.mark.parametrize("hardlink_supported", [True, False])
async def test_download_file_commit_race_preserves_existing_and_cleans_temp(
    remote, remote_root, tmp_path, monkeypatch, hardlink_supported
):
    project, _, _, sftp = remote
    payload = b"incoming-\x00-bytes"
    dest = tmp_path / "race.bin"

    if not hardlink_supported:
        monkeypatch.setattr(
            os,
            "link",
            lambda _src, _dst: (_ for _ in ()).throw(
                OSError(errno.EOPNOTSUPP, "hardlink unsupported")
            ),
        )

    @asynccontextmanager
    async def racing_open(_path, _mode):
        # Simulate another writer creating dest while remote streaming is in progress.
        calls = 0

        async def read(_size):
            nonlocal calls
            calls += 1
            if calls == 1:
                dest.write_bytes(b"winner")
                return payload
            return b""

        yield SimpleNamespace(read=read)

    sftp.stat.return_value = asyncssh.SFTPAttrs(
        type=FILEXFER_TYPE_REGULAR, size=len(payload)
    )
    sftp.open.side_effect = racing_open

    with pytest.raises(GhosthandError) as exc:
        await project.download_file("race.bin", str(dest), force=False)
    assert exc.value.error_code == "TARGET_EXISTS"
    assert dest.read_bytes() == b"winner"
    assert list(tmp_path.glob(".ghosthand-pull-*.tmp")) == []


async def test_download_file_rejects_unsafe_paths_symlinks_and_directories(
    remote, remote_root, tmp_path, monkeypatch
):
    project, connect, _, sftp = remote
    valid_local = str(tmp_path / "out.bin")

    for bad_rel in (".", "./.", "/", "../outside", "/etc/../passwd", "sub\\file", "a\x00b"):
        with pytest.raises(GhosthandError) as exc:
            await project.download_file(bad_rel, valid_local)
        assert exc.value.error_code in ("INVALID_ARGUMENT", "PATH_OUTSIDE_ROOT")

    for bad_local in ("", "relative/out.bin", f"{tmp_path}\x00bad"):
        with pytest.raises(GhosthandError) as exc:
            await project.download_file("ok.bin", bad_local)
        assert exc.value.error_code == "INVALID_ARGUMENT"

    file_as_parent = tmp_path / "not_a_dir"
    file_as_parent.write_bytes(b"x")
    with pytest.raises(GhosthandError) as exc:
        await project.download_file("ok.bin", str(file_as_parent / "child.bin"))
    assert exc.value.error_code == "INVALID_ARGUMENT"
    connect.assert_not_called()

    # Local symlink rejection (use real symlink if permitted by OS, otherwise monkeypatch Path.is_symlink).
    target_file = tmp_path / "real.bin"
    target_file.write_bytes(b"keep")
    link_path = tmp_path / "link.bin"
    symlink_created = False
    try:
        link_path.symlink_to(target_file)
        symlink_created = True
    except OSError:
        real_is_symlink = Path.is_symlink
        monkeypatch.setattr(
            Path,
            "is_symlink",
            lambda self: self == link_path or real_is_symlink(self),
        )
    with pytest.raises(GhosthandError, match="symlink") as exc:
        await project.download_file("ok.bin", str(link_path), force=True)
    assert exc.value.error_code == "INVALID_ARGUMENT"
    if symlink_created:
        link_path.unlink()

    # Remote symlink escape outside REMOTE_PROJECT_ROOT.
    sftp.realpath.side_effect = {
        remote_root: "/canonical/project",
        "/canonical/project/escape.bin": "/canonical/other/secret.bin",
    }.__getitem__
    missing_local_dir = tmp_path / "never_created" / "escape.bin"
    with pytest.raises(GhosthandError) as exc:
        await project.download_file("escape.bin", str(missing_local_dir))
    assert exc.value.error_code == "PATH_OUTSIDE_ROOT"
    assert not missing_local_dir.parent.exists()

    # Remote directory and special file types.
    sftp.realpath.side_effect = lambda path: path
    sftp.stat.return_value = asyncssh.SFTPAttrs(type=FILEXFER_TYPE_DIRECTORY)
    with pytest.raises(GhosthandError) as exc:
        await project.download_file("dir", str(tmp_path / "dir_out"))
    assert exc.value.error_code == "IS_A_DIRECTORY"

    sftp.stat.return_value = asyncssh.SFTPAttrs(type=FILEXFER_TYPE_SYMLINK)
    with pytest.raises(GhosthandError) as exc:
        await project.download_file("special", str(tmp_path / "special_out"))
    assert exc.value.error_code == "PATH_NOT_FOUND"
    assert list(tmp_path.glob(".ghosthand-pull-*.tmp")) == []


async def test_download_file_rejects_unsafe_windows_auto_basename_into_dir(
    remote, tmp_path, monkeypatch
):
    import os

    from ghosthand import remote_files

    class _FakeWinOS:
        name = "nt"

        def __getattr__(self, attr: str):
            return getattr(os, attr)

    project, connect, _, _ = remote
    out_dir = tmp_path / "downloads"
    out_dir.mkdir()
    monkeypatch.setattr(remote_files, "os", _FakeWinOS())

    for unsafe_remote in ("C:report.txt", "sub/D:evil.bin", "foo:stream"):
        with pytest.raises(GhosthandError) as exc:
            await project.download_file(unsafe_remote, str(out_dir))
        assert exc.value.error_code == "INVALID_ARGUMENT"
        assert "not safe as an automatic local destination name" in str(exc.value)
    connect.assert_not_called()


async def test_download_file_cleans_temp_on_cancel_error_and_reconnect(
    remote, remote_root, tmp_path
):
    project, _, _, sftp = remote
    dest = tmp_path / "cancelled.bin"
    started = asyncio.Event()

    @asynccontextmanager
    async def hanging_open(_path, _mode):
        calls = 0

        async def read(_size):
            nonlocal calls
            calls += 1
            if calls == 1:
                return b"partial-\x00-chunk"
            started.set()
            await asyncio.Future()

        yield SimpleNamespace(read=read)

    sftp.stat.return_value = asyncssh.SFTPAttrs(type=FILEXFER_TYPE_REGULAR, size=1024)
    sftp.open.side_effect = hanging_open

    task = asyncio.create_task(project.download_file("big.bin", str(dest)))
    await asyncio.wait_for(started.wait(), 2)
    assert len(list(tmp_path.glob(".ghosthand-pull-*.tmp"))) == 1
    task.cancel()
    with pytest.raises(asyncio.CancelledError):
        await task
    assert not dest.exists()
    assert list(tmp_path.glob(".ghosthand-pull-*.tmp")) == []

    # Mid-stream connection drop cleans attempt-1 temp file and retries cleanly once.
    attempts = 0
    full_payload = b"\x00reconnected-payload\xff"

    @asynccontextmanager
    async def flaky_open(_path, _mode):
        nonlocal attempts
        attempts += 1
        current = attempts
        step = 0

        async def read(_size):
            nonlocal step
            step += 1
            if current == 1:
                if step == 1:
                    return b"half"
                raise asyncssh.SFTPConnectionLost("dropped")
            return full_payload if step == 1 else b""

        yield SimpleNamespace(read=read)

    sftp.open.side_effect = flaky_open
    recovered = tmp_path / "recovered.bin"
    result = await project.download_file("big.bin", str(recovered))
    assert attempts == 2
    assert recovered.read_bytes() == full_payload
    assert result["sha256"] == sha256(full_payload).hexdigest()
    assert list(tmp_path.glob(".ghosthand-pull-*.tmp")) == []


async def test_upload_file_streams_chunks_and_preserves_permissions(
    remote, mock_files, remote_root, tmp_path, monkeypatch
):
    project, _, _, sftp = remote
    old_remote = b"old-binary-\x00"
    new_payload = _make_binary_payload(600 * 1024 + 99)  # 3 chunks at 256 KiB
    monkeypatch.setattr("ghosthand.remote_files.MAX_FILE_BYTES", 64)
    events, writer = mock_files(sftp, old_remote)
    sftp.lstat.return_value = asyncssh.SFTPAttrs(
        type=FILEXFER_TYPE_REGULAR, permissions=0o750
    )

    src = tmp_path / "local.bin"
    src.write_bytes(new_payload)

    result = await project.upload_file(
        str(src),
        "bin/app.bin",
        expected_sha256=sha256(old_remote).hexdigest(),
    )
    assert result["path"] == f"{remote_root}/bin/app.bin"
    assert result["local_path"] == str(src)
    assert result["bytes_transferred"] == len(new_payload)
    assert result["sha256"] == sha256(new_payload).hexdigest()
    assert result["atomic_method"] == "posix_rename"
    assert result["target"] == "developer@example.com:22"
    assert writer.write.await_count == 3
    written_bytes = b"".join(call.args[0] for call in writer.write.await_args_list)
    assert written_bytes == new_payload

    temporary = sftp.posix_rename.call_args.args[0]
    assert PurePosixPath(temporary).parent == PurePosixPath(f"{remote_root}/bin")
    assert events.open.call_args.args == (temporary, "xb")
    assert events.open.call_args.kwargs["attrs"].permissions == 0o600
    sftp.chmod.assert_awaited_once_with(temporary, 0o750)
    sftp.posix_rename.assert_awaited_once_with(temporary, f"{remote_root}/bin/app.bin")
    sftp.remove.assert_not_called()


@pytest.mark.parametrize("hardlink_supported", [True, False])
async def test_upload_file_create_only_and_missing_parent_creation(
    remote, mock_files, remote_root, tmp_path, hardlink_supported
):
    project, _, _, sftp = remote
    payload = b"\x00new-binary\xff"
    src = tmp_path / "new.bin"
    src.write_bytes(payload)
    events, _ = mock_files(sftp)

    missing_parent = f"{remote_root}/new_dir"

    async def realpath(path):
        if path == missing_parent and sftp.mkdir.await_count == 0:
            raise asyncssh.SFTPNoSuchFile("missing")
        return path

    async def lstat(path):
        if path == missing_parent and sftp.mkdir.await_count > 0:
            return asyncssh.SFTPAttrs(type=FILEXFER_TYPE_DIRECTORY)
        raise asyncssh.SFTPNoSuchFile("missing")

    sftp.realpath.side_effect = realpath
    sftp.stat.side_effect = lstat
    sftp.lstat.side_effect = lstat
    if not hardlink_supported:
        sftp.link.side_effect = asyncssh.SFTPOpUnsupported("no hardlink")

    result = await project.upload_file(
        str(src), "new_dir/new.bin", create_only=True
    )
    sftp.mkdir.assert_awaited_once_with(missing_parent)
    temporary = events.open.call_args.args[0]
    sftp.chmod.assert_awaited_once_with(temporary, 0o644)
    if hardlink_supported:
        assert result["atomic_method"] == "hardlink"
        sftp.link.assert_awaited_once_with(temporary, f"{missing_parent}/new.bin")
        sftp.remove.assert_awaited_once_with(temporary)
    else:
        assert result["atomic_method"] == "rename"
        sftp.rename.assert_awaited_once_with(temporary, f"{missing_parent}/new.bin")
        sftp.remove.assert_not_called()


async def test_upload_file_guards_conflicts_and_validation(
    remote, mock_files, remote_root, tmp_path
):
    project, connect, _, sftp = remote
    src = tmp_path / "src.bin"
    src.write_bytes(b"payload")

    # Local validation errors happen before connecting.
    for bad_rel in (".", "/", "../escape", "/a/../b", "a\\b", "a\x00b"):
        with pytest.raises(GhosthandError) as exc:
            await project.upload_file(str(src), bad_rel)
        assert exc.value.error_code in ("INVALID_ARGUMENT", "PATH_OUTSIDE_ROOT")

    with pytest.raises(GhosthandError) as exc:
        await project.upload_file(
            str(src), "a.bin", expected_sha256="a" * 64, create_only=True
        )
    assert exc.value.error_code == "INVALID_ARGUMENT"

    with pytest.raises(GhosthandError) as exc:
        await project.upload_file(str(src), "a.bin", expected_sha256="not-a-hash")
    assert exc.value.error_code == "INVALID_ARGUMENT"

    with pytest.raises(GhosthandError) as exc:
        await project.upload_file("relative/src.bin", "a.bin")
    assert exc.value.error_code == "INVALID_ARGUMENT"

    with pytest.raises(GhosthandError) as exc:
        await project.upload_file(str(tmp_path / "missing.bin"), "a.bin")
    assert exc.value.error_code == "PATH_NOT_FOUND"

    with pytest.raises(GhosthandError) as exc:
        await project.upload_file(str(tmp_path), "a.bin")
    assert exc.value.error_code == "INVALID_ARGUMENT"
    connect.assert_not_called()

    # create_only against existing destination.
    _, writer = mock_files(sftp, b"existing")
    with pytest.raises(GhosthandError) as exc:
        await project.upload_file(str(src), "a.bin", create_only=True)
    assert exc.value.error_code == "TARGET_EXISTS"
    writer.write.assert_not_called()

    # SHA-256 mismatch reports current_sha256 without staging a temp file.
    with pytest.raises(GhosthandError) as exc:
        await project.upload_file(str(src), "a.bin", expected_sha256="0" * 64)
    assert exc.value.error_code == "SHA256_CONFLICT"
    assert exc.value.details["current_sha256"] == sha256(b"existing").hexdigest()
    writer.write.assert_not_called()

    # Missing parent with expected_sha256 raises SHA256_CONFLICT without mkdir.
    sftp.realpath.side_effect = lambda path: (
        path
        if path == remote_root
        else (_ for _ in ()).throw(asyncssh.SFTPNoSuchFile("missing"))
    )
    with pytest.raises(GhosthandError) as exc:
        await project.upload_file(
            str(src), "missing_dir/a.bin", expected_sha256="0" * 64
        )
    assert exc.value.error_code == "SHA256_CONFLICT"
    assert exc.value.details["current_sha256"] is None
    sftp.mkdir.assert_not_called()


async def test_upload_file_short_write_and_cancel_shield_temp_cleanup(
    remote, mock_files, tmp_path
):
    project, _, _, sftp = remote
    src = tmp_path / "src.bin"
    src.write_bytes(b"0123456789")

    events, writer = mock_files(sftp, b"old")
    writer.write.side_effect = None
    writer.write.return_value = 3
    with pytest.raises(GhosthandError, match="Incomplete SFTP write") as exc:
        await project.upload_file(str(src), "a.bin")
    assert exc.value.error_code == "IO_ERROR"
    sftp.remove.assert_awaited_once_with(events.open.call_args.args[0])
    sftp.posix_rename.assert_not_called()

    # Cancellation during write shields sftp.remove(temporary) and re-raises CancelledError.
    events, writer = mock_files(sftp, b"old")
    blocked = asyncio.Event()
    removed: list[str] = []

    async def hang_write(_chunk):
        blocked.set()
        await asyncio.Future()

    async def track_remove(path: str) -> None:
        await asyncio.sleep(0)
        removed.append(path)

    writer.write.side_effect = hang_write
    sftp.remove.side_effect = track_remove

    scope = anyio.CancelScope()
    propagated = False

    async def run() -> None:
        nonlocal propagated
        with scope:
            try:
                await project.upload_file(str(src), "a.bin")
            except asyncio.CancelledError:
                propagated = True
                raise

    task = asyncio.create_task(run())
    await asyncio.wait_for(blocked.wait(), 2)
    scope.cancel()
    await task

    temporary = events.open.call_args.args[0]
    assert propagated is True
    assert removed == [temporary]


class _PosixMountedFileClient:
    """Adapter mapping POSIX /root/... paths onto a local directory over real WSLFileClient."""

    def __init__(self, client: WSLFileClient, base: Path):
        self._client = client
        self._base = base.resolve()

    def _to_local(self, posix_path: str) -> str:
        rel = posix_path.removeprefix("/root").lstrip("/")
        return str(self._base / rel) if rel else str(self._base)

    def _to_posix(self, local_path: str) -> str:
        resolved = Path(local_path).resolve()
        try:
            rel = resolved.relative_to(self._base)
        except ValueError:
            return "/outside/" + resolved.name
        return "/root" if str(rel) == "." else "/root/" + rel.as_posix()

    def is_closed(self) -> bool:
        return self._client.is_closed()

    async def realpath(self, path: str) -> str:
        return self._to_posix(await self._client.realpath(self._to_local(path)))

    async def isdir(self, path: str) -> bool:
        return await self._client.isdir(self._to_local(path))

    async def isfile(self, path: str) -> bool:
        return await self._client.isfile(self._to_local(path))

    async def stat(self, path: str):
        return await self._client.stat(self._to_local(path))

    async def lstat(self, path: str):
        return await self._client.lstat(self._to_local(path))

    async def mkdir(self, path: str) -> None:
        await self._client.mkdir(self._to_local(path))

    def scandir(self, path: bytes, max_entries: int | None = None):
        local = self._to_local(path.decode("utf-8")).encode("utf-8")
        return self._client.scandir(local, max_entries=max_entries)

    def open(self, path: str, mode: str = "rb", *, attrs=None, encoding=None):
        return self._client.open(
            self._to_local(path), mode, attrs=attrs, encoding=encoding
        )

    async def chmod(self, path: str, mode: int) -> None:
        await self._client.chmod(self._to_local(path), mode)

    async def link(self, oldpath: str, newpath: str) -> None:
        await self._client.link(self._to_local(oldpath), self._to_local(newpath))

    async def rename(self, oldpath: str, newpath: str) -> None:
        await self._client.rename(self._to_local(oldpath), self._to_local(newpath))

    async def posix_rename(self, oldpath: str, newpath: str) -> None:
        await self._client.posix_rename(
            self._to_local(oldpath), self._to_local(newpath)
        )

    async def remove(self, path: str) -> None:
        await self._client.remove(self._to_local(path))

    def exit(self) -> None:
        self._client.exit()

    async def wait_closed(self) -> None:
        await self._client.wait_closed()


async def test_wsl_fs_binary_upload_and_download_roundtrip(tmp_path, monkeypatch):
    remote_dir = tmp_path / "wsl_root"
    local_dir = tmp_path / "win_local"
    remote_dir.mkdir()
    local_dir.mkdir()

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
    await raw_client.hello(str(remote_dir))
    mounted = _PosixMountedFileClient(raw_client, remote_dir)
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
    monkeypatch.setattr(os, "name", "nt")
    monkeypatch.setattr(
        "ghosthand.project.open_wsl_session",
        AsyncMock(return_value=(conn, mounted, PurePosixPath("/root"))),
    )

    project = SSHProject(Settings("", "", PurePosixPath("/root"), "", wsl_distro="*"))
    try:
        payload_v1 = _make_binary_payload(550 * 1024 + 73)
        payload_v2 = _make_binary_payload(300 * 1024 + 19) + b"\x00v2-tail\xff"
        src_v1 = local_dir / "v1.bin"
        src_v2 = local_dir / "v2.bin"
        src_v1.write_bytes(payload_v1)
        src_v2.write_bytes(payload_v2)

        uploaded = await project.upload_file(
            str(src_v1), "artifacts/model.bin", create_only=True
        )
        assert uploaded["target"] == "wsl:alice@Ubuntu-22.04"
        assert uploaded["path"] == "/root/artifacts/model.bin"
        assert uploaded["bytes_transferred"] == len(payload_v1)
        assert uploaded["sha256"] == sha256(payload_v1).hexdigest()
        assert (remote_dir / "artifacts" / "model.bin").read_bytes() == payload_v1

        pulled_dir = local_dir / "pulled"
        pulled_dir.mkdir()
        downloaded_v1 = await project.download_file(
            "artifacts/model.bin", str(pulled_dir)
        )
        pulled_file = pulled_dir / "model.bin"
        assert downloaded_v1["local_path"] == str(pulled_file)
        assert downloaded_v1["sha256"] == uploaded["sha256"]
        assert pulled_file.read_bytes() == payload_v1

        updated = await project.upload_file(
            str(src_v2),
            "artifacts/model.bin",
            expected_sha256=uploaded["sha256"],
        )
        assert updated["atomic_method"] == "posix_rename"
        assert updated["sha256"] == sha256(payload_v2).hexdigest()

        downloaded_v2 = await project.download_file(
            "artifacts/model.bin", str(pulled_file), force=True
        )
        assert downloaded_v2["bytes_transferred"] == len(payload_v2)
        assert downloaded_v2["sha256"] == updated["sha256"]
        assert pulled_file.read_bytes() == payload_v2
    finally:
        await project.close()
        assert proc.returncode is not None


async def test_download_allows_readonly_roots_while_upload_stays_confined(
    remote, mock_files, tmp_path
):
    from dataclasses import replace

    project, connect, _, sftp = remote
    project.settings = replace(
        project.settings, readonly_roots=(PurePosixPath("/var/log"),)
    )
    payload = b"\x00\x01binary-log-dump\xff\n"
    mock_files(sftp, payload)
    sftp.realpath.side_effect = lambda p: p

    # pull succeeds on an allowlisted readonly root.
    dest = tmp_path / "dump.bin"
    res = await project.download_file("/var/log/app.bin", str(dest))
    assert res["path"] == "/var/log/app.bin"
    assert res["bytes_transferred"] == len(payload)
    assert res["sha256"] == sha256(payload).hexdigest()
    assert dest.read_bytes() == payload

    # pull rejects paths outside allowlisted readonly roots.
    with pytest.raises(GhosthandError) as outside_err:
        await project.download_file("/etc/shadow", str(tmp_path / "shadow"))
    assert outside_err.value.error_code == "PATH_OUTSIDE_ROOT"

    # push MUST always reject readonly roots before connecting.
    connect.reset_mock()
    src = tmp_path / "upload.bin"
    src.write_bytes(b"nope")
    with pytest.raises(GhosthandError) as push_err:
        await project.upload_file(str(src), "/var/log/new.bin")
    assert push_err.value.error_code == "PATH_OUTSIDE_ROOT"
    connect.assert_not_awaited()


async def test_preflight_error_normalizes_details_path_for_regular_and_slash_root(
    remote, remote_root, tmp_path
):
    from dataclasses import replace

    project, connect, _, _ = remote
    existing_dest = tmp_path / "existing.txt"
    existing_dest.write_bytes(b"already here")
    missing_src = tmp_path / "does_not_exist.txt"

    # Regular REMOTE_PROJECT_ROOT (e.g. /srv/project): pre-flight errors include normalized path.
    with pytest.raises(GhosthandError) as pull_regular:
        await project.download_file("sub/pkg.tar.gz", str(existing_dest))
    assert pull_regular.value.error_code == "TARGET_EXISTS"
    assert pull_regular.value.details["path"] == f"{remote_root}/sub/pkg.tar.gz"

    with pytest.raises(GhosthandError) as push_regular:
        await project.upload_file(str(missing_src), "sub/pkg.tar.gz")
    assert push_regular.value.error_code == "PATH_NOT_FOUND"
    assert push_regular.value.details["path"] == f"{remote_root}/sub/pkg.tar.gz"

    # REMOTE_PROJECT_ROOT=/: pre-flight errors normalize etc/hostname -> /etc/hostname.
    project.settings = replace(project.settings, root=PurePosixPath("/"))
    with pytest.raises(GhosthandError) as pull_slash:
        await project.download_file("etc/hostname", str(existing_dest))
    assert pull_slash.value.error_code == "TARGET_EXISTS"
    assert pull_slash.value.details["path"] == "/etc/hostname"

    with pytest.raises(GhosthandError) as push_slash:
        await project.upload_file(str(missing_src), "etc/hostname")
    assert push_slash.value.error_code == "PATH_NOT_FOUND"
    assert push_slash.value.details["path"] == "/etc/hostname"

    # Readonly root absolute path in download_file keeps its absolute path on pre-flight failure.
    project.settings = replace(
        project.settings,
        root=PurePosixPath(remote_root),
        readonly_roots=(PurePosixPath("/var/log"),),
    )
    with pytest.raises(GhosthandError) as pull_ro:
        await project.download_file("/var/log/app.log", str(existing_dest))
    assert pull_ro.value.error_code == "TARGET_EXISTS"
    assert pull_ro.value.details["path"] == "/var/log/app.log"

    connect.assert_not_awaited()


async def test_transfer_unrestricted_absolute_and_writable_roots_and_chown(
    remote, mock_files, remote_root, tmp_path
):
    from dataclasses import replace

    project, connect, _, sftp = remote
    payload = b"\x00abs-binary\xff"
    events, _ = mock_files(sftp, payload)
    sftp.chown = AsyncMock(side_effect=events.chown)
    sftp.lstat.return_value = asyncssh.SFTPAttrs(
        type=FILEXFER_TYPE_REGULAR, permissions=0o640, uid=1000, gid=2000
    )

    # Default unrestricted mode allows explicit absolute pull and push with chown before chmod.
    pulled = tmp_path / "pulled.bin"
    dl = await project.download_file("/var/backups/data.bin", str(pulled))
    assert dl["path"] == "/var/backups/data.bin"
    assert pulled.read_bytes() == payload

    src = tmp_path / "src.bin"
    src.write_bytes(b"updated-bytes")
    events.reset_mock()
    ul = await project.upload_file(
        str(src), "/var/backups/data.bin", expected_sha256=sha256(payload).hexdigest()
    )
    assert ul["path"] == "/var/backups/data.bin"
    call_names = [call[0] for call in events.mock_calls]
    assert call_names == [
        "open",
        "close",
        "open",
        "chown",
        "chmod",
        "close",
        "posix_rename",
    ]
    sftp.chown.assert_awaited_once()

    # Open-handle chown/chmod are preferred over sftp.chown/sftp.chmod; failed chown strips setid bits.
    events2, writer2 = mock_files(sftp, payload)
    writer2.chown = AsyncMock(side_effect=PermissionError("EPERM"))
    writer2.chmod = AsyncMock(side_effect=events2.file_chmod)
    sftp.chown = AsyncMock()
    sftp.chmod.reset_mock()
    sftp.lstat.return_value = asyncssh.SFTPAttrs(
        type=FILEXFER_TYPE_REGULAR, permissions=0o6750, uid=0, gid=0
    )
    ul2 = await project.upload_file(
        str(src), "/var/backups/data.bin", expected_sha256=sha256(payload).hexdigest()
    )
    assert ul2["atomic_method"] == "posix_rename"
    writer2.chown.assert_awaited_once_with(0, 0)
    writer2.chmod.assert_awaited_once_with(0o0750)
    sftp.chown.assert_not_awaited()
    sftp.chmod.assert_not_awaited()
    assert [call[0] for call in events2.mock_calls] == [
        "open",
        "close",
        "open",
        "file_chmod",
        "close",
        "posix_rename",
    ]
    sftp.lstat.return_value = asyncssh.SFTPAttrs(
        type=FILEXFER_TYPE_REGULAR, permissions=0o640, uid=1000, gid=2000
    )
    mock_files(sftp, payload)

    # Strict mode blocks absolute pull and push pre-flight.
    connect.reset_mock()
    project.settings = replace(project.settings, restrict_to_root=True)
    with pytest.raises(GhosthandError) as pull_strict:
        await project.download_file("/var/backups/data.bin", str(tmp_path / "s.bin"))
    assert pull_strict.value.error_code == "PATH_OUTSIDE_ROOT"
    with pytest.raises(GhosthandError) as push_strict:
        await project.upload_file(str(src), "/var/backups/data.bin")
    assert push_strict.value.error_code == "PATH_OUTSIDE_ROOT"
    connect.assert_not_awaited()

    # writable_roots allows pull and push inside writable_roots, blocks outside and writable root itself.
    project.settings = replace(
        project.settings,
        restrict_to_root=False,
        writable_roots=(PurePosixPath("/var/deploy"),),
    )
    sftp.stat.side_effect = lambda path: (
        asyncssh.SFTPAttrs(type=FILEXFER_TYPE_DIRECTORY)
        if path in (remote_root, "/var/deploy")
        else asyncssh.SFTPAttrs(type=FILEXFER_TYPE_REGULAR, size=len(payload))
    )
    ok_pull = await project.download_file(
        "/var/deploy/pkg.bin", str(tmp_path / "deploy.bin")
    )
    assert ok_pull["path"] == "/var/deploy/pkg.bin"
    ok_push = await project.upload_file(str(src), "/var/deploy/pkg.bin")
    assert ok_push["path"] == "/var/deploy/pkg.bin"

    for forbidden in ("/etc/pkg.bin", "/var/deploy"):
        with pytest.raises(GhosthandError) as err:
            await project.upload_file(str(src), forbidden)
        assert err.value.error_code == "PATH_OUTSIDE_ROOT"

    # Escape symlink + missing subdir + expected_sha256 in upload_file raises PATH_OUTSIDE_ROOT (not SHA256_CONFLICT).
    async def escape_realpath(path: str) -> str:
        if path in (remote_root, "/var/deploy"):
            return path
        if path == "/var/deploy/escape":
            return "/outside"
        raise asyncssh.SFTPNoSuchFile(path)

    sftp.realpath.side_effect = escape_realpath
    with pytest.raises(GhosthandError) as escape_err:
        await project.upload_file(
            str(src),
            "/var/deploy/escape/missing_sub/pkg.bin",
            expected_sha256="a" * 64,
        )
    assert escape_err.value.error_code == "PATH_OUTSIDE_ROOT"


async def test_upload_file_explicit_mode_remote_sha256_and_progress_events(
    remote, mock_files, remote_root, tmp_path, monkeypatch
):
    from ghosthand import events

    project, connect, connection, sftp = remote
    src = tmp_path / "app.bin"
    payload = _make_binary_payload(600 * 1024)
    src.write_bytes(payload)

    # Invalid mode rejected before connecting.
    for bad_mode in (-1, 0o10000, True, "0644"):
        with pytest.raises(GhosthandError) as err:
            await project.upload_file(str(src), "app.bin", mode=bad_mode)  # type: ignore[arg-type]
        assert err.value.error_code == "INVALID_ARGUMENT"
    connect.assert_not_awaited()

    # New file with explicit mode applies 0o755 instead of default 0o644.
    mock_files(sftp)
    sftp.lstat.side_effect = asyncssh.SFTPNoSuchFile("missing")
    await project.upload_file(str(src), "tool", mode=0o755)
    temp_new = sftp.rename.call_args.args[0]
    sftp.chmod.assert_awaited_once_with(temp_new, 0o755)

    # Existing file with explicit mode overrides existing permissions AND uses remote sha256 fast path.
    sftp.chmod.reset_mock()
    sftp.lstat.side_effect = None
    sftp.lstat.return_value = asyncssh.SFTPAttrs(
        type=FILEXFER_TYPE_REGULAR, permissions=0o600
    )
    old_digest = sha256(b"remote-existing").hexdigest()
    connection.run = AsyncMock(
        return_value=SimpleNamespace(
            exit_status=0, stdout=f"{old_digest}  {remote_root}/tool\n"
        )
    )
    sftp_events, _ = mock_files(sftp, b"should-not-be-read")
    monkeypatch.setattr("ghosthand.remote_files._PROGRESS_INTERVAL_SECONDS", 0.0)
    seen: list[dict[str, object]] = []
    with events.event_sink(seen.append):
        res = await project.upload_file(
            str(src), "tool", expected_sha256=old_digest, mode=0o750
        )
    assert res["atomic_method"] == "posix_rename"
    connection.run.assert_awaited_once()
    # SFTP open was only called for writing the temp file, NOT reading the existing remote file!
    assert [call.args[1] for call in sftp_events.open.call_args_list] == ["xb"]
    temp_upd = sftp.posix_rename.call_args.args[0]
    sftp.chmod.assert_awaited_once_with(temp_upd, 0o750)
    assert any(
        ev.get("event") == "transfer_progress"
        and ev.get("op") == "push"
        and ev.get("total_bytes") == len(payload)
        for ev in seen
    )

    # Download also emits throttled transfer_progress events.
    dl_events: list[dict[str, object]] = []
    mock_files(sftp, payload)
    dest = tmp_path / "downloaded.bin"
    with events.event_sink(dl_events.append):
        await project.download_file("bin/tool", str(dest))
    assert any(
        ev.get("event") == "transfer_progress"
        and ev.get("op") == "pull"
        and ev.get("total_bytes") == len(payload)
        for ev in dl_events
    )


async def test_sftp_sliding_window_pipelined_upload_concurrency_and_cleanup(
    remote, remote_root, tmp_path, monkeypatch
):
    from ghosthand import events, remote_files
    from ghosthand.wsl_backend import _WSLRemoteFile

    # Capability check enables pipelining for real AsyncSSH SFTPClientFile and explicit test doubles,
    # while keeping plain mocks and WSL file handles on the sequential loop.
    sftp_spec = object.__new__(asyncssh.SFTPClientFile)
    assert remote_files._supports_offset_pipeline(sftp_spec) is True
    assert remote_files._supports_offset_pipeline(SimpleNamespace()) is False
    assert (
        remote_files._supports_offset_pipeline(
            _WSLRemoteFile(cast(WSLFileClient, SimpleNamespace()), 1)
        )
        is False
    )

    project, _, _, sftp = remote
    chunk_size = remote_files._SFTP_READ_SIZE
    payload = _make_binary_payload(chunk_size * 10 + 1337)
    src = tmp_path / "pipelined_push.bin"
    src.write_bytes(payload)

    remote_buf = bytearray()
    active_writes = 0
    max_active_writes = 0
    offsets_seen: list[int] = []
    file_closed = False

    class _PipelinedWriter:
        _supports_offset_pipeline = True

        async def write(self, data: bytes, *, offset: int) -> int:
            nonlocal active_writes, max_active_writes
            assert not file_closed
            offsets_seen.append(offset)
            active_writes += 1
            max_active_writes = max(max_active_writes, active_writes)
            try:
                # Reverse completion delay so chunks finish out of order over the SFTP channel.
                chunk_idx = offset // chunk_size
                await asyncio.sleep(0.005 * (10 - (chunk_idx % 6)))
                end = offset + len(data)
                if len(remote_buf) < end:
                    remote_buf.extend(b"\x00" * (end - len(remote_buf)))
                remote_buf[offset:end] = data
                return len(data)
            finally:
                active_writes -= 1

    @asynccontextmanager
    async def open_pipelined(_path, _mode, **_kwargs):
        nonlocal file_closed
        file_closed = False
        try:
            yield _PipelinedWriter()
        finally:
            assert active_writes == 0
            file_closed = True

    sftp.lstat.side_effect = asyncssh.SFTPNoSuchFile("new")
    sftp.open.side_effect = open_pipelined
    monkeypatch.setattr("ghosthand.remote_files._PROGRESS_INTERVAL_SECONDS", 0.0)
    progress_events: list[dict[str, object]] = []
    with events.event_sink(progress_events.append):
        res = await project.upload_file(str(src), "artifacts/big.bin")

    assert res["path"] == f"{remote_root}/artifacts/big.bin"
    assert res["bytes_transferred"] == len(payload)
    assert res["sha256"] == sha256(payload).hexdigest()
    assert bytes(remote_buf) == payload
    assert 1 < max_active_writes <= remote_files._SFTP_PIPELINE_CONCURRENCY
    assert max_active_writes == remote_files._SFTP_PIPELINE_CONCURRENCY
    assert offsets_seen == list(range(0, len(payload), chunk_size))
    assert any(
        ev.get("event") == "transfer_progress" and ev.get("op") == "push"
        for ev in progress_events
    )

    # Short write on one pipelined chunk cancels sibling tasks cleanly before closing SFTP file and removing .tmp.
    sibling_cancelled = 0
    in_flight_now = 0

    class _ShortWritePipelined:
        _supports_offset_pipeline = True

        async def write(self, data: bytes, *, offset: int) -> int:
            nonlocal sibling_cancelled, in_flight_now
            in_flight_now += 1
            try:
                if offset == chunk_size * 2:
                    await asyncio.sleep(0.005)
                    return len(data) - 1
                await asyncio.sleep(1.0)
                return len(data)
            except asyncio.CancelledError:
                sibling_cancelled += 1
                raise
            finally:
                in_flight_now -= 1

    @asynccontextmanager
    async def open_short(_path, _mode, **_kwargs):
        try:
            yield _ShortWritePipelined()
        finally:
            assert in_flight_now == 0

    sftp.open.side_effect = open_short
    sftp.remove.reset_mock()
    sftp.rename.reset_mock()
    with pytest.raises(GhosthandError, match="Incomplete SFTP write") as short_err:
        await project.upload_file(str(src), "artifacts/short.bin")
    assert short_err.value.error_code == "IO_ERROR"
    assert sibling_cancelled > 0
    sftp.remove.assert_awaited_once()
    sftp.rename.assert_not_awaited()

    # External CancelScope cancellation drains all in-flight tasks before closing handle and removing .tmp.
    window_full = asyncio.Event()
    active_cancel = 0

    class _HangingPipelinedWriter:
        _supports_offset_pipeline = True

        async def write(self, _data: bytes, *, offset: int) -> int:
            _ = offset
            nonlocal active_cancel
            active_cancel += 1
            if active_cancel == remote_files._SFTP_PIPELINE_CONCURRENCY:
                window_full.set()
            try:
                await asyncio.Future()
                return 0
            finally:
                active_cancel -= 1

    @asynccontextmanager
    async def open_hanging(_path, _mode, **_kwargs):
        try:
            yield _HangingPipelinedWriter()
        finally:
            assert active_cancel == 0

    sftp.open.side_effect = open_hanging
    sftp.remove.reset_mock()
    scope = anyio.CancelScope()

    async def _run_cancelled_push() -> None:
        with scope:
            await project.upload_file(str(src), "artifacts/cancel.bin")

    push_task = asyncio.create_task(_run_cancelled_push())
    await asyncio.wait_for(window_full.wait(), 2)
    scope.cancel()
    await push_task
    assert active_cancel == 0
    sftp.remove.assert_awaited_once()


async def test_sftp_sliding_window_pipelined_download_order_size_changes_and_cancel(
    remote, tmp_path, monkeypatch
):
    from ghosthand import events, remote_files

    project, _, _, sftp = remote
    chunk_size = remote_files._SFTP_READ_SIZE
    payload = _make_binary_payload(chunk_size * 10 + 4321)

    active_reads = 0
    max_active_reads = 0

    class _PipelinedReader:
        _supports_offset_pipeline = True

        def __init__(self, source: bytearray | bytes, *, max_packet: int | None = None):
            self._source = source
            self._max_packet = max_packet

        async def read(self, size: int, *, offset: int) -> bytes:
            nonlocal active_reads, max_active_reads
            active_reads += 1
            max_active_reads = max(max_active_reads, active_reads)
            try:
                chunk_idx = offset // chunk_size
                await asyncio.sleep(0.004 * (6 - (chunk_idx % 6)))
                take = min(size, self._max_packet) if self._max_packet else size
                return bytes(self._source[offset : offset + take])
            finally:
                active_reads -= 1

    # 1. Out-of-order SFTP reads are written strictly in offset order with bounded window = 6.
    @asynccontextmanager
    async def open_normal(_path, _mode):
        try:
            yield _PipelinedReader(payload)
        finally:
            assert active_reads == 0

    sftp.stat.return_value = asyncssh.SFTPAttrs(
        type=FILEXFER_TYPE_REGULAR, size=len(payload)
    )
    sftp.open.side_effect = open_normal
    monkeypatch.setattr("ghosthand.remote_files._PROGRESS_INTERVAL_SECONDS", 0.0)
    dl_events: list[dict[str, object]] = []
    dest1 = tmp_path / "pulled_normal.bin"
    with events.event_sink(dl_events.append):
        res1 = await project.download_file("big.bin", str(dest1))
    assert res1["bytes_transferred"] == len(payload)
    assert res1["sha256"] == sha256(payload).hexdigest()
    assert dest1.read_bytes() == payload
    assert max_active_reads == remote_files._SFTP_PIPELINE_CONCURRENCY
    assert any(
        ev.get("event") == "transfer_progress" and ev.get("op") == "pull"
        for ev in dl_events
    )

    # 2. Partial SFTP short reads (64 KiB packets for 256 KiB requests) refill each range without data loss.
    @asynccontextmanager
    async def open_short_packets(_path, _mode):
        yield _PipelinedReader(payload, max_packet=64 * 1024)

    sftp.open.side_effect = open_short_packets
    dest_short = tmp_path / "pulled_short_packets.bin"
    res_short = await project.download_file("big.bin", str(dest_short))
    assert res_short["bytes_transferred"] == len(payload)
    assert res_short["sha256"] == sha256(payload).hexdigest()
    assert dest_short.read_bytes() == payload

    # 3. Remote file shrinking mid-transfer stops cleanly at new EOF and cancels tail tasks.
    shrunk_payload = payload[: chunk_size + 12345]

    @asynccontextmanager
    async def open_shrunk(_path, _mode):
        try:
            yield _PipelinedReader(shrunk_payload)
        finally:
            assert active_reads == 0

    sftp.stat.return_value = asyncssh.SFTPAttrs(
        type=FILEXFER_TYPE_REGULAR, size=len(payload)
    )
    sftp.open.side_effect = open_shrunk
    dest_shrunk = tmp_path / "pulled_shrunk.bin"
    res_shrunk = await project.download_file("big.bin", str(dest_shrunk))
    assert res_shrunk["bytes_transferred"] == len(shrunk_payload)
    assert res_shrunk["sha256"] == sha256(shrunk_payload).hexdigest()
    assert dest_shrunk.read_bytes() == shrunk_payload

    # 4. Remote file growing mid-transfer drains trailing bytes beyond initial attrs.size.
    initial_size = chunk_size * 3
    grown_payload = payload[: initial_size + chunk_size + 777]

    @asynccontextmanager
    async def open_grown(_path, _mode):
        yield _PipelinedReader(grown_payload)

    sftp.stat.return_value = asyncssh.SFTPAttrs(
        type=FILEXFER_TYPE_REGULAR, size=initial_size
    )
    sftp.open.side_effect = open_grown
    dest_grown = tmp_path / "pulled_grown.bin"
    res_grown = await project.download_file("big.bin", str(dest_grown))
    assert res_grown["bytes_transferred"] == len(grown_payload)
    assert res_grown["sha256"] == sha256(grown_payload).hexdigest()
    assert dest_grown.read_bytes() == grown_payload

    # 5. Cancellation during pipelined download cancels all 6 pending reads and cleans local temp file.
    reads_ready = asyncio.Event()
    in_flight_reads = 0

    class _HangingReader:
        _supports_offset_pipeline = True

        async def read(self, _size: int, *, offset: int) -> bytes:
            _ = offset
            nonlocal in_flight_reads
            in_flight_reads += 1
            if in_flight_reads == remote_files._SFTP_PIPELINE_CONCURRENCY:
                reads_ready.set()
            try:
                await asyncio.Future()
                return b""
            finally:
                in_flight_reads -= 1

    @asynccontextmanager
    async def open_hanging_read(_path, _mode):
        try:
            yield _HangingReader()
        finally:
            assert in_flight_reads == 0

    sftp.stat.return_value = asyncssh.SFTPAttrs(
        type=FILEXFER_TYPE_REGULAR, size=len(payload)
    )
    sftp.open.side_effect = open_hanging_read
    dest_cancel = tmp_path / "pulled_cancel.bin"
    pull_task = asyncio.create_task(project.download_file("big.bin", str(dest_cancel)))
    await asyncio.wait_for(reads_ready.wait(), 2)
    pull_task.cancel()
    with pytest.raises(asyncio.CancelledError):
        await pull_task
    assert in_flight_reads == 0
    assert not dest_cancel.exists()
    assert list(tmp_path.glob(".ghosthand-pull-*.tmp")) == []
