# Offline maintenance

The standalone `vod-maintenance` command never starts Core, invokes FFmpeg,
connects a provider, or contacts a network API. Stop Core first. The source
must be an existing app-owned directory; all paths must be explicit absolute
local paths and destination parents must already exist.

    vod-maintenance backup  --data-dir C:\path\to\data --archive C:\backups\studio.zip
    vod-maintenance verify  --archive C:\backups\studio.zip
    vod-maintenance restore --archive C:\backups\studio.zip --data-dir C:\path\to\new-data

For a separate copy of the media volume, add `--metadata-only` to backup.
Its v2 manifest lists the relative path, size and SHA-256 of each external
asset from the saved catalog. This mode skips the media volume, including
orphan scanning. Restore can open the catalog with media offline. Add
`--media-from C:\backups\media` to copy and verify the external files before
publishing the restored directory. Full archives keep their v1 format.

Each successful command prints the versioned JSON manifest. Backup will not
replace an archive; restore will not merge or overwrite an existing directory,
including an empty one. Restoring produces a directory ready to select manually
when launching Core; it does not change the current data directory or settings.

## Included and excluded data

- Studio SQLite schemas 2, 3 and 4 and, if present, the known chat SQLite schema
  (user_version 0). Unknown schemas are rejected. Missing Studio is an error;
  missing chat is recorded by its absence and never created in the source.
- Channel records, project documents and user chat/stream data are preserved.
- Only registered files at canonical `media/<32 lower-case hex ID>.<allowed extension>`
  paths are copied, after verifying size and SHA-256 against the asset catalog.
  Missing or changed registered media fails backup. Canonical orphan filenames
  and the number of other unregistered entries are reported; their contents
  are never read or copied.
- `youtube/`, account rows, provider credentials, OAuth tokens, upload sessions,
  operational logs, remote state, unknown files and legacy data are excluded.
  The original idempotency keys, job payloads, results, error text, and lease
  tokens are omitted. IDs, known job kinds, terminal state, progress, attempts
  and timestamps are retained; unknown job kinds become `restored_unknown`.
  All unfinished jobs become `needs_review`, and automation is paused. The
  resource profile and numeric transfer limits are retained if valid; other
  settings are excluded. Workflow definitions and automatic chaining state are
  omitted, with their counts recorded. Do not resume old external effects:
  manually reconcile provider state and create replacement jobs as appropriate.
  Recreate/reconnect YouTube accounts in Studio with new credentials.
- User-authored project/chat text, asset display names and media bytes are
  preserved, not subjected to content censorship or arbitrary secret scanning.
  Do not assume that material you manually placed in those fields or media is
  credential-free. The archive is **not encrypted or signed**; protect its
  storage and use trusted backups. Checksums detect corruption, not an attacker
  who can regenerate the entire archive and its manifest.

## Consistency and limits

Backup acquires the same exclusive OS instance lock as Core. Its only intended
write in the source is creating an empty `core.lock` if absent. It copies
known SQLite files and any durable WAL or rollback journal into a temporary
private working directory while the lock is held; SHM is rebuilt only on the
private copy. Fresh SQLite files are rebuilt with explicit table/column
allowlists, excluding sensitive operational data even from unused pages.
Raw temporary database copies can still contain original sensitive data; normal
completion removes them, but a crash or failed cleanup may leave scratch files
under the OS temporary directory. No secure erasure is claimed. Stop other
writers as well; the instance lock is cooperative, not protection against a
malicious local administrator modifying files concurrently.

The archive uses uncompressed ZIP/ZIP64 with a 64 KiB streaming copy buffer,
per-entry size and SHA-256, a canonical versioned manifest and a bounded central
directory. Verification re-reads every member, checks ZIP CRC and SHA-256,
opens only the fresh staged databases read-only, validates schema and SQLite
integrity, verifies asset catalog correspondence, and rejects unsafe queue state.
Restore validates into a sibling staging directory and publishes via a native
no-replace rename. All files are synced before publication. Failure removes
unpublished staging output where possible; a process kill can leave a temporary
partial file/directory. The filesystem must support native no-replace rename.
Windows and Linux are the supported targets; Linux requires procfs and
renameat2 support. The Windows code rejects network drives, UNC paths, links
and reparse-point aliases; local symlinks/junctions and multiply-linked known
files are rejected. Local volumes/mounts are assumed trusted.

Hard limits per archive: 20,000 registered media files, 128 GiB per media
file, 4 GiB per database or database sidecar, 512 GiB of file content total,
4 MiB manifest, 8 MiB central directory, and 100,000 orphan entries. No
compression or arbitrary archive format is accepted. Ensure sufficient free
space on both the destination and OS temporary volumes; there is no free-space
reservation or progress percentage. A disk-full or validation failure cannot
publish a partial archive or restored directory.

## Validation

Run `go test ./internal/backup ./cmd/vod-maintenance -count=1` and
`go vet ./internal/backup ./cmd/vod-maintenance`. Tests use temporary synthetic
data only. The ZIP64 boundary test uses a sparse in-memory metadata reader,
not a real multi-GiB media file.

