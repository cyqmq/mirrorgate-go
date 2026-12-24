#requires -Version 5.1
<#
.SYNOPSIS
  Builds the Android AAR (and iOS XCFramework on macOS with -Ios) using gomobile.
.EXAMPLE
  .\scripts\build-mobile.ps1
  .\scripts\build-mobile.ps1 -AndroidSdk 'C:\Android\sdk' -AndroidApi 24
#>
param(
    [string]$AndroidSdk = $env:ANDROID_HOME,
    [string]$AndroidNdk = $env:ANDROID_NDK_HOME,
    [int]$AndroidApi = 24,
    # gomobile prefixes the Go package name ("mirrorgate"), so "com" produces
    # the Java package com.mirrorgate with classes Mirrorgate and Session.
    [string]$JavaPkg = 'com',
    [switch]$Ios,
    [string]$OutDir = ''
)

$ErrorActionPreference = 'Stop'
$root = Split-Path -Parent (Split-Path -Parent $MyInvocation.MyCommand.Path)
Push-Location $root
try {
    if (-not (Get-Command gomobile -ErrorAction SilentlyContinue)) {
        throw 'gomobile not found. Run: go install golang.org/x/mobile/cmd/gomobile@latest'
    }
    if (-not $AndroidSdk) {
        $AndroidSdk = 'C:\Android\sdk'
    }
    if (Test-Path $AndroidSdk) { $env:ANDROID_HOME = $AndroidSdk }
    if (-not $AndroidNdk -and $env:ANDROID_HOME -and (Test-Path (Join-Path $env:ANDROID_HOME 'ndk'))) {
        $candidate = Get-ChildItem (Join-Path $env:ANDROID_HOME 'ndk') -Directory | Sort-Object Name -Descending | Select-Object -First 1
        if ($candidate) { $AndroidNdk = $candidate.FullName }
    }
    if ($AndroidNdk) {
        if (-not (Test-Path $AndroidNdk)) { throw "NDK directory does not exist: $AndroidNdk" }
        $env:ANDROID_NDK_HOME = $AndroidNdk
    }
    if (-not $OutDir) { $OutDir = Join-Path $root 'dist' }
    $androidOut = Join-Path $OutDir 'android'
    New-Item -ItemType Directory -Force -Path $androidOut | Out-Null

    $aar = Join-Path $androidOut 'mirrorgate.aar'
    # ffi/mobile is its own Go module so the root module stays dependency-free.
    Push-Location (Join-Path $root 'ffi\mobile')
    try {
        Write-Host "gomobile bind (android, api $AndroidApi) -> $aar"
        & gomobile bind -target=android "-androidapi=$AndroidApi" "-javapkg=$JavaPkg" '-ldflags=-s -w' -o $aar .
        if ($LASTEXITCODE -ne 0) { throw 'Android AAR build failed' }

        if ($Ios) {
            if (-not (Get-Command xcodebuild -ErrorAction SilentlyContinue)) {
                Write-Warning 'Xcode not detected; skipping iOS binding.'
            } else {
                $iosOut = Join-Path $OutDir 'ios'
                New-Item -ItemType Directory -Force -Path $iosOut | Out-Null
                $xc = Join-Path $iosOut 'Mirrorgate.xcframework'
                Write-Host "gomobile bind (ios) -> $xc"
                & gomobile bind -target=ios '-ldflags=-s -w' -o $xc .
                if ($LASTEXITCODE -ne 0) { throw 'iOS XCFramework build failed' }
            }
        }
    } finally {
        Pop-Location
    }
    Write-Host 'Mobile bindings build finished.'
} finally {
    Pop-Location
}
