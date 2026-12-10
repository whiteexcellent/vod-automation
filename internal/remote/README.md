# Remote coordinator foundation (V1 protocol)

This package is independent of Studio/Core, the existing job database and any
provider account. It creates no listener, process, scheduler, tunnel or generic
administrative proxy. In addition to metadata-only job coordination, it now
contains an optional bounded small-artifact transfer protocol. That protocol
is a foundation only: it is not wired into the Core agent dispatcher, the
application's main configuration, the local media library or Studio UI. It is
not an end-to-end remote media-transfer feature.

## Integration contract

- Open a dedicated local SQLite file with `remote.Open(ctx, path, Config)`.
  `Config.LeaseTTL` defaults to 45 seconds (5 seconds–5 minutes).
  `AllowedKinds` defaults to media_probe, media_export and chat_overlay;
  trusted local configuration can specify up to 32 explicit kinds. The
  integrator must validate kind-specific payloads and results separately.
  The directory and its SQLite sidecars must be private, writable only by
  the app owner. Do not place it on a shared filesystem, restore an old
  live snapshot or point it at another app database.
- Local management only: IssueEnrollment(ctx, scope, ttl), Revoke(ctx,
  deviceID), Enqueue(ctx, scope, kind, key, payload), Get(ctx, jobID),
  ListDevices(ctx, scope, limit), ListJobs(ctx, scope, limit), Sweep(ctx),
  Close(). Lists are newest-first and bounded (1–100), empty scope means all;
  they are a recent-status view, not a full audit export.
- IssueEnrollment returns a random 256-bit single-use code with an
  explicit scope and 1s–15min expiry. Share only through a trusted private
  channel. The device exchanges it once for an independent 256-bit bearer,
  with the role "agent" and scope assigned by the coordinator. The code,
  bearer and lease fence are stored only as SHA-256 digests on the
  coordinator. No credential recovery endpoint exists. The bearer must be
  stored securely by the actual agent; avoid logging request bodies,
  authorization headers, code, bearer or fence. If enrollment's response
  is lost, revoke the unknown device via local management and issue a new
  code; do not assume an unused code can be reused.
- Mount `coordinator.Handler()` on a dedicated authenticated transport
  listener with real TLS 1.2+ (prefer TLS 1.3). The package never binds a
  socket. With `Config.Artifacts == nil`, only POST /remote/v1/enroll, /claim,
  /heartbeat and /finish are accepted. The four artifact routes described
  below are additional routes only when the optional config is enabled.
  TLS termination outside this handler is deliberately not
  trusted (X-Forwarded-Proto is not authentication). No CORS, cookies,
  credential query strings, directory serving, arbitrary API forwarding or
  local admin HTTP routes are present. The hosting server must configure
  ReadHeaderTimeout, IdleTimeout, MaxHeaderBytes and connection limits;
  the handler limits concurrent requests to 32 and applies body/read/
  write limits. Do not mount it on an unreviewed public listener.
- Agent outbound client: NewClient(origin, roots), where origin is a
  complete HTTPS origin (no credentials, path other than /, query or
  fragment). A nil roots pool uses system trust; custom roots are cloned.
  TLS hostname/certificate verification is always on, no proxy, redirects,
  compression or insecure override. No provider URLs are followed.
  Client.Enroll(ctx, EnrollmentRequest{Code,Label}); Claim(ctx,bearer,
  ClaimRequest{AttemptID}); Heartbeat(ctx,bearer,HeartbeatRequest{JobID,Fence});
  Finish(ctx,bearer,FinishRequest{JobID,Fence,State,Result}).
  Call CloseIdleConnections when no longer needed. A claim returns
  (*Lease,nil) or (nil,nil) when no work; any error is not a lease.
  NewAttemptID generates a random 256-bit ID. Each claim attempt is
  durably consumed, including empty or busy claims. Repeating it conflicts
  and never returns a second execution grant.
- Optional artifact protocol (foundation; currently test-only opt-in):
  `Config.Artifacts == nil` preserves the metadata-only protocol, does not
  create artifact tables and exposes no artifact routes. A trusted integrator
  may supply an `ArtifactConfig` to initialize the optional tables and
  enable `POST /remote/v1/artifact/begin`, `append`, `seal` and `read`.
  `AuthorizeArtifact` is a local trusted-coordinator call for a queued
  `media_download` or `media_hls_download` job; there is no wire endpoint
  through which an agent can grant itself transfer permission. Each operation
  requires the authenticated bearer plus the exact job ID, scope, owner device,
  live lease and fence. Begin reserves the declared logical size, append
  accepts ordered 48 KiB chunks (exact replay of an already accepted chunk is
  idempotent), and seal checks contiguous offsets, exact size and SHA-256.
  The uploader may read back sealed chunks only while it still owns the same
  active lease; another device in the same scope cannot fetch them.
- Hard limits are **8 MiB per artifact** and **32 MiB total reserved logical
  bytes** (at most 64 artifact records), with a 48 KiB chunk size. The total
  counts declared/reserved payload bytes, not SQLite/WAL/index/filesystem
  overhead. Reservations for abandoned transfers persist; no automatic
  cleanup or retry/requeue policy is provided. This is not a VOD data plane.
- `PublishArtifact` is a local coordinator helper, not an agent download
  workflow. It only publishes a sealed artifact whose matching job has
  finished successfully with the same owner/fence. It writes a generated
  job-derived filename into an explicitly selected existing directory,
  refuses overwrite, stages privately and rehashes the file. The caller must
  still inspect the media and register it in the desired local asset library.
  It does not mutate the Core job, import into Studio, share with other agents
  or establish end-to-end ownership/recovery.

## Durable ownership and failure policy

Only the authenticated device scope is used to select jobs. Each claim
atomically records the owner, independent fence digest and lease expiry.
Only one active lease per device and one owner per job are permitted.
All state changes take a SQLite write lock before reading the server clock;
heartbeat and finish require the same authenticated device, scope, job ID
and fence, and a live lease. Revoking a device invalidates its bearer and
quarantines its active job. LastSeenMS records the last authenticated
request, not proof of continuous connectivity.

The coordinator sweeps on open and on relevant operations; the integrator
must also call Sweep periodically when idle (e.g. every leaseTTL/3).
A lease that expires is durably needs_review. A detected wall-clock
rollback quarantines active leases and consumes unused enrollment codes,
and returns ErrClock until the clock catches up. Neither expiry, revocation,
nor restart requeues ambiguous work. There is no automatic retry or
review-to-queue transition. The permanent scope/idempotency key prevents
recreating that same operation through Enqueue; equivalent JSON is compared
by compact bytes, not by semantic key sorting. Different bytes or kind
under that key conflict.

An agent must capture monotonic time just before Claim/Heartbeat and
use `requestStarted.Add(job.LeaseDuration())` as a conservative local
deadline (allow a safety margin). Check the expected owner/scope, renew
well before expiry and stop/cancel execution if the heartbeat fails,
the fence is rejected, or the deadline is reached. Never begin a second
execution from an ambiguous response, restart or stale lease. A lost claim
response consumes that attempt; the coordinator quarantines the job at
expiry. A lost finish response may be retried only with the exact same
job/fence/state/result; an identical committed finish is returned without
changing state. Unknown external effects require explicit operator review.
Fencing protects coordinator state, not external services: a disconnected,
buggy or compromised agent can still perform side effects. An actual
dispatcher must independently implement cancellation and external-effect
reconciliation/idempotency before enabling those job kinds.

## Bounds and limitations

Wire requests and responses are bounded at 128 KiB, JSON objects at
32 KiB per job payload/result and nesting depth 32. Duplicate object keys,
unknown request fields, trailing data, invalid UTF-8, and unsupported
content types are rejected. Only structured JSON metadata is transported in
ordinary job payloads/results; do not embed credentials, absolute local paths,
raw media, signed URLs or unrestricted command text in those fields. The Core
agent currently sends metadata-only results and leaves downloaded media on
the agent. The main application calls `remote.Open` with
`Config.Artifacts == nil`; Health reports
`remote_artifact_transfer.available=false`. There is no CLI switch, Studio
action, local management route, agent dispatcher call, automatic
authorization/publication, media-library registration or cross-system queue
integration for artifact transfer. The isolated protocol tests opt in by
passing `ArtifactConfig` directly to `remote.Open`; this is not a supported
runtime feature. The actual end-to-end transfer workflow, per-kind
artifact/result policy and production recovery/cleanup remain future
integration work. No claim of exactly-once external effects.
The coordinator is single-file/local SQLite; no HA, multi-host shared DB,
or migration from older snapshots. Durable attempts, jobs, devices and
idempotency keys are retained, so management must budget storage and poll
at a modest cadence; no automatic pruning that could revive old requests.
Enrollment code issuance and authenticated device access are trusted
administrative actions; public rate limiting/abuse monitoring is not
implemented. Tests use only temporary SQLite and local httptest TLS.
