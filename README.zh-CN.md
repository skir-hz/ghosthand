# ghosthand

[English](README.md) | 简体中文

让 AI Agent 直接开发与运维远端 Linux 主机（SSH）或 Windows 本机 WSL 发行版的轻量工具：由 `ghosthand` CLI、本地会话 Daemon 与 Agent Skill 组成，以单个 Go 静态二进制发布，无运行时依赖。

- 任意 Agent 可用：能执行 Shell 就能调用 `ghosthand`，内置 Skill 教会 Agent 何时及如何使用。
- 远端零安装：远端通过标准 `sshd` 访问；本机 WSL 通过 `wsl.exe` 直连，无需 `sshd`。
- 连接复用：后台 Daemon 按项目保持一个会话，默认 4 个并发执行槽，只读操作断线时自动重连一次。
- 安全基线：严格校验 `known_hosts`、不做 agent/X11 转发、原子写入与 SHA-256 防覆盖保护、可选路径白名单，以及 Windows 桌面逐次 `sudo` 审批。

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

## 安装

本机支持 Windows、Linux 与 macOS。目标 Linux 只需常见的 POSIX 工具，后台任务与 WSL 模式另需 Python 3.8+，详见[环境要求](docs/reference.zh-CN.md#环境要求)。

```powershell
irm https://raw.githubusercontent.com/skir-hz/ghosthand/main/scripts/install.ps1 | iex   # Windows PowerShell 5.1 或 7
```

```sh
curl -fsSL https://raw.githubusercontent.com/skir-hz/ghosthand/main/scripts/install.sh | sh   # Linux / macOS
```

脚本下载最新版并校验 SHA-256，把程序安装到 `~/.local/bin`，同时安装全局 Skill，无需管理员权限。Windows 会自动加入用户 `PATH`；Linux/macOS 上若该目录不在 `PATH`，按提示把那一行加入 shell 配置。之后新开终端即可使用。

也可以[手动安装或从源码构建](docs/reference.zh-CN.md#手动安装与源码构建)。

## 快速开始

### 1. 初始化项目目录

生成 `.ghosthand.env`、`AGENTS.md` 以及缺失时的最小 `.gitignore`，默认不覆盖已有文件：

```powershell
# SSH 主机
ghosthand init ssh D:\work\my-app --host dev.example.com --user developer --root /srv/my-app

# Windows 本机 WSL
ghosthand init wsl D:\work\my-wsl-app --distro Ubuntu-22.04 --user developer --root /home/developer/my-wsl-app
```

默认源码与运行环境都在远端。本地是源码仓库、远端仅作部署与运维目标时，加 `--workspace-mode ops-target`。SSH 别名、跳板机与其他选项见[初始化示例](docs/reference.zh-CN.md#安装与-ghosthand-init-行为)。

切勿将 `.ghosthand.env` 或用于 `--env-file` 的自定义配置文件提交到 Git。

### 2. 核对主机指纹

首次连接 SSH 主机前，核对主机公钥指纹后再加入 `known_hosts`（使用跳板时每一跳都需要）：

```powershell
$hostKey = ssh-keyscan -H -p 22 -t ed25519 dev.example.com
$hostKey | ssh-keygen -lf -   # 核对指纹一致后再追加
$hostKey | Out-File -FilePath "$HOME/.ssh/known_hosts" -Append -Encoding ascii
```

### 3. 验证连接

```powershell
ghosthand -C D:\work\my-app info
```

在项目目录内可省略 `-C`。密钥、路径白名单、输出上限等全部配置见[配置参考](docs/reference.zh-CN.md#配置参考)。

## 命令一览

装好 Skill 并完成配置后，AI Agent 会自动使用这些命令，也可以手动执行。完整选项见 `ghosthand <command> --help`，行为细节见[参考文档](docs/reference.zh-CN.md#路径策略文件操作与输出行为)。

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

## 维护与提权

- 升级：`ghosthand update` 安装最新发布，`ghosthand update --check` 只检查不改动，见[版本诊断与原地更新](docs/reference.zh-CN.md#版本诊断与原地更新)。
- Daemon：首次调用时自动启动，空闲 20 分钟后退出；用 `ghosthand daemon status` 查看会话与配置报错，见[本地 Daemon 与 `config.toml`](docs/reference.zh-CN.md#本地-daemon-与-configtoml)。
- `sudo`：默认关闭，只能在用户级 `config.toml` 中启用（`ghosthand config open` 编辑）。每次调用都会在 Windows 桌面弹窗，展示真实目标与完整命令供人工确认，见[提权细节](docs/reference.zh-CN.md#提权与桌面审批sudo细节)。

## 更多文档

- [参考文档](docs/reference.zh-CN.md)：安装、环境变量、路径与安全策略、Daemon 与更新机制、WSL/sudo 边界及错误码。
- [开发指南](docs/development.zh-CN.md)：构建、测试、审批窗口预览与发布。
- [Agent Skill](internal/embedassets/templates/skill/SKILL.md) 与 [Skill 进阶参考](internal/embedassets/templates/skill/REFERENCE.md)：面向 AI Agent 的命令速查、边界细则与 PowerShell 传参范式。

## 许可证

[MIT License](LICENSE)
