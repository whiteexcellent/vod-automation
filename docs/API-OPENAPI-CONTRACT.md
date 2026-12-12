# Core API and OpenAPI contract

This document records the live Core route and response contracts checked by `web/tests/api-openapi-contract.test.mjs`.

## Route registration audit

The OpenAPI server prefix is `/api/v1`; OpenAPI path keys omit that prefix. The contract test reads literal `http.ServeMux.HandleFunc` registrations from production files under `internal/core` and compares every registered API method/path with every OpenAPI operation. It also expands the finite `videos` / `playlists` route loop in `youtube_library.go`.

The audit includes conditional registrations: YouTube routes exist only when the YouTube manager is configured; chat routes only when Chat is configured; remote coordinator and agent routes only when their corresponding components exist; resumable routes only when their configured receiver/probe dependencies exist. A conditional route is still a registered API contract and remains documented.

The only non-API registrations excluded from the OpenAPI comparison are the `/` static web fallback in `http.go` and `POST /webhooks/kick` in the separately mounted `WebhookHandler`. The webhook listener is not part of the `/api/v1` Core management API. The YouTube accounts collection is actively called by `WorkflowPanel`; its item-list paths are generated from the finite server-side `videos` and `playlists` kinds.

Run the route audit and schema tests from the repository root:

```powershell
.tools\node\node-v24.19.0-win-x64\node.exe --test web/tests/api-openapi-contract.test.mjs
```

## Storage inventory

`GET /api/v1/storage/inventory` returns the bounded, read-only media-root inventory. The scan is limited to direct entries in the app-owned media root and has a 15-second context timeout and a 100,000-entry limit. Sizes are logical metadata; hard links may be counted more than once. The report does not hash file contents, measure physical free space, or inspect other storage roots.

The additive fields are:

- `scope`: `media_root_direct_entries`.
- `accounting`: `logical_metadata_only`.
- `cleanup_authorized`: always `false`.
- `observed_logical` and `observed_by_class`: observed regular-file counts and logical bytes.
- `by_producer_channel`: same-ID producer-job channel groups, capped at 200 channel IDs.
- `unassigned_catalog` and `channel_overflow_catalog`: catalog usage without a producer channel and usage beyond the 200-channel map limit.
- `job_associated_media`: filename candidates associated with a same-ID media-producing job.
- `unknown_entries` and `non_regular_entries`: unknown entries and the non-regular subset.

The legacy catalog, registered-disk, media-type/role, missing, changed, orphan, duplicate and checkpoint fields remain in the schema. The TypeScript `StorageInventory` interface makes every top-level property optional so clients can consume older Core responses that omit additive fields. The `cleanup_authorized` type is the literal `false`, not `boolean`.

Orphan filename matches and job-associated media are candidate classifications. A name or same-ID job association does not prove ownership, integrity, retention status or reclaimable space. Candidate entries cannot be deleted through this report. There is no delete or cleanup operation on this endpoint.

## Same-device recovery inventory and detail

`GET /api/v1/remote/agent/recovery-page?cursor=...` returns an advisory page from the local enrolled Agent. The first request omits `cursor`. A returned cursor is a canonical unpadded base64url token encoding 32 bytes, is single-use, and expires 120 seconds after that page is issued. It is tied to the current Core data ID, agent scope, device ID and the same open recovery-directory identity. Starting a new scan without a cursor closes/replaces any previous scan.

Each request has a 10-second context timeout, scans at most 1,024 directory entries, and returns at most 128 recovery records. The scan is not a consistent snapshot: the directory can change during paging. The response sets `advisory: true`; page rows never claim `recovery_available`, `source_verified` or `spool_verified`. A historical coordinator seal indicator is only the presence of locally stored proof. Inspect one exact job to verify its local evidence.

`complete` is true exactly when `next_cursor` is the empty string. An unknown, expired, replayed or superseded cursor returns 409. Only one `cursor` query parameter is accepted; duplicate cursor values and all other query parameters return 400.

`GET /api/v1/remote/agent/{id}/recovery` inspects one exact canonical remote job ID. It accepts no query string and uses a 30-minute context because it may hash retained local source/spool bytes. The record must match the current same-device agent, scope and Core data directory. It performs no coordinator request, source fetch, resume or evidence mutation.

Both remote GET operations are registered only when the local Agent exists; useful recovery inspection also needs the configured resumable library. Their responses contain the `remote_agent_recovery_v1` capability and current `AgentStatus`. The page response adds `jobs`, `next_cursor`, `complete` and `advisory`; exact detail adds one `job`.

## Core identity headers

The loopback Core middleware accepts optional `X-VOD-Data-ID` and `X-VOD-Instance-ID` headers. If supplied, the data ID must match the current Store data directory and the instance ID must match the current Core instance; a stale value returns 409. The RemotePanel client sends both headers on its remote-agent requests. These headers are stale-context fences, not authentication credentials. Host/origin/loopback checks remain separate.

The OpenAPI parameters for the two new GET operations therefore mark both headers optional, accurately reflecting the handler middleware. No security scheme or authentication requirement is inferred from them.
