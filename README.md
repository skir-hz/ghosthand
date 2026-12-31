# ghosthand

English | [简体中文](README.zh-CN.md)

A lightweight tool that lets AI agents develop on and operate remote Linux hosts (SSH) or local Windows WSL distributions: a `ghosthand` CLI, a local session daemon, and an Agent Skill, shipped as one static Go binary with no runtime dependencies.

- Works with any agent: whatever can run a shell can call `ghosthand`, and the bundled Skill teaches agents when and how to use it.
- Nothing to install remotely: remote hosts are reached through standard `sshd`; local WSL distros are reached through `wsl.exe` without `sshd`.
- Pooled connections: the background daemon keeps one session per project with 4 concurrent slots by default, and reconnects once for read-only calls.
- Security baseline: strict `known_hosts` verification, no agent/X11 forwarding, atomic writes with SHA-256 overwrite protection, optional path allowlists, and Windows desktop approval for every `sudo` call.

```text
Agent shell / terminal
   │  ghosthand <command> (thin CLI)
   ▼
ghosthand __daemon (127.0.0.1 + token)
   │  one pooled session per project
   ├─[SSH mode]  SSH connection + persistent SFTP + 4 slots ──► Remote Linux sshd
   ├─[WSL mode]  wsl.exe + persistent wsl_fs.py + 4 slots ────► Local WSL distro
   └─[sudo]      ghosthand __sudo-prompt ─────────────────────► Windows approval dialog
```

The CLI, the daemon, and the approval dialog are the same executable. Helper scripts for the Linux side and all templates are embedded in it.

## Installation

The local host can run Windows, Linux, or macOS. The target Linux only needs common POSIX tools, plus Python 3.8+ for background jobs and WSL mode; see [Requirements](docs/reference.md#requirements).

```powershell
irm https://raw.githubusercontent.com/skir-hz/ghosthand/main/scripts/install.ps1 | iex   # Windows PowerShell 5.1 or 7
```

```sh
curl -fsSL https://raw.githubusercontent.com/skir-hz/ghosthand/main/scripts/install.sh | sh   # Linux / macOS
```

The script downloads the latest release, verifies its SHA-256 checksum, and installs the program to `~/.local/bin` together with the global Skill. It needs no administrator rights. On Windows that directory is added to the user `PATH`; on Linux/macOS, add the printed line to your shell profile if the directory is not on `PATH` yet. Open a new terminal afterwards.

You can also [install manually or build from source](docs/reference.md#manual-installation--building-from-source).

## Quick Start

### 1. Initialize a Project Folder

This generates `.ghosthand.env`, `AGENTS.md`, and a minimal `.gitignore` (if absent) without overwriting existing files by default:

```powershell
# SSH host
ghosthand init ssh D:\work\my-app --host dev.example.com --user developer --root /srv/my-app

# Local Windows WSL
ghosthand init wsl D:\work\my-wsl-app --distro Ubuntu-22.04 --user developer --root /home/developer/my-wsl-app
```

By default, source and runtime both live on the remote. If the local folder is the source repo and the remote is only a deployment/ops target, add `--workspace-mode ops-target`. For SSH aliases, jump hosts, and other options, see the [init examples](docs/reference.md#installation--ghosthand-init-behavior).

Never commit `.ghosthand.env`, or any custom env file used with `--env-file`, to Git.

### 2. Verify the Host Fingerprint

Before the first connection to an SSH host, verify its key fingerprint and only then add it to `known_hosts` (required for every hop when using jump hosts):

```powershell
$hostKey = ssh-keyscan -H -p 22 -t ed25519 dev.example.com
$hostKey | ssh-keygen -lf -   # verify fingerprint before appending
$hostKey | Out-File -FilePath "$HOME/.ssh/known_hosts" -Append -Encoding ascii
```

### 3. Check the Connection

```powershell
ghosthand -C D:\work\my-app info
```

Inside the project folder you can omit `-C`. For keys, path allowlists, output limits, and all other settings, see the [Configuration Reference](docs/reference.md#configuration-reference).

## Commands

Once the Skill is installed and the project is configured, AI agents use these commands automatically; you can also run them yourself. See `ghosthand <command> --help` for all options and the [Reference Guide](docs/reference.md#path-policy-file-operations--output-behavior) for detailed behavior.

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

## Maintenance & Privilege Escalation

- Upgrades: `ghosthand update` installs the latest release and `ghosthand update --check` only checks for one; see [Version & Self-Update](docs/reference.md#version--self-update).
- Daemon: it starts automatically on the first call and exits after 20 idle minutes. `ghosthand daemon status` shows sessions and config errors; see [Local Daemon & `config.toml`](docs/reference.md#local-daemon--configtoml).
- `sudo`: off by default and enabled only in the user-level `config.toml` (edit it with `ghosthand config open`). Every call opens a Windows desktop dialog showing the real target and the full command for manual confirmation; see [Privilege Escalation Details](docs/reference.md#privilege-escalation-sudo-details).

## Documentation

- [Reference Guide](docs/reference.md): installation, environment variables, path and security policies, daemon and update mechanics, WSL/sudo boundaries, and error codes.
- [Development Guide](docs/development.md): building, testing, previewing the approval dialog, and releasing.
- [Agent Skill](internal/embedassets/templates/skill/SKILL.md) & [Skill Reference](internal/embedassets/templates/skill/REFERENCE.md): agent-facing command quick reference, edge-case rules, and PowerShell idioms.

## License

[MIT License](LICENSE)
