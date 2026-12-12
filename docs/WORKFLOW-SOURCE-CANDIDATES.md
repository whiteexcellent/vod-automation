# Waiting for an authorized source (V1)

Scope: local working-tree candidate based on develop/v1 `057479eff7e7ea28b4b296a8aaceec6dc5a7a5e5`. A signed Kick livestream end is authenticated lifecycle evidence. It does not establish that a completed VOD exists, is ready, is downloadable, is owned by the operator, or has a particular URL/quality/expiry. The official completed-VOD discovery adapter remains unavailable. No discovery or media request follows a candidate creation.

## Durable identity and state

- `internal/jobs/workflow_candidate.go` stores a strictly bounded versioned record under `settings.workflow_candidate_v1:<id>`. The lowercase 64-hex ID is SHA-256 of a canonical JSON string array: `workflow_candidate_v1`, local `data_id_v1`, immutable registered Kick channel ID, exact signed-64-bit decimal broadcaster ID, UTC RFC3339Nano start and end. No source URL, credentials, account, download or upload job is in the waiting record. The jobs store checks the registered broadcaster; trusted Core must first confirm actual signed lifecycle evidence with `chat.MatchCompletedStream`.
- `waiting_source`, revision 1: no workflow or job has been created. `attached`, revision 2: an exact existing workflow ID is linked in the same SQLite transaction as source/job creation, using compare-and-swap of the canonical record. A previously explicitly authorized signed workflow can be linked as a historical receipt on a later valid signed delivery; no duplicate job is created. The existing legacy explicit source flow remains compatible and links a matching waiting record atomically.
- `needs_review` is a derived read-time display state if the linked workflow, registration or current signed lifecycle is no longer verified. It is never stored as attach authorization. Conflicting signed evidence is retained in the chat database and independently checked before attaching and executing; a stale waiting revision cannot bypass that gate. Attached records preserve their historical association, even when the workflow was canceled. They cannot authorize a replacement workflow.
- Canonical JSON is checked byte-for-byte on read (unknown, duplicate/noncanonical, malformed and oversized records are rejected), with at most 1 KiB per record, 10,000 namespace records globally, and no automatic deletion/eviction. Candidate eligibility uses the existing workflow's supported interval bounds (2000–2100, positive interval no more than seven days, end not more than two minutes in the future when observed). The legacy signed-workflow scan is bounded to 10,000 matching rows and compares exact instants, including offset-formatted times, without rounding nanoseconds. Capacity exhaustion fails closed; existing exact delivery replay still works. These are implementation limits, not provider availability limits or a quota for media.

## Existing routes only

The `GET /api/v1/streams?channel=...` response retains its existing bounded `items` list and all original stream observation fields. A signed row with a real stored candidate may have the additional optional `workflow_candidate` field:

```json
{
  "id": "<64 lowercase hex characters>",
  "revision": 1,
  "state": "waiting_source",
  "channel_id": "<32 lowercase hex characters>",
  "broadcaster_id": "9007199254740993",
  "start": "2026-01-01T12:00:00.000000789Z",
  "end": "2026-01-01T13:00:00.000000789Z"
}
```

`workflow_id` is present only when a historical association was recorded. `revision` is 1 or 2. `vod_status` remains the original observation value, including `unverified`; candidate presence does not change it to available/discovered. GET never creates or repairs a candidate. The existing 200-row maximum stays in force.

The existing `POST /api/v1/workflows` accepts the optional paired `candidate_id` (string) and `candidate_revision` (integer). Partial, null, empty or invalidly typed values are rejected. New attachment requires revision 1, `authorized:true`, exact registered channel/decimal broadcaster/start/end, and the existing explicitly authorized direct/HLS URL or eligible local source, capability, profile revision and verified account/thumbnail checks. Existing signed interval and transfer reservations are enforced inside the same jobs transaction. The response is the ordinary workflow (`201` newly created, `200` exact replay); a different spec/source or stale/missing valid candidate is a conflict. An original revision-1 retry with the identical already-attached spec returns the original workflow even when mutable capability/account checks fail; it does not reauthorize or dispatch work. Revision 2 is an attached receipt, not a new attach token. The legacy workflow request without these two fields continues to require its normal explicit authorization.

## Signed delivery and pause

`WebhookHandler` first verifies the official signed event and pinned registration, then commits the chat lifecycle observation. Only an eligible, conflict-free signed end passes `MatchCompletedStream` and attempts candidate creation. Duplicate signed delivery can retry the idempotent jobs-DB insert if the first chat commit succeeded but the jobs commit did not; the webhook reports storage failure rather than silently claiming a durable candidate. There is no cross-database atomic transaction: if no permitted signed delivery is retried after a crash, historical observations remain visible with no candidate. Polls, inferred ends, chat imports and older/restored archive observations do not automatically backfill candidates. Ambiguous or unsupported intervals retain their observation without claiming an eligible candidate. No scheduling occurs at signed end.

Global and channel pause do not prevent a local signed observation or explicit local attach from being stored; they prevent runnable job claims and downstream advancement. No provider action begins simply because a candidate appears or an attach is repeated. Pause is distinct from tracking disable and cancellation; already-running work is governed by its existing lease/effect fences.

## Late conflicts and privacy

The existing `GuardWorkflowStream` wrapper now binds a current-association callback in the handler context after preflight. It verifies the immutable registered channel and signed interval, retains existing review results, and checks a present candidate's exact attached workflow ID. `CheckWorkflowEffect(ctx)` is the narrow hook for local effect boundaries. `YouTubeManager.beginEffect` calls it before the existing SQLite lease/cancellation gate on every new YouTube media/thumbnail mutation. A conflict recorded after session creation can prevent the next media PUT while retaining the known session for review. `VerifyWorkflowJob(ctx, store, archive, job)` is a read-only hook available to the shared HTTP owner for explicit resume/review paths. The download and other effect owners must separately consume the context hook at their applicable transfer/publication boundaries; this packet does not claim their integration until independently verified.

`YouTubeManager.completeUpload` now calls the channel-bound `SetThumbnailBytesForPrivacy`, normalizing empty privacy to `private`. The final exact video lookup checks owner and requested visibility before the thumbnail mutation; privacy drift is review-only with known video/checkpoint retained. Standalone thumbnail edits keep their existing policy. Neither a separate chat DB read nor a provider ownership/visibility read is a remote atomic compare-and-swap. Effects that were already dispatched cannot be undone by a later conflict. OAuth refresh and provider read-only reconciliation are distinct from the video mutations guarded here.

## Restore and integration scope

The existing portable sanitizer omits the candidate namespace, local data identity, workflow and channel-tracking authority. Restored chat alone cannot create a candidate or a job. A newly accepted signed delivery on a verified registration may create a waiting candidate in the new data identity; it still requires fresh explicit source authorization. The new hash cannot replay an old candidate ID/revision. This is not a deduplication guarantee for historical external effects omitted from a portable backup. Backup code is owned separately; its explicit candidate omission/rejection evidence should be verified by that owner. No schema migration, generic settings-copy rule, new route, job kind, automatic provider discovery, UI ownership or backup code changes were introduced here.

## Validation

Focused candidate tests cover persistence/reopen, strict canonical records, cap/no eviction, legacy interval equivalence, data identity replacement, concurrent Store CAS, paused claims, signed webhook duplicate/invalid deliveries, polling-only observations, malformed and stale attach requests, current signed conflict, late upload chunk denial, and final-read privacy drift. The fixtures use temporary SQLite, in-memory protected storage, local HTTP mocks, synthetic imported bytes and a deterministic probe; they are not decodable video, real source transfer, real account access or production media validation.

After the prime released source writes and separately permitted formatting, pinned Windows `gofmt.exe -w` and `-l` on the eight owned Go files exited 0 (`-l` empty); scoped `git diff --check` exited 0 (ordinary LF/CRLF warnings only). Go compilation and tests have not yet been authorized for this packet. Prime owns the heavy slot, and the later worker-message attempts returned `OWNER_TRANSITION_IN_PROGRESS` during a prime transfer. This is an explicit validation hold, not a passing test result or a read-only filesystem restriction.

Pre-test source SHA-256:

| File | SHA-256 |
| --- | --- |
| `internal/jobs/workflow_candidate.go` | `97cb28626eb46bd4cc800c5f5d32c8fa047207d35ab043d0135f1a03ec03c705` |
| `internal/jobs/workflow_candidate_test.go` | `42b37a3ae5d8c5a74cd86d5c4a9a15954bf3c3f3a44d26f9bd162f785c266839` |
| `internal/jobs/workflow.go` | `657b6e5155fd4602216b024d44a70efb1e4494409c3e2386b1fe02efe113898b` |
| `internal/core/workflow_candidate_test.go` | `0d8d468a72368ab623bb03def580e3b18d7cbc1964d59b99ee726ba2f0961192` |
| `internal/core/workflows.go` | `7275391fa74da94e52e4d796dd38ff7adb4fba8af7ca4d5a9c54b63319b021d9` |
| `internal/core/kickchat.go` | `d40e816ca8bf0c84978667ebd0376279a0254cdf2ae19a75999261463dc54701` |
| `internal/core/youtubejobs.go` | `b2e3de83c885e1f3c0e82ac50eec10e62f4baa06617c8e5d8daa101285352889` |
| `internal/core/youtube_onboarding_test.go` | `8e7200c3c7d9ff2b3d31d14df832853e41cb12bf000e39d85437f6e8c5fa9fc8` |

Prepared focused command, after the prime grants the slot: pinned `.tools/go/bin/go.exe` 1.27.5, `GOPROXY=off GOSUMDB=off CGO_ENABLED=0 GOMAXPROCS=2 GOTOOLCHAIN=local`, `go test -p 1 -count=1 -timeout=75s -json ./internal/jobs ./internal/core -run '^(TestWorkflowCandidate.*|TestWorkflowAtomicRestartAndPrivateOnly|TestWorkflowMissingAssetAndCanceledResume|TestWorkflowQualitySelectionIsDurableAndImmutable|TestCreateWorkflowDuplicatePrecedesMutableCapabilityChecks|TestProviderMockChain.*|TestYouTubeCompletedCheckpointRetriesOnlyThumbnail|TestYouTubeThumbnailRecovery.*|TestYouTubeFreshWaitingSpaceRetryAndGuardedCancellation|TestP0ImportedWorkflow.*|TestWorkflowArchiveSignedAuthorizedSourceAndLocalImport)$'`. No previously recorded native media/browser/scale test should be rerun as part of this packet.
