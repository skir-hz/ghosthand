# pyright: standard
import asyncio
from contextlib import asynccontextmanager
from hashlib import sha256
from pathlib import PurePosixPath
from unittest.mock import Mock

import anyio
import asyncssh
import pytest
from asyncssh.constants import (
    FILEXFER_TYPE_DIRECTORY,
    FILEXFER_TYPE_REGULAR,
    FILEXFER_TYPE_SYMLINK,
)

from ghosthand.errors import GhosthandError
from ghosthand.settings import OUTPUT_LIMIT


@pytest.mark.parametrize(
    ("path", "expected_code"),
    [
        ("../private", "PATH_OUTSIDE_ROOT"),
        ("inside/../../private", "PATH_OUTSIDE_ROOT"),
        ("/etc/../passwd", "PATH_OUTSIDE_ROOT"),
        ("sub\\file", "INVALID_ARGUMENT"),
        ("\0", "INVALID_ARGUMENT"),
        ("", "INVALID_ARGUMENT"),
    ],
)
async def test_all_tools_reject_unsafe_relative_paths(remote, path, expected_code):
    project, connect, _, _ = remote
    for call in (
        project.ssh_exec("true", cwd=path),
        project.ssh_search("needle", sub_path=path),
        project.ssh_ls(path),
        project.ssh_read_file(path),
        project.ssh_write_file(path, "text"),
    ):
        with pytest.raises(GhosthandError) as err:
            await call
        assert err.value.error_code == expected_code
    connect.assert_not_called()


async def test_strict_restrict_to_root_blocks_all_absolute_paths_before_connect(
    remote, remote_root
):
    from dataclasses import replace

    project, connect, _, _ = remote
    project.sudo_enabled = True
    project.settings = replace(project.settings, restrict_to_root=True)
    for abs_path in ("/etc/passwd", f"{remote_root}/README.md"):
        for call in (
            project.ssh_exec("true", cwd=abs_path),
            project.ssh_search("needle", sub_path=abs_path),
            project.ssh_ls(abs_path),
            project.ssh_read_file(abs_path),
            project.ssh_write_file(abs_path, "text"),
            project.ssh_patch_file(
                abs_path, [{"old_text": "a", "new_text": "b"}], "0" * 64
            ),
            project.ssh_job_start("true", cwd=abs_path),
            project.ssh_sudo_exec(["/usr/bin/id"], cwd=abs_path),
        ):
            with pytest.raises(GhosthandError) as err:
                await call
            assert err.value.error_code == "PATH_OUTSIDE_ROOT"
    connect.assert_not_called()


async def test_canonical_root_blocks_symlink_and_prefix_escape(remote, remote_root):
    project, _, connection, sftp = remote
    resolved = {
        remote_root: "/canonical/project",
        "/canonical/project/jump": "/canonical/project-other",
        "/canonical/project/ok": "/canonical/project/sub",
    }
    sftp.realpath.side_effect = resolved.__getitem__
    await project.ssh_exec("true", cwd="ok")
    import shlex

    tokens = shlex.split(connection.create_process.call_args.args[0])
    assert tokens[:2] == ["/bin/sh", "-c"]
    assert tokens[2].startswith(
        'cd -P /canonical/project/sub && [ "$PWD" = /canonical/project/sub ] || exit 125; '
    )
    for call in (
        project.ssh_exec("true", cwd="jump"),
        project.ssh_search("needle", "jump"),
        project.ssh_ls("jump"),
        project.ssh_read_file("jump"),
        project.ssh_write_file("jump/file", "text"),
    ):
        with pytest.raises(GhosthandError, match="outside") as error:
            await call
        assert error.value.error_code == "PATH_OUTSIDE_ROOT"
        assert error.value.details["target"] == "developer@example.com:22"
    sftp.open.assert_not_called()
    sftp.scandir.assert_not_called()


async def test_ls_returns_project_relative_entries_and_caps_results(
    remote, remote_root
):
    project, _, connection, sftp = remote
    finished = Mock()

    async def listing(_path):
        try:
            for name, kind, size in (
                (b".", FILEXFER_TYPE_DIRECTORY, None),
                (b"..", FILEXFER_TYPE_DIRECTORY, None),
                (b"../invalid", FILEXFER_TYPE_REGULAR, 0),
                (b".hidden", FILEXFER_TYPE_REGULAR, 5),
                (b"legacy-\xff.txt", FILEXFER_TYPE_REGULAR, 1),
                (b"invalid\\name", FILEXFER_TYPE_REGULAR, 2),
                (b"link", FILEXFER_TYPE_SYMLINK, 3),
                ("子目录".encode(), FILEXFER_TYPE_DIRECTORY, None),
            ):
                yield asyncssh.SFTPName(
                    name, attrs=asyncssh.SFTPAttrs(type=kind, size=size)
                )
        finally:
            finished()

    sftp.scandir.side_effect = listing
    result = await project.ssh_ls("sub", max_entries=2)
    assert result["path"] == f"{remote_root}/sub"
    assert result["entries"] == [
        {"path": "sub/子目录", "type": "directory", "size": None},
        {"path": "sub/.hidden", "type": "file", "size": 5},
    ]
    assert result["truncated"]
    assert result["skipped_entries"] == 3
    finished.assert_called_once()
    result = await project.ssh_ls("sub", max_entries=3)
    assert result["entries"] == [
        {"path": "sub/子目录", "type": "directory", "size": None},
        {"path": "sub/.hidden", "type": "file", "size": 5},
        {"path": "sub/link", "type": "symlink", "size": 3},
    ]
    assert not result["truncated"]
    assert result["skipped_entries"] == 3
    sftp.scandir.assert_called_with(f"{remote_root}/sub".encode())
    connection.create_process.assert_not_called()


async def test_read_returns_slice_and_hash_of_original_bytes(
    remote, mock_files, remote_root
):
    project, _, _, sftp = remote
    original = "one\r\n中文two\nthree".encode()
    events, _ = mock_files(sftp, original)
    result = await project.ssh_read_file("file", 2, 2)
    assert {k: result[k] for k in ("content", "total_lines", "sha256")} == {
        "content": "中文two\n",
        "total_lines": 3,
        "sha256": sha256(original).hexdigest(),
    }
    events.open.assert_called_once_with(f"{remote_root}/file", "rb")


@pytest.mark.parametrize("start,end", [(1, 9), (2, 2), (3, 4), (4, 4)])
async def test_read_across_utf8_and_newline_boundaries(
    remote, monkeypatch, start, end, mock_files
):
    project, _, _, sftp = remote
    monkeypatch.setattr("ghosthand.remote_files._SFTP_READ_SIZE", 1)
    original = "🙂\r\n二\r\r末\u2028€".encode()
    mock_files(sftp, original)
    result = await project.ssh_read_file("file", start, end)
    lines = ["🙂\r\n", "二\r", "\r", "末\u2028€"]
    assert result["content"] == "".join(lines[start - 1 : end])
    assert result["content_truncated"] is False
    assert result["total_lines"] == len(lines)
    assert result["sha256"] == sha256(original).hexdigest()


@pytest.mark.parametrize(
    ("data", "code"),
    [
        (b"hello\x00world", "BINARY_FILE"),
        (b"\xff\xfe\x00binary", "BINARY_FILE"),
        (b"one\r\n\xfftwo\n", "NON_UTF8_FILE"),
        (b"valid\n\xe2\x82", "NON_UTF8_FILE"),
    ],
)
async def test_read_rejects_binary_and_non_utf8_files(
    remote, monkeypatch, mock_files, data, code
):
    project, _, _, sftp = remote
    monkeypatch.setattr("ghosthand.remote_files._SFTP_READ_SIZE", 4)
    mock_files(sftp, data)
    with pytest.raises(GhosthandError) as error:
        await project.ssh_read_file("file", 1, 10)
    assert error.value.error_code == code


@pytest.mark.parametrize(
    "line_length", [OUTPUT_LIMIT - 2, OUTPUT_LIMIT - 1, 5 * OUTPUT_LIMIT]
)
async def test_read_long_line_counts_full_file_and_caps_decoded_characters(
    remote, line_length, mock_files
):
    project, _, _, sftp = remote
    line = "界" * line_length + "\r\n"
    original = ("skip\r\n" + line + "last\r").encode()
    mock_files(sftp, original)
    result = await project.ssh_read_file("file", 2, 2)
    expected = line[:OUTPUT_LIMIT]
    if len(line) > OUTPUT_LIMIT and expected.endswith("\r") and line[OUTPUT_LIMIT : OUTPUT_LIMIT + 1] == "\n":
        expected = expected[:-1]
    assert result["content"] == expected
    assert result["content_truncated"] is (len(line) > OUTPUT_LIMIT)
    assert result["total_lines"] == 3
    assert result["sha256"] == sha256(original).hexdigest()


@pytest.mark.parametrize("patch", [False, True])
async def test_existing_write_is_atomic_and_preserves_permissions(
    remote, mock_files, remote_root, patch
):
    project, _, _, sftp = remote
    events, writer = mock_files(sftp, b"old")
    new = "新内容"
    expected = sha256(b"old").hexdigest()
    if patch:
        result = await project.ssh_patch_file(
            "file", [{"old_text": "old", "new_text": new}], expected
        )
    else:
        result = await project.ssh_write_file("file", new, expected)
    temporary = sftp.posix_rename.call_args.args[0]
    assert PurePosixPath(temporary).parent == PurePosixPath(remote_root)
    assert [call[0] for call in events.mock_calls] == [
        "open",
        "close",
        "open",
        "chmod",
        "close",
        "posix_rename",
    ]
    assert events.open.call_args.kwargs["attrs"].permissions == 0o600
    assert events.open.call_args.args == (temporary, "xb")
    sftp.chmod.assert_awaited_once_with(temporary, 0o640)
    sftp.posix_rename.assert_awaited_once_with(temporary, f"{remote_root}/file")
    writer.write.assert_awaited_once_with(new.encode())
    assert {k: result[k] for k in ("bytes_written", "sha256", "atomic_method")} == {
        "bytes_written": len(new.encode()),
        "sha256": sha256(new.encode()).hexdigest(),
        "atomic_method": "posix_rename",
    }
    sftp.remove.assert_not_called()


@pytest.mark.parametrize("patch", [False, True])
async def test_write_conflict_never_opens_a_temporary_file(
    remote, mock_files, remote_root, patch
):
    project, _, _, sftp = remote
    newer = b"newer" * 50_000
    events, writer = mock_files(sftp, newer)
    with pytest.raises(GhosthandError, match="SHA-256 conflict") as error:
        expected = sha256(b"old").hexdigest()
        if patch:
            await project.ssh_patch_file(
                "file", [{"old_text": "old", "new_text": "mine"}], expected
            )
        else:
            await project.ssh_write_file("file", "mine", expected)
    assert error.value.error_code == "SHA256_CONFLICT"
    assert error.value.details["current_sha256"] == sha256(newer).hexdigest()
    assert error.value.details["path"] == f"{remote_root}/file"
    events.open.assert_called_once_with(f"{remote_root}/file", "rb")
    writer.write.assert_not_called()
    sftp.posix_rename.assert_not_called()


async def test_write_conflict_check_is_serialized(remote, mock_files, binary_reader):
    project, _, _, sftp = remote
    _, writer = mock_files(sftp, b"initial")
    data = b"initial"

    async def replace(_source, _destination):
        nonlocal data
        data = writer.write.call_args.args[0]

    original_open = sftp.open.side_effect

    @asynccontextmanager
    async def open_file(path, mode, **kwargs):
        if mode == "rb":
            yield binary_reader(data)
        else:
            async with original_open(path, mode, **kwargs) as file:
                yield file

    sftp.open.side_effect = open_file
    sftp.posix_rename.side_effect = replace
    expected = sha256(data).hexdigest()
    first, second = await asyncio.gather(
        project.ssh_write_file("file", "first", expected),
        project.ssh_write_file("file", "second", expected),
        return_exceptions=True,
    )
    assert first["sha256"] == sha256(b"first").hexdigest()
    assert isinstance(second, ValueError)
    assert "SHA-256 conflict" in str(second)
    sftp.posix_rename.assert_awaited_once()


@pytest.mark.parametrize("realpath_accepts_missing", [False, True])
async def test_new_file_creates_missing_parent_dirs_and_uses_rename(
    remote, realpath_accepts_missing, mock_files, remote_root
):
    project, _, _, sftp = remote
    mock_files(sftp)
    missing_parent = f"{remote_root}/sub"

    async def realpath(path):
        if (
            not realpath_accepts_missing
            and path == missing_parent
            and sftp.mkdir.await_count == 0
        ):
            raise asyncssh.SFTPNoSuchFile("missing")
        return path

    async def lstat(path):
        if path == missing_parent and sftp.mkdir.await_count == 0:
            raise asyncssh.SFTPNoSuchFile("missing")
        if path == missing_parent:
            return asyncssh.SFTPAttrs(type=FILEXFER_TYPE_DIRECTORY)
        raise asyncssh.SFTPNoSuchFile("missing")

    sftp.realpath.side_effect = realpath
    sftp.stat.side_effect = lstat
    sftp.lstat.side_effect = lstat

    result = await project.ssh_write_file("sub/file.txt", "new")
    sftp.mkdir.assert_awaited_once_with(missing_parent)
    temporary = sftp.rename.call_args.args[0]
    sftp.chmod.assert_awaited_once_with(temporary, 0o644)
    sftp.rename.assert_awaited_once_with(temporary, f"{missing_parent}/file.txt")
    assert result["atomic_method"] == "rename"


@pytest.mark.parametrize("realpath_accepts_missing", [False, True])
async def test_expected_sha256_write_with_missing_parent_never_creates_dirs(
    remote, realpath_accepts_missing, remote_root
):
    project, _, _, sftp = remote

    async def realpath(path):
        if not realpath_accepts_missing and path != remote_root:
            raise asyncssh.SFTPNoSuchFile("missing")
        return path

    sftp.realpath.side_effect = realpath
    sftp.lstat.side_effect = asyncssh.SFTPNoSuchFile("missing")

    with pytest.raises(GhosthandError, match="SHA-256 conflict") as error:
        await project.ssh_write_file(
            "missing_dir/sub/file.txt", "hello", expected_sha256="a" * 64
        )
    assert error.value.error_code == "SHA256_CONFLICT"
    assert error.value.details["current_sha256"] is None
    assert error.value.details["path"] == f"{remote_root}/missing_dir/sub/file.txt"
    sftp.mkdir.assert_not_called()
    sftp.open.assert_not_called()


@pytest.mark.parametrize("patch", [False, True])
@pytest.mark.parametrize("phase", ["stage", "rename"])
async def test_cancelled_update_shields_temp_cleanup_and_propagates_cancellation(
    remote, mock_files, patch, phase
):
    project, _, _, sftp = remote
    events, writer = mock_files(sftp, b"old")
    blocked = asyncio.Event()
    removed: list[str] = []

    async def hang(*_args):
        blocked.set()
        await asyncio.Future()

    async def async_remove(path: str) -> None:
        await asyncio.sleep(0)
        removed.append(path)

    if phase == "stage":
        writer.write.side_effect = hang
    else:
        sftp.posix_rename.side_effect = hang
    sftp.remove.side_effect = async_remove

    scope = anyio.CancelScope()
    propagated = False

    async def run() -> None:
        nonlocal propagated
        with scope:
            try:
                expected = sha256(b"old").hexdigest()
                if patch:
                    await project.ssh_patch_file(
                        "file",
                        [{"old_text": "old", "new_text": "new"}],
                        expected,
                    )
                else:
                    await project.ssh_write_file("file", "new", expected)
            except asyncio.CancelledError:
                propagated = True
                raise

    task = asyncio.create_task(run())
    await blocked.wait()
    scope.cancel()
    await task

    temporary = events.open.call_args.args[0]
    assert PurePosixPath(temporary).name.startswith(".ssh-mcp-")
    assert propagated is True
    assert scope.cancelled_caught is True
    assert removed == [temporary]
    sftp.remove.assert_awaited_once_with(temporary)


async def test_short_write_cleans_temp_without_replacing_destination(
    remote, mock_files
):
    project, _, _, sftp = remote
    events, writer = mock_files(sftp)
    writer.write.side_effect = None
    writer.write.return_value = 1
    with pytest.raises(GhosthandError, match="Incomplete SFTP write") as error:
        await project.ssh_write_file("file", "new")
    assert error.value.error_code == "IO_ERROR"
    sftp.remove.assert_awaited_once_with(events.open.call_args.args[0])
    sftp.posix_rename.assert_not_called()
    sftp.rename.assert_not_called()


async def test_no_posix_rename_reports_unsupported_and_cleans_temp(remote, mock_files):
    project, _, _, sftp = remote
    mock_files(sftp)
    sftp.posix_rename.side_effect = asyncssh.SFTPOpUnsupported("unsupported")
    with pytest.raises(GhosthandError) as error:
        await project.ssh_write_file("file", "new")
    assert error.value.error_code == "ATOMIC_UNSUPPORTED"
    sftp.rename.assert_not_called()
    sftp.remove.assert_awaited_once_with(sftp.posix_rename.call_args.args[0])


async def test_write_rejects_destination_symlink(remote):
    project, _, _, sftp = remote
    sftp.lstat.return_value = asyncssh.SFTPAttrs(type=FILEXFER_TYPE_SYMLINK)
    with pytest.raises(ValueError, match="regular file"):
        await project.ssh_write_file("link", "text")
    with pytest.raises(ValueError, match="regular file"):
        await project.ssh_patch_file(
            "link", [{"old_text": "a", "new_text": ""}], "0" * 64
        )
    sftp.open.assert_not_called()


@pytest.mark.parametrize(
    ("original", "old", "code", "match_count"),
    [
        (b"start zzz", "zz", "PATCH_MATCH_FAILED", 2),
        (b"start", "secret_missing_needle", "PATCH_MATCH_FAILED", 0),
        (b"start\x00bin", "secret_bin_needle", "BINARY_FILE", None),
        (b"start\xff", "secret_utf8_needle", "NON_UTF8_FILE", None),
        (None, "secret_sha_needle", "SHA256_CONFLICT", None),
    ],
)
async def test_failed_patch_never_publishes(
    remote, mock_files, original, old, code, match_count
):
    project, _, _, sftp = remote
    if original is None:
        sftp.lstat.side_effect = asyncssh.SFTPNoSuchFile("missing")
    _, writer = mock_files(sftp, original or b"")
    with pytest.raises(GhosthandError) as error:
        await project.ssh_patch_file(
            "file",
            [
                {"old_text": "start", "new_text": "private replacement"},
                {"old_text": old, "new_text": ""},
            ],
            sha256(original or b"").hexdigest(),
        )
    assert error.value.error_code == code
    payload = error.value.payload()
    assert "private replacement" not in str(payload)
    assert old not in str(payload)
    if match_count is not None:
        assert error.value.details["edit_index"] == 2
        assert error.value.details["match_count"] == match_count
        assert f"Edit 2 matched {match_count} times (expected 1)" in str(error.value)
    writer.write.assert_not_called()
    sftp.mkdir.assert_not_called()
    sftp.posix_rename.assert_not_called()


async def test_create_only_conflicts_with_hash_and_an_existing_destination(remote):
    project, connect, _, sftp = remote
    with pytest.raises(GhosthandError) as error:
        await project.ssh_write_file(
            "file", "new", sha256(b"old").hexdigest(), create_only=True
        )
    assert error.value.error_code == "INVALID_ARGUMENT"
    connect.assert_not_called()
    with pytest.raises(GhosthandError) as error:
        await project.ssh_write_file("file", "new", create_only=True)
    assert error.value.error_code == "TARGET_EXISTS"
    sftp.open.assert_not_called()


@pytest.mark.parametrize("hardlinks_supported", [False, True])
async def test_create_only_maps_sftp_v3_race_and_cleans_temp(
    remote, hardlinks_supported, mock_files
):
    project, _, _, sftp = remote
    events, _ = mock_files(sftp)
    sftp.lstat.side_effect = [
        asyncssh.SFTPNoSuchFile("missing"),
        sftp.lstat.return_value,
    ]
    if hardlinks_supported:
        sftp.link.side_effect = asyncssh.SFTPFailure("generic failure")
    else:
        sftp.link.side_effect = asyncssh.SFTPOpUnsupported("no hardlink")
        sftp.rename.side_effect = asyncssh.SFTPFailure("generic failure")
    with pytest.raises(GhosthandError) as error:
        await project.ssh_write_file("file", "new", create_only=True)
    assert error.value.error_code == "TARGET_EXISTS"
    sftp.remove.assert_awaited_once_with(events.open.call_args.args[0])


async def test_create_only_falls_back_to_rename_when_hardlink_unsupported(
    remote, mock_files
):
    project, _, _, sftp = remote
    mock_files(sftp)
    sftp.lstat.side_effect = asyncssh.SFTPNoSuchFile("missing")
    sftp.link.side_effect = asyncssh.SFTPOpUnsupported("no hardlink")
    result = await project.ssh_write_file("file", "new", create_only=True)
    assert result["atomic_method"] == "rename"
    sftp.rename.assert_awaited_once()
    sftp.remove.assert_not_called()


async def test_missing_path_and_missing_sha256_are_distinct(remote, remote_root):
    project, _, _, sftp = remote
    sftp.stat.side_effect = asyncssh.SFTPNoSuchFile("missing")
    sftp.lstat.side_effect = asyncssh.SFTPNoSuchFile("missing")
    with pytest.raises(GhosthandError) as error:
        await project.ssh_read_file("missing.txt")
    assert error.value.error_code == "PATH_NOT_FOUND"
    assert error.value.details["path"] == f"{remote_root}/missing.txt"
    with pytest.raises(GhosthandError) as error:
        await project.ssh_write_file("missing.txt", "", sha256(b"").hexdigest())
    assert error.value.error_code == "SHA256_CONFLICT"
    assert error.value.details["current_sha256"] is None


@pytest.mark.parametrize(
    "exc",
    [asyncssh.SFTPNotADirectory("not a dir"), asyncssh.SFTPFailure("generic failure")],
)
async def test_ls_on_regular_file_reports_not_a_directory(remote, exc):
    project, _, _, sftp = remote

    async def failing_scandir(_path):
        raise exc
        yield  # pragma: no cover

    sftp.scandir.side_effect = failing_scandir
    sftp.stat.return_value = asyncssh.SFTPAttrs(type=FILEXFER_TYPE_REGULAR)
    with pytest.raises(GhosthandError) as error:
        await project.ssh_ls("file.txt")
    assert error.value.error_code == "NOT_A_DIRECTORY"


async def test_ls_deterministic_sort_and_scan_cap(remote, monkeypatch):
    project, _, _, sftp = remote
    monkeypatch.setattr("ghosthand.remote_files._LS_SCAN_MIN", 4)
    seen = 0

    async def huge_listing(_path):
        nonlocal seen
        for name, kind in (
            (b"b.txt", FILEXFER_TYPE_REGULAR),
            (b"A.txt", FILEXFER_TYPE_REGULAR),
            (b"a.txt", FILEXFER_TYPE_REGULAR),
            (b"zdir", FILEXFER_TYPE_DIRECTORY),
            (b"000_beyond_cap", FILEXFER_TYPE_REGULAR),
            (b"001_never_seen", FILEXFER_TYPE_REGULAR),
        ):
            seen += 1
            yield asyncssh.SFTPName(name, attrs=asyncssh.SFTPAttrs(type=kind, size=1))

    sftp.scandir.side_effect = huge_listing
    result = await project.ssh_ls(".", max_entries=4)
    assert [e["path"] for e in result["entries"]] == ["zdir", "A.txt", "a.txt", "b.txt"]
    assert result["truncated"] is True
    assert seen == 5  # Stopped right after hitting scan_cap + 1.


async def test_read_default_end_line_eol_and_shown_end_line(remote, mock_files):
    project, _, _, sftp = remote
    body = "".join(f"line {i}\r\n" for i in range(1, 451)).encode()
    mock_files(sftp, body)

    # Default end_line follows start_line (+199) instead of failing when start_line > 200.
    page = await project.ssh_read_file("big.txt", start_line=201)
    assert page["start_line"] == 201
    assert page["end_line"] == 400
    assert page["total_lines"] == 450
    assert page["eol"] == "crlf"
    assert page["content"].startswith("line 201\r\n")
    assert page["content"].endswith("line 400\r\n")

    # Out-of-range start_line returns end_line=None.
    empty_slice = await project.ssh_read_file("big.txt", start_line=500)
    assert empty_slice["content"] == ""
    assert empty_slice["start_line"] == 500
    assert empty_slice["end_line"] is None

    # EOL detection variants: lf, none, mixed.
    for data, expected_eol in (
        (b"a\nb\n", "lf"),
        (b"single line", "none"),
        (b"a\r\nb\n", "mixed"),
    ):
        mock_files(sftp, data)
        res = await project.ssh_read_file("file.txt")
        assert res["eol"] == expected_eol

    # Truncated read reports the exact last line that contributed characters.
    from dataclasses import replace

    project.settings = replace(project.settings, output_limit=12)
    mock_files(sftp, b"12345\n67890\nabcde\n")
    trunc = await project.ssh_read_file("file.txt", 1, 10)
    assert trunc["content"] == "12345\n67890\n"
    assert trunc["content_truncated"] is True
    assert trunc["end_line"] == 2


async def test_read_directory_and_size_guards(remote, mock_files, monkeypatch):
    project, _, _, sftp = remote
    sftp.stat.return_value = asyncssh.SFTPAttrs(type=FILEXFER_TYPE_DIRECTORY)
    with pytest.raises(GhosthandError) as dir_err:
        await project.ssh_read_file("subdir")
    assert dir_err.value.error_code == "IS_A_DIRECTORY"
    assert "use ls" in str(dir_err.value)

    monkeypatch.setattr("ghosthand.remote_files.MAX_FILE_BYTES", 10)
    mock_files(sftp, b"0123456789a")
    with pytest.raises(GhosthandError) as size_err:
        await project.ssh_read_file("huge.txt")
    assert size_err.value.error_code == "FILE_TOO_LARGE"
    sftp.open.assert_not_called()

    # Streaming fallback when stat omits size.
    sftp.stat.side_effect = None
    sftp.stat.return_value = asyncssh.SFTPAttrs(type=FILEXFER_TYPE_REGULAR, size=None)
    with pytest.raises(GhosthandError) as stream_err:
        await project.ssh_read_file("huge.txt")
    assert stream_err.value.error_code == "FILE_TOO_LARGE"


async def test_patch_size_guard_and_crlf_mismatch_hint(remote, mock_files, monkeypatch):
    project, _, _, sftp = remote
    original = b"alpha\r\nbeta\r\n"
    _, writer = mock_files(sftp, original)
    with pytest.raises(GhosthandError) as err:
        await project.ssh_patch_file(
            "file.txt",
            [{"old_text": "alpha\nbeta\n", "new_text": "secret_new"}],
            sha256(original).hexdigest(),
        )
    assert err.value.error_code == "PATCH_MATCH_FAILED"
    assert err.value.details["eol_mismatch"] is True
    assert "line-ending mismatch" in str(err.value)
    assert "alpha" not in str(err.value.payload())
    assert "secret_new" not in str(err.value.payload())
    writer.write.assert_not_called()

    monkeypatch.setattr("ghosthand.remote_files.MAX_FILE_BYTES", 8)
    sftp.lstat.return_value = asyncssh.SFTPAttrs(type=FILEXFER_TYPE_REGULAR, size=100)
    with pytest.raises(GhosthandError) as stat_size_err:
        await project.ssh_patch_file(
            "file.txt",
            [{"old_text": "alpha", "new_text": "x"}],
            sha256(original).hexdigest(),
        )
    assert stat_size_err.value.error_code == "FILE_TOO_LARGE"

    sftp.lstat.return_value = asyncssh.SFTPAttrs(type=FILEXFER_TYPE_REGULAR, size=None)
    with pytest.raises(GhosthandError) as read_size_err:
        await project.ssh_patch_file(
            "file.txt",
            [{"old_text": "alpha", "new_text": "x"}],
            sha256(original).hexdigest(),
        )
    assert read_size_err.value.error_code == "FILE_TOO_LARGE"


async def test_readonly_roots_ls_read_missing_root_and_symlink_escape(
    remote, mock_files, remote_root
):
    from dataclasses import replace

    from ghosthand.remote_files import resolve_read_path

    project, connect, _, sftp = remote
    project.settings = replace(
        project.settings,
        readonly_roots=(
            PurePosixPath("/opt/missing-logs"),
            PurePosixPath("/var/log"),
            PurePosixPath("/etc/nginx"),
        ),
    )

    realpaths = {
        remote_root: remote_root,
        f"{remote_root}/README.md": f"{remote_root}/README.md",
        "/var/log": "/mnt/logs",
        "/var/log/app": "/mnt/logs/app",
        "/mnt/logs/app": "/mnt/logs/app",
        "/mnt/logs/app/error.log": "/mnt/logs/app/error.log",
        "/var/log/escape.log": "/etc/shadow",
        "/mnt/logs-other/secret.log": "/mnt/logs-other/secret.log",
        "/etc/nginx": "/etc/nginx",
        "/etc/nginx/nginx.conf": "/etc/nginx/nginx.conf",
        "/etc/passwd": "/etc/passwd",
    }

    async def fake_realpath(path: str) -> str:
        if path == "/opt/missing-logs":
            raise asyncssh.SFTPNoSuchFile("missing optional root")
        if path in realpaths:
            return realpaths[path]
        raise asyncssh.SFTPNoSuchFile(path)

    sftp.realpath.side_effect = fake_realpath

    rel_resolved, is_ro = await resolve_read_path(
        sftp,
        PurePosixPath(remote_root),
        project.settings.readonly_roots,
        "README.md",
    )
    assert (rel_resolved, is_ro) == (PurePosixPath(f"{remote_root}/README.md"), False)

    ro_resolved, is_ro = await resolve_read_path(
        sftp,
        PurePosixPath(remote_root),
        project.settings.readonly_roots,
        "/var/log/app",
    )
    assert (ro_resolved, is_ro) == (PurePosixPath("/mnt/logs/app"), True)

    async def ro_listing(_path):
        for name, kind, size in (
            (b"error.log", FILEXFER_TYPE_REGULAR, 14),
            (b"archive", FILEXFER_TYPE_DIRECTORY, None),
        ):
            yield asyncssh.SFTPName(
                name, attrs=asyncssh.SFTPAttrs(type=kind, size=size)
            )

    sftp.scandir.side_effect = ro_listing
    ls_res = await project.ssh_ls("/var/log/app")
    assert ls_res["path"] == "/mnt/logs/app"
    assert ls_res["entries"] == [
        {"path": "/mnt/logs/app/archive", "type": "directory", "size": None},
        {"path": "/mnt/logs/app/error.log", "type": "file", "size": 14},
    ]

    log_bytes = b"2026-12-16 ERROR failed\n"
    events, _ = mock_files(sftp, log_bytes)
    read_res = await project.ssh_read_file(ls_res["entries"][1]["path"])
    assert read_res["path"] == "/mnt/logs/app/error.log"
    assert read_res["content"] == "2026-12-16 ERROR failed\n"
    assert read_res["sha256"] == sha256(log_bytes).hexdigest()
    events.open.assert_called_once_with("/mnt/logs/app/error.log", "rb")

    # Outside allowlist, prefix-collision sibling, and symlink escape must fail with PATH_OUTSIDE_ROOT.
    for forbidden in (
        "/etc/passwd",
        "/mnt/logs-other/secret.log",
        "/var/log/escape.log",
        "/var/log/../etc/passwd",
    ):
        for op in (project.ssh_ls(forbidden), project.ssh_read_file(forbidden)):
            with pytest.raises(GhosthandError) as err:
                await op
            assert err.value.error_code == "PATH_OUTSIDE_ROOT"

    for invalid in ("", "/var/log\\error.log", "/var/log/\x00bad"):
        for op in (project.ssh_ls(invalid), project.ssh_read_file(invalid)):
            with pytest.raises(GhosthandError) as err:
                await op
            assert err.value.error_code == "INVALID_ARGUMENT"

    # Write and patch MUST still reject allowlisted readonly roots before opening any SFTP file.
    connect.reset_mock()
    sftp.open.reset_mock()
    for write_op in (
        project.ssh_write_file("/etc/nginx/nginx.conf", "hacked"),
        project.ssh_patch_file(
            "/etc/nginx/nginx.conf",
            [{"old_text": "user", "new_text": "root"}],
            "0" * 64,
        ),
    ):
        with pytest.raises(GhosthandError) as err:
            await write_op
        assert err.value.error_code == "PATH_OUTSIDE_ROOT"
    sftp.open.assert_not_called()


@pytest.mark.parametrize("chunk_size", [None, 1])
async def test_read_then_patch_utf8_bom_file_roundtrip(
    remote, monkeypatch, mock_files, chunk_size
):
    project, _, _, sftp = remote
    if chunk_size is not None:
        monkeypatch.setattr("ghosthand.remote_files._SFTP_READ_SIZE", chunk_size)

    original = b"\xef\xbb\xbf" + "第一行\r\n第二行\r\n".encode()
    mock_files(sftp, original)

    read_res = await project.ssh_read_file("bom.txt")
    assert read_res["content"] == "第一行\r\n第二行\r\n"
    assert not read_res["content"].startswith("\ufeff")
    assert read_res["sha256"] == sha256(original).hexdigest()
    assert read_res["eol"] == "crlf"
    assert read_res["total_lines"] == 2

    _, writer = mock_files(sftp, original)
    patch_res = await project.ssh_patch_file(
        "bom.txt",
        [{"old_text": "第一行", "new_text": "新第一行"}],
        read_res["sha256"],
    )
    expected = b"\xef\xbb\xbf" + "新第一行\r\n第二行\r\n".encode()
    writer.write.assert_awaited_once_with(expected)
    assert expected.count(b"\xef\xbb\xbf") == 1
    assert patch_res["sha256"] == sha256(expected).hexdigest()


@pytest.mark.parametrize("chunk_size", [None, 1])
@pytest.mark.parametrize("truncated_bom", [b"\xef", b"\xef\xbb"])
async def test_read_rejects_truncated_utf8_bom_prefix(
    remote, monkeypatch, mock_files, chunk_size, truncated_bom
):
    project, _, _, sftp = remote
    if chunk_size is not None:
        monkeypatch.setattr("ghosthand.remote_files._SFTP_READ_SIZE", chunk_size)

    mock_files(sftp, truncated_bom)
    with pytest.raises(GhosthandError) as exc_info:
        await project.ssh_read_file("bad_bom.txt")
    assert exc_info.value.error_code == "NON_UTF8_FILE"


@pytest.mark.parametrize("chunk_size", [None, 1])
@pytest.mark.parametrize(
    ("raw", "expected_content", "expected_lines", "expected_eol"),
    [
        (b"\xef\xbb\xbf", "", 0, "none"),
        (b"\xef\xbb\xbfline1\n", "line1\n", 1, "lf"),
        (b"\xef\xbb\xbf\xef\xbb\xbfline1\n", "\ufeffline1\n", 1, "lf"),
    ],
)
async def test_read_strips_only_single_leading_utf8_bom(
    remote,
    monkeypatch,
    mock_files,
    chunk_size,
    raw,
    expected_content,
    expected_lines,
    expected_eol,
):
    project, _, _, sftp = remote
    if chunk_size is not None:
        monkeypatch.setattr("ghosthand.remote_files._SFTP_READ_SIZE", chunk_size)

    mock_files(sftp, raw)
    res = await project.ssh_read_file("bom_edge.txt")
    assert res["content"] == expected_content
    assert res["total_lines"] == expected_lines
    assert res["eol"] == expected_eol
    assert res["sha256"] == sha256(raw).hexdigest()


async def test_default_unrestricted_absolute_paths_ls_read_write_and_patch(
    remote, mock_files, remote_root
):
    project, _, _, sftp = remote

    # Reject root "/" as a file target for write/patch.
    for bad_file in ("/", "///", "."):
        with pytest.raises(GhosthandError) as err:
            await project.ssh_write_file(bad_file, "x")
        assert err.value.error_code == "INVALID_ARGUMENT"
        with pytest.raises(GhosthandError) as err:
            await project.ssh_patch_file(
                bad_file, [{"old_text": "a", "new_text": "b"}], "0" * 64
            )
        assert err.value.error_code == "INVALID_ARGUMENT"

    # ls on explicit absolute path returns absolute entry paths.
    async def listing(_path):
        yield asyncssh.SFTPName(
            b"nginx.conf",
            attrs=asyncssh.SFTPAttrs(type=FILEXFER_TYPE_REGULAR, size=10),
        )

    sftp.scandir.side_effect = listing
    ls_res = await project.ssh_ls("/etc/nginx")
    assert ls_res["path"] == "/etc/nginx"
    assert ls_res["entries"] == [
        {"path": "/etc/nginx/nginx.conf", "type": "file", "size": 10}
    ]

    # read + patch on explicit absolute path.
    original = b"worker_processes 1;\n"
    _, writer = mock_files(sftp, original)
    read_res = await project.ssh_read_file("/etc/nginx/nginx.conf")
    assert read_res["path"] == "/etc/nginx/nginx.conf"
    assert read_res["content"] == "worker_processes 1;\n"

    patch_res = await project.ssh_patch_file(
        "/etc/nginx/nginx.conf",
        [{"old_text": "1", "new_text": "auto"}],
        read_res["sha256"],
    )
    assert patch_res["path"] == "/etc/nginx/nginx.conf"
    assert "--- a/etc/nginx/nginx.conf" in patch_res["diff"]
    writer.write.assert_awaited_once_with(b"worker_processes auto;\n")

    # write creating missing nested parent dirs walks from longest existing canonical ancestor.
    created_dirs: set[str] = {"/", "/private/tmp"}

    async def realpath_abs(path: str) -> str:
        if path == remote_root:
            return remote_root
        if path == "/tmp":
            return "/private/tmp"
        if path in created_dirs:
            return path
        if path.startswith("/tmp/"):
            mapped = "/private" + path
            if mapped in created_dirs:
                return mapped
        raise asyncssh.SFTPNoSuchFile(path)

    async def stat_abs(path: str) -> asyncssh.SFTPAttrs:
        if path in created_dirs:
            return asyncssh.SFTPAttrs(type=FILEXFER_TYPE_DIRECTORY)
        if path == "/private/tmp/not_a_dir":
            return asyncssh.SFTPAttrs(type=FILEXFER_TYPE_REGULAR)
        raise asyncssh.SFTPNoSuchFile(path)

    async def mkdir_abs(path: str) -> None:
        created_dirs.add(path)

    sftp.realpath.side_effect = realpath_abs
    sftp.stat.side_effect = stat_abs
    sftp.lstat.side_effect = stat_abs
    sftp.mkdir.side_effect = mkdir_abs

    write_res = await project.ssh_write_file("/tmp/a/b/file.txt", "hello")
    assert write_res["path"] == "/private/tmp/a/b/file.txt"
    assert write_res["atomic_method"] == "rename"
    assert [call.args[0] for call in sftp.mkdir.await_args_list] == [
        "/private/tmp/a",
        "/private/tmp/a/b",
    ]

    # Non-directory ancestor rejected with PATH_NOT_FOUND.
    sftp.mkdir.reset_mock()
    created_dirs.add("/private/tmp/not_a_dir")
    # Override stat_abs so /private/tmp/not_a_dir reports REGULAR while remaining in realpath.
    async def stat_with_file(path: str) -> asyncssh.SFTPAttrs:
        if path == "/private/tmp/not_a_dir":
            return asyncssh.SFTPAttrs(type=FILEXFER_TYPE_REGULAR)
        if path in created_dirs:
            return asyncssh.SFTPAttrs(type=FILEXFER_TYPE_DIRECTORY)
        raise asyncssh.SFTPNoSuchFile(path)

    sftp.stat.side_effect = stat_with_file
    sftp.lstat.side_effect = stat_with_file
    with pytest.raises(GhosthandError) as not_dir_err:
        await project.ssh_write_file("/tmp/not_a_dir/sub/file.txt", "nope")
    assert not_dir_err.value.error_code == "PATH_NOT_FOUND"
    sftp.mkdir.assert_not_called()

    # Optimistic-lock write with missing parent raises SHA256_CONFLICT(current_sha256=None) without mkdir.
    with pytest.raises(GhosthandError) as conflict_err:
        await project.ssh_write_file(
            "/tmp/no_such/file.txt", "nope", expected_sha256="a" * 64
        )
    assert conflict_err.value.error_code == "SHA256_CONFLICT"
    assert conflict_err.value.details["current_sha256"] is None
    sftp.mkdir.assert_not_called()

    # Patch with missing parent raises PATH_NOT_FOUND.
    with pytest.raises(GhosthandError) as patch_missing:
        await project.ssh_patch_file(
            "/tmp/no_such/file.txt",
            [{"old_text": "a", "new_text": "b"}],
            "a" * 64,
        )
    assert patch_missing.value.error_code == "PATH_NOT_FOUND"


async def test_writable_roots_auto_restricts_and_anchors_mkdir(
    remote, mock_files, remote_root
):
    from dataclasses import replace

    project, _, _, sftp = remote
    project.settings = replace(
        project.settings,
        readonly_roots=(PurePosixPath("/var/log"),),
        writable_roots=(
            PurePosixPath("/opt/missing-writable"),
            PurePosixPath("/var/app"),
        ),
    )

    dirs: set[str] = {
        remote_root,
        "/var/log",
        "/mnt/data/app",
        "/mnt/data/app/real_sub",
        "/etc",
        "/mnt/data/app-other",
    }
    symlinks: dict[str, str] = {
        "/var/app": "/mnt/data/app",
        "/mnt/data/app/escape": "/etc",
        "/mnt/data/app/in_root_link": "/mnt/data/app/real_sub",
    }

    async def fake_realpath(path: str) -> str:
        if path == "/opt/missing-writable":
            raise asyncssh.SFTPNoSuchFile(path)
        if path in symlinks:
            return symlinks[path]
        if path == "/var/app/escape":
            return "/etc"
        if path == "/var/app/escape/newdir":
            raise asyncssh.SFTPNoSuchFile(path)
        if path == "/var/app/in_root_link":
            return "/mnt/data/app/real_sub"
        if path in dirs:
            return path
        if path == "/var/app/existing.txt":
            return "/mnt/data/app/existing.txt"
        if path == "/var/log/app.log":
            return "/var/log/app.log"
        raise asyncssh.SFTPNoSuchFile(path)

    async def fake_stat(path: str) -> asyncssh.SFTPAttrs:
        if path in dirs:
            return asyncssh.SFTPAttrs(type=FILEXFER_TYPE_DIRECTORY)
        if path in ("/mnt/data/app/existing.txt", "/var/log/app.log"):
            return asyncssh.SFTPAttrs(type=FILEXFER_TYPE_REGULAR, size=4)
        raise asyncssh.SFTPNoSuchFile(path)

    async def fake_lstat(path: str) -> asyncssh.SFTPAttrs:
        if path in symlinks:
            return asyncssh.SFTPAttrs(type=FILEXFER_TYPE_SYMLINK)
        if path in dirs:
            return asyncssh.SFTPAttrs(type=FILEXFER_TYPE_DIRECTORY)
        if path == "/mnt/data/app/existing.txt":
            return asyncssh.SFTPAttrs(type=FILEXFER_TYPE_REGULAR, permissions=0o644)
        raise asyncssh.SFTPNoSuchFile(path)

    async def fake_mkdir(path: str) -> None:
        dirs.add(path)

    mock_files(sftp, b"data")
    sftp.realpath.side_effect = fake_realpath
    sftp.stat.side_effect = fake_stat
    sftp.lstat.side_effect = fake_lstat
    sftp.mkdir.side_effect = fake_mkdir

    # Read works on BOTH readonly_roots and writable_roots.
    assert (await project.ssh_read_file("/var/log/app.log"))["path"] == "/var/log/app.log"
    assert (await project.ssh_read_file("/var/app/existing.txt"))[
        "path"
    ] == "/mnt/data/app/existing.txt"

    # Write creates nested dirs anchored at canonical writable root /mnt/data/app.
    created = await project.ssh_write_file("/var/app/nested/sub/out.txt", "ok")
    assert created["path"] == "/mnt/data/app/nested/sub/out.txt"
    assert [call.args[0] for call in sftp.mkdir.await_args_list] == [
        "/mnt/data/app/nested",
        "/mnt/data/app/nested/sub",
    ]

    # Targeting writable root itself, prefix collision, readonly root, outside path, or symlink escape fails with PATH_OUTSIDE_ROOT.
    sftp.mkdir.reset_mock()
    for blocked in (
        "/var/app",
        "/mnt/data/app",
        "/mnt/data/app-other/x.txt",
        "/var/log/out.log",
        "/etc/passwd",
        "/etc/missing_dir/file.txt",
        "/var/app/escape/file.txt",
        "/var/app/escape/newdir/file.txt",
    ):
        with pytest.raises(GhosthandError) as err:
            await project.ssh_write_file(blocked, "blocked")
        assert err.value.error_code == "PATH_OUTSIDE_ROOT", blocked
    sftp.mkdir.assert_not_called()

    # Optimistic-lock write outside writable root with missing parent raises PATH_OUTSIDE_ROOT (not SHA256_CONFLICT).
    with pytest.raises(GhosthandError) as outside_lock:
        await project.ssh_write_file(
            "/etc/missing_dir/file.txt", "x", expected_sha256="a" * 64
        )
    assert outside_lock.value.error_code == "PATH_OUTSIDE_ROOT"

    # Optimistic-lock write through escape symlink + missing subdir raises PATH_OUTSIDE_ROOT (not SHA256_CONFLICT).
    with pytest.raises(GhosthandError) as escape_lock:
        await project.ssh_write_file(
            "/var/app/escape/newdir/file.txt", "x", expected_sha256="a" * 64
        )
    assert escape_lock.value.error_code == "PATH_OUTSIDE_ROOT"

    # Optimistic-lock write inside writable root with missing parent still raises SHA256_CONFLICT.
    with pytest.raises(GhosthandError) as inside_lock:
        await project.ssh_write_file(
            "/var/app/missing_dir/file.txt", "x", expected_sha256="a" * 64
        )
    assert inside_lock.value.error_code == "SHA256_CONFLICT"
    assert inside_lock.value.details["current_sha256"] is None

    # Valid in-writable-root directory symlink allows creating child dirs cleanly.
    sftp.mkdir.reset_mock()
    via_link = await project.ssh_write_file("/var/app/in_root_link/child/out.txt", "ok")
    assert via_link["path"] == "/mnt/data/app/real_sub/child/out.txt"
    assert [call.args[0] for call in sftp.mkdir.await_args_list] == [
        "/mnt/data/app/real_sub/child"
    ]


async def test_ensure_parent_dir_allows_in_root_dir_symlink_and_blocks_bad_symlinks(
    remote, mock_files, remote_root
):
    project, _, _, sftp = remote
    dirs: set[str] = {remote_root, f"{remote_root}/real_dir", "/outside"}
    files: set[str] = {f"{remote_root}/regular.txt"}
    symlinks: dict[str, str] = {
        f"{remote_root}/dir_link": f"{remote_root}/real_dir",
        f"{remote_root}/file_link": f"{remote_root}/regular.txt",
        f"{remote_root}/broken_link": f"{remote_root}/missing_target",
        f"{remote_root}/escape_link": "/outside",
    }

    async def fake_realpath(path: str) -> str:
        if path in symlinks:
            target = symlinks[path]
            if target == f"{remote_root}/missing_target":
                raise asyncssh.SFTPNoSuchFile(path)
            return target
        if path in dirs or path in files:
            return path
        raise asyncssh.SFTPNoSuchFile(path)

    async def fake_stat(path: str) -> asyncssh.SFTPAttrs:
        if path in dirs:
            return asyncssh.SFTPAttrs(type=FILEXFER_TYPE_DIRECTORY)
        if path in files:
            return asyncssh.SFTPAttrs(type=FILEXFER_TYPE_REGULAR, size=0)
        raise asyncssh.SFTPNoSuchFile(path)

    async def fake_lstat(path: str) -> asyncssh.SFTPAttrs:
        if path in symlinks:
            return asyncssh.SFTPAttrs(type=FILEXFER_TYPE_SYMLINK)
        return await fake_stat(path)

    async def fake_mkdir(path: str) -> None:
        dirs.add(path)

    mock_files(sftp, b"")
    sftp.realpath.side_effect = fake_realpath
    sftp.stat.side_effect = fake_stat
    sftp.lstat.side_effect = fake_lstat
    sftp.mkdir.side_effect = fake_mkdir

    # Valid in-root directory symlink advances current to resolved target and creates child dir.
    ok = await project.ssh_write_file("dir_link/child/a.txt", "hello")
    assert ok["path"] == f"{remote_root}/real_dir/child/a.txt"
    assert [call.args[0] for call in sftp.mkdir.await_args_list] == [
        f"{remote_root}/real_dir/child"
    ]

    # Symlink to regular file or dangling symlink raises PATH_NOT_FOUND without mkdir.
    sftp.mkdir.reset_mock()
    for bad in ("file_link/child/a.txt", "broken_link/child/a.txt"):
        with pytest.raises(GhosthandError) as err:
            await project.ssh_write_file(bad, "x")
        assert err.value.error_code == "PATH_NOT_FOUND", bad

    # Symlink escaping root raises PATH_OUTSIDE_ROOT without mkdir.
    with pytest.raises(GhosthandError) as esc:
        await project.ssh_write_file("escape_link/child/a.txt", "x")
    assert esc.value.error_code == "PATH_OUTSIDE_ROOT"
    sftp.mkdir.assert_not_called()


@pytest.mark.parametrize("patch", [False, True])
async def test_existing_write_preserves_uid_gid_before_chmod(
    remote, mock_files, remote_root, patch
):
    from unittest.mock import AsyncMock

    project, _, _, sftp = remote
    events, _ = mock_files(sftp, b"old")
    sftp.chown = AsyncMock(side_effect=events.chown)
    sftp.lstat.return_value = asyncssh.SFTPAttrs(
        type=FILEXFER_TYPE_REGULAR, permissions=0o4755, uid=1001, gid=2002
    )
    expected = sha256(b"old").hexdigest()
    if patch:
        await project.ssh_patch_file(
            "file", [{"old_text": "old", "new_text": "new"}], expected
        )
    else:
        await project.ssh_write_file("file", "new", expected)

    temporary = sftp.posix_rename.call_args.args[0]
    assert [call[0] for call in events.mock_calls] == [
        "open",
        "close",
        "open",
        "chown",
        "chmod",
        "close",
        "posix_rename",
    ]
    sftp.chown.assert_awaited_once_with(temporary, 1001, 2002)
    sftp.chmod.assert_awaited_once_with(temporary, 0o4755)


@pytest.mark.parametrize("patch", [False, True])
async def test_existing_write_prefers_open_handle_chown_and_chmod_before_close(
    remote, mock_files, patch
):
    from unittest.mock import AsyncMock

    project, _, _, sftp = remote
    events, writer = mock_files(sftp, b"old")
    writer.chown = AsyncMock(side_effect=events.file_chown)
    writer.chmod = AsyncMock(side_effect=events.file_chmod)
    sftp.chown = AsyncMock(side_effect=events.sftp_chown)
    sftp.lstat.return_value = asyncssh.SFTPAttrs(
        type=FILEXFER_TYPE_REGULAR, permissions=0o4755, uid=1001, gid=2002
    )
    expected = sha256(b"old").hexdigest()
    if patch:
        await project.ssh_patch_file(
            "file", [{"old_text": "old", "new_text": "new"}], expected
        )
    else:
        await project.ssh_write_file("file", "new", expected)

    assert [call[0] for call in events.mock_calls] == [
        "open",
        "close",
        "open",
        "file_chown",
        "file_chmod",
        "close",
        "posix_rename",
    ]
    writer.chown.assert_awaited_once_with(1001, 2002)
    writer.chmod.assert_awaited_once_with(0o4755)
    sftp.chown.assert_not_awaited()
    sftp.chmod.assert_not_awaited()


@pytest.mark.parametrize(
    "chown_error",
    [
        asyncssh.SFTPPermissionDenied("denied"),
        PermissionError("EPERM"),
        asyncssh.SFTPOpUnsupported("unsupported"),
        NotImplementedError("unsupported"),
        asyncssh.SFTPFailure("generic failure"),
    ],
)
async def test_chown_errors_are_suppressed_and_strip_setid_bits(
    remote, mock_files, chown_error
):
    from unittest.mock import AsyncMock

    project, _, _, sftp = remote
    _, writer = mock_files(sftp, b"old")
    writer.chown = AsyncMock(side_effect=chown_error)
    writer.chmod = AsyncMock()
    # Setuid + setgid + sticky (0o7755): failed chown strips S_ISUID|S_ISGID, leaving 0o1755.
    sftp.lstat.return_value = asyncssh.SFTPAttrs(
        type=FILEXFER_TYPE_REGULAR, permissions=0o7755, uid=0, gid=0
    )
    res = await project.ssh_write_file("file", "new", sha256(b"old").hexdigest())
    assert res["atomic_method"] == "posix_rename"
    writer.chown.assert_awaited_once_with(0, 0)
    writer.chmod.assert_awaited_once_with(0o1755)
    sftp.posix_rename.assert_awaited_once()


async def test_missing_chown_strips_setid_bits_while_none_uid_gid_keeps_full_mode(
    remote, mock_files
):
    project, _, _, sftp = remote
    mock_files(sftp, b"old")
    # Existing file has uid/gid, but neither file nor sftp exposes chown -> strip S_ISUID|S_ISGID.
    sftp.lstat.return_value = asyncssh.SFTPAttrs(
        type=FILEXFER_TYPE_REGULAR, permissions=0o6755, uid=1001, gid=2002
    )
    await project.ssh_write_file("file", "new", sha256(b"old").hexdigest())
    temporary = sftp.posix_rename.call_args.args[0]
    sftp.chmod.assert_awaited_once_with(temporary, 0o0755)

    # When uid and gid are both None (no ownership change needed), keep full S_IMODE.
    sftp.chmod.reset_mock()
    sftp.lstat.return_value = asyncssh.SFTPAttrs(
        type=FILEXFER_TYPE_REGULAR, permissions=0o6755, uid=None, gid=None
    )
    await project.ssh_write_file("file", "new", sha256(b"old").hexdigest())
    temporary2 = sftp.posix_rename.call_args.args[0]
    sftp.chmod.assert_awaited_once_with(temporary2, 0o6755)


async def test_read_file_max_chars_narrowing_widening_clamping_and_tail(
    remote, mock_files
):
    from dataclasses import replace

    project, connect, _, sftp = remote
    project.settings = replace(project.settings, output_limit=200)
    body = ("0123456789\n" * 40).encode("utf-8")  # 440 chars

    # Invalid max_chars fails pre-flight before SSH connection.
    for bad in (99, 0, -5, True, False):
        with pytest.raises(GhosthandError, match="integer >= 100") as err:
            await project.ssh_read_file("file.txt", max_chars=bad)  # type: ignore[arg-type]
        assert err.value.error_code == "INVALID_ARGUMENT"
    connect.assert_not_awaited()

    # Default uses settings.output_limit (200) -> truncated.
    mock_files(sftp, body)
    default_res = await project.ssh_read_file("file.txt")
    assert default_res["max_chars"] == 200
    assert "max_chars_clamped_from" not in default_res
    assert default_res["content_truncated"] is True
    assert len(default_res["content"]) == 200

    # Explicit widening above settings.output_limit reads full content without clamping.
    mock_files(sftp, body)
    widened = await project.ssh_read_file("file.txt", max_chars=1_000)
    assert widened["max_chars"] == 1_000
    assert "max_chars_clamped_from" not in widened
    assert widened["content_truncated"] is False
    assert widened["content"] == body.decode("utf-8")

    # Explicit max_chars > 200_000 clamps to 200_000 with max_chars_clamped_from.
    mock_files(sftp, body)
    clamped = await project.ssh_read_file("file.txt", max_chars=300_000)
    assert clamped["max_chars"] == 200_000
    assert clamped["max_chars_clamped_from"] == 300_000
    assert clamped["content_truncated"] is False

    # Tail mode also honors max_chars widening & clamping.
    def _mount_seekable():
        sftp.stat.return_value = asyncssh.SFTPAttrs(
            type=FILEXFER_TYPE_REGULAR, size=len(body)
        )

        def _open(_path, _mode="rb", **_kwargs):
            class _Reader:
                async def __aenter__(self):
                    return self

                async def __aexit__(self, *_exc):
                    return False

                async def read(self, size=-1, offset=0):
                    return body[offset : offset + size] if size >= 0 else body[offset:]

            return _Reader()

        sftp.open.side_effect = _open

    _mount_seekable()
    tail_wide = await project.ssh_read_file("file.txt", tail_lines=40, max_chars=1_000)
    assert tail_wide["mode"] == "tail"
    assert tail_wide["max_chars"] == 1_000
    assert "max_chars_clamped_from" not in tail_wide
    assert tail_wide["content_truncated"] is False
    assert tail_wide["content"] == body.decode("utf-8")

    _mount_seekable()
    tail_clamped = await project.ssh_read_file(
        "file.txt", tail_lines=40, max_chars=250_000
    )
    assert tail_clamped["max_chars"] == 200_000
    assert tail_clamped["max_chars_clamped_from"] == 250_000


async def test_read_file_range_never_splits_crlf_at_limit_boundary(
    remote, mock_files, monkeypatch, capsys
):
    from ghosthand import cli

    project, _, _, sftp = remote
    # 99 chars + "\r\n" (len 101): limit=100 would otherwise cut right after '\r'.
    line1 = ("a" * 99 + "\r\n").encode("utf-8")
    body = line1 + b"line2\r\n"
    mock_files(sftp, body)
    res = await project.ssh_read_file("win.txt", max_chars=100)
    assert res["content"] == "a" * 99
    assert not res["content"].endswith("\r")
    assert res["content_truncated"] is True
    assert res["end_line"] == 1

    # CLI must recognize line 1 was incomplete (resume at line 1 / skip to line 2, not falsely complete).
    monkeypatch.setattr(cli, "request", lambda *_a, **_kw: res)
    assert cli.main(["read", "win.txt", "--max-chars", "100"]) == 0
    out = capsys.readouterr().out
    assert "line 1 exceeds output limit; raise --max-chars, skip with --start-line 2" in out

    # Empty CRLF line at exact remaining=1 also avoids emitting lone '\r'.
    body2 = ("b" * 98 + "\n" + "\r\n" + "c\n").encode("utf-8")  # line1=99 chars, line2='\r\n'
    mock_files(sftp, body2)
    res2 = await project.ssh_read_file("win2.txt", max_chars=100)
    assert res2["content"] == "b" * 98 + "\n"
    assert res2["content_truncated"] is True
    assert res2["end_line"] == 1
