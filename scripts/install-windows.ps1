# - - - - - - - - - - - - - - - - - - - - - - - - -
##@Version           :  202611242148-git
# @@Author           :  apimgr
# @@Contact          :  https://github.com/apimgr
# @@License          :  WTFPL
# @@ReadME            :  README.md
# @@Copyright        :  Copyright (c) 2026 apimgr
# @@Created          :  Tuesday, November 24, 2026 21:48 EST
# @@File             :  install-windows.ps1
# @@Description      :  Download and install the verified Quotes Windows release.
# @@Changelog        :  Verify release checksums and use the binary service installer.
# @@TODO             :  None
# @@Other            :  Adds the binary directory to PATH.
# @@Resource         :  https://github.com/apimgr/quotes/releases/latest
# @@Terminal App     :  no
# @@sudo/root        :  yes
# @@Template         :  PowerShell
# - - - - - - - - - - - - - - - - - - - - - - - - -
$Version = "202611242148-git"
$ErrorActionPreference = "Stop"

$ProjectName = "quotes"
$ProjectOrg = "apimgr"
$ReleaseUrl = "https://github.com/$ProjectOrg/$ProjectName/releases/latest/download"
$Architecture = [Environment]::GetEnvironmentVariable("PROCESSOR_ARCHITECTURE")
$ArchitectureOverride = [Environment]::GetEnvironmentVariable("PROCESSOR_ARCHITEW6432")
if ($ArchitectureOverride -eq "ARM64" -or $Architecture -eq "ARM64") {
    $Architecture = "arm64"
} elseif ([Environment]::Is64BitOperatingSystem) {
    $Architecture = "amd64"
} else {
    throw "Quotes requires 64-bit Windows."
}

$Identity = [Security.Principal.WindowsIdentity]::GetCurrent()
$Principal = [Security.Principal.WindowsPrincipal]::new($Identity)
$IsAdministrator = $Principal.IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)
if ($IsAdministrator) {
    $InstallDirectory = Join-Path $env:ProgramFiles "Quotes"
} else {
    $InstallDirectory = Join-Path $env:LOCALAPPDATA "Quotes\bin"
}

$Asset = "$ProjectName-windows-$Architecture.exe"
$ChecksumAsset = "sha256.txt"
$TempRoot = Join-Path $env:TEMP $ProjectOrg
$TempDirectory = Join-Path $TempRoot "$ProjectName-install-$([Guid]::NewGuid().ToString('N'))"
New-Item -ItemType Directory -Force -Path $TempDirectory | Out-Null

try {
    $DownloadedBinary = Join-Path $TempDirectory $Asset
    $ChecksumPath = Join-Path $TempDirectory $ChecksumAsset
    Invoke-WebRequest -Uri "$ReleaseUrl/$Asset" -OutFile $DownloadedBinary
    Invoke-WebRequest -Uri "$ReleaseUrl/$ChecksumAsset" -OutFile $ChecksumPath

    $EscapedAsset = [Regex]::Escape($Asset)
    $ChecksumPattern = "^([a-fA-F0-9]{64})\s+\*?\./$EscapedAsset$"
    $ChecksumLine = Get-Content -LiteralPath $ChecksumPath | Where-Object { $_ -match $ChecksumPattern } | Select-Object -First 1
    if (-not $ChecksumLine) {
        throw "No SHA-256 checksum entry found for $Asset."
    }
    $ExpectedChecksum = [Regex]::Match($ChecksumLine, $ChecksumPattern).Groups[1].Value.ToUpperInvariant()
    $ActualChecksum = (Get-FileHash -LiteralPath $DownloadedBinary -Algorithm SHA256).Hash.ToUpperInvariant()
    if ($ExpectedChecksum -ne $ActualChecksum) {
        throw "SHA-256 verification failed for $Asset."
    }

    New-Item -ItemType Directory -Force -Path $InstallDirectory | Out-Null
    $BinaryPath = Join-Path $InstallDirectory "$ProjectName.exe"
    Move-Item -LiteralPath $DownloadedBinary -Destination $BinaryPath -Force

    $PathScope = if ($IsAdministrator) { "Machine" } else { "User" }
    $CurrentPath = [Environment]::GetEnvironmentVariable("Path", $PathScope)
    $PathEntries = @($CurrentPath -split ";" | Where-Object { $_ })
    if ($InstallDirectory -notin $PathEntries) {
        [Environment]::SetEnvironmentVariable("Path", (($PathEntries + $InstallDirectory) -join ";"), $PathScope)
        $env:Path = "$env:Path;$InstallDirectory"
    }

    Write-Host "Installed verified binary: $BinaryPath" -ForegroundColor Green
    if ($IsAdministrator) {
        & $BinaryPath --service --install
        if ($LASTEXITCODE -ne 0) {
            throw "The Quotes service installation failed with exit code $LASTEXITCODE."
        }
        Write-Host "Service installed and started. Inspect it with: sc.exe query quotes" -ForegroundColor Green
    } else {
        Write-Host "Run PowerShell as Administrator to install the Windows service."
        Write-Host "Start the server manually with: `"$BinaryPath`" --port 8080"
    }
} finally {
    if (Test-Path -LiteralPath $TempDirectory) {
        Remove-Item -LiteralPath $TempDirectory -Recurse -Force
    }
}
