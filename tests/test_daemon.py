# pyright: standard
import asyncio
import json
import os
import socket
from collections.abc import Awaitable, Callable
from contextlib import asynccontextmanager
from pathlib import Path
from typing import Any, ClassVar, cast

import pytest

from ghosthand import daemon as daemon_module
from ghosthand import ipc
from ghosthand.daemon import Daemon, UserConfig, load_user_config, user_config_path
from ghosthand.errors import GhosthandError

ENV_TEXT = "SSH_HOST=file.example\nSSH_USER=dev\nREMOTE_PROJECT_ROOT=/srv/app\n"


class FakeProject:
    """Stands in for SSHProject: records construction, close, and every ssh_* call."""

    instances: ClassVar[list["FakeProject"]] = []
    behavior: ClassVar[dict[str, BaseException | asyncio.Event | Callable[..., Awaitable[Any]]]] = {}

    def __init__(self, settings, *, sudo_enabled=None, output_cache_dir=None):
        self.settings = settings
        self.sudo_enabled = sudo_enabled
        self.output_cache_dir = output_cache_dir
        self.closed = False
        self.calls = []
        self._connection: Any = None
        FakeProject.instances.append(self)

    async def close(self):
        self.closed = True

    def _effective_target(self):
        return self.settings.target

    def __getattr__(self, name):
        if not (
            name.startswith("ssh_")
            or name in ("download_file", "upload_file", "sync_directory")
        ):
            raise AttributeError(name)

        async def method(**kwargs):
            self.calls.append((name, kwargs))
            action = FakeProject.behavior.get(name)
            if isinstance(action, BaseException):
                raise action
            if isinstance(action, asyncio.Event):
                await action.wait()
            elif callable(action):
                return await action(**kwargs)
            return {"method": name, **kwargs}

        return method


@pytest.fixture
def daemon_env(tmp_path, monkeypatch):
    monkeypatch.setenv("GHOSTHAND_STATE_DIR", str(tmp_path / "state"))
    monkeypatch.setenv("APPDATA", str(tmp_path / "config"))
    monkeypatch.setenv("XDG_CONFIG_HOME", str(tmp_path / "config"))
    for name in ("SSH_HOST", "SSH_USER", "REMOTE_PROJECT_ROOT", "SSH_MCP_ENABLE_SUDO"):
        monkeypatch.delenv(name, raising=False)
    monkeypatch.setattr(daemon_module, "SSHProject", FakeProject)
    FakeProject.instances = []
    FakeProject.behavior = {}
    project = tmp_path / "proj"
    (project / "sub").mkdir(parents=True)
    (project / ".ghosthand.env").write_text(ENV_TEXT, encoding="utf-8")
    config = user_config_path()
    assert config == tmp_path / "config" / "ghosthand" / "config.toml"
    config.parent.mkdir(parents=True)
    return project, config


@asynccontextmanager
async def running_daemon():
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


async def send(state, message, *, token=None):
    reader, writer = await asyncio.open_connection("127.0.0.1", state["port"])
    if isinstance(message, bytes):
        data = message
    else:
        payload = {"token": state["token"] if token is None else token, **message}
        data = json.dumps(payload).encode() + b"\n"
    writer.write(data)
    await writer.drain()
    line = await reader.readline()
    writer.close()
    await writer.wait_closed()
    return json.loads(line)


def project_request(project, action, **params):
    return {"action": action, "project_dir": str(project), "params": params}


async def test_status_reload_stop_and_state_file(daemon_env):
    project, _ = daemon_env
    async with running_daemon() as (daemon, state, task):
        assert state["pid"] == os.getpid() and state["port"] == daemon.port
        status = await send(state, {"action": "daemon.status"})
        assert status["ok"] and status["result"]["sessions"] == []
        assert status["result"]["idle_timeout_seconds"] == 1200

        reply = await send(state, project_request(project / "sub", "ls", rel_path="src"))
        assert reply == {
            "ok": True,
            "result": {"method": "ssh_ls", "rel_path": "src", "max_entries": 100},
        }
        (session,) = (await send(state, {"action": "daemon.status"}))["result"]["sessions"]
        assert session == {
            "project_dir": str(project.resolve()),
            "target": "dev@file.example:22",
            "sudo_enabled": False,
            "connected": False,
        }

        reload = await send(state, {"action": "daemon.reload"})
        assert reload["result"]["closed_sessions"] == 1
        assert FakeProject.instances[0].closed

        assert (await send(state, {"action": "daemon.stop"}))["result"] == {"stopping": True}
        await asyncio.wait_for(task, 5)
    assert ipc.read_state() is None


async def test_auth_and_argument_validation(daemon_env, monkeypatch):
    project, _ = daemon_env
    monkeypatch.setattr(daemon_module, "MAX_REQUEST_BYTES", 1024)
    async with running_daemon() as (_, state, _task):
        for token in ("wrong", ""):
            reply = await send(state, {"action": "daemon.status"}, token=token)
            assert reply["error"]["error_code"] == "AUTH_FAILED"
        reply = await send(state, json.dumps({"action": "daemon.status"}).encode() + b"\n")
        assert reply["error"]["error_code"] == "AUTH_FAILED"
        for raw in (b"{not json\n", b'"x' + b"a" * 2048 + b'"\n'):
            assert (await send(state, raw))["error"]["error_code"] == "INVALID_REQUEST"

        bad_requests = [
            {"action": "rm", "project_dir": str(project), "params": {}},
            {"action": "ls", "project_dir": "relative/dir", "params": {}},
            {"action": "ls", "project_dir": str(project), "params": []},
            project_request(project, "ls", bogus=1),
            project_request(project, "ls", max_entries=True),
            project_request(project, "ls", max_entries="5"),
            project_request(project, "read"),
            project_request(project, "write", rel_path="a", content=None),
            project_request(project, "patch", rel_path="a", expected_sha256="0" * 64, edits=[{"old_text": "a"}]),
            project_request(project, "patch", rel_path="a", expected_sha256="0" * 64, edits=["x"]),
            project_request(project, "sudo", argv=["/bin/id", 1]),
            project_request(project, "output", output_id="x", stream="both"),
            project_request(project, "output", output_id="x", omitted_only="yes"),
            project_request(project, "output", output_id="x", omitted_only=1),
            project_request(project, "search", pattern="x", include_hidden="yes"),
            project_request(project, "search", pattern="x", regex="yes"),
            project_request(project, "search", pattern="x", regex=1),
            project_request(project, "search", pattern="x", ignore_case="yes"),
            project_request(project, "search", pattern="x", globs="*.py"),
            project_request(project, "search", pattern="x", globs=123),
            project_request(project, "search", pattern="x", globs=[1]),
            project_request(project, "search", pattern="x", globs=["*.py", None]),
            project_request(project, "search", pattern="x", paths="src"),
            project_request(project, "search", pattern="x", paths=123),
            project_request(project, "search", pattern="x", paths=[]),
            project_request(project, "search", pattern="x", paths=[1]),
            project_request(project, "search", pattern="x", paths=["src", None]),
            project_request(project, "search", pattern="x", sub_path="src", paths=["tests"]),
            project_request(project, "job_list", state="unknown"),
            project_request(project, "job_list", max_results=True),
            project_request(project, "job_prune", keep=True),
            project_request(project, "job_prune", keep="5"),
            project_request(project, "job_prune", older_than_days=False),
            project_request(project, "job_prune", older_than_days="7"),
            project_request(project, "job_prune", prune_all="yes"),
            project_request(project, "pull", rel_path="a.bin"),
            project_request(project, "pull", local_path="/tmp/a.bin"),
            project_request(project, "pull", rel_path="a.bin", local_path="/tmp/a.bin", force="yes"),
            project_request(project, "pull", rel_path="a.bin", local_path="/tmp/a.bin", extra=1),
            project_request(project, "push", rel_path="a.bin"),
            project_request(project, "push", local_path="/tmp/a.bin"),
            project_request(project, "push", local_path="/tmp/a.bin", rel_path="a.bin", create_only=1),
            project_request(project, "push", local_path="/tmp/a.bin", rel_path="a.bin", expected_sha256=123),
            project_request(project, "exec", command="ls", max_output_chars=True),
            project_request(project, "exec", command="ls", max_output_chars="500"),
            project_request(project, "exec", command="ls", max_output_chars=12.5),
            project_request(project, "exec", command="ls", merge_stderr="yes"),
            project_request(project, "exec", command="ls", merge_stderr=1),
            project_request(project, "exec", command="ls", merge_stderr=None),
        ]
        for message in bad_requests:
            reply = await send(state, message)
            assert reply["ok"] is False
            assert reply["error"]["error_code"] == "INVALID_ARGUMENT", message
    assert FakeProject.instances == []


async def test_session_pool_reuse_and_rebuild_on_env_edit(daemon_env, monkeypatch):
    project, _ = daemon_env
    # Caller environment must never configure daemon sessions.
    monkeypatch.setenv("SSH_HOST", "caller-env.example")
    async with running_daemon() as (_, state, _task):
        await send(state, project_request(project, "exec", command="true"))
        await send(
            state,
            project_request(
                project / "sub",
                "exec",
                command="ls",
                cwd="src",
                timeout=5,
                max_output_chars=4000,
                merge_stderr=True,
            ),
        )
        (first,) = FakeProject.instances
        assert first.settings.host == "file.example"
        assert first.calls == [
            (
                "ssh_exec",
                {
                    "command": "true",
                    "cwd": ".",
                    "timeout": 30,
                    "max_output_chars": None,
                    "merge_stderr": False,
                    "stdin": None,
                },
            ),
            (
                "ssh_exec",
                {
                    "command": "ls",
                    "cwd": "src",
                    "timeout": 5,
                    "max_output_chars": 4000,
                    "merge_stderr": True,
                    "stdin": None,
                },
            ),
        ]
        (project / ".ghosthand.env").write_text(
            ENV_TEXT.replace("file.example", "edited.example"), encoding="utf-8"
        )
        await send(state, project_request(project, "ls"))
        assert first.closed
        second = FakeProject.instances[-1]
        assert second is not first and second.settings.host == "edited.example"

        (project / ".ghosthand.env").write_text("SSH_USER=dev\n", encoding="utf-8")
        reply = await send(state, project_request(project, "ls"))
        assert reply["error"]["error_code"] == "CONFIG_MISSING"


async def test_search_dispatch_forwards_regex_ignore_case_and_globs(daemon_env):
    project, _ = daemon_env
    async with running_daemon() as (_, state, _task):
        default_reply = await send(state, project_request(project, "search", pattern="x"))
        assert default_reply == {
            "ok": True,
            "result": {
                "method": "ssh_search",
                "pattern": "x",
                "sub_path": ".",
                "max_results": 50,
                "include_hidden": False,
                "regex": False,
                "ignore_case": False,
                "globs": None,
                "paths": None,
            },
        }
        enhanced_reply = await send(
            state,
            project_request(
                project,
                "search",
                pattern=r"foo\d+",
                sub_path="src",
                regex=True,
                ignore_case=True,
                globs=["*.py", "!test_*.py"],
            ),
        )
        assert enhanced_reply == {
            "ok": True,
            "result": {
                "method": "ssh_search",
                "pattern": r"foo\d+",
                "sub_path": "src",
                "max_results": 50,
                "include_hidden": False,
                "regex": True,
                "ignore_case": True,
                "globs": ["*.py", "!test_*.py"],
                "paths": None,
            },
        }
        multi_reply = await send(
            state,
            project_request(
                project,
                "search",
                pattern="needle",
                paths=["src", "face_rec.py"],
            ),
        )
        assert multi_reply == {
            "ok": True,
            "result": {
                "method": "ssh_search",
                "pattern": "needle",
                "sub_path": ".",
                "max_results": 50,
                "include_hidden": False,
                "regex": False,
                "ignore_case": False,
                "globs": None,
                "paths": ["src", "face_rec.py"],
            },
        }


async def test_job_list_and_prune_dispatch(daemon_env):
    project, _ = daemon_env
    async with running_daemon() as (_, state, _task):
        listed = await send(
            state, project_request(project, "job_list", state="running", max_results=10)
        )
        assert listed == {
            "ok": True,
            "result": {"method": "ssh_job_list", "max_results": 10, "state": "running"},
        }
        pruned = await send(
            state, project_request(project, "job_prune", keep=5, older_than_days=7.5)
        )
        assert pruned == {
            "ok": True,
            "result": {
                "method": "ssh_job_prune",
                "keep": 5,
                "older_than_days": 7.5,
                "prune_all": False,
            },
        }
        pruned_all = await send(
            state, project_request(project, "job_prune", prune_all=True)
        )
        assert pruned_all == {
            "ok": True,
            "result": {
                "method": "ssh_job_prune",
                "keep": None,
                "older_than_days": None,
                "prune_all": True,
            },
        }
        paged = await send(
            state,
            project_request(
                project, "output", output_id="abc", omitted_only=True, length=12000
            ),
        )
        assert paged == {
            "ok": True,
            "result": {
                "method": "ssh_output",
                "output_id": "abc",
                "stream": "stdout",
                "offset": 0,
                "length": 12000,
                "omitted_only": True,
            },
        }


async def test_pull_and_push_dispatch(daemon_env, tmp_path):
    project, _ = daemon_env
    local_target = str(tmp_path / "out.bin")
    async with running_daemon() as (_, state, _task):
        pulled = await send(
            state,
            project_request(project, "pull", rel_path="dist/a.bin", local_path=local_target),
        )
        assert pulled == {
            "ok": True,
            "result": {
                "method": "download_file",
                "rel_path": "dist/a.bin",
                "local_path": local_target,
                "force": False,
            },
        }
        pushed = await send(
            state,
            project_request(
                project,
                "push",
                local_path=local_target,
                rel_path="dist/a.bin",
                expected_sha256="a" * 64,
                create_only=False,
            ),
        )
        assert pushed == {
            "ok": True,
            "result": {
                "method": "upload_file",
                "local_path": local_target,
                "rel_path": "dist/a.bin",
                "expected_sha256": "a" * 64,
                "create_only": False,
                "mode": None,
            },
        }
        pushed_mode = await send(
            state,
            project_request(
                project,
                "push",
                local_path=local_target,
                rel_path="dist/b.bin",
                mode=0o755,
            ),
        )
        assert pushed_mode == {
            "ok": True,
            "result": {
                "method": "upload_file",
                "local_path": local_target,
                "rel_path": "dist/b.bin",
                "expected_sha256": None,
                "create_only": False,
                "mode": 0o755,
            },
        }
        statted = await send(
            state,
            project_request(project, "stat", rel_path="dist/a.bin", include_sha256=False),
        )
        assert statted == {
            "ok": True,
            "result": {
                "method": "ssh_stat",
                "rel_path": "dist/a.bin",
                "include_sha256": False,
            },
        }
        synced = await send(
            state,
            project_request(
                project,
                "sync",
                local_dir=str(tmp_path),
                rel_path="dist",
                delete=True,
                dry_run=True,
                excludes=["*.map"],
                chown="www-data:www-data",
                mode=0o644,
            ),
        )
        assert synced == {
            "ok": True,
            "result": {
                "method": "sync_directory",
                "local_dir": str(tmp_path),
                "rel_path": "dist",
                "delete": True,
                "dry_run": True,
                "excludes": ["*.map"],
                "chown": "www-data:www-data",
                "mode": 0o644,
                "concurrency": 4,
            },
        }
        bad_sync = await send(
            state,
            project_request(
                project,
                "sync",
                local_dir=str(tmp_path),
                rel_path="dist",
                excludes=[123],
            ),
        )
        assert bad_sync["ok"] is False
        assert bad_sync["error"]["error_code"] == "INVALID_ARGUMENT"
        for bad_concurrency in (0, 17, True):
            bad_conc_resp = await send(
                state,
                project_request(
                    project,
                    "sync",
                    local_dir=str(tmp_path),
                    rel_path="dist",
                    concurrency=bad_concurrency,
                ),
            )
            assert bad_conc_resp["ok"] is False
            assert bad_conc_resp["error"]["error_code"] == "INVALID_ARGUMENT"


async def test_sync_dry_run_is_cancellable_but_mutating_sync_is_not(
    daemon_env, tmp_path
):
    project, _ = daemon_env

    # 1. dry_run=True sync is read-only and cancels on client disconnect.
    dry_started = asyncio.Event()
    dry_cancelled = asyncio.Event()

    async def slow_dry_sync(**_kwargs):
        dry_started.set()
        try:
            await asyncio.Event().wait()
        except asyncio.CancelledError:
            dry_cancelled.set()
            raise

    FakeProject.behavior["sync_directory"] = slow_dry_sync
    async with running_daemon() as (_, state, _task):
        reader, writer = await asyncio.open_connection("127.0.0.1", state["port"])
        req = {
            **project_request(
                project,
                "sync",
                local_dir=str(tmp_path),
                rel_path="dist",
                dry_run=True,
            ),
            "token": state["token"],
        }
        writer.write(json.dumps(req).encode() + b"\n")
        await writer.drain()
        await asyncio.wait_for(dry_started.wait(), 2)
        writer.close()
        await writer.wait_closed()
        await asyncio.wait_for(dry_cancelled.wait(), 2)
        _ = reader

        # 2. Real mutating sync (dry_run=False) must NOT be cancelled mid-commit on disconnect.
        mut_started = asyncio.Event()
        mut_release = asyncio.Event()
        mut_finished = asyncio.Event()
        mut_was_cancelled = False

        async def slow_mut_sync(**_kwargs):
            nonlocal mut_was_cancelled
            mut_started.set()
            try:
                await mut_release.wait()
            except asyncio.CancelledError:
                mut_was_cancelled = True
                raise
            mut_finished.set()
            return {"ok": True}

        FakeProject.behavior["sync_directory"] = slow_mut_sync
        _r2, w2 = await asyncio.open_connection("127.0.0.1", state["port"])
        req2 = {
            **project_request(
                project,
                "sync",
                local_dir=str(tmp_path),
                rel_path="dist",
                dry_run=False,
            ),
            "token": state["token"],
        }
        w2.write(json.dumps(req2).encode() + b"\n")
        await w2.drain()
        await asyncio.wait_for(mut_started.wait(), 2)
        w2.close()
        await w2.wait_closed()
        await asyncio.sleep(0.08)
        assert not mut_was_cancelled
        mut_release.set()
        await asyncio.wait_for(mut_finished.wait(), 2)
        assert not mut_was_cancelled


async def test_sudo_policy_comes_only_from_user_config(daemon_env, monkeypatch, tmp_path):
    project, config = daemon_env
    other = tmp_path / "other"
    other.mkdir()
    (other / ".ghosthand.env").write_text(ENV_TEXT, encoding="utf-8")
    (project / ".ghosthand.env").write_text(ENV_TEXT + "SSH_MCP_ENABLE_SUDO=1\n", encoding="utf-8")
    monkeypatch.setenv("SSH_MCP_ENABLE_SUDO", "1")
    async with running_daemon() as (_, state, _task):

        async def sudo_flags():
            await send(state, project_request(project, "ls"))
            await send(state, project_request(other, "ls"))
            sessions = (await send(state, {"action": "daemon.status"}))["result"]["sessions"]
            return {Path(s["project_dir"]).name: s["sudo_enabled"] for s in sessions}

        assert await sudo_flags() == {"proj": False, "other": False}

        listed = str(project / "sub" / "..").upper() if os.name == "nt" else str(project / "sub" / "..")
        config.write_text(f"sudo_projects = [{json.dumps(listed)}]\n", encoding="utf-8")
        assert await sudo_flags() == {"proj": True, "other": False}
        assert all(p.closed for p in FakeProject.instances[:2])

        config.write_text("enable_sudo = true\nidle_timeout_seconds = 600\n", encoding="utf-8")
        assert await sudo_flags() == {"proj": True, "other": True}
        status = await send(state, {"action": "daemon.status"})
        assert status["result"]["idle_timeout_seconds"] == 600

        config.write_text("enable_sudo = 'yes'\n", encoding="utf-8")
        reply = await send(state, project_request(project, "ls"))
        assert reply["error"]["error_code"] == "CONFIG_INVALID"


async def test_errors_are_structured_without_internal_details(daemon_env):
    project, _ = daemon_env
    async with running_daemon() as (_, state, _task):
        FakeProject.behavior["ssh_read_file"] = GhosthandError(
            "PATH_NOT_FOUND", "File or directory does not exist", path="/srv/app/x"
        )
        reply = await send(state, project_request(project, "read", rel_path="x"))
        assert reply["error"] == {
            "error_code": "PATH_NOT_FOUND",
            "message": "File or directory does not exist",
            "details": {"path": "/srv/app/x"},
        }
        FakeProject.behavior["ssh_ls"] = RuntimeError("secret-token-value")
        reply = await send(state, project_request(project, "ls"))
        assert reply["error"]["error_code"] == "INTERNAL_ERROR"
        assert "secret-token-value" not in json.dumps(reply)
        assert "RuntimeError" in reply["error"]["message"]


async def test_idle_timeout_never_interrupts_inflight_requests(daemon_env):
    project, config = daemon_env
    config.write_text("idle_timeout_seconds = 1\n", encoding="utf-8")
    gate = asyncio.Event()
    FakeProject.behavior["ssh_exec"] = gate
    async with running_daemon() as (_, state, task):
        pending = asyncio.create_task(send(state, project_request(project, "exec", command="sleep")))
        await asyncio.sleep(1.6)
        assert not task.done()
        gate.set()
        assert (await pending)["ok"]
        await asyncio.wait_for(asyncio.shield(task), 4)
    assert ipc.read_state() is None
    assert FakeProject.instances[0].closed


async def test_changed_idle_timeout_applies_to_running_daemon(daemon_env):
    project, config = daemon_env
    async with running_daemon() as (_, state, task):
        config.write_text("idle_timeout_seconds = 1\n", encoding="utf-8")
        assert (await send(state, project_request(project, "ls")))["ok"]
        await asyncio.wait_for(asyncio.shield(task), 4)


async def test_ipc_client_roundtrip_and_stale_state(daemon_env):
    project, _ = daemon_env
    with pytest.raises(ipc.ClientError) as error:
        ipc.request("daemon.status", start=False)
    assert error.value.error_code == "DAEMON_NOT_RUNNING"
    # A leftover daemon.json without a lock holder is stale and never contacted.
    state_file = ipc.state_dir() / ipc.STATE_FILE
    state_file.parent.mkdir(parents=True, exist_ok=True)
    state_file.write_text(json.dumps({"pid": 1, "port": 1, "token": "stale"}))
    assert not ipc.daemon_running()
    with pytest.raises(ipc.ClientError):
        ipc.request("daemon.status", start=False)

    # main() holds the single-instance lock for the daemon lifetime; emulate it in-process.
    lock = ipc.try_lock(ipc.state_dir() / ipc.LOCK_FILE)
    assert lock is not None
    try:
        async with running_daemon():
            assert ipc.daemon_running()
            result = await asyncio.to_thread(
                ipc.request, "write", {"rel_path": "a.txt", "content": "多字节\n"}, project_dir=project
            )
            assert result["content"] == "多字节\n" and result["create_only"] is False
            with pytest.raises(ipc.ClientError) as error:
                await asyncio.to_thread(ipc.request, "read", {}, project_dir=project)
            assert error.value.error_code == "INVALID_ARGUMENT"
            status = await asyncio.to_thread(ipc.request, "daemon.status", start=False)
            assert status["pid"] == os.getpid()
    finally:
        ipc.release_lock(lock)
    assert not ipc.daemon_running()


def test_main_drops_stale_state_before_serving(daemon_env, monkeypatch):
    state_file = ipc.state_dir() / ipc.STATE_FILE
    state_file.parent.mkdir(parents=True, exist_ok=True)
    state_file.write_text(json.dumps({"pid": 1, "port": 1, "token": "crashed"}))
    seen = []

    def fake_run(coroutine):
        coroutine.close()
        seen.append((state_file.exists(), ipc.daemon_running()))

    monkeypatch.setattr(daemon_module.asyncio, "run", fake_run)
    assert daemon_module.main() == 0
    assert seen == [(False, True)]
    assert not ipc.daemon_running()


def test_single_instance_lock(daemon_env, monkeypatch):
    lock_path = ipc.state_dir() / ipc.LOCK_FILE
    held = ipc.try_lock(lock_path)
    assert held is not None
    try:
        assert ipc.try_lock(lock_path) is None
        assert ipc.daemon_running()
        monkeypatch.setattr(daemon_module.asyncio, "run", lambda _: pytest.fail("must not serve"))
        assert daemon_module.main() == 0
    finally:
        ipc.release_lock(held)
    again = ipc.try_lock(lock_path)
    assert again is not None
    ipc.release_lock(again)


@pytest.mark.parametrize(
    ("content", "expected_snippet"),
    [
        ("enable_sudo = 1\n", "enable_sudo"),
        ("enable-sudo = true\n", "enable-sudo"),
        ("sudo_projects = 'D:/x'\n", "sudo_projects"),
        ("sudo_projects = ['relative/dir']\n", "sudo_projects"),
        ("sudo_projects = [1]\n", "sudo_projects"),
        ("idle_timeout_seconds = 0\n", "idle_timeout_seconds"),
        ("idle_timeout_seconds = true\n", "idle_timeout_seconds"),
        ("idle_timeout_seconds = 1.5\n", "idle_timeout_seconds"),
        ("not toml = = 1\n", "line 1"),
    ],
)
def test_invalid_user_config_rejected(tmp_path, content, expected_snippet):
    path = tmp_path / "config.toml"
    path.write_text(content, encoding="utf-8")
    with pytest.raises(GhosthandError) as error:
        load_user_config(path)
    assert error.value.error_code == "CONFIG_INVALID"
    assert expected_snippet in str(error.value)


def test_user_config_defaults_and_canonical_allowlist(tmp_path):
    assert load_user_config(tmp_path / "missing.toml") == UserConfig()
    project = tmp_path / "Proj"
    project.mkdir()
    path = tmp_path / "config.toml"
    path.write_text(
        f"sudo_projects = [{json.dumps(str(project) + os.sep)}]\nidle_timeout_seconds = 5\n",
        encoding="utf-8",
    )
    config = load_user_config(path)
    assert config.idle_timeout_seconds == 5 and not config.enable_sudo
    assert config.sudo_allowed(project)
    assert config.sudo_allowed(project / "." / "sub" / "..")
    assert not config.sudo_allowed(tmp_path)
    if os.name == "nt":
        assert config.sudo_allowed(Path(str(project).lower()))


async def test_status_reports_connected_idle_seconds_and_config_error(daemon_env):
    project, config = daemon_env

    class FakeConn:
        def __init__(self, closed=False):
            self._closed = closed

        def is_closed(self):
            return self._closed

    async with running_daemon() as (daemon, state, _task):
        await send(state, project_request(project, "ls"))
        FakeProject.instances[0]._connection = FakeConn(closed=False)
        daemon._last_activity -= 42.0
        status = (await send(state, {"action": "daemon.status"}))["result"]
        assert isinstance(status["idle_seconds"], int) and status["idle_seconds"] >= 42
        assert status["sessions"][0]["connected"] is True
        assert "config_error" not in status

        FakeProject.instances[0]._connection = FakeConn(closed=True)
        config.write_text("bogus_key = 1\n", encoding="utf-8")
        status = (await send(state, {"action": "daemon.status"}))["result"]
        assert status["idle_seconds"] >= 42
        assert status["sessions"][0]["connected"] is False
        assert "bogus_key" in status["config_error"]

        config.write_text("", encoding="utf-8")
        await send(state, project_request(project, "ls"))
        status = (await send(state, {"action": "daemon.status"}))["result"]
        assert status["idle_seconds"] < 5


async def test_reload_validates_config_before_closing_sessions(daemon_env):
    project, config = daemon_env
    async with running_daemon() as (_, state, _task):
        await send(state, project_request(project, "ls"))
        first = FakeProject.instances[0]
        config.write_text("enable_sudo = 'bad'\n", encoding="utf-8")
        reply = await send(state, {"action": "daemon.reload"})
        assert reply["ok"] is False
        assert reply["error"]["error_code"] == "CONFIG_INVALID"
        assert "enable_sudo" in reply["error"]["message"]
        assert not first.closed
        status = (await send(state, {"action": "daemon.status"}))["result"]
        assert len(status["sessions"]) == 1


async def test_ssh_config_edit_rebuilds_ssh_session_only(daemon_env, monkeypatch, tmp_path):
    project, _ = daemon_env
    home = tmp_path / "home"
    ssh_dir = home / ".ssh"
    ssh_dir.mkdir(parents=True)
    ssh_cfg = ssh_dir / "config"
    ssh_cfg.write_text("Host app\n  HostName a.example\n", encoding="utf-8")
    for var in ("USERPROFILE", "HOME"):
        monkeypatch.setenv(var, str(home))

    wsl_proj = tmp_path / "wsl_proj"
    wsl_proj.mkdir()
    (wsl_proj / ".ghosthand.env").write_text(
        "WSL_DISTRO=Ubuntu-22.04\nREMOTE_PROJECT_ROOT=/home/dev/app\n",
        encoding="utf-8",
    )

    async with running_daemon() as (_, state, _task):
        await send(state, project_request(project, "ls"))
        await send(state, project_request(wsl_proj, "ls"))
        ssh_first, wsl_first = FakeProject.instances
        assert not ssh_first.closed and not wsl_first.closed

        ssh_cfg.write_text("Host app\n  HostName b.example\n  Port 2222\n", encoding="utf-8")
        await send(state, project_request(project, "ls"))
        await send(state, project_request(wsl_proj, "ls"))
        assert ssh_first.closed
        assert not wsl_first.closed


async def test_slow_session_teardown_does_not_block_other_projects(daemon_env, tmp_path):
    project, _ = daemon_env
    other = tmp_path / "other"
    other.mkdir()
    (other / ".ghosthand.env").write_text(ENV_TEXT, encoding="utf-8")
    close_started = asyncio.Event()
    allow_close = asyncio.Event()

    async with running_daemon() as (_, state, _task):
        await send(state, project_request(project, "ls"))
        first = FakeProject.instances[0]

        async def slow_close():
            close_started.set()
            await allow_close.wait()
            first.closed = True

        first.close = slow_close
        (project / ".ghosthand.env").write_text(
            ENV_TEXT.replace("file.example", "edited.example"), encoding="utf-8"
        )
        rebuilding = asyncio.create_task(send(state, project_request(project, "ls")))
        await asyncio.wait_for(close_started.wait(), 2)
        other_reply = await asyncio.wait_for(send(state, project_request(other, "ls")), 2)
        assert other_reply["ok"] is True
        allow_close.set()
        assert (await asyncio.wait_for(rebuilding, 2))["ok"] is True
        assert first.closed


def track_session_use(monkeypatch):
    """Gate each ssh_write_file call by rel_path and count FakeProject.close() calls per instance."""
    started: dict[str, asyncio.Event] = {}
    release: dict[str, asyncio.Event] = {}
    closes: list[FakeProject] = []

    async def gated_write(**kwargs):
        name = kwargs["rel_path"]
        started.setdefault(name, asyncio.Event()).set()
        await release.setdefault(name, asyncio.Event()).wait()
        return {"written": name}

    async def counting_close(self):
        closes.append(self)
        self.closed = True

    FakeProject.behavior["ssh_write_file"] = gated_write
    monkeypatch.setattr(FakeProject, "close", counting_close)

    async def start_write(state, project, name):
        task = asyncio.create_task(
            send(state, project_request(project, "write", rel_path=name, content="x"))
        )
        await asyncio.wait_for(started.setdefault(name, asyncio.Event()).wait(), 2)
        return task

    def finish(name):
        release.setdefault(name, asyncio.Event()).set()

    return start_write, finish, closes


def edit_env_host(project, host):
    (project / ".ghosthand.env").write_text(
        ENV_TEXT.replace("file.example", host), encoding="utf-8"
    )


async def test_env_edit_keeps_busy_session_open_until_its_write_finishes(
    daemon_env, monkeypatch
):
    project, _ = daemon_env
    start_write, finish, closes = track_session_use(monkeypatch)
    async with running_daemon() as (daemon, state, _task):
        writing = await start_write(state, project, "a")
        (old,) = FakeProject.instances
        edit_env_host(project, "edited.example")

        # The new request runs on a fresh session without waiting for the in-flight write.
        reply = await asyncio.wait_for(send(state, project_request(project, "ls")), 2)
        assert reply["ok"] is True
        new = FakeProject.instances[-1]
        assert new is not old and new.settings.host == "edited.example"
        assert [name for name, _ in new.calls] == ["ssh_ls"]
        assert closes == [] and not writing.done()

        finish("a")
        assert (await asyncio.wait_for(writing, 2))["result"] == {"written": "a"}
        assert closes == [old]
        assert daemon._retired == set()
    assert closes == [old, new]


async def test_reload_keeps_busy_session_open_until_its_write_finishes(
    daemon_env, monkeypatch
):
    project, _ = daemon_env
    start_write, finish, closes = track_session_use(monkeypatch)
    async with running_daemon() as (_, state, _task):
        writing = await start_write(state, project, "a")
        (old,) = FakeProject.instances

        reload = await asyncio.wait_for(send(state, {"action": "daemon.reload"}), 2)
        assert reload["result"] == {"closed_sessions": 1, "idle_timeout_seconds": 1200}
        assert closes == [] and not writing.done()
        assert (await send(state, project_request(project, "ls")))["ok"] is True
        assert len(FakeProject.instances) == 2

        finish("a")
        assert (await asyncio.wait_for(writing, 2))["ok"] is True
        assert closes == [old]


async def test_retired_session_closes_only_after_last_shared_request(daemon_env, monkeypatch):
    project, _ = daemon_env
    start_write, finish, closes = track_session_use(monkeypatch)
    # A failing request must release its lease just like a successful one.
    FakeProject.behavior["ssh_patch_file"] = RuntimeError("boom")
    async with running_daemon() as (_, state, _task):
        failed = await send(
            state, project_request(project, "patch", rel_path="p", expected_sha256="0" * 64, edits=[])
        )
        assert failed["error"]["error_code"] == "INTERNAL_ERROR"
        first = await start_write(state, project, "a")
        second = await start_write(state, project, "b")
        (old,) = FakeProject.instances
        edit_env_host(project, "edited.example")
        assert (await send(state, project_request(project, "ls")))["ok"] is True

        finish("a")
        assert (await asyncio.wait_for(first, 2))["ok"] is True
        assert closes == []
        finish("b")
        assert (await asyncio.wait_for(second, 2))["ok"] is True
        assert closes == [old]


async def test_stop_closes_retired_session_still_in_use(daemon_env, monkeypatch):
    project, _ = daemon_env
    monkeypatch.setattr(daemon_module, "_SHUTDOWN_DRAIN_TIMEOUT", 0.1)
    _, _, closes = track_session_use(monkeypatch)
    started = asyncio.Event()
    release = asyncio.Event()
    finished = asyncio.Event()

    async def cancel_resistant_write(**_kwargs):
        started.set()
        try:
            await release.wait()
        except asyncio.CancelledError:
            await release.wait()
            raise
        finally:
            finished.set()

    FakeProject.behavior["ssh_write_file"] = cancel_resistant_write
    async with running_daemon() as (daemon, state, task):
        _reader, writer = await asyncio.open_connection("127.0.0.1", state["port"])
        request = project_request(project, "write", rel_path="a", content="x")
        writer.write(json.dumps({"token": state["token"], **request}).encode() + b"\n")
        await writer.drain()
        await asyncio.wait_for(started.wait(), 2)
        edit_env_host(project, "edited.example")
        assert (await send(state, project_request(project, "ls")))["ok"] is True
        old, new = FakeProject.instances
        assert closes == []

        assert (await send(state, {"action": "daemon.stop"}))["ok"] is True
        await asyncio.wait_for(task, 3)
        # The lease never drained, yet shutdown closed both the retired and the pooled session.
        assert not finished.is_set()
        assert sorted(map(id, closes)) == sorted(map(id, (old, new)))

        # The late release must not close the session a second time.
        handlers = list(daemon._client_tasks)
        release.set()
        await asyncio.wait_for(asyncio.gather(*handlers, return_exceptions=True), 3)
        assert finished.is_set() and len(closes) == 2
        writer.close()


async def test_cancelled_last_release_still_closes_retired_session_once(daemon_env):
    project, _ = daemon_env
    daemon = Daemon()
    entered = asyncio.Event()
    leave = asyncio.Event()
    close_started = asyncio.Event()
    allow_close = asyncio.Event()
    closed = asyncio.Event()
    close_calls = 0

    async def slow_close():
        nonlocal close_calls
        close_calls += 1
        close_started.set()
        await allow_close.wait()
        closed.set()

    async def hold_lease():
        async with daemon._lease_project(project):
            entered.set()
            await leave.wait()

    holder = asyncio.create_task(hold_lease())
    await asyncio.wait_for(entered.wait(), 2)
    FakeProject.instances[0].close = slow_close
    assert await daemon._close_sessions() == 1
    assert close_calls == 0

    # Cancel the last holder in its action, then again while its release is waiting for the close.
    holder.cancel()
    await asyncio.wait_for(close_started.wait(), 2)
    holder.cancel()
    with pytest.raises(asyncio.CancelledError):
        await asyncio.wait_for(holder, 2)
    assert not closed.is_set()

    # Shutdown joins the close already in progress instead of starting another one.
    shutdown = asyncio.create_task(daemon._close_sessions(force=True))
    allow_close.set()
    assert await asyncio.wait_for(shutdown, 2) == 0
    assert closed.is_set() and close_calls == 1
    assert daemon._retired == set()


async def test_stop_unlinks_state_before_closing_sessions(daemon_env):
    project, _ = daemon_env
    close_started = asyncio.Event()
    allow_close = asyncio.Event()
    state_during_close: list[object] = []

    async with running_daemon() as (_, state, task):
        await send(state, project_request(project, "ls"))
        first = FakeProject.instances[0]

        async def slow_close():
            state_during_close.append(ipc.read_state())
            close_started.set()
            await allow_close.wait()
            first.closed = True

        first.close = slow_close
        reply = await send(state, {"action": "daemon.stop"})
        assert reply["result"] == {"stopping": True}
        assert ipc.read_state() is None
        await asyncio.wait_for(close_started.wait(), 2)
        assert state_during_close == [None]
        allow_close.set()
        await asyncio.wait_for(task, 5)


async def test_idle_timeout_edit_applies_while_idle(daemon_env):
    _, config = daemon_env
    async with running_daemon() as (_, _state, task):
        config.write_text("idle_timeout_seconds = 1\n", encoding="utf-8")
        # No request sent after editing config.toml; _watch_idle refreshes config on its own.
        await asyncio.wait_for(asyncio.shield(task), 4)


async def test_sudo_disabled_error_includes_config_guidance(daemon_env):
    project, config = daemon_env
    FakeProject.behavior["ssh_sudo_exec"] = GhosthandError(
        "SUDO_DISABLED", "Desktop sudo approval is disabled"
    )
    async with running_daemon() as (_, state, _task):
        reply = await send(
            state, project_request(project / "sub", "sudo", argv=["/usr/bin/id"])
        )
        assert reply["ok"] is False
        error = reply["error"]
        assert error["error_code"] == "SUDO_DISABLED"
        assert str(config) in error["message"]
        assert "sudo_projects" in error["message"]
        assert error["details"]["config_path"] == str(config)
        assert error["details"]["project_dir"] == str(project.resolve())


def test_ipc_start_daemon_recovers_from_dying_daemon(monkeypatch):
    running_states = iter([True, False, True])
    connect_results = iter([None, None, ("sock", "tok")])
    spawned: list[object] = []

    class FakeProc:
        returncode = None

        def poll(self):
            return None

    monkeypatch.setattr(ipc, "daemon_running", lambda: next(running_states))
    monkeypatch.setattr(ipc, "_connect_running", lambda: next(connect_results))
    monkeypatch.setattr(ipc, "_spawn", lambda: (spawned.append(1), FakeProc())[1])
    monkeypatch.setattr(ipc.time, "sleep", lambda _: None)

    assert ipc._start_daemon() == ("sock", "tok")
    assert len(spawned) == 1


def test_ipc_exchange_treats_eof_as_connection_lost():
    client, peer = socket.socketpair()
    peer.close()
    with pytest.raises(ipc.ClientError) as exc_info:
        ipc._exchange(client, "tok", {"action": "daemon.status", "params": {}})
    assert exc_info.value.error_code == "DAEMON_CONNECTION_LOST"


def test_write_state_retries_permission_error_and_cleans_temp(daemon_env, monkeypatch):
    real_replace = daemon_module.os.replace
    calls = {"n": 0}

    def flaky_replace(src, dst):
        calls["n"] += 1
        if calls["n"] < 3:
            raise PermissionError("locked by antivirus")
        return real_replace(src, dst)

    monkeypatch.setattr(daemon_module.os, "name", "nt")
    monkeypatch.setattr(daemon_module.os, "replace", flaky_replace)
    monkeypatch.setattr(daemon_module.time, "sleep", lambda _: None)

    daemon_module._write_state({"pid": 1, "port": 1234, "token": "abc"})
    assert calls["n"] == 3
    assert ipc.read_state() == {"pid": 1, "port": 1234, "token": "abc"}

    def always_denied(src, dst):
        raise PermissionError("still locked")

    monkeypatch.setattr(daemon_module.os, "replace", always_denied)
    with pytest.raises(PermissionError):
        daemon_module._write_state({"pid": 1, "port": 1234, "token": "def"})
    tmp_files = list(ipc.state_dir().glob("*.tmp"))
    assert tmp_files == []


@pytest.mark.parametrize(
    ("action", "method_name", "params"),
    [
        ("sudo", "ssh_sudo_exec", {"argv": ["/usr/bin/id"]}),
        ("exec", "ssh_exec", {"command": "sleep 60"}),
        ("pull", "download_file", {"rel_path": "big.bin", "local_path": "/tmp/big.bin"}),
    ],
)
async def test_client_disconnect_cancels_inflight_cancellable_request(
    daemon_env, action, method_name, params
):
    project, _ = daemon_env
    started = asyncio.Event()
    cancelled = asyncio.Event()

    async def blocked(**_kwargs):
        started.set()
        try:
            await asyncio.Event().wait()
        except asyncio.CancelledError:
            cancelled.set()
            raise

    FakeProject.behavior[method_name] = blocked
    async with running_daemon() as (daemon, state, _task):
        _reader, writer = await asyncio.open_connection("127.0.0.1", state["port"])
        payload = {"token": state["token"], **project_request(project, action, **params)}
        writer.write(json.dumps(payload).encode() + b"\n")
        await writer.drain()
        await asyncio.wait_for(started.wait(), 2)

        writer.close()
        await writer.wait_closed()

        await asyncio.wait_for(cancelled.wait(), 2)
        status = await send(state, {"action": "daemon.status"})
        assert status["ok"] is True
        assert daemon._active == 0


@pytest.mark.parametrize(
    ("action", "method_name", "params"),
    [
        ("write", "ssh_write_file", {"rel_path": "a.txt", "content": "hi"}),
        ("push", "upload_file", {"local_path": "/tmp/a.bin", "rel_path": "a.bin"}),
        ("job_start", "ssh_job_start", {"command": "long-job"}),
    ],
)
async def test_client_disconnect_does_not_cancel_mutating_actions(
    daemon_env, action, method_name, params
):
    project, _ = daemon_env
    assert {"write", "patch", "push", "job_start", "job_kill", "job_prune"}.isdisjoint(
        daemon_module._CANCELLABLE_ACTIONS
    )
    started = asyncio.Event()
    allow_finish = asyncio.Event()
    finished = asyncio.Event()
    was_cancelled = False

    async def slow_mutation(**kwargs):
        nonlocal was_cancelled
        started.set()
        try:
            await allow_finish.wait()
        except asyncio.CancelledError:
            was_cancelled = True
            raise
        finished.set()
        return {"method": method_name, **kwargs}

    FakeProject.behavior[method_name] = slow_mutation
    async with running_daemon() as (_, state, _task):
        _reader, writer = await asyncio.open_connection("127.0.0.1", state["port"])
        payload = {"token": state["token"], **project_request(project, action, **params)}
        writer.write(json.dumps(payload).encode() + b"\n")
        await writer.drain()
        await asyncio.wait_for(started.wait(), 2)

        writer.close()
        await writer.wait_closed()
        await asyncio.sleep(0.05)
        assert not was_cancelled
        assert not finished.is_set()

        allow_finish.set()
        await asyncio.wait_for(finished.wait(), 2)
        assert not was_cancelled
        assert (await send(state, {"action": "daemon.status"}))["ok"] is True


async def test_status_polling_does_not_reset_idle_timeout(daemon_env):
    _, config = daemon_env
    config.write_text("idle_timeout_seconds = 1\n", encoding="utf-8")
    polls = 0
    async with running_daemon() as (_, state, task):
        for _ in range(25):
            if task.done():
                break
            try:
                reply = await send(state, {"action": "daemon.status"})
            except (OSError, ValueError):
                break
            assert reply["ok"] is True
            polls += 1
            await asyncio.sleep(0.15)
        await asyncio.wait_for(asyncio.shield(task), 4)
    assert polls >= 2


def test_main_retries_transient_lock_probe_and_exits_when_held(daemon_env, monkeypatch):
    real_try_lock = ipc.try_lock
    attempts = {"n": 0}
    sleeps: list[float] = []
    served: list[bool] = []

    def transient_lock(path):
        attempts["n"] += 1
        if attempts["n"] <= 3:
            return None
        return real_try_lock(path)

    def fake_run(coroutine):
        coroutine.close()
        served.append(ipc.daemon_running())

    monkeypatch.setattr(daemon_module, "try_lock", transient_lock)
    monkeypatch.setattr(daemon_module.time, "sleep", sleeps.append)
    monkeypatch.setattr(daemon_module.asyncio, "run", fake_run)

    assert daemon_module.main() == 0
    assert attempts["n"] == 4
    assert len(sleeps) == 3
    assert served == [True]
    assert not ipc.daemon_running()

    sleeps.clear()
    monkeypatch.setattr(daemon_module, "try_lock", lambda _path: None)
    monkeypatch.setattr(
        daemon_module.asyncio, "run", lambda _coro: pytest.fail("must not serve")
    )
    assert daemon_module.main() == 0
    assert len(sleeps) == daemon_module._LOCK_RETRY_ATTEMPTS - 1


async def test_status_and_state_include_version_git_commit_and_active_requests(daemon_env):
    project, _ = daemon_env
    from ghosthand._version import __version__

    started = asyncio.Event()
    release = asyncio.Event()

    async def slow_exec(**_kwargs):
        started.set()
        await release.wait()
        return {"ok": True}

    FakeProject.behavior["ssh_exec"] = slow_exec
    async with running_daemon() as (daemon, state, _task):
        assert state["version"] == __version__
        assert state["git_commit"] == daemon.git_commit

        idle_status = (await send(state, {"action": "daemon.status"}))["result"]
        assert idle_status["version"] == __version__
        assert idle_status["git_commit"] == daemon.git_commit
        assert idle_status["active_requests"] == 0

        inflight = asyncio.create_task(send(state, project_request(project, "exec", command="sleep")))
        await asyncio.wait_for(started.wait(), 2)
        busy_status = (await send(state, {"action": "daemon.status"}))["result"]
        assert busy_status["active_requests"] == 1
        release.set()
        assert (await inflight)["ok"] is True


async def test_stop_if_idle_closes_when_idle_and_rejects_when_busy_or_draining(daemon_env):
    project, _ = daemon_env
    started = asyncio.Event()
    release = asyncio.Event()

    async def slow_exec(**_kwargs):
        started.set()
        await release.wait()
        return {"ok": True}

    FakeProject.behavior["ssh_exec"] = slow_exec
    async with running_daemon() as (daemon, state, task):
        inflight = asyncio.create_task(send(state, project_request(project, "exec", command="sleep")))
        await asyncio.wait_for(started.wait(), 2)

        busy = await send(state, {"action": "daemon.stop_if_idle"})
        assert busy["ok"] is False
        assert busy["error"]["error_code"] == "DAEMON_BUSY"
        assert busy["error"]["details"]["active_requests"] == 1
        assert not task.done()

        release.set()
        assert (await inflight)["ok"] is True

        # Draining state rejects any newly dispatched request with DAEMON_STOPPING.
        daemon._draining = True
        draining = await send(state, {"action": "daemon.status"})
        assert draining["ok"] is False
        assert draining["error"]["error_code"] == "DAEMON_STOPPING"
        daemon._draining = False

        stopped = await send(state, {"action": "daemon.stop_if_idle"})
        assert stopped == {"ok": True, "result": {"stopped": True}}
        await asyncio.wait_for(task, 5)
    assert ipc.read_state() is None


def test_read_git_commit_supports_loose_detached_packed_and_worktree(tmp_path):
    from ghosthand._git import read_git_commit

    sha1 = "a" * 40
    sha2 = "b" * 40
    sha3 = "c" * 40

    # Non-git directory -> None
    plain = tmp_path / "plain"
    plain.mkdir()
    assert read_git_commit(plain) is None

    # Standard .git directory with loose ref
    repo = tmp_path / "repo"
    (repo / ".git" / "refs" / "heads").mkdir(parents=True)
    (repo / ".git" / "HEAD").write_text("ref: refs/heads/main\n", encoding="utf-8")
    (repo / ".git" / "refs" / "heads" / "main").write_text(f"{sha1}\n", encoding="utf-8")
    assert read_git_commit(repo) == sha1

    # Packed ref fallback when loose ref is removed
    (repo / ".git" / "refs" / "heads" / "main").unlink()
    (repo / ".git" / "packed-refs").write_text(
        f"# pack-refs\n{sha2} refs/heads/main\n^0000000000000000000000000000000000000000\n",
        encoding="utf-8",
    )
    assert read_git_commit(repo) == sha2

    # Detached HEAD
    (repo / ".git" / "HEAD").write_text(f"{sha3.upper()}\n", encoding="utf-8")
    assert read_git_commit(repo) == sha3

    # Linked worktree with file .git (gitdir: ...) + commondir pointing to main .git
    wt = tmp_path / "worktree"
    wt.mkdir()
    wt_gitdir = repo / ".git" / "worktrees" / "wt"
    wt_gitdir.mkdir(parents=True)
    (wt_gitdir / "commondir").write_text("../..\n", encoding="utf-8")
    (wt_gitdir / "HEAD").write_text("ref: refs/heads/main\n", encoding="utf-8")
    (wt / ".git").write_text(f"gitdir: {wt_gitdir}\n", encoding="utf-8")
    assert read_git_commit(wt) == sha2


async def test_daemon_and_ipc_progress_events_end_to_end(daemon_env):
    from ghosthand import sudo

    project, _ = daemon_env
    proceed_to_approved = asyncio.Event()
    proceed_to_finish = asyncio.Event()
    loop = asyncio.get_running_loop()

    async def fake_sudo(**kwargs):
        await sudo._emit_event(
            sudo._EVENT_SINK.get(),
            {"event": "sudo_approval_waiting", "timeout_seconds": 120},
        )
        await proceed_to_approved.wait()
        await sudo._emit_event(sudo._EVENT_SINK.get(), {"event": "sudo_approved"})
        await proceed_to_finish.wait()
        return {"method": "ssh_sudo_exec", **kwargs, "exit_code": 0}

    FakeProject.behavior["ssh_sudo_exec"] = fake_sudo
    lock = ipc.try_lock(ipc.state_dir() / ipc.LOCK_FILE)
    assert lock is not None
    try:
        async with running_daemon() as (_, state, _task):
            received: list[dict[str, Any]] = []

            def on_event(ev: dict[str, Any]) -> None:
                received.append(ev)
                if ev["event"] == "sudo_approval_waiting":
                    loop.call_soon_threadsafe(proceed_to_approved.set)
                elif ev["event"] == "sudo_approved":
                    loop.call_soon_threadsafe(proceed_to_finish.set)

            # New client with on_event receives both progress frames before final response.
            result = await asyncio.to_thread(
                ipc.request,
                "sudo",
                {"argv": ["/usr/bin/id"]},
                project_dir=project,
                start=False,
                on_event=on_event,
            )
            assert received == [
                {"event": "sudo_approval_waiting", "timeout_seconds": 120},
                {"event": "sudo_approved"},
            ]
            assert result == {
                "method": "ssh_sudo_exec",
                "argv": ["/usr/bin/id"],
                "cwd": ".",
                "timeout": 30,
                "exit_code": 0,
            }

            # Old client (no "events": true) receives ZERO event lines on the wire.
            proceed_to_approved.set()
            proceed_to_finish.set()
            reader, writer = await asyncio.open_connection("127.0.0.1", state["port"])
            payload = {
                "token": state["token"],
                **project_request(project, "sudo", argv=["/usr/bin/id"]),
            }
            writer.write(json.dumps(payload).encode() + b"\n")
            await writer.drain()
            raw_lines = [line async for line in reader]
            writer.close()
            await writer.wait_closed()
            assert len(raw_lines) == 1
            single = json.loads(raw_lines[0])
            assert single["ok"] is True
            assert single["result"]["exit_code"] == 0

            # Invalid token must NEVER receive event frames even when "events": true.
            reader, writer = await asyncio.open_connection("127.0.0.1", state["port"])
            bad_payload = {
                "token": "wrong-token",
                "events": True,
                **project_request(project, "sudo", argv=["/usr/bin/id"]),
            }
            writer.write(json.dumps(bad_payload).encode() + b"\n")
            await writer.drain()
            bad_lines = [line async for line in reader]
            writer.close()
            await writer.wait_closed()
            assert len(bad_lines) == 1
            bad_reply = json.loads(bad_lines[0])
            assert bad_reply["ok"] is False
            assert bad_reply["error"]["error_code"] == "AUTH_FAILED"

            # Waiting event followed by cancellation error still delivers event then raises ClientError.
            async def cancelled_sudo(**_kwargs):
                await sudo._emit_event(
                    sudo._EVENT_SINK.get(),
                    {"event": "sudo_approval_waiting", "timeout_seconds": 120},
                )
                raise GhosthandError("APPROVAL_CANCELLED", "User cancelled sudo approval")

            FakeProject.behavior["ssh_sudo_exec"] = cancelled_sudo
            cancel_events: list[dict[str, Any]] = []
            with pytest.raises(ipc.ClientError) as err:
                await asyncio.to_thread(
                    ipc.request,
                    "sudo",
                    {"argv": ["/usr/bin/id"]},
                    project_dir=project,
                    start=False,
                    on_event=cancel_events.append,
                )
            assert err.value.error_code == "APPROVAL_CANCELLED"
            assert cancel_events == [
                {"event": "sudo_approval_waiting", "timeout_seconds": 120}
            ]

            # Client disconnect after receiving waiting event cancels in-flight sudo cleanly.
            cancelled = asyncio.Event()

            async def blocked_after_waiting(**_kwargs):
                await sudo._emit_event(
                    sudo._EVENT_SINK.get(),
                    {"event": "sudo_approval_waiting", "timeout_seconds": 120},
                )
                try:
                    await asyncio.Event().wait()
                except asyncio.CancelledError:
                    cancelled.set()
                    raise

            FakeProject.behavior["ssh_sudo_exec"] = blocked_after_waiting
            reader, writer = await asyncio.open_connection("127.0.0.1", state["port"])
            req = {
                "token": state["token"],
                "events": True,
                **project_request(project, "sudo", argv=["/usr/bin/id"]),
            }
            writer.write(json.dumps(req).encode() + b"\n")
            await writer.drain()
            first_line = await asyncio.wait_for(reader.readline(), 2)
            assert json.loads(first_line) == {
                "event": "sudo_approval_waiting",
                "timeout_seconds": 120,
            }
            writer.close()
            await writer.wait_closed()
            await asyncio.wait_for(cancelled.wait(), 2)
            status = await send(state, {"action": "daemon.status"})
            assert status["ok"] is True
            assert status["result"]["active_requests"] == 0
    finally:
        ipc.release_lock(lock)


def test_ipc_exchange_backward_compatible_with_old_daemon_and_handles_events():
    import threading

    # Old daemon ignores "events": true and sends only the final response line.
    client, peer = socket.socketpair()
    seen: list[dict[str, Any]] = []

    def old_daemon():
        with peer, peer.makefile("rwb") as stream:
            seen.append(json.loads(stream.readline()))
            stream.write(json.dumps({"ok": True, "result": {"exit_code": 0}}).encode() + b"\n")
            stream.flush()

    t = threading.Thread(target=old_daemon, daemon=True)
    t.start()
    events: list[dict[str, Any]] = []
    res = ipc._exchange(
        client,
        "tok",
        {"action": "sudo", "params": {"argv": ["/usr/bin/id"]}},
        on_event=events.append,
    )
    t.join(2)
    assert res == {"exit_code": 0}
    assert events == []
    assert seen[0]["events"] is True

    # Without on_event, "events" is omitted from the wire request.
    client2, peer2 = socket.socketpair()
    seen2: list[dict[str, Any]] = []

    def plain_daemon():
        with peer2, peer2.makefile("rwb") as stream:
            seen2.append(json.loads(stream.readline()))
            stream.write(json.dumps({"ok": True, "result": {"ok": 1}}).encode() + b"\n")
            stream.flush()

    t2 = threading.Thread(target=plain_daemon, daemon=True)
    t2.start()
    res2 = ipc._exchange(client2, "tok", {"action": "ls", "params": {}})
    t2.join(2)
    assert res2 == {"ok": 1}
    assert "events" not in seen2[0]


def test_ipc_exchange_polls_timeouts_handles_chunked_frames_and_interrupts(monkeypatch):
    import threading
    import time

    # 1. Tolerates multiple short recv timeouts, receives coalesced/chunked events + response.
    monkeypatch.setattr(ipc, "_RECV_POLL_TIMEOUT", 0.02)
    client, peer = socket.socketpair()
    received_events: list[dict[str, Any]] = []

    def slow_chunked_daemon():
        with peer:
            raw = b""
            while b"\n" not in raw:
                raw += peer.recv(4096)
            # Delay longer than several _RECV_POLL_TIMEOUT cycles.
            time.sleep(0.08)
            frame1 = json.dumps({"event": "sudo_approval_waiting", "timeout_seconds": 120}).encode() + b"\n"
            frame2 = json.dumps({"ok": True, "result": {"exit_code": 0}}).encode() + b"\n"
            # Send first frame split in two, then second part of frame1 + entire frame2 coalesced.
            peer.sendall(frame1[:10])
            time.sleep(0.05)
            peer.sendall(frame1[10:] + frame2)

    t = threading.Thread(target=slow_chunked_daemon, daemon=True)
    t.start()
    result = ipc._exchange(
        client,
        "tok",
        {"action": "exec", "params": {"command": "sleep 1"}},
        on_event=received_events.append,
    )
    t.join(2)
    assert result == {"exit_code": 0}
    assert received_events == [{"event": "sudo_approval_waiting", "timeout_seconds": 120}]

    # 2. KeyboardInterrupt during recv loop closes socket immediately and propagates.
    class InterruptSocket:
        def __init__(self) -> None:
            self.closed = False
            self.timeout: float | None = None
            self.recv_calls = 0

        def __enter__(self):
            return self

        def __exit__(self, *_exc: object) -> None:
            self.closed = True

        def settimeout(self, value: float | None) -> None:
            self.timeout = value

        def send(self, data: memoryview) -> int:
            return len(data)

        def recv(self, _size: int) -> bytes:
            self.recv_calls += 1
            if self.recv_calls < 3:
                raise TimeoutError("poll")
            raise KeyboardInterrupt()

    fake_sock = InterruptSocket()
    with pytest.raises(KeyboardInterrupt):
        ipc._exchange(
            cast(socket.socket, fake_sock),
            "tok",
            {"action": "exec", "params": {"command": "sleep 60"}},
        )
    assert fake_sock.closed is True
    assert fake_sock.timeout == 0.02
    assert fake_sock.recv_calls == 3


def test_ipc_exchange_prechecks_max_request_bytes(monkeypatch):
    assert daemon_module.MAX_REQUEST_BYTES == ipc.MAX_REQUEST_BYTES
    monkeypatch.setattr(ipc, "MAX_REQUEST_BYTES", 128)
    client, peer = socket.socketpair()
    try:
        with pytest.raises(ipc.ClientError) as err:
            ipc._exchange(
                client,
                "tok",
                {"action": "write", "params": {"rel_path": "a.txt", "content": "x" * 200}},
            )
        assert err.value.error_code == "INVALID_REQUEST"
        assert "128 bytes" in str(err.value)
        # Client closed socket without sending oversized bytes (no race into DAEMON_CONNECTION_LOST).
        peer.settimeout(1.0)
        assert peer.recv(1024) == b""
    finally:
        peer.close()


async def test_ipc_version_mismatch_hint_on_unknown_action_or_params(daemon_env, monkeypatch):
    import threading

    project, _ = daemon_env

    # 1. Direct _exchange check for Unknown action & Unknown parameters vs normal errors.
    def run_error_reply(error_code: str, message: str, daemon_version: str | None) -> ipc.ClientError:
        client, peer = socket.socketpair()

        def responder():
            with peer, peer.makefile("rwb") as stream:
                stream.readline()
                reply = {"ok": False, "error": {"error_code": error_code, "message": message, "details": {}}}
                stream.write(json.dumps(reply).encode() + b"\n")
                stream.flush()

        t = threading.Thread(target=responder, daemon=True)
        t.start()
        with pytest.raises(ipc.ClientError) as exc_info:
            ipc._exchange(
                client,
                "tok",
                {"action": "new_cmd", "params": {}},
                daemon_version=daemon_version,
            )
        t.join(2)
        return exc_info.value

    err_action = run_error_reply("INVALID_ARGUMENT", "Unknown action", "0.1.0")
    assert err_action.error_code == "INVALID_ARGUMENT"
    assert f"running daemon is v0.1.0 while CLI is v{ipc.__version__}" in str(err_action)
    assert "ghosthand daemon stop" in str(err_action)

    err_params = run_error_reply("INVALID_ARGUMENT", "Unknown parameters", "0.1.0")
    assert f"running daemon is v0.1.0 while CLI is v{ipc.__version__}" in str(err_params)

    # Same version or missing version or unrelated error must NOT append mismatch hint.
    err_same = run_error_reply("INVALID_ARGUMENT", "Unknown action", ipc.__version__)
    assert "ghosthand daemon stop" not in str(err_same)
    err_none = run_error_reply("INVALID_ARGUMENT", "Unknown action", None)
    assert "ghosthand daemon stop" not in str(err_none)
    err_other = run_error_reply("INVALID_ARGUMENT", "Missing or invalid parameter: rel_path", "0.1.0")
    assert "ghosthand daemon stop" not in str(err_other)

    # 2. End-to-end via daemon.json version read by _connect_running() and ipc.request().
    lock = ipc.try_lock(ipc.state_dir() / ipc.LOCK_FILE)
    assert lock is not None
    try:
        async with running_daemon() as (_daemon, state, _task):
            state_path = ipc.state_dir() / ipc.STATE_FILE
            state_path.write_text(json.dumps({**state, "version": "0.1.0"}), encoding="utf-8")
            with pytest.raises(ipc.ClientError) as e2e_err:
                await asyncio.to_thread(
                    ipc.request,
                    "future_action",
                    {},
                    project_dir=project,
                    start=False,
                )
            assert e2e_err.value.error_code == "INVALID_ARGUMENT"
            assert f"running daemon is v0.1.0 while CLI is v{ipc.__version__}" in str(e2e_err.value)
            assert "ghosthand daemon stop" in str(e2e_err.value)
    finally:
        ipc.release_lock(lock)


async def test_daemon_read_timeout_and_abrupt_disconnect_do_not_leak_active(daemon_env, monkeypatch):
    monkeypatch.setattr(daemon_module, "_REQUEST_READ_TIMEOUT", 0.05)
    async with running_daemon() as (daemon, state, _task):
        daemon._last_activity -= 50.0
        before_activity = daemon._last_activity

        # Silent connection times out cleanly with INVALID_REQUEST and does not reset idle activity.
        reader, writer = await asyncio.open_connection("127.0.0.1", state["port"])
        line = await asyncio.wait_for(reader.readline(), 2)
        reply = json.loads(line)
        assert reply["ok"] is False
        assert reply["error"]["error_code"] == "INVALID_REQUEST"
        assert "Timed out" in reply["error"]["message"]
        writer.close()
        await writer.wait_closed()

        # Abrupt transport reset does not escape or leak _active.
        _r2, w2 = await asyncio.open_connection("127.0.0.1", state["port"])
        assert w2.transport is not None
        w2.transport.abort()
        await asyncio.sleep(0.08)

        assert daemon._active == 0
        assert daemon._client_tasks == set()
        assert daemon._last_activity == before_activity
        status = await send(state, {"action": "daemon.status"})
        assert status["ok"] is True
        assert status["result"]["active_requests"] == 0


async def test_daemon_stop_does_not_deadlock_on_half_open_or_inflight_requests(daemon_env):
    project, _ = daemon_env
    started = asyncio.Event()
    cancelled = asyncio.Event()

    async def stuck_exec(**_kwargs):
        started.set()
        try:
            await asyncio.Event().wait()
        except asyncio.CancelledError:
            cancelled.set()
            raise

    FakeProject.behavior["ssh_exec"] = stuck_exec
    async with running_daemon() as (daemon, state, task):
        # 1. Open a half-open connection that sends nothing.
        _half_reader, half_writer = await asyncio.open_connection("127.0.0.1", state["port"])
        # 2. Start a long-running cancellable exec request.
        _inflight_reader, inflight_writer = await asyncio.open_connection("127.0.0.1", state["port"])
        inflight_req = {"token": state["token"], **project_request(project, "exec", command="sleep 999")}
        inflight_writer.write(json.dumps(inflight_req).encode() + b"\n")
        await inflight_writer.drain()
        await asyncio.wait_for(started.wait(), 2)

        try:
            # 3. Stop the daemon; it must cancel lingering client tasks and exit promptly (no 3.12+ deadlock).
            stop_reply = await asyncio.wait_for(send(state, {"action": "daemon.stop"}), 2)
            assert stop_reply == {"ok": True, "result": {"stopping": True}}
            await asyncio.wait_for(cancelled.wait(), 2)
            await asyncio.wait_for(task, 3)
            assert daemon._active == 0
            assert daemon._client_tasks == set()
            assert ipc.read_state() is None
        finally:
            half_writer.close()
            inflight_writer.close()
            for w in (half_writer, inflight_writer):
                try:
                    await w.wait_closed()
                except OSError:
                    pass


async def test_daemon_stop_bounds_wait_when_client_ignores_cancellation(daemon_env, monkeypatch):
    project, _ = daemon_env
    monkeypatch.setattr(daemon_module, "_SHUTDOWN_DRAIN_TIMEOUT", 0.1)
    started = asyncio.Event()
    release = asyncio.Event()

    async def stubborn_write(**_kwargs):
        started.set()
        try:
            await release.wait()
        except asyncio.CancelledError:
            # Simulate a slow shielded teardown taking longer than _SHUTDOWN_DRAIN_TIMEOUT.
            await asyncio.sleep(0.5)
            raise
        return {"ok": True}

    FakeProject.behavior["ssh_write_file"] = stubborn_write
    async with running_daemon() as (_daemon, state, task):
        _r, writer = await asyncio.open_connection("127.0.0.1", state["port"])
        req = {
            "token": state["token"],
            **project_request(project, "write", rel_path="a.txt", content="hi"),
        }
        writer.write(json.dumps(req).encode() + b"\n")
        await writer.drain()
        await asyncio.wait_for(started.wait(), 2)
        try:
            reply = await asyncio.wait_for(send(state, {"action": "daemon.stop"}), 2)
            assert reply == {"ok": True, "result": {"stopping": True}}
            await asyncio.wait_for(task, 2)
        finally:
            release.set()
            writer.close()
            try:
                await writer.wait_closed()
            except OSError:
                pass


async def test_daemon_env_file_pooling_hot_reload_and_status(daemon_env, tmp_path):
    project, _ = daemon_env
    targets_dir = tmp_path / "targets"
    targets_dir.mkdir()
    env_a = targets_dir / "host-a.env"
    env_b = targets_dir / "host-b.env"
    env_a.write_text(
        "SSH_HOST=a.example\nSSH_USER=alice\nREMOTE_PROJECT_ROOT=/srv/a\n",
        encoding="utf-8",
    )
    env_b.write_text(
        "WSL_DISTRO=Ubuntu-22.04\nWSL_USER=bob\nREMOTE_PROJECT_ROOT=/home/bob/b\n",
        encoding="utf-8",
    )

    async with running_daemon() as (_, state, _task):
        # Two env files in the same directory pool independently without thrashing.
        r_a1 = await send(state, {"action": "ls", "env_file": str(env_a), "params": {}})
        r_b1 = await send(state, {"action": "ls", "env_file": str(env_b), "params": {}})
        r_a2 = await send(state, {"action": "ls", "env_file": str(env_a), "params": {}})
        r_default = await send(state, project_request(project, "ls"))
        assert r_a1["ok"] and r_b1["ok"] and r_a2["ok"] and r_default["ok"]
        assert len(FakeProject.instances) == 3
        proj_a, proj_b, _proj_default = FakeProject.instances
        assert proj_a.settings.host == "a.example"
        assert proj_a.settings.env_file == env_a.resolve()
        assert proj_b.settings.is_wsl and proj_b.settings.wsl_distro == "Ubuntu-22.04"
        assert proj_b.settings.env_file == env_b.resolve()
        assert proj_a.output_cache_dir != proj_b.output_cache_dir
        assert not proj_a.closed and not proj_b.closed

        # daemon.status includes env_file ONLY for --env-file sessions.
        status_sessions = (await send(state, {"action": "daemon.status"}))["result"]["sessions"]
        by_target = {s["target"]: s for s in status_sessions}
        assert by_target["alice@a.example:22"]["env_file"] == str(env_a.resolve())
        assert by_target["alice@a.example:22"]["project_dir"] == str(targets_dir.resolve())
        assert by_target["wsl:bob@Ubuntu-22.04"]["env_file"] == str(env_b.resolve())
        assert "env_file" not in by_target["dev@file.example:22"]

        # Editing env_a hot-reloads ONLY proj_a; proj_b stays alive.
        env_a.write_text(
            "SSH_HOST=a-reloaded.example\nSSH_USER=alice\nREMOTE_PROJECT_ROOT=/srv/a2\n",
            encoding="utf-8",
        )
        r_a3 = await send(state, {"action": "ls", "env_file": str(env_a), "params": {}})
        assert r_a3["ok"]
        assert proj_a.closed
        assert not proj_b.closed
        proj_a_new = FakeProject.instances[-1]
        assert proj_a_new.settings.host == "a-reloaded.example"

        # Deleting env_a closes its cached session and fails with CONFIG_MISSING.
        env_a.unlink()
        r_missing = await send(state, {"action": "ls", "env_file": str(env_a), "params": {}})
        assert r_missing["ok"] is False
        assert r_missing["error"]["error_code"] == "CONFIG_MISSING"
        assert proj_a_new.closed
        assert not proj_b.closed


async def test_daemon_rejects_invalid_project_dir_and_env_file_combinations(daemon_env, tmp_path):
    project, _ = daemon_env
    env_file = project / ".ghosthand.env"
    missing_dir = project / "does-not-exist"

    async with running_daemon() as (_, state, _task):
        # Combining project_dir and env_file rejected.
        both = await send(
            state,
            {
                "action": "ls",
                "project_dir": str(project),
                "env_file": str(env_file),
                "params": {},
            },
        )
        assert both["ok"] is False
        assert both["error"]["error_code"] == "INVALID_ARGUMENT"
        assert "cannot be combined" in both["error"]["message"]

        # Relative or non-string env_file, or neither provided -> INVALID_ARGUMENT.
        for bad in (
            {"action": "ls", "env_file": "relative.env", "params": {}},
            {"action": "ls", "env_file": 123, "params": {}},
            {"action": "ls", "params": {}},
        ):
            reply = await send(state, bad)
            assert reply["ok"] is False
            assert reply["error"]["error_code"] == "INVALID_ARGUMENT", bad

        # Non-existent project_dir inside a parent that HAS .ghosthand.env must fail instead of walking up!
        missing_reply = await send(state, project_request(missing_dir, "ls"))
        assert missing_reply["ok"] is False
        assert missing_reply["error"]["error_code"] == "INVALID_ARGUMENT"
        assert "does not exist" in missing_reply["error"]["message"]

        # Passing a regular file as project_dir fails with a clear --env-file hint.
        file_reply = await send(state, project_request(env_file, "ls"))
        assert file_reply["ok"] is False
        assert file_reply["error"]["error_code"] == "INVALID_ARGUMENT"
        assert "not a directory" in file_reply["error"]["message"]
        assert "--env-file" in file_reply["error"]["message"]

    assert FakeProject.instances == []


async def test_daemon_env_file_sudo_policy_resolves_symlinks_and_error_details(
    daemon_env, tmp_path, monkeypatch
):
    _, config = daemon_env
    allowed_dir = tmp_path / "allowed"
    denied_dir = tmp_path / "denied"
    allowed_dir.mkdir()
    denied_dir.mkdir()
    real_denied = denied_dir / "target.env"
    real_denied.write_text(ENV_TEXT, encoding="utf-8")
    real_allowed = allowed_dir / "trusted.env"
    real_allowed.write_text(ENV_TEXT, encoding="utf-8")
    config.write_text(f"sudo_projects = [{json.dumps(str(allowed_dir))}]\n", encoding="utf-8")

    # Simulate symlink in allowed_dir pointing to real_denied (works even without Windows symlink privileges).
    link_in_allowed = allowed_dir / "sneaky-link.env"
    orig_resolve = Path.resolve

    def fake_resolve(self: Path, strict: bool = False) -> Path:
        if self == link_in_allowed:
            return orig_resolve(real_denied, strict=strict)
        return orig_resolve(self, strict=strict)

    monkeypatch.setattr(Path, "resolve", fake_resolve)

    async with running_daemon() as (_, state, _task):
        # Symlink inside allowed_dir -> real_denied must NOT inherit allowed_dir's sudo permission.
        r_link = await send(state, {"action": "ls", "env_file": str(link_in_allowed), "params": {}})
        assert r_link["ok"] is True
        assert FakeProject.instances[-1].sudo_enabled is False

        # Real file inside allowed_dir DOES get sudo_enabled=True.
        r_ok = await send(state, {"action": "ls", "env_file": str(real_allowed), "params": {}})
        assert r_ok["ok"] is True
        assert FakeProject.instances[-1].sudo_enabled is True

        # SUDO_DISABLED with env_file includes real parent project_dir and env_file in details.
        FakeProject.behavior["ssh_sudo_exec"] = GhosthandError(
            "SUDO_DISABLED", "disabled"
        )
        r_sudo = await send(
            state,
            {
                "action": "sudo",
                "env_file": str(link_in_allowed),
                "params": {"argv": ["/usr/bin/id"]},
            },
        )
        assert r_sudo["ok"] is False
        assert r_sudo["error"]["error_code"] == "SUDO_DISABLED"
        assert json.dumps(str(denied_dir.resolve())) in r_sudo["error"]["message"]
        assert r_sudo["error"]["details"]["project_dir"] == str(denied_dir.resolve())
        assert r_sudo["error"]["details"]["env_file"] == str(real_denied.resolve())


def test_ipc_version_mismatch_hint_for_old_daemon_rejecting_env_file():
    import threading

    def exchange_with_old_daemon(
        message: dict[str, Any], daemon_version: str | None
    ) -> ipc.ClientError:
        client, peer = socket.socketpair()

        def responder():
            with peer, peer.makefile("rwb") as stream:
                stream.readline()
                reply = {
                    "ok": False,
                    "error": {
                        "error_code": "INVALID_ARGUMENT",
                        "message": "project_dir must be an absolute local path",
                        "details": {},
                    },
                }
                stream.write(json.dumps(reply).encode() + b"\n")
                stream.flush()

        t = threading.Thread(target=responder, daemon=True)
        t.start()
        with pytest.raises(ipc.ClientError) as exc_info:
            ipc._exchange(client, "tok", message, daemon_version=daemon_version)
        t.join(2)
        return exc_info.value

    err_old = exchange_with_old_daemon(
        {"action": "ls", "env_file": "/tmp/prod.env", "params": {}}, "0.7.1"
    )
    assert f"running daemon is v0.7.1 while CLI is v{ipc.__version__}" in str(err_old)
    assert "ghosthand daemon stop" in str(err_old)

    # Same version or non-env_file request does NOT append the restart hint.
    err_same = exchange_with_old_daemon(
        {"action": "ls", "env_file": "/tmp/prod.env", "params": {}}, ipc.__version__
    )
    assert "ghosthand daemon stop" not in str(err_same)
    err_no_env = exchange_with_old_daemon(
        {"action": "ls", "project_dir": "relative", "params": {}}, "0.7.1"
    )
    assert "ghosthand daemon stop" not in str(err_no_env)


async def test_daemon_handles_nul_oserror_and_env_file_replaced_by_dir(
    daemon_env, tmp_path, monkeypatch
):
    targets_dir = tmp_path / "targets"
    targets_dir.mkdir()
    env_file = targets_dir / "swap.env"
    env_file.write_text(ENV_TEXT, encoding="utf-8")

    async with running_daemon() as (_, state, _task):
        # Raw IPC NUL bytes or whitespace-only paths return INVALID_ARGUMENT, never INTERNAL_ERROR.
        for bad in (
            {"action": "ls", "project_dir": f"{tmp_path}\x00evil", "params": {}},
            {"action": "ls", "env_file": f"{tmp_path}\x00evil.env", "params": {}},
            {"action": "ls", "project_dir": "   ", "params": {}},
            {"action": "ls", "env_file": "   ", "params": {}},
        ):
            reply = await send(state, bad)
            assert reply["ok"] is False
            assert reply["error"]["error_code"] == "INVALID_ARGUMENT", bad

        # Path OSError (e.g. WinError 123 on bad?path or symlink loop) returns structured error, never INTERNAL_ERROR.
        bad_dir = tmp_path / "bad?dir"
        bad_env = tmp_path / "bad?env.env"
        orig_exists = Path.exists
        orig_resolve = Path.resolve

        def fake_exists(self: Path) -> bool:
            if "bad?dir" in str(self):
                raise OSError("illegal path")
            return orig_exists(self)

        def fake_resolve(self: Path, strict: bool = False) -> Path:
            if "bad?env.env" in str(self):
                raise OSError("illegal env path")
            return orig_resolve(self, strict=strict)

        monkeypatch.setattr(Path, "exists", fake_exists)
        monkeypatch.setattr(Path, "resolve", fake_resolve)

        r_bad_dir = await send(state, project_request(bad_dir, "ls"))
        assert r_bad_dir["ok"] is False
        assert r_bad_dir["error"]["error_code"] == "INVALID_ARGUMENT"

        r_bad_env = await send(
            state, {"action": "ls", "env_file": str(bad_env), "params": {}}
        )
        assert r_bad_env["ok"] is False
        assert r_bad_env["error"]["error_code"] == "CONFIG_INVALID"

        monkeypatch.setattr(Path, "exists", orig_exists)
        monkeypatch.setattr(Path, "resolve", orig_resolve)

        # Cached --env-file replaced by a directory on disk closes stale session and returns CONFIG_INVALID.
        ok = await send(state, {"action": "ls", "env_file": str(env_file), "params": {}})
        assert ok["ok"] is True
        cached_proj = FakeProject.instances[-1]
        assert not cached_proj.closed

        env_file.unlink()
        env_file.mkdir()
        replaced = await send(
            state, {"action": "ls", "env_file": str(env_file), "params": {}}
        )
        assert replaced["ok"] is False
        assert replaced["error"]["error_code"] == "CONFIG_INVALID"
        assert cached_proj.closed


async def test_daemon_reports_config_invalid_when_user_config_is_a_directory(daemon_env):
    project, config = daemon_env
    config.mkdir()

    async with running_daemon() as (_, state, _task):
        # Project request must fail with CONFIG_INVALID instead of silently using default UserConfig.
        reply = await send(state, project_request(project, "ls"))
        assert reply["ok"] is False
        assert reply["error"]["error_code"] == "CONFIG_INVALID"

        # daemon.status must also surface config_error.
        status = await send(state, {"action": "daemon.status"})
        assert status["ok"] is True
        assert "config_error" in status["result"]
        assert "Cannot read user config" in status["result"]["config_error"]
