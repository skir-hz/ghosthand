# ghosthand

English | [简体中文](README.zh-CN.md)

Lightweight toolkit for operating remote Linux hosts over AsyncSSH or local Windows WSL distributions: a thin `ghosthand` CLI backed by a local session daemon and an Agent Skill, plus a compatible `stdio` MCP server.

- CLI + daemon + Skill (primary): any agent shell can invoke `ghosthand`; the background daemon keeps one pooled session per project, and the bundled Skill teaches agents when and how to use it without per-host MCP wiring.
- Zero remote agent setup: talks to remote Linux via standard `sshd` (`exec` + SFTP), or connects natively to local Windows WSL distros via `wsl.exe` without `sshd`.
- Multiplexed and resilient: single AsyncSSH connection + persistent SFTP channel (or persistent `wsl_fs.py` stdio worker in WSL), bounded concurrency (default 4), and automatic single reconnect for read-only calls.
- Project templates included: scaffold ready-to-use SSH or WSL folders (`.ghosthand.env` + `AGENTS.md`) via `ghosthand init`.
- Security baseline: strict `known_hosts` verification, disabled agent/X11 forwarding, atomic writes with SHA-256 overwrite protection, optional path allowlists, and interactive Windows desktop approval for one-time `sudo`.

## Architecture

```text
Agent shell / terminal                       Local AI Client (MCP compatible mode)
   │  ghosthand <command> (thin CLI)            │  stdio (JSON-RPC)
   ▼                                            ▼
ghosthand.daemon (127.0.0.1 + token)         server.py → ghosthand.mcp_server
   │  one pooled session per project            │
   └──────────────► ghosthand.project ◄─────────┘
                      │
   ├─[SSH mode]  AsyncSSH + persistent SFTP + Semaphore(4) ──► Remote Linux sshd
   └─[WSL mode]  wsl.exe  + persistent wsl_fs.py + Semaphore(4) ──► Local WSL distro
```

## Requirements & Installation

- Local host: Python 3.10+ (`tkinter` on an interactive Windows desktop only if enabling `sudo`).
- Target Linux (SSH or WSL): POSIX shell, `/proc` (or `ps`), `awk`, `sleep`, and an isolated process-group launcher (util-linux `setsid --wait`, `python3`, or plain/BusyBox `setsid`); search supports `rg`, `git`, or `grep` (`.gitignore` filtering and `globs` require `rg` or `git`). Background jobs and WSL mode require Python 3.9+ on the Linux side (background jobs inspect `/proc` directly without requiring `procps`).

Install in a virtual environment and register the global command (Windows PowerShell; `uv tool install -e .` and `pipx install -e .` also work):

```powershell
py -m venv .venv
.\.venv\Scripts\python.exe -m pip install -e .
.\.venv\Scripts\ghosthand.exe install --with-skill   # add CLI to PATH + install global Skill
# Include dev/test dependencies:
# .\.venv\Scripts\python.exe -m pip install -e ".[dev]"
```

Open a new terminal afterwards. For what `ghosthand install` changes and how to uninstall, see the [Reference Guide](docs/reference.md#installation--ghosthand-init-behavior).

## Quick Start

### 1. Install the Agent Skill

If you skipped `--with-skill` during installation, or want a project/custom scope:

```powershell
ghosthand skill install                        # global: ~/.agents/skills/ghosthand/
ghosthand skill install --project .            # project: ./.agents/skills/ghosthand/
ghosthand skill install --dir .claude/skills   # custom: <dir>/ghosthand/
```

### 2. Initialize a Project Folder

This generates `.ghosthand.env`, `AGENTS.md`, and a minimal `.gitignore` (if absent) without overwriting existing files by default:

```powershell
# SSH direct (default remote-workspace: source and runtime live on the remote)
ghosthand init ssh D:\work\my-app --host dev.example.com --user developer --root /srv/my-app

# Local folder is the source repo; the remote is only a deployment/ops target
ghosthand init ssh D:\work\local-repo --host prod.example.com --user deploy --root /srv/app --workspace-mode ops-target

# Local Windows WSL
ghosthand init wsl D:\work\my-wsl-app --distro Ubuntu-22.04 --user developer --root /home/developer/my-wsl-app
```

For a `~/.ssh/config` alias or jump host, replace `--host` with `--alias app`; for an existing repository that only needs the config file, add `--env-only`. See the [Reference Guide](docs/reference.md#installation--ghosthand-init-behavior) for other options.

### 3. Check the Configuration & Verify the Connection

`ghosthand` searches upward from the current directory for `.ghosthand.env`. Never commit it, or any custom env file used with `--env-file`, to Git.

SSH direct example:

```dotenv
SSH_HOST=dev.example.com
SSH_USER=developer
REMOTE_PROJECT_ROOT=/srv/project
SSH_KNOWN_HOSTS=C:/Users/Developer/.ssh/known_hosts
# GHOSTHAND_MODE=remote-workspace   # or ops-target when the remote is only a deployment/ops target
```

Before the first connection, verify the host key fingerprint and only then add it to `SSH_KNOWN_HOSTS` (required for every hop when using jump hosts):

```powershell
$hostKey = ssh-keyscan -H -p 22 -t ed25519 dev.example.com
$hostKey | ssh-keygen -lf -   # verify fingerprint before appending
$hostKey | Out-File -FilePath "$HOME/.ssh/known_hosts" -Append -Encoding ascii
```

Windows local WSL example:

```dotenv
WSL_DISTRO=*                  # '*' uses default distro, or specify e.g. Ubuntu-22.04
REMOTE_PROJECT_ROOT=/home/developer/project
# WSL_USER=developer          # optional; omit to follow distro default user (possibly root)
```

Verify connectivity with a read-only command (run inside the project folder, or use `-C <dir>` / `--env-file <path>`, which are mutually exclusive):

```powershell
ghosthand -C D:\work\my-app info
```

For all environment variables, path allowlists, and output limits, see the [Configuration Reference](docs/reference.md#configuration-reference).

## Commands

Once the Skill is installed and `.ghosthand.env` is configured, AI agents use these commands automatically; you can also run them yourself. See `ghosthand <command> --help` for all options and the [Reference Guide](docs/reference.md#path-policy-file-operations--output-behavior) for detailed behavior.

| Command | Purpose | Common example |
| --- | --- | --- |
| `info` | Show target, workflow mode, permissions, and available tools | `ghosthand info` |
| `stat` | Show path type, size, permissions, and SHA-256 | `ghosthand stat src/app.py` |
| `ls` | List a directory | `ghosthand ls src` |
| `search` | Search text (`rg` / `git grep` / `grep`) | `ghosthand search "TODO" src -g "*.py"` |
| `read` | Read one or more files, or the end of a file | `ghosthand read src/app.py -n` |
| `patch` | Replace exact text or apply a diff after a SHA-256 check | `ghosthand patch src/app.py --sha256 <sha256> --old "a" --new "b"` |
| `write` | Atomically write a whole file | `ghosthand write docs/new.md --create-only --from-file ./new.md` |
| `pull` | Download a single file | `ghosthand pull logs/app.log ./app.log` |
| `push` | Upload a single file (overwrites by default) | `ghosthand push ./app.tar.gz /srv/app/app.tar.gz --create-only` |
| `sync` | Incrementally sync a local directory to the remote, one way | `ghosthand sync ./dist /srv/app/dist --dry-run --json` |
| `exec` | Run a non-interactive command | `ghosthand exec --timeout 120 -- pytest -q` |
| `output` | Continue reading truncated `exec` output | `ghosthand output <output_id> --omitted-only` |
| `job` | Manage background jobs (`start`/`status`/`kill`/`list`/`prune`) | `ghosthand job start -- make build` |
| `sudo` | Run one command as root after desktop approval | `ghosthand sudo -- /usr/bin/systemctl restart app` |

`sync` does not honor `.gitignore` and includes hidden files and `.ghosthand.env`. Check the list with `--dry-run --json` first, exclude sensitive files with `--exclude`, and use `--delete` with care.

To pass commands containing quotes, `$`, pipes, or non-ASCII text from Windows PowerShell, see [Command Execution & Stdin](docs/reference.md#command-execution--stdin).

## Maintenance

```powershell
ghosthand config path                     # print the user config.toml path
ghosthand config open                     # open config.toml (creating the default template if missing)
ghosthand daemon start                    # ensure the background daemon is running (also: run, in the foreground)
ghosthand daemon status                   # inspect daemon, sessions, and config errors
ghosthand daemon reload                   # reload config.toml and reset pooled sessions
ghosthand daemon stop                     # stop background daemon
ghosthand skill status                    # check Skill sync state (also: install / uninstall)
ghosthand version                         # install diagnostics (or fast `ghosthand --version`)
ghosthand update --check                  # check remote main without mutating
ghosthand update                          # in-place fast-forward update (editable checkout)
```

The daemon starts automatically on the first call and exits after 20 idle minutes. For sessions, sandboxes, and updates, see the [Reference Guide](docs/reference.md#local-daemon-installation-skills--updates).

## Privilege Escalation (`sudo`)

- Unattended recurring tasks: configure narrow `NOPASSWD` sudoers rules for dedicated wrapper scripts on the host and run `sudo -n` via `exec`.
- One-time root commands: `ghosthand sudo` (`ssh_sudo_exec` in MCP) requires an interactive Windows desktop with `tkinter` and is off by default. Every invocation opens a local approval window showing the real target, `cwd`, `argv`, and timeout for manual confirmation.

To enable CLI `sudo`, set `enable_sudo = true` or add the project folder to `sudo_projects` in the user-level `config.toml` (run `ghosthand config open` to edit it). ghosthand provides no flag, environment variable switch, or project setting that enables CLI `sudo`; the policy is read only from that file. Its location follows `APPDATA` (`XDG_CONFIG_HOME` on POSIX) as seen when the daemon starts, so it does not defend against malicious programs running as the same user. Every elevation still requires desktop approval.

MCP mode is controlled separately by setting `SSH_MCP_ENABLE_SUDO=1` in the trusted MCP client's process environment. See the [Reference Guide](docs/reference.md#privilege-escalation-sudo-details) for details.

| Dark Theme | Light Theme |
| --- | --- |
| ![Ghosthand Windows sudo approval dialog (dark theme)](docs/images/sudo-approval-dark.png) | ![Ghosthand Windows sudo approval dialog (light theme)](docs/images/sudo-approval-light.png) |

## MCP Server (Compatible Mode)

The `stdio` MCP server can run alongside the CLI. Configure it once globally in MCP clients that launch the server with the project folder as `cwd`; the server finds `.ghosthand.env` from there:

```json
{
  "mcpServers": {
    "ghosthand": {
      "command": "D:/ghosthand/.venv/Scripts/python.exe",
      "args": ["D:/ghosthand/server.py"]
    }
  }
}
```

For Codex CLI and static `env` configuration, see [Client Configuration](docs/reference.md#client-configuration).

## Documentation

- [Reference Guide](docs/reference.md) ([简体中文](docs/reference.zh-CN.md)): full environment variable table, path & security policies, daemon/update mechanics, WSL/sudo boundaries, and MCP tool & error-code contracts.
- [Agent Skill](ghosthand/templates/skill/SKILL.md) & [Skill Reference](ghosthand/templates/skill/REFERENCE.md): Agent-facing CLI quick-reference, detailed edge-case rules, truncation/paging workflow, and tiered PowerShell idioms.
- Templates: [SSH template](ghosthand/templates/ssh/.ghosthand.env.example) and [WSL template](ghosthand/templates/wsl/.ghosthand.env.example).

## Verification & Tests

```powershell
.\.venv\Scripts\python.exe -m compileall -q server.py ghosthand tests
.\.venv\Scripts\python.exe -m pytest -q
```

Optional integration tests on Windows with WSL2 (e.g. `Ubuntu-22.04`):

```powershell
# End-to-end native WSL MCP tests (no sshd required)
$env:GHOSTHAND_TEST_WSL='Ubuntu-22.04'
.\.venv\Scripts\python.exe -m pytest -q tests/test_wsl_linux.py

# Isolated Linux SSH + sudo/PAM tests (requires sudo, sshd, openssl, nc, unshare)
$env:GHOSTHAND_SUDO_TEST_WSL='Ubuntu-22.04'
.\.venv\Scripts\python.exe -m pytest -q tests/test_sudo_linux.py
```

## License

[MIT License](LICENSE)
