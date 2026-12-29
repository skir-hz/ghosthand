# 本地开发与远端运维协作规则（SSH ops-target / ghosthand）

## 运行环境与分工
- 本项目处于 `ops-target` 模式（`GHOSTHAND_MODE=ops-target`）：当前本地目录即源码仓库，日常代码阅读、编辑与版本控制直接在本地进行；远端 Linux 主机的 `REMOTE_PROJECT_ROOT` 仅作为部署、测试与运维目标。
- 远端探测、文件传输、目录同步与命令执行统一通过 `ghosthand` CLI 完成（配合 `ghosthand` Skill，或查看 `ghosthand --help`；先用 `ghosthand info` 确认目标、`mode=ops-target`、`root` 与权限）。远端路径优先使用相对 `REMOTE_PROJECT_ROOT` 的 POSIX 路径，默认也支持显式绝对 POSIX 路径（启用路径白名单时按白名单规则校验）。
- 若宿主已挂载 `ghosthand` MCP 服务，也可使用等价的 `ssh_*` 工具完成远端探测与运维操作（`pull`/`push`/`sync` 仅通过 CLI 执行；部分宿主会延迟加载 MCP 工具，需先在已挂载的 MCP 服务列表中发现）。

## 部署与运维约定
- 本地产物或目录同步到远端优先使用 `ghosthand sync`（不遵循 `.gitignore`，执行前先 `--dry-run --json` 核对，慎用 `--delete`）或 `ghosthand push`（默认覆盖常规文件，新建用 `--create-only`、并发更新用 `--sha256`）；探查远端文件状态用 `ghosthand stat`。
- 直接调整远端配置前先 `ghosthand read`（或 `stat`）取得 `sha256`，再用 `patch` / `write --sha256` 原子更新（多行或非 ASCII 内容可通过 `--stdin`、`--stdin-b64`、`--from-file` 传入）。
- 远端服务构建、迁移或长耗时命令使用 `ghosthand job start` 并轮询 `job status`；遇超时、断线或状态不确定时，先只读核查远端状态，禁止盲目重试写入、`push`、`sync`、`job start` 或提权。

## 安全边界
- 禁止读取、回显、记录或提交 `.ghosthand.env`、`.env`、私钥与口令等敏感内容，亦勿让后台任务把密钥打印到日志。
- 仅在用户已允许且确需提权时使用 `ghosthand sudo`，每次由用户本人在 Windows 审批窗口核对参数并输入密码；禁止在命令、参数或对话中传递密码。
