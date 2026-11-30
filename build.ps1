#Requires -Version 5.1
<#
.SYNOPSIS
    Genera los ejecutables de novu-einvoice en bin/ (windows/amd64, linux/amd64, linux/arm64).

.DESCRIPTION
    Go puro, sin cgo: la compilación cruzada se hace desde este mismo equipo.
    -trimpath -ldflags="-s -w" quita rutas locales y símbolos (~9.2 MB -> ~6.5 MB).
    Las variables GOOS/GOARCH/CGO_ENABLED se restauran al terminar.

.PARAMETER Target
    all (default) | windows | linux | linux-arm64

.PARAMETER OutputDir
    Directorio de salida. Default: bin

.EXAMPLE
    .\build.ps1

.EXAMPLE
    .\build.ps1 -Target linux
#>
[CmdletBinding()]
param(
    [ValidateSet('all', 'windows', 'linux', 'linux-arm64')]
    [string]$Target = 'all',
    [string]$OutputDir = 'bin'
)

$ErrorActionPreference = 'Stop'

$root = Split-Path -Parent $MyInvocation.MyCommand.Path
Push-Location $root
$saved = @{
    GOOS      = $env:GOOS
    GOARCH    = $env:GOARCH
    CGO_ENABLED = $env:CGO_ENABLED
}
try {
    New-Item -ItemType Directory -Force -Path $OutputDir | Out-Null

    $targets = @()
    if ($Target -in 'all', 'windows') {
        $targets += [pscustomobject]@{ OS = 'windows'; Arch = 'amd64'; Name = 'novu-einvoice.exe' }
    }
    if ($Target -in 'all', 'linux') {
        $targets += [pscustomobject]@{ OS = 'linux'; Arch = 'amd64'; Name = 'novu-einvoice-linux-amd64' }
    }
    if ($Target -in 'all', 'linux-arm64') {
        $targets += [pscustomobject]@{ OS = 'linux'; Arch = 'arm64'; Name = 'novu-einvoice-linux-arm64' }
    }

    foreach ($t in $targets) {
        $env:CGO_ENABLED = '0'
        $env:GOOS = $t.OS
        $env:GOARCH = $t.Arch
        $out = Join-Path $OutputDir $t.Name
        Write-Host ("-> {0}/{1}  {2}" -f $t.OS, $t.Arch, $out)
        & go build -trimpath "-ldflags=-s -w" -o $out ./cmd/novu-einvoice
        if ($LASTEXITCODE -ne 0) {
            throw "go build falló para $($t.OS)/$($t.Arch) (exit $LASTEXITCODE)"
        }
    }

    Write-Host ''
    Get-ChildItem -Path $OutputDir -Filter 'novu-einvoice*' -File |
        Sort-Object Name |
        Select-Object Name, @{ Name = 'MB'; Expression = { [math]::Round($_.Length / 1MB, 2) } }, LastWriteTime |
        Format-Table -AutoSize
}
finally {
    if ($null -eq $saved.GOOS) { Remove-Item Env:GOOS -ErrorAction SilentlyContinue } else { $env:GOOS = $saved.GOOS }
    if ($null -eq $saved.GOARCH) { Remove-Item Env:GOARCH -ErrorAction SilentlyContinue } else { $env:GOARCH = $saved.GOARCH }
    if ($null -eq $saved.CGO_ENABLED) { Remove-Item Env:CGO_ENABLED -ErrorAction SilentlyContinue } else { $env:CGO_ENABLED = $saved.CGO_ENABLED }
    Pop-Location
}
