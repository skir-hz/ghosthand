# Installs the latest ghosthand release for the current user:
#   irm https://raw.githubusercontent.com/skir-hz/ghosthand/main/scripts/install.ps1 | iex
#
# Works in Windows PowerShell 5.1 and PowerShell 7. It runs inside the session of the user, so it must not
# call exit, and the script block keeps its variables out of that session.
& {
    $ErrorActionPreference = 'Stop'
    $ProgressPreference = 'SilentlyContinue' # The progress bar slows down Windows PowerShell a lot.
    $releases = 'https://github.com/skir-hz/ghosthand/releases/latest/download'

    if ($env:OS -ne 'Windows_NT') { throw 'This script is for Windows. Use scripts/install.sh on Linux and macOS.' }
    if (-not [Environment]::Is64BitOperatingSystem) { throw 'ghosthand requires 64-bit Windows.' }
    # Older .NET Framework versions do not offer TLS 1.2 on their own.
    [Net.ServicePointManager]::SecurityProtocol = [Net.ServicePointManager]::SecurityProtocol -bor [Net.SecurityProtocolType]::Tls12

    $directory = Join-Path ([IO.Path]::GetTempPath()) ('ghosthand-install-' + [Guid]::NewGuid().ToString('N'))
    New-Item -ItemType Directory -Path $directory | Out-Null
    try {
        # The checksums also tell the name of the archive, which contains the version.
        $sums = Join-Path $directory 'SHA256SUMS'
        Invoke-WebRequest -UseBasicParsing -Uri "$releases/SHA256SUMS" -OutFile $sums
        $line = @(Get-Content -LiteralPath $sums) -match '^[0-9a-f]{64}  ghosthand_[0-9A-Za-z.-]+_windows_amd64\.zip$'
        if ($line.Count -ne 1) { throw 'The latest release has no archive for Windows x64.' }
        $expected, $asset = $line[0] -split '  '

        Write-Host "Downloading $asset"
        $archive = Join-Path $directory $asset
        Invoke-WebRequest -UseBasicParsing -Uri "$releases/$asset" -OutFile $archive
        # .NET instead of Get-FileHash and Expand-Archive: Windows PowerShell cannot load those if it inherits
        # the module path of PowerShell 7.
        $actual = [BitConverter]::ToString([Security.Cryptography.SHA256]::Create().ComputeHash([IO.File]::ReadAllBytes($archive))) -replace '-'
        if ($actual -ne $expected) { throw "Checksum mismatch for ${asset}: expected $expected, got $actual" }

        Add-Type -AssemblyName System.IO.Compression.FileSystem
        [IO.Compression.ZipFile]::ExtractToDirectory($archive, $directory)
        & (Join-Path $directory 'ghosthand.exe') install --with-skill
        if ($LASTEXITCODE -ne 0) { throw "ghosthand install failed with exit code $LASTEXITCODE." }
    } finally {
        Remove-Item -LiteralPath $directory -Recurse -Force -ErrorAction SilentlyContinue
    }
}
