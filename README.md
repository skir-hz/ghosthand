# ghosthand

English | [简体中文](README.zh-CN.md)

Lightweight toolkit for operating remote Linux hosts over AsyncSSH or local Windows WSL distributions: a thin `ghosthand` CLI backed by a local session daemon and an Agent Skill, plus a compatible `stdio` MCP server.

- CLI + daemon + Skill (primary): any agent shell can invoke `ghosthand`; the background daemon keeps one pooled session per project, and the bundled Skill teaches agents when and how to use it without per-host MCP wiring.
- Zero remote agent setup: talks to remote Linux via standard `sshd` (`exec` + SFTP), or connects natively to local Windows WSL distros via `wsl.exe` without `sshd`.
- Multiplexed and resilient: single AsyncSSH connection + persistent SFTP channel (or persistent `wsl_fs.py` stdio worker in WSL), bounded concurrency (default 4), and automatic single reconnect for read-only calls.
- Project templates included: scaffold ready-to-use SSH or WSL folders (`.ghosthand.env` + `AGENTS.md`) via `ghosthand init`.
- Security baseline: strict `known_hosts` verification, disabled agent/X11 forwarding, symlink-safe atomic writes (mandatory SHA-256 check on `patch`; optional SHA-256 or `create_only` guard on `write`/`push`), optional path allowlists, and interactive Windows desktop approval for one-time `sudo`.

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

`ghosthand install` installs the standalone launcher into `%USERPROFILE%\.local\bin` (Linux/macOS: `~/.local/bin/ghosthand`), adds it to user `PATH` if missing, and writes a default `config.toml` (`enable_sudo = false`) if absent; open a new terminal afterwards. `ghosthand uninstall` stops the daemon and removes the launcher without touching `PATH`, `config.toml`, or Skills.

## Quick Start

### 1. Install the Agent Skill

If you skipped `--with-skill` during installation, or want a project/custom scope:

```powershell
ghosthand skill install                        # global: ~/.agents/skills/ghosthand/{SKILL.md,REFERENCE.md}
ghosthand skill install --project .            # project: ./.agents/skills/ghosthand/{SKILL.md,REFERENCE.md}
ghosthand skill install --dir .claude/skills   # custom: <dir>/ghosthand/{SKILL.md,REFERENCE.md}
ghosthand skill status                         # check installation & sync state
```

### 2. Initialize a Project Folder

Built-in templates (`ghosthand/templates/ssh/` and `ghosthand/templates/wsl/`) generate `.ghosthand.env`, `AGENTS.md`, and a minimal `.gitignore` (if absent) without overwriting existing target files unless `--force` is passed. Pass `--workspace-mode ops-target` when the local folder itself is the source repository and the remote host/WSL is used only for deployment and operations (sets `GHOSTHAND_MODE=ops-target` and generates an ops-target `AGENTS.md` instead of the default `remote-workspace` guidance). Use `--no-agents` to skip `AGENTS.md`, or `--env-only` to generate only `.ghosthand.env` without `AGENTS.md` or a new `.gitignore` (an existing `.gitignore` is still checked read-only unless `--no-gitignore` is also set):

```powershell
# SSH direct connection (default remote-workspace mode)
ghosthand init ssh D:\work\my-app --host dev.example.com --user developer --root /srv/my-app

# SSH alias / ProxyJump mode (from ~/.ssh/config)
ghosthand init ssh D:\work\my-app --alias app --root /srv/my-app

# Local source repo + remote deployment/ops target (writes GHOSTHAND_MODE=ops-target)
ghosthand init ssh D:\work\local-repo --host prod.example.com --user deploy --root /srv/app --workspace-mode ops-target

# Local Windows WSL mode (defaults to WSL_DISTRO=*)
ghosthand init wsl D:\work\my-wsl-app --distro Ubuntu-22.04 --user developer --root /home/developer/my-wsl-app

# Existing repo: write only .ghosthand.env (leave AGENTS.md untouched and do not create .gitignore)
ghosthand init ssh D:\work\existing-repo --host dev.example.com --root /srv/app --workspace-mode ops-target --env-only
```

### 3. Configure `.ghosthand.env`

`ghosthand` searches upward from the current directory for `.ghosthand.env`. Never commit `.ghosthand.env`—or any custom-named env file used with `--env-file`—to Git (add custom env files to `.gitignore` or store them outside the repository, and remember that `ghosthand sync` does not honor `.gitignore`).

SSH direct example:

```dotenv
SSH_HOST=dev.example.com
SSH_USER=developer
REMOTE_PROJECT_ROOT=/srv/project
SSH_KNOWN_HOSTS=C:/Users/Developer/.ssh/known_hosts
# GHOSTHAND_MODE=remote-workspace   # or ops-target when developing locally and deploying remotely
```

SSH alias / ProxyJump: replace `SSH_HOST` with `SSH_HOST_ALIAS=app` to read host settings from `~/.ssh/config`. Verify and add host keys for every hop and target into `SSH_KNOWN_HOSTS`:

```powershell
$hostKey = ssh-keyscan -H -p 22 -t ed25519 dev.example.com
$hostKey | ssh-keygen -lf -   # verify fingerprint before appending
$hostKey | Out-File -FilePath "$HOME/.ssh/known_hosts" -Append -Encoding ascii
```

Windows local WSL example:

```dotenv
WSL_DISTRO=*                  # '*' uses default distro, or specify e.g. Ubuntu-22.04
REMOTE_PROJECT_ROOT=/home/developer/project
# WSL_USER=developer          # optional; omit to follow distro default user (if root, regular commands run as root)
```

Verify connectivity with a read-only command (run inside the project folder, pass an existing directory via `-C <dir>`, or point directly at a dotenv file via `--env-file <path>`; `-C` and `--env-file` are mutually exclusive, and the CLI daemon ignores caller process environment variables):

```powershell
ghosthand -C D:\work\my-app ls .
ghosthand --env-file D:\work\targets\prod.env info
```

For path confinement (`SSH_RESTRICT_TO_ROOT`, `SSH_READONLY_ROOTS`, `SSH_WRITABLE_ROOTS`), output limits, and all environment variables, see [docs/reference.md](docs/reference.md).

## Daily Use & Maintenance

Once the Skill is installed and a project folder contains `.ghosthand.env`, AI agents operate the remote workspace or deployment target automatically using `ghosthand` (`info`, `stat`, `ls`, `search`, `read`, `patch`, `write`, `pull`, `push`, `sync`, `exec`, `output`, `job`, `sudo`). The managed Skill bundle pairs a concise quick-reference ([SKILL.md](ghosthand/templates/skill/SKILL.md)) with an on-demand detailed reference ([REFERENCE.md](ghosthand/templates/skill/REFERENCE.md)); you can also run `ghosthand <command> --help`.

- `ghosthand info` / `ssh_info`: single read-only round-trip overview of the remote target, transport (`ssh`/`wsl`), workflow `mode` (`remote-workspace` or `ops-target`, plus `mode_explicit` and a gentle `ops-target` hint when unset in a local source repo), resolved `root`, writability, path policy, `sudo_enabled`, `output_limit` (default `SSH_MAX_OUTPUT_CHARS=12000`), host/user/OS/kernel/shell, and installed tools (`rg`, `git`, `grep`, `python3`, `sudo`), plus `wsl_distro` in WSL mode.
- `ghosthand stat <path> [--no-sha256]` (`ssh_stat`) & transfers (`pull`, `push`, `sync`): `stat` probes remote path existence, type, size, permissions, resolved owner/group names (`uid=995(user) gid=994(group)`), mtime, and optional `sha256` without reading file content into the output budget. New remote files created by `write`, `push`, or `sync` default to `0644` permissions (`sync` preserves local executable bits as `0755`, and overwriting existing files preserves original permissions and ownership; `push`/`sync` also accept `--mode 0644`). `push` and `pull` use SFTP sliding-window pipelining to accelerate large transfers on high-RTT links, and `push` supports `--sha256`, `--create-only`, or `--force`. `ghosthand sync <local_dir> <remote_dir> [--delete] [--dry-run] [--exclude GLOB]... [--chown USER:GROUP] [--mode 0644] [--concurrency 4]` incrementally synchronizes directories in three guaranteed phases (`created -> updated -> deleted`, reporting pruned/planned empty directories in `deleted_dirs`), using a single-channel remote streaming bundle over SSH when available with bounded concurrent SFTP fallback. Transfer heartbeats and summaries use consistent adaptive IEC binary units (`B`/`KiB`/`MiB`/`GiB`) to `stderr` by default (`--no-progress` and `--json` stay silent).
- `ghosthand read <path...>` (`ssh_read_file` / `ssh_read_files`): supports single-file and multi-path batch reads (`ghosthand read a.py [b.py ...] [--max-chars N]` / `ssh_read_file` / `ssh_read_files`) returning file slices and each file's full `sha256` under a default character budget (`SSH_MAX_OUTPUT_CHARS`, default `12000`, explicitly overridable per call up to `max(SSH_MAX_OUTPUT_CHARS, 200000)` with explicit clamp feedback; batch reads isolate per-file errors without aborting the batch), as well as `--tail-lines N` / `--tail-bytes N` offset-based tail reads (up to 4 MiB scan/bytes, also accepting `--max-chars`) bypassing the 32 MiB full-read limit and prioritizing the newest trailing content when capped.
- `ghosthand search` / `ssh_search`: supports multiple positional paths (`ghosthand search "pattern" src app.py`; `paths` list on MCP/Daemon, mutually exclusive with non-default `sub_path`), `-e`/`--pattern` (or `--`) for leading-dash patterns, automatic capability probing for legacy `rg` / `git grep` without extra SSH round-trips, and a third-tier `grep` fallback (compatible with GNU and BusyBox `grep`/`awk`; does not honor `.gitignore` and rejects `globs` with `SEARCH_BACKEND_MISSING`).
- `ghosthand exec` / `ssh_exec` stdin, LF fidelity & tiered PowerShell passing: pass independent UTF-8 stdin data via `--input`, `--input-stdin`, `--input-stdin-b64`, or `--input-file` (`stdin` on `ssh_exec`), keeping `--stdin` / `--stdin-b64` strictly for the shell command. On Windows, the CLI preserves raw remote LF on `stdout`/`stderr` (no `\r\n` translation or `\r\r\n` doubling). Pure ASCII commands (including `$`, `{{...}}`, mixed quotes, `awk`/`jq`, or pipes `|`) and PowerShell 7 (`pwsh`, UTF-8 without BOM by default) can pipe here-strings directly to `--stdin` without Base64 (the CLI strips UTF-8 BOM and normalizes command CRLF to LF); reserve `--stdin-b64` / `--command-b64` or `--from-file` / `--input-file` for Windows PowerShell 5.1 (`powershell.exe`) non-ASCII text or exact-byte payloads (`write`, `exec --input-*`). Truncated `exec` output prepends `[truncated ... output_id=...]` before `stdout`, and `output` / `job status` prepend `# ...` pagination headers before content so outer terminal tail truncation never loses `output_id`, `next_offset`, or `state`.
- `ghosthand output <output_id>` & `ghosthand job`: in Daemon mode, truncated `exec` output (up to 200k ANSI-stripped, credential-redacted chars per stream) is persisted per project (or per `--env-file`) under `state_dir()/outputs/<project_hash>/` (atomic `0600` writes, 8-entry FIFO cap, 1-hour TTL), surviving daemon restarts, `daemon reload`, and Windows Job Object termination without reopening SSH; when no background Daemon is running, `ghosthand output` reads the persisted local cache directly in-process without starting one. Per-call `exec --max-output-chars`, `output --length`, and `job status --length` can narrow or widen up to `max(SSH_MAX_OUTPUT_CHARS, 200000)` with explicit clamp feedback when exceeded. `ghosthand job start` (`ssh_job_start`) runs commands via the remote login shell (`$SHELL`, falling back to `/bin/sh`) matching `exec`, and `job status --tail-lines` aligns truncation to line boundaries.
- `ghosthand patch`: supports `--old-b64` / `--new-b64` for single-edit exact UTF-8 Base64 values (composable with `--old`, `--new`, `--delete`), and `--unified` with `--stdin` / `--stdin-b64` / `--edits-file` for single-file multi-hunk unified diffs (`--unified` normalizes input CRLF to LF and targets LF remote files; for remote `eol=crlf` files use JSON edits or `--old-b64`/`--new-b64`):

```powershell
# Pure ASCII or PowerShell 7 (pwsh): pipe directly via --stdin (use --stdin-b64 for PS 5.1 non-ASCII)
@'
@@
 context
-old line
+new line
'@ | ghosthand patch src/app.py --sha256 $sha --unified --stdin
```

Common user maintenance commands:

```powershell
ghosthand config path                     # print resolved path to user config.toml
ghosthand config open                     # create (if missing) and open config.toml in an editor
ghosthand daemon start                    # ensure background daemon is running (idempotent)
ghosthand daemon status                   # inspect daemon, sessions, and config errors
ghosthand daemon reload                   # reload config.toml and reset pooled sessions
ghosthand daemon stop                     # stop background daemon
ghosthand daemon run                      # run daemon in the foreground
ghosthand skill status                    # check Skill sync state (also: install / uninstall)
ghosthand version                         # install diagnostics (or fast `ghosthand --version`)
ghosthand update --check                  # check remote main without mutating
ghosthand update                          # in-place fast-forward update (editable checkout)
```

On Windows, background daemon launch tries `CREATE_BREAKAWAY_FROM_JOB` first so the daemon persists across Agent tool calls (falling back cleanly if the host Job Object disallows breakaway). In strict sandboxes that block Job breakaway, pre-start `ghosthand daemon start` or `ghosthand daemon run` in an external terminal to keep SSH sessions warm.

User-level policy lives in `%APPDATA%\ghosthand\config.toml` (POSIX: `$XDG_CONFIG_HOME/ghosthand/config.toml` or `~/.config/ghosthand/config.toml`; run `ghosthand config open` to edit it directly):

```toml
enable_sudo = false                      # disabled globally; set true to allow `ghosthand sudo` for every project
# sudo_projects = ["D:/work/my-app"]     # or enable only for specific project roots
idle_timeout_seconds = 1200
```

CLI `sudo` is enabled only when `enable_sudo = true` or the project root matches `sudo_projects` in `config.toml`—never by CLI flags, environment variables, or project `.ghosthand.env` files.

## Privilege Escalation (`sudo`)

- Unattended recurring tasks: configure narrow `NOPASSWD` sudoers rules for dedicated wrapper scripts on the host and run `sudo -n` via `exec`.
- One-time root commands (`ghosthand sudo` / `ssh_sudo_exec`): enable in `config.toml` (CLI) or trusted MCP client env `SSH_MCP_ENABLE_SUDO=1` (MCP) on an interactive Windows desktop with `tkinter`. Every invocation opens a local approval window showing the real target, `cwd`, absolute-path `argv`, and timeout for manual confirmation. In CLI text mode, `stderr` prints `[ghosthand] waiting for Windows sudo approval (timeout 120s)...` when the dialog opens and `[ghosthand] sudo approved; running remote command...` once approved; `--json` mode keeps `stderr` pure JSON.

| Dark Theme | Light Theme |
| --- | --- |
| ![Ghosthand Windows sudo approval dialog (dark theme)](docs/images/sudo-approval-dark.png) | ![Ghosthand Windows sudo approval dialog (light theme)](docs/images/sudo-approval-light.png) |

## MCP Server (Compatible Mode)

The `stdio` MCP server remains fully supported alongside the CLI. Configure it once globally in MCP clients that launch the server with the project folder as `cwd`; configuration is loaded lazily from that directory's `.ghosthand.env` (falling back to `.env`) on the first `ssh_*` call so local projects stay unaffected. For a single fixed target, you can also pass static `env` directly in the client config block.

Standard `mcpServers` JSON:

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

Codex CLI (`~/.codex/config.toml`):

```toml
[mcp_servers.ghosthand]
command = "D:/ghosthand/.venv/Scripts/python.exe"
args = ["D:/ghosthand/server.py"]
```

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
