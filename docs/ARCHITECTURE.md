# Architecture and V1 acceptance gates

Development source, 0.3.1-dev. See [capability matrix](CAPABILITIES.md)
and [TR/EN setup](SETUP.md). Earlier validation records apply only to
their own snapshots. Live provider operations, automatic VOD discovery,
production service deployment and public distribution remain HOLD.

## Structure

- cmd/vod-core: Go HTTP/SSE host, lifecycle, capability discovery.
- internal/jobs: transactional SQLite queue, idempotency, leases, optimistic project revisions and metadata.
- internal/assets: bounded IO, confined local library, free-space checks and atomic publication; SHA-256 for imported/generated files.
- internal/download: bounded authorized HTTPS download with pinned public DNS/address validation, no cookies or protected provider pages.
- internal/media: local FFmpeg/FFprobe adapter, one process at a time, software encoder with bounded threads, stream-copy and re-encode reports. No in-process video decode or mandatory GPU.
- internal/kick and internal/chat: official channel polling, signed webhook verification and deduplicated SQLite chat archive, UTC pagination and JSONL.
- internal/chatrender: bounded ASS generation, static safe filter, one full video; no complete-chat claim. libass can load the generated subtitle file into memory.
- internal/oauth and internal/youtube: browser OAuth PKCE, exact channel validation, protected credentials/checkpoints, resumable YouTube upload and owned metadata/thumbnail/playlist operations. External effects with uncertain outcomes require review.
- web: Svelte/TypeScript UI served by Core, no Node runtime in normal use.
- cmd/vod-tray, desktop: lightweight native Win32 controller, separate Wails/WebView2 window.
- packaging and scripts: portable/NSIS Windows packages, Linux service and build, GitHub CI.

- internal/composition: bounded sequential multi-clip FFmpeg composition engine, timed text/image layers across the timeline, audio mixing, opening/closing fades and quality report. Legacy single-clip input remains valid.
- internal/resource: persisted per-job encoder thread and transfer-rate settings.
- internal/remote: separate SQLite coordinator, scoped one-use enrollment, hashed bearer and fencing token, lease heartbeat, completion and revocation over TLS.
- internal/securestore: explicit Linux key file, authenticated encryption, path and permissions checks.
- internal/backup and internal/update: stopped-Core backup/verify/restore and offline signed update verification.

SQLite stays local to each instance. The optional remote listener is separate
from loopback management. Agent claims are fenced, expired/uncertain outcomes
require review, and allowed work is limited to probe/authorized direct or HLS
download. The `internal/remote` package now contains an optional small-artifact
protocol foundation: 48 KiB chunks, 8 MiB per artifact and 32 MiB total
reserved logical bytes. It binds each operation to the authenticated device,
scope, job, active lease and fence, and verifies size/SHA-256 before sealing.
However, `cmd/vod-core` opens the coordinator with `Config.Artifacts == nil`;
Health reports `remote_artifact_transfer.available=false`. No application
agent, CLI, UI/admin authorization path, or Core asset-library registration
uses it. The isolated tests opt in directly at the package API. Treat this as
a protocol foundation, not end-to-end transfer: current agent media remains
local. Unified asset ownership, large VOD transfer, remote render/upload and
authenticated multi-user management remain release gates.

## Failure semantics

The queue states are queued, running, succeeded, failed, canceled, waiting_space and needs_review. A crashed or expired running job is not blindly replayed. A fenced lease protects state transitions, while a local exclusive lock guards shared files. Job idempotency keys are unique; different payloads under one key conflict. Completed media registration requires verification, and uncertain outputs are retained.

The current Core integration adds a narrow local download reconciliation path:
resume of a needs_review direct/HLS download checks its job-derived final
file, SHA-256/size and FFprobe metadata without another provider request.
A direct orphan can be registered after verification; HLS requires the
existing verified asset record. Missing or unverifiable output and canceled
workflows remain blocked.

YouTube recovery requires a protected valid checkpoint for an ambiguous
upload. A waiting_space retry without a checkpoint is permitted only when
durable provenance establishes that the upload stopped before its first
provider write. Cancellation cannot erase possible prior remote effects or
turn a confirmed upload into permission for another upload. Transport-level
mutation fencing, checkpoint persistence and the new verify/delete account
routes are under final integration validation; this is not a new test result.

Pause stops future claims and automatic upload-child creation; active tasks are separately canceled. Before probe/export/overlay, local source SHA-256 is rechecked (once per distinct source per export). SSE is a notification stream, and consumers re-fetch authoritative state. Disk checks/FFmpeg output ceilings are guards, not OS-level storage quotas. FFprobe is structural/metadata validation, not a full decode of every packet.

## V1.0 release gates

| Work | Status |
| --- | --- |
| Local queue, imports, composition, chat and cover | Source features; current-candidate regression required |
| Direct/HLS download and explicit completed-source chain | Conditional on authorized input and runtime capability; real fetch and upload HOLD |
| Official Kick polling and signed webhook ingress | Conditional, real provider and relay validation HOLD |
| Automatic completed VOD discovery and historical chat | Unsupported; HOLD |
| Google OAuth, upload, metadata and playlist operations | Conditional; account lifecycle and recovery integration pending; live effects HOLD |
| Scoped remote probe/download | Conditional metadata-only execution; prior same-host fixture evidence only; multi-host rollout HOLD |
| Small remote artifact protocol | Implemented as isolated opt-in package foundation only; 8 MiB/file, 32 MiB total logical reservation; main disables it and Health reports false; no agent/Core library wiring; not end-to-end transfer |
| Windows package/tray and Linux Core | Source/build support; fresh package, installed lifecycle and Linux native/service acceptance pending |
| Offline maintenance and update verification | Source features; current regression pending; automatic update activation and rollback unsupported |
| Public release | HOLD; root licensing decision, missing dependency notices, signing, final candidate validation and explicit authorization required |

FFmpeg remains the default renderer: it already supports streaming remux,
precise trim, bounded overlay graphs and audio mixing without a browser
runtime. HyperFrames and Remotion remain optional evaluation candidates for
animation-heavy compositions. Their runtime/dependency and licensing
requirements would need separate review and measured comparisons before
bundling; no performance or compatibility superiority is claimed here.

No real provider operation, automatic public publish, or credential migration is part of this baseline.
