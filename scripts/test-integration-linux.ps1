# Run the integration suite in a Linux container, like CI does.
#
# Linux is the deployment target. A Windows-only pass is not parity: ffmpeg,
# path errors and file permissions behave differently on Linux. This script
# uses the same Go image, database 15 and container command as CI.
[CmdletBinding()]
param(
    [string]$DatabaseUrl = "postgres://parentbot:parentbot@host.docker.internal:5432/parentbot_test?sslmode=disable",
    [string]$RedisUrl = "redis://host.docker.internal:6379/15"
)

$ErrorActionPreference = "Stop"
$repo = Split-Path -Parent $PSScriptRoot
Push-Location $repo
try {
    $dbName = ([Uri]$DatabaseUrl).AbsolutePath.TrimStart("/")
    if (-not $dbName.EndsWith("_test")) {
        throw "refusing to run: TEST_DATABASE_URL must name a database ending in _test (got '$dbName')"
    }

    docker compose up -d --wait
    if ($LASTEXITCODE -ne 0) { throw "docker compose up failed" }

    $exists = docker compose exec -T postgres psql -U parentbot -d postgres -tAc "SELECT 1 FROM pg_database WHERE datname = '$dbName'"
    if ($LASTEXITCODE -ne 0) { throw "could not inspect docker-compose Postgres" }
    if (($exists | Out-String).Trim() -ne "1") {
        docker compose exec -T postgres createdb -U parentbot $dbName
        if ($LASTEXITCODE -ne 0) { throw "could not create test database '$dbName'" }
    }

    $mount = $repo -replace "\\", "/"
    docker build -t parentbot-linux-test:local -f scripts/linux-test.Dockerfile .
    if ($LASTEXITCODE -ne 0) { throw "docker build failed" }

    $testCommand = "ffmpeg -version >/dev/null && goose -dir migrations postgres '$DatabaseUrl' up && go test -count=1 -tags integration -race -p 1 -timeout 600s ./..."
    docker run --rm `
        -v "${mount}:/src" `
        -v parentbot-gomod:/go/pkg/mod `
        -v parentbot-gocache:/root/.cache/go-build `
        -w /src `
        -e "TEST_DATABASE_URL=$DatabaseUrl" `
        -e "TEST_REDIS_URL=$RedisUrl" `
        parentbot-linux-test:local `
        sh -c $testCommand
    if ($LASTEXITCODE -ne 0) { throw "Linux integration tests failed" }
} finally {
    Pop-Location
}

# Docker writes progress to stderr. Windows PowerShell can turn that into a
# non-zero process status even when every test passed, so success is explicit.
exit 0
