# pyright: standard
import asyncio
import os
import sys
from dataclasses import replace
from hashlib import sha256
from pathlib import Path, PurePosixPath
from types import SimpleNamespace
from typing import cast
from unittest.mock import AsyncMock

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


async def test_stat_regular_file_fast_sha256_and_no_sha256(
    remote, mock_files, remote_root
):
    project, _, connection, sftp = remote
    payload = b"hello remote stat\n"
    expected_hash = sha256(payload).hexdigest()
    events, _ = mock_files(sftp, payload)
    sftp.lstat.return_value = asyncssh.SFTPAttrs(
        type=FILEXFER_TYPE_REGULAR,
        size=len(payload),
        permissions=0o100644,
        uid=1000,
        gid=2000,
        mtime=1700000100,
    )

    # 1. Backwards-compatible fast path: plain sha256sum output without owner markers skips SFTP open
    # and does not poison the owner cache with None.
    connection.run = AsyncMock(
        return_value=SimpleNamespace(
            exit_status=0,
            stdout=f"\\{expected_hash}  {remote_root}/app.txt\n",
        )
    )
    res = await project.ssh_stat("app.txt")
    assert res["path"] == f"{remote_root}/app.txt"
    assert res["type"] == "file"
    assert res["size"] == len(payload)
    assert res["permissions"] == 0o644
    assert res["mode"] == "0644"
    assert res["uid"] == 1000
    assert res["gid"] == 2000
    assert res["user"] is None
    assert res["group"] is None
    assert res["mtime"] == 1700000100
    assert res["sha256"] == expected_hash
    assert "symlink_target" not in res
    connection.run.assert_awaited_once()
    events.open.assert_not_called()

    # 2. Fallback path: when connection.run fails or returns invalid output, falls back to SFTP streaming
    # and still does not poison the owner cache.
    connection.run.reset_mock()
    connection.run.return_value = SimpleNamespace(exit_status=127, stdout="not-a-hash")
    res_fallback = await project.ssh_stat("app.txt")
    assert res_fallback["sha256"] == expected_hash
    assert res_fallback["user"] is None
    assert res_fallback["group"] is None
    events.open.assert_called_once_with(f"{remote_root}/app.txt", "rb")

    # 3. Combined single-RTT probe resolves sha256 + user + group together and populates connection cache.
    connection.run.reset_mock()
    events.open.reset_mock()
    connection.run.return_value = SimpleNamespace(
        exit_status=0,
        stdout=f"GH_USER=staticsites\nGH_GROUP=www-data\n{expected_hash}  {remote_root}/app.txt\n",
    )
    res_combined = await project.ssh_stat("app.txt")
    assert res_combined["sha256"] == expected_hash
    assert res_combined["user"] == "staticsites"
    assert res_combined["group"] == "www-data"
    connection.run.assert_awaited_once()
    events.open.assert_not_called()

    # 4. include_sha256=False with cached uid/gid skips both remote command and SFTP open.
    connection.run.reset_mock()
    events.open.reset_mock()
    res_no_hash = await project.ssh_stat("app.txt", include_sha256=False)
    assert res_no_hash["sha256"] is None
    assert res_no_hash["size"] == len(payload)
    assert res_no_hash["user"] == "staticsites"
    assert res_no_hash["group"] == "www-data"
    connection.run.assert_not_awaited()
    events.open.assert_not_called()


async def test_stat_directory_skips_sha256(remote, remote_root):
    project, _, connection, sftp = remote
    connection.run = AsyncMock(
        return_value=SimpleNamespace(
            exit_status=0,
            stdout="GH_USER=root\nGH_GROUP=wheel\n",
        )
    )
    sftp.lstat.return_value = asyncssh.SFTPAttrs(
        type=FILEXFER_TYPE_DIRECTORY,
        size=4096,
        permissions=0o40755,
        uid=0,
        gid=0,
        mtime=1700000200,
    )
    res = await project.ssh_stat(".")
    assert res["path"] == remote_root
    assert res["type"] == "directory"
    assert res["mode"] == "0755"
    assert res["user"] == "root"
    assert res["group"] == "wheel"
    assert res["sha256"] is None
    connection.run.assert_awaited_once()
    assert "sha256" not in connection.run.call_args.args[0]
    sftp.open.assert_not_called()

    # Repeated stat for the same uid/gid uses the per-connection cache with zero remote probes.
    connection.run.reset_mock()
    cached = await project.ssh_stat(".")
    assert cached["user"] == "root"
    assert cached["group"] == "wheel"
    assert cached["sha256"] is None
    connection.run.assert_not_awaited()
    sftp.open.assert_not_called()


async def test_stat_symlinks_in_root_dangling_and_escape_blocked(
    remote, remote_root
):
    project, _, connection, sftp = remote
    connection.run = AsyncMock(
        return_value=SimpleNamespace(
            exit_status=0,
            stdout="GH_USER=developer\nGH_GROUP=staff\n",
        )
    )
    sftp.readlink = AsyncMock()

    # 1. Valid in-root symlink reports type="symlink", symlink_target, target_type, sha256=None, and resolves owner.
    sftp.realpath.side_effect = {
        remote_root: remote_root,
        f"{remote_root}/link": f"{remote_root}/real.txt",
    }.__getitem__
    sftp.lstat.return_value = asyncssh.SFTPAttrs(
        type=FILEXFER_TYPE_SYMLINK,
        size=8,
        permissions=0o120777,
        uid=1000,
        gid=1000,
        mtime=1700000300,
    )
    sftp.stat.return_value = asyncssh.SFTPAttrs(
        type=FILEXFER_TYPE_REGULAR, size=999
    )
    sftp.readlink.return_value = "real.txt"

    res = await project.ssh_stat("link")
    assert res["path"] == f"{remote_root}/link"
    assert res["type"] == "symlink"
    assert res["symlink_target"] == "real.txt"
    assert res["target_type"] == "file"
    assert res["user"] == "developer"
    assert res["group"] == "staff"
    assert res["sha256"] is None
    connection.run.assert_awaited_once()
    assert "sha256" not in connection.run.call_args.args[0]
    sftp.open.assert_not_called()

    # 2. Dangling in-root symlink with cached uid/gid returns target_type=None, sha256=None, and zero probes.
    connection.run.reset_mock()

    async def dangling_realpath(path: str) -> str:
        if path == remote_root:
            return remote_root
        raise asyncssh.SFTPNoSuchFile(path)

    sftp.realpath.side_effect = dangling_realpath
    sftp.readlink.return_value = "missing.txt"
    dangling = await project.ssh_stat("dangling")
    assert dangling["type"] == "symlink"
    assert dangling["symlink_target"] == "missing.txt"
    assert dangling["target_type"] is None
    assert dangling["user"] == "developer"
    assert dangling["group"] == "staff"
    assert dangling["sha256"] is None
    connection.run.assert_not_awaited()

    # Use uncached uid/gid on escaping symlinks to prove authorization blocks BEFORE any connection.run probe.
    sftp.lstat.return_value = asyncssh.SFTPAttrs(
        type=FILEXFER_TYPE_SYMLINK,
        size=11,
        permissions=0o120777,
        uid=999,
        gid=998,
        mtime=1700000300,
    )

    # 3. Dangling symlink pointing outside root is blocked with PATH_OUTSIDE_ROOT before any probe.
    sftp.readlink.return_value = "/etc/shadow"
    with pytest.raises(GhosthandError) as dangling_esc:
        await project.ssh_stat("dangling_escape")
    assert dangling_esc.value.error_code == "PATH_OUTSIDE_ROOT"
    connection.run.assert_not_awaited()

    # 4. Symlink resolving outside root is strictly blocked under relative path and restrict_to_root=True.
    project.settings = replace(project.settings, restrict_to_root=True)
    sftp.realpath.side_effect = {
        remote_root: remote_root,
        f"{remote_root}/escape": "/etc/passwd",
    }.__getitem__
    sftp.stat.reset_mock()
    sftp.readlink.reset_mock()
    with pytest.raises(GhosthandError) as esc:
        await project.ssh_stat("escape")
    assert esc.value.error_code == "PATH_OUTSIDE_ROOT"
    sftp.stat.assert_not_awaited()
    sftp.readlink.assert_not_awaited()
    sftp.open.assert_not_called()
    connection.run.assert_not_awaited()

    # Absolute path outside root is blocked pre-flight when restrict_to_root=True.
    with pytest.raises(GhosthandError) as abs_blocked:
        await project.ssh_stat("/etc/passwd")
    assert abs_blocked.value.error_code == "PATH_OUTSIDE_ROOT"
    connection.run.assert_not_awaited()


async def test_stat_readonly_roots_and_unrestricted_absolute(
    remote, mock_files, remote_root
):
    project, _, _, sftp = remote
    project.settings = replace(
        project.settings, readonly_roots=(PurePosixPath("/var/log"),)
    )
    realpaths = {
        remote_root: remote_root,
        "/var": "/var",
        "/var/log": "/mnt/logs",
        "/mnt/logs": "/mnt/logs",
        "/mnt/logs/app.log": "/mnt/logs/app.log",
        "/etc": "/etc",
        "/etc/passwd": "/etc/passwd",
    }
    sftp.realpath.side_effect = realpaths.__getitem__
    body = b"log line\n"
    mock_files(sftp, body)

    # Allowlisted root itself (even when symlinked to /mnt/logs).
    sftp.lstat.return_value = asyncssh.SFTPAttrs(
        type=FILEXFER_TYPE_DIRECTORY, permissions=0o755
    )
    root_res = await project.ssh_stat("/var/log")
    assert root_res["path"] == "/mnt/logs"
    assert root_res["type"] == "directory"

    # File inside allowlisted root succeeds.
    sftp.lstat.return_value = asyncssh.SFTPAttrs(
        type=FILEXFER_TYPE_REGULAR, size=len(body), permissions=0o640
    )
    file_res = await project.ssh_stat("/var/log/app.log")
    assert file_res["path"] == "/mnt/logs/app.log"
    assert file_res["sha256"] == sha256(body).hexdigest()

    # Path outside allowlisted roots is rejected.
    with pytest.raises(GhosthandError) as denied:
        await project.ssh_stat("/etc/passwd")
    assert denied.value.error_code == "PATH_OUTSIDE_ROOT"


async def test_stat_wsl_fs_roundtrip(tmp_path, monkeypatch):
    remote_dir = tmp_path / "wsl_root"
    remote_dir.mkdir()
    sample = remote_dir / "data.bin"
    payload = b"\x00hello-wsl-stat\xff"
    sample.write_bytes(payload)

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

    from test_transfer import _PosixMountedFileClient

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
    monkeypatch.setattr(
        "ghosthand.project.os", SimpleNamespace(name="nt", environ=os.environ)
    )
    monkeypatch.setattr(
        "ghosthand.project.open_wsl_session",
        AsyncMock(return_value=(conn, mounted, PurePosixPath("/root"))),
    )
    project = SSHProject(Settings("", "", PurePosixPath("/root"), "", wsl_distro="*"))
    try:
        res = await project.ssh_stat("data.bin")
        assert res["path"] == "/root/data.bin"
        assert res["type"] == "file"
        assert res["size"] == len(payload)
        assert res["user"] is None if os.name == "nt" else isinstance(res["user"], (str, type(None)))
        assert res["group"] is None if os.name == "nt" else isinstance(res["group"], (str, type(None)))
        assert isinstance(res["mtime"], float)
        assert res["sha256"] == sha256(payload).hexdigest()
    finally:
        await project.close()


async def test_stat_owner_attrs_unmapped_cache_and_wsl_posix_resolution(
    remote, mock_files, remote_root, monkeypatch
):
    from ghosthand import remote_files, wsl_backend

    # Verify all POSIX probe scripts avoid single quotes, '!', and newlines for shell-agnostic shlex.quote.
    for script in (
        remote_files._REMOTE_SHA256_SCRIPT,
        remote_files._REMOTE_OWNER_ONLY_SCRIPT,
        remote_files._REMOTE_STAT_SHA256_OWNER_SCRIPT,
    ):
        assert "'" not in script
        assert "!" not in script
        assert "\n" not in script

    project, _, connection, sftp = remote
    body = b"sftp4 payload\n"
    mock_files(sftp, body)

    # 1. SFTP v4+ attrs carrying owner/group directly skip remote owner lookup completely.
    connection.run = AsyncMock()
    sftp.lstat.return_value = asyncssh.SFTPAttrs(
        type=FILEXFER_TYPE_REGULAR,
        size=len(body),
        permissions=0o100640,
        uid=995,
        gid=994,
        owner="staticsites",
        group="staticsites",
        mtime=1700000400,
    )
    direct = await project.ssh_stat("v4.txt", include_sha256=False)
    assert direct["uid"] == 995
    assert direct["gid"] == 994
    assert direct["user"] == "staticsites"
    assert direct["group"] == "staticsites"
    connection.run.assert_not_awaited()

    # 2. Unmapped numeric uid/gid (exit_status=0, empty GH_USER=/GH_GROUP=) resolves to None and caches None.
    sftp.lstat.return_value = asyncssh.SFTPAttrs(
        type=FILEXFER_TYPE_REGULAR,
        size=len(body),
        permissions=0o100640,
        uid=65534,
        gid=65533,
        mtime=1700000400,
    )
    connection.run = AsyncMock(
        return_value=SimpleNamespace(
            exit_status=0,
            stdout="GH_USER=\nGH_GROUP=\n",
        )
    )
    unmapped1 = await project.ssh_stat("orphan.txt", include_sha256=False)
    assert unmapped1["user"] is None
    assert unmapped1["group"] is None
    connection.run.assert_awaited_once()

    connection.run.reset_mock()
    unmapped2 = await project.ssh_stat("orphan.txt", include_sha256=False)
    assert unmapped2["user"] is None
    assert unmapped2["group"] is None
    connection.run.assert_not_awaited()

    # 3. Non-numeric / negative / bool uid/gid never trigger a remote shell probe, and transient probe errors never break stat.
    sftp.lstat.return_value = SimpleNamespace(
        type=FILEXFER_TYPE_DIRECTORY,
        size=4096,
        permissions=0o755,
        uid=True,
        gid=-1,
        mtime=1700000400,
    )
    weird = await project.ssh_stat("dir_bad_ugid", include_sha256=False)
    assert weird["user"] is None
    assert weird["group"] is None
    connection.run.assert_not_awaited()

    sftp.lstat.return_value = asyncssh.SFTPAttrs(
        type=FILEXFER_TYPE_DIRECTORY,
        size=4096,
        permissions=0o755,
        uid=4242,
        gid=4243,
        mtime=1700000400,
    )
    connection.run.side_effect = OSError("probe channel rejected")
    degraded = await project.ssh_stat("dir_err", include_sha256=False)
    assert degraded["uid"] == 4242
    assert degraded["gid"] == 4243
    assert degraded["user"] is None
    assert degraded["group"] is None

    # 4. WSL _stat_info on POSIX resolves pwd/grp in-process (catching KeyError -> None) and populates WSLFileAttrs.
    monkeypatch.setattr(wsl_fs, "os", SimpleNamespace(name="posix"))
    monkeypatch.setattr(
        wsl_fs,
        "pwd",
        SimpleNamespace(
            getpwuid=lambda u: (
                SimpleNamespace(pw_name="wsl_alice")
                if u == 1001
                else (_ for _ in ()).throw(KeyError(u))
            )
        ),
    )
    monkeypatch.setattr(
        wsl_fs,
        "grp",
        SimpleNamespace(
            getgrgid=lambda g: (
                SimpleNamespace(gr_name="wsl_devs")
                if g == 1002
                else (_ for _ in ()).throw(KeyError(g))
            )
        ),
    )
    fake_st = SimpleNamespace(
        st_mode=0o100644,
        st_size=128,
        st_mtime=1700000500.0,
        st_uid=1001,
        st_gid=1002,
    )
    meta = wsl_fs._stat_info(cast(os.stat_result, fake_st))
    assert meta["uid"] == 1001 and meta["user"] == "wsl_alice"
    assert meta["gid"] == 1002 and meta["group"] == "wsl_devs"
    wsl_attrs = wsl_backend._attrs(meta)
    assert wsl_attrs.user == "wsl_alice" and wsl_attrs.group == "wsl_devs"

    unmapped_st = SimpleNamespace(
        st_mode=0o100644,
        st_size=128,
        st_mtime=1700000500.0,
        st_uid=9999,
        st_gid=9998,
    )
    unmapped_meta = wsl_fs._stat_info(cast(os.stat_result, unmapped_st))
    assert unmapped_meta["user"] is None and unmapped_meta["group"] is None
    unmapped_attrs = wsl_backend._attrs(unmapped_meta)
    assert unmapped_attrs.user is None and unmapped_attrs.group is None

    # L3: _stat_info(..., include_names=False) skips pwd/grp lookups (used by scandir).
    lookup_calls = 0

    def _counting_pw(u):
        nonlocal lookup_calls
        lookup_calls += 1
        return SimpleNamespace(pw_name="wsl_alice")

    monkeypatch.setattr(wsl_fs, "pwd", SimpleNamespace(getpwuid=_counting_pw))
    scandir_meta = wsl_fs._stat_info(cast(os.stat_result, fake_st), include_names=False)
    assert lookup_calls == 0
    assert "user" not in scandir_meta and "group" not in scandir_meta


async def test_stat_owner_parser_rejects_multiline_spoofed_markers(
    remote, remote_root
):
    project, _, connection, sftp = remote
    payload = b"hello\n"
    expected_hash = sha256(payload).hexdigest()
    sftp.lstat.return_value = asyncssh.SFTPAttrs(
        type=FILEXFER_TYPE_REGULAR,
        size=len(payload),
        permissions=0o100644,
        uid=7001,
        gid=7002,
        mtime=1700000100,
    )
    # M4: Trailing spoofed GH_USER= after digest line must not overwrite or poison owner cache.
    connection.run = AsyncMock(
        return_value=SimpleNamespace(
            exit_status=0,
            stdout=f"GH_USER=realuser\nGH_GROUP=realgrp\n{expected_hash}  -\nGH_USER=spoofed\n",
        )
    )
    res = await project.ssh_stat("tricky.txt")
    assert res["sha256"] == expected_hash
    assert res["user"] is None
    assert res["group"] is None

    # Subsequent lookup must NOT see poisoned "spoofed" value from cache.
    connection.run.return_value = SimpleNamespace(
        exit_status=0,
        stdout="GH_USER=realuser\nGH_GROUP=realgrp\n",
    )
    res2 = await project.ssh_stat("tricky.txt", include_sha256=False)
    assert res2["user"] == "realuser"
    assert res2["group"] == "realgrp"


async def test_stat_combined_probe_without_digest_caches_owner_and_falls_back_to_sftp_sha256(
    remote, mock_files, remote_root
):
    project, _, connection, sftp = remote
    payload = b"minimal host without sha256sum/shasum/python3\n"
    expected_hash = sha256(payload).hexdigest()
    events, _ = mock_files(sftp, payload)
    sftp.lstat.return_value = asyncssh.SFTPAttrs(
        type=FILEXFER_TYPE_REGULAR,
        size=len(payload),
        permissions=0o100644,
        uid=8101,
        gid=8102,
        mtime=1700000600,
    )
    # Combined probe prints only GH_USER/GH_GROUP and no digest line.
    connection.run = AsyncMock(
        return_value=SimpleNamespace(
            exit_status=0,
            stdout="GH_USER=busyuser\nGH_GROUP=busygrp\n",
        )
    )

    res = await project.ssh_stat("minimal.txt", include_sha256=True)
    assert res["user"] == "busyuser"
    assert res["group"] == "busygrp"
    assert res["sha256"] == expected_hash
    connection.run.assert_awaited_once()
    events.open.assert_called_once_with(f"{remote_root}/minimal.txt", "rb")

    # Owner names resolved by the combined probe stay cached on the connection.
    connection.run.reset_mock()
    events.open.reset_mock()
    cached = await project.ssh_stat("minimal.txt", include_sha256=False)
    assert cached["user"] == "busyuser"
    assert cached["group"] == "busygrp"
    assert cached["sha256"] is None
    connection.run.assert_not_awaited()
    events.open.assert_not_called()


async def test_stat_include_sha256_oserror_falls_back_to_sftp_streaming(
    remote, mock_files, remote_root
):
    project, _, connection, sftp = remote
    payload = b"fallback after probe OSError\n"
    expected_hash = sha256(payload).hexdigest()
    events, _ = mock_files(sftp, payload)
    sftp.lstat.return_value = asyncssh.SFTPAttrs(
        type=FILEXFER_TYPE_REGULAR,
        size=len(payload),
        permissions=0o100600,
        uid=8201,
        gid=8202,
        mtime=1700000700,
    )
    connection.run = AsyncMock(side_effect=OSError("exec channel unavailable"))

    res = await project.ssh_stat("fallback.txt", include_sha256=True)
    assert res["sha256"] == expected_hash
    assert res["user"] is None
    assert res["group"] is None
    connection.run.assert_awaited_once()
    events.open.assert_called_once_with(f"{remote_root}/fallback.txt", "rb")

