[CmdletBinding()]
param(
    [switch]$Full
)

$ErrorActionPreference = 'Stop'
$repo = Split-Path -Parent $PSScriptRoot
Push-Location $repo
try {
    $started = Get-Date
    $patterns = @(
        'TestDrive|TestPagination|TestCalendar|TestMutation'
    )
    if ($Full) {
        $patterns = @('')
    }

    $target = './internal/services'
    $runPattern = $patterns[0]
    Write-Output "agent-regression-benchmark started $(Get-Date -Format o)"
    if ($Full) {
        & go test -count=1 ./...
    } else {
        & go test -count=1 $target -run $runPattern
    }
    if ($LASTEXITCODE -ne 0) {
        throw "go test failed with exit code $LASTEXITCODE"
    }

    $elapsed = (Get-Date) - $started
    Write-Output ("agent-regression-benchmark passed in {0:N2}s" -f $elapsed.TotalSeconds)
} finally {
    Pop-Location
}
