# 远端项目协作规则（SSH / ghosthand）

## 运行环境与入口
- 本项目默认处于 `remote-workspace` 模式：源码与运行环境位于远端 Linux 主机的 `REMOTE_PROJECT_ROOT`，本地目录仅保存 `.ghosthand.env` 等控制配置，不要在本地查找或修改源码（若本地本身为源码仓库、远端仅作部署运维目标，请在 `.ghosthand.env` 设 `GHOSTHAND_MODE=ops-target`）。
- 探测、浏览、读写、同步与命令执行统一通过 `ghosthand` CLI 完成（配合 `ghosthand` Skill，或查看 `ghosthand --help`；先用 `ghosthand info` 确认目标、`mode`、`root` 与权限）。项目内优先使用相对 `REMOTE_PROJECT_ROOT` 的 POSIX 路径，默认也支持显式绝对 POSIX 路径（启用路径白名单时按白名单规则校验）。
- 若宿主已挂载 `ghosthand` MCP 服务，也可使用等价的 `ssh_*` 工具（`pull`/`push`/`sync` 仅通过 CLI 执行；部分宿主会延迟加载 MCP 工具，需先在已挂载的 MCP 服务列表中发现）。

## 工作约定
- 探查元数据用 `ghosthand stat`；修改文本前先 `ghosthand read`（或 `stat`）取得 `sha256`，再用 `patch` / `write --sha256` 修改；多行、含引号或非 ASCII 内容按需通过 `--stdin`、`--stdin-b64`、`--from-file` 或 `--edits-file` 传入。
- 单文件与目录传输使用 `pull` / `push` / `sync`（`push` 默认覆盖常规文件，按需传 `--create-only`/`--sha256`；`sync` 不遵循 `.gitignore`，执行前先 `--dry-run --json` 核对）；长耗时任务使用 `ghosthand job start` 并轮询 `job status`；遇超时、断线或状态不确定时，先只读核查远端状态，禁止盲目重试写入、`push`、`sync`、`job start` 或提权。

## 安全边界
- 禁止读取、回显、记录或提交 `.ghosthand.env`、`.env`、私钥与口令等敏感内容，亦勿让后台任务把密钥打印到日志。
- 仅在用户已允许且确需提权时使用 `ghosthand sudo`，每次由用户本人在 Windows 审批窗口核对参数并输入密码；禁止在命令、参数或对话中传递密码。
