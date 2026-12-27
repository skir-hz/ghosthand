# 项目规则（ghosthand）

## 文档加载与适用范围
- 本文件是项目通用规则，纳入版本控制，不绑定特定机器、Agent 宿主、CLI 或技能。
- 开始任务前，先直接检查工作目录是否存在 `AGENTS.local.md`（不依赖宿主自动加载，也不以 Glob、搜索或 git 列表判断，避免被忽略规则过滤）。
- `AGENTS.local.md` 不纳入版本控制，仅补充本机环境与测试主机等操作方式，不得覆盖本文件的安全要求、变更边界和用户约定。

## 项目结构与架构边界
- 技术栈为 Python >= 3.10（AsyncSSH + MCP），核心代码在 `ghosthand/`，服务入口为 `server.py`，测试在 `tests/`，辅助脚本在 `scripts/`。
- CLI 热路径零重依赖：`cli.py` 与 `ipc.py` 顶层仅允许依赖标准库（及 `cli -> .ipc`、`ipc -> ._version`），重型依赖与子命令模块一律延迟导入，`-V/--version` 保持零子进程与零 Daemon 启动（由 `tests/test_cli.py` 校验）。
- 多入口共享契约与安全边界：远端操作变更须同步核对 `SSHProject`、`daemon.py`（`_PROJECT_ACTIONS` 与 `_CANCELLABLE_ACTIONS`，严禁将写操作或非幂等变更纳入可取消集合）、`mcp_server.py`（`extra="forbid"`、`_summarize_result`，`pull`/`push`/`sync` 仅 CLI 专属）与 `cli.py`；CLI `sudo` 策略仅从用户级 `config.toml` 读取（位置遵循启动 Daemon 时的 `APPDATA` / `XDG_CONFIG_HOME`，不防御同一用户下的恶意程序），绝不新增通过 CLI 参数、环境变量或 `.ghosthand.env` 放开的开关，且每次提权必须经桌面审批。
- 远端 Python 辅助模块：发送到远端 Linux / WSL 执行的非平凡脚本（含协议帧、原子文件/权限逻辑、安全边界或需单测覆盖），须作为 `ghosthand/` 下独立 `.py` 模块维护（对齐 `wsl_fs.py`、`linux_job.py`、`linux_sync.py`），并保持仅标准库 + Python 3.9+ 兼容（避免运行时 `X | Y`、`match/case` 与 3.10+ 标准库 API）；新增较大子系统时沿传输协议与编排边界拆分，不在无关小修中顺手重构存量大文件。
- CLI 与功能克制：新增 CLI 能力优先复用既有正交输入入口（`--stdin`/`--stdin-b64`/`--from-file`、`--force` 等），不轻易叠加同义别名或低价值内联变体；`sync` 保持单向部署定位（不向全能 `rsync` 膨胀），`update`/`init`/`install` 同样维持精简边界。
- 敏感文件保护：`.ghosthand.env`、SSH 私钥与主机配置仅在明确需要时读取必要信息，禁止在回复、日志、测试夹具或提交中泄露凭据与主机隐私；多主机本地测试配置统一放在已忽略的 `.local-targets/` 或仓库外目录，避免在仓库根目录遗留未被 `.gitignore` 命中的变体配置（如 `.ghosthand-*.env`，不确定时用 `git check-ignore` 核验）。

## 文档、模板与兼容联动
- 变更同步清单：涉及用户可见行为、CLI/MCP 签名与返回结构、默认阈值、环境变量、SSH/WSL 命令拼接、路径/权限边界或 `sudo` 交互变更时，同步检查对应测试（如 `test_cli.py`、`test_mcp_server.py`、`test_sudo*.py`、`test_wsl*.py`、`test_sync.py`、`test_init.py`、`test_skill.py`），并按受影响范围核对：
  - 用户文档：`README.md` / `README.zh-CN.md`、`docs/reference.md` / `docs/reference.zh-CN.md`
  - 托管模板：`ghosthand/templates/skill/{SKILL.md,REFERENCE.md}`、`ghosthand/templates/{ssh,wsl}/{AGENTS.md,AGENTS.ops-target.md,.ghosthand.env.example}`
  - 更新文档时逐项对照源码核实精确语义（默认覆盖、Windows/POSIX 差异、落盘与脱敏时机），避免文档与实现漂移。
- 模板预算与排版：`SKILL.md` 保持精简高频速查并留足 `< 4800` 字符余量（`tests/test_skill.py`），不堆底层实现细节；`REFERENCE.md` 用短小节与对照表组织；4 份 `AGENTS*.md` 均 `<= 20` 行（`tests/test_init.py`）且保持安全红线与平台边界对称。
- Windows 双壳实测：涉及 CLI 参数解析、引号/编码/BOM/CRLF、`--stdin`/`--*-b64`/`--argv`/`--shell` 或 PowerShell 调用示例变更时，分别用 Windows PowerShell 5.1（`powershell.exe -NoProfile`）和 PowerShell 7（`pwsh.exe -NoProfile`）实测关键传参、管道与中文场景，避免仅在 PS7 下通过而破坏 PS 5.1 兼容性。

## 版本号升级与本机联调规则
- 版本号单一事实来源为 `ghosthand/_version.py`（`__version__`，遵循 `0.x.y` 语义化版本）；由 Agent 在完成功能或修复交付时主动判断是否升级，无需等用户提醒。
- **升次版本 `0.(x+1).0`**：新增面向用户的 CLI 子命令/重要选项、新 MCP 工具、显著功能能力、默认行为变更、经用户确认的公开 CLI 选项裁剪或 Skill 结构变更。
- **升修订号 `0.x.(y+1)`**：面向用户的 Bug 修复、兼容性修复、报错/帮助修正或小幅体验打磨（无新命令/新工具/默认值变更）。
- **不升版本号**：纯内部重构（无行为变化）、仅补充测试、纯注释/格式/错别字调整，或同一交付内的中间 WIP 提交（一轮交付只升一次）。
- **升主版本 `1.0.0`**：仅在用户明确确认发布稳定 1.0 契约时执行。
- 本机联调与隔离验证：修改后台/远端逻辑或 `ghosthand/_version.py` 后若需本机 CLI 验证，先执行 `ghosthand daemon stop` 使后台 Daemon 重载新代码（升级版本号时按需执行 `pip install --no-deps -e .` 同步 `.venv` 元数据）；隔离测试 Daemon 或 Skill 安装优先使用临时 `GHOSTHAND_STATE_DIR` 与 `--dir`；修改 `ghosthand/templates/skill/` 后若需同步本机全局 Skill，先查 `ghosthand skill status`，仅在已安装且为 `outdated` 时执行 `ghosthand skill install`（`not_installed` 勿自动新建，`modified` 勿擅自 `--force` 覆盖）。

## Python 静态检查与格式化
- 使用项目 `.venv` 中的 Python 解释器复现 IDE 诊断，分别核对 Python 编译、Pyright/BasedPyright 类型检查和 Ruff lint 结果。
- 先修复真实的类型问题；对可空字段或联合类型，优先使用符合实际契约的类型收窄与断言，类型转换仅限于已核实的第三方类型声明差异或测试替身边界。
- 若 pytest 动态夹具或 mock 在严格模式下产生大量推断噪声，可仅在受影响的测试文件顶部添加 `# pyright: standard` 保留标准检查，生产代码保持原有检查配置。
- 格式化与 lint 自动修复须保持字符串及测试夹具语义，重点核对协议分隔符、相邻字符串和 shell 命令；NUL 后紧接数字时使用明确的 `\x00` 转义。
- 修改完成后对改动文件重跑静态检查并运行受影响的 pytest 用例；批量格式化时运行全量 pytest。
