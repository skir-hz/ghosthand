# pyright: standard
import asyncio
import json
import logging
import os
import stat
import subprocess
from contextlib import asynccontextmanager
from pathlib import Path
from types import SimpleNamespace
from typing import Any
from unittest.mock import AsyncMock

import pytest

from ghosthand import cli, exec_output, ipc
from ghosthand.daemon import Daemon
from ghosthand.errors import GhosthandError
from ghosthand.exec_output import OutputCache, PagedOutputBuffer
from ghosthand.settings import OUTPUT_LIMIT

ENV_TEXT = "SSH_HOST=file.example\nSSH_USER=dev\nREMOTE_PROJECT_ROOT=/srv/app\n"


def _make_streams(
    stdout_text: str,
    stderr_text: str = "",
    *,
    limit: int = OUTPUT_LIMIT,
) -> dict[str, PagedOutputBuffer]:
    out = PagedOutputBuffer(limit)
    out.append(stdout_text, final=True)
    err = PagedOutputBuffer(limit)
    err.append(stderr_text, final=True)
    return {"stdout": out, "stderr": err}


@asynccontextmanager
async def _running_daemon():
    daemon = Daemon()
    task = asyncio.create_task(daemon.serve())
    for _ in range(500):
        state = ipc.read_state()
        if state is not None and state["token"] == daemon.token:
            break
        await asyncio.sleep(0.01)
    else:
        raise AssertionError("daemon did not publish state")
    try:
        yield daemon, state, task
    finally:
        daemon._stop.set()
        await asyncio.wait_for(task, 5)


async def _send(state: dict, message: dict) -> dict:
    reader, writer = await asyncio.open_connection("127.0.0.1", state["port"])
    payload = {"token": state["token"], **message}
    writer.write(json.dumps(payload).encode("utf-8") + b"\n")
    await writer.drain()
    line = await reader.readline()
    writer.close()
    await writer.wait_closed()
    return json.loads(line)


def test_output_cache_disk_roundtrip_normal_omitted_and_stderr(tmp_path: Path):
    storage = tmp_path / "outputs"
    limit = 2_000
    stdout_text = "".join(f"line-{i:04d} payload!\n" for i in range(1_500))
    stderr_text = "warn-1\nwarn-2\n"

    cache1 = OutputCache(storage_dir=storage)
    oid = cache1.store(_make_streams(stdout_text, stderr_text, limit=limit))

    persisted = storage / f"{oid}.json"
    assert persisted.is_file()
    raw = json.loads(persisted.read_text(encoding="utf-8"))
    assert raw["version"] == 1
    assert isinstance(raw["created_at"], float)
    assert raw["seq"] == 1
    assert set(raw["streams"]) == {"stdout", "stderr"}
    assert raw["streams"]["stdout"]["total"] == len(stdout_text)
    assert isinstance(raw["streams"]["stdout"]["omitted_range"], list)
    assert raw["streams"]["stderr"]["omitted_range"] is None

    cache2 = OutputCache(storage_dir=storage)
    for kwargs in (
        {"stream": "stdout", "offset": 0, "length": 1_000, "omitted_only": False},
        {"stream": "stdout", "offset": 0, "length": 1_000, "omitted_only": True},
        {"stream": "stderr", "offset": 0, "length": 1_000, "omitted_only": False},
        {"stream": "stderr", "offset": 0, "length": 1_000, "omitted_only": True},
    ):
        assert cache2.page(oid, limit=limit, **kwargs) == cache1.page(
            oid, limit=limit, **kwargs
        )

    # Walk full omitted range from fresh instance 2 and verify exact reconstruction.
    omitted_chunks: list[str] = []
    offset: int | None = 0
    omitted_start = omitted_end = None
    while offset is not None:
        page = cache2.page(oid, "stdout", offset, 1_000, limit, omitted_only=True)
        omitted_start = page["omitted_start"]
        omitted_end = page["omitted_end"]
        assert page["cached_chars"] == len(stdout_text)
        assert page["total_chars"] == len(stdout_text)
        omitted_chunks.append(page["content"])
        offset = page["next_offset"]
    assert omitted_start is not None and omitted_end is not None
    assert "".join(omitted_chunks) == stdout_text[omitted_start:omitted_end]


def test_output_cache_disk_persists_only_redacted_content(tmp_path: Path):
    storage = tmp_path / "outputs"
    secret_key_body = "SUPER-SECRET-PRIVATE-KEY-MATERIAL-12345"
    secret_token = "ghp_super_secret_token_98765"
    api_token = "tok_api_secret_54321"
    access_token = "tok_access_secret_67890"
    basic_b64 = "dXNlcjpzdXBlcl9zZWNyZXQ="
    prose = "This is basic usage with basic examples.\n"
    stdout_text = (
        "before\n"
        "-----BEGIN OPENSSH PRIVATE KEY-----\n"
        f"{secret_key_body}\n"
        "-----END OPENSSH PRIVATE KEY-----\n"
        f"GITHUB_TOKEN={secret_token}\n"
        f"API_TOKEN={api_token}\n"
        f'"access_token": "{access_token}"\n'
        f"{prose}"
        "after\n"
    )
    stderr_text = (
        f"Authorization: Bearer {secret_token}\n"
        f"Authorization: Basic {basic_b64}\n"
    )

    cache1 = OutputCache(storage_dir=storage)
    oid = cache1.store(_make_streams(stdout_text, stderr_text, limit=1_000))

    raw_text = (storage / f"{oid}.json").read_text(encoding="utf-8")
    for leaked in (secret_key_body, secret_token, api_token, access_token, basic_b64):
        assert leaked not in raw_text
    assert "[REDACTED PRIVATE KEY]" in raw_text
    assert "[REDACTED]" in raw_text
    assert "basic usage with basic examples" in raw_text

    cache2 = OutputCache(storage_dir=storage)
    out_page = cache2.page(oid, "stdout", 0, 1_000, 1_000)
    err_page = cache2.page(oid, "stderr", 0, 1_000, 1_000)
    assert out_page["content"] == (
        "before\n[REDACTED PRIVATE KEY]\nGITHUB_TOKEN=[REDACTED]\n"
        'API_TOKEN=[REDACTED]\n"access_token": [REDACTED]\n'
        f"{prose}after\n"
    )
    assert err_page["content"] == (
        "Authorization: Bearer [REDACTED]\n"
        "Authorization: Basic [REDACTED]\n"
    )


def test_output_cache_ttl_expiration_memory_and_disk(tmp_path: Path, monkeypatch):
    clock = [1_000.0]
    monkeypatch.setattr(exec_output.time, "time", lambda: clock[0])

    # Pure in-memory TTL
    mem_cache = OutputCache(ttl_seconds=60.0)
    mem_oid = mem_cache.store(_make_streams("hello\n"))
    assert mem_cache.page(mem_oid, "stdout", 0, 100, 100)["content"] == "hello\n"
    clock[0] = 1_061.0
    with pytest.raises(GhosthandError) as exc_mem:
        mem_cache.page(mem_oid, "stdout", 0, 100, 100)
    assert exc_mem.value.error_code == "OUTPUT_NOT_FOUND"

    # Disk-backed TTL: in-memory hit expires and removes disk file
    storage = tmp_path / "outputs"
    clock[0] = 2_000.0
    disk_cache = OutputCache(storage_dir=storage, ttl_seconds=60.0)
    oid1 = disk_cache.store(_make_streams("from-mem-and-disk\n"))
    file1 = storage / f"{oid1}.json"
    assert file1.is_file()
    clock[0] = 2_061.0
    with pytest.raises(GhosthandError) as exc_hit:
        disk_cache.page(oid1, "stdout", 0, 100, 100)
    assert exc_hit.value.error_code == "OUTPUT_NOT_FOUND"
    assert not file1.exists()

    # Disk-backed TTL: cold miss on fresh instance expires and removes disk file
    clock[0] = 3_000.0
    oid2 = disk_cache.store(_make_streams("cold-disk-entry\n"))
    file2 = storage / f"{oid2}.json"
    assert file2.is_file()
    fresh = OutputCache(storage_dir=storage, ttl_seconds=60.0)
    clock[0] = 3_061.0
    with pytest.raises(GhosthandError) as exc_cold:
        fresh.page(oid2, "stdout", 0, 100, 100)
    assert exc_cold.value.error_code == "OUTPUT_NOT_FOUND"
    assert not file2.exists()

    # Stale matching .tmp file and expired corrupt .json file are pruned on store(),
    # while unrelated .tmp files are left untouched.
    stale_tmp = storage / ("a" * 32 + ".123.deadbeef.tmp")
    stale_tmp.write_text("partial", encoding="utf-8")
    os.utime(stale_tmp, (1_000.0, 1_000.0))
    unrelated_tmp = storage / "user-notes.tmp"
    unrelated_tmp.write_text("keep-me", encoding="utf-8")
    os.utime(unrelated_tmp, (1_000.0, 1_000.0))
    corrupt_expired = storage / ("b" * 32 + ".json")
    corrupt_expired.write_text("{corrupt", encoding="utf-8")
    os.utime(corrupt_expired, (1_000.0, 1_000.0))
    clock[0] = 4_000.0
    oid3 = fresh.store(_make_streams("fresh\n"))
    assert not stale_tmp.exists()
    assert unrelated_tmp.exists()
    assert not corrupt_expired.exists()
    assert (storage / f"{oid3}.json").is_file()


def test_output_cache_fifo_eviction_on_disk(tmp_path: Path, monkeypatch):
    storage = tmp_path / "outputs"
    clock = [10_000.0]
    monkeypatch.setattr(exec_output.time, "time", lambda: clock[0])

    cache = OutputCache(storage_dir=storage, max_entries=3, ttl_seconds=3600.0)
    oids: list[str] = []
    for idx in range(5):
        clock[0] += 1.0
        oids.append(cache.store(_make_streams(f"entry-{idx}\n")))

    remaining_files = sorted(p.stem for p in storage.glob("*.json"))
    assert set(remaining_files) == set(oids[2:])

    fresh = OutputCache(storage_dir=storage, max_entries=3, ttl_seconds=3600.0)
    for evicted_oid in oids[:2]:
        with pytest.raises(GhosthandError) as exc:
            fresh.page(evicted_oid, "stdout", 0, 100, 100)
        assert exc.value.error_code == "OUTPUT_NOT_FOUND"
    for idx, kept_oid in enumerate(oids[2:], start=2):
        assert fresh.page(kept_oid, "stdout", 0, 100, 100)["content"] == f"entry-{idx}\n"


def test_output_cache_deterministic_fifo_under_frozen_clock_and_descending_uuids(
    tmp_path: Path, monkeypatch
):
    storage = tmp_path / "state" / "outputs" / "scope1234567890ab"
    monkeypatch.setattr(exec_output.time, "time", lambda: 50_000.0)

    # Descending UUIDs would reverse FIFO order if eviction broke ties by filename.
    cache = OutputCache(storage_dir=storage, max_entries=8, ttl_seconds=3600.0)
    stored: list[str] = []
    for idx in range(1, 10):
        # Consume one UUID for output_id and one for tmp suffix per store().
        oid_hex = f"{(0xF - idx):x}" * 32
        tmp_hex = f"{idx:032x}"
        call_iter = iter([SimpleNamespace(hex=oid_hex), SimpleNamespace(hex=tmp_hex)])
        monkeypatch.setattr(exec_output, "uuid4", lambda it=call_iter: next(it))
        stored.append(cache.store(_make_streams(f"entry #{idx}\n")))

    # Entry #1 must be evicted from BOTH memory and disk; entries #2..#9 must remain.
    assert set(cache._entries) == set(stored[1:])
    assert {p.stem for p in storage.glob("*.json")} == set(stored[1:])
    with pytest.raises(GhosthandError) as exc_mem:
        cache.page(stored[0], "stdout", 0, 100, 100)
    assert exc_mem.value.error_code == "OUTPUT_NOT_FOUND"

    # Reloading in a fresh OutputCache sees entries #2..#9 and continues seq monotonically.
    reloaded = OutputCache(storage_dir=storage, max_entries=8, ttl_seconds=3600.0)
    with pytest.raises(GhosthandError) as exc_disk:
        reloaded.page(stored[0], "stdout", 0, 100, 100)
    assert exc_disk.value.error_code == "OUTPUT_NOT_FOUND"
    for idx, oid in enumerate(stored[1:], start=2):
        assert reloaded.page(oid, "stdout", 0, 100, 100)["content"] == f"entry #{idx}\n"

    oid10_hex = "0" * 32
    tmp10_hex = "1" * 32
    call_iter10 = iter([SimpleNamespace(hex=oid10_hex), SimpleNamespace(hex=tmp10_hex)])
    monkeypatch.setattr(exec_output, "uuid4", lambda: next(call_iter10))
    oid10 = reloaded.store(_make_streams("entry #10\n"))
    assert json.loads((storage / f"{oid10}.json").read_text(encoding="utf-8"))["seq"] == 10
    assert stored[1] not in reloaded._entries
    assert not (storage / f"{stored[1]}.json").exists()
    assert {p.stem for p in storage.glob("*.json")} == set(stored[2:] + [oid10])

    # Disk pruning must also pop evicted IDs from self._entries when another writer added a newer file.
    external_oid = "a" * 31 + "1"
    (storage / f"{external_oid}.json").write_text(
        json.dumps(
            {
                "version": 1,
                "created_at": 50_000.0,
                "seq": 11,
                "streams": {
                    "stdout": {"content": "ext\n", "total": 4, "omitted_range": None},
                    "stderr": {"content": "", "total": 0, "omitted_range": None},
                },
            }
        ),
        encoding="utf-8",
    )
    reloaded._prune_disk(storage, 50_000.0)
    assert stored[2] not in reloaded._entries
    assert not (storage / f"{stored[2]}.json").exists()


def test_output_cache_init_validation():
    bad_max_values: tuple[Any, ...] = (0, -1, True, False, 1.5)
    for bad_max in bad_max_values:
        with pytest.raises(ValueError, match="max_entries"):
            OutputCache(max_entries=bad_max)
    bad_ttl_values: tuple[Any, ...] = (
        0,
        -1.0,
        True,
        False,
        float("inf"),
        float("-inf"),
        float("nan"),
    )
    for bad_ttl in bad_ttl_values:
        with pytest.raises(ValueError, match="ttl_seconds"):
            OutputCache(ttl_seconds=bad_ttl)


async def test_daemon_output_persists_across_reload_restart_and_isolates_projects(
    tmp_path: Path, monkeypatch, process
):
    monkeypatch.setenv("GHOSTHAND_STATE_DIR", str(tmp_path / "state"))
    monkeypatch.setenv("APPDATA", str(tmp_path / "config"))
    monkeypatch.setenv("XDG_CONFIG_HOME", str(tmp_path / "config"))
    for name in ("SSH_HOST", "SSH_USER", "REMOTE_PROJECT_ROOT", "SSH_MCP_ENABLE_SUDO"):
        monkeypatch.delenv(name, raising=False)

    proj_a = tmp_path / "proj_a"
    proj_b = tmp_path / "proj_b"
    proj_a.mkdir()
    proj_b.mkdir()
    (proj_a / ".ghosthand.env").write_text(ENV_TEXT, encoding="utf-8")
    (proj_b / ".ghosthand.env").write_text(ENV_TEXT, encoding="utf-8")

    payload = "".join(f"proj-a-line-{i:04d}\n" for i in range(2_000))

    sftp = SimpleNamespace(
        realpath=AsyncMock(return_value="/srv/app"),
        isdir=AsyncMock(return_value=True),
        exit=lambda: None,
        wait_closed=AsyncMock(),
    )
    connection = SimpleNamespace(
        is_closed=lambda: False,
        start_sftp_client=AsyncMock(return_value=sftp),
        create_process=AsyncMock(return_value=process(payload, "err-a\n")),
        close=lambda: None,
        wait_closed=AsyncMock(),
    )
    connect_mock = AsyncMock(return_value=connection)
    monkeypatch.setattr("ghosthand.project.asyncssh.connect", connect_mock)

    async with _running_daemon() as (_, state1, task1):
        exec_reply = await _send(
            state1,
            {
                "action": "exec",
                "project_dir": str(proj_a),
                "params": {"command": "emit"},
            },
        )
        assert exec_reply["ok"] is True
        output_id = exec_reply["result"]["output_id"]
        assert isinstance(output_id, str) and len(output_id) == 32
        assert connect_mock.await_count == 1

        # daemon.reload closes all sessions; subsequent output read hits disk without reconnecting.
        reload_reply = await _send(state1, {"action": "daemon.reload"})
        assert reload_reply["ok"] is True
        assert reload_reply["result"]["closed_sessions"] == 1

        connect_mock.side_effect = AssertionError("ssh_output must not open an SSH connection")
        after_reload = await _send(
            state1,
            {
                "action": "output",
                "project_dir": str(proj_a),
                "params": {"output_id": output_id, "offset": 0, "length": 1_000},
            },
        )
        assert after_reload["ok"] is True
        assert after_reload["result"]["content"].startswith("proj-a-line-0000\n")

        stop_reply = await _send(state1, {"action": "daemon.stop"})
        assert stop_reply["ok"] is True
        await asyncio.wait_for(task1, 5)

    # Start a completely fresh Daemon instance; Project A's output_id survives, Project B cannot read it.
    async with _running_daemon() as (_, state2, _task2):
        after_restart = await _send(
            state2,
            {
                "action": "output",
                "project_dir": str(proj_a),
                "params": {"output_id": output_id, "offset": 0, "length": 1_000},
            },
        )
        assert after_restart["ok"] is True
        assert after_restart["result"]["content"] == after_reload["result"]["content"]
        assert after_restart["result"]["total_chars"] == len(payload)

        stderr_after_restart = await _send(
            state2,
            {
                "action": "output",
                "project_dir": str(proj_a),
                "params": {"output_id": output_id, "stream": "stderr"},
            },
        )
        assert stderr_after_restart["ok"] is True
        assert stderr_after_restart["result"]["content"] == "err-a\n"

        proj_b_reply = await _send(
            state2,
            {
                "action": "output",
                "project_dir": str(proj_b),
                "params": {"output_id": output_id},
            },
        )
        assert proj_b_reply["ok"] is False
        assert proj_b_reply["error"]["error_code"] == "OUTPUT_NOT_FOUND"


def test_output_cache_rejects_invalid_ids_corrupt_json_and_symlinks(
    tmp_path: Path, monkeypatch
):
    storage = tmp_path / "outputs"
    storage.mkdir()
    cache = OutputCache(storage_dir=storage)

    # Invalid output_id values must fail before any path join or lookup.
    for bad_id in (
        "",
        "../evil",
        "a/../b",
        "z" * 32,
        "A" * 32,
        "0" * 31,
        "0" * 33,
        "0" * 31 + "/",
    ):
        with pytest.raises(GhosthandError) as exc:
            cache.page(bad_id, "stdout", 0, 100, 100)
        assert exc.value.error_code == "OUTPUT_NOT_FOUND"

    # Corrupt JSON / schema violations must return OUTPUT_NOT_FOUND without crashing.
    now = 10_000.0
    monkeypatch.setattr(exec_output.time, "time", lambda: now)
    bad_payloads = [
        "{not json",
        "[" * 2_500 + "]" * 2_500,  # Deeply nested JSON (RecursionError)
        (
            '{"version": 1, "created_at": '
            + ("9" * 401)
            + ', "streams": {"stdout": {"content": "", "total": 0, "omitted_range": null}, '
            '"stderr": {"content": "", "total": 0, "omitted_range": null}}}'
        ),  # OverflowError
        (
            '{"version": 1, "created_at": 10000.0, "streams": '
            '{"stdout": {"content": "bad\\ud800surrogate", "total": 13, "omitted_range": null}, '
            '"stderr": {"content": "", "total": 0, "omitted_range": null}}}'
        ),  # Lone surrogate
        json.dumps({"version": 2, "created_at": now, "streams": {}}),
        json.dumps({"version": True, "created_at": now, "streams": {}}),
        json.dumps({"version": 1, "created_at": "bad", "streams": {}}),
        json.dumps({"version": 1, "created_at": float("nan"), "streams": {}}),
        json.dumps(
            {
                "version": 1,
                "created_at": now + 61.0,  # Absurd future timestamp
                "streams": {
                    "stdout": {"content": "ok", "total": 2, "omitted_range": None},
                    "stderr": {"content": "", "total": 0, "omitted_range": None},
                },
            }
        ),
        json.dumps(
            {
                "version": 1,
                "created_at": now,
                "seq": True,
                "streams": {
                    "stdout": {"content": "ok", "total": 2, "omitted_range": None},
                    "stderr": {"content": "", "total": 0, "omitted_range": None},
                },
            }
        ),
        json.dumps(
            {
                "version": 1,
                "created_at": now,
                "streams": {
                    "stdout": {"content": "ok", "total": 2, "omitted_range": None}
                },
            }
        ),
        json.dumps(
            {
                "version": 1,
                "created_at": now,
                "streams": {
                    "stdout": {"content": "ok", "total": -1, "omitted_range": None},
                    "stderr": {"content": "", "total": 0, "omitted_range": None},
                },
            }
        ),
        json.dumps(
            {
                "version": 1,
                "created_at": now,
                "streams": {
                    "stdout": {"content": "hello", "total": 2, "omitted_range": None},
                    "stderr": {"content": "", "total": 0, "omitted_range": None},
                },
            }
        ),
        json.dumps(
            {
                "version": 1,
                "created_at": now,
                "streams": {
                    "stdout": {"content": "ok", "total": 2, "omitted_range": [5, 2]},
                    "stderr": {"content": "", "total": 0, "omitted_range": None},
                },
            }
        ),
        json.dumps(
            {
                "version": 1,
                "created_at": now,
                "streams": {
                    "stdout": {"content": "ok", "total": 2, "omitted_range": [0, 3]},
                    "stderr": {"content": "", "total": 0, "omitted_range": None},
                },
            }
        ),
        json.dumps(
            {
                "version": 1,
                "created_at": now,
                "streams": {
                    "stdout": {"content": "ok", "total": 2, "omitted_range": [False, 1]},
                    "stderr": {"content": "", "total": 0, "omitted_range": None},
                },
            }
        ),
    ]
    for idx, body in enumerate(bad_payloads):
        oid = f"{idx:032x}"
        (storage / f"{oid}.json").write_text(body, encoding="utf-8")
        with pytest.raises(GhosthandError) as exc:
            cache.page(oid, "stdout", 0, 100, 100)
        assert exc.value.error_code == "OUTPUT_NOT_FOUND"

    # Oversized cache file (> 4 MiB) is rejected before json.loads().
    oversized_oid = "e" * 32
    oversized_path = storage / f"{oversized_oid}.json"
    oversized_path.write_bytes(b" " * (exec_output._MAX_CACHE_FILE_BYTES + 16))
    with pytest.raises(GhosthandError) as exc_big:
        cache.page(oversized_oid, "stdout", 0, 100, 100)
    assert exc_big.value.error_code == "OUTPUT_NOT_FOUND"

    # store() must not crash when pruning alongside huge/deeply nested/oversized corrupt files.
    surviving_oid = cache.store(_make_streams("healthy\n"))
    assert cache.page(surviving_oid, "stdout", 0, 100, 100)["content"] == "healthy\n"

    # Deterministic symlink rejection via lstat (covers Windows environments without symlink privileges).
    real_oid = cache.store(_make_streams("secret-target\n"))
    target_file = storage / f"{real_oid}.json"
    real_lstat = os.lstat

    def fake_lstat_file_symlink(path, *args, **kwargs):
        if Path(path) == target_file:
            return SimpleNamespace(st_mode=stat.S_IFLNK | 0o777, st_mtime=0.0)
        return real_lstat(path, *args, **kwargs)

    fresh = OutputCache(storage_dir=storage)
    with monkeypatch.context() as mp:
        mp.setattr(exec_output.os, "lstat", fake_lstat_file_symlink)
        with pytest.raises(GhosthandError) as exc:
            fresh.page(real_oid, "stdout", 0, 100, 100)
        assert exc.value.error_code == "OUTPUT_NOT_FOUND"

    def fake_lstat_dir_symlink(path, *args, **kwargs):
        if Path(path) == storage:
            return SimpleNamespace(st_mode=stat.S_IFLNK | 0o777, st_mtime=0.0)
        return real_lstat(path, *args, **kwargs)

    with monkeypatch.context() as mp:
        mp.setattr(exec_output.os, "lstat", fake_lstat_dir_symlink)
        with pytest.raises(GhosthandError) as exc:
            fresh.page(real_oid, "stdout", 0, 100, 100)
        assert exc.value.error_code == "OUTPUT_NOT_FOUND"
        # store() skips disk write safely when storage_dir is a symlink, still works in memory.
        mem_only_oid = fresh.store(_make_streams("symlink-dir-mem\n"))
        assert not (storage / f"{mem_only_oid}.json").exists()
        assert fresh.page(mem_only_oid, "stdout", 0, 100, 100)["content"] == "symlink-dir-mem\n"

    # Also test real OS symlinks when the environment permits creating them.
    real_target = tmp_path / "outside.json"
    real_target.write_text(target_file.read_text(encoding="utf-8"), encoding="utf-8")
    sym_oid = "f" * 32
    sym_file = storage / f"{sym_oid}.json"
    try:
        os.symlink(real_target, sym_file)
    except OSError:
        return
    with pytest.raises(GhosthandError) as exc:
        OutputCache(storage_dir=storage).page(sym_oid, "stdout", 0, 100, 100)
    assert exc.value.error_code == "OUTPUT_NOT_FOUND"


def test_output_cache_rejects_ancestor_junctions_posix_uid_and_o_excl_collision(
    tmp_path: Path, monkeypatch
):
    state_root = tmp_path / "state"
    outputs_dir = state_root / "outputs"
    scope_dir = outputs_dir / "abcdef0123456789"

    # 1. Parent (outputs/) or grandparent (state_dir) as junction/symlink skips mkdir, write, and read.
    for unsafe_ancestor in (state_root, outputs_dir, scope_dir):
        unsafe_ancestor.parent.mkdir(parents=True, exist_ok=True)
        unsafe_ancestor.mkdir(exist_ok=True)
        with monkeypatch.context() as mp:
            mp.setattr(
                exec_output.os.path,
                "isjunction",
                lambda p, target=unsafe_ancestor: Path(p) == target,
                raising=False,
            )
            cache = OutputCache(storage_dir=scope_dir)
            oid = cache.store(_make_streams("mem-only\n"))
            assert not (scope_dir / f"{oid}.json").exists()
            assert cache.page(oid, "stdout", 0, 100, 100)["content"] == "mem-only\n"

    # Persist a valid entry while all ancestors are safe, then verify junction blocks cold reads.
    good_cache = OutputCache(storage_dir=scope_dir)
    real_oid = good_cache.store(_make_streams("disk-entry\n"))
    assert (scope_dir / f"{real_oid}.json").is_file()

    for unsafe_ancestor in (state_root, outputs_dir, scope_dir):
        with monkeypatch.context() as mp:
            mp.setattr(
                exec_output.os.path,
                "isjunction",
                lambda p, target=unsafe_ancestor: Path(p) == target,
                raising=False,
            )
            with pytest.raises(GhosthandError) as exc:
                OutputCache(storage_dir=scope_dir).page(real_oid, "stdout", 0, 100, 100)
            assert exc.value.error_code == "OUTPUT_NOT_FOUND"

    # 2. O_EXCL collision must NOT unlink the preexisting file.
    collision_oid = "c" * 32
    collision_suffix = "12345678"
    preexisting_tmp = scope_dir / f"{collision_oid}.{os.getpid()}.{collision_suffix}.tmp"
    preexisting_tmp.write_text("do-not-delete", encoding="utf-8")
    with monkeypatch.context() as mp:
        seq_uuids = iter(
            [
                SimpleNamespace(hex=collision_oid),
                SimpleNamespace(hex=collision_suffix + "0" * 24),
            ]
        )
        mp.setattr(exec_output, "uuid4", lambda: next(seq_uuids))
        got_oid = good_cache.store(_make_streams("collision-mem\n"))
    assert got_oid == collision_oid
    assert preexisting_tmp.read_text(encoding="utf-8") == "do-not-delete"
    assert good_cache.page(collision_oid, "stdout", 0, 100, 100)["content"] == "collision-mem\n"

    # 3. POSIX ownership (fstat + dir uid) and chmod failure checks.
    real_lstat = os.lstat
    real_fstat = os.fstat

    def stat_with_uid(st: os.stat_result, uid: int) -> SimpleNamespace:
        return SimpleNamespace(
            st_mode=st.st_mode,
            st_uid=uid,
            st_size=st.st_size,
            st_mtime=st.st_mtime,
            st_reparse_tag=getattr(st, "st_reparse_tag", 0),
        )

    with monkeypatch.context() as mp:
        mp.setattr(exec_output.os, "name", "posix")
        mp.setattr(exec_output.os, "getuid", lambda: 1000, raising=False)
        mp.setattr(
            exec_output.os,
            "lstat",
            lambda p, *a, **kw: stat_with_uid(
                real_lstat(p, *a, **kw),
                2000 if os.fspath(p) == os.fspath(scope_dir) else 1000,
            ),
        )
        # Wrong dir owner blocks both read and write.
        with pytest.raises(GhosthandError) as exc_dir_uid:
            OutputCache(storage_dir=scope_dir).page(real_oid, "stdout", 0, 100, 100)
        assert exc_dir_uid.value.error_code == "OUTPUT_NOT_FOUND"
        skipped_oid = OutputCache(storage_dir=scope_dir).store(_make_streams("wrong-uid\n"))
    assert not (scope_dir / f"{skipped_oid}.json").exists()

    with monkeypatch.context() as mp:
        mp.setattr(exec_output.os, "name", "posix")
        mp.setattr(exec_output.os, "getuid", lambda: 1000, raising=False)
        mp.setattr(
            exec_output.os,
            "lstat",
            lambda p, *a, **kw: stat_with_uid(real_lstat(p, *a, **kw), 1000),
        )
        mp.setattr(
            exec_output.os,
            "fstat",
            lambda fd: stat_with_uid(real_fstat(fd), 2000),
        )
        # Wrong file owner seen via fstat(fd) rejects read.
        with pytest.raises(GhosthandError) as exc_fstat_uid:
            OutputCache(storage_dir=scope_dir).page(real_oid, "stdout", 0, 100, 100)
        assert exc_fstat_uid.value.error_code == "OUTPUT_NOT_FOUND"

    with monkeypatch.context() as mp:
        mp.setattr(exec_output.os, "name", "posix")
        mp.setattr(exec_output.os, "getuid", lambda: 1000, raising=False)
        mp.setattr(
            exec_output.os,
            "lstat",
            lambda p, *a, **kw: stat_with_uid(real_lstat(p, *a, **kw), 1000),
        )

        def fail_chmod(*_args, **_kwargs):
            raise PermissionError("chmod denied")

        mp.setattr(exec_output.os, "chmod", fail_chmod)
        # chmod failure cleanly skips disk write without crashing store().
        chmod_fail_oid = OutputCache(storage_dir=scope_dir).store(_make_streams("no-chmod\n"))
    assert not (scope_dir / f"{chmod_fail_oid}.json").exists()


def test_output_cache_disk_write_failure_is_best_effort(
    tmp_path: Path, monkeypatch, caplog
):
    storage = tmp_path / "outputs"
    cache = OutputCache(storage_dir=storage)

    def fail_open(*_args, **_kwargs):
        raise PermissionError("disk is read-only")

    monkeypatch.setattr(exec_output.os, "open", fail_open)
    with caplog.at_level(logging.WARNING, logger="ghosthand"):
        oid = cache.store(_make_streams("still-in-memory\n"))

    assert len(oid) == 32
    assert cache.page(oid, "stdout", 0, 100, 100)["content"] == "still-in-memory\n"
    assert any("Failed to persist output cache entry" in rec.message for rec in caplog.records)


def test_ipc_spawn_windows_breakaway_and_fallback(tmp_path: Path, monkeypatch):
    resolved_state = (tmp_path / "state").resolve()
    mkdir_calls: list[tuple[bool, bool]] = []

    class FakeStateDir:
        def mkdir(self, *, parents: bool = False, exist_ok: bool = False) -> None:
            mkdir_calls.append((parents, exist_ok))

        def __str__(self) -> str:
            return str(resolved_state)

    fake_dir = FakeStateDir()
    monkeypatch.setenv("GHOSTHAND_STATE_DIR", str(resolved_state))
    monkeypatch.setattr(ipc, "state_dir", lambda: fake_dir)
    monkeypatch.setattr(ipc.os, "name", "nt")
    base_flags = (
        ipc._DETACHED_PROCESS
        | ipc._CREATE_NO_WINDOW
        | ipc._CREATE_NEW_PROCESS_GROUP
    )
    breakaway_flags = base_flags | ipc._CREATE_BREAKAWAY_FROM_JOB
    assert ipc._CREATE_BREAKAWAY_FROM_JOB == 0x01000000

    # 1. First attempt passes CREATE_BREAKAWAY_FROM_JOB.
    calls: list[dict] = []
    sentinel = object()

    def fake_popen_ok(cmd, **kwargs):
        calls.append({"cmd": cmd, **kwargs})
        return sentinel

    monkeypatch.setattr(ipc.subprocess, "Popen", fake_popen_ok)
    assert ipc._spawn() is sentinel
    assert len(calls) == 1
    assert calls[0]["cwd"] is fake_dir
    assert calls[0]["env"]["GHOSTHAND_STATE_DIR"] == str(resolved_state)
    assert calls[0]["creationflags"] == breakaway_flags
    assert calls[0]["start_new_session"] is False

    # 2. Fallback to base_flags when Job Object denies breakaway (WinError 5 / PermissionError).
    calls.clear()

    def fake_popen_denied(cmd, **kwargs):
        calls.append({"cmd": cmd, **kwargs})
        if len(calls) == 1:
            exc = PermissionError(13, "Access is denied")
            exc.winerror = 5
            raise exc
        return sentinel

    monkeypatch.setattr(ipc.subprocess, "Popen", fake_popen_denied)
    assert ipc._spawn() is sentinel
    assert len(calls) == 2
    assert calls[0]["creationflags"] == breakaway_flags
    assert calls[1]["creationflags"] == base_flags
    assert calls[1]["start_new_session"] is False

    # 3. Non-access-denied OSError (e.g. FileNotFoundError) is NOT swallowed by _spawn().
    calls.clear()

    def fake_popen_missing(cmd, **kwargs):
        calls.append({"cmd": cmd, **kwargs})
        raise FileNotFoundError(2, "No such file or directory")

    monkeypatch.setattr(ipc.subprocess, "Popen", fake_popen_missing)
    with pytest.raises(FileNotFoundError):
        ipc._spawn()
    assert len(calls) == 1

    # 4. Non-Windows keeps creationflags=0 and start_new_session=True.
    calls.clear()
    monkeypatch.setattr(ipc.os, "name", "posix")
    monkeypatch.setattr(ipc.subprocess, "Popen", fake_popen_ok)
    assert ipc._spawn() is sentinel
    assert len(calls) == 1
    assert calls[0]["creationflags"] == 0
    assert calls[0]["start_new_session"] is True
    assert subprocess.DEVNULL == calls[0]["stdin"]
    assert len(mkdir_calls) == 4


def test_ipc_start_daemon_wraps_spawn_oserror_and_cli_json_formats_it(
    tmp_path: Path, monkeypatch, capsys
):
    resolved_state = (tmp_path / "state").resolve()

    class FakeStateDir:
        def mkdir(self, *, parents: bool = False, exist_ok: bool = False) -> None:
            pass

        def __str__(self) -> str:
            return str(resolved_state)

    monkeypatch.setattr(ipc, "state_dir", lambda: FakeStateDir())
    monkeypatch.setattr(ipc, "_connect_running", lambda: None)
    monkeypatch.setattr(ipc, "daemon_running", lambda: False)

    # 1. Repeated PermissionError on both Windows Popen attempts -> DAEMON_START_FAILED + clean CLI JSON.
    attempts: list[dict] = []

    def fail_both_permission(cmd, **kwargs):
        attempts.append({"cmd": cmd, **kwargs})
        exc = PermissionError(13, "Access is denied")
        exc.winerror = 5
        raise exc

    with monkeypatch.context() as mp:
        mp.setattr(ipc.os, "name", "nt")
        mp.setattr(ipc.subprocess, "Popen", fail_both_permission)
        with pytest.raises(ipc.ClientError) as exc_perm:
            ipc._start_daemon()
        assert exc_perm.value.error_code == "DAEMON_START_FAILED"
        assert "Failed to start ghosthand daemon" in str(exc_perm.value)
        assert len(attempts) == 2

        attempts.clear()
        assert cli.main(["daemon", "start", "--json"]) == 1
        captured = capsys.readouterr()
        assert captured.out == ""
        err_payload = json.loads(captured.err)
        assert err_payload["error_code"] == "DAEMON_START_FAILED"
        assert "Failed to start ghosthand daemon" in err_payload["message"]
        assert len(attempts) == 2

    # 2. Missing executable FileNotFoundError -> DAEMON_START_FAILED.
    def fail_missing(_cmd, **_kwargs):
        raise FileNotFoundError(2, "No such file or directory")

    with monkeypatch.context() as mp:
        mp.setattr(ipc.subprocess, "Popen", fail_missing)
        with pytest.raises(ipc.ClientError) as exc_missing:
            ipc._start_daemon()
        assert exc_missing.value.error_code == "DAEMON_START_FAILED"
        assert "Failed to start ghosthand daemon" in str(exc_missing.value)


def test_ipc_relative_state_dir_resolves_to_absolute_for_spawn(
    tmp_path: Path, monkeypatch
):
    monkeypatch.chdir(tmp_path)
    monkeypatch.setenv("GHOSTHAND_STATE_DIR", "relative-state-dir")

    expected = (tmp_path / "relative-state-dir").resolve()
    assert ipc.state_dir() == expected
    assert ipc.state_dir().is_absolute()

    calls: list[dict] = []
    sentinel = object()

    def fake_popen(cmd, **kwargs):
        calls.append({"cmd": cmd, **kwargs})
        return sentinel

    monkeypatch.setattr(ipc.subprocess, "Popen", fake_popen)
    assert ipc._spawn() is sentinel
    assert len(calls) == 1
    assert calls[0]["cwd"] == expected
    assert calls[0]["env"]["GHOSTHAND_STATE_DIR"] == str(expected)
    assert Path(calls[0]["env"]["GHOSTHAND_STATE_DIR"]).is_absolute()
    assert expected.is_dir()


def test_cli_daemon_start_text_and_json(monkeypatch, capsys, tmp_path: Path):
    calls: list[dict] = []
    status_payload = {
        "pid": 1234,
        "port": 5678,
        "uptime_seconds": 3,
        "idle_seconds": 0,
        "idle_timeout_seconds": 1200,
        "config_path": "C:/cfg/config.toml",
        "sessions": [],
    }

    def fake_request(action, params=None, *, project_dir=None, start=True, on_event=None):
        calls.append(
            {
                "action": action,
                "params": params,
                "project_dir": project_dir,
                "start": start,
                "on_event": on_event,
            }
        )
        return status_payload

    monkeypatch.setattr(cli, "request", fake_request)

    assert cli.main(["daemon", "start"]) == 0
    out = capsys.readouterr().out
    assert "running pid=1234 port=5678 uptime=3s idle=0s idle_timeout=1200s" in out
    assert calls[-1] == {
        "action": "daemon.status",
        "params": None,
        "project_dir": None,
        "start": True,
        "on_event": None,
    }

    assert cli.main(["daemon", "start", "--json"]) == 0
    parsed = json.loads(capsys.readouterr().out)
    assert parsed == {"running": True, **status_payload}
    assert calls[-1]["action"] == "daemon.status"
    assert calls[-1]["start"] is True

    # Non-project subcommand still rejects -C.
    assert cli.main(["-C", str(tmp_path), "daemon", "start"]) == 1
    assert "ERROR [INVALID_ARGUMENT]" in capsys.readouterr().err


def test_cli_output_reads_local_cache_directly_when_daemon_not_running(
    tmp_path: Path, monkeypatch, capsys
):
    state_dir = tmp_path / "state"
    monkeypatch.setenv("GHOSTHAND_STATE_DIR", str(state_dir))
    for name in ("SSH_HOST", "SSH_USER", "REMOTE_PROJECT_ROOT", "SSH_MAX_OUTPUT_CHARS"):
        monkeypatch.delenv(name, raising=False)

    monkeypatch.setattr(
        ipc,
        "_spawn",
        lambda: pytest.fail("cli output must not spawn a daemon when none is running"),
    )

    proj = tmp_path / "Proj"
    sub = proj / "sub" / "nested"
    sub.mkdir(parents=True)
    (proj / ".ghosthand.env").write_text(
        "SSH_HOST=file.example\nSSH_USER=dev\nREMOTE_PROJECT_ROOT=/srv/app\n"
        "SSH_MAX_OUTPUT_CHARS=1200\n",
        encoding="utf-8",
    )

    stdout_text = "".join(f"row-{i:04d}中文\n" for i in range(400))
    stderr_text = "err-line-1\nerr-line-2\n"
    cache = OutputCache(storage_dir=ipc.output_cache_dir(proj))
    oid = cache.store(_make_streams(stdout_text, stderr_text, limit=1_200))
    assert not ipc.daemon_running()

    # 1. Text mode --omitted-only from project root without starting a daemon.
    assert cli.main(["-C", str(proj), "output", oid, "--omitted-only"]) == 0
    captured = capsys.readouterr()
    assert captured.err == ""
    lines = captured.out.splitlines()
    assert lines[0].startswith("# stream=stdout ")
    assert "omitted_only=true" in lines[0]
    assert lines[-1].startswith("[stream=stdout ")
    assert not ipc.daemon_running()
    assert not (state_dir / ipc.STATE_FILE).exists()

    # 2. --json mode: default (no --length) uses min(8000, SSH_MAX_OUTPUT_CHARS=1200) with no clamp;
    # explicit --length widens up to 200000; --length > 200000 clamps with explicit length_clamped_from.
    assert (
        cli.main(
            [
                "-C",
                str(proj),
                "output",
                oid,
                "--omitted-only",
                "--json",
            ]
        )
        == 0
    )
    page1 = json.loads(capsys.readouterr().out)
    assert page1["target"] == "dev@file.example:22"
    assert page1["output_id"] == oid
    assert isinstance(page1["request_id"], str) and len(page1["request_id"]) == 12
    assert page1["stream"] == "stdout"
    assert page1["omitted_only"] is True
    assert page1["page_limit"] == 1_200
    assert "length_clamped_from" not in page1
    assert len(page1["content"]) <= 1_200
    assert page1["next_offset"] is not None

    assert (
        cli.main(
            [
                "-C",
                str(proj),
                "output",
                oid,
                "--omitted-only",
                "--length",
                "5000",
                "--json",
            ]
        )
        == 0
    )
    widened = json.loads(capsys.readouterr().out)
    assert widened["page_limit"] == 5_000
    assert "length_clamped_from" not in widened
    assert len(widened["content"]) > 1_200

    assert (
        cli.main(
            [
                "-C",
                str(proj),
                "output",
                oid,
                "--omitted-only",
                "--length",
                "250000",
            ]
        )
        == 0
    )
    clamped_lines = capsys.readouterr().out.splitlines()
    assert "page_limit=200000(clamped_from=250000)" in clamped_lines[0]
    assert "page_limit=200000(clamped_from=250000)" in clamped_lines[-1]

    assert (
        cli.main(
            [
                "-C",
                str(proj),
                "output",
                oid,
                "--omitted-only",
                "--offset",
                str(page1["next_offset"]),
                "--length",
                "400",
                "--json",
            ]
        )
        == 0
    )
    page2 = json.loads(capsys.readouterr().out)
    assert page2["offset"] == page1["next_offset"]
    assert len(page2["content"]) <= 400

    assert (
        cli.main(
            [
                "-C",
                str(proj),
                "output",
                oid,
                "--stream",
                "stderr",
                "--json",
            ]
        )
        == 0
    )
    err_page = json.loads(capsys.readouterr().out)
    assert err_page["stream"] == "stderr"
    assert err_page["content"] == stderr_text
    assert err_page["next_offset"] is None

    # 3. Subdirectory upward search (-C <proj>/sub/nested and cwd=<proj>/sub/nested) resolves same cache dir.
    assert cli.main(["-C", str(sub), "output", oid, "--stream", "stderr", "--json"]) == 0
    assert json.loads(capsys.readouterr().out)["content"] == stderr_text
    monkeypatch.chdir(sub)
    assert cli.main(["output", oid, "--stream", "stderr", "--json"]) == 0
    assert json.loads(capsys.readouterr().out)["content"] == stderr_text
    if os.name == "nt":
        assert ipc.output_cache_dir(Path(str(proj).lower())) == ipc.output_cache_dir(
            Path(str(proj).upper())
        )
    assert not ipc.daemon_running()


def test_cli_output_local_errors_never_spawn_daemon(
    tmp_path: Path, monkeypatch, capsys
):
    state_dir = tmp_path / "state"
    monkeypatch.setenv("GHOSTHAND_STATE_DIR", str(state_dir))
    monkeypatch.setattr(
        ipc,
        "_spawn",
        lambda: pytest.fail("local output error path must not spawn a daemon"),
    )

    proj = tmp_path / "proj"
    proj.mkdir()
    (proj / ".ghosthand.env").write_text(
        "WSL_DISTRO=*\nREMOTE_PROJECT_ROOT=/home/dev/app\n",
        encoding="utf-8",
    )

    # 1. Missing and invalid output_id (text + JSON).
    missing_oid = "a" * 32
    assert cli.main(["-C", str(proj), "output", missing_oid]) == 1
    assert "ERROR [OUTPUT_NOT_FOUND]" in capsys.readouterr().err

    assert cli.main(["-C", str(proj), "output", "../not-hex", "--json"]) == 1
    captured = capsys.readouterr()
    assert captured.out == ""
    err_json = json.loads(captured.err)
    assert err_json["error_code"] == "OUTPUT_NOT_FOUND"
    assert err_json["details"]["target"] == "wsl:*"
    assert err_json["details"]["output_id"] == "../not-hex"
    assert len(err_json["details"]["request_id"]) == 12

    # 2. Expired output_id unlinks cache file and returns OUTPUT_NOT_FOUND without spawning daemon.
    clock = [10_000.0]
    monkeypatch.setattr(exec_output.time, "time", lambda: clock[0])
    cache = OutputCache(storage_dir=ipc.output_cache_dir(proj), ttl_seconds=3600.0)
    expired_oid = cache.store(_make_streams("ephemeral\n"))
    persisted = ipc.output_cache_dir(proj) / f"{expired_oid}.json"
    assert persisted.is_file()
    clock[0] = 13_601.0
    assert cli.main(["-C", str(proj), "output", expired_oid, "--json"]) == 1
    assert json.loads(capsys.readouterr().err)["error_code"] == "OUTPUT_NOT_FOUND"
    assert not persisted.exists()

    # 3. Invalid offset / length -> INVALID_ARGUMENT without spawning daemon.
    clock[0] = 20_000.0
    valid_oid = cache.store(_make_streams("ok\n"))
    assert cli.main(["-C", str(proj), "output", valid_oid, "--offset=-1"]) == 1
    assert "ERROR [INVALID_ARGUMENT]" in capsys.readouterr().err
    assert (
        cli.main(["-C", str(proj), "output", valid_oid, "--length", "0", "--json"]) == 1
    )
    bad_len = json.loads(capsys.readouterr().err)
    assert bad_len["error_code"] == "INVALID_ARGUMENT"
    assert bad_len["details"]["target"] == "wsl:*"
    assert bad_len["details"]["output_id"] == valid_oid

    # 4. Missing .ghosthand.env ignores caller process env (process_env=False, matching Daemon).
    unconfigured = tmp_path / "empty_dir"
    unconfigured.mkdir()
    monkeypatch.setenv("SSH_HOST", "ambient.example")
    monkeypatch.setenv("SSH_USER", "ambient")
    monkeypatch.setenv("REMOTE_PROJECT_ROOT", "/ambient")
    assert cli.main(["-C", str(unconfigured), "output", valid_oid, "--json"]) == 1
    missing_cfg = json.loads(capsys.readouterr().err)
    assert missing_cfg["error_code"] == "CONFIG_MISSING"
    assert missing_cfg["details"]["target"] is None
    assert missing_cfg["details"]["output_id"] == valid_oid
    assert not ipc.daemon_running()


async def test_cli_output_uses_running_daemon_for_in_memory_entries_and_disk_after_stop(
    tmp_path: Path, monkeypatch, capsys, process
):
    state_dir = tmp_path / "state"
    monkeypatch.setenv("GHOSTHAND_STATE_DIR", str(state_dir))
    monkeypatch.setenv("APPDATA", str(tmp_path / "config"))
    monkeypatch.setenv("XDG_CONFIG_HOME", str(tmp_path / "config"))
    for name in ("SSH_HOST", "SSH_USER", "REMOTE_PROJECT_ROOT", "SSH_MCP_ENABLE_SUDO"):
        monkeypatch.delenv(name, raising=False)

    proj = tmp_path / "proj"
    proj.mkdir()
    (proj / ".ghosthand.env").write_text(ENV_TEXT, encoding="utf-8")

    payload = "".join(f"daemon-line-{i:04d}\n" for i in range(1_200))
    sftp = SimpleNamespace(
        realpath=AsyncMock(return_value="/srv/app"),
        isdir=AsyncMock(return_value=True),
        exit=lambda: None,
        wait_closed=AsyncMock(),
    )
    connection = SimpleNamespace(
        is_closed=lambda: False,
        start_sftp_client=AsyncMock(return_value=sftp),
        create_process=AsyncMock(return_value=process(payload, "")),
        close=lambda: None,
        wait_closed=AsyncMock(),
    )
    monkeypatch.setattr(
        "ghosthand.project.asyncssh.connect", AsyncMock(return_value=connection)
    )
    monkeypatch.setattr(
        ipc,
        "_spawn",
        lambda: pytest.fail("must not spawn another daemon"),
    )

    lock = ipc.try_lock(state_dir / ipc.LOCK_FILE)
    assert lock is not None
    try:
        async with _running_daemon() as (daemon, state, _task):
            assert ipc.daemon_running()
            reply = await _send(
                state,
                {
                    "action": "exec",
                    "project_dir": str(proj),
                    "params": {"command": "emit"},
                },
            )
            assert reply["ok"] is True
            disk_oid = reply["result"]["output_id"]

            # Inject an in-memory-only entry into the live daemon session (no disk file).
            session_project = daemon.sessions[(proj.resolve(), None)].project
            with monkeypatch.context() as mp:
                mp.setattr(
                    exec_output.os,
                    "open",
                    lambda *_a, **_k: (_ for _ in ()).throw(PermissionError("ro")),
                )
                mem_oid = session_project.outputs.store(
                    _make_streams("in-memory-live-only\n")
                )
            assert not (ipc.output_cache_dir(proj) / f"{mem_oid}.json").exists()

            # While daemon is running, cli.main routes through IPC and reads the in-memory entry.
            code_mem = await asyncio.to_thread(
                cli.main, ["-C", str(proj), "output", mem_oid, "--json"]
            )
            assert code_mem == 0
            live_mem_page = json.loads(capsys.readouterr().out)
            assert live_mem_page["content"] == "in-memory-live-only\n"

            code_disk_live = await asyncio.to_thread(
                cli.main,
                ["-C", str(proj), "output", disk_oid, "--length", "500", "--json"],
            )
            assert code_disk_live == 0
            live_disk_page = json.loads(capsys.readouterr().out)
    finally:
        ipc.release_lock(lock)

    assert not ipc.daemon_running()

    # After daemon stops, disk_oid is read directly from disk with identical schema/content,
    # and mem_oid cleanly fails with OUTPUT_NOT_FOUND — neither spawns a daemon.
    assert (
        cli.main(["-C", str(proj), "output", disk_oid, "--length", "500", "--json"])
        == 0
    )
    direct_disk_page = json.loads(capsys.readouterr().out)
    assert {k: v for k, v in direct_disk_page.items() if k != "request_id"} == {
        k: v for k, v in live_disk_page.items() if k != "request_id"
    }

    assert cli.main(["-C", str(proj), "output", mem_oid, "--json"]) == 1
    assert json.loads(capsys.readouterr().err)["error_code"] == "OUTPUT_NOT_FOUND"
    assert not ipc.daemon_running()


def test_large_output_limit_4byte_utf8_persists_within_4mib_and_evicts(tmp_path):
    from ghosthand.exec_output import (
        _MAX_CACHE_FILE_BYTES,
        OutputCache,
        PagedOutputBuffer,
    )

    storage = tmp_path / "state" / "outputs" / "projhash"
    cache = OutputCache(storage_dir=storage)
    emoji_payload = "😀" * 250_000  # 4-byte UTF-8 chars > 200k capture cap

    out_buf = PagedOutputBuffer(550_000)
    out_buf.append(emoji_payload, final=True)
    err_buf = PagedOutputBuffer(550_000)
    err_buf.append(emoji_payload, final=True)
    assert out_buf.capture.tell() == 200_000
    assert err_buf.capture.tell() == 200_000

    first_oid = cache.store({"stdout": out_buf, "stderr": err_buf})
    cache_file = storage / f"{first_oid}.json"
    assert cache_file.is_file()
    assert cache_file.stat().st_size < _MAX_CACHE_FILE_BYTES

    # Reload in a fresh OutputCache instance to confirm disk entry is readable.
    reloaded = OutputCache(storage_dir=storage)
    page = reloaded.page(first_oid, "stdout", 0, 100, 550_000)
    assert page["cached_chars"] == 200_000
    assert page["total_chars"] == 250_000
    assert page["content"] == "😀" * 100

    # Storing 8 more entries evicts the oversized-limit first entry under 8-entry FIFO.
    for i in range(8):
        reloaded.store(_make_streams(f"small-{i}\n"))
    assert not cache_file.exists()
    with pytest.raises(GhosthandError) as err:
        reloaded.page(first_oid, "stdout", 0, 100, 550_000)
    assert err.value.error_code == "OUTPUT_NOT_FOUND"


async def test_env_file_output_cache_isolated_between_two_files_in_same_dir(
    tmp_path: Path, monkeypatch, capsys, process
):
    state_dir = tmp_path / "state"
    monkeypatch.setenv("GHOSTHAND_STATE_DIR", str(state_dir))
    monkeypatch.setenv("APPDATA", str(tmp_path / "config"))
    monkeypatch.setenv("XDG_CONFIG_HOME", str(tmp_path / "config"))
    for name in ("SSH_HOST", "SSH_USER", "REMOTE_PROJECT_ROOT", "SSH_MCP_ENABLE_SUDO"):
        monkeypatch.delenv(name, raising=False)

    targets = tmp_path / "targets"
    targets.mkdir()
    env_a = targets / "a.env"
    env_b = targets / "b.env"
    env_a.write_text(
        "SSH_HOST=a.example\nSSH_USER=dev\nREMOTE_PROJECT_ROOT=/srv/a\nSSH_TARGET_NAME=target-a\n",
        encoding="utf-8",
    )
    env_b.write_text(
        "SSH_HOST=b.example\nSSH_USER=dev\nREMOTE_PROJECT_ROOT=/srv/b\nSSH_TARGET_NAME=target-b\n",
        encoding="utf-8",
    )

    assert ipc.output_cache_dir(targets, env_file=env_a) != ipc.output_cache_dir(
        targets, env_file=env_b
    )
    assert ipc.output_cache_dir(targets, env_file=env_a) != ipc.output_cache_dir(targets)

    payload_a = "".join(f"target-a-line-{i:04d}\n" for i in range(1_200))
    payload_b = "".join(f"target-b-line-{i:04d}\n" for i in range(1_200))
    outputs_iter = iter([payload_a, payload_b])

    sftp = SimpleNamespace(
        realpath=AsyncMock(return_value="/srv/a"),
        isdir=AsyncMock(return_value=True),
        exit=lambda: None,
        wait_closed=AsyncMock(),
    )
    connection = SimpleNamespace(
        is_closed=lambda: False,
        start_sftp_client=AsyncMock(return_value=sftp),
        create_process=AsyncMock(
            side_effect=lambda *_a, **_k: process(next(outputs_iter), "")
        ),
        close=lambda: None,
        wait_closed=AsyncMock(),
    )
    monkeypatch.setattr(
        "ghosthand.project.asyncssh.connect", AsyncMock(return_value=connection)
    )
    monkeypatch.setattr(ipc, "_spawn", lambda: pytest.fail("must not spawn daemon"))

    async with _running_daemon() as (_daemon, state, _task):
        rep_a = await _send(
            state,
            {"action": "exec", "env_file": str(env_a), "params": {"command": "emit-a"}},
        )
        rep_b = await _send(
            state,
            {"action": "exec", "env_file": str(env_b), "params": {"command": "emit-b"}},
        )
        assert rep_a["ok"] is True and rep_b["ok"] is True
        oid_a = rep_a["result"]["output_id"]
        oid_b = rep_b["result"]["output_id"]

    # After daemon stops, each env_file reads ONLY its own persisted cache locally.
    assert not ipc.daemon_running()
    assert cli.main(["--env-file", str(env_a), "output", oid_a, "--length", "100", "--json"]) == 0
    page_a = json.loads(capsys.readouterr().out)
    assert page_a["target"] == "target-a"
    assert "target-a-line-0000" in page_a["content"]

    assert cli.main(["--env-file", str(env_b), "output", oid_b, "--length", "100", "--json"]) == 0
    page_b = json.loads(capsys.readouterr().out)
    assert page_b["target"] == "target-b"
    assert "target-b-line-0000" in page_b["content"]

    # Cross-reading oid_a via env_b fails with OUTPUT_NOT_FOUND.
    assert cli.main(["--env-file", str(env_b), "output", oid_a, "--json"]) == 1
    assert json.loads(capsys.readouterr().err)["error_code"] == "OUTPUT_NOT_FOUND"
    assert not ipc.daemon_running()
