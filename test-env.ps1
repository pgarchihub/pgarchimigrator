# Starts a test environment with data: a PostgreSQL 14 source with a small
# shop, an empty PostgreSQL 18 target, and the dashboard.
#
#   .\test-env.ps1          start
#   .\test-env.ps1 -Down    stop and delete it, data included
param([switch]$Down)

$ErrorActionPreference = "Stop"
Set-Location $PSScriptRoot
$env:PGARCHIMIGRATOR_TEST_PG_VERSION = "14"
$project = "pgarchimigrator-testenv"
$compose = @("compose", "-p", $project, "-f", "deploy/docker-compose.dev.yml")
$data = Join-Path $PSScriptRoot ".test-env"

if ($Down) {
    docker @compose down -v
    if (Test-Path $data) { Remove-Item -Recurse -Force $data }
    exit $LASTEXITCODE
}

Write-Host "[1/4] Starting PostgreSQL 14 (port 55432) and 18 (port 55434)"
docker @compose up -d pg-logical pg-upgrade-target
if ($LASTEXITCODE -ne 0) { Write-Error "Docker could not start the databases. Is it running, and are the ports free?" }

Write-Host "[2/4] Waiting until both answer"
foreach ($service in "pg-logical", "pg-upgrade-target") {
    $ready = $false
    for ($i = 0; $i -lt 60 -and -not $ready; $i++) {
        docker @compose exec -T $service pg_isready -q -h 127.0.0.1 -U pgarchimigrator
        $ready = $LASTEXITCODE -eq 0
        if (-not $ready) { Start-Sleep -Seconds 1 }
    }
    if (-not $ready) { Write-Error "$service did not start" }
}

Write-Host "[3/4] Loading the sample shop into the source"
docker @compose cp deploy/test-env/shop.sql pg-logical:/tmp/shop.sql
docker @compose exec -T pg-logical psql -q -v ON_ERROR_STOP=1 -U pgarchimigrator -d pgarchimigrator_test -f /tmp/shop.sql
if ($LASTEXITCODE -ne 0) { Write-Error "The sample data could not be loaded" }

Write-Host "[4/4] Starting the dashboard on http://127.0.0.1:8080 (Ctrl+C stops it)"
Write-Host "      Database migration: source 127.0.0.1:55432, target 127.0.0.1:55434, replication host pg-logical:5432"
Write-Host "      User and password are in deploy/docker-compose.dev.yml"
New-Item -ItemType Directory -Force $data | Out-Null
$env:PGARCHIMIGRATOR_DATABASE_URL = "postgresql://pgarchimigrator:pgarchimigrator_dev_only@127.0.0.1:55432/pgarchimigrator_test?sslmode=disable"
$env:PGARCHIMIGRATOR_AUDIT_LOG_PATH = Join-Path $data "audit.jsonl"
go run ./cmd/pgarchimigrator serve --addr 127.0.0.1:8080 --state-db "$data/state.db" --auth-db "$data/auth.db" --upgrade-db "$data/upgrade.db"
