[CmdletBinding()]
param(
    [Parameter(Mandatory=$true)][string]$Bundle,
    [switch]$NativeStudio
)
$ErrorActionPreference = 'Stop'
$bundlePath = (Resolve-Path -LiteralPath $Bundle).Path
$root = (Resolve-Path (Join-Path $PSScriptRoot '..')).Path
$dist = Join-Path $root 'dist'
if (-not $bundlePath.StartsWith($dist + '\', [StringComparison]::OrdinalIgnoreCase)) {
    throw 'Smoke test requires a portable bundle under this repository dist directory.'
}
foreach ($file in @('vod-tray.exe','vod-core.exe','vod-studio.exe','web\dist\index.html')) {
    if (-not (Test-Path -LiteralPath (Join-Path $bundlePath $file) -PathType Leaf)) { throw "Missing bundle file: $file" }
}
if (Get-Process vod-tray -ErrorAction SilentlyContinue) { throw 'An existing tray is running; no processes were started.' }
if (Get-NetTCPConnection -LocalPort 18765 -State Listen -ErrorAction SilentlyContinue) { throw 'Port 18765 is occupied; no processes were started.' }
$data = Join-Path $dist ('smoke-' + [Guid]::NewGuid().ToString('N'))
New-Item -ItemType Directory -Path $data | Out-Null
$trayExe = Join-Path $bundlePath 'vod-tray.exe'
$tray = $null
$studio = $null
$health = $null
$corePid = $null
function Read-Health {
    $body = & curl.exe --noproxy '*' --fail --silent --show-error --max-time 2 'http://127.0.0.1:18765/api/v1/health'
    if ($LASTEXITCODE -ne 0) { throw 'Core health request failed.' }
    $body | ConvertFrom-Json
}
function Assert-OwnedCore {
    $listener = @(Get-NetTCPConnection -LocalPort 18765 -State Listen -ErrorAction SilentlyContinue)
    if ($listener.Count -ne 1 -or $listener[0].LocalAddress -ne '127.0.0.1') { throw 'Unexpected Core listener.' }
    $child = Get-CimInstance Win32_Process -Filter ("ProcessId=" + $listener[0].OwningProcess)
    if ($child.ParentProcessId -ne $tray.Id -or $child.ExecutablePath -ne (Join-Path $bundlePath 'vod-core.exe')) {
        throw 'The listener does not belong to this test tray; refusing to send requests.'
    }
    $listener[0].OwningProcess
}
try {
    $tray = Start-Process -FilePath $trayExe -ArgumentList @('--background','--data-dir',('"' + $data + '"')) -PassThru
    $deadline = [DateTime]::UtcNow.AddSeconds(25)
    while ([DateTime]::UtcNow -lt $deadline) {
        $tray.Refresh()
        if ($tray.HasExited) { throw "Tray exited before starting Core: $($tray.ExitCode)" }
        if (Get-NetTCPConnection -LocalPort 18765 -State Listen -ErrorAction SilentlyContinue) {
            $corePid = Assert-OwnedCore
            try { $health = Read-Health } catch { $health = $null }
            if ($health -and $health.status -eq 'ok' -and $health.instance_id -match '^[a-f0-9]{64}$') { break }
        }
        Start-Sleep -Milliseconds 300
    }
    if (-not $health -or $health.status -ne 'ok' -or $health.mode -ne 'pc' -or $health.instance_id -notmatch '^[a-f0-9]{64}$') { throw 'Core readiness failed.' }
    Write-Host "PASS: isolated tray $($tray.Id) owns Core $corePid"
    $duplicate = Start-Process -FilePath $trayExe -ArgumentList '--background' -PassThru
    if (-not $duplicate.WaitForExit(12000) -or $duplicate.ExitCode -ne 0) { throw 'Single-instance launch did not exit successfully.' }
    if ((Assert-OwnedCore) -ne $corePid -or (Read-Health).instance_id -ne $health.instance_id) { throw 'Second tray changed Core identity.' }
    Write-Host 'PASS: single instance, same Core'
    foreach ($action in @('pause','resume')) {
        if ((Assert-OwnedCore) -ne $corePid) { throw 'Core changed before mutation.' }
        & curl.exe --noproxy '*' --fail --silent --show-error --max-time 3 -X POST -H "X-VOD-Instance-ID: $($health.instance_id)" "http://127.0.0.1:18765/api/v1/automation/$action" | Out-Null
        if ($LASTEXITCODE -ne 0) { throw "Failed automation action: $action" }
        if ((Read-Health).paused -ne ($action -eq 'pause')) { throw "Unexpected automation state after $action." }
    }
    & curl.exe --noproxy '*' --fail --silent --show-error --max-time 3 'http://127.0.0.1:18765/api/v1/jobs' | Out-Null
    if ($LASTEXITCODE -ne 0) { throw 'Jobs request failed.' }
    $page = & curl.exe --noproxy '*' --fail --silent --show-error --max-time 3 'http://127.0.0.1:18765/'
    if ($LASTEXITCODE -ne 0 -or ($page -join "`n") -notmatch '<html') { throw 'Studio HTML could not be served.' }
    Write-Host 'PASS: health, pause/resume, jobs and UI HTML'
    if ($NativeStudio) {
        # Explicit opt-in native GUI test. No browser fallback or installation.
        $psi = New-Object System.Diagnostics.ProcessStartInfo
        $psi.FileName = Join-Path $bundlePath 'vod-studio.exe'
        $psi.WorkingDirectory = $bundlePath
        $psi.Arguments = '--instance-id ' + $health.instance_id + ' --shutdown-stdin --data-dir "' + (Join-Path $data 'webview2') + '"'
        $psi.UseShellExecute = $false
        $psi.RedirectStandardInput = $true
        $studio = [Diagnostics.Process]::Start($psi)
        $deadline = [DateTime]::UtcNow.AddSeconds(15)
        do {
            $studio.Refresh()
            if ($studio.HasExited) { throw "Native Studio exited: $($studio.ExitCode)" }
            if ($studio.MainWindowHandle -ne [IntPtr]::Zero) { break }
            Start-Sleep -Milliseconds 300
        } while ([DateTime]::UtcNow -lt $deadline)
        if ($studio.MainWindowHandle -eq [IntPtr]::Zero) { throw 'Native Studio window was not created.' }
        $studio.StandardInput.Close()
        if (-not $studio.WaitForExit(15000) -or $studio.ExitCode -ne 0) { throw 'Native Studio did not exit on its own stdin EOF.' }
        Write-Host 'PASS: native Studio window and graceful EOF shutdown'
    }
} finally {
    if ($studio -and -not $studio.HasExited) {
        try { $studio.StandardInput.Close() } catch { }
        if (-not $studio.WaitForExit(15000)) { Write-Warning "Test Studio PID $($studio.Id) did not exit. No forced termination." }
    }
    if ($tray -and -not $tray.HasExited) {
        $quit = Start-Process -FilePath $trayExe -ArgumentList '--quit' -PassThru
        if (-not $quit.WaitForExit(58000) -or $quit.ExitCode -ne 0 -or -not $tray.WaitForExit(5000)) { throw 'Graceful test tray shutdown failed; no forced termination attempted.' }
        if ($corePid -and (Get-Process -Id $corePid -ErrorAction SilentlyContinue)) { throw 'Owned Core did not exit.' }
        Write-Host 'PASS: owned tray and Core stopped gracefully'
    }
    Write-Host "Test data retained at $data"
}
