# nektar v0.1 zero-Docker native Windows installer (pure 7-bit ASCII for Windows PowerShell 5.1 & PowerShell 7):
#   irm https://nektar.run/install.ps1 | iex
#   & ([scriptblock]::Create((irm https://nektar.run/install.ps1))) -Mainnet -Confirm I_UNDERSTAND
#   & ([scriptblock]::Create((irm https://nektar.run/install.ps1))) -NoUp
param(
  [switch]$Up,
  [switch]$NoUp,
  [switch]$BinaryOnly,
  [switch]$Embed,
  [switch]$Mainnet,
  [Alias('MainnetConfirm')]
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

Write-Output "`n== nektar v0.1 install (native single static Go binary -- zero Docker, zero Node.js) =="
$zip = Join-Path $env:TEMP 'nektar-windows-amd64.zip'
$sums = Join-Path $env:TEMP 'nektar-SHA256SUMS'
$baseDl = 'https://github.com/kryptokrates/nektar/releases/latest/download'
Write-Output '-- downloading nektar-windows-amd64.zip and SHA256SUMS from latest GitHub release'
Invoke-WebRequest -UseBasicParsing -Uri "$baseDl/nektar-windows-amd64.zip" -OutFile $zip
try {
  Invoke-WebRequest -UseBasicParsing -Uri "$baseDl/SHA256SUMS" -OutFile $sums
  $line = Get-Content $sums | Where-Object { $_ -match 'nektar-windows-amd64\.zip$' } | Select-Object -First 1
  if (-not $line) {
    throw 'nektar-windows-amd64.zip missing from SHA256SUMS -- refusing unverified binary'
  }
  $want = ($line -split '\s+')[0].ToLowerInvariant()
  if (-not $want -or $want.Length -ne 64) {
    throw 'Invalid SHA-256 entry in SHA256SUMS -- refusing unverified binary'
  }
  $got = (Get-FileHash -Algorithm SHA256 -Path $zip).Hash.ToLowerInvariant()
  if ($got -ne $want) {
    throw "SHA-256 mismatch for nektar-windows-amd64.zip (got $got, want $want)"
  }
  Write-Output '[OK] verified SHA-256 checksum for nektar-windows-amd64.zip'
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
  $destExe = Join-Path $InstallDir 'nektar.exe'
  if (Test-Path $destExe) {
    # Stop any running Nektar background daemon so replacing nektar.exe never hits Windows file-lock Access Denied.
    foreach ($net in @('testnet', 'main')) {
      try { & $destExe down --network $net 2>$null | Out-Null } catch {
        try { & $destExe stop --network $net 2>$null | Out-Null } catch {}
      }
    }
    Start-Sleep -Milliseconds 300
    try {
      Move-Item -Path (Join-Path $extractTmp 'nektar.exe') -Destination $destExe -Force
    } catch {
      $oldExe = "$destExe.old"
      Remove-Item $oldExe -Force -ErrorAction SilentlyContinue
      Rename-Item -Path $destExe -NewName (Split-Path $oldExe -Leaf) -Force
      Move-Item -Path (Join-Path $extractTmp 'nektar.exe') -Destination $destExe -Force
    }
  } else {
    Move-Item -Path (Join-Path $extractTmp 'nektar.exe') -Destination $destExe -Force
  }
  Remove-Item $extractTmp -Recurse -Force -ErrorAction SilentlyContinue
} finally {
  Remove-Item $sums -Force -ErrorAction SilentlyContinue
  Remove-Item $zip -Force -ErrorAction SilentlyContinue
}
$exe = Join-Path $InstallDir 'nektar.exe'
$verLine = try { (& $exe version 2>$null | Select-Object -First 1) } catch { '' }
if ($verLine) {
  Write-Output "[OK] installed native $verLine -> $exe"
} else {
  Write-Output "[OK] installed native nektar.exe -> $exe"
}

$pathAdded = $false
$userPath = [Environment]::GetEnvironmentVariable('Path', 'User')
if (-not $userPath -or ($userPath -split ';' | Where-Object { $_ -ieq $InstallDir }).Count -eq 0) {
  $newPath = if ($userPath) { "$userPath;$InstallDir" } else { $InstallDir }
  [Environment]::SetEnvironmentVariable('Path', $newPath, 'User')
  $pathAdded = $true
  Write-Output "[OK] added $InstallDir to User PATH"
}
if (($env:Path -split ';' | Where-Object { $_ -ieq $InstallDir }).Count -eq 0) {
  $env:Path = "$env:Path;$InstallDir"
}

$shouldUp = (-not $NoUp) -and (-not $BinaryOnly) -and ((-not $Dock) -or $Up)

if ($shouldUp) {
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
    & $exe mem embed setup
  }
} elseif ($Embed) {
  & $exe mem embed setup
} elseif ($Dock) {
  & $exe dock auto
} else {
  Write-Output "`nNext:"
  Write-Output "  nektar up                                  # start Testnet daemon (:18430), auto-dock AI apps & open Dashboard"
  Write-Output "  nektar up --mainnet --confirm I_UNDERSTAND # start BSV Mainnet daemon (:18420, isolated ~/.nektar/main)`n"
}

Write-Output "`nInstallation complete."
Write-Output "  Binary: $exe"
if ($pathAdded) {
  Write-Output "  Note: Open a new terminal (or restart your IDE) before running 'nektar', or invoke directly:"
  Write-Output "        $exe status"
}
