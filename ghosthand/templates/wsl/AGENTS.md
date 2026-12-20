# 本地 WSL 项目协作规则（WSL / ghosthand）

## 运行环境与入口
- 本项目默认处于 `remote-workspace` 模式：源码与运行环境位于本机 WSL 发行版内的 `REMOTE_PROJECT_ROOT`，当前 Windows 目录仅保存 `.ghosthand.env` 等控制配置，不要在本地查找或修改源码（若 Windows 目录本身为源码仓库、WSL 仅作测试或部署目标，请在 `.ghosthand.env` 设 `GHOSTHAND_MODE=ops-target`）。
- 探测、浏览、读写、同步与命令执行统一通过 `ghosthand` CLI 完成（配合 `ghosthand` Skill，或查看 `ghosthand --help`；先用 `ghosthand info` 确认目标、`mode`、`root` 与权限）。项目内优先使用相对 `REMOTE_PROJECT_ROOT` 的 WSL POSIX 路径，默认也支持显式绝对 POSIX 路径（启用路径白名单时按白名单规则校验），不混用 Windows 路径或 `\\wsl.localhost\...`。
- 若宿主已挂载 `ghosthand` MCP 服务，也可使用等价的 `ssh_*` 工具（`pull`/`push`/`sync` 仅通过 CLI 执行；部分宿主会延迟加载 MCP 工具，需先在已挂载的 MCP 服务列表中发现）。

## 工作约定
- 探查元数据用 `ghosthand stat`；修改文本前先 `ghosthand read`（或 `stat`）取得 `sha256`，再用 `patch` / `write --sha256` 修改；多行、含引号或非 ASCII 内容按需通过 `--stdin`、`--stdin-b64`、`--from-file` 或 `--edits-file` 传入。
- 单文件与目录传输使用 `pull` / `push` / `sync`（`push` 默认覆盖常规文件，按需传 `--create-only`/`--sha256`；`sync` 不遵循 `.gitignore`，执行前先 `--dry-run --json` 核对）；长耗时任务使用 `ghosthand job start` 并轮询 `job status`；遇超时、断线或状态不确定时，先只读核查 WSL 内状态，禁止盲目重试写入、`push`、`sync`、`job start` 或提权。
- 项目位于 `/mnt/*`（DrvFs）时搜索较慢，新建或 `create_only` 写入可能返回 `ATOMIC_UNSUPPORTED`；后台任务依赖发行版保持运行，`wsl --shutdown` 后会显示为 `lost`。
- 当目标用户为 `root`（`uid=0`，含未指定 `WSL_USER` 且发行版默认用户为 `root`）时，普通命令已具备 root 权限，删除、覆盖或系统级变更前须先核实影响范围。

## 安全边界
- 禁止读取、回显、记录或提交 `.ghosthand.env`、`.env` 及其他敏感配置，亦勿让后台任务把密钥打印到日志。
- 仅在用户已允许且确需提权时使用 `ghosthand sudo`，每次由用户本人在 Windows 审批窗口核对参数并确认（非 root 用户需输密码）；禁止在命令、参数或对话中传递密码。
