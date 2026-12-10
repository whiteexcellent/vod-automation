[CmdletBinding()]
param()
$ErrorActionPreference = 'Stop'
$ProgressPreference = 'SilentlyContinue'
$root = (Resolve-Path (Join-Path $PSScriptRoot '..')).Path
$tools = Join-Path $root '.tools'
$zip = Join-Path $tools 'nsis-3.13-verified.zip'
$dir = Join-Path $tools 'nsis-verified'
$compiler = Join-Path $dir 'nsis-3.13\makensis.exe'
$expected = 'ba63dffc4410ee89193e1cb5a41989991bd77c61068da17e3156d136b7b0b3d8'
New-Item -ItemType Directory -Path $tools -Force | Out-Null
if (-not (Test-Path -LiteralPath $zip) -or (Get-FileHash -Algorithm SHA256 -LiteralPath $zip).Hash.ToLowerInvariant() -ne $expected) {
    # SourceForge mirrors sometimes return an HTML download page. Retrieve the
    # same official archive from the portable Chocolatey package; never install
    # the package or execute its scripts. Verify the official archive SHA-256.
    $package = Join-Path $tools 'nsis.portable.3.13.0.zip'
    $temp = Join-Path $tools ('nsis-pkg-' + [Guid]::NewGuid().ToString('N'))
    Invoke-WebRequest -UseBasicParsing -TimeoutSec 60 -Uri 'https://community.chocolatey.org/api/v2/package/nsis.portable/3.13.0' -OutFile $package
    Expand-Archive -LiteralPath $package -DestinationPath $temp
    $source = Join-Path $temp 'tools\nsis-3.13.zip'
    if ((Get-FileHash -Algorithm SHA256 -LiteralPath $source).Hash.ToLowerInvariant() -ne $expected) { throw 'NSIS archive SHA-256 mismatch' }
    Copy-Item -LiteralPath $source -Destination $zip -Force
}
if ((Get-FileHash -Algorithm SHA256 -LiteralPath $zip).Hash.ToLowerInvariant() -ne $expected) { throw 'NSIS archive SHA-256 mismatch' }
if (-not (Test-Path -LiteralPath $compiler -PathType Leaf)) {
    Expand-Archive -LiteralPath $zip -DestinationPath $dir -Force
}
if (-not (Test-Path -LiteralPath $compiler -PathType Leaf)) { throw 'Pinned NSIS compiler not found' }
$version = & $compiler /VERSION
if ($LASTEXITCODE -ne 0 -or $version -ne 'v3.13') { throw 'Pinned NSIS version mismatch' }
$compiler
