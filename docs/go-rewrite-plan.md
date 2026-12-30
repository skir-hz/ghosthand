# Ghosthand Go 重构计划（CLI + Skill 单二进制形态）

状态：M5 开发与全量自动化/隔离实机验收已完成；待用户确认版本号、归档 tag、切换 `main` 及本机启动器/全局 Skill 更新
分支：`rewrite/go`（独立 Git worktree 开发，主仓库保持 `main` 作为 Python 参考基线与日常运行环境）
参考基线提交：`573afd5`（Python `v0.9.2`）
目标版本：`0.10.0-dev` -> 全量验收并切换 `main` 后发布 `0.10.0`（或经确认发布 `1.0.0`），同时为 Python 最终版打归档 tag（如 `v0.9.2-python`）

## 1. 重构目标与边界

### 1.1 核心目标
- 将宿主侧（薄 CLI + 本地常驻 Daemon + SSH/WSL 后端 + Windows 原生 Win32 `sudo` 审批弹窗 + 自管理命令）重构为纯 Go 单静态二进制（发布构建 `CGO_ENABLED=0`，要求 Go >= 1.26）。
- 消除 Python 打包与环境碎片化维护成本，实现 ~10-20ms 级 CLI 冷启动、~10-20MB 常驻 Daemon 内存、原生多核并发与零外部运行时依赖。
- 完整保留 `ghosthand` 已沉淀的安全基线、远端零部署边界与 CLI + Skill 工作流体验。

### 1.2 明确保留（100% 复用与嵌入）
- 全部远端零部署助手脚本（统一抽入 `internal/embedassets/scripts/` 并强制 LF 换行，经 `//go:embed` 嵌入）：
  - 独立 Python 3.9+ 模块：`wsl_fs.py`、`linux_job.py`、`linux_sync.py`
  - 原内联在 Python 源码中的远端脚本（M0a 统一抽出并由 Python 基线导出黄金数据校验逐字节一致）：
    - `remote_sync.py`：`_REMOTE_MANIFEST_PY`、`_REMOTE_CHOWN_PY`
    - `remote_exec.py`：三段搜索 awk、`_CANCEL_GROUP`、`_EXEC_PROC_PGID_CHECK`、`_EXEC_PYTHON_LAUNCHER`、`rg`/`git`/`grep` 能力探测
    - `remote_files.py`：SHA-256 与属主探测脚本
    - `remote_info.py`：`_PROBE_SCRIPT`
    - `remote_jobs.py`、`sync_stream.py`、`wsl_backend.py` 的引导脚本与 `sudo.py` 门控脚本
- 托管模板（通过 `//go:embed all:templates` 嵌入 `internal/embedassets/templates/`，强制 LF 换行）：
  - `skill/SKILL.md`、`skill/REFERENCE.md`
  - `ssh/{AGENTS.md,AGENTS.ops-target.md,.ghosthand.env.example}`
  - `wsl/{AGENTS.md,AGENTS.ops-target.md,.ghosthand.env.example}`
- 配置文件契约：
  - 项目配置合并 `.ghosthand.env` 与同目录 `.env`（前者优先；仅前者用于向上查找；两者均计入指纹）
  - 用户级 `%APPDATA%\ghosthand\config.toml`（POSIX 为 `$XDG_CONFIG_HOME/ghosthand/config.toml`）作为 `sudo` 策略唯一来源

### 1.3 明确裁剪
- 不迁移 MCP Server（`server.py`、`mcp_server.py`）与 `pydantic` schema 兼容层。
- 不支持 PuTTY Pageant；SSH Agent 聚焦 Windows 原生 OpenSSH Agent 命名管道（`\\.\pipe\openssh-ssh-agent`）、macOS/Linux `SSH_AUTH_SOCK` 及显式私钥/口令。
- 不迁移 Python 7 种安装态探测与 editable git 自更新；`install`/`update` 精简为单二进制复制/PATH 注册及 GitHub Releases SHA-256 原子替换。

### 1.4 外部契约策略
- 默认兼容现有 14 个核心子命令（`info`/`stat`/`ls`/`search`/`read`/`patch`/`write`/`pull`/`push`/`sync`/`exec`/`output`/`job`/`sudo`）及维护命令（`init`/`skill`/`config`/`daemon`/`install`/`update`/`version`）的核心参数、退出码、JSON 输出字段与错误码。
- 所有有意行为变更必须登记到第 7 节有意偏差表；开发过程中发现的高收益优化先登记到第 8 节待评估优化池，基于实测事实确认后再纳入。

## 2. 架构设计与模块映射

单二进制入口 `cmd/ghosthand/main.go` 承载三种运行模式：
- 默认模式：短命 CLI 客户端，通过 `internal/ipc` 请求本地 Daemon（或直接执行本地维护命令）。
- `ghosthand __daemon`：后台常驻会话池进程，按规范化项目根/配置指纹复用 SSH/WSL 连接，默认空闲 1200 秒自动退出。
- `ghosthand __sudo-prompt`：Windows 独立子进程，通过私有 stdin/stdout 管道与退出码完成人工桌面审批，不常驻 GUI 上下文。

### Python 现状 -> Go 模块映射表

| Python 现有模块 | Go 目标包 | 职责与实现要点 |
| :--- | :--- | :--- |
| `_version.py` | `internal/version` | 版本号单一事实来源，`-ldflags` 注入 Commit/BuildDate 并回退 `debug.ReadBuildInfo()` |
| `errors.py` | `internal/errs` | 结构化 `GhosthandError`（`error_code`/`message`/`details`）与跨后端错误映射 |
| `events.py` | `internal/events` | 经 `context.Context` 传递的流式事件回调（进度与 `sudo` 生命周期通知） |
| `validation.py` + `settings.py` | `internal/config` | 自写 `.ghosthand.env`/`.env` 解析合并、向上查找、指纹、`config.toml` 热加载、路径白名单与参数互斥校验 |
| `ssh_config.py` | `internal/sshcfg` | 自写严格白名单 `~/.ssh/config` 解析（含 `Include` 跟踪），拒绝 `Match`/`ProxyCommand`/跳板嵌套跳转 |
| `ipc.py` | `internal/ipc` | `127.0.0.1` + 随机 token + NDJSON（含可选 `protocol` 版本与开发构建指纹）、`bufio.Reader` 读流、单实例锁、Windows Job Object 脱离拉起 |
| `daemon.py` | `internal/daemon` | 多项目会话池、租约、配置指纹热重载（含 SSH `Include` 文件）、空闲退出、严格可取消白名单 |
| `backend.py` | `internal/backend` | 统一接口 `Connection` / `FileSystem` / `Process`，解耦 SSH 与 WSL（M1 同步用最小 WSL 读写原型校验抽象边界） |
| `project.py`（SSH 部分） | `internal/backend/ssh` | `x/crypto/ssh` + `pkg/sftp`、严格 `known_hosts` 与算法推导、多跳 `ProxyJump`、合并公钥回调、keepalive、只读重连一次 |
| `wsl_backend.py` | `internal/backend/wsl` | `wsl.exe` 调用（`--cd / --exec`、清 `WSLENV`、`WSL_UTF8=1`）、随机 stderr 标记、常驻 `wsl_fs.py` stdio RPC |
| `remote_exec.py` + `exec_output.py` | `internal/ops/exec_core.go` + `exec.go` + `redact.go` + `output_cache.go` | `run_command` 内核、进程组取消、并发收流、Unicode 码点增量 UTF-8 解码、流式脱敏状态机、输出持久化分页 |
| `remote_info.py` | `internal/ops/info.go` | 目标探测、工作模式、权限与可用工具探测 |
| `remote_files.py` + `unified_diff.py` | `internal/ops`（`files.go`、`stat.go`、`read.go`、`lines.go`、`tail.go`、`paths.go` 等） | `ls`/`stat`/`read`（批量+tail）/`write`/`patch`/`pull`/`push` 与路径边界 |
| `remote_exec.py`（`search` 部分） | `internal/ops/search.go` + `search_command.go` + `glob.go` | 远端 rg/git grep/grep 命令生成、输出解析与 glob 判定 |
| `remote_jobs.py` | `internal/ops/jobs.go` | 对接嵌入 `linux_job.py`，实现 `job start/status/kill/list/prune` |
| `remote_sync.py` + `sync_stream.py` | `internal/ops/sync.go` + `sync_glob.go` + `sync_local.go` + `sync_target.go` + `sync_remote.go` + `sync_stream.go` | Go 多核本地扫描哈希 + 远端 manifest + 嵌入 `linux_sync.py` 单通道二进制帧流式推送 + SFTP 回退 |
| `sudo.py` + `sudo_prompt.py` | `internal/ops/sudo.go` + `internal/sudoprompt` | 远端逐字节门控握手 + Windows 纯 Win32 API 独立审批子进程 |
| `cli.py` | `internal/cli` | `pflag` 完整命令树、PowerShell 5.1/7 正交输入、文本/JSON 渲染与退出码 |
| `init.py` + `skill.py` + `install.py` + `update.py` | `internal/manage` + `scripts/release` | `init`/`skill`/`config open` 与精简版单二进制 `install`/`uninstall`/`update`；`scripts/release` 生成五目标发布包与 `SHA256SUMS`，由 `.github/workflows/release.yml` 调用 |
| 远端脚本与模板 | `internal/embedassets` | `//go:embed` 静态嵌入（全部强制 LF，无测试文件混入） |

## 3. 依赖白名单与关键工程规则（开工前写死）

### 3.1 `go.mod` 依赖白名单（Go >= 1.26）
- `github.com/spf13/pflag`（不引入 `cobra`，避免多余子命令与 `mousetrap` 依赖）
- `golang.org/x/crypto`（SSH、`knownhosts`、`agent`）
- `github.com/pkg/sftp`（SFTP 客户端与 `posix-rename` 扩展）
- `golang.org/x/sys`（Win32 API、文件锁、进程创建标志、句柄路径规范化）
- `github.com/BurntSushi/toml`（`config.toml` 解析）
- `github.com/Microsoft/go-winio`（仅用于连接 Windows `\\.\pipe\openssh-ssh-agent`）

### 3.2 关键库行为陷阱与硬性实现约束
1. `x/crypto/ssh` 主机密钥算法与 `known_hosts`：
   - `knownhosts` 不会自动限制 `HostKeyAlgorithms`；连接前须从匹配条目推导算法列表，将 `ssh-rsa` 映射为 `rsa-sha2-512` / `rsa-sha2-256`，`@cert-authority` 条目补入证书算法；保持非 22 端口严格 `[host]:port` 匹配。
2. 握手超时、跳板与 Keepalive：
   - `ClientConfig.Timeout` 仅覆盖 TCP 建连，且跳板 `chanConn.SetReadDeadline` 不支持；每一跳须用 `context` 控制总握手时限 15 秒，超时关闭底层连接中断握手。
   - 自行实现 keepalive：默认 30 秒间隔、连续 3 次无响应断开、`0` 关闭；连接关闭等待上限 5 秒。
3. SSH 认证顺序与合并回调：
   - `x/crypto/ssh` 按认证方法名去重，须将 OpenSSH Agent 与私钥文件合并为单个 `PublicKeysCallback`（agent 在前，默认密钥发现与无口令加密密钥跳过逻辑补齐单测）。
   - 增加受限 `KeyboardInteractive` 回调，仅应答单个密码/口令类提示。
4. `pkg/sftp` 临时文件权限、原子提交与删除边界：
   - 临时文件严格按顺序执行：`O_CREATE|O_EXCL|O_WRONLY` -> 写入任何字节前 `File.Chmod(0600)` -> 写入 -> 先 `Chown` 再 `Chmod` -> 提交；属主无法保留时剥离 setuid/setgid 位。
   - 提交梯度：`create_only` 优先 `hardlink@openssh.com`（不支持则回退普通 `Rename`）；目标原不存在走普通 `Rename`；覆盖已有文件必须走 `PosixRename`（不支持则报 `ATOMIC_UNSUPPORTED`，严禁先删后改名）。
   - `Client.Remove` 失败后会自动尝试 `RemoveDirectory`，须集中封装并在删前做 `Lstat` 类型校验（测试与注释明确说明残余竞态边界）。
   - 上传启用 `UseConcurrentWrites(true)` 保证高 RTT 在途窗口不低于 Python 基线，失败时丢弃临时文件；大目录 `ReadDir` 需做取消与内存上限测试。
5. `pflag` 命令行解析规则：
   - `exec`、`job start`、`sudo` 启用 `SetInterspersed(false)`；用 `ArgsLenAtDash()` 区分“未传命令”与“仅传 `--`”。
   - 对 `-e`/`-g`/`--old`/`--new`/`--content`/`--input` 做漏值保护：后接本命令已知选项名时报用法错误（确需字面值使用 `--old=--new` 形式）。
   - 退出码统一：用法错误 `2`，业务错误 `1`，Ctrl+C `130`，`exec` 透传远端 `1-255`。
6. 字符计数、UTF-8 解码与流式脱敏：
   - 所有 `max_chars`、`max_output_chars`、`offset`、`omitted_range`、200,000 字符捕获上限均按 Unicode 码点（rune）计数，而非字节。
   - 实现增量 UTF-8 解码器，按 Python `errors="replace"` 的最大无效子序列规则输出 U+FFFD，并正确处理跨 chunk 截断。
   - 手写流式脱敏状态机（覆盖跨块 ANSI 剥离、跨块 PEM 私钥识别、凭据前缀识别，不使用 Go `regexp` 不支持的后行断言），严格保持顺序：先脱敏 -> 再折叠 `\r` 重绘 -> 最后截断与落盘。
7. 路径、JSON、子进程与 Daemon 细节：
   - 本地路径规范化（`sudo_projects`/会话键/输出缓存）：Windows 上优先使用 `GetFinalPathNameByHandle`（处理短路径/junction/大小写），无法规范化时对 `sudo_projects` 按未授权处理。
   - 远端路径一律使用标准库 `path` 包，且必须先拒绝 `..` 段再执行清理。
   - JSON 编码禁用 HTML 转义（`SetEscapeHTML(false)`），请求反序列化使用类型化结构 + `DisallowUnknownFields`，流读取使用 `bufio.Reader`（禁止使用默认 64 KiB 上限的 `bufio.Scanner`）。
   - 所有后台/辅助子进程在 Windows 上设置 `CREATE_NO_WINDOW`，`exec.Cmd` 配置 `WaitDelay`，并发读尽 stdout/stderr 后再 `Wait`；SSH `ExitMissingError` 映射为未知状态，绝不当作退出码 0。
   - `daemon.json` 顶层增加可选 `protocol` 版本与可执行文件构建指纹（路径+大小+mtime），解决开发期常驻 `0.10.0-dev` 重编译误连旧进程及与旧 Python Daemon 共存切换问题。
   - Win32 弹窗子进程在整个窗口生命周期保持 `runtime.LockOSThread()`、回调单次创建、`IsDialogMessage` 处理 Tab/Esc 并显式配置 DPI 感知。

## 4. 高危契约验收清单（严禁回归）

1. `known_hosts` 严格 `[host]:port` 匹配并推导 `HostKeyAlgorithms`，绝不静默回退 22 端口记录。
2. `~/.ssh/config` 仅解析白名单指令（`Host`/`Include`/`HostName`/`User`/`Port`/`IdentityFile`/`ProxyJump`），遇 `Match`/`ProxyCommand`/跳板嵌套 `ProxyJump` 立即报 `CONFIG_INVALID`；目标口令/密码绝不传给跳板节点；实际读取的 `Include` 文件纳入会话配置指纹。
3. 项目配置合并 `.ghosthand.env` 与 `.env`（前者优先、仅前者用于向上查找、两者均计指纹）；Daemon 不读取调用方进程环境变量（`process_env=False`）；严格校验 WSL/SSH 互斥与 `SSH_RESTRICT_TO_ROOT=0`/白名单冲突；dotenv 语法（`export`、引号转义、行内 `#`、多行、无值键、无变量插值）与 `python-dotenv` 黄金数据一致。
4. 断连可取消集合正面清单固定为：`info`、`ls`、`stat`、`search`、`read`、`read_files`、`pull`、`exec`、`output`、`job_status`、`job_list`、`sudo`，外加 `dry_run=true` 的 `sync`；其余写/非幂等操作断连绝不取消或重试。
5. 写入保护：`write`/`patch`/`push` 遵循原子写与 `expected_sha256` / `create_only`；`pull` 未传 `--force` 拒绝覆盖本地文件；`push` 默认覆盖常规文件。
6. `exec` 超时返回正常结果对象（`timed_out=true`、`exit_code=null`、`error_code=TIMEOUT`），`process_state` 按清理结果取 `terminated`/`still_running`/`unknown`（正常结束为 `exited`）；CLI 断连时取消并清理远端进程组；任何情况绝不自动重跑命令。
7. `config.toml` 的位置由 Daemon 启动时环境决定，内容每次请求按文件指纹热加载；解析失败或出现未知键时每次请求均报 `CONFIG_INVALID` 且绝不沿用旧授权；变更后会话退役重建；禁止任何 CLI/环境变量/`.ghosthand.env` 提权开关。
8. `sudo` 审批弹窗防欺骗：`visible_line` 显式转义控制字符、不可打印字符、双向控制符与零宽字符；免密模式禁用回车确认且默认焦点在 Cancel；非交互桌面返回退出码 `2`，超时返回 `3`，取消返回 `4`；密码仅在远端逐字节门控匹配时单次写入且绝不入日志。
9. WSL 完整契约：`wsl.exe` 固定带 `--cd / --exec`、清 `WSLENV`、设 `WSL_UTF8=1`；随机标记分隔启动诊断与 Linux stderr；辅助命令用 `clean_path`、用户命令保留原 PATH；退出码不在 `0-255` 视为 `wsl.exe` 故障；RPC 中途取消必须标记管道损坏并重建；先清理 Linux 进程组再结束 `wsl.exe`；WSL 下 `sync` 不走流式通道且并发固定为 `1`。
10. Daemon 后台进程脱离外层 Windows Job Object（`CREATE_BREAKAWAY_FROM_JOB`，受限时降级），工作目录固定在 `state_dir`；Windows 上锁文件偏移 0 的 1 字节以保持跨版本锁兼容。

## 5. 分阶段实施路线与硬验收门槛

### 通用校验门槛（每里程碑必过）
- 必跑：`gofmt` 无差异、`go vet ./...`、`CGO_ENABLED=0 go test ./...`
- 并发相关改动及每个里程碑收尾必跑：`CGO_ENABLED=1 go test -race ./...`（无本机 C 编译器则在 WSL 执行，绝不跳过）
- 跨平台校验：`GOOS=windows`、`GOOS=linux`、`GOOS=darwin` 均以 `CGO_ENABLED=0` 执行 `go build ./...` 与 `go vet ./...`；阶段收尾用 `GOOS=linux go test -c` 在本机 WSL 运行 POSIX 行为测试

### 里程碑清单

| 阶段 | 状态 | 核心交付 | 专项硬验收门槛 |
| :--- | :--- | :--- | :--- |
| **准备阶段** | 已完成 | 独立工作树与 `rewrite/go` 分支、骨架修正（`.gitignore`/`.gitattributes`/`go 1.26`/`ReadBuildInfo`）、计划与 `AGENTS.md` 定稿 | 三平台零 CGO 编译通过、嵌入文件零 `\r`、入口源码未被忽略、用户最终确认 |
| **M0a** | 已完成 | 抽取全部内联远端脚本至 `internal/embedassets/scripts/`；迁入 3 个远端脚本独立 Python 单测（放独立测试目录，不混入 `scripts/`）；从基线 `573afd5` 导出黄金数据到 `testdata/`（脱敏、分页、glob、unified diff、dotenv、远端命令字符串） | 干净检出可构建；嵌入文件清单白名单与零 `\r` 断言全绿；远端脚本单测在 WSL 通过 |
| **M0b** | 已完成 | `internal/errs`/`events`/`config`/`ipc`/`daemon` 空壳；**完整 `pflag` CLI 参数解析树**（所有 14 业务命令 + 维护命令，支持假 Daemon 联调） | 假 Daemon 双 CLI 契约对照全绿；`ghosthand -V` < 25ms、`daemon status` < 30ms；Windows PS 5.1/7 × 代码页 936/65001 中文管道实测完成 |
| **M1a** | 已完成 | `internal/sshcfg`、`internal/backend` 接口、`internal/backend/ssh`（连接、多跳、算法推导、合并公钥回调、keepalive、`pkg/sftp` 封装），同步以最小 WSL 读写原型校验 `backend` 抽象无 SSH 偏向 | Go 进程内真实 `sshd`/SFTP 测试覆盖单跳/多跳/非 22 端口拒绝/握手超时/凭证隔离/断线重连；隔离连接 `<target-a>`、`<target-b>` 只读探测通过 |
| **M1b** | 已完成 | `exec` 内核（`run_command`、三级进程组隔离与取消、并发收流、增量 UTF-8 码点解码、流式脱敏状态机、黑名单正则）；Win32 `sudo` 弹窗可行性原型（独立窗口消息循环 + 管道通信） | 流式脱敏“逐字节任意切块等价整块”测试全绿；取消后远端无残留进程组；Win32 原型可在交互桌面正常启停并回传退出码 |
| **M2a** | 已完成 | 只读业务命令：`info`、`ls`、`stat`、`search`、`read`（含多文件批量与 tail） | Go 进程内 `sshd` 测试全绿；与 Python 基线在 `<target-a>`、`<target-b>` 差分输出一致 |
| **M2b** | 已完成 | 文件变更与传输：`write`、`patch`、`push`、`pull`（`UseConcurrentWrites(true)` 流水线与完整原子提交梯度） | 原子提交/SHA-256 冲突/`create_only`/符号链接逃逸单测全绿；同主机 `push`/`pull` 吞吐不低于 Python 基线 |
| **M3a** | 已完成 | 对外命令：`exec`、`output` 分页持久化、`job start/status/kill/list/prune` | 大输出截断续读、脱敏、超时 `process_state` 与 `job` 全生命周期测试全绿 |
| **M3b** | 已完成 | `sync`（Go 多核本地哈希 + 远端 manifest + `linux_sync.py` 单通道流式帧 + SFTP 回退 + 进度心跳 + 取消边界） | 流式、回退、部分失败、`--dry-run` 取消与高 RTT 隔离目录吞吐实测通过 |
| **M4a** | 已完成 | `internal/backend/wsl` 完整实现（`wsl.exe` 全部契约 + 常驻 `wsl_fs.py` RPC + 异常破坏重建） | 本机 WSL2 端到端集成测试全绿（含 SIGKILL 杀 `wsl_fs.py` 后只读重连、DrvFs 语义、WSL sync 并发=1） |
| **M4b** | 已完成 | `internal/ops/sudo.go`（逐字节门控 + `config.toml` 热加载）+ `internal/sudoprompt` 完整 Win32 审批弹窗 | 第 4 节第 7/8 条全过；真机交互桌面审批 + WSL 隔离 SSH `sudo` 端到端测试通过 |
| **M5** | 开发完成，待切换 | 自管理命令（`init`/`skill`/`config`/`install`/`update`）、三平台 GitHub Releases 打包与校验文件流水线、双壳全量回归、文档与模板同步、切换 `main` | 干净 Windows 环境安装演练 + 旧 Python Daemon 共存平滑切换 + 模板预算校验全绿；经用户确认后打 `v0.9.2-python` 归档 tag 并切换 `main` |

## 6. 双版本对照与防漂移机制

1. 冻结参考基线：以 `573afd5` 为基线；此后若 `main` 有新修复，逐条登记到下方待移植表，避免目标漂移。
2. 假 Daemon 锁定 CLI 契约（M0b 起启用）：测试进程持有临时 `state_dir` 锁并写 `daemon.json`，捕获收到的 `action` 与 `params`，用 Python CLI 与 Go CLI 跑同一批命令对比请求。
3. 交叉联调验证（M1-M4）：在保持 NDJSON v1 兼容与 Windows 偏移 0 单字节锁一致前提下，可用 Python CLI 调 Go Daemon 验后端，用 Go CLI 调 Python Daemon 验渲染。
4. 黄金数据驱动：在 `testdata/` 固化 Python 基线导出的脱敏、分页、glob、unified diff、dotenv 解析与远端命令字符串（记录来源 commit）。
5. 端到端差分工具：同一命令在两个隔离目录跑两版，归一化 `request_id`/`output_id`/`job_id`/`duration_ms`/`mtime`/临时路径后，仅放行第 7 节有意偏差表内的差异。

### 基线 `573afd5` 后待移植变更表（当前为空）

| `main` Commit | 摘要 | 影响模块 | 移植状态 |
| :--- | :--- | :--- | :--- |
| （暂无） | - | - | - |

## 7. 有意偏差表（已确认的合理差异）

| 编号 | 领域 | Python 基线行为 | Go 重构版行为 | 理由与文档同步 |
| :--- | :--- | :--- | :--- | :--- |
| D-01 | `SSH_COMMAND_BLACKLIST` | Python `re` 语法（支持后行断言、反向引用、`{,n}`、Unicode `\d`/`\w`/`\s`/`\b`，`$` 匹配末尾 `\n`） | Go `regexp`（RE2，ASCII `\d`/`\w`/`\s`/`\b`、不支持 `{,n}`）；不支持的规则加载时报 `CONFIG_INVALID` 并指明规则；匹配前去末尾换行复验一次 | Go 标准库 RE2 保证线性时间无 ReDoS；须同步更新配置文档 |
| D-02 | Windows 管道输出编码 | 非 TTY 管道按系统 ANSI 代码页（如 936/GBK）输出 | 管道输出固定为 UTF-8（代码页 936 下在 PowerShell 捕获变量须先设 `[Console]::OutputEncoding = [Text.Encoding]::UTF8`） | 消除 Windows 936/65001 乱码割裂，对齐 PowerShell UTF-8 与 Agent 消费；M0b 双壳实测并写入 `SKILL.md`/文档 |
| D-03 | Windows `sudo` 弹窗首版视图 | 首版含 Parsed / Raw 双视图切换与深浅色主题；密码模式下回车始终触发批准 | M1b/M4b 首版提供一个可完整滚动查看目标/`cwd`/全部转义参数的原生视图，安全校验与防欺骗 100% 等价（密码模式下焦点移至 Cancel 时按回车遵循原生 Win32 约定触发取消，免密模式严格禁止回车批准）；Raw 切换与深浅主题打磨列为二期 | 降低首次交付风险，保障安全与功能优先闭环 |
| D-04 | SSH Agent 与密钥范围 | 经 `pywin32` 附带支持 PuTTY Pageant；AsyncSSH 额外支持 PKCS#8 加密私钥与自动加载 `-cert.pub` 用户证书 | 仅支持 Windows 原生 OpenSSH Agent 命名管道、Unix `SSH_AUTH_SOCK` 与标准 OpenSSH/PEM 私钥及口令（暂不自动加载 `-cert.pub` 或 PKCS#8 加密私钥） | 去掉冷门 Win32 共享内存依赖，紧贴 `x/crypto/ssh` 极简能力集 |
| D-05 | 发行形态与 MCP | 同时提供 stdio MCP Server 与 Python 7 种安装态自更新，含 `SSH_MCP_COMPAT_FULL_CONTENT` | 纯 CLI + Skill 单静态二进制，移除 `SSH_MCP_COMPAT_FULL_CONTENT`；`update` 仅支持 GitHub Releases 下载与 SHA-256 完整性校验（文档明确其为防损坏校验而非来源认证） | 聚焦最终产品形态，大幅削减非业务维护成本 |
| D-06 | `pflag` 与 dotenv 解析细节 | `argparse` 允许缩写长选项、`search a -g` 将 `a` 当作 glob；`python-dotenv` 允许单引号键跨行 | `pflag` 拒绝缩写长选项、允许位置参数间插选项、`search a -g` 漏值报退出码 `2`；单引号 dotenv 键拒绝跨行；多参数同时非法时报错首字段顺序可不同 | 消除 `argparse` 隐式歧义与未闭合引号吞行风险，保持明确报错 |
| D-07 | IPC 元数据与 `version` 展示 | `daemon.json` 与请求信封无 `protocol`/构建指纹字段；`version` 展示 Python 解释器信息 | 顶层新增可选 `protocol` 与可执行文件构建指纹（向后兼容旧 Python `daemon.json` 与 NDJSON v1）；`version` 展示 Go 构建信息 | 避免 `0.10.0-dev` 重编译误连旧进程并支持双版过渡共存 |
| D-08 | 流式 PEM `BEGIN` 边界匹配 | Python 正则贪婪匹配 `-----BEGIN ...-----`，单行同行出现 `BEGIN` 与 `END` 时结果随切块变化甚至吞至 EOF | Go 状态机在首个合法 `-----` 处结束 `BEGIN` 横幅匹配 | 保证任意逐字节切块与整块输出严格等价，消除单行私钥块吞行歧义 |
| D-09 | `search` 正则长行窗口 | 用 Python `re` 定位匹配位置，再截取 500 字符窗口 | 用 RE2 定位；RE2 无法编译的模式从行首（或远端已截取处）取窗口，匹配结果本身由远端工具决定，不受影响 | 与 D-01 同因，仅影响超长行的展示位置 |
| D-10 | `read` tail 的 `byte_offset` | 截断点落在 UTF-8 编码的代理项（如 `ED A0 80`，非法 UTF-8）内时，`byte_offset`/`bytes_read` 偏差 1 字节 | 始终与返回内容的起始字节一致 | 修正基线增量解码器的边界误差，仅影响损坏文本 |
| D-11 | `ls` 排序 | 按 `casefold` 排序 | 按 `strings.ToLower` 排序 | 仅 `ß` 等少数字符的先后不同，不为此引入 `x/text` |
| D-12 | `patch` 缺失单级父目录与 `pull` 本地防护 | OpenSSH SFTP 下 `realpath` 容忍末级缺失，导致 `patch` 缺失 1 级父目录误报 `SHA256_CONFLICT`（2 级缺失及 WSL 报 `PATH_NOT_FOUND`）；`pull` 自动目标名未拦截 Windows 保留设备名，且 `--force` 替换未重试短暂共享占用 | `patch` 在全部后端与缺失层级统一报 `PATH_NOT_FOUND`；`pull` 目录自动目标名拒绝 Windows 设备名（如 `NUL`），`--force` 在 Windows 对短暂共享冲突做 ~0.5s 重试 | 消除 OpenSSH 后端特有分歧并增强 Windows 稳定性 |
| D-13 | 输出缓存目录 | 缓存目录为符号链接或 junction 时不落盘 | Windows 上缓存目录为任意重解析点时均不落盘，退化为仅内存缓存 | 重解析点判定从严且实现更简单 |
| D-14 | `sync` 流式收尾与本地非 UTF-8 文件名 | 流式收到 `DONE` 且文件数一致时放行 `returncode is None` 及 `wait_closed()` 超时；本地非 UTF-8 文件名依赖 PEP 383 `surrogateescape` 流转 | 流式 `DONE` 后缺失退出码或关闭超时按错误处理；本地非 UTF-8 文件名显式报 `INVALID_ARGUMENT` | 落实第 3.2(7) 条“缺失退出码绝不当作 0”约束，避免 JSON 静默替换 `U+FFFD` 损坏远端文件名 |
| D-15 | Windows 目录联接（junction） | `skill`/`init`/`install`/`config` 只识别真正的符号链接，会经 junction 写入 | Skill、启动器、`init` 目标与 `config.toml` 及其父目录为 junction 时与符号链接同等处理：拒绝写入，`config path` 显示配置的原路径 | 创建 junction 无需特权，避免绕过符号链接保护；统一使用 `manage.IsLink` |

## 8. 待评估优化池（基于实测事实决策，不抢跑）

- [ ] 优化 `BurntSushi/toml` 包 `init()` 在 Windows 上查询系统时区带来的 ~15–18ms 冷启动开销（M0b 实测 `-V` 中位 ~23ms、裸 Go 可执行文件 ~5.7ms；暂维持依赖白名单，后续按需评估轻量化 TOML 解析）。

- [ ] 流式 `sync` 增加可选压缩（Go `compress/zlib` + `linux_sync.py` 标准库 `zlib` 可选解压，自动跳过已压缩后缀；无需引入 `zstd` 依赖）。M3b 双机实测：高 RTT `<target-a>` 下未压缩流式 `sync` 已显著快于 Python 基线（4 MiB 可压缩 1729ms vs 2375ms = `1.37x`、4 MiB 不可压缩 1770ms / 2.26 MiB/s vs 2359ms / 1.70 MiB/s = `1.33x`、80×10KiB 小文件 2050ms vs 2172ms = `1.06x`）；由于高 RTT 下 4 文件流式协议固定握手/往返开销约 1.3s，4 MiB 高压缩比文本加 `zlib-1` 预计从 1729ms 降至 ~1330ms（约省 23%，CPU 开销仅 17+6=23ms），而在低 RTT `<target-b>` 下 4 MiB 预计从 674ms 降至 ~340ms（~2.0x）。对 < 1–2 MiB 日常部署收益有限，对 >= 10 MiB 可压缩构建产物（如前端 `dist/`）收益显著；重构期暂保持 `linux_sync.py` 与 `573afd5` 逐字节一致，列为 M5 切换后的高优先二期优化。
- [ ] `stat` 支持多路径批量查询（对齐 `read` 批量能力），减少 Agent 连续探查回合。
- [x] M2b 实测高 RTT 下 `pull`/`push` 吞吐与 SSH 接收窗口（采用 6 槽位 × 256 KiB 并发 `WriteAt`/`ReadAt` 滑窗 + `UseConcurrentWrites(true)`；4 MiB 实测高 RTT `<target-a>` PUSH `1.64x`、PULL `1.18x` 于 Python 基线，低 RTT `<target-b>` PUSH `1.31x`、PULL 均打满主机下行带宽，暂无需进一步调参）。
- [ ] 二期视觉打磨：为 Win32 `sudo` 审批弹窗补齐 DWM 深浅色主题与 Parsed/Raw 切换。

## 9. 开发期日常隔离验证命令

Windows 不允许覆盖运行中的 `ghosthand.exe`，重编译前须先停止对应隔离状态目录下的开发版 Daemon：

```powershell
$env:GHOSTHAND_STATE_DIR = Join-Path $env:TEMP 'ghosthand-go-dev'
if (Test-Path .\bin\ghosthand.exe) { .\bin\ghosthand.exe daemon stop 2>$null }

$env:CGO_ENABLED = '0'
go build -o .\bin\ghosthand.exe .\cmd\ghosthand

# 隔离联调本地测试目标（<main-repo> 替换为本地主仓库路径，<target-a>/<target-b> 见本机 AGENTS.local.md）
.\bin\ghosthand.exe -C <main-repo>\.local-targets\<target-a> info
.\bin\ghosthand.exe -C <main-repo>\.local-targets\<target-b> info
.\bin\ghosthand.exe daemon status

# 静态检查、单测与竞态检测
go vet ./...
CGO_ENABLED=0 go test ./...
CGO_ENABLED=1 go test -race ./...
```
