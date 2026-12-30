# 项目规则（ghosthand）

## 文档加载与适用范围
- 本文件是项目通用规则，纳入版本控制，不绑定特定机器、绝对路径、Agent 宿主、CLI 或技能。
- 开始任务前，先直接检查当前工作目录（或本地约定主仓库目录）是否存在 `AGENTS.local.md`（不依赖宿主自动加载，也不以 Glob、搜索或 git 列表判断，避免被忽略规则过滤）。
- `AGENTS.local.md` 不纳入版本控制，仅补充本机环境与测试主机等操作方式，不得覆盖本文件的安全要求、变更边界和用户约定。
- 重构方案、里程碑与验收清单以 `docs/go-rewrite-plan.md` 为准；每完成一个里程碑须同步更新进度、基线待移植表与有意偏差表。

## 项目结构与架构边界
- 技术栈为纯 Go 单静态二进制（发布构建 `CGO_ENABLED=0`，`go.mod` 要求 Go >= 1.26），入口为 `cmd/ghosthand/main.go`（承载 CLI 以及 `__daemon`、`__sudo-prompt` 内置子模式），核心实现位于 `internal/`，不再包含 MCP Server。
- 依赖极简克制：核心依赖限定在 `github.com/spf13/pflag`、`golang.org/x/crypto`、`github.com/pkg/sftp`、`github.com/BurntSushi/toml`、`github.com/Microsoft/go-winio`（仅 Windows OpenSSH Agent 命名管道）与 `golang.org/x/sys`；白名单 `~/.ssh/config` 解析器与 `.ghosthand.env`/`.env` 解析器自行实现，不引入 `cobra` 或未经确认的重型框架与 CGO 依赖。
- 本地 IPC 与断连取消白名单：CLI 与 Daemon 通过 `internal/ipc`（首版 `127.0.0.1` + 随机 token + NDJSON，顶层含可选 `protocol` 版本）通信。断连可取消集合正面清单固定为：`info`、`ls`、`stat`、`search`、`read`、`read_files`、`pull`、`exec`、`output`、`job_status`、`job_list`、`sudo`，以及 `dry_run=true` 的 `sync`；严禁将写操作或非幂等变更（`write`/`patch`/`push`/非 dry-run `sync`/`job_start`/`job_kill`/`job_prune`/`daemon.*`）纳入可取消集合。
- `sudo` 安全边界：`config.toml` 的位置遵循启动 Daemon 时的 `APPDATA` / `XDG_CONFIG_HOME`（不防御同一用户下的恶意程序），内容在每次请求时按文件指纹热加载；解析失败或出现未知键时每次请求均报 `CONFIG_INVALID`，绝不沿用旧授权。绝不新增通过 CLI 参数、环境变量或 `.ghosthand.env` 放开的开关，且每次提权必须经独立子进程（`ghosthand __sudo-prompt`）的 Windows 桌面审批。
- 远端零部署脚本：`internal/embedassets/scripts/` 下的全部远端辅助脚本（Python 3.9+ 脚本与 POSIX sh/awk 脚本）通过 `//go:embed` 打入单二进制，文件必须保持 LF 换行（禁止 `\r`），Python 辅助脚本保持纯标准库 + Python 3.9+ 兼容（避免运行时 `X | Y`、`match/case` 与 3.10+ 标准库 API）；测试文件勿放入 `internal/embedassets/scripts/`（放独立测试目录），避免被 `scripts/*.py` 误嵌入。
- 托管模板：`internal/embedassets/templates/` 通过 `//go:embed all:templates` 嵌入（保持 LF 换行，确保 `.ghosthand.env.example` 等点文件不被遗漏）；`SKILL.md` 保持精简高频速查并留足 `< 4800` 字符余量，`REFERENCE.md` 用短小节与对照表组织，4 份 `AGENTS*.md` 均 `<= 20` 行且保持安全红线与平台边界对称。
- CLI 与功能克制：默认兼容现有 14 个核心子命令、正交输入入口（`--stdin`/`--stdin-b64`/`--from-file`/`--edits-file`/`--input-*`）、退出码与 JSON 字段契约；`sync` 保持单向部署定位；`install`/`update` 维持单二进制极简实现。
- 敏感文件保护：`.ghosthand.env`、SSH 私钥与主机配置仅在明确需要时读取必要信息，禁止在回复、日志、测试夹具、计划文档或提交中泄露凭据、主机名、地域或系统配置隐私；测试密钥一律在测试内临时生成；多主机本地测试配置统一放在已忽略的 `.local-targets/`，避免在仓库根目录遗留未忽略的变体配置。

## 文档、测试与跨平台兼容
- 变更同步清单：涉及用户可见行为、CLI 签名与返回结构、默认阈值、环境变量、SSH/WSL 命令拼接、路径/权限边界或 `sudo` 交互变更时，同步更新对应 Go 测试、远端脚本测试及用户文档（`README.md` / `README.zh-CN.md`、`docs/reference.md` / `docs/reference.zh-CN.md`）与托管模板；构建、测试与发布流程变更时同步更新 `docs/development.md` / `docs/development.zh-CN.md`。README 只保留概览与最常用示例，细节写入 `docs/`。
- Windows 双壳实测：涉及 CLI 参数解析、引号/编码/BOM/CRLF、`--stdin`/`--*-b64`/`--argv`/`--shell` 或 PowerShell 调用示例变更时，分别用 Windows PowerShell 5.1（`powershell.exe -NoProfile`）和 PowerShell 7（`pwsh.exe -NoProfile`）在代码页 936 与 65001 下实测关键传参、管道与中文场景。
- 开发期运行态隔离：本机联调 Go 二进制时须使用临时 `GHOSTHAND_STATE_DIR`（避免干扰日常运行的 Python Daemon），切勿覆盖本机已安装的全局 Skill 或 Python 启动器，除非进入最终切换阶段并经用户确认。

## 版本号与 Go 静态检查规范
- 版本号单一事实来源为 `internal/version/version.go`（`Version`，遵循 `0.x.y` 语义化版本）。
- 升次版本 `0.(x+1).0`：新增面向用户的 CLI 子命令/重要选项、显著能力、默认行为变更或 Skill 结构变更；升修订号 `0.x.(y+1)`：Bug/兼容性修复或小幅打磨；不升版本号：纯内部重构、仅补测试、文档/注释微调或同一交付内的 WIP 提交；升主版本 `1.0.0` 须经用户明确确认。
- Go 校验基线：
  - 每次改动必跑：`gofmt` 检查、`go vet ./...`、`CGO_ENABLED=0 go test ./...`
  - 并发相关改动及每个里程碑收尾必跑：`CGO_ENABLED=1 go test -race ./...`（需要 C 编译器；若本机缺少 C 编译器则在 WSL 中执行，不得跳过后声称通过）
  - 发布与跨平台校验：发布构建始终 `CGO_ENABLED=0`；分别在 `GOOS=windows`、`GOOS=linux`、`GOOS=darwin` 下执行 `go build ./...` 与 `go vet ./...`；阶段收尾用 `GOOS=linux go test -c` 在本机 WSL 中运行 POSIX 行为测试
  - 修改远端 Python 辅助脚本时，同步执行对应 Python 语法检查与远端脚本单测
