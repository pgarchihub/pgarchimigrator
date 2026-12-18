# install.ps1 — one-line installer for pgArchiMigrator's portable
# Windows package (see scripts/build-artifact.sh's own "portable" mode
# and deploy/platforms/windows-x64.json for exactly what this
# downloads). See install.sh's own header comment for the Linux/macOS
# equivalent and the full reasoning behind every step here — this
# mirrors it exactly, just in PowerShell.
#
# Usage:
#   irm https://raw.githubusercontent.com/pgarchihub/pgarchimigrator/main/scripts/install.ps1 | iex
#
# Override the version (default: latest GitHub release):
#   $env:PGARCHIMIGRATOR_VERSION = "v2.1.1"
#   irm .../install.ps1 | iex
#
# Download from somewhere other than GitHub, such as an internal mirror:
#   $env:PGARCHIMIGRATOR_DOWNLOAD_BASE = "https://mirror.example/pgarchimigrator"

$ErrorActionPreference = "Stop"
# The progress bar makes downloads many times slower in Windows PowerShell 5.1.
$ProgressPreference = "SilentlyContinue"

$Repo = "pgarchihub/pgarchimigrator"

# --- 1. Architecture — deploy/platforms/ only publishes windows-x64.json
#     today; a 32-bit or ARM64 Windows machine has no matching package.
$arch = $env:PROCESSOR_ARCHITECTURE
if ($arch -ne "AMD64") {
    Write-Error "unsupported architecture: $arch (only windows-x64 is currently published - see deploy/platforms/)"
    exit 1
}
Write-Host "Detected platform: windows-x64"

# --- 2. Resolve the version and download URL.
$version = $env:PGARCHIMIGRATOR_VERSION
if (-not $version) {
    Write-Host "Resolving the latest release..."
    $release = Invoke-RestMethod -Uri "https://api.github.com/repos/$Repo/releases/latest"
    $version = $release.tag_name
    if (-not $version) {
        Write-Error "could not resolve the latest release version - set `$env:PGARCHIMIGRATOR_VERSION explicitly"
        exit 1
    }
}
Write-Host "Installing pgArchiMigrator $version"

# Tags carry a leading "v", package names do not (see build-artifact.sh).
$packageName = "pgarchimigrator-$($version -replace '^v', '')-windows-x64"
$archiveName = "$packageName.zip"
$releaseBase = $env:PGARCHIMIGRATOR_DOWNLOAD_BASE
if (-not $releaseBase) { $releaseBase = "https://github.com/$Repo/releases/download/$version" }

$tmpDir = Join-Path ([System.IO.Path]::GetTempPath()) ([System.Guid]::NewGuid().ToString())
New-Item -ItemType Directory -Path $tmpDir | Out-Null
try {
    $archivePath = Join-Path $tmpDir $archiveName
    Write-Host "Downloading $archiveName..."
    try {
        Invoke-WebRequest -UseBasicParsing -Uri "$releaseBase/$archiveName" -OutFile $archivePath
    } catch {
        Write-Error "failed to download $archiveName - check that $version was actually released for windows-x64"
        exit 1
    }

    $checksumsPath = Join-Path $tmpDir "checksums.sha256"
    Write-Host "Downloading checksums.sha256..."
    try {
        Invoke-WebRequest -UseBasicParsing -Uri "$releaseBase/checksums.sha256" -OutFile $checksumsPath
    } catch {
        Write-Error "failed to download checksums.sha256"
        exit 1
    }

    # --- 3. Verify the download's integrity — see install.sh's own
    #     header comment for exactly what this does and does not
    #     guarantee (transport and checksum only).
    Write-Host "Verifying checksum..."
    $expectedLine = Get-Content $checksumsPath | Where-Object { $_ -match [regex]::Escape($archiveName) }
    if (-not $expectedLine) {
        Write-Error "no checksum entry found for $archiveName in checksums.sha256"
        exit 1
    }
    $expectedHash = ($expectedLine -split '\s+')[0]
    $actualHash = (Get-FileHash -Path $archivePath -Algorithm SHA256).Hash
    if ($actualHash.ToLower() -ne $expectedHash.ToLower()) {
        Write-Error "CHECKSUM MISMATCH - the downloaded archive does not match checksums.sha256. Do not run this build; try again or report this."
        exit 1
    }
    Write-Host "Checksum OK."

    # --- 4. Extract into this project's own standard install directory
    #     — matching internal/deploylayout's own DefaultEcosystemRoot()
    #     + ProductPathSegments exactly (%LOCALAPPDATA%\ArchiOrbitLabs\
    #     Platforms\PostgreSQL\pgArchiMigrator), so a script install
    #     lands in the SAME place a manual unpack would.
    $installDir = Join-Path $env:LOCALAPPDATA "ArchiOrbitLabs\Platforms\PostgreSQL\pgArchiMigrator"
    New-Item -ItemType Directory -Path $installDir -Force | Out-Null

    Write-Host "Extracting to $installDir..."
    $extractDir = Join-Path $tmpDir "extracted"
    Expand-Archive -Path $archivePath -DestinationPath $extractDir -Force

    # build-artifact.sh places the binary in the package's bin/
    # directory. Copy just the binary, so a re-run doesn't accumulate
    # old package metadata.
    $binaryPath = Join-Path $extractDir "$packageName\bin\pgarchimigrator.exe"
    if (-not (Test-Path $binaryPath)) {
        Write-Error "the package does not contain bin\pgarchimigrator.exe - please report this"
        exit 1
    }
    Copy-Item -Path $binaryPath -Destination (Join-Path $installDir "pgarchimigrator.exe") -Force

    Write-Host ""
    Write-Host "pgArchiMigrator $version installed to:"
    Write-Host "  $installDir\pgarchimigrator.exe"
    Write-Host ""
    Write-Host "Add it to your PATH for this session (this script never edits your permanent PATH for you):"
    Write-Host "  `$env:PATH = `"$installDir;`$env:PATH`""
    Write-Host ""
    Write-Host "To add it permanently, use Windows' own 'Edit environment variables for your account' settings, or:"
    Write-Host "  [Environment]::SetEnvironmentVariable('PATH', `"$installDir;`" + [Environment]::GetEnvironmentVariable('PATH', 'User'), 'User')"
    Write-Host ""
    Write-Host "Get started:"
    Write-Host "  & `"$installDir\pgarchimigrator.exe`" --help"
} finally {
    Remove-Item -Path $tmpDir -Recurse -Force -ErrorAction SilentlyContinue
}
