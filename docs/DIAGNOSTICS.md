# Structured diagnostics (V1-23.1 / V1-23.3)

`internal/diagnostics` is an independent, opt-in integration building block. It does not replace the existing logger, change Core startup, expose a route, schedule background work, collect application data, or upload anything. A caller must wire the event sites and the operator's explicit export action. The package deliberately keeps the rotating event history in memory; persistent automatic log rotation and deletion across process restarts are not implemented.

## Event contract

```go
events, err := diagnostics.New(diagnostics.Config{})
// Handle err. Keep one instance owned by the Core process.
correlation, err := diagnostics.NewCorrelation()
// Handle err; a zero Correlation is allowed when correlation is unnecessary.
err = events.Record(diagnostics.Archive, diagnostics.Started, correlation)
// At the matching operation boundary:
err = events.Record(diagnostics.Archive, diagnostics.Completed, correlation)
```

The only event inputs are `Operation`, `Code`, and an optional opaque `Correlation`. The logger assigns its own timestamp and monotonically increasing process-local sequence. `Operation` permits Core, Queue, Media, Workflow, Archive, Backup, Restore, Remote, Update, Authentication, and Provider. `Code` permits Started, Completed, Rejected, Unavailable, Interrupted, RetryScheduled, Failed, IntegrityMismatch, QuotaExceeded, and NeedsReview. Invalid enum values are rejected without recording anything. Map domain outcomes to these enums at the call site; never cast untrusted external integers or accept arbitrary event payloads over HTTP.

No arbitrary message, field map, original error, filename, path, URL, chat text, raw response, environment value, configuration, database row, token, username, account ID, provider ID, installation ID, or real job ID can be passed into the logger. There is no text-redaction heuristic. The correlation constructor uses the standard cryptographic random generator and does not accept caller-supplied bytes. A caller may reuse that nonce to link events from one operation; do not use it as an authentication token. Correlation is excluded from support exports unless specifically selected.

The default memory budget is 4 segments of 64 events. The absolute limit is 8 segments of 128 events (1,024 retained events); invalid or oversized configuration fails closed. A full segment rotates by clearing the oldest segment in its fixed-capacity ring. Expired events (24 hours old) are removed on the next Record, Stats, or Snapshot access using process-monotonic elapsed time; there is no background timer, and an idle process does not physically clear its memory until access. Restart starts a new log; old events cannot be reconstructed. `Stats` reports retained and evicted counts in process. A log must not be copied after first use.

## Explicit support selection

```go
selection := diagnostics.Selection{
    Operations: diagnostics.Mask(diagnostics.Archive) |
        diagnostics.Mask(diagnostics.Queue),
    MaxEvents: 100,
    IncludeCorrelation: false,
}
preview, err := events.Snapshot(selection)
// Show the detached preview and obtain an explicit local export action.
// Handle err; do not expose the preview through an unauthenticated endpoint.
```

`Selection` is mandatory. A zero/unknown operation mask, zero/negative count, or count over 1,024 is rejected; `AllOperations` is available only for deliberate selection. Results contain the newest selected retained events in chronological sequence order. `truncated` means additional retained *selected* events were omitted by the requested count; it does not describe events already rotated away or expired. Sequence gaps and UTC timestamps may reveal timing or volume even without raw data, so a support file is still private operator-controlled data. The detached snapshot is not an input to the export writer.

The JSON schema is closed: `version` (1), `operations`, `includes_correlation`, `truncated`, and `events`. Each event contains `sequence`, `time_utc`, `operation`, `code`, and optionally `correlation` (32 lowercase hex characters from the internally generated nonce). No raw configuration, database, logs, attachments, directory names, external IDs or arbitrary fields are included. The writer exports only a fresh snapshot of the approved selection, not an arbitrary JSON object. Preview is not a frozen receipt: event history may advance between preview and export.

## Staged local export

```go
// selectedDirectory is an existing dedicated, private local directory chosen
// by the operator in the trusted native flow. Never use a request-body path.
writer, err := diagnostics.OpenExporter(selectedDirectory)
// Handle err; the integration owns a single writer for this directory.
defer writer.Close()
result, err := writer.Export(ctx, events, selection)
// Inspect result.Published even if err != nil; do not retry automatically.
```

`OpenExporter` does not create a directory, perform a scan of file contents, or change permissions. The integration must choose an existing dedicated local support directory, ensure it is private to the trusted user/service, and exclusively own it across processes for the writer lifetime. Do not target a media, database, installation, backup, legacy, arbitrary shared or externally writable directory. On Windows the caller must ensure the directory's DACL is private; the package does not create or verify an ACL. On Linux the opened directory must be owned by the effective user with no group/other access, and its filesystem type must be in a conservative local allowlist (ext4, XFS, Btrfs, tmpfs, overlayfs). Other operating systems keep in-memory support only. Paths are absolute, clean, bounded to 4,096 UTF-8 bytes, and reject control/format characters, `.legacy-local`, symlink/reparse ancestors, and unverified handle identity. Windows accepts only verified local drive types and matching canonical opened handles. These checks are defense in depth, not a guarantee against a hostile actor concurrently replacing directory entries. A trusted private directory with exclusive ownership is a required integration precondition.

Each export is capped at 256 KiB of JSON including its newline. The dedicated directory is limited to 32 entries and 8 MiB of logical file sizes for package-managed writes; capacity includes all existing regular files, including unknown files and abandoned stages. A bounded metadata-only directory scan refuses directories, non-regular files, ambiguous entries, or insufficient capacity. It conservatively reserves two names and twice the output size for staging/publication overlap. This is not a volume-wide or physical allocation quota. External writers, multiple exporter instances on the same directory, and multiple separately selected directories are outside the quota guarantee. The caller must enforce one directory/one writer. No file is deleted by age, filename pattern, a prior process's marker, or automatic retention policy. At capacity the operator must manage the directory explicitly; the package does not provide a cleanup command.

The writer uses a random generated basename, exclusive stage creation, bounded writes, stage sync and identity verification, then `os.Root.Link` to publish the final name atomically without replacement. A final collision is refused even if it appears after preflight. Only the exact stage created by the current invocation is eligible for cleanup after verifying its identity; ambiguous files are preserved. Reopen leaves previous outputs and abandoned stages intact and counts them against capacity. Local filesystems without the required hard-link support fail closed. Linux also syncs the directory after publication/cleanup; Windows syncs the file before publication but does not claim power-loss durability of the directory entry. A crash after publication but before stage cleanup can leave two names for the same bytes; reopening will not guess which may be deleted.

`ExportResult` contains only generated basename, byte count, and `Published`. Before publication, cancellation or failure returns no final result; after publication, cancellation cannot undo an already visible file. If cleanup or directory sync fails after publication, `Published` remains true and the error reports the uncertainty. A bounded local syscall may itself be uncancellable. There is no automatic retry or upload. Errors returned to callers are fixed sentinel errors or standard cancellation/deadline errors and do not disclose local paths or underlying OS error strings. Keep underlying application errors out of diagnostic events.

## Integration and validation status

This module is ready for an integration owner to map explicit Core operation boundaries to the closed event vocabulary and expose a separately authorized, native local support export flow. Existing logging, authentication, routing, UI, provider access, storage policy, and release wiring are unchanged. Do not present durable logs, cross-process rotating files, a native export chooser, or integrated product acceptance as implemented. The support writer is not a general-purpose logging sink or remote backup/export endpoint.

Focused tests use only isolated synthetic fixtures. They exercise closed vocabulary, invalid/oversized selection, privacy by construction, bounded rotation and expiry, concurrency, exact output schema, collision before and during publication, cancellation during partial writes and before publication, ambiguous cleanup, reopen, quota, and sanitized errors. Windows symlink creation may be skipped when the required native privilege is unavailable; a Linux cross-compile is not Linux runtime evidence.
