# Remote transfer reliability audit

Date: 2026-12-11
Scope: V1-16.1 through V1-16.6, with local evidence for A01, A02, A24, A27 and A31.

## Implemented protocol boundaries

The metadata coordinator remains opt-in and does not create a listener or
start a worker. The resumable v2 receiver is enabled only when trusted local
configuration supplies a dedicated stage directory and explicit file and
aggregate limits. The coordinator's ordinary metadata-only mode does not
expose the resumable routes. The application flow currently restricts v2 jobs
to explicitly authorized `media_download` and `media_hls_download` payloads.
The package does not accept remote shell commands or arbitrary process
instructions.

The v2 data plane uses ordered 1 MiB chunks, at most 32 GiB per file, 128 GiB
of reserved bytes in total and 16 durable artifact records. It reserves the
declared size before transfer and checks physical free space and the configured
minimum reserve. Each append verifies the chunk SHA-256, writes and syncs the
bytes, then commits the offset and receipt in SQLite. The receipt chain binds
the previous digest, offset, length and chunk digest. The uploader reads its
existing prefix locally and proves it against the acknowledged chain before
continuing; acknowledged bytes are not retransmitted. Gaps, changed manifests,
changed duplicate bytes and corrupt receipts fail closed.

The coordinator checks the authenticated bearer, job, scope, owner device,
download permit, live lease and fence at each operation and at commit
boundaries. Metadata-only agents cannot claim resumable jobs. The agent's
recovery inventory uses bounded advisory pages (at most 1,024 directory
entries scanned and 128 records returned per page) with a two-minute cursor
expiry. A page does not claim that local media bytes were verified; exact-job
inspection performs that work separately. The coordinator's `ListJobs` and
`ListDevices` remain bounded recent-status views (1–100 rows), not audit
exports.

## Interruption, lease and reconciliation behavior

- A lost begin acknowledgement can be reconciled by repeating the same
  manifest while the original lease remains live.
- A lost append acknowledgement is resolved by beginning again with the same
  manifest and fence. The receiver returns the durable offset; at most one
  unacknowledged chunk tail may exist, and replay must match its exact bytes.
  Concurrent duplicate appends commit one receipt and return the same status.
- A lost seal acknowledgement is resolved by repeating seal. The receiver
  rechecks the contiguous receipt ledger, staged file size and whole-file
  SHA-256 before returning a sealed status.
- A lost finish acknowledgement is resolved by an exact idempotent finish or
  the dedicated finish reconciliation request. Reconciliation binds the
  original payload digest, device, fence fingerprint, terminal result and
  sealed artifact proof.
- An expired lease moves to `needs_review`; it does not requeue the job.
  Recovery is a separate authenticated operation by the same enrolled device
  after that agent has verified its durable local source receipt. The request
  binds job, scope, device, exact payload digest, size and whole-file digest.
  `LocalSourceVerified` is the agent's assertion; the coordinator cannot
  inspect an arbitrary path on the agent. Recovery is refused after
  cancellation, revocation, identity changes, another active job on the
  device, or for any review reason other than `lease_expired`.
- A lost recovery acknowledgement is not retried. The caller waits for the
  newly issued lease to expire before another explicit recovery attempt.
  Neither a process restart nor an ambiguous external effect automatically
  starts a new download or restarts an external process.
- If the agent crashes after writing a complete temporary journal but before
  atomically replacing the committed revision, explicit recovery compares that
  temporary write against the exact next revision, immutable job/device/data
  and source identities, verified downloader receipt, spool SHA-256 and
  receipt-chain proof. A recovered lease successor must contain exactly one
  new generation, a different fence fingerprint and a newer coordinator
  timestamp. The exact temporary file is synced again before promotion under
  the journal lock. A changed, malformed or unrelated file is preserved for
  review and cannot cause a coordinator request. A pending `finished` write
  is not promoted until the authenticated reconciliation confirms the exact
  terminal result under the recorded fence. Neither the temporary journal
  nor its promotion grants a live lease; the coordinator independently checks
  authorization and expiry. Both local inventory paths inspect this boundary
  without promoting or deleting evidence.

Cancellation is latched as `cancel_requested` even when expiry has already
placed an opted-in job in review. Revocation invalidates the bearer and
quarantines its active work. A different device in the same scope, or a device
from another scope, cannot append, recover, reconcile or publish the artifact.

## Sealing and publication

Sealing verifies contiguous receipts, actual file size, the full SHA-256 and
the receipt chain with bounded memory. Hashing runs outside the SQLite writer
lock, followed by a transaction that rechecks the live lease, unchanged
manifest, receipt ledger and the verified stage's file identity, size and
modification time. Verification has a two-minute request deadline; a slow or unavailable
disk fails closed.

Publication requires a sealed artifact and the matching successful terminal
job, owner and fence. Opted-in v2 Finish and publication additionally require
the exact source limit, sealed proof and intact receipt ledger. Finish confirms
the durable transfer metadata; publication and terminal reconciliation rehash
the actual bytes independently. The receiver copies bytes into a private temporary file,
syncs and rehashes that file, then creates the final name with an atomic
no-overwrite hard link. An existing final file is accepted only when its
size, digest and receipt proof match. Unsupported hard links and conflicting
files fail closed. Both v1 `PublishArtifact` and v2 publication now use the
same directory-root identity check: it snapshots an opened directory handle,
checks the path with `Lstat`, opens the operational root, then checks the
opened root and path again. This catches a directory replacement between
validation and use, including a symlink or Windows directory junction.

The stage directory must be dedicated, private and application-owned. The
agent spool and coordinator stage remain available for explicit review;
automatic retention and garbage collection are not implemented. Publication
does not by itself make an asset available to other agents. The Core layer
independently probes and registers the local asset after the verified publish.

## Local verification

All Go commands below used the repository-pinned Go 1.27.5 binary with
`GOPROXY=off`, `GOSUMDB=off`, `CGO_ENABLED=0`, `GOMAXPROCS=2` and
`GOTOOLCHAIN=local` on `windows/amd64`.

Remote package suite — PASS, 25 top-level test functions, 12.408 s, exit 0:

    $env:GOPROXY='off'; $env:GOSUMDB='off'; $env:CGO_ENABLED='0'; $env:GOMAXPROCS='2'; $env:GOTOOLCHAIN='local'
    & '.\.tools\go\bin\go.exe' test -count=1 -p 1 -timeout 180s ./internal/remote

Static analysis — PASS, exit 0:

    & '.\.tools\go\bin\go.exe' vet ./internal/remote

Core remote integration — PASS, 6 selected tests, 53.079 s, exit 0:

    $env:GOPROXY='off'; $env:GOSUMDB='off'; $env:CGO_ENABLED='0'; $env:GOMAXPROCS='2'; $env:GOTOOLCHAIN='local'
    & '.\.tools\go\bin\go.exe' test -count=1 -p 1 -timeout 180s ./internal/core -run 'Test(AgentRecoveryPagedInventoryAndExactDetail|AgentRecoveryReopenedTLS|AgentRecoveryRecordAcceptsOnlyExactSealedProof|RemoteResumableTLSFlow|AgentTransferUncertaintyTLS|RemotePayloadAllowlist)$'

New regression tests — PASS, 2 top-level tests, 0.601 s, exit 0:

    $env:GOPROXY='off'; $env:GOSUMDB='off'; $env:CGO_ENABLED='0'; $env:GOMAXPROCS='2'; $env:GOTOOLCHAIN='local'
    & '.\.tools\go\bin\go.exe' test -count=1 -v -p 1 -timeout 60s ./internal/remote -run 'Test(OpenDirectoryRootRejectsPathReplacement|ResumableConcurrentDuplicateAppendIsIdempotent)$'

The directory replacement test exercises a replacement directory, a replaced
symlink/junction and a static symlink. Windows symbolic-link creation was not
privileged on this host, so the test used the native directory-junction
fallback; all three subtests passed. The concurrency test sent the same
chunk twice concurrently and verified identical acknowledgements and exactly
one durable receipt. A Go race-detector run was not performed because this
offline validation profile keeps `CGO_ENABLED=0`; deterministic concurrent
and path-replacement tests were run instead.

## Remaining acceptance evidence

Local TLS, temporary SQLite, reopened-database recovery, interrupted transfer,
lost acknowledgement, same-device recovery, terminal reconciliation,
integrity and publication are covered by local tests. The following physical
and operational gates remain open and must not be inferred from the local
results:

- Two separate physical hosts, including Windows-to-Windows,
  Windows-to-Linux and Linux-to-Windows routing.
- LAN latency, packet loss, long-running transfer throughput and multi-hour
  disk/lease behavior on real filesystems.
- Native Linux service/runtime behavior and production TLS listener
  configuration.
- Retention, safe cleanup and quota reclamation after operator review.
- Real provider authorization or external upload behavior.

No real second host, provider, external fetch, production upload, install,
service or deployment was used for this audit. The local evidence supports
the protocol and its failure handling; it does not close the physical
two-host acceptance gate.
