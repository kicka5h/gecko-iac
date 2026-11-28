# End-to-end smoke test for a gecko.exe built with `-tags geckotest`.
#
#   pwsh scripts/smoke.ps1 C:\path\to\gecko.exe
#
# The Windows counterpart of scripts/smoke.sh. It also checks that state and
# secrets files are restricted to the current user.
param([Parameter(Mandatory = $true)][string]$Gecko)

$ErrorActionPreference = "Stop"
$Gecko = (Resolve-Path $Gecko).Path

$Work = Join-Path ([System.IO.Path]::GetTempPath()) ("gecko-smoke-" + [System.Guid]::NewGuid().ToString("N"))
New-Item -ItemType Directory -Path $Work | Out-Null
$env:GECKO_FAKE_DIR = Join-Path $Work "fake"
$env:NO_COLOR = "1"
$env:GECKO_SECRETS_PASSPHRASE = "smoke-test-passphrase"

function Step($msg) { Write-Host ""; Write-Host "== $msg" }
function Fail($msg) { Write-Host "SMOKE TEST FAILED: $msg" -ForegroundColor Red; exit 1 }
function Count() {
    if (-not (Test-Path $env:GECKO_FAKE_DIR)) { return 0 }
    return @(Get-ChildItem $env:GECKO_FAKE_DIR).Count
}
function Run() {
    # Runs gecko, discards its output, and fails the test on a non-zero exit.
    $name = $args -join " "
    & $Gecko @args | Out-Null
    if ($LASTEXITCODE -ne 0) { Fail "gecko $name exited with $LASTEXITCODE" }
}
function AssertPrivate($path) {
    $acl = (& icacls $path) -join "`n"
    foreach ($wide in @("Everyone", "BUILTIN\Users", "Authenticated Users", "(I)")) {
        if ($acl.Contains($wide)) { Fail "$path is accessible beyond its owner (found $wide):`n$acl" }
    }
}

try {
    Step "version"
    & $Gecko --version
    if ($LASTEXITCODE -ne 0) { Fail "--version" }

    Step "hatch"
    $Project = Join-Path $Work "project"
    New-Item -ItemType Directory -Path $Project | Out-Null
    Set-Location $Project
    Run hatch smoke --providers proxmox
    if (-not (Test-Path ".gecko")) { Fail "hatch did not create .gecko" }

    # Replace the scaffold with a project for the fake provider, written with
    # CRLF line endings as a Windows editor would.
    Get-ChildItem -Directory | Where-Object { $_.Name -ne ".gecko" } | Remove-Item -Recurse -Force
    Get-ChildItem -Filter *.scute | Remove-Item -Force
    New-Item -ItemType Directory -Path "dev" | Out-Null
    $scute = @(
        'territory "smoke"', 'end', '',
        'habitat "fake"', '  token: secret("api.token")', 'end', '',
        'spawn "fake:thing" as "db"', '  size: 1', 'end', '',
        'spawn "fake:thing" as "web"', '  needs: @db', '  size: 2', 'end', ''
    ) -join "`r`n"
    [System.IO.File]::WriteAllText((Join-Path $Project "dev\main.scute"), $scute)

    Step "secrets"
    "s3cr3t" | & $Gecko hide set api.token | Out-Null
    if ($LASTEXITCODE -ne 0) { Fail "hide set" }
    $listed = (& $Gecko hide list) -join "`n"
    if (-not $listed.Contains("api.token")) { Fail "hide list does not show the secret" }
    if ((Get-Content ".gecko\secrets.gecko" -Raw).Contains("s3cr3t")) { Fail "the secret is stored in plain text" }
    AssertPrivate ".gecko\secrets.gecko"

    Step "check"
    Run check

    Step "crawl"
    Run crawl
    if ((Count) -ne 0) { Fail "crawl created resources" }

    Step "grip"
    Run grip --auto-approve
    if ((Count) -ne 2) { Fail "grip should create 2 resources, found $(Count)" }
    $state = ".gecko\state\main.dev.json"
    if (-not (Test-Path $state)) { Fail "no state file was written" }
    if ((Get-Content $state -Raw).Contains("s3cr3t")) { Fail "the secret leaked into state" }
    if (Test-Path ".gecko\state\*.lock") { Fail "the state lock was not released" }
    AssertPrivate $state

    Step "grip again (no changes)"
    Run grip --auto-approve
    if ((Count) -ne 2) { Fail "second grip changed the resource count" }

    Step "update"
    $edited = (Get-Content "dev\main.scute" -Raw).Replace("size: 2", "size: 3")
    [System.IO.File]::WriteAllText((Join-Path $Project "dev\main.scute"), $edited)
    Run grip --auto-approve
    $web = Get-Content (Join-Path $env:GECKO_FAKE_DIR "fake_thing__web.json") -Raw
    if (-not $web.Contains('"size":3')) { Fail "the update did not reach the provider" }

    Step "state"
    $states = (& $Gecko clutch list) -join "`n"
    if (-not $states.Contains("dev")) { Fail "clutch list does not show the state" }

    Step "fmt"
    Run fmt
    Run check

    Step "molt"
    Run molt --auto-approve
    if ((Count) -ne 0) { Fail "molt left $(Count) resources behind" }

    Write-Host ""
    Write-Host "SMOKE TEST PASSED"
}
finally {
    Set-Location ([System.IO.Path]::GetTempPath())
    Remove-Item -Recurse -Force $Work -ErrorAction SilentlyContinue
}
