# Remote coordinator/agent local E2E

This opt-in test exercises the coordinator and an agent in separate OS
processes on one machine. The Go test process owns the coordinator, SQLite
database, TLS listener and stage directory. Child copies of the same test
binary act as the agent and persist their local credentials, lease and
manifest between process runs. The listener binds only to a loopback address
and uses an ephemeral self-signed TLS certificate that is trusted only by
the test agent. No external host, provider, download URL, proxy or upload
service is contacted.

## Run gate and bounds

Run this test exactly once after the separate browser/Core test workload has
stopped and its scratch files and servers have been cleaned:

```powershell
$env:GOPROXY='off'
$env:GOSUMDB='off'
$env:CGO_ENABLED='0'
$env:GOMAXPROCS='2'
$env:GOTOOLCHAIN='local'
$env:VOD_REMOTE_LOCAL_E2E='1'
& '.\.tools\go\bin\go.exe' test -count=1 -p 1 -timeout 90s ./internal/remote -run '^TestRemoteLocalE2ECoordinatorAgent$'
$result = $LASTEXITCODE
Remove-Item Env:VOD_REMOTE_LOCAL_E2E -ErrorAction SilentlyContinue
if ($result -ne 0) { exit $result }
```

The test has an 80-second context deadline. Each child process has a 20 to 25
second deadline. The source fixture is about 2 MiB, the configured file and
aggregate reservation ceilings are 8 MiB, and the complete temporary tree is
checked against a 32 MiB cap. All database, stage, source, agent-state,
certificate and publication files are created under one temporary directory.

The E2E is opt-in so a later ordinary `go test ./internal/remote` does not
repeat the local listener and child-process workload. The helper test is a
no-op unless it is launched by the parent with its private child-process
environment.

## Fault sequence and assertions

1. The first agent process enrolls over TLS, claims one authorized resumable
   job, persists its attempt ID, device credentials, job, fence and manifest,
   and uploads three ordered chunks.
2. A deterministic coordinator middleware executes and commits the final
   append, then hijacks and closes the TLS connection before the final ACK
   reaches the agent. The agent process exits with the expected fault code.
   The coordinator's durable offset and receipt ledger must already include
   the final chunk, while the agent's last acknowledged status remains one
   chunk behind.
3. The test explicitly replays the exact final chunk and requires the same
   status and prefix proof. A second enrolled device in the same scope and a
   device in another scope are denied. The denied requests must not change
   the receipt.
4. A fresh agent process reads the saved state and resumes the same job with
   the same device, claim attempt and fence. It must not enroll or claim again,
   and it must not retransmit acknowledged chunks. It seals and finishes the
   job. The test checks the durable owner/fence, exact file bytes and SHA-256,
   idempotent publication, no-overwrite behavior, and rejection of a symlink
   or Windows directory junction as a publication root.
5. A separate agent process starts a second job and waits after its first
   durable chunk. The coordinator cancels the job. The still-running agent
   must be unable to append, finish or use expired-lease recovery; the job
   remains `needs_review` with `cancel_requested`.
6. A third agent process claims a third job, commits its first chunk and exits
   abnormally. The test closes and reopens the coordinator and receiver over
   the same SQLite database and stage directory, advances the deterministic
   coordinator clock past the saved lease, and confirms `lease_expired` review.
   A new agent process explicitly recovers the exact same job and device. The
   new fence must differ, the acknowledged prefix must not be retransmitted,
   and no new enrollment or claim may occur. It finishes and publishes the
   exact original bytes.

The child exit codes 74 (lost final ACK) and 73 (agent loss after a durable
chunk) are deliberate fault injections. They are expected by the parent test.
The client methods are invoked once per explicit phase; no automatic retry or
new claim is introduced by the harness.

## Acceptance boundary

This provides deterministic two-process local evidence for TLS transport,
durable chunk receipts, a lost final acknowledgement, same-job restart,
duplicate append idempotency, device/scope authorization, cancellation,
agent loss, explicit lease recovery, sealed SHA-256 publication, no-overwrite
and symlink/junction rejection. It is still a single-host test. It does not
close the physical Windows-to-Windows, Windows-to-Linux or Linux-to-Windows
two-host acceptance gate, and it does not measure real LAN latency, packet
loss, throughput, long-running disk behavior or production TLS deployment.

## Execution record

Compile-only preparation completed with pinned Go 1.27.5, `GOPROXY=off`,
`GOSUMDB=off`, `CGO_ENABLED=0`, `GOMAXPROCS=2` and `GOTOOLCHAIN=local`:

```powershell
& '.\.tools\go\bin\go.exe' test -c -p 1 -o (Join-Path $env:TEMP 'vod-remote-local-e2e-worker16.test.exe') ./internal/remote
```

PASS, exit 0. The generated test binary was removed immediately; no test,
listener, agent process or network workload was started by this compile-only
check.

Worker10 had exited before the E2E run. Its status report recorded Core and
Chrome exit 0, its browser harness partial failure, zero owned processes and
the browser profile removed. The local listener/process test was then run
exactly once.

Opt-in two-process E2E — PASS, one selected top-level test, 1.452 s, exit 0:

```powershell
$env:GOPROXY='off'; $env:GOSUMDB='off'; $env:CGO_ENABLED='0'; $env:GOMAXPROCS='2'; $env:GOTOOLCHAIN='local'; $env:VOD_REMOTE_LOCAL_E2E='1'
& '.\.tools\go\bin\go.exe' test -count=1 -p 1 -timeout 90s ./internal/remote -run '^TestRemoteLocalE2ECoordinatorAgent$'
```

The environment gate was removed after the invocation. The subsequent full
remote package suite was run once with the gate unset — PASS, package time
10.395 s, exit 0:

```powershell
$env:GOPROXY='off'; $env:GOSUMDB='off'; $env:CGO_ENABLED='0'; $env:GOMAXPROCS='2'; $env:GOTOOLCHAIN='local'
& '.\.tools\go\bin\go.exe' test -count=1 -p 1 -timeout 180s ./internal/remote
```

There are 27 top-level test functions in the package. The full run executes
the 26 ordinary functions successfully and skips the opt-in E2E entry point,
which was already executed separately above. The helper entry point is a
no-op in the parent process.

Static analysis — PASS, exit 0:

```powershell
& '.\.tools\go\bin\go.exe' vet ./internal/remote
```

The test's 80-second deadline and 32 MiB temporary-tree assertion passed.
Both agent crash exit codes were observed as expected, and all child
processes exited. The compile-only binary and test temporary directory were
removed; no local E2E agent process remains.
