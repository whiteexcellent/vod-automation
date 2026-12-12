#requires -Version 7.0
# Local isolated PC-mode smoke. Measures the Core process only.
[CmdletBinding()]
param(
    [Parameter(Mandatory)][string]$Core,
    [ValidateRange(5,3600)][int]$Seconds = 30
)
$ErrorActionPreference = 'Stop'
$root = Split-Path -Parent $PSScriptRoot
$web = Join-Path $root 'web/dist'
if (-not (Test-Path -LiteralPath (Join-Path $web 'index.html') -PathType Leaf)) { throw 'Build web/dist first' }
$nonce = [guid]::NewGuid().ToString()
$scratch = Join-Path $root ".cache/idle-$nonce"
$listener = [Net.Sockets.TcpListener]::new([Net.IPAddress]::Loopback, 0)
try {
    $listener.Start()
    $address = "127.0.0.1:$($listener.LocalEndpoint.Port)"
} finally { $listener.Stop() }
$info = [Diagnostics.ProcessStartInfo]::new((Resolve-Path -LiteralPath $Core).Path)
$info.UseShellExecute = $false
$info.CreateNoWindow = $true
$info.RedirectStandardInput = $true
$info.RedirectStandardOutput = $true
$info.RedirectStandardError = $true
foreach ($arg in @('--listen',$address,'--mode','pc','--web-dir',$web,'--data-dir',$scratch,
    '--instance-id',$nonce,'--shutdown-stdin','--admin-auth-legacy-local','--reserve-mib','0','--max-import-mib','16')) {
    $info.ArgumentList.Add($arg)
}
$null = New-Item -Path $scratch -ItemType Directory
$child = [Diagnostics.Process]::Start($info)
try {
    $child.BeginOutputReadLine()
    $child.BeginErrorReadLine()
    $ready = $false
    $handler = [Net.Http.HttpClientHandler]::new()
    $handler.UseProxy = $false
    $handler.AllowAutoRedirect = $false
    $client = [Net.Http.HttpClient]::new($handler)
    $client.Timeout = [TimeSpan]::FromSeconds(2)
    try {
        for ($i = 0; $i -lt 30 -and -not $child.HasExited; $i++) {
            try {
                $json = $client.GetStringAsync("http://$address/api/v1/health").GetAwaiter().GetResult()
                $health = ConvertFrom-Json -InputObject $json -AsHashtable
                $ready = $health['instance_id'] -ceq $nonce
                break
            } catch { Write-Verbose $_.Exception.Message; Start-Sleep -Milliseconds 250 }
        }
    } finally { $client.Dispose() }
    if (-not $ready) { throw 'Isolated Core identity not confirmed' }
    Start-Sleep -Seconds 3
    $child.Refresh()
    $start = $child.TotalProcessorTime
    $timer = [Diagnostics.Stopwatch]::StartNew()
    $samples = for ($i = 0; $i -lt $Seconds; $i++) {
        Start-Sleep -Seconds 1
        $child.Refresh()
        if ($child.HasExited) { throw 'Core exited during measurement' }
        $child.WorkingSet64
    }
    $cpu = $child.TotalProcessorTime - $start
    $timer.Stop()
    $result = [ordered]@{
        scope = 'empty PC-mode Core only, loopback, no browser or tray'
        binary_sha256 = (Get-FileHash -LiteralPath $info.FileName -Algorithm SHA256).Hash
        samples = $samples.Count
        elapsed_seconds = [math]::Round($timer.Elapsed.TotalSeconds,3)
        peak_sampled_working_set_mib = [math]::Round(($samples | Measure-Object -Maximum).Maximum / 1MB,2)
        mean_working_set_mib = [math]::Round(($samples | Measure-Object -Average).Average / 1MB,2)
        cpu_percent_of_one_logical_processor = [math]::Round(100 * $cpu.TotalSeconds / $timer.Elapsed.TotalSeconds,3)
    }
} finally {
    try {
        if (-not $child.HasExited) {
            $child.StandardInput.Close()
            if (-not $child.WaitForExit(15000)) {
                $child.Kill($true)
                $child.WaitForExit()
                throw 'Core shutdown timed out'
            }
        }
        if ($child.ExitCode -ne 0) { throw 'Core exited with an error' }
    } finally { $child.Dispose() }
    $expected = [IO.Path]::GetFullPath((Join-Path $root ".cache/idle-$nonce"))
    if ((Resolve-Path -LiteralPath $scratch).Path -ceq $expected -and
        -not (Get-Item -LiteralPath $expected).LinkType -and -not (Get-Item -LiteralPath (Split-Path -Parent $expected)).LinkType) {
        Remove-Item -LiteralPath $expected -Recurse -Force
    }
}
$result | ConvertTo-Json
