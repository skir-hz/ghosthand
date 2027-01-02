# ghosthand Reference

English | [简体中文](reference.zh-CN.md) · [Back to README](../README.md)

Installation, detailed configuration, security boundaries, local daemon and update mechanics, WSL/sudo behavior, and error codes. For everyday Agent CLI usage and tiered PowerShell idioms, see the built-in [Agent Skill](../internal/embedassets/templates/skill/SKILL.md) and its peer [Skill Reference](../internal/embedassets/templates/skill/REFERENCE.md), or run `ghosthand <command> --help`.

## Configuration Reference

### Discovery & Precedence

`ghosthand` locates a project by searching upward from the current directory (or `-C <dir>`) for `.ghosthand.env` (falling back to the starting directory).

- Precedence: `.ghosthand.env` > `.env` in the same directory. An empty assignment in `.ghosthand.env` clears the key from `.env`.
- Dotenv syntax: quotes, `export`, inline `#` comments, and multi-line values are supported; values are read literally with no variable interpolation, and a single-quoted key cannot span lines.
- The daemon ignores the caller's process environment variables and reads only dotenv files:
  - `-C <dir>` / `--project-dir <dir>` (default `.`): must point to an existing local directory (non-existent paths and regular files fail with `INVALID_ARGUMENT` instead of walking up parent directories); searches upward for `.ghosthand.env` and falls back to `.env` in that directory.
  - `--env-file <path>` (mutually exclusive with `-C`/`--project-dir`, available on all project commands): resolved relative to the caller's current working directory; reads **only** that single UTF-8 file (never merges `.ghosthand.env` or `.env`), pools its daemon session and output cache independently (even for multiple files in the same directory), hot-reloads on edit, and resolves symlinks to the target file's real parent directory for `sudo_projects` matching.

Always keep `.ghosthand.env`, `.env`, and any custom target env files out of Git; add custom env files to `.gitignore` or store them outside the repository.

### Minimal Examples

SSH direct:

```dotenv
SSH_HOST=dev.example.com
SSH_USER=developer
REMOTE_PROJECT_ROOT=/srv/project
SSH_KNOWN_HOSTS=C:/Users/Developer/.ssh/known_hosts
# GHOSTHAND_MODE=remote-workspace   # or ops-target when the remote is only a deployment/ops target
```

Local Windows WSL:

```dotenv
WSL_DISTRO=*                  # '*' uses default distro, or specify e.g. Ubuntu-22.04
REMOTE_PROJECT_ROOT=/home/developer/project
# WSL_USER=developer          # optional; omit to follow distro default user (possibly root)
```

Fully commented templates: [SSH template](../internal/embedassets/templates/ssh/.ghosthand.env.example) and [WSL template](../internal/embedassets/templates/wsl/.ghosthand.env.example).

### Environment Variables

| Variable | Required | Default | Description |
| --- | --- | --- | --- |
| `SSH_HOST` | One of 3 | - | SSH host or IP (mutually exclusive with `SSH_HOST_ALIAS`, `WSL_DISTRO`) |
| `SSH_HOST_ALIAS` | One of 3 | - | Host alias from `~/.ssh/config` (mutually exclusive with `SSH_HOST`, `WSL_DISTRO`) |
| `WSL_DISTRO` | One of 3 | - | Local Windows WSL distro name or `*` for default (mutually exclusive with `SSH_HOST`, `SSH_HOST_ALIAS`, `SSH_USER`) |
| `WSL_USER` | No | Distro default | Linux user for WSL mode (valid only with `WSL_DISTRO`) |
| `SSH_USER` | Direct SSH | Alias `User` / local user | SSH username (disallowed in WSL mode; use `WSL_USER`) |
| `REMOTE_PROJECT_ROOT` | Yes | - | Absolute Linux POSIX root path (e.g. `/srv/project`; never `D:\...` or `\\wsl.localhost\...`) |
| `GHOSTHAND_MODE` | No | `remote-workspace` | Project workflow mode (case-insensitive): `remote-workspace` (source & runtime live on remote/WSL; local folder is control-only) or `ops-target` (local folder is the source repo; remote/WSL is a deployment & ops target). Surfaced in `ghosthand info` (`mode`) |
| `SSH_PORT` | No | `22` / Alias `Port` | SSH port 1–65535; in `SSH_HOST_ALIAS` mode, unset `SSH_PORT` inherits `~/.ssh/config` `Port` before falling back to `22` (ignored in WSL mode) |
| `SSH_KNOWN_HOSTS` | No | `~/.ssh/known_hosts` | Strict OpenSSH `known_hosts` file (ignored in WSL mode) |
| `SSH_KEY_PATH` | No | - | Private key path in OpenSSH or PEM format; if omitted, uses the SSH agent and the default keys `~/.ssh/id_ed25519`, `id_ecdsa`, `id_rsa` (ignored in WSL mode). See [SSH Keys & Agent](#ssh-keys--agent) |
| `SSH_KEY_PASSPHRASE` | No | - | Private key passphrase (ignored and not loaded in WSL mode) |
| `SSH_PASSWORD` | No | - | SSH login password only; never sent to `sudo` (ignored and not loaded in WSL mode) |
| `SSH_KEEPALIVE_INTERVAL` | No | `30` | SSH keepalive seconds (ignored in WSL mode) |
| `SSH_MAX_CONCURRENT_EXEC` | No | `4` | Max concurrent foreground commands |
| `SSH_COMMAND_BLACKLIST` | No | `[]` | JSON array of Go RE2 regexes blocking matching `exec`/`job start` commands (`COMMAND_BLOCKED`; guardrail, not a sandbox). See [Command Blacklist Syntax](#command-blacklist-syntax) |
| `SSH_RESTRICT_TO_ROOT` | No | `0` (`false`) | Boolean (`1/true/yes/on`); when enabled, file tools and `--cwd` restrict project access to relative paths under `REMOTE_PROJECT_ROOT` and allow explicit absolute paths only when matching configured allowlists (`SSH_READONLY_ROOTS` / `SSH_WRITABLE_ROOTS`). This validates tool paths and starting `cwd` only, not arbitrary file access performed inside executed commands |
| `SSH_READONLY_ROOTS` | No | `[]` | Optional JSON array of absolute POSIX paths without `..` (e.g. `'["/var/log", "/etc/nginx"]'`). Allowlisted read-only roots (`stat`, `ls`, `read`, `search`, `pull`). Setting a non-empty array automatically enables allowlist restriction (cannot combine with `SSH_RESTRICT_TO_ROOT=0`) |
| `SSH_WRITABLE_ROOTS` | No | `[]` | Optional JSON array of absolute POSIX paths without `..` (e.g. `'["/etc/caddy", "/etc/systemd/system"]'`). Allowlisted read+write+cwd roots (`stat`, `ls`, `read`, `search`, `pull`, `write`, `patch`, `push`, `sync`, `--cwd`). Automatically includes read access (no need to duplicate in `SSH_READONLY_ROOTS`) and enables allowlist restriction (cannot combine with `SSH_RESTRICT_TO_ROOT=0`) |
| `SSH_MAX_OUTPUT_CHARS` | No | `12000` | Default per-call output and pagination budget (`exec` default per-stream preview cap, `output`/`job status` default page cap `min(8000, SSH_MAX_OUTPUT_CHARS)`, single-file `read` and batch `read` default budget). Explicit per-call flags (`exec --max-output-chars`, `read --max-chars`, `output --length`/`--max-chars`, `job status --length`/`--max-chars`) can narrow or widen up to `max(SSH_MAX_OUTPUT_CHARS, 200000)` (clamped with explicit feedback if exceeded). Lower this (e.g. `6000`–`8000`) when an agent host truncates tool outputs below 12KB |
| `SSH_TARGET_NAME` | No | Auto | Display label in responses (never overrides the target shown in the `sudo` approval window) |

### SSH Alias & ProxyJump Support

Setting `SSH_HOST_ALIAS=<alias>` instead of `SSH_HOST` reads the trusted local `~/.ssh/config`:

- Supported directives: `Host`, `HostName`, `Port`, `User`, `IdentityFile`, `Include`, and comma-separated `ProxyJump` on the target host.
- Rejected directives: `Match`, `ProxyCommand`, and nested jump chains.
- Host key verification: add verified host keys for every hop and target to `SSH_KNOWN_HOSTS` (non-22 ports use `[host]:port`).

### SSH Keys & Agent

- Agent: the native Windows OpenSSH agent (`\\.\pipe\openssh-ssh-agent`), or `SSH_AUTH_SOCK` on Linux/macOS. PuTTY Pageant is not supported.
- Private keys: OpenSSH and PEM formats, including those encrypted with a passphrase. Encrypted PKCS#8 keys (`BEGIN ENCRYPTED PRIVATE KEY`) are not supported; convert a copy with `ssh-keygen -p -f <key>` or load the key into the agent.
- User certificates: a `-cert.pub` file next to the key is not loaded automatically.
- RSA: signatures use RSA/SHA-2 only, including for hosts recorded as `ssh-rsa` in `known_hosts`. If a jump host or target only supports SHA-1, upgrade its SSH server.

### Command Blacklist Syntax

- Rules use [Go RE2 syntax](https://pkg.go.dev/regexp/syntax): no lookaround, backreferences, or `{,n}`; `\d`, `\w`, `\s`, and `\b` match ASCII only.
- A rule that does not compile fails with `CONFIG_INVALID` and is named in the message; no rule is ever skipped.
- A command ending in a line break is also checked without that line break, so a rule anchored with `$` still matches.

## Path Policy, File Operations & Output Behavior

### Path Policy

- Relative paths: relative POSIX paths resolve within `REMOTE_PROJECT_ROOT`, blocking `..` and symlink escapes.
- Absolute paths: by default, explicit absolute POSIX paths without `..`, `\`, or `\0` are also allowed across `stat`, `ls`, `read`, `search`, `pull`, `write`, `patch`, `push`, `sync`, and `--cwd`, bounded by the remote Linux user's OS permissions.
- Allowlist restriction: when `SSH_RESTRICT_TO_ROOT=1` or non-empty `SSH_READONLY_ROOTS` / `SSH_WRITABLE_ROOTS` are configured, use relative paths for files inside `REMOTE_PROJECT_ROOT`; explicit absolute paths must match the canonicalized allowlist roots for that operation (even if the absolute path points inside `REMOTE_PROJECT_ROOT`).
- Scope of the restriction: only file tool paths and the starting `--cwd` are restricted. File access inside executed shell commands is not sandboxed and remains bounded by the remote Linux user's permissions.
- Returned paths: `ls` and `search` return project-relative paths inside `REMOTE_PROJECT_ROOT`, or absolute POSIX paths when targeting explicit absolute paths / allowlisted roots.
- Error paths: pre-flight errors format `details["path"]` under normalized `REMOTE_PROJECT_ROOT` (or the normalized absolute path) before connecting, updating to the resolved remote `realpath` once connected.

### Reading & Search

- Metadata probing: `ghosthand stat <path> [--no-sha256] [--json]` probes existence, file type, byte size, permissions, numeric and resolved owner/group names (`uid`/`gid`, `user`/`group`, formatted as `uid=995(user) gid=994(group)` in CLI text; cached per SSH connection and combined with the SHA-256 probe, resolved in-process on WSL), mtime, and optional regular-file `sha256` without loading file contents into the output budget.
- Single-file `read`: defaults to a 200-line window from `--start-line`, independent of the character budget: `--max-chars` does not widen it, so pass `--end-line` as well for long files (it may exceed the file length). When the default window ends before the file does, text output appends a `[default 200-line window; ...]` hint with the options to use next (`--json` has no hint; compare `end_line` with `total_lines`). It reports `eol=crlf`/`mixed` when non-LF. Requires strict UTF-8 text without NUL up to 32 MiB (otherwise `FILE_TOO_LARGE`, `BINARY_FILE`, `NON_UTF8_FILE`, or `IS_A_DIRECTORY`).
- Read budget: single-file, batch, and tail modes all accept `--max-chars N` (`>= 100`, default `SSH_MAX_OUTPUT_CHARS`), which can narrow or widen the budget per call up to `max(SSH_MAX_OUTPUT_CHARS, 200000)`; clamping is reported via `max_chars_clamped_from` and the text header.
- Batch `read`: `ghosthand read <path...> [--start-line N] [--end-line M] [-n] [--max-chars N]` reads 1–20 files in request order under a shared character budget, returning each file's content slice and full-file `sha256`. The line options apply to every file, and the default 200-line window (with its hint) applies per file.
- Batch error isolation: invalid batch arguments fail the whole request (`INVALID_ARGUMENT` / `PATH_OUTSIDE_ROOT`), whereas runtime per-file errors are isolated in `files[].ok=false` / `error_code` / `message` and top-level `failed` (the CLI prints all entries to `stdout` and exits `1` when `failed > 0`).
- Batch truncation: hitting the shared budget truncates at line boundaries (falling back to character slicing only when the first line exceeds the budget); affected entries set `budget_exhausted=true` while preserving `sha256` metadata.
- Tail mode: `--tail-lines` (1–100,000, backward scan up to 4 MiB) or `--tail-bytes` (1–4 MiB) is single-file only; the two are mutually exclusive and cannot combine with `--start-line`/`--end-line`/`-n`. Offset reads bypass the 32 MiB full-read limit, UTF-8 is decoded tolerantly (skipping split continuation bytes at the seek boundary while still rejecting `BINARY_FILE`), and the newest trailing content is kept when capped.
- Tail result fields: `mode="tail"`, `file_size`, `byte_offset`, `bytes_read`, `lines_returned`, `max_chars`, and `sha256=null` (`sha256=none` in text output, unusable for `patch`). `byte_offset` is always the exact start of the returned content, even in damaged UTF-8.
- `ls` order: directories first, then by lowercase name.
- `search` arguments: accepts multiple positional paths (e.g. `ghosthand search "pattern" src app.py`); pass leading-dash patterns via `-e`/`--pattern` or after `--`.
- `search` backends: prefers `rg`, then `git grep`, probing which flags legacy versions support within the same remote command (no extra SSH round-trips); both honor ignore rules. When neither exists, falls back to third-tier `grep` (compatible with GNU and BusyBox `grep`/`awk`; does not honor `.gitignore` and rejects `-g`/`--glob` with `SEARCH_BACKEND_MISSING`).
- `search` long lines: lines over 500 characters are cut to a window around the match. If an `-E` pattern uses syntax RE2 does not support, the window starts at the beginning of the line (or of the part returned by the remote tool); which lines match is unaffected.

### Writes & Patches

- Atomic writes: `write`, `patch`, `push`, and `sync` require regular files, reject target symlinks, and commit via atomic `0o600` sibling temp-file rename.
- Permissions & ownership: newly created remote files default to `0644`; overwriting an existing regular file best-effort preserves its original `uid`/`gid` and permissions. `push` and `sync` accept an explicit octal `--mode`, e.g. `--mode 0644`; see [Transfers & Sync](#transfers--sync) for how `sync` handles executable bits.
- Overwrite protection: `patch` always requires the current file `sha256` (`--sha256`); `write` overwrites by default and checks concurrency or prevents overwrites when `--sha256` or `--create-only` is supplied; `push` overwrites remote regular files by default and supports `--sha256`, `--create-only`, or `--force`, which only states the default explicitly (all three mutually exclusive).
- `patch` matching: rejects binary/oversized files and reports exact match counts (and EOL mismatches) on `PATCH_MATCH_FAILED`. A missing parent directory, at any depth, reports `PATH_NOT_FOUND`.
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
- Option rules: long options must be written in full (`--js` is not accepted for `--json`), and switches take no value (`--json=true` is an error). Options may appear between positional arguments, except that `exec`, `job start`, and `sudo` options must come before the remote command. A missing value, as in `search a -g`, is a usage error (exit code `2`).
- Invalid input: when several arguments are invalid at once, only one is reported, in no guaranteed order.

### Transfers & Sync

- Availability: `pull`, `push`, and `sync` stream arbitrary binary or large files across both SSH and WSL (`wsl_fs.py`) backends with SHA-256 verification.
- Large files: SSH `pull`/`push` automatically use 6-way SFTP offset sliding-window pipelining on large files to improve throughput on high-latency links.
- `pull`: downloads to local disk without preserving remote `uid`/`gid` or permissions, uses the remote basename when `local_path` is omitted or a directory, and refuses to overwrite existing local files without `--force`. On Windows, a remote basename that is a reserved device name (such as `NUL`) is refused, so pass a local file name; `--force` retries for about 0.5 seconds while another program briefly holds the target.
- `sync` usage: `ghosthand sync <local_dir> <remote_dir> [--delete] [--dry-run] [--exclude GLOB]... [--chown USER:GROUP] [--mode 0644] [--concurrency 4] [--progress | --no-progress]` incrementally syncs a local directory to the remote, one way.
- `sync` scan scope: does not honor `.gitignore`, includes hidden files, and does not automatically exclude sensitive files such as `.ghosthand.env` (use `--exclude`); local symlinks and directory junctions are skipped and counted in `skipped_symlinks`.
- `sync` preview: check the full change list with `--dry-run --json` first (text output lists at most 20 changes); `--dry-run` can be cancelled by client disconnect. `--delete` removes remote files not present locally, while remote content matching `--exclude` is kept.
- `sync` executable bits: without `--mode`, new files synced from Linux/macOS keep local executable bits as `0755`; Windows cannot detect executable bits, so new files are always `0644` (pass `--mode 0755` when needed).
- `sync` phase order: guarantees strict three-phase execution (`created -> updated -> deleted`, except case-colliding obsolete filenames removed pre-upload with `--delete`) and reports planned or removed empty directories in `deleted_dirs` (shown in text output when non-empty as `deleted_dirs=N` and `- <dir>/`).
- `sync` transport: multi-file SSH syncs prefer a single-channel `dir_fd`-anchored remote streaming bundle (applying `fchown`/`fchmod` before atomic commit) with bounded concurrent SFTP fallback (`--concurrency 1..16`, default `4`); `--json` reports `transfer_mode` (`stream`/`sftp`/`none`). If a streaming transfer ends without a remote exit code or does not close in time, it is reported as an error even when all files arrived; check with `--dry-run --json`.
- `sync` file names: a local file name that is not valid UTF-8 fails with `INVALID_ARGUMENT`.
- Transfer progress: heartbeats and summaries use adaptive IEC binary units (`B`/`KiB`/`MiB`/`GiB`), throttled to `stderr`, and appear by default once a transfer reaches 2 seconds or 5 MiB; `--progress` always shows them, while `--no-progress` and `--json` stay silent.

### Command Execution & Stdin

- Shell: both `exec` and `job start` execute via the remote POSIX-compatible login shell (`$SHELL` when it is an executable POSIX shell such as `bash`/`zsh`/`dash`/`sh`/`ksh`, falling back to `/bin/sh`). The command text is passed to that shell outside its arguments, and the arguments of the `exec` launcher do not contain the working directory either, so `pgrep -f` / `pkill -f` inside a command matches neither by a word of the command nor by the project path; shell error messages may carry an `eval:` prefix.
- Killed launcher: an overly broad match (such as `pkill -f "sh -c"` or `pkill setsid`) can still kill the launcher of `exec`. If the command is still running then, the result has `exit_code=null`, `process_state=still_running`, and `timed_out=false`, and further output is lost; inspect the remote state before retrying. If the command has ended, `exit_code` may be that of the launcher (such as `143`).
- Job monitor: a remote `python3` process monitors each `job`. `pkill python3` / `pkill -f python` kills it, and the job becomes `lost` while its command may still be running; use a more specific pattern or a PID.
- Command source: `--stdin`/`--stdin-b64`/`--command-b64`/`--from-file` supply only the shell command itself.
- Stdin data: `exec` accepts independent UTF-8 data for the remote command via `--input`, `--input-stdin`, `--input-stdin-b64`, or `--input-file`; `--input-stdin`/`--input-stdin-b64` cannot combine with `--stdin`/`--stdin-b64`.
- PowerShell direct piping: pure ASCII commands (including `$`, `{{...}}`, mixed quotes, `awk`/`jq`, or pipes `|`) and unified diffs, as well as any content from PowerShell 7 (`pwsh`, UTF-8 without BOM by default), can pipe here-strings directly to `--stdin` without Base64; the CLI strips the UTF-8 BOM and normalizes CRLF to LF for commands and `--unified` diffs.
- PowerShell exact bytes: only for Windows PowerShell 5.1 (`powershell.exe`) non-ASCII text, or exact-byte `write` / `exec --input-*` payloads, use `--stdin-b64`, `--command-b64`, `--input-stdin-b64`, or `--from-file`, `--input-file`.
- Merged output: stdout and stderr remain separated by default (including under `--json`); pass `--merge-stderr` to `exec` to merge remote `stderr` into `stdout` chronologically (`2>&1`) after the PGID handshake.

### Output, Paging & Exit Codes

- Text output: the CLI prints compact text by default, flushing `stdout` before `stderr`; on Windows both preserve raw remote LF (no `\r\n` translation or `\r\r\n` doubling).
- Encoding: redirected and piped output is always UTF-8. Windows PowerShell decodes it with the console code page (936 on Chinese systems), so run `[Console]::OutputEncoding = [Text.Encoding]::UTF8` before capturing non-ASCII output in a variable or pipeline. PowerShell 7 needs this too unless the console code page is 65001.
- JSON output: `--json` writes structured UTF-8 JSON without escaping non-ASCII characters; command-line usage errors still print usage text and exit with `2`.
- `exec` truncation marker: only truncated output prepends `[truncated ... output_id=...]` on line 1 before `stdout` alongside the bottom `[exit_code=...]` footer; non-truncated `exit_code=0` commands remain clean raw `stdout`; when `--max-output-chars` is clamped without truncating output, the clamp notice goes to `stderr` so `stdout` stays clean.
- Page headers: `output` and `job status` prepend a `# ...` pagination/state header before content in addition to the bottom `[...]` footer (both including clamp details when `--length`/`--max-chars` is clamped), so outer terminal tail truncation never loses `output_id`, `next_offset`, or `state`.
- Line alignment: truncated `exec` output and `output` / `job status` pages (including `job status --tail-lines`) align to line boundaries, falling back to character offsets only when a single line exceeds the budget; `job status` also aligns standalone `\r` and never splits `\r\n` except when `length=1` lands directly on `\r\n`.
- Reading the omitted range: `output --omitted-only` pages strictly through the omitted middle range (`stdout_omitted_offset..stdout_omitted_end`) without repeating the displayed head/tail. A page defaults to `min(8000, SSH_MAX_OUTPUT_CHARS)` characters; add `--length N` (or its synonym `--max-chars N`) to read more at once. When more than 8,000 omitted characters are readable from the cache, the `exec` truncation notice also gives the length that reads them in one page (`one page: add --length N`).
- Per-call budgets: `exec --max-output-chars` defaults to `SSH_MAX_OUTPUT_CHARS`, while `--length` (synonym `--max-chars`, not both) of `output` and `job status` defaults to `min(8000, SSH_MAX_OUTPUT_CHARS)`; explicit values can narrow or widen each up to `max(SSH_MAX_OUTPUT_CHARS, 200000)`, with an explicit notice when clamped.
- Output cache (`output_id`): `exec` caches up to 200,000 ANSI-stripped, CR-collapsed, credential-redacted characters per stream (`stdout`, `stderr`) with an 8-entry FIFO cap and 1-hour (3600s) TTL.
- Cache persistence: entries are persisted per canonical project root (or per canonical `--env-file` path) under `state_dir()/outputs/<project_hash>/<output_id>.json` (16-hex SHA-256 scope hash, `0o700` directory on POSIX, atomic `0o600` temp-file + rename writes, and automatic pruning of expired entries and stale `.tmp` files). If the cache directory is a symlink or, on Windows, any reparse point, or if a write fails, the entry stays only in the daemon's memory.
- Cache availability: `ghosthand output <output_id>` survives daemon restarts, `daemon reload`, idle exits, and Windows Job Object termination; when no daemon is running it reads the local disk cache directly in-process without spawning a daemon or reopening an SSH/WSL session.
- Redaction & terminal cleanup: `exec`, `sudo`, `job status`, and `job list` strip ANSI CSI/OSC control sequences, collapse CR progress redraws (foreground commands), and redact standard PEM private key blocks plus common credential assignments (`PASSWORD`, `SECRET`, `*_API_KEY`, `GITHUB_TOKEN`, `Bearer `). A PEM `BEGIN` line ends at its first valid `-----`, so a key block written on one line is redacted without swallowing the text after it.
- Errors & exit codes: errors go to `stderr` as `ERROR [<error_code>]: <message>` (or JSON with `--json`) with a non-zero exit code; `exec`/`sudo` propagate the remote exit code—scripts needing unambiguous separation between remote exit codes and ghosthand errors should use `--json`.

### Background Jobs

- Requirements: `job start` requires remote Python 3.8+ and reads `/proc` directly without depending on `procps`; a missing or older Python reports `JOB_UNAVAILABLE`.
- Records & logs: stored remotely under `~/.ghosthand-jobs/` (`0700` directories, `0600` files), retaining the first 256 KiB of merged output. The remote copy is raw output, redacted only when returned, so never let background jobs print secrets.
- Viewing logs: `job status` pages with `--offset`/`--length` (synonym `--max-chars`) or shows only the end with `--tail-lines` (mutually exclusive); `--tail-lines` returns at most `min(SSH_MAX_OUTPUT_CHARS, 16000)` characters per call.
- Slow targets: `job status` and `job list` wait up to 30 seconds for the remote helper, the other `job` actions 15 seconds. If a query ends in `TIMEOUT`, the error carries a `recovery` hint (a `Recovery: ...` line in text mode, `details.recovery` with `--json`): the target may be under heavy load, this does not mean that the job failed, and the read-only query can safely be retried later. `job start`, `job kill`, and `job prune` give no such hint; check with `job status` or `job list` before repeating them.
- Cleanup: `job prune` keeps the newest 20 finished records by default and never deletes running jobs.

## Local Daemon, Installation, Skills & Updates

### Requirements

- Local host: Windows, Linux, or macOS; no runtime to install. `sudo` approval requires an interactive Windows desktop.
- Target Linux (SSH or WSL): POSIX shell, `/proc` (or `ps`), `awk`, `sleep`, and an isolated process-group launcher (util-linux `setsid --wait`, `python3`, or plain/BusyBox `setsid`).
- Search: `rg`, `git`, or `grep`; `.gitignore` filtering and `-g`/`--glob` require `rg` or `git`.
- Background jobs and WSL mode: Python 3.8+ on the target Linux. If `python3` is missing or older, an installed `python3.8` to `python3.14` in `PATH` (in WSL mode, the standard system directories) is used automatically.

### Manual Installation & Building from Source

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

Open a new terminal afterwards; the extracted or built copy is no longer needed.

### Installation & `ghosthand init` Behavior

- The one-line scripts `scripts/install.ps1` (Windows) and `scripts/install.sh` (Linux/macOS) download the latest GitHub release, verify it against `SHA256SUMS`, run `ghosthand install --with-skill`, and remove their temporary files. The checksum detects damaged downloads; it does not prove where they come from.
- `ghosthand install [--with-skill] [--force]` atomically copies the running binary to `~/.local/bin/ghosthand` (`%USERPROFILE%\.local\bin\ghosthand.exe` on Windows). On Windows it appends that directory to the user `PATH` (`HKCU\Environment`) if missing; on Linux/macOS it only prints the line to add to your shell profile. It creates a commented default user `config.toml` (`enable_sudo = false`) if absent and never overwrites an existing one. `--with-skill` also installs the global Skill, and `--force` lets it overwrite a locally modified one.
- If the installed binary is in use on Windows, `install` stops the daemon and, if needed, renames the old file to `ghosthand.exe.old`, which a later run deletes.
- `install` and `uninstall` refuse a target that is a symlink or directory (`INSTALL_FAILED`). The Python version created a symlink on Linux/macOS; remove `~/.local/bin/ghosthand` by hand before installing.
- `ghosthand uninstall` stops the daemon and removes the binary (`PATH`, `config.toml`, and Skills are left untouched).
- `ghosthand init` defaults to managing `.ghosthand.env` and `AGENTS.md` plus creating a minimal `.gitignore` if absent, and never overwrites selected target files unless `--force` is passed (symlinks are always refused); `--skip-existing` keeps existing selected files (or project Skill) and creates only missing ones. Pass `--workspace-mode ops-target` (default `remote-workspace`) to write `GHOSTHAND_MODE=ops-target` into `.ghosthand.env` and render the local-development + remote-ops `AGENTS.md` template. Pass `--no-agents` to skip generating or managing `AGENTS.md` (keeping `.gitignore` creation/checks unchanged), or `--env-only` to generate/manage only `.ghosthand.env` without `AGENTS.md` or creating a new `.gitignore` while still running the read-only `.gitignore` safety check when `.gitignore` already exists (`--env-only` is mutually exclusive with `--with-skill`, and composes idempotently with `--no-agents` and `--no-gitignore`). `--with-skill` also installs the project-scoped Skill bundle (`<target>/.agents/skills/ghosthand/SKILL.md` and `REFERENCE.md`). Existing `.gitignore` files are never modified; `--no-gitignore` skips both creation and the read-only `.ghosthand.env` check.

Common `init` variants:

```powershell
# Local folder is the source repo; the remote is only a deployment/ops target
ghosthand init ssh D:\work\local-repo --host prod.example.com --user deploy --root /srv/app --workspace-mode ops-target

# Use a ~/.ssh/config alias (including jump hosts) with --alias instead of --host
ghosthand init ssh D:\work\my-app --alias app --root /srv/my-app

# Existing repository that only needs the config file
ghosthand init ssh D:\work\my-app --host dev.example.com --user developer --root /srv/my-app --env-only
```

### Skill Management

Installing with `--with-skill` sets up the global Skill. You can also install it separately or elsewhere:

```powershell
ghosthand skill install                        # global: ~/.agents/skills/ghosthand/
ghosthand skill install --project .            # project: ./.agents/skills/ghosthand/
ghosthand skill install --dir .claude/skills   # custom: <dir>/ghosthand/
```

Each installed Skill consists of two peer files under `<skills_dir>/ghosthand/`—a concise quick-reference `SKILL.md` and an on-demand detailed `REFERENCE.md`—copied without symlinks and stamped with a trailing self-verification comment (`<!-- ghosthand-managed: sha256=... -->`, leaving YAML frontmatter untouched):

- `ghosthand skill status` evaluates both managed files (`files` map in `--json`) and reports overall `not_installed`, `up_to_date`, `outdated`, `modified`, `symlink`, or `conflict`.
- Unchanged installs where both files match current templates are idempotent (`up_to_date`, backfilling markers on unmarked matching copies).
- Unmodified `outdated` copies—including legacy single-file installs where `SKILL.md` is present without `REFERENCE.md`—auto-update cleanly without `--force` across `skill install`, `install --with-skill`, `init --with-skill`, and `update`.
- If either `SKILL.md` or `REFERENCE.md` was `modified` locally, overwrite is refused unless `--force` is passed.
- Symlinked (including Windows directory junctions) or conflicting target paths on `ghosthand/`, `SKILL.md`, or `REFERENCE.md` are refused.
- `ghosthand skill uninstall` removes `ghosthand/SKILL.md` and ghosthand-managed `ghosthand/REFERENCE.md`, keeping any unmanaged user-created `REFERENCE.md` or other user files and deleting the `ghosthand/` folder only when empty.

### Local Daemon & `config.toml`

- First CLI call (or `ghosthand daemon start [--json]`, idempotent) starts the same executable as `ghosthand __daemon` in the background with no console window, keeping the interactive Windows desktop for the sudo approval dialog. On Windows, background launch tries `CREATE_BREAKAWAY_FROM_JOB` first so the daemon persists across per-command Agent tool calls, falling back cleanly if the outer Job Object disallows breakaway (`WinError 5`). In strict sandboxes that block Job breakaway and terminate child processes after each command, pre-start a persistent daemon (`ghosthand daemon start` or foreground `ghosthand daemon run`) in an external terminal to keep SSH/WSL sessions warm.
- Listens on `127.0.0.1` with a random port and per-run token stored in `%LOCALAPPDATA%\ghosthand\daemon.json` (which also records the protocol version and a fingerprint of the running build) alongside `daemon.lock` and per-project `outputs/<project_hash>/` caches (POSIX `state_dir()`: `$XDG_RUNTIME_DIR/ghosthand/` or `~/.cache/ghosthand/`; override with `GHOSTHAND_STATE_DIR`).
- Sessions are pooled per `(project_root, env_file)` pair and rebuilt automatically when `.ghosthand.env`/`.env`, the explicit `--env-file`, `config.toml`, or `~/.ssh/config` change. After a configuration change or `daemon reload`, new requests use the new session immediately while the old session closes once its in-flight requests finish; `daemon stop` still forces shutdown.
- Daemon lifecycle subcommands (`ghosthand daemon <action> [--json]`): `start` ensures the background daemon is running and prints its status; `status` reports uptime, idle time, version, per-session connection state (including `env_file` for `--env-file` sessions), any `config.toml` parse/validation error, and warns if the running daemon's version, commit, or build differs from the CLI; `reload` validates `config.toml` and resets pooled sessions (preserving disk-backed `output_id` caches); `stop` shuts down the background daemon; `run` runs the daemon in the foreground.
- The daemon exits after `idle_timeout_seconds` (default 1200s / 20 minutes), never during an in-flight request. Run `ghosthand daemon stop` after replacing the binary by hand so the next call starts the new build.
- User policy file: `%APPDATA%\ghosthand\config.toml` (POSIX: `$XDG_CONFIG_HOME/ghosthand/config.toml` or `~/.config/ghosthand/config.toml`); unknown keys or invalid values report `CONFIG_INVALID`.
- Viewing & editing: `ghosthand config path [--json]` prints the on-disk path resolved from the current environment without creating a file; `ghosthand config open [--json]` creates the default template if absent and launches an external editor (`VISUAL`/`EDITOR`, or Windows default / `notepad.exe` fallback, macOS `open -t`, Linux `xdg-open`). `install` and `config open` refuse to use a config directory that is a symlink or a Windows directory junction. The path a running daemon actually uses is the `config` value shown by `ghosthand daemon status`.

```toml
enable_sudo = false                      # disabled globally; set true to allow `ghosthand sudo` for every project
# sudo_projects = ["D:/work/my-app"]     # or enable only for specific project roots
idle_timeout_seconds = 1200              # daemon auto-exit after this many idle seconds
```

How `sudo` is enabled:

- Only when `enable_sudo = true` or the project's canonical root matches `sudo_projects`.
- ghosthand provides no command-line flag, environment variable switch, or project setting that enables `sudo`; the policy is read only from the user-level `config.toml`.
- The location of `config.toml` follows `APPDATA` (`XDG_CONFIG_HOME` on POSIX) as seen when the daemon starts. A program running as the same user can edit that file or start a daemon pointed at another location, so this policy does not defend against malicious programs under the same user account.
- However it is enabled, every elevation still requires approval in the desktop window.

### Version & Self-Update

- `ghosthand -V` / `ghosthand --version [--json]`: fast version check (no subprocess, network, or daemon startup).
- `ghosthand version [--json]`: version, Git commit, build date, Go version and platform, executable path, and the running daemon's status.
- `ghosthand update --check [--json]`: queries the latest GitHub release and reports `up_to_date` or `update_available` without downloading it, stopping the daemon, or touching Skills.
- `ghosthand update [--with-skill | --no-skill] [--force] [--json]` replaces the running executable with the latest release:
  1. Downloads the archive for this system over HTTPS from GitHub and verifies it against `SHA256SUMS`.
  2. Runs `--version` on the new binary as a smoke test.
  3. Stops an idle daemon and keeps it from restarting (`DAEMON_BUSY` if requests are in flight).
  4. Replaces the executable atomically. A failure up to this point leaves the old binary in place.
  5. Updates an installed, unmodified global Skill. A locally modified Skill is kept with a warning unless `--force` is passed; `--with-skill` installs a missing one, and `--no-skill` skips this step.
- Limits of the checksum: `SHA256SUMS` comes from the same release as the archive. It detects a damaged download but does not prove who published it.
- Platforms: prebuilt binaries exist for Windows x64 and for Linux and macOS x64/arm64. On others, `update` reports `UPDATE_UNSUPPORTED`; build from source instead.
- Executable location: if the path of the running executable is a symlink or not a regular file, `update` reports `UPDATE_FAILED`; run `ghosthand update` from its real location.

## WSL Mode Boundaries

- Default `root` user: if the distro defaults to `root` and `WSL_USER` is omitted, regular tools already run as `root`.
- Windows interop & `/mnt/*`: `search`, timeout cleanup, and background jobs strip `9p`/`drvfs` mounts from `PATH`; `exec` keeps the distro default `PATH`.
- DrvFs atomic writes: on `/mnt/*` filesystems lacking both hard links and `renameat2(RENAME_NOREPLACE)`, new/`create_only` writes fail strictly with `ATOMIC_UNSUPPORTED` rather than clobbering.
- WSL2 idle shutdown: background jobs terminate (reporting `lost`) if WSL2 shuts down due to idle timeout or `wsl --shutdown`. Stopping the daemon never invokes `wsl --shutdown`/`--terminate`.

## Privilege Escalation (`sudo`) Details

- Unattended recurring tasks: configure narrow `NOPASSWD` sudoers rules for dedicated wrapper scripts on the host and invoke `sudo -n` via `exec`.
- One-time root commands (`ghosthand sudo`): require an interactive Windows desktop (otherwise `APPROVAL_UNAVAILABLE`) and must be enabled in `config.toml`; see [Local Daemon & `config.toml`](#local-daemon--configtoml). The Agent submits an absolute-path `argv` array.
- Approval window: a native Windows dialog, run as a separate `ghosthand __sudo-prompt` process. It shows the real target (`user@host:port` or `wsl:<user>@<distro>`), `cwd`, the timeout, and all arguments. The command area scrolls and switches between `Parsed` (the shell-quoted command) and `Raw JSON` (the whole request). Control, bidirectional, and zero-width characters are shown escaped. The window stays on top without stealing keyboard focus and flashes its taskbar button while unfocused.
- Appearance: follows the light, dark, or high contrast theme of Windows apps. Set `GHOSTHAND_PROMPT_THEME=light` or `dark` before the daemon starts to force one; it only affects the look.
- Password field: masked by default; `Show` reveals the text.
- Enter key: when a password is required, Enter approves, but cancels if Cancel has the focus, and only presses the button if `Parsed`, `Raw JSON`, or `Show` has it. When none is required, Cancel has the initial focus and Enter never approves; click the button instead.
- Approval messages: in text mode, `stderr` prints `[ghosthand] waiting for Windows sudo approval (timeout 120s)...` when the dialog opens and `[ghosthand] sudo approved; running remote command...` once approved; `--json` mode omits these messages and keeps `stderr` pure JSON.
- Progress of a running command: output is returned when the command ends. Until then, text mode prints a line such as `[ghosthand] sudo running 35s, 12.3 KiB output; last: Get:12 http://...` to `stderr`, 5 seconds after the command was released and then at doubling intervals of up to 30 seconds. Shorter commands print nothing extra, and `--json` mode never does.
  - `last` is the latest complete line after redaction, cut to 200 characters. It can lag behind by a line or two, because the redaction has to look ahead.
  - `no output yet` or `no output for 22s` does not mean that the command hangs: many programs buffer their output when it does not go to a terminal.
- Non-root users: uses `/usr/bin/sudo -k -S` with a per-call random prompt token and `/bin/sh` release gate (verified on Ubuntu 22.04 with `!use_pty`, single-password `pam_unix`, and no sudo lecture; MFA/PTY prompts are unsupported).
- WSL default `root` (`uid=0`): still requires manual click approval in the Windows window (no password field), then runs directly through the `/bin/sh` release gate.
- Uncertain outcomes: on `process_state=unknown`, timeout, or cancellation, inspect remote state read-only before retrying.

## Error Codes

Errors carry `error_code`, `message`, and `details`:

- Config & connection: `CONFIG_MISSING`, `CONFIG_INVALID`, `CONNECTION_FAILED`, `AUTH_FAILED`, `HOST_KEY_FAILED`
- Paths & files: `INVALID_ARGUMENT`, `PATH_OUTSIDE_ROOT`, `PATH_NOT_FOUND`, `NOT_A_DIRECTORY`, `IS_A_DIRECTORY`, `FILE_TOO_LARGE`, `PERMISSION_DENIED`, `BINARY_FILE`, `NON_UTF8_FILE`, `SHA256_CONFLICT`, `TARGET_EXISTS`, `PATCH_MATCH_FAILED`, `ATOMIC_UNSUPPORTED`, `IO_ERROR`
- Execution & jobs: `TIMEOUT`, `EXEC_START_FAILED`, `COMMAND_BLOCKED`, `SEARCH_BACKEND_MISSING`, `SEARCH_FAILED`, `OUTPUT_NOT_FOUND`, `JOB_NOT_FOUND`, `JOB_UNAVAILABLE`
- Privilege escalation: `SUDO_DISABLED`, `SUDO_BUSY`, `SUDO_NOT_STARTED`, `APPROVAL_CANCELLED`, `APPROVAL_TIMEOUT`, `APPROVAL_UNAVAILABLE`
- Local daemon: `AUTH_FAILED`, `INVALID_REQUEST`, `INTERNAL_ERROR`, `DAEMON_BUSY`, `DAEMON_STOPPING`, `DAEMON_NOT_RUNNING`, `DAEMON_START_FAILED`, `DAEMON_STOP_TIMEOUT`, `DAEMON_CONNECTION_LOST`, `DAEMON_ERROR`
- Installation & Skills: `INSTALL_FAILED`, `CONFIG_OPEN_FAILED`, `SKILL_CONFLICT`, `SKILL_SYMLINK`, `SKILL_IO_ERROR`
- Updates: `UPDATE_CHECK_FAILED`, `UPDATE_FETCH_FAILED`, `UPDATE_VERIFY_FAILED`, `UPDATE_UNSUPPORTED`, `UPDATE_TIMEOUT`, `UPDATE_FAILED`
