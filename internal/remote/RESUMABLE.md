# Opt-in resumable artifact data plane

The existing 8 MiB artifact protocol and metadata-only default remain
unchanged. V2 is an opt-in file-backed upload receiver and local
publication mechanism integrated into Core. It is disabled by default.

## Application flow

- Configure a dedicated TLS coordinator with an existing, private,
  separate stage directory via `--remote-resumable-dir`, plus explicit
  file and aggregate limits. The agent must independently opt in using
  `--agent-resumable` with its enrolled TLS coordinator.
- A trusted loopback administrator creates the download using
  `POST /api/v1/remote/jobs`, JSON:

  ```json
  {
    "scope": "studio",
    "kind": "media_download",
    "key": "permanent-unique-key",
    "resumable": true,
    "payload": {
      "url": "https://example.com/authorized-video.mp4",
      "name": "authorized-video.mp4",
      "authorized": true
    }
  }
  ```

  The example URL is illustrative. Only explicitly authorized direct
  HTTPS or supported HLS sources may be used. The coordinator inserts
  the permit and job atomically. The agent receives the immutable
  server-selected byte ceiling; metadata-only agents do not claim
  marked jobs. No client-supplied stage path or byte ceiling is accepted.
- The opted-in agent uses the existing restricted downloader into a
  deterministic private spool; it verifies local media and uploads the
  same bytes with the live lease and SHA256. A transient or ambiguous
  transfer failure exposes `transfer_waiting_resume` for at most two
  minutes while heartbeats continue. A trusted local administrator on
  the **agent** may request
  `POST /api/v1/remote/agent/{jobID}/resume-transfer` with JSON `{}`.
  At most two explicit repeats use the original file, manifest and
  fence. Lease loss, shutdown or definitive conflict stops work.
	  Process restart or expired lease is not an automatic resume.
- Successful transfer records the exact sealed receipt in the terminal
  result. It does not add a media catalog row. A trusted loopback
  administrator on the **coordinator** requests
  `POST /api/v1/remote/jobs/{jobID}/publish` with JSON `{}`.
  Core checks the terminal receipt, verifies and copies exact bytes
  without replacement, independently probes the local media, and
  registers a deterministic asset ID. Repeated publication returns
  the same catalog entry only if its current bytes still match.

## Local integration contract

1. Open the existing dedicated coordinator with an explicit download-kind
   allowlist. Create a separate, empty, private storage directory.
2. Call `OpenResumableArtifacts(ctx, coordinator, ResumableArtifactConfig{
   Directory: absoluteDir, MaxFileBytes: fileLimit, MaxTotalBytes: totalLimit})`.
   Persist the same directory/limits across restart. Its random marker is
   paired with the coordinator DB. Close the receiver after stopping handlers.
3. Application code calls `receiver.EnqueueAuthorized(ctx, scope, kind, key,
   payload, maxBytes)` with the immutable v2 marker and byte ceiling;
   this atomically creates the job and permit. Low-level callers may
   still use `receiver.Authorize(ctx, jobID)` while an allowed download
   job is queued. The v1 permit does not authorize v2, and a v2 permit
   does not authorize v1.
4. On a separately configured TLS listener, mount `receiver.Handler()` at
   `ResumableArtifactPrefix` (currently `/remote/v1/resumable/`), alongside
   the coordinator's existing lifecycle handler. Do not expose administrative
   methods. Configure compatible connection/header/deadline limits.
5. The authenticated agent uses its original live lease and immutable
   source, with an independently established exact size and whole-file
   SHA256. Call `client.UploadResumableArtifact(ctx, bearer, manifest, readerAt)`.
   The caller owns lease heartbeat, cancellation and the explicit decision
   to resume. On an ambiguous failure, no automatic retry/new claim occurs;
   call the same method again only with the same manifest and live fence.
6. For explicit post-expiry recovery, the same enrolled device first
   verifies its durable completed source receipt (or exact previously
   sealed proof), including the original job, scope, device, compact JSON
   payload SHA256, size and file SHA256. Call
   `client.RecoverResumableArtifact(ctx, bearer, request)` with those
   exact identities and `LocalSourceVerified: true`. This is an
   authenticated assertion; the receiver cannot independently prove a
   local source path. It must never be used to trigger a fresh download.
   The receiver accepts only an opted-in job in `needs_review` with
   reason `lease_expired`, and returns its new lease/fence and the
   existing verified artifact status. No active lease is replaced.
   Cancellation, revocation, another active job on that device, changed
   identities and all other review reasons prevent recovery. A lost
   recovery acknowledgement requires waiting for the new lease to expire
   before another explicit attempt.
7. A verified seal does not complete the job. Finish the job separately.
   Trusted local code can then call `receiver.Publish(ctx, scope, jobID,
   absolutePrivateDestination)` after successful completion. Inspect the
   media and register it separately; no Core asset record is created here.

V2 routes are POST-only: begin and seal take the original bounded JSON
manifest and lease; append takes an exact-length binary body (up to 1 MiB)
and exactly one each of X-Remote-Job, X-Remote-Fence, X-Remote-Offset and
X-Remote-Chunk-SHA256. Recover takes a bounded JSON object with exactly
`job_id`, `scope`, `device_id`, `payload_sha256`, `sha256`, `size`
and `local_source_verified`; its response is `{"lease":...,"artifact":...}`.
All require verified TLS and the bearer. The server
checks scope, device, download permission, current job state, lease and
fence before every operation, and again at relevant commit boundaries.

## Storage and failure boundaries

- Configured limits: up to 32 GiB/file and 128 GiB reserved total, 16
  durable permits. No automatic reclamation. SQLite stores bounded
  per-chunk metadata; the receiver directory holds a single staged file
  per manifest. Reserve the whole declared size before accepting data.
  The stage filesystem is checked for physical capacity including
  reserved unacknowledged bytes and any configured minimum free space.
- Each exact sequential chunk is hashed, written and synced before its
  offset and digest receipt commit in SQLite. After interruption, at most
  one chunk can remain beyond the acknowledged offset; its existing bytes
  must match an explicit replay. Exact acknowledged duplicates are
  idempotent; gaps, changed bytes or changed manifests are conflicts.
- The receipt chain is SHA256(empty) initially, then SHA256(previous raw
  digest || offset as BE64 || length as BE64 || chunk raw SHA256). A resume
  validates its local prefix against the receiver's acknowledged chain and
  does not transmit acknowledged chunks again. A receiver offset is a
  durable receipt, not proof of present file integrity or completeness.
- Seal verifies contiguous receipts, actual file size, whole-file SHA256,
  and chain with bounded memory. It hashes outside the SQLite writer lock
  and then checks the live lease before recording completion. Repeated seal
  verifies again. The HTTP seal deadline is two minutes; disks too slow for
  a full verification within that deadline fail closed. Large-file limits
  are configured ceilings, not verified throughput or capacity claims.
- Explicit recovery rehashes the actual acknowledged stage prefix outside
  the SQLite writer lock and compares it with the durable receipt chain.
  Complete or sealed files also require the exact whole-file SHA256.
  A second transaction checks the unchanged expired job, ownership,
  receipts and manifest, and atomically updates both fence hashes.
  Unacknowledged tails remain untouched and normal append verifies their
  bytes on replay. A never-begun transfer can reserve a new manifest only
  with an explicit completed-source assertion from the original owner.
  Recovery uses the same two-minute verification deadline as seal. The
  client conservatively rejects responses if the time since the request
  started exceeds the advertised lease duration.
- Publish requires a sealed artifact and the exact successful terminal
  job/owner/fence. It streams into a deterministic private temp, verifies
  actual staged bytes, syncs, rehashes the destination temp, and uses an
  atomic no-overwrite hard link. An existing final file is accepted only
  if its size, full digest and chain match. The caller budgets destination
  space separately; unsupported hard links fail closed. A crash may leave
  a deterministic publication temp requiring explicit local inspection.
- The directory must remain application-owned and unmodified by other
  processes. Missing/truncated/corrupted staged files fail verification.
  Process-restart behavior is covered; power-loss durability depends on
  the filesystem and platform. No provider discovery, installer,
  download sharing, remote readback or automatic retention policy is
  enabled. Both stage and agent spool remain retained for explicit review;
  successful publication may therefore consume additional disk space.

The application flow is tested with local TLS, an intentionally lost
chunk acknowledgement, explicit same-fence resume and byte-exact
registration. Set `VOD_REMOTE_FFMPEG_TEST=1` for the synthetic local
MPEG-TS and actual FFprobe fixture. Provider access, a production TLS
listener, multi-hour throughput and retention/reclamation remain
unverified or unimplemented. The coordinator post-expiry route is also
tested with a reopened SQLite database and receiver, verified prefix
adoption, sealed proof renewal, byte-exact publication, stale fences,
wrong device or source, canceled/revoked jobs and corrupt stage bytes.
