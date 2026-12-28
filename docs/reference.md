# ghosthand Reference

English | [简体中文](reference.zh-CN.md) · [Back to README](../README.md)

Detailed configuration, security boundaries, local daemon and update mechanics, WSL/sudo behavior, and MCP Server tool contracts. For everyday Agent CLI usage and tiered PowerShell idioms, see the built-in [Agent Skill](../ghosthand/templates/skill/SKILL.md) and its peer [Skill Reference](../ghosthand/templates/skill/REFERENCE.md), or run `ghosthand <command> --help`.

## Configuration Reference

### Discovery & Precedence

Both the CLI and MCP server locate a project by searching upward from the current directory (or CLI `-C <dir>`) for `.ghosthand.env` (falling back to the starting directory).

- MCP server precedence: non-empty process env > `.ghosthand.env` > `.env` (an empty assignment in `.ghosthand.env` clears the key from `.env`; values are read literally with no variable interpolation).
- CLI daemon: ignores caller process environment variables and reads only dotenv files:
  - `-C <dir>` / `--project-dir <dir>` (default `.`): must point to an existing local directory (non-existent paths and regular files fail with `INVALID_ARGUMENT` instead of walking up parent directories); searches upward for `.ghosthand.env` and falls back to `.env` in that directory.
  - `--env-file <path>` (mutually exclusive with `-C`/`--project-dir`, available on all project commands): resolved relative to the caller's current working directory; reads **only** that single UTF-8 file (never merges `.ghosthand.env` or `.env`), pools its daemon session and output cache independently (even for multiple files in the same directory), hot-reloads on edit, and resolves symlinks to the target file's real parent directory for `sudo_projects` matching.

Always keep `.ghosthand.env`, `.env`, and any custom target env files out of Git; add custom env files to `.gitignore` or store them outside the repository.

### Environment Variables

| Variable | Required | Default | Description |
| --- | --- | --- | --- |
| `SSH_HOST` | One of 3 | - | SSH host or IP (mutually exclusive with `SSH_HOST_ALIAS`, `WSL_DISTRO`) |
| `SSH_HOST_ALIAS` | One of 3 | - | Host alias from `~/.ssh/config` (mutually exclusive with `SSH_HOST`, `WSL_DISTRO`) |
| `WSL_DISTRO` | One of 3 | - | Local Windows WSL distro name or `*` for default (mutually exclusive with `SSH_HOST`, `SSH_HOST_ALIAS`, `SSH_USER`) |
| `WSL_USER` | No | Distro default | Linux user for WSL mode (valid only with `WSL_DISTRO`) |
| `SSH_USER` | Direct SSH | Alias `User` / local user | SSH username (disallowed in WSL mode; use `WSL_USER`) |
| `REMOTE_PROJECT_ROOT` | Yes | - | Absolute Linux POSIX root path (e.g. `/srv/project`; never `D:\...` or `\\wsl.localhost\...`) |
| `GHOSTHAND_MODE` | No | `remote-workspace` | Project workflow mode (case-insensitive): `remote-workspace` (source & runtime live on remote/WSL; local folder is control-only) or `ops-target` (local folder is the source repo; remote/WSL is a deployment & ops target). Surfaced in `ghosthand info` / `ssh_info` (`mode`) |
| `SSH_PORT` | No | `22` / Alias `Port` | SSH port 1–65535; in `SSH_HOST_ALIAS` mode, unset `SSH_PORT` inherits `~/.ssh/config` `Port` before falling back to `22` (ignored in WSL mode) |
| `SSH_KNOWN_HOSTS` | No | `~/.ssh/known_hosts` | Strict OpenSSH `known_hosts` file (ignored in WSL mode) |
| `SSH_KEY_PATH` | No | - | Private key path; omitted uses AsyncSSH default keys & agent (ignored in WSL mode) |
| `SSH_KEY_PASSPHRASE` | No | - | Private key passphrase (ignored and not loaded in WSL mode) |
| `SSH_PASSWORD` | No | - | SSH login password only; never sent to `sudo` (ignored and not loaded in WSL mode) |
| `SSH_KEEPALIVE_INTERVAL` | No | `30` | SSH keepalive seconds (ignored in WSL mode) |
| `SSH_MAX_CONCURRENT_EXEC` | No | `4` | Max concurrent foreground commands |
| `SSH_COMMAND_BLACKLIST` | No | `[]` | JSON array of Python regexes blocking matching `ssh_exec`/`ssh_job_start` commands (`COMMAND_BLOCKED`; guardrail, not a sandbox) |
| `SSH_RESTRICT_TO_ROOT` | No | `0` (`false`) | Boolean (`1/true/yes/on`); when enabled, file tools and `--cwd` restrict project access to relative paths under `REMOTE_PROJECT_ROOT` and allow explicit absolute paths only when matching configured allowlists (`SSH_READONLY_ROOTS` / `SSH_WRITABLE_ROOTS`). This validates tool paths and starting `cwd` only, not arbitrary file access performed inside executed commands |
| `SSH_READONLY_ROOTS` | No | `[]` | Optional JSON array of absolute POSIX paths without `..` (e.g. `'["/var/log", "/etc/nginx"]'`). Allowlisted read-only roots (`stat`, `ls`, `read`, `search`, `pull`). Setting a non-empty array automatically enables allowlist restriction (cannot combine with `SSH_RESTRICT_TO_ROOT=0`) |
| `SSH_WRITABLE_ROOTS` | No | `[]` | Optional JSON array of absolute POSIX paths without `..` (e.g. `'["/etc/caddy", "/etc/systemd/system"]'`). Allowlisted read+write+cwd roots (`stat`, `ls`, `read`, `search`, `pull`, `write`, `patch`, `push`, `sync`, `--cwd`). Automatically includes read access (no need to duplicate in `SSH_READONLY_ROOTS`) and enables allowlist restriction (cannot combine with `SSH_RESTRICT_TO_ROOT=0`) |
| `SSH_MAX_OUTPUT_CHARS` | No | `12000` | Default per-call output and pagination budget (`ssh_exec`/`exec` default per-stream preview cap, `output`/`job status` default page cap `min(8000, SSH_MAX_OUTPUT_CHARS)`, single-file `read` and batch `read` default budget). Explicit per-call flags (`exec --max-output-chars`, `read --max-chars`, `output --length`, `job status --length`) can narrow or widen up to `max(SSH_MAX_OUTPUT_CHARS, 200000)` (clamped with explicit feedback if exceeded). Lower this (e.g. `6000`–`8000`) when an agent host truncates tool outputs below 12KB |
| `SSH_TARGET_NAME` | No | Auto | Display label in tool responses (never overrides the `ssh_sudo_exec` approval window) |
| `SSH_MCP_COMPAT_FULL_CONTENT` | No | `true` | Echo full JSON in text `content` alongside `structuredContent` for clients that ignore `structuredContent`; set `0`/`false` for a compact single-line summary |
| `SSH_MCP_LOG_LEVEL` | No | `INFO` | MCP server process env only (`server.py` startup; dotenv is ignored): log level to `stderr` (`DEBUG` logs full commands and search patterns) |
| `SSH_MCP_ENABLE_SUDO` | No | Off | MCP mode only: set `1` in trusted MCP client process env (dotenv cannot enable it; the CLI uses `config.toml`) |

### SSH Alias & ProxyJump Support

AsyncSSH 2.25.0 disables RSA/SHA-1 signatures (`ssh-rsa`) by default for host keys and user authentication. If a jump host or target only supports SHA-1, upgrade its SSH server to support RSA/SHA-2 or Ed25519. Existing RSA keys work with RSA/SHA-2.

Setting `SSH_HOST_ALIAS=<alias>` instead of `SSH_HOST` reads the trusted local `~/.ssh/config`:

- Supported directives: `Host`, `HostName`, `Port`, `User`, `IdentityFile`, `Include`, and comma-separated `ProxyJump` on the target host.
- Rejected directives: `Match`, `ProxyCommand`, and nested jump chains.
- Host key verification: add verified host keys for every hop and target to `SSH_KNOWN_HOSTS` (non-22 ports use `[host]:port`).

## Path Policy, File Operations & Output Behavior

### Path Policy

- Relative paths: relative POSIX paths resolve within `REMOTE_PROJECT_ROOT`, blocking `..` and symlink escapes.
- Absolute paths: by default, explicit absolute POSIX paths without `..`, `\`, or `\0` are also allowed across `stat`, `ls`, `read`, `search`, `pull`, `write`, `patch`, `push`, `sync`, and `--cwd`, bounded by the remote Linux user's OS permissions.
- Allowlist restriction: when `SSH_RESTRICT_TO_ROOT=1` or non-empty `SSH_READONLY_ROOTS` / `SSH_WRITABLE_ROOTS` are configured, use relative paths for files inside `REMOTE_PROJECT_ROOT`; explicit absolute paths must match the canonicalized allowlist roots for that operation (even if the absolute path points inside `REMOTE_PROJECT_ROOT`).
- Scope of the restriction: only file tool paths and the starting `--cwd` are restricted. File access inside executed shell commands is not sandboxed and remains bounded by the remote Linux user's permissions.
- Returned paths: `ls` and `search` return project-relative paths inside `REMOTE_PROJECT_ROOT`, or absolute POSIX paths when targeting explicit absolute paths / allowlisted roots.
- Error paths: pre-flight errors format `details["path"]` under normalized `REMOTE_PROJECT_ROOT` (or the normalized absolute path) before connecting, updating to the resolved remote `realpath` once connected.

### Reading & Search

- Metadata probing: `ghosthand stat <path> [--no-sha256] [--json]` (MCP `ssh_stat(rel_path, include_sha256=True)`) probes existence, file type, byte size, permissions, numeric and resolved owner/group names (`uid`/`gid`, `user`/`group`, formatted as `uid=995(user) gid=994(group)` in CLI text; cached per SSH connection and combined with the SHA-256 probe, resolved in-process on WSL), mtime, and optional regular-file `sha256` without loading file contents into the output budget.
- Single-file `read`: defaults to a 200-line window (`--end-line` optional) and reports `eol=crlf`/`mixed` when non-LF. Requires strict UTF-8 text without NUL up to 32 MiB (otherwise `FILE_TOO_LARGE`, `BINARY_FILE`, `NON_UTF8_FILE`, or `IS_A_DIRECTORY`).
- Read budget: single-file, batch, and tail modes all accept `--max-chars N` (`>= 100`, default `SSH_MAX_OUTPUT_CHARS`), which can narrow or widen the budget per call up to `max(SSH_MAX_OUTPUT_CHARS, 200000)`; clamping is reported via `max_chars_clamped_from` and the text header.
- Batch `read`: `ghosthand read <path...> [--start-line N] [--end-line M] [-n] [--max-chars N]` (MCP `ssh_read_files(files, max_chars=None)`, 1–20 file objects with `path` and optional `start_line`/`end_line`) reads files in request order under a shared character budget, returning each file's content slice and full-file `sha256`.
- Batch error isolation: invalid batch arguments fail the whole request (`INVALID_ARGUMENT` / `PATH_OUTSIDE_ROOT`), whereas runtime per-file errors are isolated in `files[].ok=false` / `error_code` / `message` and top-level `failed` (MCP keeps `isError=False`; CLI prints all entries to `stdout` and exits `1` when `failed > 0`).
- Batch truncation: hitting the shared budget truncates at line boundaries (falling back to character slicing only when the first line exceeds the budget); affected entries set `budget_exhausted=True` while preserving `sha256` metadata.
- Tail mode: `--tail-lines` (1–100,000, backward scan up to 4 MiB) or `--tail-bytes` (1–4 MiB) is single-file only; the two are mutually exclusive and cannot combine with `--start-line`/`--end-line`/`-n`. Offset reads bypass the 32 MiB full-read limit, UTF-8 is decoded tolerantly (skipping split continuation bytes at the seek boundary while still rejecting `BINARY_FILE`), and the newest trailing content is kept when capped.
- Tail result fields: `mode="tail"`, `file_size`, `byte_offset`, `bytes_read`, `lines_returned`, `max_chars`, and `sha256=None` (`sha256=none` in text output, unusable for `patch`).
- `search` arguments: the CLI accepts multiple positional paths (e.g. `ghosthand search "pattern" src app.py`), while MCP/Daemon uses a `paths` list (mutually exclusive with non-default `sub_path`); pass leading-dash patterns via `-e`/`--pattern` or after `--`.
- `search` backends: prefers `rg`, then `git grep`, probing which flags legacy versions support within the same remote command (no extra SSH round-trips); both honor ignore rules. When neither exists, falls back to third-tier `grep` (compatible with GNU and BusyBox `grep`/`awk`; does not honor `.gitignore` and rejects `-g`/`--glob` (`globs` in MCP) with `SEARCH_BACKEND_MISSING`).

### Writes & Patches

- Atomic writes: `write`, `patch`, `push`, and `sync` require regular files, reject target symlinks, and commit via atomic `0o600` sibling temp-file rename.
- Permissions & ownership: newly created remote files default to `0644`; overwriting an existing regular file best-effort preserves its original `uid`/`gid` and permissions. `push` and `sync` accept an explicit octal `--mode`, e.g. `--mode 0644`; see [Transfers & Sync](#transfers--sync) for how `sync` handles executable bits.
- Overwrite protection: `patch` always requires the current file `sha256` (`--sha256` / `expected_sha256`); `write` overwrites by default and checks concurrency or prevents overwrites when `--sha256` (`expected_sha256`) or `--create-only` (`create_only`) is supplied; `push` overwrites remote regular files by default and supports `--sha256`, `--create-only`, or `--force`, which only states the default explicitly (all three mutually exclusive).
- `patch` matching: rejects binary/oversized files and reports exact match counts (and EOL mismatches) on `PATCH_MATCH_FAILED`.
- `patch` single edits: combine `--old`/`--old-b64` freely with `--new`/`--new-b64`/`--delete`; the `*-b64` forms carry exact UTF-8 bytes.
- `patch --unified`: with `--stdin`, `--stdin-b64`, or `--edits-file`, applies a single-file multi-hunk unified diff. Input CRLF is normalized to LF and only LF remote files are supported; for remote `eol=crlf` files, use JSON edits or `--old-b64`/`--new-b64`.

```powershell
# Pure ASCII or PowerShell 7 (pwsh): pipe directly via --stdin (use --stdin-b64 for PS 5.1 non-ASCII)
@'
@@
 context
-old line
+new line
'@ | ghosthand patch src/app.py --sha256 $sha --unified --stdin
```

- Leading-dash values: `--old`, `--new`, `--content`, `-e`/`--pattern`, `-g`/`--glob`, and `--input` accept ordinary `-foo` values directly; if the value is `--` or equals a known option of that subcommand (e.g. `search -e -i`), use the `=` form (`-e=-i`).

### Transfers & Sync

- Availability: `pull`, `push`, and `sync` are CLI/daemon-only (MCP remains strictly remote-only) and stream arbitrary binary or large files across both SSH and WSL (`wsl_fs.py`) backends with SHA-256 verification.
- Large files: SSH `pull`/`push` automatically use 6-way SFTP offset sliding-window pipelining on large files to improve throughput on high-latency links.
- `pull`: downloads to local disk without preserving remote `uid`/`gid` or permissions, uses the remote basename when `local_path` is omitted or a directory, and refuses to overwrite existing local files without `--force`.
- `sync` usage: `ghosthand sync <local_dir> <remote_dir> [--delete] [--dry-run] [--exclude GLOB]... [--chown USER:GROUP] [--mode 0644] [--concurrency 4] [--progress | --no-progress]` incrementally syncs a local directory to the remote, one way.
- `sync` scan scope: does not honor `.gitignore`, includes hidden files, and does not automatically exclude sensitive files such as `.ghosthand.env` (use `--exclude`); local symlinks and directory junctions are skipped and counted in `skipped_symlinks`.
- `sync` preview: check the full change list with `--dry-run --json` first (text output lists at most 20 changes); `--dry-run` can be cancelled by client disconnect. `--delete` removes remote files not present locally, while remote content matching `--exclude` is kept.
- `sync` executable bits: without `--mode`, new files synced from Linux/macOS keep local executable bits as `0755`; Windows cannot detect executable bits, so new files are always `0644` (pass `--mode 0755` when needed).
- `sync` phase order: guarantees strict three-phase execution (`created -> updated -> deleted`, except case-colliding obsolete filenames removed pre-upload with `--delete`) and reports planned or removed empty directories in `deleted_dirs` (shown in text output when non-empty as `deleted_dirs=N` and `- <dir>/`).
- `sync` transport: multi-file SSH syncs prefer a single-channel `dir_fd`-anchored remote streaming bundle (applying `fchown`/`fchmod` before atomic commit) with bounded concurrent SFTP fallback (`--concurrency 1..16`, default `4`); `--json` reports `transfer_mode` (`stream`/`sftp`/`none`).
- Transfer progress: heartbeats and summaries use adaptive IEC binary units (`B`/`KiB`/`MiB`/`GiB`), throttled to `stderr`, and appear by default once a transfer reaches 2 seconds or 5 MiB; `--progress` always shows them, while `--no-progress` and `--json` stay silent.

### Command Execution & Stdin

- Shell: both `exec` and `job start` execute via the remote POSIX-compatible login shell (`$SHELL` when it is an executable POSIX shell such as `bash`/`zsh`/`dash`/`sh`/`ksh`, falling back to `/bin/sh`).
- Command source: `--stdin`/`--stdin-b64`/`--command-b64`/`--from-file` supply only the shell command itself.
- Stdin data: `exec` accepts independent UTF-8 data for the remote command via `--input`, `--input-stdin`, `--input-stdin-b64`, or `--input-file` (`stdin` in `ssh_exec`); `--input-stdin`/`--input-stdin-b64` cannot combine with `--stdin`/`--stdin-b64`.
- PowerShell direct piping: pure ASCII commands (including `$`, `{{...}}`, mixed quotes, `awk`/`jq`, or pipes `|`) and unified diffs, as well as any content from PowerShell 7 (`pwsh`, UTF-8 without BOM by default), can pipe here-strings directly to `--stdin` without Base64; the CLI strips the UTF-8 BOM and normalizes CRLF to LF for commands and `--unified` diffs.
- PowerShell exact bytes: only for Windows PowerShell 5.1 (`powershell.exe`) non-ASCII text, or exact-byte `write` / `exec --input-*` payloads, use `--stdin-b64`, `--command-b64`, `--input-stdin-b64`, or `--from-file`, `--input-file`.
- Merged output: stdout and stderr remain separated by default (including under `--json`); pass `--merge-stderr` to `exec` (or `merge_stderr=True` in MCP `ssh_exec`) to merge remote `stderr` into `stdout` chronologically (`2>&1`) after the PGID handshake.

### Output, Paging & Exit Codes

- Text output: the CLI prints compact text by default, flushing `stdout` before `stderr`; on Windows both preserve raw remote LF (no `\r\n` translation or `\r\r\n` doubling).
- JSON output: `--json` writes structured JSON using the output stream's encoding (preserving UTF-8 characters when encodable and escaping only unrepresentable ones); CLI argument syntax errors from `argparse` still print standard usage text.
- `exec` truncation marker: only truncated output prepends `[truncated ... output_id=...]` on line 1 before `stdout` alongside the bottom `[exit_code=...]` footer; non-truncated `exit_code=0` commands remain clean raw `stdout`; when `--max-output-chars` is clamped without truncating output, the clamp notice goes to `stderr` so `stdout` stays clean.
- Page headers: `output` and `job status` prepend a `# ...` pagination/state header before content in addition to the bottom `[...]` footer (both including clamp details when `--length` is clamped), so outer terminal tail truncation never loses `output_id`, `next_offset`, or `state`.
- Line alignment: truncated `exec` output and `output` / `job status` pages (including `job status --tail-lines`) align to line boundaries, falling back to character offsets only when a single line exceeds the budget; `job status` also aligns standalone `\r` and never splits `\r\n` except when `length=1` lands directly on `\r\n`.
- Reading the omitted range: `output --omitted-only` pages strictly through the omitted middle range (`stdout_omitted_offset..stdout_omitted_end`) without repeating the displayed head/tail.
- Per-call budgets: `exec --max-output-chars` defaults to `SSH_MAX_OUTPUT_CHARS`, while `output --length` and `job status --length` default to `min(8000, SSH_MAX_OUTPUT_CHARS)`; explicit values can narrow or widen each up to `max(SSH_MAX_OUTPUT_CHARS, 200000)`, with an explicit notice when clamped.
- Output cache (`output_id`): `exec` / `ssh_exec` caches up to 200,000 ANSI-stripped, CR-collapsed, credential-redacted characters per stream (`stdout`, `stderr`) with an 8-entry FIFO cap and 1-hour (3600s) TTL; in `stdio` MCP mode the cache stays in memory for the server lifetime.
- Cache persistence: in Daemon mode, entries are persisted per canonical project root (or per canonical `--env-file` path) under `state_dir()/outputs/<project_hash>/<output_id>.json` (16-hex SHA-256 scope hash, `0o700` directory on POSIX, atomic `0o600` temp-file + `os.replace` writes, symlink rejection via `lstat`/`O_NOFOLLOW`, and automatic pruning of expired entries and stale `.tmp` files; disk write errors degrade gracefully to in-memory caching).
- Cache availability: `ghosthand output <output_id>` survives daemon restarts, `daemon reload`, idle exits, and Windows Job Object termination; when no daemon is running it reads the local disk cache directly in-process without spawning a daemon or reopening an SSH/WSL session.
- Redaction & terminal cleanup: `ssh_exec`, `ssh_sudo_exec`, `ssh_job_status`, and `ssh_job_list` strip ANSI CSI/OSC control sequences, collapse CR progress redraws (foreground tools), and redact standard PEM private key blocks plus common credential assignments (`PASSWORD`, `SECRET`, `*_API_KEY`, `GITHUB_TOKEN`, `Bearer `).
- Errors & exit codes: errors go to `stderr` as `ERROR [<error_code>]: <message>` (or JSON with `--json`) with a non-zero exit code; `exec`/`sudo` propagate the remote exit code—scripts needing unambiguous separation between remote exit codes and ghosthand errors should use `--json` or MCP.

### Background Jobs

- Requirements: `job start` (`ssh_job_start`) requires remote Python 3.9+ and reads `/proc` directly without depending on `procps`; a missing or older Python reports `JOB_UNAVAILABLE`.
- Records & logs: stored remotely under `~/.ghosthand-jobs/` (`0700` directories, `0600` files), retaining the first 256 KiB of merged output. The remote copy is raw output, redacted only when returned, so never let background jobs print secrets.
- Viewing logs: `job status` pages with `--offset`/`--length` or shows only the end with `--tail-lines` (mutually exclusive); `--tail-lines` returns at most `min(SSH_MAX_OUTPUT_CHARS, 16000)` characters per call.
- Cleanup: `job prune` keeps the newest 20 finished records by default and never deletes running jobs.

## Local Daemon, Installation, Skills & Updates

### Installation & `ghosthand init` Behavior

- `ghosthand install` atomically copies only the `.venv\Scripts\ghosthand.exe` launcher (embedding the venv interpreter path) to `%USERPROFILE%\.local\bin\ghosthand.exe` via a sibling temp file + `os.replace`, appends that directory to user `PATH` (`HKCU\Environment`) if missing, and creates a commented default user `config.toml` (`enable_sudo = false`) if absent without overwriting an existing one. It never adds `.venv\Scripts` to `PATH`. On Linux/macOS it symlinks `~/.local/bin/ghosthand`. Re-run after moving the repository or rebuilding `.venv`; source edits take effect immediately.
- `ghosthand uninstall` stops the daemon and removes the launcher (`PATH`, `config.toml`, and Skills are left untouched).
- `ghosthand init` defaults to managing `.ghosthand.env` and `AGENTS.md` plus creating a minimal `.gitignore` if absent, and never overwrites selected target files unless `--force` is passed (symlinks are always refused); `--skip-existing` keeps existing selected files (or project Skill) and creates only missing ones. Pass `--workspace-mode ops-target` (default `remote-workspace`) to write `GHOSTHAND_MODE=ops-target` into `.ghosthand.env` and render the local-development + remote-ops `AGENTS.md` template. Pass `--no-agents` to skip generating or managing `AGENTS.md` (keeping `.gitignore` creation/checks unchanged), or `--env-only` to generate/manage only `.ghosthand.env` without `AGENTS.md` or creating a new `.gitignore` while still running the read-only `.gitignore` safety check when `.gitignore` already exists (`--env-only` is mutually exclusive with `--with-skill`, and composes idempotently with `--no-agents` and `--no-gitignore`). `--with-skill` also installs the project-scoped Skill bundle (`<target>/.agents/skills/ghosthand/SKILL.md` and `REFERENCE.md`). Existing `.gitignore` files are never modified; `--no-gitignore` skips both creation and the read-only `.ghosthand.env` check.

### Skill Management

Each installed Skill consists of two peer files under `<skills_dir>/ghosthand/`—a concise quick-reference `SKILL.md` and an on-demand detailed `REFERENCE.md`—copied without symlinks and stamped with a trailing self-verification comment (`<!-- ghosthand-managed: sha256=... -->`, leaving YAML frontmatter untouched):

- `ghosthand skill status` evaluates both managed files (`files` map in `--json`) and reports overall `not_installed`, `up_to_date`, `outdated`, `modified`, `symlink`, or `conflict`.
- Unchanged installs where both files match current templates are idempotent (`up_to_date`, backfilling markers on unmarked matching copies).
- Unmodified `outdated` copies—including legacy single-file installs where `SKILL.md` is present without `REFERENCE.md`—auto-update cleanly without `--force` across `skill install`, `install --with-skill`, `init --with-skill`, and `update` (syncing automatically whenever either `SKILL.md` or `REFERENCE.md` changes; note that when upgrading across versions from an older single-file release via `ghosthand update`, that first in-process run still uses the pre-update single-file updater and only updates `SKILL.md`, so run `ghosthand skill install` once afterwards to install `REFERENCE.md`).
- If either `SKILL.md` or `REFERENCE.md` was `modified` locally, overwrite is refused unless `--force` is passed.
- Symlinked or conflicting target paths on `ghosthand/`, `SKILL.md`, or `REFERENCE.md` are refused.
- `ghosthand skill uninstall` removes `ghosthand/SKILL.md` and ghosthand-managed `ghosthand/REFERENCE.md`, keeping any unmanaged user-created `REFERENCE.md` or other user files and deleting the `ghosthand/` folder only when empty.

### Local Daemon & `config.toml`

- First CLI call (or `ghosthand daemon start [--json]`, idempotent) starts `python -m ghosthand.daemon` (`pythonw.exe` on Windows when available) in the background with no console window, keeping the interactive Windows desktop for the sudo approval dialog. On Windows, background launch tries `CREATE_BREAKAWAY_FROM_JOB` first so the daemon persists across per-command Agent tool calls, falling back cleanly if the outer Job Object disallows breakaway (`WinError 5`). In strict sandboxes that block Job breakaway and terminate child processes after each command, pre-start a persistent daemon (`ghosthand daemon start` or foreground `ghosthand daemon run`) in an external terminal to keep SSH/WSL sessions warm.
- Listens on `127.0.0.1` with a random port and per-run token stored in `%LOCALAPPDATA%\ghosthand\daemon.json` alongside `daemon.lock` and per-project `outputs/<project_hash>/` caches (POSIX `state_dir()`: `$XDG_RUNTIME_DIR/ghosthand/` or `~/.cache/ghosthand/`; override with `GHOSTHAND_STATE_DIR`).
- Sessions are pooled per `(project_root, env_file)` pair and rebuilt automatically when `.ghosthand.env`/`.env`, the explicit `--env-file`, `config.toml`, or `~/.ssh/config` change. After a configuration change or `daemon reload`, new requests use the new session immediately while the old session closes once its in-flight requests finish; `daemon stop` still forces shutdown.
- Daemon lifecycle subcommands (`ghosthand daemon <action> [--json]`): `start` ensures the background daemon is running and prints its status; `status` reports uptime, idle time, version, per-session connection state (including `env_file` for `--env-file` sessions), any `config.toml` parse/validation error, and warns if the running daemon's version/commit differs from the installed code; `reload` validates `config.toml` and resets pooled sessions (preserving disk-backed `output_id` caches); `stop` shuts down the background daemon; `run` runs the daemon in the foreground.
- The daemon exits after `idle_timeout_seconds` (default 1200s / 20 minutes), never during an in-flight request. Run `ghosthand daemon stop` after manually upgrading so the next call starts the new code.
- User policy file: `%APPDATA%\ghosthand\config.toml` (POSIX: `$XDG_CONFIG_HOME/ghosthand/config.toml` or `~/.config/ghosthand/config.toml`); unknown keys or invalid values report `CONFIG_INVALID`.
- Viewing & editing: `ghosthand config path [--json]` prints the on-disk path resolved from the current environment (including Windows Store Python MSIX AppData virtualization paths) without creating a file; `ghosthand config open [--json]` creates the default template if absent and launches an external editor (`VISUAL`/`EDITOR`, or Windows default / `notepad.exe` fallback, macOS `open -t`, Linux `xdg-open`). The path a running daemon actually uses is the `config` value shown by `ghosthand daemon status`.

```toml
enable_sudo = false                      # disabled globally; set true to allow `ghosthand sudo` for every project
# sudo_projects = ["D:/work/my-app"]     # or enable only for specific project roots
idle_timeout_seconds = 1200              # daemon auto-exit after this many idle seconds
```

How CLI sudo is enabled:

- Only when `enable_sudo = true` or the project's canonical root matches `sudo_projects`.
- ghosthand provides no command-line flag, environment variable switch, or project setting that enables CLI sudo (`SSH_MCP_ENABLE_SUDO` applies to MCP only); the policy is read only from the user-level `config.toml`.
- The location of `config.toml` follows `APPDATA` (`XDG_CONFIG_HOME` on POSIX) as seen when the daemon starts. A program running as the same user can edit that file or start a daemon pointed at another location, so this policy does not defend against malicious programs under the same user account.
- However it is enabled, every elevation still requires approval in the desktop window.

### Version & Self-Update

- `ghosthand -V` / `ghosthand --version [--json]`: fast version check (zero subprocesses, Git, network, or daemon startup).
- `ghosthand version [--json]`: detailed diagnostics including package version, install mode, installer, source directory, pure-Python `.git` commit read (evaluated for live Git source installs such as `editable` / `source_uninstalled`, avoiding false daemon commit mismatch alerts on non-editable `site-packages` installs), Python/launcher paths, and running daemon status.
- `ghosthand update [--check] [--with-skill | --no-skill] [--force] [--json]`:
  - `--check`: read-only `git ls-remote origin refs/heads/main` check (`up_to_date` / `behind` / `local_ahead` / `diverged` / `remote_changed`) without fetching, stopping the daemon, or touching Skills.
  - Applying an update fast-forwards a clean `main` checkout from `skir-hz/ghosthand`, blocks before mutating if `MANIFEST.in` or packaging/dependency metadata in `pyproject.toml` changed (printing the exact `uv`/`pip` reinstall command), atomically stops an idle daemon via `daemon.stop_if_idle` while holding `daemon.lock` (refusing if requests are in flight), runs a `--version` smoke test without destructive resets on failure, and syncs an installed unmodified global Skill automatically (locally modified Skills are kept with a warning unless `--force` is passed; `--with-skill` installs if missing, `--no-skill` skips).
  - CLI update error codes: `UPDATE_UNSUPPORTED`, `UPDATE_BLOCKED`, `UPDATE_DIVERGED`, `UPDATE_UNTRUSTED_SOURCE`, `UPDATE_CHECK_FAILED`, `UPDATE_FETCH_FAILED`, `UPDATE_TIMEOUT`, `UPDATE_FAILED`.

| Install mode | `ghosthand update` support | Upgrade method |
| --- | --- | --- |
| `editable` (Git checkout in dedicated venv) | Supported in-place | `ghosthand update` |
| `uv_tool` | Reports `UPDATE_UNSUPPORTED` | `uv tool upgrade ghosthand` |
| `pipx` | Reports `UPDATE_UNSUPPORTED` | `pipx upgrade ghosthand` |
| `vcs` / `pypi` / `system` / `local_non_git` / `source_uninstalled` | Reports `UPDATE_UNSUPPORTED` | Follow the suggested `uv` / `pip` command in the error output |

## WSL Mode Boundaries

- Default `root` user: if the distro defaults to `root` and `WSL_USER` is omitted, regular tools already run as `root`.
- Windows interop & `/mnt/*`: `ssh_search`, timeout cleanup, and background jobs strip `9p`/`drvfs` mounts from `PATH`; `ssh_exec` keeps the distro default `PATH`.
- DrvFs atomic writes: on `/mnt/*` filesystems lacking both hard links and `renameat2(RENAME_NOREPLACE)`, new/`create_only` writes fail strictly with `ATOMIC_UNSUPPORTED` rather than clobbering.
- WSL2 idle shutdown: `ssh_job_start` jobs terminate (reporting `lost`) if WSL2 shuts down due to idle timeout or `wsl --shutdown`. Closing MCP or the daemon never invokes `wsl --shutdown`/`--terminate`.

## Privilege Escalation (`sudo`) Details

- Unattended recurring tasks: configure narrow `NOPASSWD` sudoers rules for dedicated wrapper scripts on the host and invoke `sudo -n` via `exec` / `ssh_exec`.
- One-time root commands (`ghosthand sudo` / `ssh_sudo_exec`): require an interactive Windows desktop with `tkinter`, enabled via `config.toml` (CLI) or trusted MCP client env `SSH_MCP_ENABLE_SUDO=1` (MCP). The Agent submits an absolute-path `argv` array; a local Tk window (following Windows dark/light theme, pinned always-on-top with periodic non-focus-stealing topmost reinforcement and taskbar flashing when unfocused) displays the real target (`user@host:port` or `wsl:<user>@<distro>`), `cwd`, `argv`, and timeout. For how the CLI is enabled and its limits, see [Local Daemon & `config.toml`](#local-daemon--configtoml).
- CLI approval messages: in text mode, `stderr` prints `[ghosthand] waiting for Windows sudo approval (timeout 120s)...` when the dialog opens and `[ghosthand] sudo approved; running remote command...` once approved; `--json` mode omits these messages and keeps `stderr` pure JSON.
- Non-root users: uses `/usr/bin/sudo -k -S` with a per-call random prompt token and `/bin/sh` release gate (verified on Ubuntu 22.04 with `!use_pty`, single-password `pam_unix`, and no sudo lecture; MFA/PTY prompts are unsupported).
- WSL default `root` (`uid=0`): still requires manual click approval in the Windows window (password input hidden, initial focus on Cancel, Enter-key approval disabled), then runs directly through the `/bin/sh` release gate.
- Uncertain outcomes: on `process_state=unknown`, timeout, or cancellation, inspect remote state read-only before retrying.

## MCP Server Contract

All tool names stay `ssh_*` in both SSH and WSL modes (remote CLI commands map to MCP tools: `info`, `stat` -> `ssh_stat`, `ls`, `search`, `read` -> `ssh_read_file` / `ssh_read_files`, `write`, `patch`, `exec`, `output`, `job start|status|kill|list|prune`, `sudo`; `pull`/`push`/`sync` are CLI/daemon-only). Normal responses return full data in `structuredContent` and echo full JSON in `content` by default (setting `SSH_MCP_COMPAT_FULL_CONTENT=0` compacts normal text `content` to a single-line summary), echoing `request_id` and `target`. Tool validation failures and structured tool errors (including `ssh_sudo_exec` responses carrying `error_code`) set `isError=True`; validation/exception errors always keep full JSON in `content` alongside `structuredContent`.

### Client Configuration

Configure the server once globally in MCP clients that launch it with the project folder as `cwd`: configuration is loaded lazily by searching upward from `cwd` for `.ghosthand.env` (falling back to `.env`) on the first `ssh_*` call, so local projects stay unaffected. For a single fixed target, you can also pass static `env` in the client config block. See the [README](../README.md#mcp-server-compatible-mode) for the standard `mcpServers` JSON; for Codex CLI (`~/.codex/config.toml`):

```toml
[mcp_servers.ghosthand]
command = "D:/ghosthand/.venv/Scripts/python.exe"
args = ["D:/ghosthand/server.py"]
```

### Tools

| Tool | Signature | Purpose |
| --- | --- | --- |
| `ssh_info` | `()` | Single read-only round-trip overview of `target`, `transport`, `mode` (`remote-workspace` / `ops-target`), `mode_explicit` (plus a `hint` suggesting `ops-target` when the mode is unset in a likely local source repository), resolved `root`/`configured_root`, `root_exists`, `root_writable`, path policy, `sudo_enabled`, `output_limit`, `hostname`, `user`, `uid`, `gid`, `is_root`, `os`, `kernel`, `shell`, `tools` (`rg`, `git`, `grep`, `python3`, `sudo`), and `wsl_distro` (WSL mode) |
| `ssh_stat` | `(rel_path, include_sha256=True)` | Probe remote path existence, type, byte size, permissions, `uid`/`gid` with resolved `user`/`group`, mtime, and optional regular-file `sha256` without reading file content into the output budget |
| `ssh_exec` | `(command, cwd=".", timeout=30, max_output_chars=None, merge_stderr=False, stdin=None)` | Run non-interactive command via remote login shell (`$SHELL`, fallback `/bin/sh`) in an isolated process group (util-linux `setsid --wait`, falling back to `python3 -I` or plain/BusyBox `setsid`) with optional UTF-8 `stdin` and `/proc`-first (fallback `ps`) `TERM`/`KILL` cleanup (`max_output_chars >= 100`, default `SSH_MAX_OUTPUT_CHARS`, overridable up to `max(SSH_MAX_OUTPUT_CHARS, 200000)` with `output_limit` / `output_limit_clamped_from`; `merge_stderr=True` merges remote `stderr` into `stdout` via `2>&1`) |
| `ssh_output` | `(output_id, stream="stdout", offset=0, length=None, omitted_only=False)` | Line-aligned paging through cached truncated `ssh_exec` output (up to 200k chars/stream, 8-entry FIFO, 1-hour TTL; disk-backed per project in Daemon mode, in-memory in MCP mode; `omitted_only=True` reads only the omitted middle range; default `length` is `min(8000, SSH_MAX_OUTPUT_CHARS)`, explicit `length >= 1` up to `max(SSH_MAX_OUTPUT_CHARS, 200000)` with `page_limit` / `length_clamped_from`) |
| `ssh_search` | `(pattern, sub_path=".", max_results=50, include_hidden=False, regex=False, ignore_case=False, globs=None, paths=None)` | Literal (default) or regex search via `rg` (fallback `git grep`, both honoring ignore rules; third-tier fallback `grep`, compatible with GNU and BusyBox `grep`/`awk`, not honoring `.gitignore` and rejecting `globs` with `SEARCH_BACKEND_MISSING`), with optional `ignore_case`, `globs`, and multi-path `paths` (mutually exclusive with non-default `sub_path`; auto-includes hidden `sub_path`, truncates ultra-long lines) |
| `ssh_ls` | `(rel_path=".", max_entries=100)` | List immediate directory entries sorted directories-first (1–500) with types, sizes, and `skipped_entries` count |
| `ssh_read_file` | `(rel_path, start_line=1, end_line=None, tail_lines=None, tail_bytes=None, max_chars=None)` | Stream-read strict UTF-8 line range (default `start_line + 199`, 32 MiB cap) with `end_line`, `eol`, `total_lines`, `max_chars`, and full-file `sha256`, or offset-read file tail (`tail_lines` 1–100,000 / `tail_bytes` 1–4 MiB, `mode="tail"`, `sha256=None`, newest content kept on cap); `max_chars >= 100` defaults to `SSH_MAX_OUTPUT_CHARS` and can widen up to `max(SSH_MAX_OUTPUT_CHARS, 200000)` (`max_chars_clamped_from` when clamped) |
| `ssh_read_files` | `(files, max_chars=None)` | Batch-read strict UTF-8 line ranges across 1–20 file specs (`{path, start_line?, end_line?}`) under a shared character budget (`max_chars >= 100`, default `SSH_MAX_OUTPUT_CHARS`, overridable up to `max(SSH_MAX_OUTPUT_CHARS, 200000)` with `max_chars_clamped_from` when clamped), returning per-file full `sha256` and isolating per-file errors (`files[].ok=false`, top-level `isError=False`) |
| `ssh_write_file` | `(rel_path, content, expected_sha256=None, create_only=False)` | Atomic UTF-8 write via `0o600` sibling temp file with optional SHA-256 or `create_only` guard |
| `ssh_patch_file` | `(rel_path, edits, expected_sha256)` | Atomically apply ordered unique text replacements and return a zero-context unified diff preview |
| `ssh_job_start` | `(command, cwd=".")` | Start a persistent background job via remote login shell (`$SHELL`, fallback `/bin/sh`) under `~/.ghosthand-jobs/` (`0700`/`0600`, retains first 256 KiB of merged log; requires remote Python 3.9+ and inspects `/proc` without `procps`, reporting explicit `JOB_UNAVAILABLE` when `python3` is missing or `< 3.9`) |
| `ssh_job_status` | `(job_id, offset=0, length=None, tail_lines=None)` | Poll job state (`running`/`exited`/`killed`/`lost`), exit code, and line-aligned paginated (default `min(8000, SSH_MAX_OUTPUT_CHARS)`, explicit `length >= 1` up to `max(SSH_MAX_OUTPUT_CHARS, 200000)` with `page_limit` / `length_clamped_from`) or `tail_lines` redacted log |
| `ssh_job_kill` | `(job_id)` | Request verified `TERM` -> `KILL` termination of the job process group |
| `ssh_job_list` | `(max_results=50, state="all")` | List project background jobs (running first, then newest) with redacted command previews |
| `ssh_job_prune` | `(keep=None, older_than_days=None, prune_all=False)` | Remove finished background job records (default: keep newest 20; never deletes running jobs) |
| `ssh_sudo_exec` | `(argv, cwd=".", timeout=30)` | Optional (`SSH_MCP_ENABLE_SUDO=1`): run one root command after Windows desktop approval |

### Error Codes

Errors return structured `error_code`, `message`, and `details` (marked with `isError=True` in MCP responses):

- Config & connection: `CONFIG_MISSING`, `CONFIG_INVALID`, `CONNECTION_FAILED`, `AUTH_FAILED`, `HOST_KEY_FAILED`
- Paths & files: `INVALID_ARGUMENT`, `PATH_OUTSIDE_ROOT`, `PATH_NOT_FOUND`, `NOT_A_DIRECTORY`, `IS_A_DIRECTORY`, `FILE_TOO_LARGE`, `PERMISSION_DENIED`, `BINARY_FILE`, `NON_UTF8_FILE`, `SHA256_CONFLICT`, `TARGET_EXISTS`, `PATCH_MATCH_FAILED`, `ATOMIC_UNSUPPORTED`, `IO_ERROR`
- Execution & jobs: `TIMEOUT`, `EXEC_START_FAILED`, `COMMAND_BLOCKED`, `SEARCH_BACKEND_MISSING`, `OUTPUT_NOT_FOUND`, `JOB_NOT_FOUND`, `JOB_UNAVAILABLE`
- Privilege escalation: `SUDO_DISABLED`, `SUDO_BUSY`, `SUDO_NOT_STARTED`, `APPROVAL_CANCELLED`, `APPROVAL_TIMEOUT`, `APPROVAL_UNAVAILABLE`
