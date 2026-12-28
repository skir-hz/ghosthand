# pyright: standard
import asyncio
from contextlib import AsyncExitStack
from types import SimpleNamespace
from unittest.mock import AsyncMock, Mock

import asyncssh
import pytest

from ghosthand.errors import GhosthandError
from ghosthand.project import SSHProject
from ghosthand.settings import Settings


@pytest.fixture
def alias_config(project_env, monkeypatch):
    for var in ("USERPROFILE", "HOME"):
        monkeypatch.setenv(var, str(project_env))
    monkeypatch.setenv("SSH_HOST_ALIAS", "target")
    monkeypatch.setenv("REMOTE_PROJECT_ROOT", "/")
    ssh = project_env / ".ssh"
    ssh.mkdir()
    (ssh / "config").write_text("Include hosts.conf\n")
    return ssh / "hosts.conf"


@pytest.mark.parametrize(
    "directive",
    ["Match exec true", "ProxyCommand ssh %h", "ProxyJump x\nHost x\n ProxyJump y"],
)
def test_unsupported_config(alias_config, directive):
    alias_config.write_text(f"Host target\n {directive}\n")
    with pytest.raises(GhosthandError) as error:
        Settings.from_env()
    assert error.value.error_code == "CONFIG_INVALID"


def test_alias_conflicts_with_direct_host(alias_config, monkeypatch):
    monkeypatch.setenv("SSH_HOST", "direct")
    with pytest.raises(GhosthandError, match="mutually exclusive"):
        Settings.from_env()


async def test_verified_two_jump_chain(alias_config, project_env, monkeypatch):
    known_hosts = project_env / "known_hosts"
    monkeypatch.setenv("SSH_KNOWN_HOSTS", str(known_hosts))
    endpoints = ["first", "second", "target"]
    ports = []
    entries = []
    servers = []
    host_keys = []
    identities = []

    class Server(asyncssh.SSHServer):
        def __init__(self, index):
            self.index = index
            self.closed = asyncio.Event()
            servers.append(self)

        def connection_made(self, conn):
            self.connection = conn

        def connection_lost(self, exc):
            self.closed.set()

        def connection_requested(self, dest_host, dest_port, orig_host, orig_port):
            return (
                self.index < 2
                and dest_host == "127.0.0.1"
                and dest_port == ports[self.index + 1]
            )

        def public_key_auth_supported(self):
            return True

        def validate_public_key(self, username, key):
            return (
                username == endpoints[self.index]
                and key == identities[self.index].convert_to_public()
            )

    async with AsyncExitStack() as stack:
        for i, name in enumerate(endpoints):
            host_key = asyncssh.generate_private_key("ssh-ed25519")
            host_keys.append(host_key)
            identity = asyncssh.generate_private_key("ssh-ed25519")
            identities.append(identity)
            keyfile = project_env / f"{name}_key"
            keyfile.write_bytes(identity.export_private_key())
            listener = await stack.enter_async_context(
                await asyncssh.listen(
                    "127.0.0.1",
                    0,
                    config=None,
                    server_factory=lambda i=i: Server(i),
                    server_host_keys=[host_key],
                    sftp_factory=lambda chan: asyncssh.SFTPServer(
                        chan, chroot=str(project_env)
                    ),
                )
            )
            ports.append(listener.get_port())
            entries.append(
                f"Host {name}\n HostName 127.0.0.1\n User {name}\n Port {ports[i]}\n IdentityFile ~/{keyfile.name}\n"
            )
        alias_config.write_text(
            "".join(entries)
            .replace("User first", "User unused")
            .replace(f"Port {ports[1]}", "Port 1")
            + f" ProxyJump first@first,second:{ports[1]}\nHost *\n StrictHostKeyChecking no\n UserKnownHostsFile /dev/null\n ForwardAgent yes\n ForwardX11 yes\n"
        )
        settings = Settings.from_env()
        assert settings.target == f"target@127.0.0.1:{ports[2]}"
        # Make the target stanza unusable without all three explicit overrides.
        alias_config.write_text(
            alias_config.read_text()
            .replace("User target", "User other")
            .replace(f"Port {ports[2]}", "Port 1")
            .replace("~/target_key", "~/missing")
        )
        monkeypatch.setenv("SSH_PORT", str(ports[2]))
        monkeypatch.setenv("SSH_USER", "target")
        monkeypatch.setenv("SSH_KEY_PATH", str(project_env / "target_key"))
        project = SSHProject(Settings.from_env())
        stack.push_async_callback(project._close)
        lines = [
            f"[127.0.0.1]:{port} ".encode() + k.export_public_key()
            for port, k in zip(ports, host_keys)
        ]
        for i in range(3):
            for replacement in (
                b"127.0.0.1 " + host_keys[i].export_public_key(),
                f"[127.0.0.1]:{ports[i]} ".encode()
                + host_keys[(i + 1) % 3].export_public_key(),
            ):
                invalid = lines.copy()
                invalid[i] = replacement
                known_hosts.write_bytes(b"".join(invalid))
                with pytest.raises(GhosthandError) as error:
                    await project.ssh_ls()
                assert error.value.error_code == "HOST_KEY_FAILED"
                await asyncio.wait_for(
                    asyncio.gather(*(s.closed.wait() for s in servers)), 3
                )
                servers.clear()
        known_hosts.write_bytes(b"".join(lines))
        for attempt in range(2):
            assert (await project.ssh_ls())["target"] == settings.target
            await project.ssh_ls()
            assert [s.index for s in servers] == [0, 1, 2]
            if attempt == 0:
                servers[0].connection.abort()
                assert project._connection is not None
                await asyncio.wait_for(project._connection.wait_closed(), 3)
            else:
                project.sudo_enabled = True
                approve = AsyncMock(
                    side_effect=GhosthandError("APPROVAL_CANCELLED", "cancelled")
                )
                monkeypatch.setattr("ghosthand.sudo._approve_sudo", approve)
                with pytest.raises(GhosthandError, match="cancelled"):
                    await project.ssh_sudo_exec(["/bin/true"])
                assert approve.await_args is not None
                prompt = approve.await_args.args[0]
                assert (prompt["user"], prompt["host"], prompt["port"]) == (
                    "target",
                    "127.0.0.1",
                    ports[2],
                )
                await project._close()
            await asyncio.wait_for(
                asyncio.gather(*(s.closed.wait() for s in servers)), 3
            )
            servers.clear()


async def test_cancelled_setup_closes_chain_and_isolates_credentials(
    alias_config, remote, monkeypatch
):
    _, connect, conn, sftp = remote
    alias_config.write_text(
        "Host target\n HostName app.internal\n ProxyJump jump\nHost jump\n IdentityFile ~/jump_key\n"
    )
    monkeypatch.setenv("SSH_KEY_PATH", "target_key")
    monkeypatch.setenv("SSH_PASSWORD", "target_password")
    monkeypatch.setenv("SSH_KEY_PASSPHRASE", "target_passphrase")
    project = SSHProject(Settings.from_env())
    jump = SimpleNamespace(close=Mock(), wait_closed=AsyncMock())
    connect.side_effect = [jump, conn]
    entered = asyncio.Event()

    async def pending(path):
        entered.set()
        await asyncio.Future()

    sftp.realpath.side_effect = pending
    task = asyncio.create_task(project.ssh_ls())
    await asyncio.wait_for(entered.wait(), 2)
    task.cancel()
    with pytest.raises(asyncio.CancelledError):
        await task
    first, target = (call.kwargs for call in connect.await_args_list)
    assert first["x509_trusted_certs"] is None
    assert target["x509_trusted_certs"] is None
    assert "passphrase" not in first and "password" not in first
    assert first["client_keys"] == [str(alias_config.parents[1] / "jump_key")]
    assert target["tunnel"] is jump
    assert (target["password"], target["passphrase"], target["client_keys"]) == (
        "target_password",
        "target_passphrase",
        ["target_key"],
    )
    for opts in (first, target):
        assert opts["config"] is None
        assert opts["agent_forwarding"] is opts["x11_forwarding"] is False
    for connection in (jump, conn):
        connection.close.assert_called_once()
        connection.wait_closed.assert_awaited_once()
    sftp.exit.assert_called_once()
    sftp.wait_closed.assert_awaited_once()
