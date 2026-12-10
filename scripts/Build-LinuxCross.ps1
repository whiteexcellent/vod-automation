[CmdletBinding()]
param(
    [string]$GoExe = 'go.exe',
    [ValidatePattern('^\d+\.\d+\.\d+$')][string]$Version = '0.3.2',
    [string]$NodeDir = ''
)
$ErrorActionPreference = 'Stop'
$root = (Resolve-Path (Join-Path $PSScriptRoot '..')).Path
$go = (Get-Command $GoExe -ErrorAction Stop).Source
$envNames = @('PATH','GOOS','GOARCH','CGO_ENABLED','GOTOOLCHAIN','GOWORK','GOFLAGS','GOAMD64','GOENV')
$oldEnv = @{}
foreach ($key in $envNames) { $oldEnv[$key] = [Environment]::GetEnvironmentVariable($key,'Process') }
function Invoke-Checked([string]$Tool, [string[]]$Arguments) {
    & $Tool @Arguments
    if ($LASTEXITCODE -ne 0) { throw "Build command failed: $Tool ($LASTEXITCODE)" }
}
Push-Location $root
try {
    $env:GOOS = 'linux'
    $env:GOARCH = 'amd64'
    $env:GOAMD64 = 'v1'
    $env:CGO_ENABLED = '0'
    $env:GOTOOLCHAIN = 'local'
    $env:GOWORK = 'off'
    $env:GOFLAGS = ''
    $env:GOENV = 'off'
    $goVersion = & $go version
    if ($LASTEXITCODE -ne 0 -or $goVersion -ne 'go version go1.27.5 windows/amd64') {
        throw "Expected Go 1.27.5 Windows amd64; got $goVersion"
    }
    if ($NodeDir) { $env:PATH = (Resolve-Path -LiteralPath $NodeDir).Path + ';' + $env:PATH }
    $node = (Get-Command node.exe -ErrorAction Stop).Source
    $nodeVersion = & $node --version
    if ($LASTEXITCODE -ne 0 -or $nodeVersion -ne 'v24.19.0') { throw "Expected Node 24.19.0; got $nodeVersion" }
    $name = "vod-automation-studio-$Version-linux-amd64"
    $dist = Join-Path $root 'dist'
    New-Item -ItemType Directory -Path $dist -Force | Out-Null
    $bundle = Join-Path $dist $name
    $archive = "$bundle.tar.gz"
    $hashFile = "$bundle-SHA256SUMS.txt"
    foreach ($path in @($bundle,$archive,$hashFile)) {
        if (Test-Path -LiteralPath $path) { throw "Refusing to overwrite existing output: $path" }
    }
    $helper = Join-Path $root 'packaging\bundle.mjs'
    Invoke-Checked $node @($helper,'check-web-env')
    $webDist = Join-Path $root 'web\dist'
    if (!(Test-Path -LiteralPath (Join-Path $webDist 'index.html') -PathType Leaf)) { throw 'Build and test web/dist first' }
    Write-Warning 'Cross build uses existing web/dist and installed locked dependencies; webBuild is prebuilt.'
    $buildDir = Join-Path $dist ('.stage-linux-' + [Guid]::NewGuid().ToString('N'))
    $stage = Join-Path $buildDir $name
    New-Item -ItemType Directory -Path $buildDir | Out-Null
    New-Item -ItemType Directory -Path $stage | Out-Null
    $stagedArchive = "$stage.tar.gz"
    $stagedHashes = "$stage-SHA256SUMS.txt"
    Invoke-Checked $go @('build','-mod=readonly','-trimpath','-buildvcs=false','-ldflags','-s -w','-o',(Join-Path $stage 'vod-core'),'./cmd/vod-core')
    Invoke-Checked $go @('build','-mod=readonly','-trimpath','-buildvcs=false','-ldflags','-s -w','-o',(Join-Path $stage 'vod-maintenance'),'./cmd/vod-maintenance')
    Invoke-Checked $node @($helper,'stage-web',$webDist,$stage)
    Copy-Item -LiteralPath 'deploy/vod-automation.service','deploy/README.md' -Destination $stage
    Invoke-Checked $node @($helper,'finalize',$stage,'linux-amd64',$Version,'prebuilt',$go)
    Invoke-Checked $node @((Join-Path $root 'scripts\pack-linux.mjs'),$stage,$stagedArchive)
    Invoke-Checked $node @($helper,'verify',$stage,'linux-amd64',$Version)
    $expected = (Get-FileHash -Algorithm SHA256 -LiteralPath $stagedArchive).Hash.ToLowerInvariant() + '  ' + (Split-Path -Leaf $stagedArchive)
    if ((Get-Content -LiteralPath $stagedHashes -Raw).TrimEnd() -ne $expected) { throw 'Archive checksum mismatch' }
    foreach ($path in @($bundle,$archive,$hashFile)) {
        if (Test-Path -LiteralPath $path) { throw "Output appeared during build: $path" }
    }
    [IO.Directory]::Move($stage,$bundle)
    [IO.File]::Move($stagedArchive,$archive)
    [IO.File]::Move($stagedHashes,$hashFile)
    [IO.Directory]::Delete($buildDir)
    Get-Item -LiteralPath $archive,$hashFile | Select-Object FullName,Length
} finally {
    Pop-Location
    foreach ($key in $envNames) { [Environment]::SetEnvironmentVariable($key,$oldEnv[$key],'Process') }
}
