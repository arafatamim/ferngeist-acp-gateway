#!/usr/bin/env pwsh
# Universal installer for the Ferngeist Gateway (Windows).
# Downloads the latest release zip, verifies its SHA-256 against SHA256SUMS,
# installs the daemon as a per-user scheduled task (no elevation needed),
# and adds the CLI to the user PATH. Updates are manual:
# run `ferngeist-gateway update` when a new release is announced.
#
# Usage:
#   irm https://arafatamim.github.io/ferngeist-acp-gateway/install.ps1 | iex
#   powershell -ExecutionPolicy Bypass -File .\install.ps1
#   powershell -ExecutionPolicy Bypass -File .\install.ps1 -Localhost -Yes
#
# Flags:
#   -Localhost      listen on 127.0.0.1 only (default: LAN, same as install.sh)
#   -Lan            accepted for older docs/scripts; LAN is already the default
#   -Yes            skip the confirmation prompt (non-interactive / CI)
#   -KeepDownloads  keep the downloaded zip in the install dir (default removes it)
[CmdletBinding()]
param(
    [switch]$Yes,
    [switch]$Lan,
    [switch]$Localhost,
    [switch]$KeepDownloads
)

$ErrorActionPreference = 'Stop'
Set-StrictMode -Version Latest

$RepoBase = 'https://arafatamim.github.io/ferngeist-acp-gateway'
$GitRepo = 'https://github.com/arafatamim/ferngeist-acp-gateway'
$AssetBase = 'https://github.com/arafatamim/ferngeist-acp-gateway/releases/download'

function Write-Step { Write-Host "==> $args" }
function Write-Warn { Write-Host "WARNING: $args" -ForegroundColor Yellow }
function Throw-Err { throw "ERROR: $args" }

# ---------------------------------------------------------------------------
# Prereq checks
# ---------------------------------------------------------------------------
if ($PSVersionTable.PSVersion.Major -lt 5) {
    Throw-Err "PowerShell 5.1 or later is required (found $($PSVersionTable.PSVersion))."
}
if ($env:OS -ne 'Windows_NT') {
    Throw-Err "This installer is for Windows only (found OS=$env:OS)."
}
if (-not (Get-Command curl.exe -ErrorAction SilentlyContinue)) {
    Throw-Err "curl.exe not found (inbox on Windows 10 1803+). Install it and re-run."
}
# By full path: a GNU tar earlier on PATH (Git, Cygwin, MSYS2) takes the C: in
# the zip path for a remote host, and cannot read zip files anyway.
$tarExe = Join-Path $env:SystemRoot 'System32\tar.exe'
if (-not (Test-Path -LiteralPath $tarExe)) {
    Throw-Err "$tarExe not found (inbox on Windows 10 1809+)."
}

# ---------------------------------------------------------------------------
# Confirm
# ---------------------------------------------------------------------------
if (-not $Yes) {
    $ans = Read-Host 'Download and install the Ferngeist Gateway daemon for this user? [y/N]'
    if ($ans -notmatch '^(y|yes)$') {
        Write-Host 'Install cancelled.'
        # Not `exit`: under `irm | iex` that closes the user's PowerShell window.
        return
    }
}

# ---------------------------------------------------------------------------
# Resolve the latest release
# ---------------------------------------------------------------------------
Write-Step 'Resolving the latest release'
# Windows PowerShell 5.1 may default to TLS 1.0/1.1, which GitHub rejects.
[Net.ServicePointManager]::SecurityProtocol = [Net.ServicePointManager]::SecurityProtocol -bor [Net.SecurityProtocolType]::Tls12
# Follow the releases/latest redirect to .../tag/<tag> rather than asking
# the API, whose 60 requests/hour per IP shared NATs and CI exhaust.
$req = [Net.WebRequest]::Create("$GitRepo/releases/latest")
$req.Method = 'HEAD'
$resp = $req.GetResponse()
$tag = $resp.ResponseUri.Segments[-1]
$resp.Close()
if ($tag -notmatch '^v\d') {
    Throw-Err 'could not resolve the latest release tag'
}
$ver = $tag -replace '^v', ''
$arch = switch ($env:PROCESSOR_ARCHITECTURE) {
    'AMD64' { 'amd64' }
    # No windows/arm64 build is published (goreleaser ignores it); Windows 11
    # on ARM runs the amd64 build under x64 emulation.
    'ARM64' { 'amd64' }
    default { Throw-Err "unsupported architecture: $env:PROCESSOR_ARCHITECTURE" }
}
$asset = "ferngeist-gateway_${ver}_windows_${arch}.zip"
Write-Step "Latest release: $tag (asset $asset)"

# ---------------------------------------------------------------------------
# Download + verify
# ---------------------------------------------------------------------------
$setupDir = Join-Path $env:TEMP 'ferngeist-gateway-setup'
New-Item -ItemType Directory -Force -Path $setupDir | Out-Null

$zipPath = Join-Path $setupDir $asset
$sumsPath = Join-Path $setupDir 'SHA256SUMS'

Write-Step "Downloading $AssetBase/$tag/$asset"
& curl.exe -fL --progress-bar "$AssetBase/$tag/$asset" -o $zipPath
if ($LASTEXITCODE -ne 0) { Throw-Err "download failed for $asset (curl exit $LASTEXITCODE)" }

& curl.exe -fsSL "$AssetBase/$tag/SHA256SUMS" -o $sumsPath
if ($LASTEXITCODE -ne 0) { Throw-Err "download failed for SHA256SUMS (curl exit $LASTEXITCODE)" }

Write-Step 'Verifying sha256 checksum'
$sumLine = Get-Content $sumsPath | Where-Object {
    ($_ -split '\s+') -contains $asset
} | Select-Object -First 1
if (-not $sumLine) { Throw-Err "no checksum for $asset in SHA256SUMS" }
$expected = ($sumLine -split '\s+')[0].Trim().ToLowerInvariant()
# Get-FileHash is absent on some PS 5.1 builds; use .NET directly (works everywhere).
$stream = [System.IO.File]::OpenRead($zipPath)
try {
    $sha = [System.Security.Cryptography.SHA256]::Create()
    $actual = ([System.BitConverter]::ToString($sha.ComputeHash($stream)) -replace '-', '').ToLowerInvariant()
} finally {
    $stream.Dispose()
}
if ($expected -ne $actual) {
    Throw-Err "checksum mismatch for $asset (expected $expected, got $actual)"
}

# ---------------------------------------------------------------------------
# Extract
# ---------------------------------------------------------------------------
$extractDir = Join-Path $setupDir 'extract'
New-Item -ItemType Directory -Force -Path $extractDir | Out-Null
& $tarExe -xf $zipPath -C $extractDir
if ($LASTEXITCODE -ne 0) { Throw-Err "extract failed for $asset (tar exit $LASTEXITCODE)" }

$exe = Get-ChildItem -Path $extractDir -Recurse -Filter 'ferngeist-gateway.exe' | Select-Object -First 1
if (-not $exe) { Throw-Err "ferngeist-gateway.exe not found in $asset" }

# ---------------------------------------------------------------------------
# Install + start the daemon
# ---------------------------------------------------------------------------
$daemonArgs = @('daemon', 'install')
if ($Localhost) {
    Write-Step 'Installing + starting the daemon (per-user scheduled task, localhost only)'
} else {
    $daemonArgs += '--lan'
    Write-Step 'Installing + starting the daemon (per-user scheduled task, LAN enabled)'
}
# The task is scoped to the current user, so no elevation is needed (and
# elevating would register it in the admin account's profile when the UAC
# prompt is answered by a different user).
$daemonInstall = $exe.FullName
& $daemonInstall @daemonArgs
if ($LASTEXITCODE -ne 0) {
    Write-Warn "daemon install exited with code $LASTEXITCODE; the binary is at $daemonInstall - run 'ferngeist-gateway daemon install' to retry"
}

# ---------------------------------------------------------------------------
# Add the CLI to the user PATH
# ---------------------------------------------------------------------------
$binDir = Join-Path $env:LOCALAPPDATA 'FerngeistGateway\service\bin'
# Only when the daemon install actually put the binary there.
if (Test-Path -LiteralPath (Join-Path $binDir 'ferngeist-gateway.exe')) {
    $userPath = [Environment]::GetEnvironmentVariable('Path', 'User')
    if ($userPath -notlike "*$binDir*") {
        [Environment]::SetEnvironmentVariable('Path', "$binDir;$userPath", 'User')
        Write-Step "Added $binDir to your user PATH (new terminals will pick it up)."
    }
}

# ---------------------------------------------------------------------------
# Cleanup + done
# ---------------------------------------------------------------------------
if (-not $KeepDownloads) {
    Remove-Item -Recurse -Force -Path $setupDir -ErrorAction SilentlyContinue
}
if (Get-ScheduledTask -TaskName FerngeistGateway -ErrorAction SilentlyContinue) {
    Write-Step "Installed ferngeist-gateway $ver. The daemon is registered as the FerngeistGateway scheduled task and running."
} else {
    Write-Warn "Could not confirm the FerngeistGateway scheduled task. Run 'ferngeist-gateway daemon install' to retry."
}
Write-Host 'Check the daemon with:  ferngeist-gateway daemon status'
Write-Host 'Updates are manual: run `ferngeist-gateway update` when a new release is announced.'
