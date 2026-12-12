# Resource policy integration contract (V1-6.4 / V1-14.3)

This package supplies validated settings and a pure planner. It does not own
SQLite, job leases, network detection, a global bandwidth limiter, subprocess
priority, proxy configuration or scheduling. A successful plan is not evidence
that bytes were transferred or reserved. The existing per-request Reader is
not a shared rate limiter. Keep the current serial runner until concurrency
has its own claim/lease/resource acceptance tests.

## Compatibility and settings

The existing settings row and JSON keys remain valid; zero-value new objects
are omitted. Existing eco/balanced/performance threads remain 1/2/8 (clamped
to available CPUs), with one requested concurrent job. Custom preferences are
saved across preset changes and used only by profile=custom.

- custom.threads: 0 (balanced default) or 1..8, clamped to available CPUs.
- custom.concurrent_jobs: 0 (one) or 1..8. A requested ceiling, not a claim that
  the current runner runs that many jobs.
- custom.process_priority: empty/normal/below_normal/idle. No realtime priority.
- custom.proxy_height: 0 (no override), 360/480/720/1080. Explicit proxy-only
  setting; it must never reduce source quality, frame rate or final export
  resolution.
- transfer.daily_bytes and monthly_bytes: 0 disables that aggregate payload
  limit, otherwise 1..2^50 bytes, both directions combined.
- transfer.time_zone: empty means UTC; otherwise IANA zone name, not Local.
  Embedded Go zone data permits calendar evaluation without Windows tzdata.
- transfer.window_enabled, start_minute, end_minute: local wall-clock minutes
  0..1439; inclusive start, exclusive end; overnight allowed; equal enabled
  endpoints invalid. Repeated DST minutes follow the same local window and
  quota bucket, nonexistent minutes never occur.
- transfer.block_metered: blocks automatic transfers on known metered or
  unknown connections. Explicit manual jobs still obey quotas/windows/rates.
- transfer.live_bytes_per_second: 0 disabled, otherwise 64 KiB/s..1 GiB/s.
  Unknown live state blocks if this setting is enabled.
- Existing global download/upload, optional channel/job and live limits
  compose by the tightest positive value. A zero rate never cancels a
  configured positive limit.

### Settings edits and revision contract (P0)

The persisted resource_profile_v1 object contains only Settings.
DecodeSettings accepts the old profile/rate objects and the complete
Custom/Transfer settings. It requires a valid profile and validates the
complete result. Both codecs are bounded to MaxSettingsJSONBytes (4096)
and reject nulls, duplicates (including escaped aliases), unknown or
case-folded keys, invalid scalar types, invalid UTF-8 and trailing data.

- DecodePatch accepts at least one explicit editable leaf. Legacy requests
  without expected_revision may edit profile, download_bytes_per_second
  and/or upload_bytes_per_second only. Omitted fields, including all
  Custom/Transfer settings, survive. A supplied nested object requires
  expected_revision even when empty.
- Modern patches add an integer expected_revision from 0 through
  MaxRevision (2^53-1). All settings leaves may be supplied; nested objects
  merge their supplied leaves independently. Explicit 0, false and empty
  string reset valid preferences; an empty object does not clear anything.
  A metadata-only or leafless patch is invalid. Patch.Apply validates the
  whole merged Settings, including the window endpoint relationship.
- Store.ResourceSnapshot(ctx) reads Settings, Revision and DataID within one
  SQLite snapshot. Snapshot.Plan() returns the existing requested Plan plus
  revision and data_id. The modern caller sends its exact data identity in
  X-VOD-Data-ID and expected_revision in the body. The HTTP integration must
  enforce the body limit, use DecodePatch and call
  Store.PatchResources(ctx, expectedDataID, patch); pass the supplied header
  even for legacy requests. A modern request without a valid identity is
  invalid; a stale identity or revision returns jobs.ErrConflict, including
  a stale request that would otherwise be a no-op.
- The store acquires the SQLite write fence before reading settings, revision
  and data identity, merges, validates and commits the settings and revision
  together. Each actual change advances the revision by one, including a
  change back to the earlier value or a tray preset change. A fresh no-op
  leaves the revision unchanged. Overflow and corrupt settings/revision
  block edits. Store.SetResourceProfileSnapshot(ctx, expectedDataID, profile)
  provides the profile shortcut's atomic versioned response. The legacy
  SetResourceProfile wrapper delegates to it; trusted internal SetResources
  is a full replacement and must never be used for an untrusted partial PUT.
- The local settings key resource_revision_v1 is a canonical positive
  decimal integer; absence means revision zero (legacy/default state).
  No database schema or user_version change is required. A portable sanitized
  backup preserves canonical full Settings via DecodeSettings, omits both
  resource_revision_v1 and data_id_v1, and generates a new DataID on restore.
  A matching revision alone cannot authorize an edit to a restored database.
  The known-setting inventory must recognize resource_revision_v1 as a
  scalar, not as an asset reference or portable setting. Older executables
  bypass this revision protocol; mixed-version concurrent writers and raw
  same-identity rollback are outside this guarantee.

These APIs save requested preferences only. They do not activate the budget
ledger, start coverage, reset usage, change running jobs, implement process
priority, enable concurrent workers or enforce aggregate transfer quotas.
The inactive ledger's budgetSettings reader still needs to adopt the strict
full decoder before activation (it is a separate integration-owned file).

CompileTransferPolicy creates an immutable snapshot. Period(now) returns
Zone, Day (YYYY-MM-DD), Month (YYYY-MM), based on the configured time zone.
Plan(ctx, TransferRequest) checks current time, policy and supplied evidence.
PlanTransfer(ctx, request) is a convenience one-shot API.
GrantBytes is at most 8 MiB, requested size, and remaining configured limits.
RequestedBytes=0 checks admission without granting any bytes. A denied
decision grants zero bytes. Invalid input or cancellation returns an error
and no usable grant. UsageSnapshot.Known must represent a successfully read
authoritative ledger, with the returned period keys. Missing, stale or
inconsistent usage never grants quota-limited transfers.

## Durable integration (not implemented by this package)

1. Store UTC records and stable installation/channel/job/attempt/operation
   identity, direction, policy generation, lease generation, reservation
   amount, timestamps and actual payload counts. Never persist credentials or
   source URLs in usage events. Use checked integer sums; overflow or failed
   queries block new quota-limited reservations. Keep historical measured
   totals separate from outstanding/uncertain reservations.
2. In one transaction validate the job lease and current settings generation,
   obtain the relevant calendar totals including all outstanding reservations,
   call Plan, and insert an idempotent reservation for the allowed chunk.
   Concurrent schedulers must serialize this operation. A zero-byte admission
   check cannot authorize I/O. The scheduler should leave denied jobs in a
   visible wait state and reevaluate on policy/evidence or calendar changes;
   do not repeatedly claim and fail them. Preserve the existing cancellation,
   lease and checkpoint semantics.
3. Bound actual body I/O to the committed grant before reading/writing network
   payload. Count measured payload bytes even on partial responses, failed
   attempts, redirects with payload, and retries. Count uploaded attempted
   payload rather than assuming a lost response means nothing was sent.
   These are application payload bytes, not measured NIC/TCP/TLS overhead.
   Protocol headers, metadata requests and other traffic remain unmeasured
   unless separately instrumented. Do not claim a carrier billing quota.
4. Commit measured bytes and release only provably unused reservation capacity
   in one fenced, idempotent ledger transaction. A crash or missing accounting
   proof leaves an uncertain reservation charged pessimistically until
   reconciliation; never silently reset it. Do not retry an ambiguous remote
   write merely to resolve accounting. Retain chunk identity through resume.
5. Do not let a chunk straddle an accounting boundary without reconciliation.
   Reevaluate policy before each chunk and enforce a deadline at the next
   window/calendar boundary when possible. If bytes may cross a period or
   policy generation, conservatively hold the full uncertain amount against
   every affected quota period until measured UTC evidence assigns it. Zone
   changes require recomputing history and outstanding reservation coverage
   from UTC records, including previous zone overlap. If this is not
   provable, block new quota reservations. Do not clear usage on setting edits.
6. Use a common cancellation-aware rate limiter across active bodies per
   direction (and per-channel if enabled); per-job caps remain tighter bounds.
   A rate decrease should take effect before the next chunk; cancellation or
   a new blocking policy should stop at a safe resumable boundary without
   invalidating an existing remote operation. Do not promise instantaneous
   throttling for bytes already in flight. Remote agents must share or
   receive fenced reservations from the same authority rather than each
   creating an independent allowance.
7. Obtain metered/live facts from actual capability/provider evidence, including
   freshness; unknown is distinct from false. Expose policy reasons, actual
   measured totals and outstanding uncertain bytes separately in API/UI.
   Never display a zero usage total before ledger readiness.
8. Validate migration, concurrent reservation races, lease loss/crash between
   reservation and I/O and between I/O and commit, duplicate operation IDs,
   disk-full SQLite, retries, quota exhaustion, day/month/DST and zone changes,
   rate decrease, metered/live evidence loss, and resume on synthetic local
   HTTP. No external provider needed. Only then expose policy as enforced.

## Durable SQLite ledger foundation (implemented, not activated)

The separate jobs package now owns `resource_budget_schema.go`,
`resource_budget.go`, `resource_budget_usage.go` and focused tests.
This is a transactional building block only. No runner, transfer handler,
API, UI, provider, or ordinary Store.Open call invokes these methods yet.

### Migration and coverage cutover

- `jobs.MigrateResourceBudgetV1(ctx, tx *sql.Tx) error` creates two STRICT
  normalized tables and two interval indexes in the caller's transaction.
  Repeated calls recognize the complete V1 ledger schema and reject a
  partial or unsupported marker. It neither commits nor changes global
  PRAGMA user_version. No automatic migration is enabled.
- The migration owner must assign the next coordinated global schema
  version (the current Store.Open supports version 5), extend version
  checks and pre-migration backup, invoke the function in the migration
  transaction, then advance user_version there. Coordinate the other
  schema changes rather than independently claiming version 6.
  Include both tables, indexes and the exact coverage marker/row count in
  backup integrity, restore, migration and downgrade tests. Sanitized
  portable restore or a stale backup cannot establish continuous coverage
  for a new installation or missing intervening traffic. Until a durable
  coverage-gap/invalidation policy is integrated, do not activate the
  ledger in such restores or on rollback to uninstrumented handlers.
- `Store.StartResourceBudgetCoverage(ctx) error` is a trusted cutover,
  only after every relevant payload path is instrumented, including
  retries and agents. First activation requires the global queue paused,
  no running jobs, and an empty ledger; other transfer processes must
  also be stopped by the integration owner. The recorded start uses
  SQLite's UTC clock, not a caller-provided date. Repeating it cannot
  reset or backdate coverage. Merely migrating does not start coverage.
- A first partial day/month is not known history. Quota-limited admission
  remains unavailable until the coverage start precedes the entire
  required calendar period. With both quotas explicitly disabled,
  instrumented transfers can be accounted from cutover immediately,
  then limits may be enabled after the relevant full day/month starts.
  If limits are kept enabled, wait until that boundary; never fabricate
  a zero baseline or silently disable the user's quota. No production
  backdating, reset or stale-lease settlement API exists.

### Exact Go API and accounting

- `Store.ReserveResourceBudget(ctx, jobID, leaseToken string, req ResourceBudgetRequest) (ResourceBudgetGrant, error)`.
  Request fields: OperationID (unique lowercase 32-hex random ID,
  persisted before attempting the chunk), Direction, RequestedBytes
  (1..8 MiB), Automatic, MeteredKnown, Metered, LiveKnown, Live,
  ChannelBytesPerSecond and JobBytesPerSecond. The trusted handler,
  not an HTTP client, must derive Automatic from the job provenance,
  channel/job caps from validated persisted policy for the job's
  authoritative ChannelID, metered from actual host connection
  classification, and live state from fresh authoritative channel
  evidence. Unknown or stale evidence must remain unknown. No such
  host/provider detection or per-channel config integration is present.
  The database reads its own clock, settings, and ledger usage under
  the existing lockRunning write fence. Callers cannot supply usage
  totals, timestamps or stale policy settings.
- A fresh committed Allowed grant includes its OperationID, embedded
  resource.TransferDecision, PolicyFingerprint (SHA-256 of canonical
  settings), ReservedAt and NotAfter (UTC). A denied decision has no
  operation ID or granted bytes. Error returns never authorize payload.
  All duplicates return ErrResourceBudgetReplay, even a byte-identical
  request after a lost response. Never start a fresh transfer to resolve
  a lost grant/settlement response. A policy fingerprint describes the
  exact reservation snapshot; it is not a monotonic policy generation.
- NotAfter is the earliest live lease deadline, local day boundary,
  time-zone transition or allowed-window end. The caller must check
  the deadline immediately before I/O, cap the actual body to the
  grant, cancel at NotAfter, observe cancellation and fresh policy/
  connection evidence, and use a shared aggregate rate limiter.
  This API alone cannot enforce any external I/O boundary. It is not
  an alternative to BeginEffect, provider ownership checks, or the
  existing transfer checkpoint rules.
- `Store.SettleResourceBudget(ctx, jobID, leaseToken, operationID string, actualBytes int64) error`
  records the measured application-payload count, at most the grant.
  It requires the original still-live lease and attempt; an exact
  settlement replay is idempotent while that lease remains live.
  A still-live canceled job can settle its already measured facts.
  Zero requires positive proof no payload passed. Conflicting counts,
  stale owners and failed commits leave uncertainty charged. Incomplete
  measurement is not a settlement; leave the whole grant unresolved.
  A later attempt cannot release the old attempt's reservation.
- `Store.GetResourceBudgetChunk(ctx, jobID, operationID string) (ResourceBudgetChunk, error)`
  returns read-only evidence including nil actual bytes for unresolved
  consumption. It is never a replayable grant. Neither status nor
  ledger stores the raw lease token, URL or provider credential.
- `Store.ResourceBudgetUsage(ctx) (ResourceBudgetUsage, error)`
  returns a consistent snapshot using current persisted settings:
  PeriodKeys, CoverageStartedAt, AsOf, Daily and Monthly. Each period
  reports Complete, MeasuredDownloadBytes/MeasuredUploadBytes
  (settled intervals wholly inside it), BoundaryDownloadBytes/
  BoundaryUploadBytes (settled measurement with ambiguous period
  attribution), ReservedDownloadBytes/ReservedUploadBytes (unsettled
  full grants), and ChargeBytes (conservative total). The latter is the
  quota input, not an exact carrier usage statistic. A partial period
  must be shown as incomplete, never as a known zero.
- UTC intervals are reclassified in the current IANA zone, including
  DST gaps/folds and settings changes. A settled interval crossing a
  boundary charges its actual bytes to every overlapping period;
  unresolved reservations charge the full grant against every
  subsequent overlapping period indefinitely. This can overcharge
  ambiguous boundaries, deliberately never undercharge. No automatic
  expiry/release/compaction of unresolved reservations is implemented.
- The ledger belongs to the local Store/database identity. Each row
  records operation, job, authoritative channel, attempt, lease and
  settings fingerprints, direction, request/grant/rate, UTC interval,
  and nullable actual bytes. No foreign-key cascade deletes usage
  history. Its metadata watermark rejects observed backwards clock
  movement. A transactional 1,000,000-row cap fails closed without
  deletion; per-row grants are bounded to 8 MiB and aggregate totals
  checked. Safe retention/compaction, scale measurements and explicit
  review of permanently uncertain consumption remain separate work.

### Remaining enforcement gates

Integrate the coordinated migration, backup/restore coverage protection,
trusted job/network/live evidence and every actual payload path; ensure
coverage is invalidated when any path becomes uninstrumented. Implement
bounded body metering (including partial reads/writes and retries), the
shared limiter, durable checkpoint linkage and scheduler wait states.
Validate synthetic local HTTP, process crashes at I/O boundaries,
disk-full, real cross-period transfer and database scale before claiming
enforcement. No actual network or provider operation was performed by
the ledger tests. A synthetic SQLite write-abort test is not a physical
disk-full test. The current serial runner remains unchanged.

## Ordered next acceptance work

1. GPU: obtain the configured local FFmpeg executable through the existing
   trusted tool discovery path. Capability listing is only candidate
   discovery, not support. Use explicit allowlisted encoder/decode names
   (NVENC/QSV/AMF/VAAPI, platform-specific), bounded subprocess output, short
   context deadline, cancellation and temporary-directory/no-overwrite
   isolation; tiny synthetic 64x64 short sample encode only after approval.
   Require successful output probe, frame count/timing and CPU reference
   quality before marking usable. Record actual device/driver/encoder
   evidence and errors; unavailable or failed remains CPU default. Do not
   claim tested GPU capability from a list or mock. No automatic quality
   downgrade, no tool/driver installation.
2. Whole-process performance: instrument Core, tray, WebView and FFmpeg
   process-tree RSS/private working set, CPU time, I/O and temp disk with
   child PID identity and sample failures; distinguish peak observed sum
   from individual-process peak and record wall time, host, resolution/FPS,
   profile and correctness. Start with bounded local idle/short synthetic
   runs, then controlled 5-minute/1-hour/6-hour and 24/72-hour soak gates.
   Targets are goals until measured. Separate native Windows and Linux.
3. SQLite scale: use isolated temp databases, generated metadata, pinned
   toolchain and bounded disk/time; start 1k/10k jobs and 100k chat, then
   100k jobs, 1M/5M chat, 10k assets, 50 channels and 1k projects subject to
   free disk and coordination. Capture EXPLAIN QUERY PLAN, index coverage,
   p50/p95/p99 bounded page/claim/query latency, memory, WAL size, busy
   contention, integrity/foreign-key checks, migration and cancellation.
   Include write/read concurrency, disk-full/restart/recovery and ledger
   reservation replay; do not treat synthetic metadata scale as long media
   acceptance. No production database or large real media.
