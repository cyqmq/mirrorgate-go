#requires -Version 5.1
<#
.SYNOPSIS
  Builds the native C ABI shared library and the CLI for the host platform.
  Requires a C compiler (gcc/clang) in PATH for the c-shared build.
.EXAMPLE
  .\scripts\build-native.ps1
  .\scripts\build-native.ps1 -GccDir 'C:\msys64\ucrt64\bin'
#>
param(
    [string]$Go = 'go',
    [string]$GccDir = '',
    [string]$OutDir = ''
)

$ErrorActionPreference = 'Stop'
$root = Split-Path -Parent (Split-Path -Parent $MyInvocation.MyCommand.Path)
if ($GccDir) { $env:Path = "$GccDir;$env:Path" }
Push-Location $root
try {
    if (-not (Get-Command gcc -ErrorAction SilentlyContinue) -and -not (Get-Command clang -ErrorAction SilentlyContinue)) {
        throw 'gcc/clang not found. Install MinGW-w64 (w64devkit) or pass -GccDir <bin dir>.'
    }
    $goos = (& $Go env GOOS).Trim()
    $goarch = (& $Go env GOARCH).Trim()
    if (-not $OutDir) { $OutDir = Join-Path $root "dist\$goos-$goarch" }
    New-Item -ItemType Directory -Force -Path $OutDir | Out-Null

    $libName = switch ($goos) {
        'windows' { 'mirrorgate.dll' }
        'darwin' { 'libmirrorgate.dylib' }
        default { 'libmirrorgate.so' }
    }
    $cliName = if ($goos -eq 'windows') { 'mirrorgate.exe' } else { 'mirrorgate' }
    $libPath = Join-Path $OutDir $libName
    $cliPath = Join-Path $OutDir $cliName

    $oldCgo = $env:CGO_ENABLED
    try {
        $env:CGO_ENABLED = '1'
        Write-Host "Building native library $libPath"
        & $Go build -trimpath -buildmode=c-shared -o $libPath ./ffi/c
        if ($LASTEXITCODE -ne 0) { throw 'c-shared build failed' }
        # Publish the curated header (the Go-generated one is an implementation detail).
        Copy-Item (Join-Path $root 'ffi\c\mirrorgate.h') (Join-Path $OutDir 'mirrorgate.h') -Force
        # Build the CLI without cgo so it stays self-contained.
        $env:CGO_ENABLED = '0'
        Write-Host "Building CLI $cliPath"
        & $Go build -trimpath -ldflags '-s -w' -o $cliPath ./cmd/mirrorgate
        if ($LASTEXITCODE -ne 0) { throw 'CLI build failed' }
    } finally {
        $env:CGO_ENABLED = $oldCgo
    }
    Write-Host "Done: $libName + $cliName -> $OutDir"
} finally {
    Pop-Location
}
