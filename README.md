# ghosthand

English | [简体中文](README.zh-CN.md)

Lightweight toolkit for operating remote Linux hosts over SSH or local Windows WSL distributions: a thin `ghosthand` CLI backed by a local session daemon and an Agent Skill, shipped as one static Go binary with no runtime dependencies.

- CLI + daemon + Skill: any agent shell can invoke `ghosthand`; the background daemon keeps one pooled session per project, and the bundled Skill teaches agents when and how to use it.
- Zero remote agent setup: talks to remote Linux via standard `sshd` (`exec` + SFTP), or connects natively to local Windows WSL distros via `wsl.exe` without `sshd`.
- Multiplexed and resilient: single SSH connection + persistent SFTP channel (or persistent `wsl_fs.py` stdio worker in WSL), bounded concurrency (default 4), and automatic single reconnect for read-only calls.
- Project templates included: scaffold ready-to-use SSH or WSL folders (`.ghosthand.env` + `AGENTS.md`) via `ghosthand init`.
- Security baseline: strict `known_hosts` verification, no agent/X11 forwarding, atomic writes with SHA-256 overwrite protection, optional path allowlists, and interactive Windows desktop approval for one-time `sudo`.

## Architecture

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

## Requirements & Installation

- Local host: Windows, Linux, or macOS; no runtime to install. `sudo` approval requires an interactive Windows desktop.
- Target Linux (SSH or WSL): POSIX shell, `/proc` (or `ps`), `awk`, `sleep`, and an isolated process-group launcher (util-linux `setsid --wait`, `python3`, or plain/BusyBox `setsid`); search supports `rg`, `git`, or `grep` (`.gitignore` filtering and `globs` require `rg` or `git`). Background jobs and WSL mode require Python 3.9+ on the Linux side (background jobs inspect `/proc` directly without requiring `procps`).

Install the latest release with one line. It downloads the archive for your system, verifies its SHA-256 checksum, and runs `ghosthand install --with-skill`:

```powershell
irm https://raw.githubusercontent.com/skir-hz/ghosthand/main/scripts/install.ps1 | iex   # Windows PowerShell 5.1 or 7
```

```sh
curl -fsSL https://raw.githubusercontent.com/skir-hz/ghosthand/main/scripts/install.sh | sh   # Linux / macOS
```

It needs no administrator rights and only installs for the current user: the program goes to `~/.local/bin`, together with the global Skill. On Windows that directory is added to the user `PATH`; on Linux/macOS, add the printed line to your shell profile if the directory is not on `PATH` yet. Open a new terminal afterwards, and upgrade with `ghosthand update`.

### Manual Installation

To inspect everything before you run it, download the archive for your system and `SHA256SUMS` from [GitHub Releases](https://github.com/skir-hz/ghosthand/releases). The archive contains a single executable. Prebuilt targets: Windows x64 (`.zip`); Linux and macOS x64/arm64 (`.tar.gz`). Windows PowerShell:

```powershell
$asset = 'ghosthand_0.10.0_windows_amd64.zip'
(Get-FileHash $asset -Algorithm SHA256).Hash   # compare with the line in SHA256SUMS
Expand-Archive $asset -DestinationPath .\ghosthand-release
.\ghosthand-release\ghosthand.exe install --with-skill   # copy to ~/.local/bin, add it to PATH, install the global Skill
```

Linux / macOS:

```sh
asset=ghosthand_0.10.0_linux_amd64.tar.gz
sha256sum "$asset"   # compare with the line in SHA256SUMS; on macOS use shasum -a 256
tar -xzf "$asset"
./ghosthand install --with-skill
```

Or build from source with Go 1.26+:

```powershell
$env:CGO_ENABLED='0'
go build -trimpath -o .\bin\ghosthand.exe .\cmd\ghosthand
.\bin\ghosthand.exe install --with-skill
```

Open a new terminal afterwards; the extracted or built copy is no longer needed. For what `ghosthand install` changes and how to uninstall, see the [Reference Guide](docs/reference.md#installation--ghosthand-init-behavior).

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
ghosthand version                         # build and daemon details (or fast `ghosthand --version`)
ghosthand update --check                  # check the latest GitHub release without changing anything
ghosthand update                          # install the latest GitHub release
```

The daemon starts automatically on the first call and exits after 20 idle minutes. For sessions, sandboxes, and updates, see the [Reference Guide](docs/reference.md#local-daemon-installation-skills--updates).

## Privilege Escalation (`sudo`)

- Unattended recurring tasks: configure narrow `NOPASSWD` sudoers rules for dedicated wrapper scripts on the host and run `sudo -n` via `exec`.
- One-time root commands: `ghosthand sudo` requires an interactive Windows desktop and is off by default. Every invocation opens a native Windows dialog showing the real target, `cwd`, `argv`, and timeout for manual confirmation.

To enable `sudo`, set `enable_sudo = true` or add the project folder to `sudo_projects` in the user-level `config.toml` (run `ghosthand config open` to edit it). ghosthand provides no flag, environment variable switch, or project setting that enables it; the policy is read only from that file. Its location follows `APPDATA` (`XDG_CONFIG_HOME` on POSIX) as seen when the daemon starts, so it does not defend against malicious programs running as the same user. Every elevation still requires desktop approval.

See the [Reference Guide](docs/reference.md#privilege-escalation-sudo-details) for details.

## Documentation

- [Reference Guide](docs/reference.md) ([简体中文](docs/reference.zh-CN.md)): full environment variable table, path & security policies, daemon/update mechanics, WSL/sudo boundaries, and error codes.
- [Agent Skill](internal/embedassets/templates/skill/SKILL.md) & [Skill Reference](internal/embedassets/templates/skill/REFERENCE.md): Agent-facing CLI quick-reference, detailed edge-case rules, truncation/paging workflow, and tiered PowerShell idioms.
- Templates: [SSH template](internal/embedassets/templates/ssh/.ghosthand.env.example) and [WSL template](internal/embedassets/templates/wsl/.ghosthand.env.example).

## Verification & Tests

```powershell
go vet ./...
$env:CGO_ENABLED='0'; go test ./...
$env:CGO_ENABLED='1'; go test -race ./...   # requires a C compiler
python -m unittest discover -s tests/remote_scripts   # embedded Python helpers
uvx ruff format --check . ; uvx ruff check .   # formatting and lint, configured in pyproject.toml
uvx --from "pyright[nodejs]" pyright   # type check
```

Tests against a real WSL2 distribution run only when it is named. They include WSL files, commands, and `sudo`:

```powershell
$env:GHOSTHAND_TEST_WSL='Ubuntu-22.04'
go test ./...
```

Preview the `sudo` approval window on Windows with made-up data. It connects to no host and runs no command (options: `-Theme light|dark`, `-Long`, `-NoPassword`):

```powershell
pwsh -NoProfile -ExecutionPolicy Bypass -File scripts/preview-sudo-prompt.ps1 -Theme dark
```

Maintainers build the release archives and `SHA256SUMS` with `go run ./scripts/release -version <version> -out-dir dist`; pushing a `v*` tag runs the same command in GitHub Actions.

## License

[MIT License](LICENSE)
