# ghosthand 参考文档

[English](reference.md) | 简体中文 · [返回 README](../README.zh-CN.md)

本文汇总完整环境变量、路径与安全边界、本地 Daemon 与更新机制、WSL/sudo 细节以及 MCP Server 工具契约。面向 AI Agent 的日常命令速查与 PowerShell 分层传参范式，请查阅内置 [Agent Skill](../ghosthand/templates/skill/SKILL.md) 及同目录 [Skill 进阶参考](../ghosthand/templates/skill/REFERENCE.md)，或执行 `ghosthand <command> --help`。

## 配置参考

### 发现规则与优先级

CLI 与 MCP Server 默认从当前目录（或 CLI `-C <目录>`）向上查找 `.ghosthand.env` 确定项目根目录（找不到时回退到起始目录）。

- MCP Server 优先级：非空进程环境变量 > `.ghosthand.env` > `.env`（`.ghosthand.env` 中赋空值可清空 `.env` 同名键；按字面量读取，不做变量插值）。
- CLI Daemon：忽略调用方进程环境变量，只读取 dotenv 配置文件：
  - `-C <dir>` / `--project-dir <dir>`（默认 `.`）：必须指向**已存在的本地目录**（不存在或指向普通文件时直接报 `INVALID_ARGUMENT`，不会静默向上匹配父目录）；从该目录向上查找 `.ghosthand.env`，并在项目根目录回退读取 `.env`。
  - `--env-file <path>`（与 `-C`/`--project-dir` 互斥，适用于所有项目子命令）：相对路径按调用方当前工作目录解析，**仅读取该单一 UTF-8 文件**（绝不合并 `.ghosthand.env` 或 `.env`），在 Daemon 中按文件路径独立池化会话与输出缓存（同一目录下多个配置文件互不干扰），文件修改后自动热重载，且符号链接会先解析至真实目标文件的父目录再校验 `sudo_projects`。

切勿将 `.ghosthand.env`、`.env` 或自定义目标 env 文件提交到 Git；自定义 env 文件应加入 `.gitignore` 或存放在仓库外目录。

### 环境变量一览

| 变量名 | 必填 | 默认值 | 说明 |
| --- | --- | --- | --- |
| `SSH_HOST` | 三选一 | - | SSH 主机名或 IP（与 `SSH_HOST_ALIAS`、`WSL_DISTRO` 互斥） |
| `SSH_HOST_ALIAS` | 三选一 | - | 本机 `~/.ssh/config` 目标别名（与 `SSH_HOST`、`WSL_DISTRO` 互斥） |
| `WSL_DISTRO` | 三选一 | - | 本地 WSL 发行版名或 `*`（默认发行版）；与 `SSH_HOST`、`SSH_HOST_ALIAS`、`SSH_USER` 互斥 |
| `WSL_USER` | 否 | 发行版默认 | WSL Linux 用户名（仅与 `WSL_DISTRO` 配合使用） |
| `SSH_USER` | SSH 直连 | 别名 `User` / 本机用户 | SSH 登录用户（WSL 模式禁止设置，改用 `WSL_USER`） |
| `REMOTE_PROJECT_ROOT` | 是 | - | 目标 Linux POSIX 绝对路径（如 `/srv/project`；不可填 `D:\...` 或 `\\wsl.localhost\...`） |
| `GHOSTHAND_MODE` | 否 | `remote-workspace` | 项目工作模式（忽略大小写）：`remote-workspace`（源码与运行环境位于远端/WSL，本地仅作控制目录）或 `ops-target`（本地为源码仓库，远端/WSL 仅作部署与运维目标），通过 `ghosthand info` / `ssh_info` 的 `mode` 字段输出 |
| `SSH_PORT` | 否 | `22` / 别名 `Port` | SSH 端口 1–65535；在 `SSH_HOST_ALIAS` 模式下未设置时优先继承 `~/.ssh/config` 的 `Port`，无配置才回退 `22`（WSL 模式忽略） |
| `SSH_KNOWN_HOSTS` | 否 | `~/.ssh/known_hosts` | 严格校验的 OpenSSH 公钥文件（WSL 模式忽略） |
| `SSH_KEY_PATH` | 否 | - | 私钥路径；省略则使用 AsyncSSH 默认密钥与 agent（WSL 模式忽略） |
| `SSH_KEY_PASSPHRASE` | 否 | - | 私钥口令（WSL 模式忽略且不载入内存） |
| `SSH_PASSWORD` | 否 | - | 仅用于 SSH 登录，绝不传给 `sudo`（WSL 模式忽略且不载入内存） |
| `SSH_KEEPALIVE_INTERVAL` | 否 | `30` | SSH 心跳秒数（WSL 模式忽略） |
| `SSH_MAX_CONCURRENT_EXEC` | 否 | `4` | 最大并发前台执行数 |
| `SSH_COMMAND_BLACKLIST` | 否 | `[]` | Python 正则 JSON 数组，在打开会话前拦截 `ssh_exec`/`ssh_job_start`（`COMMAND_BLOCKED`；防误操作而非沙箱） |
| `SSH_RESTRICT_TO_ROOT` | 否 | `0`（`false`） | 布尔值（`1/true/yes/on`）；启用后文件工具与 `--cwd` 将项目内访问限制为相对 `REMOTE_PROJECT_ROOT` 的路径，显式绝对路径仅允许命中已配置白名单（`SSH_READONLY_ROOTS` / `SSH_WRITABLE_ROOTS`）。此限制仅校验工具路径与起始 `cwd`，不对已执行命令内部的文件访问构成沙箱 |
| `SSH_READONLY_ROOTS` | 否 | `[]` | 可选的无 `..` 绝对 POSIX 路径 JSON 数组（如 `'["/var/log", "/etc/nginx"]'`）。只读路径白名单（`stat`、`ls`、`read`、`search`、`pull`）；配置非空数组会自动开启白名单限制（不可与 `SSH_RESTRICT_TO_ROOT=0` 同时设置） |
| `SSH_WRITABLE_ROOTS` | 否 | `[]` | 可选的无 `..` 绝对 POSIX 路径 JSON 数组（如 `'["/etc/caddy", "/etc/systemd/system"]'`）。可读写与 `--cwd` 路径白名单（`stat`、`ls`、`read`、`search`、`pull`、`write`、`patch`、`push`、`sync` 与 `--cwd`）；自动包含只读权限（无需重复写入 `SSH_READONLY_ROOTS`）并开启白名单限制（不可与 `SSH_RESTRICT_TO_ROOT=0` 同时设置） |
| `SSH_MAX_OUTPUT_CHARS` | 否 | `12000` | 默认单次输出与分页预算（`ssh_exec`/`exec` 单流默认预览预算、`output`/`job status` 默认分页预算 `min(8000, SSH_MAX_OUTPUT_CHARS)`、单文件与批量 `read` 默认字符预算）。按次显式参数（`exec --max-output-chars`、`read --max-chars`、`output --length`、`job status --length`）可缩小或放宽至 `max(SSH_MAX_OUTPUT_CHARS, 200000)`，超限时钳制并显式提示；若 Agent 宿主在低于 12KB 时二次截断工具输出，可调低此值（如 `6000`–`8000`） |
| `SSH_TARGET_NAME` | 否 | 自动生成 | 常规响应中的目标展示标签（不会覆盖 `ssh_sudo_exec` 审批窗显示的真实目标） |
| `SSH_MCP_COMPAT_FULL_CONTENT` | 否 | `true` | 默认在 `content` 文本中也输出完整 JSON 以兼容只读取 `content` 的客户端；设为 `0`/`false` 可切回单行摘要 |
| `SSH_MCP_LOG_LEVEL` | 否 | `INFO` | 仅 MCP 启动进程环境变量生效（`server.py` 启动时读取，dotenv 无效）：写往 `stderr` 的日志级别（`DEBUG` 会记录完整命令与搜索词） |
| `SSH_MCP_ENABLE_SUDO` | 否 | 关闭 | 仅 MCP 模式：在可信 MCP 客户端进程环境设 `1` 生效（dotenv 无法启用；CLI 改用 `config.toml`） |

### SSH 别名与 ProxyJump 支持

AsyncSSH 2.25.0 默认禁用主机密钥验证和用户认证中的 RSA/SHA-1 签名（`ssh-rsa`）。如果跳板机或目标机仅支持 SHA-1，请升级其 SSH 服务以支持 RSA/SHA-2 或 Ed25519。使用 RSA/SHA-2 时可继续使用原有 RSA 密钥。

使用 `SSH_HOST_ALIAS=<alias>` 替代 `SSH_HOST` 时，会读取受信任的本机 `~/.ssh/config`：

- 支持指令：`Host`、`HostName`、`Port`、`User`、`IdentityFile`、`Include` 以及目标主机上的逗号分隔 `ProxyJump`。
- 拒绝指令：`Match`、`ProxyCommand` 与嵌套跳板链。
- 主机公钥校验：需将每一跳与目标主机公钥核验指纹后加入 `SSH_KNOWN_HOSTS`（非 22 端口使用 `[host]:port`）。

## 路径策略、文件操作与输出行为

### 路径策略

- 相对路径：POSIX 相对路径基于 `REMOTE_PROJECT_ROOT` 解析，阻止 `..` 与符号链接越界。
- 绝对路径：默认允许在 `stat`、`ls`、`read`、`search`、`pull`、`write`、`patch`、`push`、`sync` 与 `--cwd` 中使用不含 `..`、`\`、`\0` 的显式绝对 POSIX 路径，受远端 Linux 用户系统权限约束。
- 白名单限制：启用 `SSH_RESTRICT_TO_ROOT=1` 或配置非空 `SSH_READONLY_ROOTS` / `SSH_WRITABLE_ROOTS` 后，项目内文件应使用相对路径，显式绝对路径必须命中该操作对应白名单的规范化根目录（即使绝对路径指向 `REMOTE_PROJECT_ROOT` 内部也需匹配白名单）。
- 限制范围：白名单仅限制文件工具路径与命令起始 `--cwd`，不限制命令内部自身的文件访问，访问边界仍由远端 Linux 用户权限决定。
- 返回路径：`ls` 与 `search` 在项目内返回相对路径，在查询显式绝对路径或白名单目录时返回绝对 POSIX 路径。
- 报错路径：前置校验错误在建连前以规范化 `REMOTE_PROJECT_ROOT` 或规范化绝对路径格式化 `details["path"]`，建连后更新为远端 `realpath`。

### 读取与搜索

- 元数据探测：`ghosthand stat <path> [--no-sha256] [--json]`（MCP `ssh_stat(rel_path, include_sha256=True)`）轻量探测远端路径存在性、类型、大小、权限、数字与解析后的属主/属组（`uid`/`gid`、`user`/`group`，CLI 展示为 `uid=995(user) gid=994(group)`，SSH 按会话缓存并与哈希合并探测，WSL 进程内解析）、修改时间及常规文件可选 `sha256`，无需将文件内容读入输出预算。
- 单文件 `read`：默认读取 200 行窗口（`--end-line` 可选），非 LF 文件标注 `eol=crlf`/`mixed`；严格要求 32 MiB 以内无 NUL 的 UTF-8 文本（否则报 `FILE_TOO_LARGE`、`BINARY_FILE`、`NON_UTF8_FILE`、`IS_A_DIRECTORY`）。
- 读取预算：单文件、批量与尾部模式均支持 `--max-chars N`（`>= 100`，默认 `SSH_MAX_OUTPUT_CHARS`），按次可缩小或放宽至 `max(SSH_MAX_OUTPUT_CHARS, 200000)`，钳制时通过 `max_chars_clamped_from` 与文本头显式提示。
- 批量 `read`：`ghosthand read <path...> [--start-line N] [--end-line M] [-n] [--max-chars N]`（MCP `ssh_read_files(files, max_chars=None)`，支持 1–20 个含 `path` 及可选 `start_line`/`end_line` 的对象）按请求顺序共享总字符预算，一次返回多个文件片段及各自全文件 `sha256`。
- 批量错误隔离：非法批量参数整批报 `INVALID_ARGUMENT` / `PATH_OUTSIDE_ROOT`；运行时单个文件读取报错仅记录在 `files[].ok=false` / `error_code` / `message` 与顶层 `failed` 中（MCP 顶层 `isError=False`；CLI 在 `stdout` 输出全部条目并在 `failed > 0` 时退出码 1）。
- 批量截断：命中共享预算时按行边界对齐（仅首行超出预算时回退按字符切分），受影响条目置 `budget_exhausted=True` 并保留 `sha256` 元数据。
- 尾部模式：`--tail-lines`（1–100,000，反向扫描最多 4 MiB）或 `--tail-bytes`（1–4 MiB）仅限单文件，两者互斥且不可与 `--start-line`/`--end-line`/`-n` 共用。以偏移读取绕过 32 MiB 全量限制，容错 UTF-8 解码（跳过偏移边界截断续字节，仍拒绝 `BINARY_FILE`），超预算截断时优先保留最新末尾内容。
- 尾部返回字段：`mode="tail"`、`file_size`、`byte_offset`、`bytes_read`、`lines_returned`、`max_chars` 与 `sha256=None`（文本输出为 `sha256=none`，不可用于 `patch`）。
- `search` 参数：CLI 可传多个位置路径（如 `ghosthand search "pattern" src app.py`），MCP/Daemon 使用 `paths` 列表（与非默认 `sub_path` 互斥）；以 `-` 开头的模式用 `-e`/`--pattern` 或 `--` 传入。
- `search` 后端：优先 `rg`，回退 `git grep`，并在同一条远端命令内自动探测旧版本支持的参数（无额外 SSH 往返），二者均遵循忽略规则；两者均缺失时回退第三级 `grep`（兼容 GNU 与 BusyBox `grep`/`awk`，不遵循 `.gitignore`，传入 `-g`/`--glob`（MCP `globs`）时报 `SEARCH_BACKEND_MISSING`）。

### 写入与补丁

- 原子写入：`write`、`patch`、`push`、`sync` 均要求常规文件、拒绝目标符号链接，经同目录 `0o600` 临时文件原子重命名提交。
- 权限与属主：新建远端文件默认权限为 `0644`；覆盖已有常规文件时尽量保留原 `uid`/`gid` 与原权限。`push` 与 `sync` 支持用 `--mode 0644` 显式指定八进制权限；`sync` 的可执行位规则见[传输与同步](#传输与同步)。
- 覆盖保护：`patch` 强制要求传入目标文件当前 `sha256`（`--sha256` / `expected_sha256`）；`write` 默认允许覆盖，传入 `--sha256`（`expected_sha256`）或 `--create-only`（`create_only`）时启用并发/防覆盖保护；`push` 默认覆盖远端常规文件，支持 `--sha256`、`--create-only` 或仅用于显式标明默认行为的 `--force`（三者互斥）。
- `patch` 匹配：拒绝二进制/超大文件，`PATCH_MATCH_FAILED` 报告实际命中次数及行尾不匹配。
- `patch` 单处编辑：`--old`/`--old-b64` 搭配 `--new`/`--new-b64`/`--delete`，可自由组合；`*-b64` 传递精确 UTF-8 字节。
- `patch --unified`：搭配 `--stdin`、`--stdin-b64` 或 `--edits-file` 传入单文件多 hunk unified diff，自动将输入 CRLF 规范为 LF，仅适用于远端 LF 文件；修改远端 `eol=crlf` 文件请使用 JSON 编辑数组或 `--old-b64`/`--new-b64`。

```powershell
# 纯 ASCII 或 PowerShell 7（pwsh）可直接走 --stdin（PS 5.1 非 ASCII 再用 --stdin-b64）
@'
@@
 context
-old line
+new line
'@ | ghosthand patch src/app.py --sha256 $sha --unified --stdin
```

- 以 `-` 开头的参数值：`--old`、`--new`、`--content`、`-e`/`--pattern`、`-g`/`--glob` 与 `--input` 可直接传递普通的 `-foo` 值；若值恰好是 `--` 或与该子命令的已知选项同名（如 `search -e -i`），须写成 `=` 形式（`-e=-i`）。

### 传输与同步

- 适用范围：`pull`、`push`、`sync` 仅限 CLI/Daemon（MCP 保持纯远端操作），在 SSH 和 WSL（`wsl_fs.py`）下均支持任意二进制或大文件的流式传输与 SHA-256 校验。
- 大文件加速：SSH `pull`/`push` 大文件自动启用 6 路 SFTP 偏移滑动窗口流水线，改善高延迟链路吞吐。
- `pull`：下载到本地磁盘时不保留远端 `uid`/`gid` 与权限；省略 `local_path` 或传入目录时按远端文件名保存；未传 `--force` 拒绝覆盖本地已有文件。
- `sync` 用法：`ghosthand sync <local_dir> <remote_dir> [--delete] [--dry-run] [--exclude GLOB]... [--chown USER:GROUP] [--mode 0644] [--concurrency 4] [--progress | --no-progress]`，单向增量同步本地目录到远端。
- `sync` 扫描范围：不遵循 `.gitignore`，会包含隐藏文件，也不会自动排除 `.ghosthand.env` 等敏感文件（用 `--exclude` 排除）；本地符号链接与目录联接会跳过并计入 `skipped_symlinks`。
- `sync` 预览：执行前先用 `--dry-run --json` 核对完整清单（文本输出最多列出 20 条变更），`--dry-run` 支持断连取消；`--delete` 会删除本地不存在的远端文件，命中 `--exclude` 的远端内容保留。
- `sync` 可执行位：未传 `--mode` 时，Linux/macOS 端新建文件保留本地可执行位为 `0755`；Windows 端无法识别可执行位，新建文件一律为 `0644`，需可执行时传 `--mode 0755`。
- `sync` 阶段顺序：严格保证 `created -> updated -> deleted` 三阶段（仅大小写碰撞旧文件在 `--delete` 下前置移除），并通过 `deleted_dirs` 报告计划或实际移除的空目录（文本模式下非空时输出 `deleted_dirs=N` 与 `- <dir>/`）。
- `sync` 传输方式：多文件 SSH 优先走单通道远端流式接收器（`dir_fd` 锚定、提交前 `fchown`/`fchmod`），回退有界并发 SFTP（`--concurrency 1..16`，默认 `4`）；`--json` 返回 `transfer_mode`（`stream`/`sftp`/`none`）。
- 传输进度：进度心跳与摘要统一采用自适应 IEC 二进制单位（`B`/`KiB`/`MiB`/`GiB`）向 `stderr` 节流输出，默认在耗时达到 2 秒或大小达到 5 MiB 时显示；`--progress` 强制显示，`--no-progress` 与 `--json` 保持静默。

### 命令执行与标准输入

- 执行 Shell：`exec` 与 `job start` 均优先通过远端 POSIX 兼容登录 Shell（`$SHELL` 为可执行 `bash`/`zsh`/`dash`/`sh`/`ksh` 等时启用，否则回退 `/bin/sh`）执行命令。
- 命令来源：`--stdin`/`--stdin-b64`/`--command-b64`/`--from-file` 仅用于传入 Shell 命令本身。
- 标准输入数据：`exec` 可通过 `--input`、`--input-stdin`、`--input-stdin-b64` 或 `--input-file`（MCP 为 `stdin`）向远端命令传入独立 UTF-8 数据；`--input-stdin`/`--input-stdin-b64` 不可与 `--stdin`/`--stdin-b64` 同用。
- PowerShell 直接管道：纯 ASCII 复杂命令（含 `$`、`{{...}}`、混合引号、`awk`/`jq` 或管道 `|`）与 unified diff，以及 PowerShell 7（`pwsh`，默认 UTF-8 无 BOM）的内容，可直接用 here-string 走 `--stdin`，无需 Base64；CLI 自动去 BOM 并将命令与 `--unified` diff 的 CRLF 转为 LF。
- PowerShell 精确字节：仅在 Windows PowerShell 5.1（`powershell.exe`）传非 ASCII 内容，或 `write` / `exec --input-*` 需要精确字节时，使用 `--stdin-b64`、`--command-b64`、`--input-stdin-b64`，或 `--from-file`、`--input-file`。
- 合并输出：默认分离 stdout/stderr（`--json` 下同样分离）；向 `exec` 传 `--merge-stderr`（或 MCP `ssh_exec` 传 `merge_stderr=True`）可在 PGID 握手后于远端按时间顺序合并 `stderr` 到 `stdout`（`2>&1`）。

### 输出、分页与退出码

- 文本输出：CLI 默认输出清爽文本，先刷新 `stdout` 再输出 `stderr`；Windows 下两者均按原始远端 LF 输出（不做 `\r\n` 转换，也不会产生 `\r\r\n`）。
- JSON 输出：`--json` 按当前输出流编码输出结构化 JSON（流支持时保留 UTF-8 字符，仅对不可编码字符做合法 JSON 转义）；`argparse` 参数语法错误仍按标准用法文本输出。
- `exec` 截断标记：仅在发生截断时于 `stdout` 前首行输出 `[truncated ... output_id=...]` 并在底部保留 `[exit_code=...]`；未截断且 `exit_code=0` 时保持纯原始 `stdout`；未截断但 `--max-output-chars` 被钳制时，在 `stderr` 输出一行钳制提示而不污染 `stdout`。
- 分页头：`output` 与 `job status` 均在正文前首行输出 `# ...` 分页/状态头并在底部保留 `[...]`（`--length` 被钳制时在头尾同步标注），避免外层终端尾部截断丢失 `output_id`、`next_offset` 或 `state`。
- 行边界对齐：截断后的 `exec` 输出与 `output`/`job status` 分页（含 `job status --tail-lines`）均按行边界对齐，仅当单行超预算时回退字符偏移；`job status` 同时对齐独立 `\r`，除 `length=1` 直接落在 `\r\n` 上外绝不拆分 CRLF。
- 续读省略段：`output --omitted-only` 仅分页读取中间省略段（`stdout_omitted_offset..stdout_omitted_end`），不重复已显示的头尾。
- 按次预算：`exec --max-output-chars` 默认 `SSH_MAX_OUTPUT_CHARS`，`output --length` 与 `job status --length` 默认 `min(8000, SSH_MAX_OUTPUT_CHARS)`；显式传参均可缩小或放宽至 `max(SSH_MAX_OUTPUT_CHARS, 200000)`，超限时钳制并显式提示。
- 输出缓存（`output_id`）：`exec` / `ssh_exec` 单流（`stdout`、`stderr`）最多缓存 200,000 个已完成去 ANSI、CR 折叠与凭据脱敏的字符，统一执行 8 条 FIFO 上限与 1 小时（3600 秒）TTL；`stdio` MCP 模式下为服务进程生命周期内的内存缓存。
- 缓存落盘：Daemon 模式下，缓存按规范化本地项目根目录（使用 `--env-file` 时按规范化配置文件路径）隔离存放于 `state_dir()/outputs/<project_hash>/<output_id>.json`（16 位十六进制 SHA-256 作用域哈希、POSIX `0o700` 目录、`0o600` 临时文件原子 `os.replace` 写入、通过 `lstat`/`O_NOFOLLOW` 拒绝符号链接，并自动清理过期条目与陈旧 `.tmp` 文件；磁盘写入失败时平稳降级为内存缓存）。
- 缓存可用性：`ghosthand output <output_id>` 在 Daemon 重启、`daemon reload`、空闲退出或 Windows Job Object 终止后依然可用；无后台 Daemon 运行时直接在当前进程读取本机磁盘缓存，无需拉起后台 Daemon 或重开 SSH/WSL 会话。
- 去噪与脱敏：`ssh_exec`、`ssh_sudo_exec`、`ssh_job_status` 与 `ssh_job_list` 自动移除 ANSI CSI/OSC 控制序列、折叠 CR 进度重绘（前台工具），并遮盖标准 PEM 私钥块及常见凭据赋值（`PASSWORD`、`SECRET`、`*_API_KEY`、`GITHUB_TOKEN`、`Bearer `）。
- 报错与退出码：报错以 `ERROR [<error_code>]: <message>`（或 `--json` 错误对象）输出到 `stderr` 并返回非零退出码；`exec`/`sudo` 透传远端退出码，脚本若需无歧义区分远端退出码与 ghosthand 自身报错应使用 `--json` 或 MCP。

### 后台任务

- 运行条件：`job start`（`ssh_job_start`）要求远端 Python 3.9+，直接读 `/proc` 而不依赖 `procps`；缺失或版本过低报 `JOB_UNAVAILABLE`。
- 记录与日志：存于远端 `~/.ghosthand-jobs/`（目录 `0700`、文件 `0600`），保留前 256 KiB 合并日志。远端保存的是原始输出，仅在返回时脱敏，请勿让后台任务打印密钥。
- 日志查看：`job status` 支持按 `--offset`/`--length` 分页，或用 `--tail-lines` 只看末尾（两种方式互斥）；`--tail-lines` 单次最多返回 `min(SSH_MAX_OUTPUT_CHARS, 16000)` 字符。
- 清理：`job prune` 默认保留最新 20 条已结束记录，绝不删除运行中任务。

## 本地 Daemon、安装、Skill 与升级机制

### 安装与 `ghosthand init` 行为

- `ghosthand install` 仅将 `.venv\Scripts\ghosthand.exe` 启动器（内部绑定 venv 解释器绝对路径）通过同目录临时文件 + `os.replace` 原子更新到 `%USERPROFILE%\.local\bin\ghosthand.exe`，在用户级 `PATH`（`HKCU\Environment`）缺少该目录时追加，并在用户级 `config.toml` 不存在时生成带注释的默认模板（`enable_sudo = false`，不覆盖已有文件）。不会将 `.venv\Scripts` 加入 `PATH`。Linux/macOS 下创建 `~/.local/bin/ghosthand` 软链。日常改源码即时生效，仅在移动仓库或重建 `.venv` 后需重新执行一次。
- `ghosthand uninstall` 会停止 Daemon 并删除启动器，不改动 `PATH`、`config.toml` 与已装 Skill。
- `ghosthand init` 默认管理 `.ghosthand.env` 与 `AGENTS.md` 并在缺少 `.gitignore` 时生成最小忽略文件，遇到已有目标文件时默认拒绝覆盖（传 `--force` 仅覆盖本次选中的普通目标文件，符号链接始终拒绝）；传 `--skip-existing` 保留已有的选中文件（或项目级 Skill）并仅补全缺失项。传 `--workspace-mode ops-target`（默认 `remote-workspace`）会在 `.ghosthand.env` 写入 `GHOSTHAND_MODE=ops-target` 并生成“本地开发源码 + 远端部署运维”版本的 `AGENTS.md`。传 `--no-agents` 可跳过生成与管理 `AGENTS.md`（`.gitignore` 生成与检查行为不变）；传 `--env-only` 仅生成与管理 `.ghosthand.env`，跳过 `AGENTS.md` 且不新建 `.gitignore`，但若目标目录已存在 `.gitignore` 仍会执行只读安全提醒（`--env-only` 与 `--with-skill` 互斥，可与 `--no-agents`、`--no-gitignore` 幂等组合）。传 `--with-skill` 同时写入项目级 Skill（`<目标目录>/.agents/skills/ghosthand/SKILL.md` 与 `REFERENCE.md`）。已有 `.gitignore` 绝不修改；传 `--no-gitignore` 同时跳过 `.gitignore` 创建与只读 `.ghosthand.env` 检查。

### Skill 管理机制

每个已安装的 Skill 由 `<skills_dir>/ghosthand/` 下的两个同级文件组成——精简高频速查 `SKILL.md` 与按需进阶参考 `REFERENCE.md`，均以复制方式落盘（不使用符号链接），并在各自文末附加自校验注释标记（`<!-- ghosthand-managed: sha256=... -->`，不改动 YAML frontmatter）：

- `ghosthand skill status` 同时校验两个托管文件（`--json` 下包含逐文件 `files` 状态表），汇总报告 `not_installed`、`up_to_date`、`outdated`、`modified`、`symlink` 或 `conflict`。
- 两个文件内容均与当前模板一致时幂等（`up_to_date`，并对未带标记的匹配副本自动补齐标记）。
- 未被本地修改的落后副本（`outdated`）——包括仅存在旧版单文件 `SKILL.md` 而缺少 `REFERENCE.md` 的历史安装——在 `skill install`、`install --with-skill`、`init --with-skill` 与 `update` 时均可免 `--force` 自动平滑升级（`SKILL.md` 或 `REFERENCE.md` 任一模板变化都会触发 `update` 自动同步；注：从旧版单文件版本首次运行 `ghosthand update` 跨版本升级时，该次进程内存仍运行旧版单文件同步逻辑，只会更新 `SKILL.md`，升级完成后再执行一次 `ghosthand skill install` 即可补齐 `REFERENCE.md`）。
- 只要 `SKILL.md` 或 `REFERENCE.md` 任一文件被本地修改（`modified`），默认拒绝覆盖，仅在传 `--force` 时覆盖。
- `ghosthand/`、`SKILL.md` 或 `REFERENCE.md` 为符号链接或路径类型冲突时一律拒绝。
- `ghosthand skill uninstall` 删除 `ghosthand/SKILL.md` 与由 ghosthand 托管的 `ghosthand/REFERENCE.md`，保留用户自建的未托管 `REFERENCE.md` 或其他自定义文件，仅在 `ghosthand/` 目录变空时顺带删除目录。

### 本地 Daemon 与 `config.toml`

- 首次调用 CLI（或幂等执行 `ghosthand daemon start [--json]`）时后台拉起 `python -m ghosthand.daemon`（Windows 下优先使用 `pythonw.exe`，不弹控制台窗口且保留交互式桌面以显示 sudo 审批弹窗）。Windows 后台启动会优先尝试附加 `CREATE_BREAKAWAY_FROM_JOB`，使 Daemon 可跨 Agent 单次工具调用保持常驻；若外层 Job Object 禁止脱离（`WinError 5`）则自动干净回退。在阻止 Job 脱离且每次命令结束即回收子进程的严格沙箱中，用户可在外部终端预启动持久 Daemon（`ghosthand daemon start` 或前台 `ghosthand daemon run`）以保持 SSH/WSL 会话常热。
- 监听 `127.0.0.1` 随机端口，状态目录 `%LOCALAPPDATA%\ghosthand\`（POSIX `state_dir()`：`$XDG_RUNTIME_DIR/ghosthand/` 或 `~/.cache/ghosthand/`；可用 `GHOSTHAND_STATE_DIR` 覆盖）存放 `daemon.json`（端口与随机 token）、单实例锁 `daemon.lock` 以及按项目隔离的 `outputs/<project_hash>/` 输出缓存。
- 会话按 `(project_root, env_file)` 独立缓存，`.ghosthand.env`/`.env`、显式 `--env-file`、`config.toml` 或 `~/.ssh/config` 变化时自动重建。配置变化或执行 `daemon reload` 后，新请求立即使用新会话，旧会话等其在途请求结束后再关闭；`daemon stop` 仍会强制收尾。
- Daemon 生命周期子命令（`ghosthand daemon <action> [--json]`）：`start` 幂等确保后台 Daemon 运行并返回状态；`status` 显示运行时长、空闲时长、版本、各会话连接状态（`--env-file` 会话同时展示 `env_file`）、`config.toml` 解析/校验报错，并在运行中 Daemon 与已安装代码版本/commit 不一致时提示重启；`reload` 先校验 `config.toml` 再重置会话池（保留磁盘上的 `output_id` 缓存）；`stop` 关闭后台 Daemon；`run` 在前台运行 Daemon。
- Daemon 空闲超过 `idle_timeout_seconds`（默认 1200 秒 / 20 分钟）后自动退出，请求进行中绝不退出。手动升级后执行 `ghosthand daemon stop`，下次调用即加载新代码。
- 用户级策略文件：`%APPDATA%\ghosthand\config.toml`（POSIX：`$XDG_CONFIG_HOME/ghosthand/config.toml` 或 `~/.config/ghosthand/config.toml`），未知键或非法取值统一报 `CONFIG_INVALID`。
- 查看与编辑：`ghosthand config path [--json]` 只读查看按当前环境解析后的真实落盘路径（含 Windows Store Python MSIX 虚拟化路径）；`ghosthand config open [--json]` 在文件缺失时生成默认模板并用外部编辑器打开（优先 `VISUAL`/`EDITOR`，未设置时 Windows 使用默认关联并回退 `notepad.exe`，macOS 使用 `open -t`，Linux 使用 `xdg-open`）。运行中 Daemon 实际使用的路径以 `ghosthand daemon status` 显示的 `config` 为准。

```toml
enable_sudo = false                      # 默认全局关闭；设为 true 为所有项目启用 `ghosthand sudo`
# sudo_projects = ["D:/work/my-app"]     # 或仅对指定项目根目录启用
idle_timeout_seconds = 1200              # Daemon 空闲自动退出秒数
```

CLI sudo 的启用策略：

- 仅当 `enable_sudo = true` 或项目规范化路径命中 `sudo_projects` 时启用。
- ghosthand 不提供任何用于开启 CLI sudo 的命令行参数、环境变量开关或项目配置项（`SSH_MCP_ENABLE_SUDO` 只对 MCP 生效），策略只从用户级 `config.toml` 读取。
- `config.toml` 的位置遵循启动 Daemon 时的 `APPDATA`（POSIX 为 `XDG_CONFIG_HOME`）。能以同一用户身份运行的程序可以修改该文件，或换一个位置启动 Daemon，因此这项策略不能防御同一用户下的恶意程序。
- 无论如何启用，每次提权仍需在桌面窗口审批。

### 版本诊断与原地更新

- `ghosthand -V` / `ghosthand --version [--json]`：极速版本号（零子进程、零 Git、零网络、不拉起 Daemon）。
- `ghosthand version [--json]`：输出包版本、安装方式、安装器、源码目录、纯 Python 读取的 Git commit（仅对 `editable` / `source_uninstalled` 等直接运行自 Git 源码树的模式对比 Daemon commit，避免非 editable `site-packages` 安装误报不一致）、Python/launcher 路径及运行中 Daemon 状态。
- `ghosthand update [--check] [--with-skill | --no-skill] [--force] [--json]`：
  - `--check`：仅执行只读 `git ls-remote origin refs/heads/main` 判定更新状态（`up_to_date` / `behind` / `local_ahead` / `diverged` / `remote_changed`），不拉取、不停 Daemon、不改 Skill。
  - 正式更新仅在干净的官方 `skir-hz/ghosthand` `main` 分支执行受控快进；若涉及 `MANIFEST.in` 或 `pyproject.toml` 依赖/构建/入口变更，在改树与停服前阻断并给出对应的 `uv`/`pip` 重装命令；停服阶段通过 `daemon.stop_if_idle` 原子关闭空闲 Daemon 并持有 `daemon.lock`（有在途请求时拒绝更新）；合并后执行 `--version` 冒烟校验（失败绝不强行重置工作树）；最后自动同步未修改的已装全局 Skill（本地修改副本保留并告警，需 `--force` 覆盖；`--with-skill` 在缺失时安装，`--no-skill` 跳过）。
  - CLI 更新错误码：`UPDATE_UNSUPPORTED`、`UPDATE_BLOCKED`、`UPDATE_DIVERGED`、`UPDATE_UNTRUSTED_SOURCE`、`UPDATE_CHECK_FAILED`、`UPDATE_FETCH_FAILED`、`UPDATE_TIMEOUT`、`UPDATE_FAILED`。

| 安装方式 | `ghosthand update` 支持情况 | 推荐升级命令 |
| --- | --- | --- |
| `editable`（独立 venv 中的本地 Git 仓库） | 支持原地更新 | `ghosthand update` |
| `uv_tool` | 报 `UPDATE_UNSUPPORTED` | `uv tool upgrade ghosthand` |
| `pipx` | 报 `UPDATE_UNSUPPORTED` | `pipx upgrade ghosthand` |
| `vcs` / `pypi` / `system` / `local_non_git` / `source_uninstalled` | 报 `UPDATE_UNSUPPORTED` | 按报错提示中的 `uv` / `pip` 命令升级 |

## WSL 模式边界

- 默认 `root` 用户：未指定 `WSL_USER` 且发行版默认用户为 `root` 时，普通工具本身即具 `root` 权限。
- Windows interop 与 `/mnt/*`：`ssh_search`、超时清理与后台任务会从 `PATH` 中过滤 `9p`/`drvfs` 挂载目录；`ssh_exec` 保留发行版默认 `PATH`。
- DrvFs 原子写：位于 `/mnt/*` 且不支持硬链和 `renameat2(RENAME_NOREPLACE)` 的文件系统上，新建或 `create_only` 写入严格报 `ATOMIC_UNSUPPORTED`，不会静默覆盖。
- WSL2 空闲休眠：若触发空闲休眠或执行 `wsl --shutdown`，后台 `ssh_job_start` 任务会终止并变为 `lost`。关闭 MCP 或 Daemon 绝不调用 `wsl --shutdown`/`--terminate`。

## 提权与桌面审批（`sudo`）细节

- 固定无人值守操作：由管理员在目标机为固定封装脚本配置精确 `NOPASSWD` sudoers 规则，通过 `exec` / `ssh_exec` 调用 `sudo -n`。
- 临时 root 命令（`ghosthand sudo` / `ssh_sudo_exec`）：要求带 `tkinter` 的交互式 Windows 桌面，通过 `config.toml`（CLI）或 MCP 客户端进程环境 `SSH_MCP_ENABLE_SUDO=1`（MCP）启用。Agent 提交绝对路径 `argv` 数组，本机弹窗（跟随 Windows 深/浅色主题，默认置顶显示并定时保持置顶而不抢占键盘焦点，未激活时闪烁任务栏图标）显示真实目标（`user@host:port` 或 `wsl:<user>@<distro>`）、`cwd`、`argv` 与超时供人工核对。CLI 的启用策略与边界见[本地 Daemon 与 `config.toml`](#本地-daemon-与-configtoml)。
- CLI 审批提示：默认文本模式下，弹窗打开后向 `stderr` 输出 `[ghosthand] waiting for Windows sudo approval (timeout 120s)...`，批准后输出 `[ghosthand] sudo approved; running remote command...`；`--json` 模式不输出这些提示，`stderr` 保持纯 JSON。
- 普通用户：使用 `/usr/bin/sudo -k -S` 随机提示令牌与 `/bin/sh` 放行门控（已在 Ubuntu 22.04、`!use_pty`、单密码 `pam_unix`、无首次 lecture 下验证；不支持 MFA/PTY 交互）。
- WSL 默认 `root`（`uid=0`）：仍需在 Windows 窗口人工点击批准（隐藏密码框、初始焦点在 Cancel、禁用回车误批准），随后经 `/bin/sh` 门控直接执行。
- 状态不确定处理：返回 `process_state=unknown`、超时或取消后，请先通过只读命令核查目标状态再决定是否重试。

## MCP Server 契约

SSH 与 WSL 模式共用全部 `ssh_*` 工具名（远端 CLI 命令与 MCP 工具对应：`info`、`stat` -> `ssh_stat`、`ls`、`search`、`read` -> `ssh_read_file` / `ssh_read_files`、`write`、`patch`、`exec`、`output`、`job start|status|kill|list|prune`、`sudo`；`pull`/`push`/`sync` 仅限 CLI/Daemon）。常规响应默认在 `structuredContent` 返回完整结构，并在 `content` 同步输出完整 JSON（设为 `SSH_MCP_COMPAT_FULL_CONTENT=0` 可将常规响应的 `content` 精简为单行摘要），同时回显 `request_id` 与 `target`。参数校验失败与结构化工具错误（包括 `ssh_sudo_exec` 在常规负载中携带 `error_code` 时）均标记 `isError=True`，且校验/异常错误始终在 `content` 中保留完整 JSON 文本。

### 客户端配置

在支持以项目目录作为 `cwd` 启动服务的 MCP 客户端中全局配置一次即可：服务在首次调用 `ssh_*` 工具时才从 `cwd` 向上查找 `.ghosthand.env`（并回退 `.env`），普通本地项目不受影响。若只固定连接单一目标，也可以在客户端配置块中写静态 `env`。标准 `mcpServers` JSON 见 [README](../README.zh-CN.md#mcp-server兼容模式)，Codex CLI（`~/.codex/config.toml`）写法如下：

```toml
[mcp_servers.ghosthand]
command = "D:/ghosthand/.venv/Scripts/python.exe"
args = ["D:/ghosthand/server.py"]
```

### 工具一览

| 工具 | 签名 | 用途 |
| --- | --- | --- |
| `ssh_info` | `()` | 单次只读往返概览 `target`、`transport`、`mode`（`remote-workspace` / `ops-target`）、`mode_explicit`（未显式配置模式且本地疑似源码仓库时，另以 `hint` 提示可改用 `ops-target`）、解析后 `root`/`configured_root`、`root_exists`、`root_writable`、路径策略、`sudo_enabled`、`output_limit`、`hostname`、`user`、`uid`、`gid`、`is_root`、`os`、`kernel`、`shell`、`tools`（`rg`、`git`、`grep`、`python3`、`sudo`）及 `wsl_distro`（WSL 模式） |
| `ssh_stat` | `(rel_path, include_sha256=True)` | 探测远端路径是否存在、类型、字节大小、权限、`uid`/`gid` 与解析后的 `user`/`group`、修改时间及常规文件可选 `sha256`，无需将文件内容读入输出预算 |
| `ssh_exec` | `(command, cwd=".", timeout=30, max_output_chars=None, merge_stderr=False, stdin=None)` | 通过远端登录 Shell（`$SHELL`，回退 `/bin/sh`）在独立进程组（优先 util-linux `setsid --wait`，回退 `python3 -I` 或 BusyBox `setsid`）执行非交互命令并支持可选 UTF-8 `stdin`，超时/取消优先通过 `/proc`（回退 `ps`）与自适应 `sleep` 发 `TERM`/`KILL` 清理（`max_output_chars >= 100`，默认 `SSH_MAX_OUTPUT_CHARS`，可放宽至 `max(SSH_MAX_OUTPUT_CHARS, 200000)` 并返回 `output_limit` / `output_limit_clamped_from`；`merge_stderr=True` 经 `2>&1` 合并远端 `stderr` 到 `stdout`） |
| `ssh_output` | `(output_id, stream="stdout", offset=0, length=None, omitted_only=False)` | 按行边界对齐分页读取截断后的 `ssh_exec` 缓存（单流前 200k 字符，8 条 FIFO、1 小时 TTL，Daemon 模式按项目落盘、MCP 模式驻留内存；`omitted_only=True` 仅读中间省略段；默认 `length` 为 `min(8000, SSH_MAX_OUTPUT_CHARS)`，显式 `length >= 1` 可放宽至 `max(SSH_MAX_OUTPUT_CHARS, 200000)` 并返回 `page_limit` / `length_clamped_from`） |
| `ssh_search` | `(pattern, sub_path=".", max_results=50, include_hidden=False, regex=False, ignore_case=False, globs=None, paths=None)` | 字面量（默认）或正则搜索，优先 `rg`、回退 `git grep`（均遵循忽略规则）、再回退 `grep`（兼容 GNU 与 BusyBox `grep`/`awk`，不遵循 `.gitignore` 且传入 `globs` 时报 `SEARCH_BACKEND_MISSING`），支持 `ignore_case`、`globs` 与多路径 `paths`（与非默认 `sub_path` 互斥，隐藏 `sub_path` 自动包含隐藏项，截断超长行） |
| `ssh_ls` | `(rel_path=".", max_entries=100)` | 列出目录直接子项（目录优先排序，1–500），返回类型、大小与 `skipped_entries` 统计 |
| `ssh_read_file` | `(rel_path, start_line=1, end_line=None, tail_lines=None, tail_bytes=None, max_chars=None)` | 分块读取严格 UTF-8 文本行区间（默认 `start_line + 199`，32 MiB 上限，返回 `end_line`、`eol`、`total_lines`、`max_chars` 与全文件 `sha256`），或按行/字节偏移读取文件末尾（`tail_lines` 1–100,000 / `tail_bytes` 1–4 MiB，`mode="tail"`、`sha256=None`，截断时保留最新末尾）；`max_chars >= 100` 默认 `SSH_MAX_OUTPUT_CHARS`，可放宽至 `max(SSH_MAX_OUTPUT_CHARS, 200000)`（钳制时返回 `max_chars_clamped_from`） |
| `ssh_read_files` | `(files, max_chars=None)` | 在共享总字符预算（`max_chars >= 100`，默认 `SSH_MAX_OUTPUT_CHARS`，可放宽至 `max(SSH_MAX_OUTPUT_CHARS, 200000)`，钳制时返回 `max_chars_clamped_from`）下批量读取 1–20 个文件描述对象（`{path, start_line?, end_line?}`），返回各文件全量 `sha256` 并隔离逐文件错误（`files[].ok=false`，顶层 `isError=False`） |
| `ssh_write_file` | `(rel_path, content, expected_sha256=None, create_only=False)` | 经同目录 `0o600` 临时文件原子写入，支持 SHA-256 防并发与 `create_only` |
| `ssh_patch_file` | `(rel_path, edits, expected_sha256)` | 原子应用有序唯一文本替换并返回零上下文 Unified Diff 预览 |
| `ssh_job_start` | `(command, cwd=".")` | 通过远端登录 Shell（`$SHELL`，回退 `/bin/sh`）启动持久后台任务（要求远端 Python 3.9+、直接读 `/proc` 不依赖 `procps`，缺失或版本过低报精确 `JOB_UNAVAILABLE`；记录存于 `~/.ghosthand-jobs/`，0700/0600，保留前 256 KiB 合并日志） |
| `ssh_job_status` | `(job_id, offset=0, length=None, tail_lines=None)` | 查询状态（`running`/`exited`/`killed`/`lost`）、退出码与按行边界对齐的脱敏分页（默认 `min(8000, SSH_MAX_OUTPUT_CHARS)`，显式 `length >= 1` 可放宽至 `max(SSH_MAX_OUTPUT_CHARS, 200000)` 并返回 `page_limit` / `length_clamped_from`）或 `tail_lines` 尾部日志 |
| `ssh_job_kill` | `(job_id)` | 请求监护进程核验身份后向任务组发 `TERM` -> `KILL` |
| `ssh_job_list` | `(max_results=50, state="all")` | 列出当前项目后台任务（运行中优先、其余按时间倒序）并脱敏命令预览 |
| `ssh_job_prune` | `(keep=None, older_than_days=None, prune_all=False)` | 清理已结束后台任务记录（默认保留最新 20 条，绝不删除运行中任务） |
| `ssh_sudo_exec` | `(argv, cwd=".", timeout=30)` | 可选（需 `SSH_MCP_ENABLE_SUDO=1`）：经 Windows 桌面逐次审批后执行一次 root 命令 |

### 结构化错误码

错误统一返回 `error_code`、`message` 与 `details`（MCP 响应中以 `isError=True` 标记）：

- 配置与连接：`CONFIG_MISSING`、`CONFIG_INVALID`、`CONNECTION_FAILED`、`AUTH_FAILED`、`HOST_KEY_FAILED`
- 路径与文件：`INVALID_ARGUMENT`、`PATH_OUTSIDE_ROOT`、`PATH_NOT_FOUND`、`NOT_A_DIRECTORY`、`IS_A_DIRECTORY`、`FILE_TOO_LARGE`、`PERMISSION_DENIED`、`BINARY_FILE`、`NON_UTF8_FILE`、`SHA256_CONFLICT`、`TARGET_EXISTS`、`PATCH_MATCH_FAILED`、`ATOMIC_UNSUPPORTED`、`IO_ERROR`
- 执行与任务：`TIMEOUT`、`EXEC_START_FAILED`、`COMMAND_BLOCKED`、`SEARCH_BACKEND_MISSING`、`OUTPUT_NOT_FOUND`、`JOB_NOT_FOUND`、`JOB_UNAVAILABLE`
- 提权审批：`SUDO_DISABLED`、`SUDO_BUSY`、`SUDO_NOT_STARTED`、`APPROVAL_CANCELLED`、`APPROVAL_TIMEOUT`、`APPROVAL_UNAVAILABLE`
