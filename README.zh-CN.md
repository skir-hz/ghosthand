# ghosthand

[English](README.md) | 简体中文

轻量级 AsyncSSH / 本地 WSL 远端开发工具：以薄 `ghosthand` CLI + 本地会话 Daemon + Agent Skill 为主用形态，同时保留兼容的 `stdio` MCP Server，供 AI Agent 开发与运维远端 Linux 主机或 Windows 本机 WSL 发行版。

- CLI + Daemon + Skill（主用）：任意 Agent 的 Shell 都能直接调用 `ghosthand`；后台 Daemon 按项目复用连接，内置 Skill 教会 Agent 何时及如何使用，无需为每个宿主维护 MCP 配置。
- 远端零安装与本地 WSL 直连：远端通过标准 `sshd`（`exec` + SFTP）访问；Windows 上也可通过 `wsl.exe` 直连本机 WSL，无需安装或启动 `sshd`。
- 多路复用与断线自愈：单条 AsyncSSH 长连接与常驻 SFTP 通道（WSL 模式为常驻 `wsl_fs.py`），默认 4 并发执行槽，只读操作断线时自动重连一次。
- 内置项目模板：通过 `ghosthand init` 一键生成 SSH / WSL 项目目录（`.ghosthand.env` + `AGENTS.md`）。
- 安全基线：严格校验 `known_hosts`、禁用 agent/X11 转发、拒绝目标符号链接的原子写入（`patch` 强制校验 SHA-256，`write`/`push` 支持可选 SHA-256 或 `create_only` 保护）、可选路径白名单隔离，以及可选的 Windows 桌面逐次 `sudo` 审批。

## 架构概览

```text
Agent Shell / 终端                           Local AI Client（MCP 兼容模式）
   │  ghosthand <command>（薄 CLI）              │  stdio (JSON-RPC)
   ▼                                            ▼
ghosthand.daemon（127.0.0.1 + token）        server.py → ghosthand.mcp_server
   │  按项目根目录池化会话                       │
   └──────────────► ghosthand.project ◄─────────┘
                      │
   ├─[SSH 模式]  AsyncSSH + 常驻 SFTP + Semaphore(4)    ──► Remote Linux sshd
   └─[WSL 模式]  wsl.exe  + 常驻 wsl_fs.py + Semaphore(4) ──► 本机 WSL 发行版
```

## 环境准备与安装

- 本机环境：Python 3.10+（仅启用 `sudo` 审批时要求带 `tkinter` 的交互式 Windows 桌面）。
- 目标 Linux（SSH 或 WSL）：POSIX shell、`/proc`（或 `ps`）、`awk`、`sleep`，以及独立进程组启动工具（util-linux `setsid --wait`、`python3` 或 BusyBox `setsid` 三选一）；搜索支持 `rg`、`git` 或 `grep`（`-g`/`--glob` 与 `.gitignore` 规则需 `rg` 或 `git`）。后台任务与 WSL 模式要求目标 Linux 装有 Python 3.9+（后台任务直接读 `/proc`，不依赖 `procps`）。

在虚拟环境中安装并注册全局命令（Windows PowerShell；同样兼容 `uv tool install -e .` 与 `pipx install -e .`）：

```powershell
py -m venv .venv
.\.venv\Scripts\python.exe -m pip install -e .
.\.venv\Scripts\ghosthand.exe install --with-skill   # 注册全局命令并安装全局 Skill
# 如需运行本地测试：
# .\.venv\Scripts\python.exe -m pip install -e ".[dev]"
```

`ghosthand install` 会将独立启动器安装到 `%USERPROFILE%\.local\bin`（Linux/macOS 为 `~/.local/bin/ghosthand`）、在缺少时加入用户 `PATH`，并在不存在时创建默认 `config.toml`（`enable_sudo = false`），新开终端后生效。`ghosthand uninstall` 会停止 Daemon 并删除启动器，不改动 `PATH`、`config.toml` 与已装 Skill。

## 快速开始

### 1. 安装 Agent Skill

如果安装时未加 `--with-skill`，或需要项目级 / 自定义目录安装：

```powershell
ghosthand skill install                        # 全局：~/.agents/skills/ghosthand/{SKILL.md,REFERENCE.md}
ghosthand skill install --project .            # 项目级：./.agents/skills/ghosthand/{SKILL.md,REFERENCE.md}
ghosthand skill install --dir .claude/skills   # 自定义：<dir>/ghosthand/{SKILL.md,REFERENCE.md}
ghosthand skill status                         # 查看安装与同步状态
```

### 2. 初始化项目目录

内置模板（`ghosthand/templates/ssh/` 与 `ghosthand/templates/wsl/`）默认生成 `.ghosthand.env`、`AGENTS.md` 以及缺失时的最小 `.gitignore`，默认不覆盖已有目标文件（除非传入 `--force`）。若当前本地目录本身就是源码仓库、远端主机或 WSL 仅作为部署与运维目标，可传 `--workspace-mode ops-target`（自动写入 `GHOSTHAND_MODE=ops-target` 并生成对应的“本地开发 + 远端运维”协作规则 `AGENTS.md`）。若已有仓库只需按需初始化，可传 `--no-agents` 跳过 `AGENTS.md`，或传 `--env-only` 仅生成 `.ghosthand.env`（不生成 `AGENTS.md` 也不新建 `.gitignore`，已有 `.gitignore` 未忽略 `.ghosthand.env` 时仍保留只读提醒，除非同时传 `--no-gitignore`）：

```powershell
# SSH 直连模式（默认 remote-workspace 远端工作区模式）
ghosthand init ssh D:\work\my-app --host dev.example.com --user developer --root /srv/my-app

# SSH 别名 / 跳板模式（读取 ~/.ssh/config）
ghosthand init ssh D:\work\my-app --alias app --root /srv/my-app

# 本地源码仓库 + 远端部署运维目标（写入 GHOSTHAND_MODE=ops-target）
ghosthand init ssh D:\work\local-repo --host prod.example.com --user deploy --root /srv/app --workspace-mode ops-target

# Windows 本地 WSL 模式（默认 WSL_DISTRO=*）
ghosthand init wsl D:\work\my-wsl-app --distro Ubuntu-22.04 --user developer --root /home/developer/my-wsl-app

# 已有仓库：仅生成 .ghosthand.env（不改动 AGENTS.md，也不新建 .gitignore）
ghosthand init ssh D:\work\existing-repo --host dev.example.com --root /srv/app --workspace-mode ops-target --env-only
```

### 3. 配置 `.ghosthand.env`

`ghosthand` 会从当前目录向上查找 `.ghosthand.env`。切勿将 `.ghosthand.env` 或用于 `--env-file` 的自定义配置文件提交到 Git（请将自定义 env 文件加入 `.gitignore` 或存放在仓库外目录，并注意 `ghosthand sync` 不遵循 `.gitignore`）。

SSH 直连示例：

```dotenv
SSH_HOST=dev.example.com
SSH_USER=developer
REMOTE_PROJECT_ROOT=/srv/project
SSH_KNOWN_HOSTS=C:/Users/Developer/.ssh/known_hosts
# GHOSTHAND_MODE=remote-workspace   # 本地开发源码、远端仅作部署运维目标时设为 ops-target
```

SSH 别名 / 跳板：将 `SSH_HOST` 替换为 `SSH_HOST_ALIAS=app` 即可读取 `~/.ssh/config`。请将每跳与目标主机公钥核验指纹后加入 `SSH_KNOWN_HOSTS`：

```powershell
$hostKey = ssh-keyscan -H -p 22 -t ed25519 dev.example.com
$hostKey | ssh-keygen -lf -   # 核对指纹一致后再追加
$hostKey | Out-File -FilePath "$HOME/.ssh/known_hosts" -Append -Encoding ascii
```

Windows 本地 WSL 示例：

```dotenv
WSL_DISTRO=*                  # '*' 使用默认发行版，或填写如 Ubuntu-22.04
REMOTE_PROJECT_ROOT=/home/developer/project
# WSL_USER=developer          # 可选；省略时跟随发行版默认用户（若默认用户为 root，常规操作也以 root 执行）
```

配置完成后可用只读命令验证连通性（在项目目录直接运行、通过 `-C <目录>` 指定已存在的本地目录，或通过 `--env-file <文件>` 直接指定单个配置文件；`-C` 与 `--env-file` 互斥，且 CLI Daemon 忽略调用方进程环境变量）：

```powershell
ghosthand -C D:\work\my-app ls .
ghosthand --env-file D:\work\targets\prod.env info
```

路径隔离（`SSH_RESTRICT_TO_ROOT`、`SSH_READONLY_ROOTS`、`SSH_WRITABLE_ROOTS`）、输出上限与全部环境变量说明请见 [docs/reference.zh-CN.md](docs/reference.zh-CN.md)。

## 日常使用与维护

装好 Skill 并在项目目录配置 `.ghosthand.env` 后，AI Agent 会自动通过 `ghosthand` 完成远端开发或部署运维操作（`info`、`stat`、`ls`、`search`、`read`、`patch`、`write`、`pull`、`push`、`sync`、`exec`、`output`、`job`、`sudo`）。内置 Skill 由精简高频速查 [SKILL.md](ghosthand/templates/skill/SKILL.md) 与同目录按需进阶参考 [REFERENCE.md](ghosthand/templates/skill/REFERENCE.md) 组成，也可执行 `ghosthand <command> --help`。

- `ghosthand info` / `ssh_info`：单次只读往返探测远端目标、传输模式（`ssh`/`wsl`）、工作模式 `mode`（`remote-workspace` 或 `ops-target`，含 `mode_explicit`；未显式配置且本地疑似源码仓库时给出温和 `ops-target` 引导提示）、解析后的 `root` 与可写性、路径策略、`sudo_enabled`、`output_limit`（默认 `SSH_MAX_OUTPUT_CHARS=12000`）、主机/用户/OS/内核/Shell 及可用工具（`rg`、`git`、`grep`、`python3`、`sudo`），WSL 模式额外返回 `wsl_distro`。
- `ghosthand stat <path> [--no-sha256]`（`ssh_stat`）与文件/目录传输（`pull`、`push`、`sync`）：`stat` 轻量探测远端路径存在性、类型、大小、权限、属主/属组（解析用户名/组名并输出 `uid=995(user) gid=994(group)`）、修改时间及可选 `sha256`，无需将文件内容读入输出预算。`write`、`push`、`sync` 新建远端文件默认权限 `0644`（`sync` 自动保留本地可执行位 `0755`，覆盖已有文件保留原权限与属主；`push`/`sync` 亦支持 `--mode 0644`）。`push`/`pull` 在高延迟 SSH 链路上启用 SFTP 滑动窗口流水线加速大文件传输，`push` 支持 `--sha256`、`--create-only` 或 `--force`；`ghosthand sync <local_dir> <remote_dir> [--delete] [--dry-run] [--exclude GLOB]... [--chown USER:GROUP] [--mode 0644] [--concurrency 4]` 严格按 `created -> updated -> deleted` 三阶段增量同步目录（并通过 `deleted_dirs` 报告计划或实际移除的空目录；多文件 SSH 优先走单通道流式传输，回退有界并发 SFTP）；传输进度与摘要统一使用自适应 IEC 二进制单位（`B`/`KiB`/`MiB`/`GiB`）向 `stderr` 节流输出（`--no-progress` 与 `--json` 保持静默）。
- `ghosthand read <path...>`（`ssh_read_file` / `ssh_read_files`）：支持单文件与多路径批量读取（`ghosthand read a.py [b.py ...] [--max-chars N]` / `ssh_read_file` / `ssh_read_files`），在默认字符预算（`SSH_MAX_OUTPUT_CHARS`，默认 `12000`，按次 `--max-chars` 可缩小或放宽至 `max(SSH_MAX_OUTPUT_CHARS, 200000)` 并在超限时显式提示钳制）下一次取回文件片段及各自全文件 `sha256`（批量读取中单文件报错隔离不中断整批）；同时支持 `--tail-lines N` / `--tail-bytes N` 偏移读取文件末尾（扫描或字节上限 4 MiB，同样支持 `--max-chars`），绕过 32 MiB 全量限制并在截断时优先保留最新末尾内容。
- `ghosthand search` / `ssh_search`：支持多路径搜索（CLI 可传多个位置参数如 `ghosthand search "pattern" src app.py`；MCP/Daemon 新增与非默认 `sub_path` 互斥的 `paths` 列表）、`-e`/`--pattern`（或 `--`）传入 `-` 开头模式，优先 `rg`、回退 `git grep` 并自动探测低版本参数（无额外 SSH 往返），两者均缺失时回退到第三级 `grep`（兼容 GNU 与 BusyBox `grep`/`awk`，不遵循 `.gitignore`，传入 `globs` 时报 `SEARCH_BACKEND_MISSING`）。
- `ghosthand exec` / `ssh_exec` 标准输入、LF 保真与 PowerShell 分层传参：通过 `--input`、`--input-stdin`、`--input-stdin-b64` 或 `--input-file`（MCP 为 `stdin`）传递独立 UTF-8 标准输入数据，`--stdin`/`--stdin-b64` 仅用于 Shell 命令本身。Windows 下 CLI 按原始远端 LF 输出 `stdout`/`stderr`（不做 `\r\n` 转换，也不会出现 `\r\r\n`）。纯 ASCII 复杂命令（含 `$`、`{{...}}`、混合引号、`awk`/`jq` 或管道 `|`）以及 PowerShell 7（`pwsh`，默认 UTF-8 无 BOM）可直接通过 here-string 走 `--stdin`（CLI 自动去 BOM 并将命令 CRLF 规范为 LF），无需 Base64；仅在 Windows PowerShell 5.1（`powershell.exe`）传非 ASCII 内容或 `write` / `exec --input-*` 需要精确字节时，再使用 `--stdin-b64` / `--command-b64` 或 `--from-file` / `--input-file`。截断后的 `exec` 输出会在 `stdout` 前置 `[truncated ... output_id=...]`，`output` / `job status` 会在正文前前置 `# ...` 分页头，防止外层终端尾部截断丢失 `output_id`、`next_offset` 或 `state`。
- `ghosthand output <output_id>` 与 `ghosthand job`：Daemon 模式下，`exec` 截断输出缓存（单流前 200k 字符，去 ANSI 且凭据脱敏）按项目（或按 `--env-file` 配置文件）隔离落盘于 `state_dir()/outputs/<project_hash>/`（原子 `0600` 写入、8 条 FIFO 上限、1 小时 TTL），跨 Daemon 重启、`daemon reload` 与 Windows Job Object 终止后仍可直接读取，无需重开 SSH 连接；当后台无运行中的 Daemon 时，`ghosthand output` 直接在当前进程读取本机持久化缓存，不会额外拉起后台 Daemon。`exec --max-output-chars`、`output --length` 与 `job status --length` 按次显式传参均可缩小或放宽至 `max(SSH_MAX_OUTPUT_CHARS, 200000)`，超限时钳制并显式提示。`ghosthand job start`（`ssh_job_start`）与 `exec` 一样优先使用远端登录 Shell（`$SHELL`，不可用时回退 `/bin/sh`），`job status --tail-lines` 截断同样按行边界对齐。
- `ghosthand patch`：支持单处编辑 `--old-b64` / `--new-b64`（精确 UTF-8 字节，可与 `--old`/`--new`/`--delete` 组合），以及 `--unified` 搭配 `--stdin` / `--stdin-b64` / `--edits-file` 传入单文件多 hunk unified diff（`--unified` 自动将输入 CRLF 规范为 LF，仅适用于远端 LF 文件；远端 `eol=crlf` 文件请使用 JSON 编辑数组或 `--old-b64`/`--new-b64`）：

```powershell
# 纯 ASCII 或 PowerShell 7（pwsh）可直接走 --stdin（PS 5.1 非 ASCII 再用 --stdin-b64）
@'
@@
 context
-old line
+new line
'@ | ghosthand patch src/app.py --sha256 $sha --unified --stdin
```

用户日常常用维护命令：

```powershell
ghosthand config path                     # 查看实际生效的 user config.toml 路径
ghosthand config open                     # 若缺失则生成默认模板并用编辑器打开 config.toml
ghosthand daemon start                    # 幂等确保后台 Daemon 已运行
ghosthand daemon status                   # 查看 Daemon、会话状态与配置报错
ghosthand daemon reload                   # 重载 config.toml 并重置会话池
ghosthand daemon stop                     # 停止后台 Daemon
ghosthand daemon run                      # 在前台运行 Daemon
ghosthand skill status                    # 查看 Skill 同步状态（另有 install / uninstall）
ghosthand version                         # 完整安装诊断（快速查看可用 `ghosthand --version`）
ghosthand update --check                  # 只读检查远端 main 更新
ghosthand update                          # editable 仓库原地快进更新
```

Windows 下后台启动 Daemon 时优先尝试 `CREATE_BREAKAWAY_FROM_JOB` 以跨 Agent 工具调用保持常驻（宿主 Job Object 禁止脱离时自动干净回退）。在阻止 Job 脱离的严格沙箱中，可在外部终端预启动 `ghosthand daemon start` 或 `ghosthand daemon run` 以保持 SSH 会话常热。

用户级策略位于 `%APPDATA%\ghosthand\config.toml`（POSIX：`$XDG_CONFIG_HOME/ghosthand/config.toml` 或 `~/.config/ghosthand/config.toml`；可直接运行 `ghosthand config open` 打开编辑）：

```toml
enable_sudo = false                      # 默认全局关闭；设为 true 为所有项目启用 `ghosthand sudo`
# sudo_projects = ["D:/work/my-app"]     # 或仅对指定项目根目录启用
idle_timeout_seconds = 1200
```

仅当 `config.toml` 中设置 `enable_sudo = true` 或项目根目录命中 `sudo_projects` 时才启用 CLI `sudo`，CLI 参数、环境变量或项目 `.ghosthand.env` 均无法开启。

## 提权与桌面审批（`sudo`）

- 固定无人值守操作：由管理员在目标机为封装脚本配置精确 `NOPASSWD` sudoers 规则，通过 `exec` 调用 `sudo -n`。
- 临时 root 命令（`ghosthand sudo` / `ssh_sudo_exec`）：在带 `tkinter` 的交互式 Windows 桌面下，经 `config.toml`（CLI）或可信 MCP 客户端进程环境 `SSH_MCP_ENABLE_SUDO=1`（MCP）启用。每次调用都会弹出本机审批窗口，展示真实目标、`cwd`、绝对路径 `argv` 与超时供人工确认。CLI 默认文本模式下，弹窗打开后向 `stderr` 输出 `[ghosthand] waiting for Windows sudo approval (timeout 120s)...`，批准后输出 `[ghosthand] sudo approved; running remote command...`；`--json` 模式下 `stderr` 保持纯 JSON。

| 深色主题 | 浅色主题 |
| --- | --- |
| ![Ghosthand Windows sudo 审批弹窗（深色主题）](docs/images/sudo-approval-dark.png) | ![Ghosthand Windows sudo 审批弹窗（浅色主题）](docs/images/sudo-approval-light.png) |

## MCP Server（兼容模式）

原有 `stdio` MCP Server 继续完整支持、可与 CLI 并行使用。在支持以项目目录作为 `cwd` 启动服务的 MCP 客户端中全局配置一次即可；服务在首次调用 `ssh_*` 工具时才从 `cwd` 向上查找 `.ghosthand.env`（并回退 `.env`），普通本地项目不受影响。若只固定连接单一目标，也可以直接在客户端配置块中写静态 `env`。

标准 `mcpServers` JSON：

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

Codex CLI（`~/.codex/config.toml`）：

```toml
[mcp_servers.ghosthand]
command = "D:/ghosthand/.venv/Scripts/python.exe"
args = ["D:/ghosthand/server.py"]
```

## 更多文档

- [参考文档](docs/reference.zh-CN.md)（[English](docs/reference.md)）：完整环境变量表、路径与安全策略、Daemon 与更新机制、WSL/sudo 边界及 MCP 工具与错误码契约。
- [Agent Skill](ghosthand/templates/skill/SKILL.md) 与 [Skill 进阶参考](ghosthand/templates/skill/REFERENCE.md)：面向 AI Agent 的高频速查、边界细则、截断分页规则与 PowerShell 分层传参范式。
- 配置模板：[SSH 模板](ghosthand/templates/ssh/.ghosthand.env.example) 与 [WSL 模板](ghosthand/templates/wsl/.ghosthand.env.example)。

## 本地校验与测试

```powershell
.\.venv\Scripts\python.exe -m compileall -q server.py ghosthand tests
.\.venv\Scripts\python.exe -m pytest -q
```

在装有 WSL2（如 `Ubuntu-22.04`）的 Windows 主机上可运行集成测试：

```powershell
# 原生 WSL 端到端 MCP 测试（无需 sshd）
$env:GHOSTHAND_TEST_WSL='Ubuntu-22.04'
.\.venv\Scripts\python.exe -m pytest -q tests/test_wsl_linux.py

# 隔离 Linux SSH + sudo/PAM 测试（需 sudo、sshd、openssl、nc、unshare）
$env:GHOSTHAND_SUDO_TEST_WSL='Ubuntu-22.04'
.\.venv\Scripts\python.exe -m pytest -q tests/test_sudo_linux.py
```

## 许可证

[MIT License](LICENSE)
