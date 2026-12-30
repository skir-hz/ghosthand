# ghosthand Development Guide

English | [简体中文](development.zh-CN.md) · [Back to README](../README.md)

For developers changing ghosthand itself. For usage, see the [Reference Guide](reference.md).

## Building

Requires Go 1.26+:

```powershell
$env:CGO_ENABLED='0'
go build -trimpath -o .\bin\ghosthand.exe .\cmd\ghosthand
```

While debugging, point `GHOSTHAND_STATE_DIR` at a temporary directory so that the build does not interfere with the daemon you use every day. Windows does not allow overwriting a running program, so stop the daemon of that directory before rebuilding:

```powershell
$env:GHOSTHAND_STATE_DIR = Join-Path $env:TEMP 'ghosthand-dev'
.\bin\ghosthand.exe daemon stop
```

## Checks & Tests

```powershell
go vet ./...
$env:CGO_ENABLED='0'; go test ./...
$env:CGO_ENABLED='1'; go test -race ./...   # requires a C compiler
python -m unittest discover -s tests/remote_scripts   # embedded Python helpers
uvx ruff format --check . ; uvx ruff check .   # formatting and lint, configured in pyproject.toml
uvx --from "pyright[nodejs]" pyright   # type check
```

Tests against a real WSL2 distribution run only when it is named. They include WSL files, commands, and `sudo`:

```powershell
$env:GHOSTHAND_TEST_WSL='Ubuntu-22.04'
go test ./...
```

## Previewing the `sudo` Approval Dialog

Windows only. It uses made-up data, connects to no host, and runs no command. Options: `-Theme light|dark`, `-Long`, `-NoPassword`:

```powershell
pwsh -NoProfile -ExecutionPolicy Bypass -File scripts/preview-sudo-prompt.ps1 -Theme dark
```

## Releasing

Maintainers build the release archives and `SHA256SUMS` with the command below; pushing a `v*` tag runs the same command in GitHub Actions:

```powershell
go run ./scripts/release -version <version> -out-dir dist
```
