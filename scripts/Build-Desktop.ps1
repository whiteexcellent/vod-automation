$ErrorActionPreference = "Stop"

$Root = Split-Path -Parent $PSScriptRoot
$Manifest = Join-Path $Root "src-tauri\Cargo.toml"
$TargetExe = Join-Path $Root "src-tauri\target\release\vod-automation-studio.exe"
$OutDir = Join-Path $Root "desktop"
$OutExe = Join-Path $OutDir "VOD-Automation-Studio.exe"

cargo build --release --manifest-path $Manifest
if ($LASTEXITCODE -ne 0) {
    throw "cargo build --release failed with exit code $LASTEXITCODE"
}
if (-not (Test-Path -LiteralPath $TargetExe)) {
    throw "Expected release binary not found: $TargetExe"
}

New-Item -ItemType Directory -Path $OutDir -Force | Out-Null
Copy-Item -LiteralPath $TargetExe -Destination $OutExe -Force
Write-Output "Built: $OutExe"
