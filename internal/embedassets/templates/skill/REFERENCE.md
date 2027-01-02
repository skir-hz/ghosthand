# Ghosthand 进阶参考（REFERENCE）

本文件为同目录 `SKILL.md` 的按需查阅手册。

## 目录
1. [目标发现、工作模式与路径白名单](#1-目标发现工作模式与路径白名单)
2. [覆盖保护、权限与传输行为矩阵](#2-覆盖保护权限与传输行为矩阵)
3. [输入方式、BOM 与 CRLF 行为矩阵](#3-输入方式bom-与-crlf-行为矩阵)
4. [读取（`read`）、搜索（`search`）与补丁（`patch`）细则](#4-读取read搜索search与补丁patch细则)
5. [命令执行（`exec`）、分页缓存（`output`）与后台任务（`job`）](#5-命令执行exec分页缓存output与后台任务job)
6. [默认阈值、硬上限、退出码与故障恢复](#6-默认阈值硬上限退出码与故障恢复)
7. [审批提权（`sudo`）、Daemon 运维与自管理命令](#7-审批提权sudodaemon-运维与自管理命令)

---

## 1. 目标发现、工作模式与路径白名单

- **项目发现、`-C` 与 `--env-file` 边界**：
  - CLI Daemon **忽略调用方进程环境变量**，仅从 dotenv 文件加载目标配置。
  - `-C <dir>` / `--project-dir <dir>`（默认 `.`）要求为**已存在的本地目录**（路径不存在或指向普通文件时直接报 `INVALID_ARGUMENT`，不会向上误匹配父目录的 `.ghosthand.env`），从该目录向上查找 `.ghosthand.env`（同目录回退 `.env`）。
  - `--env-file <path>` 与 `-C` 互斥：相对路径按调用方当前工作目录解析，**仅读取该单一文件**（不合并 `.ghosthand.env` 或 `.env`），在 Daemon 中拥有独立会话池条目与独立输出缓存，编辑文件后下次请求自动热重载；符号链接会解析到真实目标文件的父目录用于 `sudo_projects` 匹配。
  - `-C` 与 `--env-file` 仅适用于项目命令（`init` 使用自身目标目录参数，`daemon`/`install`/`uninstall`/`skill`/`config`/`version`/`update`/`-V` 均拒绝二者）。所有本地文件参数（`--env-file`、`--from-file`、`--edits-file`、`--input-file`、`push`、`pull`、`sync`）的相对路径均按**调用方当前工作目录**解析，不随 `-C` 变化。
- **工作模式（`GHOSTHAND_MODE`）**：运行态模式由 `.ghosthand.env` 决定，默认 `remote-workspace`（源码与运行环境位于远端 Linux / WSL），可设为 `ops-target`（本地为源码仓库、远端仅作部署运维目标；初始化可传 `ghosthand init <ssh|wsl> --workspace-mode ops-target`）。未显式设置且本地目录疑似源码仓库时，`ghosthand info` 会在文本末尾与 JSON `hint` 字段给出 `ops-target` 提示。
- **`ghosthand info`**：单次只读往返返回 `target`、`transport`（`ssh`/`wsl`）、`mode`、`mode_explicit`、`root`/`configured_root`、`root_exists`、`root_writable`、路径策略、`sudo_enabled`、`output_limit`、`hostname`/`user`/`uid`/`gid`/`is_root`、`os`/`kernel`/`shell`、可用工具（`rg`/`git`/`grep`/`python3`/`sudo`）及 WSL 模式的 `wsl_distro`。建议首次操作用 `ghosthand -C <dir> info --json` 核验。
- **`ghosthand stat <path> [--no-sha256]`**：探测路径类型、字节大小、权限、`uid`/`gid` 与解析后的 `user`/`group`（文本格式 `uid=995(user) gid=994(group)`）、mtime 与常规文件可选 `sha256`；对符号链接额外返回 `symlink_target` 与 `target_type`。路径不存在时报 `PATH_NOT_FOUND`（退出码 1，不返回 `exists=false`）。
- **路径与白名单策略**：
  - 默认允许相对 `REMOTE_PROJECT_ROOT` 的 POSIX 路径（远端 `realpath` 防 `..` 与符号链接越界）及不含 `..`/`\`/`\0` 的显式绝对 POSIX 路径（受远端 OS 用户权限约束）。
  - 配置 `SSH_RESTRICT_TO_ROOT=1` 或非空 `SSH_READONLY_ROOTS` / `SSH_WRITABLE_ROOTS`（JSON 绝对路径数组，后者自动含只读与 `--cwd` 权限）时：项目内必须用相对路径，显式绝对路径必须命中对应白名单根目录（`stat`/`ls`/`read`/`search`/`pull` 走只读白名单，`write`/`patch`/`push`/`sync`/`--cwd` 走可写白名单）。
  - 命令黑名单 `SSH_COMMAND_BLACKLIST` 为 Go RE2 正则的 JSON 数组：不支持前后行断言、反向引用与 `{,n}`，`\d`/`\w`/`\s`/`\b` 仅匹配 ASCII；非法规则加载时报 `CONFIG_INVALID` 并指明规则。匹配时另对去掉末尾一个换行的命令复验一次。
  - 边界声明：白名单仅校验工具路径与起始 `--cwd`，**不对已执行 Shell 命令内部的文件访问构成沙箱**。

---

## 2. 覆盖保护、权限与传输行为矩阵

| 命令 | 默认覆盖行为 | 可选保护/控制选项 | 新建默认权限 | 覆盖已有文件权限/属主 |
| --- | --- | --- | --- | --- |
| `write` | 允许覆盖 | `--sha256`（乐观锁）、`--create-only`（互斥） | `0644` | 尽量保留原权限与属主（视文件系统支持） |
| `patch` | 必须持锁 | 强制 `--sha256` | 不适用（仅改已有文件） | 尽量保留原权限与属主 |
| `push` | **默认覆盖常规文件** | `--sha256`、`--create-only`、`--force`（三者互斥；`--force` 仅显式标明默认行为） | `0644`（可用 `--mode` 覆盖） | 尽量保留原权限与属主（`--mode` 可覆盖权限） |
| `pull` | **拒绝覆盖本地文件** | `--force`（允许覆盖本地） | 本地默认 | 不保留远端 `uid`/`gid` 与权限 |
| `sync` | 增量新建+覆盖 | `--dry-run`、`--delete`、`--exclude`、`--chown`、`--mode`、`--concurrency` | Linux/POSIX 保留本地可执行位为 `0755`，其余 `0644`；**Windows 端新建一律 `0644`**（需可执行传 `--mode 0755`） | 覆盖保留原权限与属主；`--mode` 仅作用于本次上传文件；`--chown` 仅作用于目标根目录、新建子目录与本次上传文件（不改未变动文件） |

### 原子写入、DrvFs 与 `sync` 关键规则
- **拒绝符号链接与 DrvFs 边界**：`write`/`patch`/`push`/`sync` 均拒绝目标符号链接，经同目录 `0600` 临时文件原子重命名提交。WSL `/mnt/*`（DrvFs）若同时不支持硬链接与 `renameat2(RENAME_NOREPLACE)`，**所有新建文件写入**（不仅是 `--create-only`）都会报错 `ATOMIC_UNSUPPORTED`。
- **`sync` 扫描范围与 `--dry-run`**：`sync` **不遵循 `.gitignore`**，会扫描包括隐藏常规文件在内的全部内容（跳过本地符号链接/目录联接并计入 `skipped_symlinks`）。文本输出超过 20 条会截断，完整核对变更清单务必用 `ghosthand sync <src> <dst> --dry-run --json`（并保持与正式执行相同的 `--delete`/`--exclude` 参数）。`--delete` 下会保留命中 `--exclude` 的远端文件与目录，并通过 `deleted_dirs` 报告计划或实际移除的空目录（文本模式下非空时展示 `deleted_dirs=N` 及 `- <dir>/`）。
- **`sync` 阶段顺序与部分状态**：按单文件原子提交，保证 `created -> updated -> deleted` 三阶段顺序（大小写碰撞旧文件在 `--delete` 下前置移除）；并非整目录原子事务，中途失败可能留下部分已提交文件。
- **进度心跳阈值**：`pull`/`push`/`sync` 默认在耗时 `>= 2s` 或文件 `>= 5 MiB` 时按自适应 IEC 单位向 `stderr` 输出节流进度；`--progress` 强制打印（含小文件完成汇总），`--no-progress` 与 `--json` 始终静默。
- **底层传输细节**：SSH `pull`/`push` 大文件自动启用 6 路 SFTP 滑动窗口流水线；SSH 多文件 `sync`（远端有 `python3`）优先走单通道流式接收器（`dir_fd` 锚定、提交前 `fchown`/`fchmod` 并剥离变更属主后的 `setuid`/`setgid`），握手前失败自动回退有界并发 SFTP（`--concurrency 1..16`，默认 `4`）；WSL 走串行 `wsl_fs.py` RPC（JSON `transfer_mode` 仍标记为 `sftp`，无传输为 `none`）。

### 本地文件名与缺失父目录
- `patch` 的目标父目录缺失时，无论缺几级都报 `PATH_NOT_FOUND`。
- `pull` 自动取名时，Windows 端拒绝保留设备名（如 `NUL`、`CON`），需显式指定本地文件名；`--force` 遇到目标被短暂占用时重试约 0.5 秒。
- `sync` 遇到非 UTF-8 的本地文件名报 `INVALID_ARGUMENT`；流式传输结束后若拿不到远端退出码或关闭超时，按失败处理，请重新 `--dry-run` 核对。

---

## 3. 输入方式、BOM 与 CRLF 行为矩阵

| 用途 | 参数入口 | UTF-8 BOM 处理 | CRLF 处理 | 备注 |
| --- | --- | --- | --- | --- |
| `exec` / `job start` 命令脚本 | `--stdin`、`--stdin-b64`、`--command-b64`、`--from-file` | 自动剥离 | **转为 LF** | 与位置命令参数互斥；单位置词默认按 shell 执行（`--argv` 强制逐词引用），2+ 词默认逐词引用（`--shell` 强制空格拼接） |
| `exec` 独立标准输入 | `--input`、`--input-stdin`、`--input-stdin-b64`、`--input-file` | `--input-stdin` 剥离外层 BOM；`--input-stdin-b64` 仅剥离外层 Base64 流 BOM，保留解码后内部字节；`--input-file` 精确原样 | **原样保留** | 四者互斥；`--input-stdin*` 不可与传命令的 `--stdin*` 同用（`job start` 不支持 `--input*`） |
| `write` 文件内容 | `--stdin`、`--stdin-b64`、`--from-file`、`--content` | `--stdin` 剥离 BOM；`--stdin-b64` 仅剥离外层 Base64 流 BOM；`--from-file` 精确原样 | **全部原样保留** | **PowerShell 管道 `--stdin` 会带 CRLF 与尾换行**；写 Linux LF 文件请用 `--stdin-b64` 或 `--from-file` |
| `patch` 批量/Diff | `--stdin`、`--stdin-b64`、`--edits-file`（搭配可选 `--unified`） | 剥离 BOM | JSON 保留原值；`--unified` **转为 LF** | `--unified` 仅适用于远端 LF 文件；远端 `eol=crlf` 文件请用 JSON 数组或 `--old-b64`/`--new-b64` |
| `patch` 单处替换 | `--old`/`--old-b64` + `--new`/`--new-b64`/`--delete` | 精确原样 | 精确原样 | `old`/`new` 与 `*-b64` 可自由混搭 |

- **前导 `-` 参数值**：`-e`/`--pattern`、`-g`/`--glob`、`--old`、`--new`、`--content`、`--input` 可直接跟普通 `-foo` 值；但若值本身是 `--` 或与该子命令的**已知选项同名**（如 `search -e -i`、`patch --old --delete`、`write --content --json`），必须写成 `=` 形式（`-e=-i`、`--input=--`）、置入 `--` 之后或改用 `*-b64`。
- **长选项须写全称**：不接受缩写（如 `--js`），开关不接受 `=true`；`-g`、`-e` 等漏写参数值时报用法错误（退出码 `2`）。
- **输出编码**：重定向与管道输出固定为 UTF-8（LF）。PowerShell 5.1 按控制台代码页（中文系统默认 936）解码，捕获中文前先执行 `[Console]::OutputEncoding = [Text.Encoding]::UTF8`；PowerShell 7 在控制台代码页不是 65001 时同样需要。
- **dotenv 语法**：值支持单双引号、`export`、行内 `#` 注释与多行，不做变量插值；单引号包裹的键不能跨行。
- **选项顺序**：`exec`、`job start`、`sudo` 的全部 ghosthand 选项必须放在远端命令（及 `--`）之前。

---

## 4. 读取（`read`）、搜索（`search`）与补丁（`patch`）细则

- **单文件与批量 `read`**：
  - 单文件行区间默认 200 行窗口（自 `--start-line` 起算），与字符预算相互独立：`--max-chars` 不放宽行数，长文件须同时传 `--end-line`（可超过总行数）；未传 `--end-line` 且窗口后仍有内容时，文本输出末尾以 `[default 200-line window; ...]` 提示后续参数（`--json` 无此提示，比较 `end_line` 与 `total_lines`）。要求 32 MiB 以内无 NUL 的严格 UTF-8 文本，首行返回全文件 `sha256`（非 LF 标注 `eol=crlf`/`mixed`）；支持 `--max-chars N`（`>= 100`，默认 `SSH_MAX_OUTPUT_CHARS`，可放宽至 `max(SSH_MAX_OUTPUT_CHARS, 200000)`，超限钳制并在头信息与 JSON `max_chars_clamped_from` 中显式提示）。
  - 批量读取（`ghosthand read p1 p2 ... [--end-line M] [--max-chars N]`，1–20 个文件，CLI 对整批共用同一 `--start-line`/`--end-line`，默认每个文件各 200 行窗口）：共享字符预算（默认 `SSH_MAX_OUTPUT_CHARS`，`--max-chars >= 100` 可放宽至 `max(SSH_MAX_OUTPUT_CHARS, 200000)`，超限钳制并显式提示），截断按行边界对齐并标记 `budget_exhausted=true` 同时保留 `sha256`。非法参数整批报错；运行时单文件错误隔离记录在 `files[].ok=false` 与 `failed` 中，CLI 仍输出全部成功条目但退出码为 `1`。
  - 尾部模式（`--tail-lines` 1–100,000 反向最多扫 4 MiB；`--tail-bytes` 1–4 MiB；仅限单文件，与行号/`-n` 互斥；支持 `--max-chars`）：绕过 32 MiB 限制、容错解码 UTF-8（仍拒 `BINARY_FILE`）、`sha256=none`（不可用于 `patch`），超预算优先保留最新末尾。
- **`search` 兼容与截断**：
  - 优先 `rg`，缺失回退 `git grep`（同命令内自动探测旧版 `rg < 13` / `< 0.8.1` 与 `git < 2.19` 参数，遵循忽略规则），两者均缺失时回退第三级 `grep`（兼容 GNU 与 BusyBox `grep`/`awk`，**不遵循 `.gitignore`**，且传入 `-g`/`--glob` 时直接报 `SEARCH_BACKEND_MISSING` 提示需 `rg` 或 `git`）；支持多位置路径与重复 `-g`/`--glob`（`!` 排除，拒含 `..`）。
  - 超过 500 字符的长行围绕匹配处截取；`-E` 正则含 RE2 不支持的语法时改从行首（或远端已截取处）截取，不影响匹配结果本身。
  - 隐藏路径作为搜索起点时自动包含隐藏项；`--include-hidden` 默认仍排除 `.git/`（除非显式指定 `.git`）。无匹配时退出码仍为 `0`。
- **`patch --unified` 规范**：
  - 支持标准 `@@ -a,b +c,d @@` 与简写 `@@` hunk；手写补丁推荐简写 `@@` 避免行计数失配。空上下文行须保留前导空格 `" "`；支持 `\ No newline at end of file`；每个 hunk 须至少包含上下文或删除行且仅限单文件。

---

## 5. 命令执行（`exec`）、分页缓存（`output`）与后台任务（`job`）

- **Shell 与流行为**：`exec` 与 `job start` 均优先使用远端 POSIX 登录 Shell（`$SHELL` 基名属于 `sh`/`dash`/`bash`/`zsh`/`ash`/`ksh` 等受支持列表时启用，`fish`/`csh` 等非 POSIX Shell 自动回退 `/bin/sh`）。命令正文与工作目录均不出现在 `exec` 包装进程的参数中，命令内 `pgrep -f`/`pkill -f` 按命令用词或项目路径不会匹配到自身；过宽匹配（如 `pkill setsid`）杀掉包装进程而命令仍在运行时，返回 `exit_code=null`、`process_state=still_running`（`timed_out=false`）；Shell 报错可能带 `eval:` 前缀。`exec` 支持 `util-linux setsid --wait` → `python3 -I` → BusyBox `setsid` 三级独立进程组回退（三者均不可用时拒绝启动报 `EXEC_START_FAILED`），超时/中断优先通过 `/proc`（回退 `ps`）与自适应 `sleep` 发 `TERM` -> `KILL` 回收，若清理未确认结束可能返回 `process_state=still_running` 或 `unknown`。默认分离 `stdout`/`stderr`（CLI 先刷 `stdout` 再写 `stderr`；Windows 下按原始 LF 输出不做 `\r\n` 转换）；`exec --merge-stderr` 在 PGID 握手后于远端合并 `2>&1`。
- **截断句柄与落盘缓存（`output_id`）**：
  - 未截断且 `exit_code=0` 的 `exec` 保持纯原始 `stdout`；发生截断时在首行打印 `[truncated ... output_id=...]`，`output`/`job status` 也在正文前首行打印 `# ...` 分页头，避免外层终端尾部截断丢失句柄。
  - `ghosthand output <id> [--stream stderr] --omitted-only [--offset N] [--length 8000]` 仅分页读取中间省略段（按行边界对齐）；`--length` 与 `--max-chars` 同义（不可同用），默认每页 `min(8000, SSH_MAX_OUTPUT_CHARS)`，缓存中可读的省略内容超过 `8000` 字符时截断提示会附 `one page: add --length N`，照此可一页读完。
  - Daemon 模式下按规范化本地项目根目录（使用 `--env-file` 时按规范化配置文件路径）隔离落盘于 `state_dir()/outputs/<project_hash>/<output_id>.json`（原子 `0600` 写入、8 条 FIFO、1 小时 TTL；缓存目录是符号链接或 Windows 重解析点时不落盘，仅驻留 Daemon 内存），跨 Daemon 重启、`daemon reload` 或 Windows Job Object 终止仍可读，且无 Daemon 运行时在当前进程直接读取本地磁盘缓存。
- **后台任务（`job`）**：
  - 依赖远端 Python 3.8+（直接扫描 `/proc` 监控进程组，不依赖 `procps`；`python3` 缺失或过旧时自动查找 `python3.8` 至 `python3.14`，均不可用时报精确 `JOB_UNAVAILABLE`），状态与日志存于远端 `~/.ghosthand-jobs/`（目录 `0700`、文件 `0600`，日志保留前 256 KiB）。
  - 监控进程是远端 `python3`：`pkill python3`/`pkill -f python` 会杀掉它，任务变为 `lost` 而命令可能仍在运行，请用更具体的匹配或 PID。
  - **日志保密注意**：远端磁盘中保存的是**原始合并输出**，仅在 `job status`/`job list` 返回时执行脱敏——切勿让后台任务把口令、Token 或私钥打印到输出中。
  - `job status <id> --tail-lines 0` 仅不返回日志正文，仍统计 `available_chars`（便于轻量轮询状态与退出码）；`--tail-lines` 不可与显式 `--offset`/`--length`/`--max-chars` 混用。
  - `job status`/`job list` 最多等待远端 30 秒（其余 `job` 动作 15 秒）；超时报 `TIMEOUT` 并附 `Recovery: ...`（`--json` 为 `details.recovery`），通常是目标负载过高，不代表任务失败，稍后重试该查询即可，不要因此重新 `job start`。
  - `job prune` 中 `--keep` 与 `--older-than-days` 同时传入时按 **OR（满足任一即删除）** 组合，`--all` 与前两者互斥；运行中任务绝不会被删除。WSL2 触发空闲休眠或 `wsl --shutdown` 后，运行中任务会变为 `lost`。

---

## 6. 默认阈值、硬上限、退出码与故障恢复

### 默认阈值与硬上限
| 模块 | 默认值 | 上限 / 关键约束 |
| --- | --- | --- |
| `ls` | `100` 条 | `1..500` 条 |
| `search` | `50` 条，超时 `30s` | 单行超 `500` 字符按匹配居中截断 |
| `read` | `200` 行，预算 `SSH_MAX_OUTPUT_CHARS`（`12000`） | 全量上限 `32 MiB`；批量 `1..20` 文件；单/多文件 `--max-chars >= 100` 可放宽至 `max(SSH_MAX_OUTPUT_CHARS, 200000)`（超限钳制并提示）；`--tail-lines` `1..100000` / `--tail-bytes` `1..4 MiB` |
| `exec` / `output` | `exec` 超时 `30s`，预览默认 `SSH_MAX_OUTPUT_CHARS`（`12000`），分页默认 `min(8000, SSH_MAX_OUTPUT_CHARS)` | `--max-output-chars >= 100`、`output --length`（同 `--max-chars`）`>= 1` 均可按次放宽至 `max(SSH_MAX_OUTPUT_CHARS, 200000)`（超限钳制并显式提示）；单流缓存前 `200,000` 字符（8 条 FIFO，1 小时 TTL） |
| `job` | `list` `50` 条，`prune` 保留 `20` 条，日志分页默认 `min(8000, SSH_MAX_OUTPUT_CHARS)` | 远端原始日志保留前 `256 KiB`；`job status --length`（同 `--max-chars`）`>= 1` 可放宽至 `max(SSH_MAX_OUTPUT_CHARS, 200000)`（超限钳制并提示）；`--tail-lines` 受 `min(output_limit, 16000)` 封顶 |
| `sudo` | 审批窗超时 `120s`，命令执行默认 `30s` | 不支持并发排队（并发报 `SUDO_BUSY`）；干净环境（`env -i`）、`/dev/null` 标准输入 |

### 退出码与常见可恢复错误
- **退出码约定**：`exec`/`sudo` 透传远端退出码（超时或未知状态返回 `1`）；`search` 无命中返回 `0`；批量 `read` 部分失败返回 `1`（`stdout` 仍含成功条目）；命令行用法错误返回 `2`；Ghosthand 结构化错误返回 `1` 并将 `ERROR [<code>]: ...`（或 `--json` 时的纯 JSON 错误对象）输出到 `stderr`。脚本需无歧义区分远端退出码与 Ghosthand 报错时请使用 `--json`。
- **典型错误处置**：
  - `SHA256_CONFLICT` / `TARGET_EXISTS`：重新 `read`/`stat` 核对远端最新内容与哈希后再操作。
  - `PATCH_MATCH_FAILED`：核对报错中的命中次数与 `eol=crlf`/`mixed` 提示，必要时扩大上下文或改用 JSON / `--old-b64`/`--new-b64`。
  - `TIMEOUT` / 断线 / `process_state=unknown|still_running`：先用 `stat`/`read`/`ls`/`exec` 只读核查远端状态，**切勿自动重试变更型操作**；`job status`/`job list` 本身只读，超时后可稍后直接重试。

---

## 7. 审批提权（`sudo`）、Daemon 运维与自管理命令

### `sudo` 审批提权边界
- **启用方式**：仅受用户级 `config.toml` 控制（`enable_sudo = true` 或规范化项目目录命中 `sudo_projects`，用 `ghosthand config path|open` 查看/编辑）。ghosthand 不提供开启提权的参数、环境变量开关或项目配置项；`config.toml` 位置遵循启动 Daemon 时的 `APPDATA`（POSIX 为 `XDG_CONFIG_HOME`），不能防御同一用户下的恶意程序，每次提权仍需桌面审批。
- **调用与审批**：`ghosthand sudo [--cwd DIR] [--timeout SEC] -- /abs/path/to/bin [args...]`，首参必须为绝对路径。SSH 与 WSL 非 root 用户走 `/usr/bin/sudo -k -S` 需输入密码；WSL `uid=0`（含默认 `root` 或显式 `WSL_USER=root`）仍弹 Windows 审批窗但为**无密码点击确认**。文本模式下弹窗期间向 `stderr` 输出 `[ghosthand] waiting for Windows sudo approval (timeout 120s)...` 与 `[ghosthand] sudo approved; running remote command...`；`--json` 模式下不输出进度提示（成功时 `stderr` 为空）。
- **运行心跳**：输出在命令结束后才返回；文本模式下放行 5 秒后起，按翻倍间隔（最长 30 秒）向 `stderr` 输出 `[ghosthand] sudo running 35s, 12.3 KiB output; last: ...`，`--json` 模式没有。`last` 为脱敏后的最近一条完整行，可能滞后一两行；命令自身缓冲输出时会显示 `no output yet`/`no output for 22s`，不等于卡死，勿据此中断或重复提权。
- **审批窗口**：Windows 原生对话框，在一个可滚动视图中显示目标、`cwd` 与全部参数，控制字符、双向控制符与零宽字符以转义形式显示。需输密码时，回车批准，但焦点在 Cancel 上时回车为取消；无密码确认时默认焦点在 Cancel，且回车不能批准，必须点击。非 Windows 或无交互桌面时报 `APPROVAL_UNAVAILABLE`。

### Daemon、初始化与托管 Skill 维护
- **配置热感知与 Job 脱离**：修改 `.ghosthand.env`/`.env`、显式 `--env-file`、`config.toml` 或 `~/.ssh/config` 后下次请求自动重建会话；`daemon reload` 重置连接池并保留磁盘 `output_id` 缓存（默认空闲 1200s 退出）。两种情况下新请求都立即使用新会话，旧会话等在途请求结束后关闭；`daemon stop` 仍强制收尾。Windows 后台自启动优先尝试 `CREATE_BREAKAWAY_FROM_JOB` 脱离宿主 Job Object；严格沙箱拒绝脱离（`WinError 5`）并在每步后终止子进程时，在外部独立终端预跑 `ghosthand daemon start`（或前台 `daemon run`）即可保持热会话。
- **常用诊断与托管命令**：`ghosthand version` 显示版本、Git 提交、构建日期与 Go 版本；`ghosthand daemon status` 检查活跃会话与配置错误；两者都会提示运行中的 Daemon 是否来自另一构建；`ghosthand init <ssh|wsl> [dir] [--workspace-mode ops-target] [--skip-existing] [--with-skill]` 生成对应 `AGENTS.md`（`--skip-existing` 保留已有文件并补全缺失文件）；`ghosthand skill status|install` 同时校验并保护托管的 `SKILL.md` 与 `REFERENCE.md`（本地修改默认拒绝覆盖，除非 `--force`）。

### 安装、卸载与更新
| 命令 | 行为 |
| --- | --- |
| `ghosthand install [--with-skill] [--force]` | 将当前单文件程序复制到 `~/.local/bin`；Windows 注册用户 `PATH`，其他系统仅提示需加入 `PATH`；缺失时生成默认 `config.toml`（`sudo` 关闭） |
| `ghosthand uninstall` | 停止 Daemon 并删除该程序；`PATH`、`config.toml` 与 Skill 保持不变 |
| `ghosthand update --check` | 只读检查 GitHub 最新发布 |
| `ghosthand update [--with-skill \| --no-skill] [--force]` | 下载并校验 SHA-256 后原子替换程序，再同步已安装且未改动的全局 Skill；Daemon 有在途请求时报 `DAEMON_BUSY` |

- `SHA256SUMS` 与程序包来自同一发布，校验只能发现下载损坏，不能证明来源。
- 目标路径为符号链接或目录时，`install`/`uninstall` 报 `INSTALL_FAILED`，请先自行处理该路径。
- Windows 上旧程序仍在运行时会暂留为 `ghosthand.exe.old`，由下次 `install`/`update`/`uninstall` 清理。
