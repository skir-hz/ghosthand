# ghosthand 参考文档

[English](reference.md) | 简体中文 · [返回 README](../README.zh-CN.md)

本文汇总安装方式、完整环境变量、路径与安全边界、本地 Daemon 与更新机制、WSL/sudo 细节以及错误码。面向 AI Agent 的日常命令速查与 PowerShell 分层传参范式，请查阅内置 [Agent Skill](../internal/embedassets/templates/skill/SKILL.md) 及同目录 [Skill 进阶参考](../internal/embedassets/templates/skill/REFERENCE.md)，或执行 `ghosthand <command> --help`。

## 配置参考

### 发现规则与优先级

`ghosthand` 默认从当前目录（或 `-C <目录>`）向上查找 `.ghosthand.env` 确定项目根目录（找不到时回退到起始目录）。

- 优先级：`.ghosthand.env` > 同目录 `.env`；`.ghosthand.env` 中赋空值可清空 `.env` 同名键。
- dotenv 语法：支持引号、`export`、行内 `#` 注释与多行值；按字面量读取，不做变量插值，单引号包裹的键不能跨行。
- Daemon 忽略调用方进程环境变量，只读取 dotenv 配置文件：
  - `-C <dir>` / `--project-dir <dir>`（默认 `.`）：必须指向**已存在的本地目录**（不存在或指向普通文件时直接报 `INVALID_ARGUMENT`，不会静默向上匹配父目录）；从该目录向上查找 `.ghosthand.env`，并在项目根目录回退读取 `.env`。
  - `--env-file <path>`（与 `-C`/`--project-dir` 互斥，适用于所有项目子命令）：相对路径按调用方当前工作目录解析，**仅读取该单一 UTF-8 文件**（绝不合并 `.ghosthand.env` 或 `.env`），在 Daemon 中按文件路径独立池化会话与输出缓存（同一目录下多个配置文件互不干扰），文件修改后自动热重载，且符号链接会先解析至真实目标文件的父目录再校验 `sudo_projects`。

切勿将 `.ghosthand.env`、`.env` 或自定义目标 env 文件提交到 Git；自定义 env 文件应加入 `.gitignore` 或存放在仓库外目录。

### 最小配置示例

SSH 直连：

```dotenv
SSH_HOST=dev.example.com
SSH_USER=developer
REMOTE_PROJECT_ROOT=/srv/project
SSH_KNOWN_HOSTS=C:/Users/Developer/.ssh/known_hosts
# GHOSTHAND_MODE=remote-workspace   # 远端仅作部署运维目标时设为 ops-target
```

Windows 本机 WSL：

```dotenv
WSL_DISTRO=*                  # '*' 使用默认发行版，或填写如 Ubuntu-22.04
REMOTE_PROJECT_ROOT=/home/developer/project
# WSL_USER=developer          # 可选；省略时跟随发行版默认用户（可能是 root）
```

带完整注释的模板：[SSH 模板](../internal/embedassets/templates/ssh/.ghosthand.env.example)与 [WSL 模板](../internal/embedassets/templates/wsl/.ghosthand.env.example)。

### 环境变量一览

| 变量名 | 必填 | 默认值 | 说明 |
| --- | --- | --- | --- |
| `SSH_HOST` | 三选一 | - | SSH 主机名或 IP（与 `SSH_HOST_ALIAS`、`WSL_DISTRO` 互斥） |
| `SSH_HOST_ALIAS` | 三选一 | - | 本机 `~/.ssh/config` 目标别名（与 `SSH_HOST`、`WSL_DISTRO` 互斥） |
| `WSL_DISTRO` | 三选一 | - | 本地 WSL 发行版名或 `*`（默认发行版）；与 `SSH_HOST`、`SSH_HOST_ALIAS`、`SSH_USER` 互斥 |
| `WSL_USER` | 否 | 发行版默认 | WSL Linux 用户名（仅与 `WSL_DISTRO` 配合使用） |
| `SSH_USER` | SSH 直连 | 别名 `User` / 本机用户 | SSH 登录用户（WSL 模式禁止设置，改用 `WSL_USER`） |
| `REMOTE_PROJECT_ROOT` | 是 | - | 目标 Linux POSIX 绝对路径（如 `/srv/project`；不可填 `D:\...` 或 `\\wsl.localhost\...`） |
| `GHOSTHAND_MODE` | 否 | `remote-workspace` | 项目工作模式（忽略大小写）：`remote-workspace`（源码与运行环境位于远端/WSL，本地仅作控制目录）或 `ops-target`（本地为源码仓库，远端/WSL 仅作部署与运维目标），通过 `ghosthand info` 的 `mode` 字段输出 |
| `SSH_PORT` | 否 | `22` / 别名 `Port` | SSH 端口 1–65535；在 `SSH_HOST_ALIAS` 模式下未设置时优先继承 `~/.ssh/config` 的 `Port`，无配置才回退 `22`（WSL 模式忽略） |
| `SSH_KNOWN_HOSTS` | 否 | `~/.ssh/known_hosts` | 严格校验的 OpenSSH 公钥文件（WSL 模式忽略） |
| `SSH_KEY_PATH` | 否 | - | OpenSSH 或 PEM 格式的私钥路径；省略则使用 SSH agent 与默认密钥 `~/.ssh/id_ed25519`、`id_ecdsa`、`id_rsa`（WSL 模式忽略）。见 [SSH 密钥与 agent](#ssh-密钥与-agent) |
| `SSH_KEY_PASSPHRASE` | 否 | - | 私钥口令（WSL 模式忽略且不载入内存） |
| `SSH_PASSWORD` | 否 | - | 仅用于 SSH 登录，绝不传给 `sudo`（WSL 模式忽略且不载入内存） |
| `SSH_KEEPALIVE_INTERVAL` | 否 | `30` | SSH 心跳秒数（WSL 模式忽略） |
| `SSH_MAX_CONCURRENT_EXEC` | 否 | `4` | 最大并发前台执行数 |
| `SSH_COMMAND_BLACKLIST` | 否 | `[]` | Go RE2 正则 JSON 数组，拦截匹配的 `exec`/`job start` 命令（`COMMAND_BLOCKED`；防误操作而非沙箱）。见[命令黑名单语法](#命令黑名单语法) |
| `SSH_RESTRICT_TO_ROOT` | 否 | `0`（`false`） | 布尔值（`1/true/yes/on`）；启用后文件工具与 `--cwd` 将项目内访问限制为相对 `REMOTE_PROJECT_ROOT` 的路径，显式绝对路径仅允许命中已配置白名单（`SSH_READONLY_ROOTS` / `SSH_WRITABLE_ROOTS`）。此限制仅校验工具路径与起始 `cwd`，不对已执行命令内部的文件访问构成沙箱 |
| `SSH_READONLY_ROOTS` | 否 | `[]` | 可选的无 `..` 绝对 POSIX 路径 JSON 数组（如 `'["/var/log", "/etc/nginx"]'`）。只读路径白名单（`stat`、`ls`、`read`、`search`、`pull`）；配置非空数组会自动开启白名单限制（不可与 `SSH_RESTRICT_TO_ROOT=0` 同时设置） |
| `SSH_WRITABLE_ROOTS` | 否 | `[]` | 可选的无 `..` 绝对 POSIX 路径 JSON 数组（如 `'["/etc/caddy", "/etc/systemd/system"]'`）。可读写与 `--cwd` 路径白名单（`stat`、`ls`、`read`、`search`、`pull`、`write`、`patch`、`push`、`sync` 与 `--cwd`）；自动包含只读权限（无需重复写入 `SSH_READONLY_ROOTS`）并开启白名单限制（不可与 `SSH_RESTRICT_TO_ROOT=0` 同时设置） |
| `SSH_MAX_OUTPUT_CHARS` | 否 | `12000` | 默认单次输出与分页预算（`exec` 单流默认预览预算、`output`/`job status` 默认分页预算 `min(8000, SSH_MAX_OUTPUT_CHARS)`、单文件与批量 `read` 默认字符预算）。按次显式参数（`exec --max-output-chars`、`read --max-chars`、`output --length`/`--max-chars`、`job status --length`/`--max-chars`）可缩小或放宽至 `max(SSH_MAX_OUTPUT_CHARS, 200000)`，超限时钳制并显式提示；若 Agent 宿主在低于 12KB 时二次截断工具输出，可调低此值（如 `6000`–`8000`） |
| `SSH_TARGET_NAME` | 否 | 自动生成 | 常规响应中的目标展示标签（不会覆盖 `sudo` 审批窗显示的真实目标） |

### SSH 别名与 ProxyJump 支持

使用 `SSH_HOST_ALIAS=<alias>` 替代 `SSH_HOST` 时，会读取受信任的本机 `~/.ssh/config`：

- 支持指令：`Host`、`HostName`、`Port`、`User`、`IdentityFile`、`Include` 以及目标主机上的逗号分隔 `ProxyJump`。
- 拒绝指令：`Match`、`ProxyCommand` 与嵌套跳板链。
- 主机公钥校验：需将每一跳与目标主机公钥核验指纹后加入 `SSH_KNOWN_HOSTS`（非 22 端口使用 `[host]:port`）。

### SSH 密钥与 agent

- Agent：Windows 使用原生 OpenSSH agent（`\\.\pipe\openssh-ssh-agent`），Linux/macOS 使用 `SSH_AUTH_SOCK`；不支持 PuTTY Pageant。
- 私钥：支持 OpenSSH 与 PEM 格式，包括带口令加密的私钥；不支持加密的 PKCS#8（`BEGIN ENCRYPTED PRIVATE KEY`），可用 `ssh-keygen -p -f <key>` 转换一份副本，或将密钥加载到 agent。
- 用户证书：不会自动加载私钥旁的 `-cert.pub`。
- RSA：仅使用 RSA/SHA-2 签名，`known_hosts` 中记录为 `ssh-rsa` 的主机同样适用。跳板机或目标机仅支持 SHA-1 时，请升级其 SSH 服务。

### 命令黑名单语法

- 规则使用 [Go RE2 语法](https://pkg.go.dev/regexp/syntax)：不支持前后行断言、反向引用与 `{,n}`；`\d`、`\w`、`\s`、`\b` 仅匹配 ASCII。
- 无法编译的规则报 `CONFIG_INVALID` 并在消息中指明该规则，不会跳过任何规则。
- 以换行结尾的命令会去掉末尾一个换行再校验一次，因此以 `$` 结尾的规则仍能命中。

## 路径策略、文件操作与输出行为

### 路径策略

- 相对路径：POSIX 相对路径基于 `REMOTE_PROJECT_ROOT` 解析，阻止 `..` 与符号链接越界。
- 绝对路径：默认允许在 `stat`、`ls`、`read`、`search`、`pull`、`write`、`patch`、`push`、`sync` 与 `--cwd` 中使用不含 `..`、`\`、`\0` 的显式绝对 POSIX 路径，受远端 Linux 用户系统权限约束。
- 白名单限制：启用 `SSH_RESTRICT_TO_ROOT=1` 或配置非空 `SSH_READONLY_ROOTS` / `SSH_WRITABLE_ROOTS` 后，项目内文件应使用相对路径，显式绝对路径必须命中该操作对应白名单的规范化根目录（即使绝对路径指向 `REMOTE_PROJECT_ROOT` 内部也需匹配白名单）。
- 限制范围：白名单仅限制文件工具路径与命令起始 `--cwd`，不限制命令内部自身的文件访问，访问边界仍由远端 Linux 用户权限决定。
- 返回路径：`ls` 与 `search` 在项目内返回相对路径，在查询显式绝对路径或白名单目录时返回绝对 POSIX 路径。
- 报错路径：前置校验错误在建连前以规范化 `REMOTE_PROJECT_ROOT` 或规范化绝对路径格式化 `details["path"]`，建连后更新为远端 `realpath`。

### 读取与搜索

- 元数据探测：`ghosthand stat <path> [--no-sha256] [--json]`轻量探测远端路径存在性、类型、大小、权限、数字与解析后的属主/属组（`uid`/`gid`、`user`/`group`，CLI 展示为 `uid=995(user) gid=994(group)`，SSH 按会话缓存并与哈希合并探测，WSL 进程内解析）、修改时间及常规文件可选 `sha256`，无需将文件内容读入输出预算。
- 单文件 `read`：默认读取自 `--start-line` 起的 200 行窗口，与字符预算相互独立：`--max-chars` 不放宽行数，长文件须同时传 `--end-line`（可超过文件总行数）。默认窗口未到文件末尾时，文本输出末尾追加 `[default 200-line window; ...]` 提示后续参数（`--json` 无此提示，可比较 `end_line` 与 `total_lines`）。非 LF 文件标注 `eol=crlf`/`mixed`；严格要求 32 MiB 以内无 NUL 的 UTF-8 文本（否则报 `FILE_TOO_LARGE`、`BINARY_FILE`、`NON_UTF8_FILE`、`IS_A_DIRECTORY`）。
- 读取预算：单文件、批量与尾部模式均支持 `--max-chars N`（`>= 100`，默认 `SSH_MAX_OUTPUT_CHARS`），按次可缩小或放宽至 `max(SSH_MAX_OUTPUT_CHARS, 200000)`，钳制时通过 `max_chars_clamped_from` 与文本头显式提示。
- 批量 `read`：`ghosthand read <path...> [--start-line N] [--end-line M] [-n] [--max-chars N]`支持 1–20 个文件，按请求顺序共享总字符预算，一次返回多个文件片段及各自全文件 `sha256`。行号参数作用于整批文件，默认 200 行窗口（及其提示）按文件分别计算。
- 批量错误隔离：非法批量参数整批报 `INVALID_ARGUMENT` / `PATH_OUTSIDE_ROOT`；运行时单个文件读取报错仅记录在 `files[].ok=false` / `error_code` / `message` 与顶层 `failed` 中（CLI 在 `stdout` 输出全部条目，并在 `failed > 0` 时退出码为 `1`）。
- 批量截断：命中共享预算时按行边界对齐（仅首行超出预算时回退按字符切分），受影响条目置 `budget_exhausted=true` 并保留 `sha256` 元数据。
- 尾部模式：`--tail-lines`（1–100,000，反向扫描最多 4 MiB）或 `--tail-bytes`（1–4 MiB）仅限单文件，两者互斥且不可与 `--start-line`/`--end-line`/`-n` 共用。以偏移读取绕过 32 MiB 全量限制，容错 UTF-8 解码（跳过偏移边界截断续字节，仍拒绝 `BINARY_FILE`），超预算截断时优先保留最新末尾内容。
- 尾部返回字段：`mode="tail"`、`file_size`、`byte_offset`、`bytes_read`、`lines_returned`、`max_chars` 与 `sha256=null`（文本输出为 `sha256=none`，不可用于 `patch`）。`byte_offset` 始终是返回内容的准确起点，UTF-8 损坏时也不例外。
- `ls` 排序：目录在前，再按小写名称排序。
- `search` 参数：可传多个位置路径（如 `ghosthand search "pattern" src app.py`）；以 `-` 开头的模式用 `-e`/`--pattern` 或 `--` 传入。
- `search` 后端：优先 `rg`，回退 `git grep`，并在同一条远端命令内自动探测旧版本支持的参数（无额外 SSH 往返），二者均遵循忽略规则；两者均缺失时回退第三级 `grep`（兼容 GNU 与 BusyBox `grep`/`awk`，不遵循 `.gitignore`，传入 `-g`/`--glob` 时报 `SEARCH_BACKEND_MISSING`）。
- `search` 长行：超过 500 字符的行围绕匹配处截取。`-E` 正则含 RE2 不支持的语法时，改从行首（或远端工具已截取部分的开头）截取，不影响哪些行命中。

### 写入与补丁

- 原子写入：`write`、`patch`、`push`、`sync` 均要求常规文件、拒绝目标符号链接，经同目录 `0o600` 临时文件原子重命名提交。
- 权限与属主：新建远端文件默认权限为 `0644`；覆盖已有常规文件时尽量保留原 `uid`/`gid` 与原权限。`push` 与 `sync` 支持用 `--mode 0644` 显式指定八进制权限；`sync` 的可执行位规则见[传输与同步](#传输与同步)。
- 覆盖保护：`patch` 强制要求传入目标文件当前 `sha256`（`--sha256`）；`write` 默认允许覆盖，传入 `--sha256` 或 `--create-only` 时启用并发/防覆盖保护；`push` 默认覆盖远端常规文件，支持 `--sha256`、`--create-only` 或仅用于显式标明默认行为的 `--force`（三者互斥）。
- `patch` 匹配：拒绝二进制/超大文件，`PATCH_MATCH_FAILED` 报告实际命中次数及行尾不匹配。父目录缺失时，无论缺几级都报 `PATH_NOT_FOUND`。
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
- 选项规则：长选项须写全称（不接受以 `--js` 代替 `--json`），开关不带值（`--json=true` 会报错）。选项可以出现在位置参数之间，但 `exec`、`job start`、`sudo` 的选项必须放在远端命令之前。漏写参数值（如 `search a -g`）属于用法错误，退出码为 `2`。
- 非法输入：多个参数同时非法时只报告其中一个，先后顺序不作保证。

### 传输与同步

- 适用范围：`pull`、`push`、`sync` 在 SSH 和 WSL（`wsl_fs.py`）下均支持任意二进制或大文件的流式传输与 SHA-256 校验。
- 大文件加速：SSH `pull`/`push` 大文件自动启用 6 路 SFTP 偏移滑动窗口流水线，改善高延迟链路吞吐。
- `pull`：下载到本地磁盘时不保留远端 `uid`/`gid` 与权限；省略 `local_path` 或传入目录时按远端文件名保存；未传 `--force` 拒绝覆盖本地已有文件。Windows 上若远端文件名是保留设备名（如 `NUL`）会被拒绝，需显式指定本地文件名；`--force` 遇到目标被其他程序短暂占用时重试约 0.5 秒。
- `sync` 用法：`ghosthand sync <local_dir> <remote_dir> [--delete] [--dry-run] [--exclude GLOB]... [--chown USER:GROUP] [--mode 0644] [--concurrency 4] [--progress | --no-progress]`，单向增量同步本地目录到远端。
- `sync` 扫描范围：不遵循 `.gitignore`，会包含隐藏文件，也不会自动排除 `.ghosthand.env` 等敏感文件（用 `--exclude` 排除）；本地符号链接与目录联接会跳过并计入 `skipped_symlinks`。
- `sync` 预览：执行前先用 `--dry-run --json` 核对完整清单（文本输出最多列出 20 条变更），`--dry-run` 支持断连取消；`--delete` 会删除本地不存在的远端文件，命中 `--exclude` 的远端内容保留。
- `sync` 可执行位：未传 `--mode` 时，Linux/macOS 端新建文件保留本地可执行位为 `0755`；Windows 端无法识别可执行位，新建文件一律为 `0644`，需可执行时传 `--mode 0755`。
- `sync` 阶段顺序：严格保证 `created -> updated -> deleted` 三阶段（仅大小写碰撞旧文件在 `--delete` 下前置移除），并通过 `deleted_dirs` 报告计划或实际移除的空目录（文本模式下非空时输出 `deleted_dirs=N` 与 `- <dir>/`）。
- `sync` 传输方式：多文件 SSH 优先走单通道远端流式接收器（`dir_fd` 锚定、提交前 `fchown`/`fchmod`），回退有界并发 SFTP（`--concurrency 1..16`，默认 `4`）；`--json` 返回 `transfer_mode`（`stream`/`sftp`/`none`）。流式传输结束后若拿不到远端退出码或未能及时关闭，即使文件已全部送达也按错误报告，请用 `--dry-run --json` 核对。
- `sync` 文件名：本地文件名不是合法 UTF-8 时报 `INVALID_ARGUMENT`。
- 传输进度：进度心跳与摘要统一采用自适应 IEC 二进制单位（`B`/`KiB`/`MiB`/`GiB`）向 `stderr` 节流输出，默认在耗时达到 2 秒或大小达到 5 MiB 时显示；`--progress` 强制显示，`--no-progress` 与 `--json` 保持静默。

### 命令执行与标准输入

- 执行 Shell：`exec` 与 `job start` 均优先通过远端 POSIX 兼容登录 Shell（`$SHELL` 为可执行 `bash`/`zsh`/`dash`/`sh`/`ksh` 等时启用，否则回退 `/bin/sh`）执行命令。命令正文不会出现在执行它的 Shell 的进程参数中，`exec` 的包装进程参数里也没有工作目录，因此命令里的 `pgrep -f` / `pkill -f` 用命令中的词或项目路径都不会匹配到自身；Shell 报错信息可能带有 `eval:` 前缀。
- 包装进程被杀：过宽的匹配（如 `pkill -f "sh -c"`、`pkill setsid`）仍可能杀掉 `exec` 的包装进程。此时命令若仍在运行，返回 `exit_code=null`、`process_state=still_running` 且 `timed_out=false`，后续输出不再可见；请先核查远端状态，不要直接重试。若命令已经结束，`exit_code` 可能是包装进程的（如 `143`）。
- 后台任务的监控进程：`job` 由一个远端 `python3` 进程监控。`pkill python3` / `pkill -f python` 会杀掉它，任务随之变为 `lost`，而任务命令可能仍在运行；请改用更具体的匹配或 PID。
- 命令来源：`--stdin`/`--stdin-b64`/`--command-b64`/`--from-file` 仅用于传入 Shell 命令本身。
- 标准输入数据：`exec` 可通过 `--input`、`--input-stdin`、`--input-stdin-b64` 或 `--input-file` 向远端命令传入独立 UTF-8 数据；`--input-stdin`/`--input-stdin-b64` 不可与 `--stdin`/`--stdin-b64` 同用。
- PowerShell 直接管道：纯 ASCII 复杂命令（含 `$`、`{{...}}`、混合引号、`awk`/`jq` 或管道 `|`）与 unified diff，以及 PowerShell 7（`pwsh`，默认 UTF-8 无 BOM）的内容，可直接用 here-string 走 `--stdin`，无需 Base64；CLI 自动去 BOM 并将命令与 `--unified` diff 的 CRLF 转为 LF。
- PowerShell 精确字节：仅在 Windows PowerShell 5.1（`powershell.exe`）传非 ASCII 内容，或 `write` / `exec --input-*` 需要精确字节时，使用 `--stdin-b64`、`--command-b64`、`--input-stdin-b64`，或 `--from-file`、`--input-file`。
- 合并输出：默认分离 stdout/stderr（`--json` 下同样分离）；向 `exec` 传 `--merge-stderr`可在 PGID 握手后于远端按时间顺序合并 `stderr` 到 `stdout`（`2>&1`）。

### 输出、分页与退出码

- 文本输出：CLI 默认输出清爽文本，先刷新 `stdout` 再输出 `stderr`；Windows 下两者均按原始远端 LF 输出（不做 `\r\n` 转换，也不会产生 `\r\r\n`）。
- 编码：重定向与管道输出固定为 UTF-8。Windows PowerShell 按控制台代码页（中文系统为 936）解码，用变量或管道捕获非 ASCII 输出前请先执行 `[Console]::OutputEncoding = [Text.Encoding]::UTF8`；PowerShell 7 在控制台代码页不是 65001 时同样需要。
- JSON 输出：`--json` 输出 UTF-8 结构化 JSON，不转义非 ASCII 字符；命令行用法错误仍输出用法文本，退出码为 `2`。
- `exec` 截断标记：仅在发生截断时于 `stdout` 前首行输出 `[truncated ... output_id=...]` 并在底部保留 `[exit_code=...]`；未截断且 `exit_code=0` 时保持纯原始 `stdout`；未截断但 `--max-output-chars` 被钳制时，在 `stderr` 输出一行钳制提示而不污染 `stdout`。
- 分页头：`output` 与 `job status` 均在正文前首行输出 `# ...` 分页/状态头并在底部保留 `[...]`（`--length`/`--max-chars` 被钳制时在头尾同步标注），避免外层终端尾部截断丢失 `output_id`、`next_offset` 或 `state`。
- 行边界对齐：截断后的 `exec` 输出与 `output`/`job status` 分页（含 `job status --tail-lines`）均按行边界对齐，仅当单行超预算时回退字符偏移；`job status` 同时对齐独立 `\r`，除 `length=1` 直接落在 `\r\n` 上外绝不拆分 CRLF。
- 续读省略段：`output --omitted-only` 仅分页读取中间省略段（`stdout_omitted_offset..stdout_omitted_end`），不重复已显示的头尾。默认每页 `min(8000, SSH_MAX_OUTPUT_CHARS)` 字符，加 `--length N`（或同义的 `--max-chars N`）可一次读取更多；缓存中可读的省略内容超过 8,000 字符时，`exec` 的截断提示会附上一页读完所需的长度（`one page: add --length N`）。
- 按次预算：`exec --max-output-chars` 默认 `SSH_MAX_OUTPUT_CHARS`，`output` 与 `job status` 的 `--length`（同义选项 `--max-chars`，不可同用）默认 `min(8000, SSH_MAX_OUTPUT_CHARS)`；显式传参均可缩小或放宽至 `max(SSH_MAX_OUTPUT_CHARS, 200000)`，超限时钳制并显式提示。
- 输出缓存（`output_id`）：`exec` 单流（`stdout`、`stderr`）最多缓存 200,000 个已完成去 ANSI、CR 折叠与凭据脱敏的字符，统一执行 8 条 FIFO 上限与 1 小时（3600 秒）TTL。
- 缓存落盘：缓存按规范化本地项目根目录（使用 `--env-file` 时按规范化配置文件路径）隔离存放于 `state_dir()/outputs/<project_hash>/<output_id>.json`（16 位十六进制 SHA-256 作用域哈希、POSIX `0o700` 目录、`0o600` 临时文件原子重命名写入，并自动清理过期条目与陈旧 `.tmp` 文件）。缓存目录是符号链接（Windows 上为任意重解析点）或写入失败时，条目仅保留在 Daemon 内存中。
- 缓存可用性：`ghosthand output <output_id>` 在 Daemon 重启、`daemon reload`、空闲退出或 Windows Job Object 终止后依然可用；无后台 Daemon 运行时直接在当前进程读取本机磁盘缓存，无需拉起后台 Daemon 或重开 SSH/WSL 会话。
- 去噪与脱敏：`exec`、`sudo`、`job status` 与 `job list` 自动移除 ANSI CSI/OSC 控制序列、折叠 CR 进度重绘（前台命令），并遮盖标准 PEM 私钥块及常见凭据赋值（`PASSWORD`、`SECRET`、`*_API_KEY`、`GITHUB_TOKEN`、`Bearer `）。PEM 的 `BEGIN` 行在首个合法 `-----` 处结束，因此写在同一行的私钥块会被遮盖，且不会吞掉其后的文本。
- 报错与退出码：报错以 `ERROR [<error_code>]: <message>`（或 `--json` 错误对象）输出到 `stderr` 并返回非零退出码；`exec`/`sudo` 透传远端退出码，脚本若需无歧义区分远端退出码与 ghosthand 自身报错应使用 `--json`。

### 后台任务

- 运行条件：`job start` 要求远端 Python 3.8+，直接读 `/proc` 而不依赖 `procps`；缺失或版本过低报 `JOB_UNAVAILABLE`。
- 记录与日志：存于远端 `~/.ghosthand-jobs/`（目录 `0700`、文件 `0600`），保留前 256 KiB 合并日志。远端保存的是原始输出，仅在返回时脱敏，请勿让后台任务打印密钥。
- 日志查看：`job status` 支持按 `--offset`/`--length`（同义选项 `--max-chars`）分页，或用 `--tail-lines` 只看末尾（两种方式互斥）；`--tail-lines` 单次最多返回 `min(SSH_MAX_OUTPUT_CHARS, 16000)` 字符。
- 目标响应慢：`job status` 与 `job list` 最多等待远端辅助脚本 30 秒，其余 `job` 动作为 15 秒。查询以 `TIMEOUT` 结束时，错误会附带 `recovery` 提示（文本模式为 `Recovery: ...` 行，`--json` 为 `details.recovery`）：目标可能负载过高，这不代表任务失败，且查询只读，可稍后安全重试。`job start`、`job kill`、`job prune` 超时没有该提示，重做前请先用 `job status` 或 `job list` 核查。
- 清理：`job prune` 默认保留最新 20 条已结束记录，绝不删除运行中任务。

## 本地 Daemon、安装、Skill 与升级机制

### 环境要求

- 本机：Windows、Linux 或 macOS，无需安装运行时；`sudo` 审批需要交互式 Windows 桌面。
- 目标 Linux（SSH 或 WSL）：POSIX shell、`/proc`（或 `ps`）、`awk`、`sleep`，以及独立进程组启动工具（util-linux `setsid --wait`、`python3` 或 BusyBox `setsid` 三选一）。
- 搜索：需要 `rg`、`git` 或 `grep`，其中 `-g`/`--glob` 与 `.gitignore` 规则需 `rg` 或 `git`。
- 后台任务与 WSL 模式：目标 Linux 需装有 Python 3.8+。`python3` 缺失或版本过低时，自动改用 `PATH`（WSL 模式为标准系统目录）中已安装的 `python3.8` 至 `python3.14`。

### 手动安装与源码构建

如需先检查再运行，可从 [GitHub Releases](https://github.com/skir-hz/ghosthand/releases) 下载对应系统的压缩包与 `SHA256SUMS`，压缩包内只有一个可执行文件。预编译目标：Windows x64（`.zip`），Linux 与 macOS 的 x64/arm64（`.tar.gz`）。Windows PowerShell：

```powershell
$asset = 'ghosthand_0.10.0_windows_amd64.zip'
(Get-FileHash $asset -Algorithm SHA256).Hash   # 与 SHA256SUMS 中对应行比对
Expand-Archive $asset -DestinationPath .\ghosthand-release
.\ghosthand-release\ghosthand.exe install --with-skill   # 复制到 ~/.local/bin、加入 PATH 并安装全局 Skill
```

Linux / macOS：

```sh
asset=ghosthand_0.10.0_linux_amd64.tar.gz
sha256sum "$asset"   # 与 SHA256SUMS 中对应行比对；macOS 用 shasum -a 256
tar -xzf "$asset"
./ghosthand install --with-skill
```

或用 Go 1.26+ 从源码构建：

```powershell
$env:CGO_ENABLED='0'
go build -trimpath -o .\bin\ghosthand.exe .\cmd\ghosthand
.\bin\ghosthand.exe install --with-skill
```

新开终端后生效，之后可删除解压或构建出的副本。

### 安装与 `ghosthand init` 行为

- 一键脚本 `scripts/install.ps1`（Windows）与 `scripts/install.sh`（Linux/macOS）下载 GitHub 最新 Release，按 `SHA256SUMS` 校验后运行 `ghosthand install --with-skill`，并清理临时文件。校验只能发现下载损坏，不能证明来源。
- `ghosthand install [--with-skill] [--force]` 将当前运行的二进制原子复制到 `~/.local/bin/ghosthand`（Windows 为 `%USERPROFILE%\.local\bin\ghosthand.exe`）。Windows 上在用户级 `PATH`（`HKCU\Environment`）缺少该目录时追加；Linux/macOS 上只提示需要加入 shell 配置的语句。用户级 `config.toml` 不存在时生成带注释的默认模板（`enable_sudo = false`），绝不覆盖已有文件。`--with-skill` 同时安装全局 Skill，`--force` 允许覆盖被本地修改过的 Skill。
- Windows 上已安装的二进制被占用时，`install` 会停止 Daemon；若仍被占用则把旧文件改名为 `ghosthand.exe.old`，由后续运行删除。
- 目标路径为符号链接或目录时，`install` 与 `uninstall` 会拒绝执行（`INSTALL_FAILED`）。Python 版本在 Linux/macOS 上创建的是符号链接，安装前请手动删除 `~/.local/bin/ghosthand`。
- `ghosthand uninstall` 会停止 Daemon 并删除该二进制，不改动 `PATH`、`config.toml` 与已装 Skill。
- `ghosthand init` 默认管理 `.ghosthand.env` 与 `AGENTS.md` 并在缺少 `.gitignore` 时生成最小忽略文件，遇到已有目标文件时默认拒绝覆盖（传 `--force` 仅覆盖本次选中的普通目标文件，符号链接始终拒绝）；传 `--skip-existing` 保留已有的选中文件（或项目级 Skill）并仅补全缺失项。传 `--workspace-mode ops-target`（默认 `remote-workspace`）会在 `.ghosthand.env` 写入 `GHOSTHAND_MODE=ops-target` 并生成“本地开发源码 + 远端部署运维”版本的 `AGENTS.md`。传 `--no-agents` 可跳过生成与管理 `AGENTS.md`（`.gitignore` 生成与检查行为不变）；传 `--env-only` 仅生成与管理 `.ghosthand.env`，跳过 `AGENTS.md` 且不新建 `.gitignore`，但若目标目录已存在 `.gitignore` 仍会执行只读安全提醒（`--env-only` 与 `--with-skill` 互斥，可与 `--no-agents`、`--no-gitignore` 幂等组合）。传 `--with-skill` 同时写入项目级 Skill（`<目标目录>/.agents/skills/ghosthand/SKILL.md` 与 `REFERENCE.md`）。已有 `.gitignore` 绝不修改；传 `--no-gitignore` 同时跳过 `.gitignore` 创建与只读 `.ghosthand.env` 检查。

`init` 常用变体：

```powershell
# 本地是源码仓库，远端仅作部署与运维目标
ghosthand init ssh D:\work\local-repo --host prod.example.com --user deploy --root /srv/app --workspace-mode ops-target

# 使用 ~/.ssh/config 别名（含跳板），以 --alias 代替 --host
ghosthand init ssh D:\work\my-app --alias app --root /srv/my-app

# 已有仓库只需配置文件
ghosthand init ssh D:\work\my-app --host dev.example.com --user developer --root /srv/my-app --env-only
```

### Skill 管理机制

安装时加 `--with-skill` 即可装好全局 Skill，也可以单独安装到其他位置：

```powershell
ghosthand skill install                        # 全局：~/.agents/skills/ghosthand/
ghosthand skill install --project .            # 项目级：./.agents/skills/ghosthand/
ghosthand skill install --dir .claude/skills   # 自定义：<dir>/ghosthand/
```

每个已安装的 Skill 由 `<skills_dir>/ghosthand/` 下的两个同级文件组成——精简高频速查 `SKILL.md` 与按需进阶参考 `REFERENCE.md`，均以复制方式落盘（不使用符号链接），并在各自文末附加自校验注释标记（`<!-- ghosthand-managed: sha256=... -->`，不改动 YAML frontmatter）：

- `ghosthand skill status` 同时校验两个托管文件（`--json` 下包含逐文件 `files` 状态表），汇总报告 `not_installed`、`up_to_date`、`outdated`、`modified`、`symlink` 或 `conflict`。
- 两个文件内容均与当前模板一致时幂等（`up_to_date`，并对未带标记的匹配副本自动补齐标记）。
- 未被本地修改的落后副本（`outdated`）——包括仅存在旧版单文件 `SKILL.md` 而缺少 `REFERENCE.md` 的历史安装——在 `skill install`、`install --with-skill`、`init --with-skill` 与 `update` 时均可免 `--force` 自动平滑升级。
- 只要 `SKILL.md` 或 `REFERENCE.md` 任一文件被本地修改（`modified`），默认拒绝覆盖，仅在传 `--force` 时覆盖。
- `ghosthand/`、`SKILL.md` 或 `REFERENCE.md` 为符号链接（含 Windows 目录联接）或路径类型冲突时一律拒绝。
- `ghosthand skill uninstall` 删除 `ghosthand/SKILL.md` 与由 ghosthand 托管的 `ghosthand/REFERENCE.md`，保留用户自建的未托管 `REFERENCE.md` 或其他自定义文件，仅在 `ghosthand/` 目录变空时顺带删除目录。

### 本地 Daemon 与 `config.toml`

- 首次调用 CLI（或幂等执行 `ghosthand daemon start [--json]`）时，以同一可执行文件在后台拉起 `ghosthand __daemon`（不弹控制台窗口，且保留交互式桌面以显示 sudo 审批窗口）。Windows 后台启动会优先尝试附加 `CREATE_BREAKAWAY_FROM_JOB`，使 Daemon 可跨 Agent 单次工具调用保持常驻；若外层 Job Object 禁止脱离（`WinError 5`）则自动干净回退。在阻止 Job 脱离且每次命令结束即回收子进程的严格沙箱中，用户可在外部终端预启动持久 Daemon（`ghosthand daemon start` 或前台 `ghosthand daemon run`）以保持 SSH/WSL 会话常热。
- 监听 `127.0.0.1` 随机端口，状态目录 `%LOCALAPPDATA%\ghosthand\`（POSIX `state_dir()`：`$XDG_RUNTIME_DIR/ghosthand/` 或 `~/.cache/ghosthand/`；可用 `GHOSTHAND_STATE_DIR` 覆盖）存放 `daemon.json`（端口、随机 token、协议版本与运行中构建的指纹）、单实例锁 `daemon.lock` 以及按项目隔离的 `outputs/<project_hash>/` 输出缓存。
- 会话按 `(project_root, env_file)` 独立缓存，`.ghosthand.env`/`.env`、显式 `--env-file`、`config.toml` 或 `~/.ssh/config` 变化时自动重建。配置变化或执行 `daemon reload` 后，新请求立即使用新会话，旧会话等其在途请求结束后再关闭；`daemon stop` 仍会强制收尾。
- Daemon 生命周期子命令（`ghosthand daemon <action> [--json]`）：`start` 幂等确保后台 Daemon 运行并返回状态；`status` 显示运行时长、空闲时长、版本、各会话连接状态（`--env-file` 会话同时展示 `env_file`）、`config.toml` 解析/校验报错，并在运行中 Daemon 与当前 CLI 的版本、commit 或构建不一致时提示重启；`reload` 先校验 `config.toml` 再重置会话池（保留磁盘上的 `output_id` 缓存）；`stop` 关闭后台 Daemon；`run` 在前台运行 Daemon。
- Daemon 空闲超过 `idle_timeout_seconds`（默认 1200 秒 / 20 分钟）后自动退出，请求进行中绝不退出。手动替换二进制后执行 `ghosthand daemon stop`，下次调用即启动新构建。
- 用户级策略文件：`%APPDATA%\ghosthand\config.toml`（POSIX：`$XDG_CONFIG_HOME/ghosthand/config.toml` 或 `~/.config/ghosthand/config.toml`），未知键或非法取值统一报 `CONFIG_INVALID`。
- 查看与编辑：`ghosthand config path [--json]` 只读查看按当前环境解析后的真实落盘路径；`ghosthand config open [--json]` 在文件缺失时生成默认模板并用外部编辑器打开（优先 `VISUAL`/`EDITOR`，未设置时 Windows 使用默认关联并回退 `notepad.exe`，macOS 使用 `open -t`，Linux 使用 `xdg-open`）。配置目录是符号链接或 Windows 目录联接时，`install` 与 `config open` 会拒绝使用。运行中 Daemon 实际使用的路径以 `ghosthand daemon status` 显示的 `config` 为准。

```toml
enable_sudo = false                      # 默认全局关闭；设为 true 为所有项目启用 `ghosthand sudo`
# sudo_projects = ["D:/work/my-app"]     # 或仅对指定项目根目录启用
idle_timeout_seconds = 1200              # Daemon 空闲自动退出秒数
```

`sudo` 的启用策略：

- 仅当 `enable_sudo = true` 或项目规范化路径命中 `sudo_projects` 时启用。
- ghosthand 不提供任何用于开启 `sudo` 的命令行参数、环境变量开关或项目配置项，策略只从用户级 `config.toml` 读取。
- `config.toml` 的位置遵循启动 Daemon 时的 `APPDATA`（POSIX 为 `XDG_CONFIG_HOME`）。能以同一用户身份运行的程序可以修改该文件，或换一个位置启动 Daemon，因此这项策略不能防御同一用户下的恶意程序。
- 无论如何启用，每次提权仍需在桌面窗口审批。

### 版本诊断与原地更新

- `ghosthand -V` / `ghosthand --version [--json]`：极速版本号（零子进程、零网络、不拉起 Daemon）。
- `ghosthand version [--json]`：输出版本、Git commit、构建日期、Go 版本与平台、可执行文件路径及运行中 Daemon 状态。
- `ghosthand update --check [--json]`：查询 GitHub 最新发布，报告 `up_to_date` 或 `update_available`，不下载、不停 Daemon、不改 Skill。
- `ghosthand update [--with-skill | --no-skill] [--force] [--json]` 将当前可执行文件替换为最新发布：
  1. 经 HTTPS 从 GitHub 下载对应系统的压缩包，并按 `SHA256SUMS` 校验。
  2. 对新二进制执行 `--version` 冒烟校验。
  3. 停止空闲 Daemon 并阻止其重新启动（有在途请求时报 `DAEMON_BUSY`）。
  4. 原子替换可执行文件；此前任一步失败都会保留旧二进制。
  5. 更新已安装且未修改的全局 Skill。本地修改过的 Skill 会保留并告警，传 `--force` 才覆盖；`--with-skill` 在缺失时安装，`--no-skill` 跳过此步。
- 校验的局限：`SHA256SUMS` 与压缩包来自同一发布，只能发现下载损坏，不能证明发布者身份。
- 平台：预编译二进制覆盖 Windows x64 以及 Linux、macOS 的 x64/arm64。其他平台上 `update` 报 `UPDATE_UNSUPPORTED`，请改为从源码构建。
- 可执行文件位置：运行中可执行文件的路径是符号链接或不是常规文件时，`update` 报 `UPDATE_FAILED`，请从其真实位置运行 `ghosthand update`。

## WSL 模式边界

- 默认 `root` 用户：未指定 `WSL_USER` 且发行版默认用户为 `root` 时，普通工具本身即具 `root` 权限。
- Windows interop 与 `/mnt/*`：`search`、超时清理与后台任务会从 `PATH` 中过滤 `9p`/`drvfs` 挂载目录；`exec` 保留发行版默认 `PATH`。
- DrvFs 原子写：位于 `/mnt/*` 且不支持硬链和 `renameat2(RENAME_NOREPLACE)` 的文件系统上，新建或 `create_only` 写入严格报 `ATOMIC_UNSUPPORTED`，不会静默覆盖。
- WSL2 空闲休眠：若触发空闲休眠或执行 `wsl --shutdown`，后台任务会终止并变为 `lost`。停止 Daemon 绝不调用 `wsl --shutdown`/`--terminate`。

## 提权与桌面审批（`sudo`）细节

- 固定无人值守操作：由管理员在目标机为固定封装脚本配置精确 `NOPASSWD` sudoers 规则，通过 `exec` 调用 `sudo -n`。
- 临时 root 命令（`ghosthand sudo`）：要求交互式 Windows 桌面（否则报 `APPROVAL_UNAVAILABLE`），并须在 `config.toml` 中启用，见[本地 Daemon 与 `config.toml`](#本地-daemon-与-configtoml)。Agent 提交首项为绝对路径的 `argv` 数组。
- 审批窗口：Windows 原生对话框，由独立的 `ghosthand __sudo-prompt` 进程显示。窗口列出真实目标（`user@host:port` 或 `wsl:<user>@<distro>`）、`cwd`、超时与全部参数，命令区可滚动，并可在 `Parsed`（按 shell 引用的命令）与 `Raw JSON`（完整请求）之间切换；控制字符、双向控制符与零宽字符以转义形式显示。窗口保持置顶但不抢占键盘焦点，未激活时闪烁任务栏图标。
- 窗口外观：跟随 Windows 应用的深浅色与高对比度主题；可在启动 Daemon 前设置环境变量 `GHOSTHAND_PROMPT_THEME=light` 或 `dark` 强制指定，它只影响外观。
- 密码框：默认遮盖，点击 `Show` 后以明文显示。
- 回车键：需要密码时，回车为批准，但焦点在 Cancel 上时为取消，在 `Parsed`、`Raw JSON`、`Show` 上时只按下该按钮；无需密码时，初始焦点在 Cancel，回车不能批准，必须点击按钮。
- 审批提示：默认文本模式下，弹窗打开后向 `stderr` 输出 `[ghosthand] waiting for Windows sudo approval (timeout 120s)...`，批准后输出 `[ghosthand] sudo approved; running remote command...`；`--json` 模式不输出这些提示，`stderr` 保持纯 JSON。
- 运行进度：命令输出在结束后才一并返回。在此之前，文本模式会向 `stderr` 输出形如 `[ghosthand] sudo running 35s, 12.3 KiB output; last: Get:12 http://...` 的一行，首次在命令放行 5 秒后，之后间隔翻倍，最长 30 秒。更短的命令没有额外输出，`--json` 模式始终不输出。
  - `last` 是脱敏后的最近一条完整输出行，最长 200 个字符；脱敏需要向后预读，因此可能滞后一两行。
  - `no output yet` 或 `no output for 22s` 不等于命令卡死：许多程序在输出不是终端时会自行缓冲。
- 普通用户：使用 `/usr/bin/sudo -k -S` 随机提示令牌与 `/bin/sh` 放行门控（已在 Ubuntu 22.04、`!use_pty`、单密码 `pam_unix`、无首次 lecture 下验证；不支持 MFA/PTY 交互）。
- WSL 默认 `root`（`uid=0`）：仍需在 Windows 窗口人工点击批准（无密码框），随后经 `/bin/sh` 门控直接执行。
- 状态不确定处理：返回 `process_state=unknown`、超时或取消后，请先通过只读命令核查目标状态再决定是否重试。

## 错误码

错误统一包含 `error_code`、`message` 与 `details`：

- 配置与连接：`CONFIG_MISSING`、`CONFIG_INVALID`、`CONNECTION_FAILED`、`AUTH_FAILED`、`HOST_KEY_FAILED`
- 路径与文件：`INVALID_ARGUMENT`、`PATH_OUTSIDE_ROOT`、`PATH_NOT_FOUND`、`NOT_A_DIRECTORY`、`IS_A_DIRECTORY`、`FILE_TOO_LARGE`、`PERMISSION_DENIED`、`BINARY_FILE`、`NON_UTF8_FILE`、`SHA256_CONFLICT`、`TARGET_EXISTS`、`PATCH_MATCH_FAILED`、`ATOMIC_UNSUPPORTED`、`IO_ERROR`
- 执行与任务：`TIMEOUT`、`EXEC_START_FAILED`、`COMMAND_BLOCKED`、`SEARCH_BACKEND_MISSING`、`SEARCH_FAILED`、`OUTPUT_NOT_FOUND`、`JOB_NOT_FOUND`、`JOB_UNAVAILABLE`
- 提权审批：`SUDO_DISABLED`、`SUDO_BUSY`、`SUDO_NOT_STARTED`、`APPROVAL_CANCELLED`、`APPROVAL_TIMEOUT`、`APPROVAL_UNAVAILABLE`
- 本地 Daemon：`AUTH_FAILED`、`INVALID_REQUEST`、`INTERNAL_ERROR`、`DAEMON_BUSY`、`DAEMON_STOPPING`、`DAEMON_NOT_RUNNING`、`DAEMON_START_FAILED`、`DAEMON_STOP_TIMEOUT`、`DAEMON_CONNECTION_LOST`、`DAEMON_ERROR`
- 安装与 Skill：`INSTALL_FAILED`、`CONFIG_OPEN_FAILED`、`SKILL_CONFLICT`、`SKILL_SYMLINK`、`SKILL_IO_ERROR`
- 更新：`UPDATE_CHECK_FAILED`、`UPDATE_FETCH_FAILED`、`UPDATE_VERIFY_FAILED`、`UPDATE_UNSUPPORTED`、`UPDATE_TIMEOUT`、`UPDATE_FAILED`
