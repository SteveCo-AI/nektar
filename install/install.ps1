# nektar v0.1 zero-Docker native Windows installer:
#   & ([scriptblock]::Create((irm https://raw.githubusercontent.com/kryptokrates/nektar/master/install/install.ps1))) -Up
#   & ([scriptblock]::Create((irm https://raw.githubusercontent.com/kryptokrates/nektar/master/install/install.ps1))) -Up -Mainnet -Confirm I_UNDERSTAND
#   irm https://raw.githubusercontent.com/kryptokrates/nektar/master/install/install.ps1 | iex
param(
  [switch]$Up,
  [switch]$Embed,
  [switch]$Mainnet,
  [string]$Confirm = '',
  [string]$Wallet = '',
  [switch]$InstallService,
  [switch]$Dock,
  [switch]$Native
)

$ErrorActionPreference = 'Stop'
$InstallDir = if ($env:NEKTAR_BIN_DIR) { $env:NEKTAR_BIN_DIR } else { Join-Path $env:LOCALAPPDATA 'nektar' }

if ($Mainnet) {
  $conf = if ($Confirm) { $Confirm } else { $env:NEKTAR_MAINNET_CONFIRM }
  if ($conf -ne 'I_UNDERSTAND') {
    [Console]::Error.WriteLine('ERROR: -Mainnet spends REAL BSV and requires explicit -Confirm I_UNDERSTAND (or $env:NEKTAR_MAINNET_CONFIRM="I_UNDERSTAND").')
    exit 2
  }
}

New-Item -ItemType Directory -Force -Path $InstallDir | Out-Null

Write-Output "`n== nektar v0.1 install (native single static Go binary — zero Docker, zero Node.js) =="
$zip = Join-Path $env:TEMP 'nektar-windows-amd64.zip'
$sums = Join-Path $env:TEMP 'nektar-SHA256SUMS'
$baseDl = 'https://github.com/kryptokrates/nektar/releases/latest/download'
Write-Output '-- downloading nektar-windows-amd64.zip and SHA256SUMS from latest GitHub release'
Invoke-WebRequest -UseBasicParsing -Uri "$baseDl/nektar-windows-amd64.zip" -OutFile $zip
try {
  Invoke-WebRequest -UseBasicParsing -Uri "$baseDl/SHA256SUMS" -OutFile $sums
  $line = Get-Content $sums | Where-Object { $_ -match 'nektar-windows-amd64\.zip$' } | Select-Object -First 1
  if (-not $line) {
    throw 'nektar-windows-amd64.zip missing from SHA256SUMS — refusing unverified binary'
  }
  $want = ($line -split '\s+')[0].ToLowerInvariant()
  if (-not $want -or $want.Length -ne 64) {
    throw 'Invalid SHA-256 entry in SHA256SUMS — refusing unverified binary'
  }
  $got = (Get-FileHash -Algorithm SHA256 -Path $zip).Hash.ToLowerInvariant()
  if ($got -ne $want) {
    throw "SHA-256 mismatch for nektar-windows-amd64.zip (got $got, want $want)"
  }
  Write-Output '✓ verified SHA-256 checksum for nektar-windows-amd64.zip'
  $extractTmp = Join-Path $env:TEMP ("nektar-extract-" + [Guid]::NewGuid().ToString('N'))
  New-Item -ItemType Directory -Force -Path $extractTmp | Out-Null
  Expand-Archive -Path $zip -DestinationPath $extractTmp -Force
  $sigFile = Join-Path $env:TEMP 'nektar-SHA256SUMS.ed25519'
  $hasSig = $false
  try {
    Invoke-WebRequest -UseBasicParsing -Uri "$baseDl/SHA256SUMS.ed25519" -OutFile $sigFile -ErrorAction Stop
    $hasSig = $true
  } catch {
    if ($env:NEKTAR_REQUIRE_RELEASE_SIG -eq '1') {
      throw 'SHA256SUMS.ed25519 missing and NEKTAR_REQUIRE_RELEASE_SIG=1'
    }
  }
  if ($hasSig) {
    $tmpExe = Join-Path $extractTmp 'nektar.exe'
    & $tmpExe version --verify-sums $sums $sigFile
    if ($LASTEXITCODE -ne 0) {
      Remove-Item $extractTmp -Recurse -Force -ErrorAction SilentlyContinue
      throw 'Ed25519 release signature verification failed'
    }
    Remove-Item $sigFile -Force -ErrorAction SilentlyContinue
  }
  Move-Item -Path (Join-Path $extractTmp 'nektar.exe') -Destination (Join-Path $InstallDir 'nektar.exe') -Force
  Remove-Item $extractTmp -Recurse -Force -ErrorAction SilentlyContinue
} finally {
  Remove-Item $sums -Force -ErrorAction SilentlyContinue
  Remove-Item $zip -Force -ErrorAction SilentlyContinue
}
Write-Output "✓ installed native nektar.exe -> $InstallDir\nektar.exe"

$userPath = [Environment]::GetEnvironmentVariable('Path', 'User')
if (-not $userPath -or ($userPath -split ';' | Where-Object { $_ -ieq $InstallDir }).Count -eq 0) {
  $newPath = if ($userPath) { "$userPath;$InstallDir" } else { $InstallDir }
  [Environment]::SetEnvironmentVariable('Path', $newPath, 'User')
  $env:Path = "$env:Path;$InstallDir"
  Write-Output "Added $InstallDir to User PATH"
}

$exe = Join-Path $InstallDir 'nektar.exe'

if ($Up) {
  $upArgs = @('up')
  if ($Mainnet) {
    $conf = if ($Confirm) { $Confirm } else { $env:NEKTAR_MAINNET_CONFIRM }
    if ($conf -ne 'I_UNDERSTAND') {
      [Console]::Error.WriteLine('ERROR: -Mainnet spends REAL BSV and requires explicit -Confirm I_UNDERSTAND (or $env:NEKTAR_MAINNET_CONFIRM="I_UNDERSTAND").')
      exit 2
    }
    $upArgs += @('--network', 'main', '--confirm', $conf)
  }
  if ($Wallet) {
    $upArgs += @('--wallet', $Wallet)
  }
  if ($InstallService) {
    $upArgs += '--install-service'
  }
  & $exe @upArgs
  if ($Embed) {
    & $exe embed setup
  }
} elseif ($Embed) {
  & $exe embed setup
} elseif ($Dock) {
  & $exe dock auto
} else {
  Write-Output "`nNext (zero Docker, zero sidecars):"
  Write-Output "  nektar init            # < 3s zero-daemon onboarding + auto-dock AI apps + offline receipt check"
  Write-Output "  nektar up              # start background Testnet daemon (:18430) + auto-dock AI apps"
  Write-Output "  nektar up --mainnet --confirm I_UNDERSTAND   # go live on BSV Mainnet (:18420, isolated ~/.nektar/main)"
  Write-Output "  nektar embed setup     # enable local private-safe multilingual bge-m3 semantic recall (via Ollama)"
  Write-Output "  nektar hub up --domain hub.example.com --mainnet --confirm I_UNDERSTAND  # launch a zero-Docker LightBSV Hub"
  Write-Output "  nektar open            # open Dashboard (1-click recall, capsules, wallet & Hubs)"
  Write-Output "  nektar doctor          # check wallet, obligations, policies, Hubs & cohort health`n"
}
