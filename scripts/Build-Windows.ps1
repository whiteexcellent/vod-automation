[CmdletBinding()]
param(
    [string]$GoExe = 'go.exe',
    [string]$NodeDir = '',
    [string]$NsisExe = '',
    [ValidatePattern('^\d+\.\d+\.\d+$')][string]$Version = '0.3.2',
    [string]$OutputDirectory = '',
    [switch]$SkipWebBuild,
    [switch]$SkipInstaller
)
$ErrorActionPreference = 'Stop'
$root = (Resolve-Path (Join-Path $PSScriptRoot '..')).Path
$go = (Get-Command $GoExe -ErrorAction Stop).Source
$oldPath = $env:PATH
$oldCgo = $env:CGO_ENABLED
$oldOS = $env:GOOS
$oldArch = $env:GOARCH
$oldToolchain = $env:GOTOOLCHAIN
$oldWork = $env:GOWORK
$oldFlags = $env:GOFLAGS
$oldAMD64 = $env:GOAMD64
$oldGoEnv = $env:GOENV
function Invoke-Checked([string]$Tool, [string[]]$Arguments) {
    $command = Get-Command $Tool -CommandType Application -ErrorAction Stop
    # Windows PowerShell 5.1 treats redirected native stderr as a nonterminating
    # PowerShell error even when the executable succeeds (e.g. license notice).
    # Preserve the diagnostic, but use the actual native exit code as the gate.
    $ErrorActionPreference = 'Continue'
    $PSNativeCommandUseErrorActionPreference = $false
    & $command.Source @Arguments 2>&1 | ForEach-Object { $_.ToString() }
    if ($LASTEXITCODE -ne 0) { throw "Build command failed: $Tool ($LASTEXITCODE)" }
}
function Write-PortableZip([string]$Directory, [string]$Destination) {
    Add-Type -AssemblyName System.IO.Compression
    Add-Type -AssemblyName System.IO.Compression.FileSystem
    $stream = [IO.File]::Open($Destination,[IO.FileMode]::CreateNew)
    try {
        $archive = [IO.Compression.ZipArchive]::new($stream,[IO.Compression.ZipArchiveMode]::Create,$false)
        try {
            [string[]]$paths = @(Get-ChildItem -LiteralPath $Directory -File -Recurse | ForEach-Object {
                $_.FullName.Substring($Directory.Length + 1).Replace('\','/')
            })
            [Array]::Sort($paths, [StringComparer]::Ordinal)
            foreach ($relative in $paths) {
                $entry = $archive.CreateEntry($relative,[IO.Compression.CompressionLevel]::Optimal)
                $entry.LastWriteTime = [DateTimeOffset]::new(1980,1,1,0,0,0,[TimeSpan]::Zero)
                $inputStream = [IO.File]::OpenRead((Join-Path $Directory $relative))
                try {
                    $out = $entry.Open()
                    try { $inputStream.CopyTo($out) } finally { $out.Dispose() }
                } finally { $inputStream.Dispose() }
            }
        } finally { $archive.Dispose() }
    } finally { $stream.Dispose() }
}
Push-Location $root
try {
    $env:GOTOOLCHAIN = 'local'
    $env:GOWORK = 'off'
    $env:CGO_ENABLED = '0'
    $env:GOOS = 'windows'
    $env:GOARCH = 'amd64'
    $env:GOAMD64 = 'v1'
    $env:GOFLAGS = ''
    $env:GOENV = 'off'
    $goVersion = & $go version
    if ($LASTEXITCODE -ne 0 -or $goVersion -notmatch '^go version go1\.27\.5 windows/amd64$') {
        throw "Expected pinned Go 1.27.5 Windows amd64; got: $goVersion"
    }
    if ($NodeDir) {
        $nodePath = (Resolve-Path -LiteralPath $NodeDir).Path
        $env:PATH = "$nodePath;$env:PATH"
    }
    $node = (Get-Command node.exe -ErrorAction Stop).Source
    $npm = (Get-Command npm.cmd -ErrorAction Stop).Source
    $nodeVersion = & $node --version
    if ($LASTEXITCODE -ne 0 -or $nodeVersion -ne 'v24.19.0') { throw "Expected Node 24.19.0; got $nodeVersion" }
    $npmVersion = & $npm --version
    if ($LASTEXITCODE -ne 0 -or $npmVersion -ne '11.17.0') { throw "Expected npm 11.17.0; got $npmVersion" }
    $helper = Join-Path $root 'packaging\bundle.mjs'
    Invoke-Checked $node @($helper,'check-web-env')
    if (-not $SkipWebBuild) {
        Push-Location (Join-Path $root 'web')
        try {
            Invoke-Checked $npm @('ci','--no-audit','--no-fund')
            Invoke-Checked $npm @('run','check')
            Invoke-Checked $npm @('test')
            Invoke-Checked $npm @('run','build','--','--emptyOutDir')
        } finally { Pop-Location }
    } else {
        Write-Warning 'Using existing web/dist: this invocation does not independently rebuild the web UI.'
    }
    $webDist = Join-Path $root 'web\dist'
    if (-not (Test-Path -LiteralPath (Join-Path $webDist 'index.html') -PathType Leaf)) { throw 'web/dist/index.html missing' }
    # Use a separate directory for local candidates, preserving any released
    # or prior validation artifacts. Existing outputs are still never replaced.
    $dist = if ($OutputDirectory) { [IO.Path]::GetFullPath($OutputDirectory) } else { Join-Path $root 'dist' }
    New-Item -ItemType Directory -Path $dist -Force | Out-Null
    $label = "vod-automation-studio-$Version-windows-amd64"
    $bundle = Join-Path $dist $label
    $zip = Join-Path $dist "$label.zip"
    $installer = Join-Path $dist "$label-setup.exe"
    $hashFile = Join-Path $dist "$label-SHA256SUMS.txt"
    foreach ($path in @($bundle,$zip,$installer,$hashFile)) {
        if (Test-Path -LiteralPath $path) { throw "Output already exists; move it aside before a new build: $path" }
    }
    # Separate staging folder; the published output exists only after each
    # required executable and static file have been built successfully.
    $buildDir = Join-Path $dist ('.stage-' + [Guid]::NewGuid().ToString('N'))
    $stage = Join-Path $buildDir $label
    New-Item -ItemType Directory -Path $buildDir | Out-Null
    New-Item -ItemType Directory -Path $stage | Out-Null
    $stagedZip = Join-Path $buildDir "$label.zip"
    $stagedInstaller = Join-Path $buildDir "$label-setup.exe"
    $stagedHashes = Join-Path $buildDir "$label-SHA256SUMS.txt"
    Invoke-Checked $go @('build','-mod=readonly','-trimpath','-buildvcs=false','-ldflags','-s -w','-o',(Join-Path $stage 'vod-core.exe'),'./cmd/vod-core')
    Invoke-Checked $go @('build','-mod=readonly','-trimpath','-buildvcs=false','-ldflags','-s -w','-o',(Join-Path $stage 'vod-maintenance.exe'),'./cmd/vod-maintenance')
    Invoke-Checked $go @('build','-mod=readonly','-trimpath','-buildvcs=false','-ldflags','-s -w -H=windowsgui','-o',(Join-Path $stage 'vod-tray.exe'),'./cmd/vod-tray')
    Push-Location (Join-Path $root 'desktop')
    try {
        Invoke-Checked $go @('build','-mod=readonly','-trimpath','-buildvcs=false','-tags','production','-ldflags','-s -w -H=windowsgui','-o',(Join-Path $stage 'vod-studio.exe'),'.')
    } finally { Pop-Location }
    Invoke-Checked $node @($helper,'stage-web',$webDist,$stage)
    Copy-Item -LiteralPath (Join-Path $root 'packaging\windows\README.txt') -Destination (Join-Path $stage 'README.txt')
    $webBuild = if ($SkipWebBuild) { 'prebuilt' } else { 'fresh' }
    $finalizeArgs = @($helper,'finalize',$stage,'windows-amd64',$Version,$webBuild,$go)
    if (-not $SkipInstaller) {
        if (-not $NsisExe) { $NsisExe = & (Join-Path $PSScriptRoot 'Get-NSIS.ps1') }
        $nsis = (Get-Command $NsisExe -ErrorAction Stop).Source
        $nsisVersion = & $nsis /VERSION
        if ($LASTEXITCODE -ne 0 -or $nsisVersion -ne 'v3.13') { throw "Expected NSIS 3.13; got $nsisVersion" }
        $finalizeArgs += $nsis
    }
    Invoke-Checked $node $finalizeArgs
    if (-not $SkipInstaller) {
        Invoke-Checked $nsis @('/V2',"/DBUNDLE=$stage","/DOUTPUT=$stagedInstaller","/DAPP_VERSION=$Version",(Join-Path $root 'packaging\windows\installer.nsi'))
        if (!(Test-Path -LiteralPath $stagedInstaller -PathType Leaf)) { throw 'NSIS did not create the installer' }
    }
    Write-PortableZip $stage $stagedZip
    $stagedOutputs = @($stagedZip)
    if (-not $SkipInstaller) { $stagedOutputs += $stagedInstaller }
    $sums = @(foreach($path in $stagedOutputs) { '{0}  {1}' -f (Get-FileHash -Algorithm SHA256 -LiteralPath $path).Hash.ToLowerInvariant(), (Split-Path -Leaf $path) })
    [IO.File]::WriteAllText($stagedHashes,($sums -join [char]10) + [char]10,[Text.UTF8Encoding]::new($false))
    Invoke-Checked $node @($helper,'verify',$stage,'windows-amd64',$Version)
    # Nothing is moved to its final release name before the complete bundle,
    # installer (if selected) and archives are generated and verified.
    foreach ($path in @($bundle,$zip,$installer,$hashFile)) {
        if (Test-Path -LiteralPath $path) { throw "Output appeared during build: $path" }
    }
    [IO.Directory]::Move($stage,$bundle)
    [IO.File]::Move($stagedZip,$zip)
    $outputs = @($zip)
    if (-not $SkipInstaller) { [IO.File]::Move($stagedInstaller,$installer); $outputs += $installer }
    [IO.File]::Move($stagedHashes,$hashFile)
    [IO.Directory]::Delete($buildDir)
    Get-Item -LiteralPath ($outputs + $hashFile) | Select-Object FullName,Length
} finally {
    Pop-Location
    $env:PATH = $oldPath
    $env:CGO_ENABLED = $oldCgo
    $env:GOOS = $oldOS
    $env:GOARCH = $oldArch
    $env:GOTOOLCHAIN = $oldToolchain
    $env:GOWORK = $oldWork
    $env:GOFLAGS = $oldFlags
    $env:GOAMD64 = $oldAMD64
    $env:GOENV = $oldGoEnv
}
