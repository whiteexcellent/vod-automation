# Local synthetic media QA. Uses only the cached Go toolchain and PATH FFmpeg.
# Run from any directory: powershell -NoProfile -File scripts/Media-Quality-Smoke.ps1
[CmdletBinding()]
param()
$ErrorActionPreference = 'Stop'
$repo = (Resolve-Path -LiteralPath (Join-Path $PSScriptRoot '..')).Path
$go = Join-Path $repo '.tools\go\bin\go.exe'
if (-not (Test-Path -LiteralPath $go -PathType Leaf)) {
    throw 'Cached .tools/go/bin/go.exe is required; this smoke never installs or downloads tools.'
}
$ffmpeg = Get-Command ffmpeg.exe -CommandType Application -ErrorAction Stop
$ffprobe = Get-Command ffprobe.exe -CommandType Application -ErrorAction Stop
$envNames = @('VOD_MEDIA_QUALITY_SMOKE', 'GOPROXY', 'GOSUMDB', 'GOTOOLCHAIN', 'GOFLAGS')
$saved = @{}
foreach ($name in $envNames) {
    $saved[$name] = [Environment]::GetEnvironmentVariable($name, 'Process')
}
Push-Location -LiteralPath $repo
try {
    $env:VOD_MEDIA_QUALITY_SMOKE = '1'
    $env:GOPROXY = 'off'
    $env:GOSUMDB = 'off'
    $env:GOTOOLCHAIN = 'local'
    $env:GOFLAGS = '-mod=readonly'
    Write-Host 'Synthetic fixture smoke: 8 MiB per output, 48 MiB sampled total guard; no providers or production queue.'
    & $go version
    if ($LASTEXITCODE -ne 0) { throw "Go version failed: $LASTEXITCODE" }
    $ffmpegVersion = & $ffmpeg.Source -version
    if ($LASTEXITCODE -ne 0) { throw "FFmpeg version failed: $LASTEXITCODE" }
    $ffmpegVersion | Select-Object -First 1
    $ffprobeVersion = & $ffprobe.Source -version
    if ($LASTEXITCODE -ne 0) { throw "FFprobe version failed: $LASTEXITCODE" }
    $ffprobeVersion | Select-Object -First 1
    & $go test ./internal/media -run '^TestMediaQuality(MixedCadence|ResourceSmoke)$' -count=1 -v -timeout 180s
    if ($LASTEXITCODE -ne 0) { throw "Media quality smoke failed: $LASTEXITCODE" }
} finally {
    Pop-Location
    foreach ($name in $envNames) {
        [Environment]::SetEnvironmentVariable($name, $saved[$name], 'Process')
    }
}
