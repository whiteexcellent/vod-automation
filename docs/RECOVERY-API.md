# Recovery API (development source contract)

This guide describes the current local implementation and its isolated-test scope.
It does not certify a real Kick/YouTube operation, a remote production deployment,
historical chat completeness, or a release. See [openapi.json](openapi.json) for the
loopback API and [RECOVERY.md](RECOVERY.md) for the operator workflow.

## Local management boundary

The routes below are relative to `http://127.0.0.1:18765/api/v1`.
The Core checks loopback origin, Host, Origin and fetch-site. Supply the current
`X-VOD-Instance-ID` and `X-VOD-Data-ID` from `GET /health` when available to
fence stale requests; neither is an authentication credential. JSON request
bodies use `Content-Type: application/json`; the shared decoder rejects unknown
fields and bodies over 1 MiB. A supplied stale identity returns 409. Do not
assume that an absent capability key is enabled.

| Route | Capability/configuration | Successful result |
| --- | --- | --- |
| `POST /jobs/{id}/resume` | Current job kind available; appropriate manager/validator | 200 Job, usually queued or succeeded |
| `POST /channels/{id}/archive` | `channel_archive` and archive manager | 201 new Job; 200 existing Job |
| `GET /jobs/{id}/render-checkpoint` | Existing `multitrack_full_export` job; no capability flag required to read | 200 stored summary |
| `GET /storage/render-workspaces` | Local library | 200 logical staging budget |
| `GET /storage/proxies` | Local library | 200 advisory inventory; no deletion |
| `POST /proxies/plan` | Configured planner (`proxy_range_plan`) | 200 source-pinned range plan |
| `GET /remote/agent` | Enrolled agent | 200 AgentStatus |
| `GET /remote/agent/recovery` | `remote_agent_recovery_v1`, resumable agent library | 200 local evidence inventory |
| `POST /remote/agent/{id}/recover` | `remote_agent_recovery_v1`, running agent and probe | 202 recovery requested |
| `POST /remote/agent/{id}/resume-transfer` | `remote_agent_resumable`, exact waiting transfer | 202 resume requested |
| `POST /remote/jobs/{id}/publish` | `remote_resumable`, coordinator, receiver, probe and local library | 200 verified Asset |

Local job, channel, project and asset IDs are 32 lowercase hex characters.
Remote job and device IDs are canonical unpadded base64url encodings of 32
bytes (43 characters). They are not interchangeable. A missing conditional
route can return 404; a registered but unavailable or conflicting operation
typically returns 409 (invalid request 400, unavailable planner 422, storage
pressure 507 when mapped from the storage error). Error bodies and HTTP status
are authoritative; do not infer success from a capability or an ACK.

## Same-job resume

Call `POST /jobs/{id}/resume` without a request body. Read the returned Job
and continue to observe that ID. Resume is an explicit operation that may
verify local evidence and requeue, reconcile a completed effect, or return
conflict. It is not a general retry or a promise to run immediately.
The proxy, archive and full-render branches use a request context of up to
30 minutes (other operation-specific limits may be shorter). Cancellation,
stale job snapshots, evidence mismatches and unsupported states are protected.
Existing queue, channel and dependency scheduling still apply.

- **Downloads**: a verified published receipt or already registered exact
  asset can be reconciled; resume of a partial requires verified checkpoint
  evidence. Waiting-space may start fresh only under the verified absence
  and pre-effect rules. Do not create a new transfer for an uncertain effect.
- **YouTube**: exact-channel upload/checkpoint verification and positive
  readback for metadata/playlist reconciliation. No blind duplicate provider
  mutation. A verified completed upload may permit thumbnail-only recovery.
- **Preview proxies** (`media_proxy`): waiting_space or needs_review with an
  exact durable output report and complete audited playback range may reconcile
  without re-encoding. Rehash the source and output, require exact job pin,
  no leftover encoder workspace, and compare-and-swap the inspected job and
  asset evidence in the Store. Without a completed receipt only a provably
  pre-encoder waiting_space can requeue; needs_review with missing proof
  conflicts. No partial or ambiguous proxy is promoted.
- **Channel archive**: needs_review or waiting_space may verify the final
  independent copy and reconcile it, or verify the current pinned source
  and exact retained partial prefix and requeue the same job. A changed,
  malformed or unexpected file conflicts; no automatic retry by new job ID.
- **Whole render**: needs_review, waiting_space or eligible canceled job can
  resume only with the exact saved project revision, source identity, frozen
  chat (if any), profile and durable section/first-encode-intent evidence.
  A final proof may be reconciled only for uncanceled needs_review; the
  stage and final bytes must agree with the durable proof before catalog
  commit. Uncertain staging is retained. A 200 may represent a queued resume,
  not completed rendering.

Other local export kinds (media_export, chat_overlay, composition_export,
multitrack_export, multitrack_preview) use the existing checked waiting-space
requeue. Unknown states fail closed. Do not change project revision, source
identity, or request payload to force recovery.

## Channel archive

`POST /channels/{id}/archive` accepts exactly this input:

```json
{"source_job_id":"<32-hex successful job id>"}
```

The source must be a successful job in the same Kick channel, with ready
dependencies, complete original-video result and matching catalog metadata.
Allowed kinds are `media_download`, `media_hls_download`, and
`media_verify_import`. A proxy, preview, export, reencoded source, missing
asset or another channel is not an admissible source. Core creates a
`channel_archive` job with source dependency, immutable payload
`{channel_id,source_job_id,asset_id,source_sha256,source_bytes,name}` and
idempotency key `channel-archive:v1:<channel_id>:<source_job_id>`. Generic
`POST /jobs` cannot create this job kind or use its reserved key prefix.
Repeated identical requests return the existing Job. The source file is
verified before copying.

On success the Job result has this structure (values abbreviated):

```json
{
  "archive": {
    "version": 1,
    "channel_id": "<channel id>",
    "source_job_id": "<source job id>",
    "asset_id": "<source asset id>",
    "sha256": "<64-hex source digest>",
    "bytes": 123456,
    "name": "original.mp4",
    "path": "channel-archives/<channel id>/<asset id>-<sha256>.mp4",
    "status": "complete",
    "completed_at": "2026-12-10T00:00:00Z"
  }
}
```

The path is relative to the managed media library and derived by Core. It is
not an asset endpoint or arbitrary destination. The archive is an independent
copy, not an overwrite, reencode, or source deletion. Default limits are
256 GiB per channel, 1 TiB aggregate, 8 retained partials per channel, 64
aggregate; the physical free-space reserve and configured media limit also
apply. A retained partial must match the exact source prefix. Unknown or
unsafe entries fail closed. A waiting-space/review result is not a completed
archive.

## Whole render and graphics

Create a whole render using `POST /jobs` with kind
`multitrack_full_export`, available capability, and payload
`{document,name,project_id,project_revision,source_pins,chat?}`. The document
must be the exact saved V3 revision with matching name and normalized chat.
Each source pin is `{asset_id,sha256,bytes}`, sorted by asset_id, with exactly
one pin per distinct referenced asset, including every mapped graphic.
The upper bound is 320 pins (256 timeline layers + 64 graphics mappings).
The server derives an idempotency key from project ID and revision; the
caller cannot create a duplicate whole render by changing its supplied key.
Changing the payload for that revision conflicts.

The section plan uses bounded frame-aligned sections targeted at 60 seconds.
`GET /jobs/{id}/render-checkpoint` returns exactly
`{job_id,state,initialized:false}` before initialization. Once initialized,
it additionally returns `plan_sha256,completed_sections,section_count,
through_ms,duration_ms,staged_bytes,final_proof`. This is a stored receipt
summary, not an integrity scan, current file count, or proof of publication.
`staged_bytes` is the sum of durable section receipt sizes and may remain
nonzero after successful cleanup. No paths, raw lease tokens or full receipts
are exposed by this summary. Non-full-render IDs return 400; absent jobs 404.

`GET /storage/render-workspaces` returns
`{logical_bytes,quota_bytes,available_bytes,free_bytes,reserve_bytes,
scratch_headroom_bytes,read_only,accounting_complete}` when accounting is
complete. The configured staging ceiling is 128 GiB and scratch headroom
64 MiB. This inventory accounts for incomplete and unrecognized files in
canonical workspaces, does not follow symlinks or delete anything, and
reports logical bytes, not guaranteed physical reclamation. A busy library
or incomplete accounting returns 409, library/free-space unavailability 503.
Completion cleanup can be deferred; it does not remove unreceipted evidence.

Graphics are an optional V3 mapped-chat field, not a separate upload or
provider API. Use `multitrack_chat_graphics` alongside the relevant render
capability (and `multitrack_full_chat` for full render). Import authorized
PNG/JPEG files to the local Media Library first. In the saved V3 project and
matching range/full render chat payload, add:

```json
{
  "graphics": {
    "version": 1,
    "mappings": [
      {
        "kind": "emote",
        "metadata_id": "12345",
        "asset_id": "<32-hex asset id>",
        "sha256": "<64-hex asset digest>",
        "width_px": 24,
        "height_px": 24
      }
    ]
  }
}
```

The exact `(kind, metadata_id)` pair must be unique, with kind
`badge` or `emote`; IDs are ASCII letters, digits, underscore or hyphen
(1-64 chars). Maximum 64 mappings, 8-48 px dimensions per mapping, 2 MiB
encoded source, 512 pixels per axis/262144 decoded pixels, 256 KiB normalized
asset. Layout must fit the chat template; limits include 4 badges and 8
emotes per message and 256 placements per render window. Emote metadata
positions `s,e` are zero-based UTF-8 byte offsets, end-exclusive. Invalid,
duplicate, overlapping, ambiguous or unmapped entries keep textual fallback;
hide-badge/emote settings apply. Graphics are composited in the render and
bound to archive/graphics/section fingerprints. The source JSONL is
preserved, no network image fetch occurs, and historical coverage is not
established. V2 and standalone chat_overlay do not accept this graphics
profile.

## Proxy content and recovery evidence

A source-pinned plan from `POST /proxies/plan` has explicit ranges; it does
not imply full-source coverage. `GET /assets/{id}/content` supports native
Range playback. For a proxy-fenced URL supply exactly one each of
`data_id`, `instance_id`, `sha256`, and `bytes` (canonical positive decimal
integer) and no other query parameters. The server checks the current
proxy-role catalog row and the entire identity tuple; mismatch returns 409.
The no-query path is unchanged for ordinary assets. The tuple is a stale
identity fence, not authorization or a replacement for hash verification.

`GET /storage/proxies` is an advisory quota/protected-cleanup inventory.
Do not treat candidate bytes as reclaimable physical disk space or
delete retained work based on an incomplete scan.

## Remote recovery: two distinct operations

On the coordinator, `POST /remote/jobs` accepts
`{scope,kind,key,payload,resumable?}`. Download kinds are explicitly
authorized direct HTTPS or supported finite HLS. The payload contains
`url,name,authorized:true` and optional `bytes_per_second,quality_height`;
direct media quality_height must be zero or omitted. A probe accepts
`{asset_id}` and cannot opt in. Set top-level `resumable:true` only
with `remote_resumable` available. The server chooses the immutable
`resumable_max_bytes` and marks the stored payload; clients cannot choose
these internal fields. Remote ordinary jobs are metadata-only; their output
remains on the agent.

A same-lease transfer interruption can be retried by an explicit
`POST /remote/agent/{id}/resume-transfer` with `{}` only while the exact
job is in `transfer_waiting_resume`. Response
`{"resume_requested":true}` (202) acknowledges a signal, not a transfer
completion. The same manifest, ReaderAt and fence remain in use; up to
two explicit repeats with two-minute waits. A lost lease or process restart
requires the separate recovery operation.

On the agent, the capability `remote_agent_recovery_v1` means the local
resumable agent configuration is enabled. Inspect
`GET /remote/agent/recovery`, returning
`{capability:"remote_agent_recovery_v1",agent:AgentStatus,jobs:[...]}`.
AgentStatus has `device_id,scope,state,progress` and optional
`job_id,last_contact_ms`. Each job summary includes
`job_id,phase,recovery_available,source_verified,spool_verified,
coordinator_proof` and optional `reason`. Invalid unreadable records may
have empty job_id. Phases include downloading, downloaded, transferring,
sealed, finished and needs_review. The local inspection has up to a 30-minute
request context, at most 1024 directory entries and 128 recovery records;
it can hash retained local spool bytes, but skips finished records.
The coordinator_proof flag denotes locally retained proof, not current
coordinator confirmation. A positive recovery_available is advisory; it is
not confirmation of a live lease or permission to repeat a download.

Explicitly call `POST /remote/agent/{id}/recover` with `{}`.
The 202 response is:

```json
{"capability":"remote_agent_recovery_v1","recovery_started":true,"job_id":"<43-character remote job ID>"}
```

The request is accepted only for a running, configured, unpaused,
unrevoked agent without a conflicting active claim or recovery. It schedules
a one-shot attempt, not guaranteed eligibility. The agent verifies the
durable checkpoint and exact published downloader receipt/spool or valid
sealed proof before requesting a new lease; it never fetches the source
again. A lost recovery response is uncertain: do not blindly replay; inspect
the job, wait for the coordinator's lease state, and explicitly re-evaluate.
Revoked, canceled, stale or changed identities cannot grant fresh effects.
Use `GET /remote/agent` and coordinator `GET /remote/jobs` to observe the
result.

The coordinator uses a separate HTTPS listener, with TLS 1.2 or newer and
an explicitly configured private resumable directory
(`-remote-resumable-dir`; agent `-agent-origin`, `-agent-resumable`).
Core's older small-artifact protocol remains unmounted. The resumable
receiver defaults to a 4 GiB per-file and 16 GiB total limit; configured
hard maxima are 32 GiB and 128 GiB respectively, subject to local library
and physical reserve. The resumable data plane supports 1 MiB chunks and
a maximum of 16 reservations.

For enrolled agents only, the restart-recovery transport is
`POST /remote/v1/resumable/recover` **on that TLS listener**, outside the
loopback OpenAPI. Send the device bearer in the Authorization header
and strict application/json with exactly:

```json
{
  "job_id": "<remote job id>",
  "scope": "<scope>",
  "device_id": "<remote device id>",
  "payload_sha256": "<canonical stored payload digest>",
  "sha256": "<complete source digest>",
  "size": 123456,
  "local_source_verified": true
}
```

Successful response 200 is `{lease:{job,fence},artifact}` where artifact
contains `job_id,scope,device_id,size,sha256,received,prefix_proof,sealed`.
The prefix proof is the digest of ordered acknowledged chunk receipts,
not raw prefix SHA-256. A new fence replaces the old fence atomically
after authenticating the same device/scope and checking expired lease,
needs_review with reason lease_expired, no terminal result, no concurrent
lease for the device, exact opt-in payload and byte/digest identity,
reservation and staged chunk proofs. A not-yet-begun transfer can reserve
the complete verified source; a previously begun or sealed transfer must
agree with its durable proofs. The source assertion is not a substitute for
client verification; the supported agent performs that verification first.
A 409 is conflict (including an unexpired lease), 401 unauthorized/revoked,
400 invalid, 503 unavailable or clock rollback. Invalid transport properties
may receive 403, 404, 405, 413 or 415. The handler bounds recovery work to
two minutes and does not retry an uncertain response. Never expose bearer,
fence, spool path, or the agent's raw recovery record in the local UI.

After terminal success and exact sealed artifact evidence, explicitly call
`POST /remote/jobs/{id}/publish` with `{}` on the coordinator loopback
management API. It verifies terminal result, device/scope/file size and
digest, probes media, and idempotently registers the exact local Asset
(200). It does not publish to YouTube or fetch the source again. An
unsealed, canceled, mismatched or unverifiable result is not published.

## Implementation references

- `internal/core/http.go`, `channel_archive_http.go`, `channel_archive.go`,
  `internal/jobs/channel_archive.go`
- `internal/core/proxy_recovery.go`, `proxy_http.go`, `proxy_storage.go`
- `internal/core/fullrender_http.go`, `fullrender_jobs.go`,
  `fullrender_plan.go`, `fullrender_storage.go`, `fullrender_workspace.go`
- `internal/core/chat_layer.go`, `chat_graphics.go`, `chat_graphics_range.go`,
  `multitrackjobs.go`, `internal/chatrender/graphics.go`
- `internal/core/remote.go`, `remote_resumable.go`,
  `remote_agent_recovery.go`, `internal/remote/resumable_http.go`,
  `resumable_recovery.go`, `cmd/vod-core/main.go`

This documentation records a development contract from those files.
Capability-specific local fixture results do not establish live provider
or production acceptance.
