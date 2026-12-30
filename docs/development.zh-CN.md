# ghosthand 开发指南

[English](development.md) | 简体中文 · [返回 README](../README.zh-CN.md)

面向修改 ghosthand 本身的开发者。使用说明见[参考文档](reference.zh-CN.md)。

## 构建

需要 Go 1.26+：

```powershell
$env:CGO_ENABLED='0'
go build -trimpath -o .\bin\ghosthand.exe .\cmd\ghosthand
```

调试时把 `GHOSTHAND_STATE_DIR` 设为临时目录，避免与日常使用的 Daemon 互相干扰。Windows 不允许覆盖运行中的程序，重新编译前先停止该目录下的 Daemon：

```powershell
$env:GHOSTHAND_STATE_DIR = Join-Path $env:TEMP 'ghosthand-dev'
.\bin\ghosthand.exe daemon stop
```

## 校验与测试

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

## 预览 `sudo` 审批窗口

仅限 Windows，使用假数据，不连接主机也不执行命令。可选 `-Theme light|dark`、`-Long`、`-NoPassword`：

```powershell
pwsh -NoProfile -ExecutionPolicy Bypass -File scripts/preview-sudo-prompt.ps1 -Theme dark
```

## 发布

维护者用下面的命令构建发布压缩包与 `SHA256SUMS`；推送 `v*` tag 后 GitHub Actions 会执行同一命令：

```powershell
go run ./scripts/release -version <版本> -out-dir dist
```
