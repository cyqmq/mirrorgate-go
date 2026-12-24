#requires -Version 5.1
<#
.SYNOPSIS
  Cross-compiles the mirrorgate CLI for Windows, Linux and macOS (no cgo needed).
.EXAMPLE
  .\scripts\build-cli.ps1
  .\scripts\build-cli.ps1 -Targets 'windows/amd64','linux/arm64'
#>
param(
    [string[]]$Targets = @('windows/amd64', 'windows/arm64', 'linux/amd64', 'linux/arm64', 'darwin/amd64', 'darwin/arm64'),
    [string]$OutRoot = (Join-Path (Split-Path -Parent (Split-Path -Parent $MyInvocation.MyCommand.Path)) 'dist'),
    [string]$Go = 'go'
)

$ErrorActionPreference = 'Stop'
$root = Split-Path -Parent (Split-Path -Parent $MyInvocation.MyCommand.Path)
Push-Location $root
try {
    $oldCgo = $env:CGO_ENABLED
    $oldGoos = $env:GOOS
    $oldGoarch = $env:GOARCH
    try {
        $env:CGO_ENABLED = '0'
        foreach ($target in $Targets) {
            $parts = $target.Split('/')
            if ($parts.Count -ne 2) { throw "Target must be os/arch: $target" }
            $os, $arch = $parts[0].ToLower(), $parts[1].ToLower()
            $env:GOOS = $os
            $env:GOARCH = $arch
            $dir = Join-Path $OutRoot "$os-$arch"
            New-Item -ItemType Directory -Force -Path $dir | Out-Null
            $name = if ($os -eq 'windows') { 'mirrorgate.exe' } else { 'mirrorgate' }
            $out = Join-Path $dir $name
            Write-Host "Building $target -> $out"
            & $Go build -trimpath -ldflags '-s -w' -o $out ./cmd/mirrorgate
            if ($LASTEXITCODE -ne 0) { throw "Build failed: $target" }
        }
    } finally {
        $env:CGO_ENABLED = $oldCgo
        $env:GOOS = $oldGoos
        $env:GOARCH = $oldGoarch
    }
    Write-Host 'CLI build finished.'
} finally {
    Pop-Location
}
