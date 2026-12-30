# ghosthand

[English](README.md) | 简体中文

轻量级 SSH / 本地 WSL 远端开发工具：由薄 `ghosthand` CLI、本地会话 Daemon 与 Agent Skill 组成，供 AI Agent 开发与运维远端 Linux 主机或 Windows 本机 WSL 发行版。以单个 Go 静态二进制发布，无运行时依赖。

- CLI + Daemon + Skill：任意 Agent 的 Shell 都能直接调用 `ghosthand`；后台 Daemon 按项目复用连接，内置 Skill 教会 Agent 何时及如何使用。
- 远端零安装与本地 WSL 直连：远端通过标准 `sshd`（`exec` + SFTP）访问；Windows 上也可通过 `wsl.exe` 直连本机 WSL，无需安装或启动 `sshd`。
- 多路复用与断线自愈：单条 SSH 长连接与常驻 SFTP 通道（WSL 模式为常驻 `wsl_fs.py`），默认 4 并发执行槽，只读操作断线时自动重连一次。
- 内置项目模板：通过 `ghosthand init` 一键生成 SSH / WSL 项目目录（`.ghosthand.env` + `AGENTS.md`）。
- 安全基线：严格校验 `known_hosts`、不做 agent/X11 转发、原子写入与 SHA-256 防覆盖保护、可选路径白名单，以及可选的 Windows 桌面逐次 `sudo` 审批。

## 架构概览

```text
Agent Shell / 终端
   │  ghosthand <command>（薄 CLI）
   ▼
ghosthand __daemon（127.0.0.1 + token）
   │  每个项目复用一个会话
   ├─[SSH 模式]  SSH 长连接 + 常驻 SFTP + 4 并发槽 ──► 远端 Linux sshd
   ├─[WSL 模式]  wsl.exe + 常驻 wsl_fs.py + 4 并发槽 ──► 本机 WSL 发行版
   └─[sudo]      ghosthand __sudo-prompt ───────────► Windows 审批窗口
```

CLI、Daemon 与审批窗口是同一个可执行文件，Linux 端辅助脚本与全部模板均内嵌其中。

## 环境准备与安装

- 本机环境：Windows、Linux 或 macOS，无需安装运行时；`sudo` 审批需要交互式 Windows 桌面。
- 目标 Linux（SSH 或 WSL）：POSIX shell、`/proc`（或 `ps`）、`awk`、`sleep`，以及独立进程组启动工具（util-linux `setsid --wait`、`python3` 或 BusyBox `setsid` 三选一）；搜索支持 `rg`、`git` 或 `grep`（`-g`/`--glob` 与 `.gitignore` 规则需 `rg` 或 `git`）。后台任务与 WSL 模式要求目标 Linux 装有 Python 3.9+（后台任务直接读 `/proc`，不依赖 `procps`）。

一行命令安装最新版（自动下载对应系统的压缩包、校验 SHA-256，并执行 `ghosthand install --with-skill`）：

```powershell
irm https://raw.githubusercontent.com/skir-hz/ghosthand/main/scripts/install.ps1 | iex   # Windows PowerShell 5.1 或 7
```

```sh
curl -fsSL https://raw.githubusercontent.com/skir-hz/ghosthand/main/scripts/install.sh | sh   # Linux / macOS
```

无需管理员权限，只安装给当前用户：程序复制到 `~/.local/bin`，并安装全局 Skill。Windows 会自动加入用户 `PATH`；Linux/macOS 上若该目录不在 `PATH`，按提示把那一行加入 shell 配置。之后新开终端即可使用，升级用 `ghosthand update`。

### 手动安装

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

新开终端后生效，之后可删除解压或构建出的副本。`ghosthand install` 的具体行为与卸载说明见[参考文档](docs/reference.zh-CN.md#安装与-ghosthand-init-行为)。

## 快速开始

### 1. 安装 Agent Skill

如果安装时未加 `--with-skill`，或需要项目级 / 自定义目录安装：

```powershell
ghosthand skill install                        # 全局：~/.agents/skills/ghosthand/
ghosthand skill install --project .            # 项目级：./.agents/skills/ghosthand/
ghosthand skill install --dir .claude/skills   # 自定义：<dir>/ghosthand/
```

### 2. 初始化项目目录

生成 `.ghosthand.env`、`AGENTS.md` 以及缺失时的最小 `.gitignore`，默认不覆盖已有文件：

```powershell
# SSH 直连（默认 remote-workspace：源码与运行环境在远端）
ghosthand init ssh D:\work\my-app --host dev.example.com --user developer --root /srv/my-app

# 本地是源码仓库，远端仅作部署与运维目标
ghosthand init ssh D:\work\local-repo --host prod.example.com --user deploy --root /srv/app --workspace-mode ops-target

# Windows 本机 WSL
ghosthand init wsl D:\work\my-wsl-app --distro Ubuntu-22.04 --user developer --root /home/developer/my-wsl-app
```

使用 `~/.ssh/config` 别名或跳板时，将 `--host` 换成 `--alias app`；已有仓库只需配置文件时加 `--env-only`。其他选项见[参考文档](docs/reference.zh-CN.md#安装与-ghosthand-init-行为)。

### 3. 核对配置并验证连接

`ghosthand` 会从当前目录向上查找 `.ghosthand.env`。切勿将它或用于 `--env-file` 的自定义配置文件提交到 Git。

SSH 直连示例：

```dotenv
SSH_HOST=dev.example.com
SSH_USER=developer
REMOTE_PROJECT_ROOT=/srv/project
SSH_KNOWN_HOSTS=C:/Users/Developer/.ssh/known_hosts
# GHOSTHAND_MODE=remote-workspace   # 远端仅作部署运维目标时设为 ops-target
```

首次连接前，请核对主机公钥指纹后再加入 `SSH_KNOWN_HOSTS`（使用跳板时每一跳都需要）：

```powershell
$hostKey = ssh-keyscan -H -p 22 -t ed25519 dev.example.com
$hostKey | ssh-keygen -lf -   # 核对指纹一致后再追加
$hostKey | Out-File -FilePath "$HOME/.ssh/known_hosts" -Append -Encoding ascii
```

Windows 本地 WSL 示例：

```dotenv
WSL_DISTRO=*                  # '*' 使用默认发行版，或填写如 Ubuntu-22.04
REMOTE_PROJECT_ROOT=/home/developer/project
# WSL_USER=developer          # 可选；省略时跟随发行版默认用户（可能是 root）
```

用只读命令验证连通性（在项目目录直接运行，或用 `-C <目录>` / `--env-file <文件>` 指定，两者互斥）：

```powershell
ghosthand -C D:\work\my-app info
```

全部环境变量、路径白名单与输出上限见[配置参考](docs/reference.zh-CN.md#配置参考)。

## 命令一览

装好 Skill 并配置 `.ghosthand.env` 后，AI Agent 会自动使用这些命令，也可以手动执行。完整选项见 `ghosthand <command> --help`，行为细节见[参考文档](docs/reference.zh-CN.md#路径策略文件操作与输出行为)。

| 命令 | 用途 | 常用示例 |
| --- | --- | --- |
| `info` | 查看目标、工作模式、权限与可用工具 | `ghosthand info` |
| `stat` | 查看路径类型、大小、权限与 SHA-256 | `ghosthand stat src/app.py` |
| `ls` | 列出目录 | `ghosthand ls src` |
| `search` | 搜索文本（`rg` / `git grep` / `grep`） | `ghosthand search "TODO" src -g "*.py"` |
| `read` | 读取一个或多个文件，或文件末尾 | `ghosthand read src/app.py -n` |
| `patch` | 校验 SHA-256 后精确替换文本或应用 diff | `ghosthand patch src/app.py --sha256 <sha256> --old "a" --new "b"` |
| `write` | 原子写入整个文件 | `ghosthand write docs/new.md --create-only --from-file ./new.md` |
| `pull` | 下载单个文件 | `ghosthand pull logs/app.log ./app.log` |
| `push` | 上传单个文件（默认覆盖） | `ghosthand push ./app.tar.gz /srv/app/app.tar.gz --create-only` |
| `sync` | 单向增量同步本地目录到远端 | `ghosthand sync ./dist /srv/app/dist --dry-run --json` |
| `exec` | 执行非交互命令 | `ghosthand exec --timeout 120 -- pytest -q` |
| `output` | 续读被截断的 `exec` 输出 | `ghosthand output <output_id> --omitted-only` |
| `job` | 管理后台任务（`start`/`status`/`kill`/`list`/`prune`） | `ghosthand job start -- make build` |
| `sudo` | 经桌面审批后以 root 执行一条命令 | `ghosthand sudo -- /usr/bin/systemctl restart app` |

`sync` 不遵循 `.gitignore`，会包含隐藏文件和 `.ghosthand.env`。请先用 `--dry-run --json` 核对清单，用 `--exclude` 排除敏感文件，并慎用 `--delete`。

在 Windows PowerShell 中传递含引号、`$`、管道或中文的命令，请参考[命令执行与标准输入](docs/reference.zh-CN.md#命令执行与标准输入)。

## 维护命令

```powershell
ghosthand config path                     # 查看 user config.toml 路径
ghosthand config open                     # 打开 config.toml（缺失时先生成默认模板）
ghosthand daemon start                    # 确保后台 Daemon 已运行（另有 run：前台运行）
ghosthand daemon status                   # 查看 Daemon、会话状态与配置报错
ghosthand daemon reload                   # 重载 config.toml 并重置会话池
ghosthand daemon stop                     # 停止后台 Daemon
ghosthand skill status                    # 查看 Skill 同步状态（另有 install / uninstall）
ghosthand version                         # 构建与 Daemon 详情（快速查看可用 `ghosthand --version`）
ghosthand update --check                  # 只读检查 GitHub 最新发布
ghosthand update                          # 安装 GitHub 最新发布
```

Daemon 会在首次调用时自动启动，空闲 20 分钟后退出。会话、沙箱与更新机制见[参考文档](docs/reference.zh-CN.md#本地-daemon安装skill-与升级机制)。

## 提权与桌面审批（`sudo`）

- 固定无人值守操作：由管理员在目标机为封装脚本配置精确 `NOPASSWD` sudoers 规则，通过 `exec` 调用 `sudo -n`。
- 临时 root 命令：`ghosthand sudo` 需要交互式 Windows 桌面，默认关闭。每次调用都会弹出 Windows 原生审批窗口，展示真实目标、`cwd`、`argv` 与超时供人工确认。

`sudo` 需在用户级 `config.toml` 中设置 `enable_sudo = true`，或将项目目录加入 `sudo_projects`（运行 `ghosthand config open` 编辑）。ghosthand 不提供任何用于开启 `sudo` 的参数、环境变量开关或项目配置项，策略只从该文件读取。文件位置遵循启动 Daemon 时的 `APPDATA`（POSIX 为 `XDG_CONFIG_HOME`），因此不能防御同一用户下的恶意程序；每次提权仍需桌面审批。

更多细节见[参考文档](docs/reference.zh-CN.md#提权与桌面审批sudo细节)。

## 更多文档

- [参考文档](docs/reference.zh-CN.md)（[English](docs/reference.md)）：完整环境变量表、路径与安全策略、Daemon 与更新机制、WSL/sudo 边界及错误码。
- [Agent Skill](internal/embedassets/templates/skill/SKILL.md) 与 [Skill 进阶参考](internal/embedassets/templates/skill/REFERENCE.md)：面向 AI Agent 的高频速查、边界细则、截断分页规则与 PowerShell 分层传参范式。
- 配置模板：[SSH 模板](internal/embedassets/templates/ssh/.ghosthand.env.example) 与 [WSL 模板](internal/embedassets/templates/wsl/.ghosthand.env.example)。

## 本地校验与测试

```powershell
go vet ./...
$env:CGO_ENABLED='0'; go test ./...
$env:CGO_ENABLED='1'; go test -race ./...   # 需要 C 编译器
python -m unittest discover -s tests/remote_scripts   # 内嵌的 Python 辅助脚本
uvx ruff format --check . ; uvx ruff check .   # 格式与 lint，配置见 pyproject.toml
uvx --from "pyright[nodejs]" pyright   # 类型检查
```

指定发行版后才会运行针对真实 WSL2 的测试，覆盖 WSL 文件、命令与 `sudo`：

```powershell
$env:GHOSTHAND_TEST_WSL='Ubuntu-22.04'
go test ./...
```

预览 `sudo` 审批窗口（Windows，使用假数据，不连接主机也不执行命令；可选 `-Theme light|dark`、`-Long`、`-NoPassword`）：

```powershell
pwsh -NoProfile -ExecutionPolicy Bypass -File scripts/preview-sudo-prompt.ps1 -Theme dark
```

维护者用 `go run ./scripts/release -version <版本> -out-dir dist` 构建发布压缩包与 `SHA256SUMS`；推送 `v*` tag 后 GitHub Actions 会执行同一命令。

## 许可证

[MIT License](LICENSE)
