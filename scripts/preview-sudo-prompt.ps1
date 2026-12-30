<#
.SYNOPSIS
Opens the real sudo approval dialog with made-up data. It connects to no host and runs no command.

.EXAMPLE
pwsh -NoProfile -ExecutionPolicy Bypass -File scripts\preview-sudo-prompt.ps1 -Theme dark

.EXAMPLE
pwsh -NoProfile -ExecutionPolicy Bypass -File scripts\preview-sudo-prompt.ps1 -Long -NoPassword
#>
param(
    # Overrides the app theme of Windows.
    [ValidateSet('system', 'light', 'dark')] [string] $Theme = 'system',
    # Shows a command that has to be scrolled.
    [switch] $Long,
    # Shows the variant for a target user who is already root.
    [switch] $NoPassword
)
$ErrorActionPreference = 'Stop'

$argv = @('/usr/bin/journalctl', '--no-pager', '--lines=80', '--unit=ghosthand.service')
if ($Long) {
    $argv += '--since', '2026-01-09 09:00:00', '--grep', "job 'daily export'|worker [0-9]+"
    $argv += 1..30 | ForEach-Object { "_SYSTEMD_UNIT=ghosthand-worker@$_.service" }
}
$review = [ordered]@{
    host = 'build-02.example.net'; port = 2222; user = 'deploy'; run_as = 'root'
    cwd = '/srv/ghosthand/releases/current'; argv = $argv; timeout_seconds = 45
}
if ($NoPassword) {
    $review.Remove('host'); $review.Remove('port')
    $review.wsl_distro = 'Ubuntu-22.04'; $review.user = 'root'; $review.require_password = $false
}

$directory = Join-Path ([IO.Path]::GetTempPath()) ('ghosthand-preview-' + [Guid]::NewGuid().ToString('N'))
$binary = Join-Path $directory 'ghosthand.exe'
$oldTheme, $oldCgo = $env:GHOSTHAND_PROMPT_THEME, $env:CGO_ENABLED
try {
    $env:CGO_ENABLED = '0'
    & go build -C (Split-Path $PSScriptRoot) -o $binary ./cmd/ghosthand
    if ($LASTEXITCODE -ne 0) { throw 'go build failed' }
    $env:GHOSTHAND_PROMPT_THEME = if ($Theme -eq 'system') { $null } else { $Theme }
    $OutputEncoding = [Text.Encoding]::ASCII # Windows PowerShell could send a byte order mark otherwise.
    # The dialog writes an approved password to stdout, which must not reach the terminal.
    $review | ConvertTo-Json -Compress | & $binary __sudo-prompt | Out-Null
    $code = $LASTEXITCODE
} finally {
    $env:GHOSTHAND_PROMPT_THEME, $env:CGO_ENABLED = $oldTheme, $oldCgo
    if (Test-Path -LiteralPath $directory) { Remove-Item -LiteralPath $directory -Recurse -Force }
}
switch ($code) {
    0 { 'Approved. Nothing was executed.' }
    2 { 'No interactive desktop.' }
    3 { 'Timed out.' }
    4 { 'Cancelled.' }
    default { "The dialog failed with exit code $code." }
}
