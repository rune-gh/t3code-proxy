# Start the hub with Docker Compose from any working directory.
$ErrorActionPreference = "Stop"

Write-Host "1) Run the published image"
Write-Host "2) Build from source and run"
$choice = Read-Host -Prompt "Enter choice [1-2]"

$previousImage = $env:T3CODE_PROXY_IMAGE
Push-Location -LiteralPath (Split-Path -Parent $PSScriptRoot)
try {
    switch ($choice) {
        "1" {
            docker compose up -d --remove-orphans --no-build
        }
        "2" {
            $tag = git tag --list "v[0-9]*" --points-at HEAD | Select-Object -First 1
            $version = if ($tag) { $tag.Substring(1) } else { "dev" }
            $commit = git rev-parse --short=8 HEAD
            $date = git log -1 --format=%cI HEAD

            $env:T3CODE_PROXY_IMAGE = "t3code-proxy:local"
            docker compose build --build-arg VERSION=$version --build-arg COMMIT=$commit --build-arg BUILD_DATE=$date
            if ($LASTEXITCODE -ne 0) { throw "Docker Compose build failed." }
            docker compose up -d --remove-orphans --pull never
        }
        default { throw "Invalid choice. Enter 1 or 2." }
    }
    if ($LASTEXITCODE -ne 0) { throw "Docker Compose failed to start the hub." }
    Write-Host "Run 'docker compose logs -f' from the repository root to see the logs."
} finally {
    $env:T3CODE_PROXY_IMAGE = $previousImage
    Pop-Location
}
