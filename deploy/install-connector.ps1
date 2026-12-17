<#
.SYNOPSIS
  Install the Agents Waystation Connector on Windows.

.DESCRIPTION
  Installs waystation-connector.exe, pairs this machine with a Waystation
  server, and registers a per-user startup entry (the Connector does not run as
  a Windows service yet). No Administrator rights are normally required.

.EXAMPLE
  .\deploy\install-connector.ps1 -Server http://127.0.0.1:8080 -PairCode ABC123

.EXAMPLE
  .\deploy\install-connector.ps1 -Server https://aw.example.com -PairCode ABC123 `
      -Binary .\waystation-connector.exe
#>
[CmdletBinding()]
param(
  [Parameter(Mandatory = $true)][string]$Server,
  [string]$PairCode = "",
  [string]$Binary = "",
  [string]$InstallDir = "",
  [string]$StateDir = "",
  [switch]$Download,
  [switch]$NoPair,
  [switch]$NoService,
  [string]$Version = "",
  [string]$Repo = ""
)

$ErrorActionPreference = "Stop"
$Root = Split-Path -Parent $PSScriptRoot
if (-not $Version) { $Version = if ($env:WAYSTATION_VERSION) { $env:WAYSTATION_VERSION } else { "latest" } }
if (-not $Repo) { $Repo = if ($env:WAYSTATION_REPO) { $env:WAYSTATION_REPO } else { "wkcaeser/agents-waystation" } }
if (-not $InstallDir) { $InstallDir = Join-Path $env:LOCALAPPDATA "AgentsWaystation" }
if (-not $StateDir) { $StateDir = Join-Path $HOME ".waystation\connector" }
if (-not $NoPair -and -not $PairCode) { throw "-PairCode is required unless -NoPair is used" }

$Arch = if ($env:PROCESSOR_ARCHITECTURE -eq "ARM64") { "arm64" } else { "amd64" }
function Get-ConnectorAsset {
  $base = if ($Version -eq "latest") {
    "https://github.com/$Repo/releases/latest/download"
  } else {
    "https://github.com/$Repo/releases/download/v$($Version.TrimStart('v'))"
  }
  return "$base/windows-$Arch`_waystation-connector.exe"
}

# 1. Resolve a binary: -Binary, checkout build, or GitHub release download.
if (-not $Binary) {
  $candidate = Join-Path $Root "bin\waystation-connector.exe"
  if (Test-Path $candidate) { $Binary = $candidate }
}
if (-not $Binary -and -not $Download -and (Get-Command go -ErrorAction SilentlyContinue) -and
    (Test-Path (Join-Path $Root "src\services\connector\cmd\waystation-connector\main.go"))) {
  Write-Host "[install] building connector from source"
  New-Item -ItemType Directory -Force (Join-Path $env:TEMP "waystation-install") | Out-Null
  Push-Location $Root
  try {
    & go build -trimpath -o (Join-Path $env:TEMP "waystation-install\waystation-connector.exe") ./src/services/connector/cmd/waystation-connector
    if ($LASTEXITCODE -ne 0) { throw "go build failed with exit code $LASTEXITCODE" }
  } finally { Pop-Location }
  $Binary = Join-Path $env:TEMP "waystation-install\waystation-connector.exe"
}
if (-not $Binary -or -not (Test-Path $Binary)) {
  $asset = Get-ConnectorAsset
  $target = Join-Path $env:TEMP "waystation-install\waystation-connector.exe"
  New-Item -ItemType Directory -Force (Split-Path -Parent $target) | Out-Null
  Write-Host "[install] downloading $asset"
  Invoke-WebRequest -Uri $asset -OutFile $target -UseBasicParsing
  $Binary = $target
}

# 2. Install.
New-Item -ItemType Directory -Force $InstallDir | Out-Null
$Exe = Join-Path $InstallDir "waystation-connector.exe"
Copy-Item -Force $Binary $Exe
New-Item -ItemType Directory -Force $StateDir | Out-Null
Write-Host "[install] connector: $Exe"

# 3. Pair.
if (-not $NoPair) {
  Write-Host "[install] pairing with $Server"
  & $Exe pair --server $Server --pair-code $PairCode --state-dir $StateDir
  if ($LASTEXITCODE -ne 0) { throw "connector pair failed with exit code $LASTEXITCODE" }
} else {
  Write-Host "[install] skipping pairing (-NoPair); state dir: $StateDir"
}

# 4. Start at login through a hidden per-user launcher.
if (-not $NoService) {
  $Startup = [Environment]::GetFolderPath("Startup")
  $Launcher = Join-Path $Startup "waystation-connector.vbs"
  $vbs = @"
Set sh = CreateObject("WScript.Shell")
sh.Run """$Exe"" run --state-dir ""$StateDir""", 0, False
"@
  Set-Content -Path $Launcher -Value $vbs -Encoding ASCII
  Start-Process -FilePath "wscript.exe" -ArgumentList "`"$Launcher`"" -WindowStyle Hidden
  Write-Host "[install] startup entry: $Launcher"
} else {
  Write-Host "[install] skipping startup entry (-NoService); run manually:"
  Write-Host "  & '$Exe' run --state-dir '$StateDir'"
}

Write-Host "[install] done. Check with: & '$Exe' status --state-dir '$StateDir' --online"
