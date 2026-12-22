---
name: ghosthand
description: 通过 ghosthand CLI 操作远端 SSH 主机或本机 WSL 目标。当工作目录或上级存在 .ghosthand.env，或 AGENTS.md 说明使用 ghosthand 时启用，支持远端工作区（remote-workspace）与本地开发远端运维（ops-target），用于探测、浏览、搜索、读写、补丁、同步传输、命令执行、后台任务与审批提权。
---

# Ghosthand 远端项目速查

## 定位与路径
- 首次操作先跑 `ghosthand info`（跨目录用 `-C <dir>`，显式指定配置文件用 `--env-file <path>`，两者互斥）核对 `target`、`mode`、`root`、`is_root` 与可写性：
  - `remote-workspace`（默认）：源码与运行环境位于远端 Linux / WSL 的 `REMOTE_PROJECT_ROOT`，勿在本地查找或修改源码。
  - `ops-target`（`.ghosthand.env` 设 `GHOSTHAND_MODE=ops-target`）：本地即源码仓库，远端仅作部署运维目标。
- 远端路径用相对 `REMOTE_PROJECT_ROOT` 或显式绝对 POSIX 路径（启用白名单时项目内用相对路径，绝对路径须命中白名单）；`--env-file`/`--from-file`/`--edits-file`/`--input-file`/`push`/`pull`/`sync` 的相对本地路径按当前工作目录解析。
- 首次调用自动拉起后台 Daemon 复用会话（CLI Daemon 忽略调用方进程环境变量；受限沙箱每次回收子进程时，可在外部终端预跑 `ghosthand daemon start`）。

## 高频命令速查
```shell
ghosthand info
ghosthand stat <path> [--no-sha256] [--json]
ghosthand ls [path]
ghosthand search "literal" [sub_path...] [-E] [-i] [-g "*.py" -g "!tests/**"]
ghosthand search -e "--flag" src app.py
ghosthand read src/app.py -n --start-line 1 [--max-chars 50000]
ghosthand read src/a.py src/b.py --max-chars 50000
ghosthand read logs/app.log --tail-lines 200 [--max-chars 50000]
ghosthand patch src/app.py --sha256 <sha256> --old "old" --new "new"
ghosthand patch src/app.py --sha256 <sha256> --old "DEBUG = True" --delete
ghosthand patch src/app.py --sha256 <sha256> --unified --stdin
ghosthand write docs/new.md --create-only --from-file ./new.md
ghosthand pull <remote_path> [local_path] [--force] [--progress | --no-progress]
ghosthand push <local_path> <remote_path> [--sha256 <sha256> | --create-only | --force] [--mode 0644] [--progress | --no-progress]
ghosthand sync <local_dir> <remote_dir> [--delete] [--dry-run] [--exclude GLOB]... [--chown USER:GROUP] [--mode 0644] [--concurrency 4] [--progress | --no-progress]
ghosthand exec --cwd . --timeout 120 [--max-output-chars 8000] [--merge-stderr] -- pytest -q
ghosthand exec --shell -- ls -la '|' head -n 5
ghosthand exec --input-stdin -- python3 -c "import sys; print(len(sys.stdin.read()))"
ghosthand output <output_id> [--stream stderr] --omitted-only [--offset <next_offset>]
ghosthand job start -- make build
ghosthand job status <job_id> --tail-lines 50
ghosthand job list --state all
ghosthand job prune --keep 20
```

## 核心规则与红线
- **先探查再改**：改文件前先 `read`/`stat` 取 `sha256`（批量用 `read f1 f2`，`--tail-lines` 无哈希）；`push` 默认覆盖常规文件（新建优先 `--create-only`，更新优先 `--sha256`），`pull` 未传 `--force` 拒绝覆盖本地文件。
- **目录同步与权限**：`sync` 不遵循 `.gitignore` 且扫描隐藏文件，执行前先 `--dry-run --json` 核对完整清单，慎用 `--delete`。新建文件默认 `0644`（Windows 端 `sync` 亦默认 `0644`，需可执行须传 `--mode 0755`）；进度默认输出到 `stderr`（`--json`/`--no-progress` 静默）。
- **截断续读**：默认单次预算 `12000` 字符（由 `SSH_MAX_OUTPUT_CHARS` 控制；分页默认 `min(8000, SSH_MAX_OUTPUT_CHARS)`）；`exec --max-output-chars`、`read --max-chars`、`output --length`、`job status --length` 按次显式传参均可缩小或放宽至 `max(SSH_MAX_OUTPUT_CHARS, 200000)`（超限则钳制并显式提示）；`exec` 截断时按首行句柄用 `ghosthand output <id> [--stream stderr] --omitted-only` 续读。
- **`exec` 与 `patch` 边界**：`exec` 所有选项须写在远端命令（及 `--`）之前；`--stdin`/`--stdin-b64`/`--command-b64`/`--from-file` 传命令，`--input`/`--input-stdin`/`--input-stdin-b64`/`--input-file` 传标准输入；多词默认按 argv 引用（拼远端语句加 `--shell`）。手写 `patch --unified` 推荐用简写 `@@` 头，且仅适用于远端 LF 文件（`eol=crlf` 请用 JSON 或 `--old-b64`/`--new-b64`）。
- **安全红线**：严禁读取、回显、记录或提交 `.ghosthand.env`、`.env`、私钥与口令，亦勿让后台 `job` 输出密钥；`ghosthand sudo -- /abs/path args...` 走 Windows 桌面审批，绝不传密码；遇超时、断线或 `process_state=unknown` 先只读核查，禁止自动重试写入、`push`、`sync`、`job start` 或提权。

## Windows PowerShell 分层传参
- **纯 ASCII 或 PowerShell 7（`pwsh`）**：含 `$`、`{{...}}`、引号或 `|` 的命令不要裸写在本地命令行（防 PS 提前展开/截断管道），直接用单引号 here-string 走 `--stdin`（`exec` 与 `patch --unified` 自动去 BOM 并转 LF）：
```powershell
@'
docker inspect -f '{{.State.Status}}' app | awk '{print $1}'
'@ | ghosthand exec --stdin --timeout 120

@'
@@
 context
-old line
+new line
'@ | ghosthand patch src/app.py --sha256 $sha --unified --stdin
```
- **Windows PowerShell 5.1 非 ASCII，或 `write` / `exec --input-*` 需精确 LF 与尾换行**（注意 `write --stdin` 会保留 PS 的 CRLF 与尾换行）：优先 `--stdin-b64`、`--old-b64`/`--new-b64`、`--command-b64` 或 `--from-file`/`--edits-file`/`--input-file`：
```powershell
$b64 = { param($s) [Convert]::ToBase64String([Text.Encoding]::UTF8.GetBytes($s)) }
(& $b64 "中文第一行`n第二行") | ghosthand write docs/note.md --sha256 $sha --stdin-b64
(& $b64 "中文输入`n") | ghosthand exec --input-stdin-b64 -- python3 -
ghosthand patch src/app.py --sha256 $sha --old-b64 (& $b64 "旧文本") --new-b64 (& $b64 "新文本")
```

## 进阶参考
覆盖/编码/上限/退出码/CLI-MCP 差异对照表、白名单、批量 `read`、缓存落盘与 `sudo` 细则详见同目录 `REFERENCE.md` 或 `ghosthand <command> --help`。
