# Offline update engine (V1-21 foundation)

This package implements a strictly local, explicitly reviewed **staging transaction** for one signed release candidate. It is not an installed application updater. No release discovery, network download, extraction, execution, installer invocation, active binary replacement, data migration, or native application rollback is implemented here.

The existing `update.Verify` API remains available. Both it and the new engine use the same exact-byte Ed25519 manifest verification and bounded SHA-256 package verification. The installed version and the trusted raw public-key file must come from trusted caller configuration; this package does not establish a trust root or discover the installed version. Test signatures use synthetic ephemeral keys only.

## API contract

All functions are in `internal/update`. Calls accept a non-nil context and return errors on cancellation. The caller owns the deadline, workspace selection, installed-version identity and any future integration approval.

| Function | Effect |
| --- | --- |
| `PlanOffline(ctx, OfflineInput) (Plan, error)` | Read-only full verification of the local signed candidate. No destination is created. |
| `StageOffline(ctx, OfflineInput, expected Plan, stagingRoot string) (Transaction, error)` | Reverify the exact reviewed plan and source before any workspace write; create and verify one isolated staged copy. |
| `InspectOffline(ctx, stagingRoot string, expected Plan, trustedKeyFile string) (Transaction, error)` | Read existing evidence and reverify the signed bytes. Does not create, promote, execute or remove anything. |
| `RecoverOffline(ctx, stagingRoot string, expected Plan, trustedKeyFile string) (Transaction, error)` | Explicitly complete only a missing stage checkpoint for an exact complete verified copy. Does not recopy or resume partial package bytes. |
| `RollbackOffline(ctx, stagingRoot string, expected Plan, trustedKeyFile string) (Transaction, error)` | Explicitly record abandonment of a verified staged candidate, or complete an existing exact rollback intent. Does not restore an installed binary or delete evidence. |

`OfflineInput` contains `ManifestFile`, `SignatureFile`, `TrustedKeyFile`, `PackageFile`, and `CurrentVersion`. Supply absolute canonical local file paths and the exact trusted installed semantic version (three numeric components). The actual runtime platform must be Windows or Linux on amd64; no caller-supplied platform override exists for the new engine.

`Plan` fields: `schema` (1), `id` (64 lowercase hex), `current_version`, `manifest` (existing Manifest), `manifest_sha256`, and `signer_sha256`. The ID is derived from the schema, installed version, canonical manifest content and trusted public-key digest. The exact signed manifest byte digest is additionally bound to the reviewed Plan and every checkpoint. A reformatted signed manifest for the same candidate cannot bypass workspace replay fencing. Retain the reviewed Plan outside the staging workspace; workspace metadata is not an authority. Never accept an arbitrary replacement trust key or installed-version assertion from the candidate.

`Transaction` contains `plan`, `state`, `recoverable`, optional `reason`, and `activation_evidence_present`. The returned status describes staged evidence, not permission to install. In particular, a staged result is not proof of an extracted, activated, running, or health-checked release. The last field reports the presence of an activation journal directory during a valid staging inspection, not the validity of its contents or its outcome. Inspect that journal separately with the exact externally reviewed activation plan.

## Explicit maintenance CLI (offline only)

These commands are source-level wiring for the local engine. There is no native installed updater or automatic activation. Use the existing `verify-update` command for the legacy read-only verification (its output is the decoded verified manifest, not a byte-exact copy of the signed input, and its version comparison uses the compiled `0.3.2`, not a discovered installed version). The newer commands require the exact independently established installed version for planning and staging.

The operator supplies an already signed candidate, the separately trusted raw public key, the installed version, and a private local workspace. The signer must be established independently of the candidate. Do not use a key, version assertion, or plan furnished by the candidate itself as a trust decision. Do not run commands against the live installation or application data directory.

The following are command templates, not release instructions. Substitute independently verified absolute paths and actual reviewed values; no hypothetical signature or placeholder hash can pass. On Windows invoke `vod-maintenance.exe` instead of `vod-maintenance`.

```text
vod-maintenance plan-update --manifest MANIFEST --signature SIGNATURE --public-key TRUSTED_KEY --package PACKAGE --current-version INSTALLED_VERSION
```

`plan-update` verifies the complete signed package and writes exactly one compact JSON Plan followed by LF to stdout, without creating a staging directory or writing candidate bytes. Retain the exact output in a **new** private file outside the staging root. Use a byte-preserving redirect with exclusive/no-clobber creation; do not add a UTF-8 BOM, reformat JSON, or convert line endings. Windows PowerShell 5.1 redirection defaults to UTF-16 and must not be used for this plan. A shell with UTF-8 output or an explicitly encoded UTF-8/no-BOM write of the single returned line plus LF is required. Check the command exit status before retaining output.

Independently review the exact plan, signer digest, signed manifest digest, package identity and installed version. Retain its exact SHA-256 (64 lowercase hexadecimal characters, including the final LF in the input bytes) and `id` in separate trusted operator records. A freshly calculated digest from a substituted plan at stage time is not independent review. The CLI accepts only the complete canonical compact JSON representation with exactly one final LF, at most 16 KiB, from an absolute local regular single-link file. Duplicate, unknown, differently cased, missing and ambiguous fields, trailing values, invalid IDs, and mismatched exact-byte pins are rejected. This strict format is distinct from the signed manifest format and internal journal records.

Pre-create an empty private directory named exactly `update-staging` on a dedicated local volume with the required free space. Keep every candidate input, trusted public-key file and reviewed plan outside this workspace. Retain the plan-to-workspace mapping independently; never use a fresh workspace to evade replay or a failed review.

```text
vod-maintenance inspect-update --expected-plan REVIEWED_PLAN --plan-sha256 REVIEWED_SHA256 --staging-root UPDATE_STAGING --public-key TRUSTED_KEY
vod-maintenance stage-update --manifest MANIFEST --signature SIGNATURE --public-key TRUSTED_KEY --package PACKAGE --current-version INSTALLED_VERSION --expected-plan REVIEWED_PLAN --plan-sha256 REVIEWED_SHA256 --staging-root UPDATE_STAGING --confirm-stage stage:PLAN_ID
vod-maintenance inspect-update --expected-plan REVIEWED_PLAN --plan-sha256 REVIEWED_SHA256 --staging-root UPDATE_STAGING --public-key TRUSTED_KEY
```

`stage-update` requires the exact confirmation `stage:` followed by the reviewed plan ID and the same installed version as the plan. It reloads the pinned plan and re-verifies the signed candidate before creating any workspace entry. It copies opaque signed bytes into a single isolated transaction, never extracts or executes them. There is no generic `--confirm`, automatic retry, implicit version or trust-key discovery. A rejected precondition does not authorize creating a different workspace. The existing workspace lock and replay/space/identity checks apply.

`inspect-update` takes no source package argument and does not create or repair any transaction. It can acquire the existing cooperative lock. It returns a JSON transaction snapshot; `absent`, `staged`, and the historical `rolled_back` tombstone are distinguishable. `needs_review` and `rollback_pending` return a nonzero exit status even when useful evidence is present. Always check both the exit status and the state; a JSON report is not authorization. Preserve interrupted evidence and do not recopy, remove or rewrite records. The field `activation_evidence_present` means the stage has an activation directory, whose validity and current health have not been established by this command.

### Explicit staging receipt recovery and abandonment

Use these commands only with the same independently reviewed plan, trusted key and existing dedicated workspace. They are staging journal operations, not an installed application update or rollback.

```text
vod-maintenance recover-update-stage --expected-plan REVIEWED_PLAN --plan-sha256 REVIEWED_SHA256 --staging-root UPDATE_STAGING --public-key TRUSTED_KEY --confirm-recover recover:PLAN_ID
vod-maintenance abandon-update-stage --expected-plan REVIEWED_PLAN --plan-sha256 REVIEWED_SHA256 --staging-root UPDATE_STAGING --public-key TRUSTED_KEY --confirm-abandon abandon:PLAN_ID
```

`recover-update-stage` completes only a missing staging receipt for a complete, independently reverified signed copy. It does not need the original source package, resume a partial copy, rewrite corrupt evidence or cross a rollback intent. An already verified stage without activation evidence is an idempotent success. If activation evidence exists, recovery requires separate review.

`abandon-update-stage` records an explicit permanent staging tombstone, or completes an already recorded exact rollback intent. It preserves the staged package and all evidence, refuses activation evidence and cannot make the same workspace eligible for another staging operation. Its successful historical state is `rolled_back`; this means the staged candidate was abandoned, not that installed binaries or user data were restored.

Both commands use the exact plan-specific confirmation shown above, reject absent or ambiguous evidence, and require nonzero exit status to be treated as failure even if JSON is printed. When a transaction snapshot is available the JSON additionally includes `scope: "staging_only"`, `installed_state_verified: false` and `installed_changes_performed: false`. Success requires the expected state (`staged` for recovery, `rolled_back` for abandonment) without activation evidence. No command extracts, installs, downloads, starts, stops or rolls back a live installation.

If a checkpoint write is interrupted, inspect the same workspace again before making an explicit decision; never remove a journal file, select a replacement key or switch workspaces to evade replay protection.

If an externally reviewed ActivationPlan already exists from trusted integration, the read-only `inspect-update-activation --expected-activation-plan FILE --plan-sha256 SHA256 --public-key FILE` command can inspect its journal. It applies the same strict pinned-file format and checks the plan/key are outside the staging, installation, data and backup roots. See [UPDATE-ACTIVATION-LOCAL.md](UPDATE-ACTIVATION-LOCAL.md). It cannot create an activation plan, start or stop a process, recover a receipt, install, or roll back. There is deliberately no `activate-update`, `rollback-update`, `recover-update` or `install-update` command.

## Verification and workspace constraints

- Manifest maximum: 16 KiB; exact seven fields of schema 1; duplicate, unknown and malformed fields rejected. Signature: exactly 64 bytes. Trusted Ed25519 public key: exactly 32 bytes. Authenticate exact manifest bytes before trusting metadata. A different key, OS, architecture, package name, size, SHA-256, non-newer version, or altered expected Plan fails closed.
- Package size: 1 byte through 2 GiB. Windows candidate basename must be `vod-automation-studio-<version>-windows-amd64-setup.exe` or the corresponding `.zip`; Linux must be `vod-automation-studio-<version>-linux-amd64.tar.gz`. The package is opaque: no executable or archive content is interpreted or executed. The source is rehashed from the same read handle while being copied, and the isolated copy is verified again before recording success.
- The caller pre-creates a private, dedicated local directory with the exact basename `update-staging`. The engine never creates the parent. Each workspace supports one candidate and retains its evidence even after rollback. A nonempty unknown layout or a different candidate conflicts. There is no global ledger across separately selected workspaces; callers must maintain the durable reviewed Plan/workspace mapping and must not choose fresh roots to bypass review.
- The root and its transaction directory are checked by held directory handles. Creation uses fixed names and exclusive no-overwrite file creation; no arbitrary archive paths are extracted. Absolute canonical paths, regular single-link files, ancestor/physical-path identity and protected path checks apply. Windows drive classification excludes mapped network drives; Linux rejects network, FUSE and unrecognized filesystem types using file-handle filesystem classification. The caller must still ensure physical local backing (e.g. overlay/bind mounts are not a trust proof), private permissions and no external writer. This is a cooperative workspace, not a defense against an administrator who can delete/rewrite all local evidence.
- A nonblocking OS file lock serializes cooperative operations across processes. Contention is an explicit busy result; no parallel writer is admitted. Maximum root entries: 2; maximum transaction entries: 8 (seven stage records/payload entries and the optional activation directory). Stage checks the package size plus a 64 MiB physical free-space reserve before creation and rechecks capacity during copying, with an additional 1 MiB headroom. The small lock file may remain after a space failure. There is no automatic cleanup or quota reclaim.
- Each newly written record and package is flushed; record contents are read back exactly. Linux additionally syncs directory metadata. Windows flushes file contents and checks directory identity; physical power-loss atomicity/directory metadata durability is not asserted. Every inspection/recovery revalidates all required signed bytes and journal records. Incomplete evidence is preserved and cannot be silently overwritten.

## State and recovery

The directory layout uses fixed names (all files remain after rollback):

```text
update-staging/
  update.lock
  txn-<plan-id>/
    intent.json
    manifest.json
    manifest.sig
    <exact signed package basename>
    staged.json
    rollback-intent.json
    rolled-back.json
```

The intent stores the exact reviewed Plan. Stage and rollback checkpoints contain schema, transaction ID, canonical Plan SHA-256 and state. The trusted key is supplied separately for each inspection; it is never copied into the workspace. Checkpoint ordering and exact contents are checked. Partial/corrupt marker files are not overwritten.

| State | Meaning | Explicit next step |
| --- | --- | --- |
| `absent` | No transaction exists for the reviewed workspace/plan. | Stage only after a fresh successful review. |
| `needs_review`, recoverable=true, reason `staged_checkpoint_missing` | All signed staged bytes and the exact intent are complete, but the stage receipt does not exist. | Explicit `recover-update-stage` flushes existing evidence, then exclusively writes and reads back the missing receipt. |
| `needs_review`, recoverable=false | Incomplete, corrupted, conflicting, or uncertain evidence. | Preserve everything; operator review. No automatic recopy or repair. |
| `staged` | Exact verified candidate and stage receipt. | Inspect or explicitly `abandon-update-stage`; both stage mutations are fenced once activation evidence exists. No installed lifecycle CLI. |
| `rollback_pending`, recoverable=true | Valid stage and durable exact rollback intent; final tombstone absent. | Explicit `abandon-update-stage` may complete only the missing rollback tombstone. Stage recovery is refused. |
| `rolled_back` | Staged candidate abandoned; all evidence retained. | Read-only inspection. Replay into this workspace is refused. |

`StageOffline` rejects repeated requests once a transaction directory exists, even if the previous stage is incomplete. A repeated inspection of an already verified staged state returns that state; explicit recovery does so only without activation evidence. Repeated abandonment of an already verified rolled-back state returns that state. A rolled-back or rollback-pending transaction cannot be promoted back to staged. If the caller receives an error during a checkpoint write, do not assume the returned snapshot reflects the final durable state; reopen and inspect the same workspace.

Use `errors.Is` for `ErrInvalid`, `ErrSignature`, `ErrVersion`, `ErrIntegrity`, `ErrReview`, `ErrReplay`, `ErrBusy`, `ErrSpace`, or context cancellation. Low-level I/O errors may also be returned. A recognized incomplete/invalid workspace may return both a `needs_review` snapshot and an error. Treat every non-nil error as non-success. No retry should change the plan, use another source, overwrite a checkpoint, or remove local evidence.

## Validation and explicit limitations

Focused Go tests exercise the existing verifier and the new isolated staging API using synthetic local package bytes, including pre-write rejection, same-length package tamper, manifest/key/plan/platform/version mismatch, cancellation retaining partial bytes, unsafe path/junction/hardlink rejection, journal corruption and ordering, replay, explicit stage and rollback recovery, and separate test subprocess reopening/cross-process lock contention. No actual updater process is executed.

Still open for V1 product acceptance: a trusted installed-version/configuration source, distribution/channel policy and signed release retrieval, installed application quiescence, backup/restore compatibility, a reviewed native activation and rollback adapter for actual Core/tray binaries, migration safety, native old-to-new-to-old installation testing, post-activation health checks, native power-loss/ENOSPC validation, and UI integration. The offline CLI is limited to verification, planning, isolated staging, evidence inspection, staging receipt recovery and staging abandonment. A rollback tombstone is not a binary rollback or a data backup. The engine must not be exposed as an installed updater before independent integration and review.

## Offline slot verification · 2026-12-12

With all writers stopped after a maintenance transaction, run:

    vod-maintenance inspect-update-slot --expected-activation-plan PLAN --plan-sha256 SHA256 --public-key KEY

Use a separately reviewed activation plan and trust anchor outside all transaction roots. The command checks the signed staging evidence and terminal activation receipt, reads the selection markers before and after verifying the selected Core executable and sealed jobs SQLite database, and rechecks the pinned roots. It checks the data hash, schema, SQLite integrity, foreign keys and installation identity. The result is evidence only. It does not launch a binary, inspect a live service, authorize activation or restore files. Pending, absent and conflicting receipts, missing markers after a switch, unexpected SQLite sidecars, or changed bytes fail verification. Do not use this historical hash check after ordinary user writes have resumed.
