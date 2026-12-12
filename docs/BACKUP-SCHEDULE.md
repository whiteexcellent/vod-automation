# Encrypted offline backup and schedule contract (V1-18)

Status: offline encrypted backup primitive, explicit maintenance CLI,
isolated schedule journal and prepared encrypted publication/reconciliation
APIs implemented. No runtime scheduler, UI, key provisioning, retention
automation or installed-app disaster acceptance is enabled.
The original offline ZIP and catalog ZIP APIs remain
unchanged. See [offline maintenance](../internal/backup/README.md) for the
existing sanitized schema, media limits and restore rules.

## Explicit API

All operations return the existing `(backup.Manifest, error)` result.

| Go API in `internal/backup` | Behavior |
| --- | --- |
| `BackupEncrypted(ctx, dataDir, archivePath, key)` | Full sanitized encrypted backup |
| `BackupCatalogEncrypted(ctx, dataDir, archivePath, key)` | Catalog-only encrypted backup with external media manifest |
| `VerifyEncrypted(ctx, archivePath, key)` | Authenticate all records, validate ZIP manifest, file hashes and SQLite contents |
| `RestoreEncrypted(ctx, archivePath, dataDir, key)` | Authenticate and restore into an absent explicit directory |
| `RestoreEncryptedWithMedia(ctx, archivePath, dataDir, mediaDir, key)` | Optionally hydrate catalog-only backup from exact matching external media |

Paths are absolute, explicit local paths under the existing maintenance path
policy. Backup cannot publish inside the source directory. Destination parents
must already exist; an existing destination is an error. Use an explicit
encrypted extension such as `.vodenc`; the parser uses format bytes, not the
extension. The maintenance CLI exposes these APIs explicitly; Core does not
invoke them yet.

The caller must supply exactly 32 high-entropy random bytes (`crypto/rand`),
not a password, PIN, token, or hash of a low-entropy password. The application
must provide a user-controlled way to retain/recover the key independently of
the data disk before a real encrypted backup can be relied upon. The package
does not generate/store/export keys, read environment variables or log key
material. The caller must not concurrently mutate the supplied slice.
Incorrect key length returns `ErrBackupKey`. Wrong key or failed authentication
returns `ErrAuthentication`; malformed/version/size/path errors may be
`ErrArchive`, `ErrLimit`, or an existing backup error. There is no automatic
fallback to plaintext, including after an interrupted encryption.

## Maintenance CLI (offline, explicit key pipe)

Stop Core and other source writers before backup. The following are argument
contracts for a trusted launcher that supplies the required binary stdin
pipe; they are not interactive shell prompts.

    vod-maintenance backup-encrypted --data-dir PATH --archive NEW.vodenc --key-stdin
    vod-maintenance backup-encrypted --data-dir PATH --archive NEW.vodenc --key-stdin --metadata-only
    vod-maintenance verify-encrypted --archive BACKUP.vodenc --key-stdin
    vod-maintenance restore-encrypted --archive BACKUP.vodenc --data-dir NEW_DIRECTORY --key-stdin
    vod-maintenance restore-encrypted --archive BACKUP.vodenc --data-dir NEW_DIRECTORY --key-stdin --media-from DIRECTORY

The parent must provide exactly 32 raw random key bytes through a private
binary pipe and close its write end (EOF). The CLI reads at most 33 bytes:
empty, short, overlong (including 32 key bytes plus a newline),
hex/base64-encoded keys of the wrong byte length, and read failures are
rejected. The CLI cannot prove
entropy or distinguish a 32-byte text string from random bytes; the trusted
caller must supply a cryptographically generated key. No interactive input,
regular-file redirection, key-file flag, password flag, environment key or
key-generation/export command is supported. The inherited OS stdin handle
must report pipe mode; it does not authenticate the writer or prove the
pipe ACL. Use a trusted local parent with an anonymous pipe and restricted
process handles. Do not use shell echo, command-line interpolation, a named
pipe from an untrusted peer, or text-mode pipelines such as Windows
PowerShell 5.1 pipelines. A binary-safe process launcher is required.

The key is not accepted as an argument and is never written by the CLI.
The CLI does not display stdin contents or propagate arbitrary key-input
errors. Malformed encrypted-command flags return a fixed error without
echoing argument values. Do not paste a key into any command argument:
the operating system and shell may record it before the CLI starts.
Transient CLI buffers are cleared on return; this is not a guarantee of
secure memory erasure. Duplicate flags are rejected before stdin is read.
The key read has a 30-second deadline, shortened by caller cancellation or
an earlier deadline. On Windows and Linux the CLI checks pipe readiness before
reading (including inherited synchronous stdin); it does not spawn a blocked
reader goroutine. Other platforms require a deadline-capable pipe. A pipe
with 32 bytes but no EOF is never treated as a valid key. The parent must
close its write end promptly and be the only reader/writer pair for this pipe.

Success writes the existing JSON backup manifest to stdout; operation
errors return nonzero (exit 1 through main) with no success report. If
stdout fails after successful publication, the command can return an error
even though the archive or restored directory exists; reconcile the exact
path before retrying. The manifest may
contain user-authored metadata and should be treated as sensitive. No key
field or secret input is included. All archive and restore safety checks
from the backup package apply. The original `backup`, `verify`, and
`restore` commands remain explicitly legacy ZIP operations; a failed
encrypted command does not select one automatically.

Future UI/scheduler integration needs a recoverable user-controlled key
store/broker that provides raw bytes in-process or over a private binary
pipe, never in a job payload, command argument, environment variable or
log. It also needs Core quiescence/instance-lock coordination, explicit
new paths, cancellation/deadlines, and a durable run/occurrence journal.
An encrypted CLI failure must not trigger a plaintext retry. No automatic
schedule, key storage or retention deletion is enabled by these commands.

## Version 1 envelope: VODENC01

All integers are unsigned big-endian. No compression or untrusted
variable-length fields are added to the existing ZIP/ZIP64 archive.

| Field | Bytes | Meaning |
| --- | ---: | --- |
| Magic | 8 | ASCII `VODENC01` |
| Salt | 32 | Fresh cryptographic random bytes for every attempt |
| Plain ZIP length N | 8 | Exact byte count; 22 <= N <= existing ZIP size bound |
| Data records | N + 16*ceil(N/1048576) | AES-256-GCM ciphertext and 16-byte authentication tag per record |
| Terminal record | 48 | AES-256-GCM encrypted 32-byte SHA-256 of the complete original ZIP, plus 16-byte tag |

Key derivation: HKDF-SHA256 with the caller key, the header salt, info
`vod-automation/backup-envelope/v1`, output length 32 bytes. Each data record
contains exactly 1 MiB of plaintext except the last, whose length follows from N.
The zero-based record index is encoded as a 12-byte nonce (four zero bytes then
the eight-byte index). Additional authenticated data is the full 48-byte
header followed by that same eight-byte index. The terminal uses the next
unused index. No nonce is reused within an envelope, and every new attempt
uses a fresh random salt and starts at record zero. Do not append to or resume
a partial envelope. No separate mutable per-record length fields exist.

The parser checks the physical file length against the computed exact length
before allocating the fixed chunk buffer. It verifies each tag, the terminal
digest, and EOF before exposing the staged ZIP to any archive parser. The
inner canonical manifest and its per-entry SHA-256, CRC, catalog, schema and
queue checks are still mandatory. The writer also syncs and re-reads the
completed envelope before the same native no-replace rename used by legacy
backups. Limits: existing maximum ZIP length (512 GiB + 4 MiB manifest + 64 MiB
overhead), about 1 MiB encryption/decryption buffer, at most 524,356 data
records, and fixed 16-byte per-record overhead. The existing per-file, database,
central-directory and entry-count limits remain in force. This is an
application format using standard-library cryptographic primitives, not an
independently audited cryptographic file format.

## Threat model and scratch data

The envelope protects backup contents at rest from a party without the key
who reads, corrupts, truncates, appends, reorders or substitutes records.
Version, salt, and plaintext ZIP length are visible. Authentication is
symmetric: anyone holding the key can create a new valid envelope. A valid
older archive can be replayed; encryption alone does not prove freshness,
user ownership or origin. Caller-controlled local paths, a trusted OS and
cooperative source lock are assumed, just as for legacy maintenance. The
design does not protect against a compromised local account, administrator,
malicious concurrent filesystem changes, key loss, or denial of service.

Creation first makes the sanitized, verified ZIP in an OS-private temporary
directory. The existing backup code also uses private temporary raw SQLite
snapshots while sanitizing. Verification/restore decrypts to private scratch
and does not parse that ZIP until the final record and digest authenticate.
Partial authenticated records can be present in scratch before a later record
fails. Normal return removes these operation-owned scratch files; a process
kill, power loss or failed cleanup may leave sensitive plaintext scratch
behind. Use an OS-encrypted, access-restricted temporary volume and trusted
destination parent; ensure ample free space there. On Windows the scratch
directory inherits the temporary parent ACL. No secure erasure, memory
zeroization guarantee, scratch encryption, free-space reservation or atomic
power-loss durability is claimed. The extra scratch ZIP makes this a staged
bounded-streaming foundation, not a zero-plaintext-on-disk solution.

A failure or cancellation before the native rename does not publish a new
final archive or restore directory. Cancellation is checked between record I/O
and before publication; blocking disk operations and the existing
snapshot/restore work may delay cancellation. A successful native rename is
the publication boundary even if the caller crashes or loses its completion
acknowledgment. A returned error is not proof of absence after that boundary.
Reconcile a scheduled occurrence through its journal; an unscheduled caller
must inspect its exact destination before choosing another explicit operation.
Never reuse a previous salt/header or truncate an existing destination. Only remove
temporary paths owned by the current operation; never scan and delete
arbitrary stale backups. Review any crash-left scratch separately.

Restore uses the existing absent-directory and verified-media policy:
automation paused, no provider credentials or active upload sessions, no
blind replay of unfinished jobs, separate restored data identity on opening
the restored store. Both ZIP and encrypted formats preserve the complete
validated resource settings, including custom and transfer fields, in canonical
JSON; older three-field canonical profiles still verify. Local settings revision
and database identity are omitted; the restored store starts at revision zero
with a new identity. User-authored text and media are preserved without content
secret scanning. Legacy excluded operational workflow settings stay excluded.
Catalog restores without external media report its expected hashes in the
manifest; hydration verifies every requested file before publication.

## Schedule journal and explicit one-shot operation (no runtime scheduler)

`internal/backupschedule` provides a pure `Config`, `Plan` and advisory
`RetentionCandidates` model. It performs lexical absolute-path checks only,
requires an explicit enabled configuration, full or catalog encrypted mode,
a positive revision, an opaque key reference, and a UTC whole-second next
due time. The recurrence is a whole-second duration from one minute to 365
days; missed intervals coalesce to the latest due slot in constant time.
Occurrence IDs bind installation, data identity, schedule revision and UTC
due instant, with a deterministic encrypted filename. An unresolved prior
occurrence fences new planning, including after a configuration change.
The pure planner does not persist its result. The isolated journal below
commits occurrence and updated cursor together. Retention takes at most 4096 trusted verified
ledger records, filters by installation/data identity and destination, checks
canonical occurrence paths and recorded hashes, and returns oldest excess
candidates without touching files. It protects the newest and pinned records
even when that means the requested maximum cannot be met. Hashes and ownership
must be verified by the future coordinator; the planner cannot establish them.
`abandoned` history is never a verified recovery point and must not enter the
retention planner.

### Isolated APIs and durable state

| API | Contract |
| --- | --- |
| `backupschedule.CreateJournal(ctx, dir, config, now)` | Explicitly create a new dedicated private directory and initial immutable record. Existing/incomplete directories are never overwritten or initialized on open. |
| `backupschedule.OpenJournal(ctx, dir, installationID)` | Reopen only the exact existing installation-bound journal; fail on unsafe paths, invalid history, missing lock/first record or competing owner. |
| `Journal.WithSession(ctx, func(*Session) error)` | Hold a nonblocking native exclusive journal lock for the complete callback; no use after return. `Snapshot` returns a deep copy. |
| `Session.Configure(ctx, expectedSequence, config, now)` | CAS the journal sequence and exactly next schedule revision; refuse any unresolved occurrence. |
| `Session.CheckPaths(ctx, expectedSequence, includeSource)` | Revalidate the current configured native directory paths under the same journal lock, without creating anything. Reconciliation can proceed without the original source. |
| `Session.Begin(ctx, expectedSequence, now)` | Atomically persist the new `running` occurrence and advanced cursor; disabled, not-due, stale or unresolved state admits no work. |
| `Session.Prepare(ctx, expectedSequence, occurrenceID, receipt, now)` | Persist the exact prepared evidence once, only from `running`. |
| `Session.Complete` / `Session.MarkReview` | CAS exact sequence/occurrence; completion requires an exact prepared receipt. Only the trusted backup adapter can establish actual file verification. |
| `backup.RunScheduled(ctx, journal, expectedSequence, authority, resolveKey, clock)` | One explicitly authorized due encrypted full/catalog operation. Validate authority, paths and key; hold journal then source lock, prepare, publish and acknowledge. No scheduler or retry loop. |
| `backup.ReconcileScheduled(ctx, journal, expectedSequence, authority, resolveKey, clock)` | Explicit read-only archive reconciliation with a journal transition; never create a backup. |
| `backup.AcknowledgeScheduledReview(ctx, journal, expectedSequence, authority, occurrenceID, reason, clock)` | Explicitly acknowledge an already reviewed failure as `abandoned`, retaining its evidence and existing cursor. No file operation, no verified claim, no retry of that occurrence. |

The journal is separate from source and archive directories. Creation requires
fully specified configuration (even if disabled), existing canonical local
source/destination directories, a trusted existing parent, and a caller-supplied
installation binding. Windows requires fixed NTFS and creates a protected DACL
for the current owner, LocalSystem and Administrators; Linux requires known
local filesystems, owner-only journal permissions and single-link regular
records. Both reject legacy paths, aliases, traversal, symlinks/junctions,
and noncanonical native handle paths; other platforms fail closed. Parent
directories must remain trusted; this is not protection against a privileged
or malicious same-account process racing filesystem mutations or rolling back
the entire journal. Key references are opaque identifiers only. A real key
broker and recoverability proof remain integration requirements. The caller
must construct `backup.ScheduledAuthority` from independently trusted,
explicitly approved local configuration: `InstallationID`, `DataID`,
`Revision`, `SourceDir`, `DestinationDir`, `Mode`, and `KeyRef` must all
exactly match the journal state at the supplied sequence. Do not authorize
operations merely by echoing the values from an opened journal. The trusted
`backup.ScheduledKeyResolver` receives only the exact authorized opaque key
reference and must provide its recoverable 32-byte random key. No default,
generated, environment or fallback key is selected. Missing/invalid resolver
output fails closed; raw resolver error details are not returned. The resolver
must honor the caller's context and the trusted key broker must establish key
ownership and recoverability before admission. This seam compares the
authorized path spelling and rechecks native local directory constraints; it
does not prove the physical destination disk has not been replaced. Trusted
parent directories and explicit operator-selected destination authority remain
required. The former raw-key-only scheduled signatures are replaced; there
were no production Core or CLI callers.

Each transition writes one canonical JSON record of at most 16 KiB, sequenced
and SHA-256 chained to its predecessor. The stage file is synced, then renamed
without replacement (Windows write-through; Linux rename-no-replace and
directory sync), and the exact record is read back. A write failure poisons
that session; it cannot take another effect until reopened. No history is
rewritten or pruned: at most 4096 records, with recovery slots reserved before
admitting a new occurrence. Up to 32 safe bounded interrupted stages are
ignored and preserved; unknown files, excess stages, gaps and corruption
fail closed. Exhaustion requires explicit future maintenance, not deletion or
automatic rollover. The hash chain detects accidental corruption/reordering,
not malicious tail rollback. Native power-loss guarantees have not been tested.

### Publication and reconciliation boundary

1. Under the journal lock, check the sequence, explicit authority, due slot,
   native directories and absent final path. Acquire the actual source
   `core.lock` and resolve the exact authorized key before `Begin`. A busy
   source, occupied destination, missing key, canceled key acquisition or
   mismatched authority consumes no occurrence. `Begin` records `running`
   and the next UTC cursor before any backup work. A clock regression blocks
   mutations. After `Begin`, any unresolved failure (including cancel, disk,
   source identity or path error) remains fenced; even a missing artifact
   cannot authorize another run.
2. The source `core.lock` is retained through final ciphertext publication,
   proof check and completion record. The exact `data_id_v1` is read from
   the recovered private SQLite source snapshot, inside the same transaction
   that sanitizes the catalog. Missing/mismatched identity stops the operation.
   It is not included in the portable manifest or restored database.
3. The verified private ZIP's whole-file SHA-256 binds its canonical manifest
   to the ZIP subsequently sealed. The encrypted stage is synced and fully
   authenticated, hashing the same ciphertext stream. The durable prepared
   receipt records occurrence ID, observed source data ID, ciphertext byte
   count, ciphertext SHA-256 and canonical `manifest.json` SHA-256. No key or
   raw user manifest is recorded. A prepare failure, including an ambiguous
   journal commit, forbids the final rename.
4. After prepare, rehash the staged ciphertext and check its native file
   identity; publish only with a native no-replace rename (Windows write-through;
   Linux parent directory sync). Rehash the exact final file before completion.
   The added hash passes stream bounded buffers and need no second plaintext
   ZIP, but increase read I/O for large scheduled backups. Failure after rename
   leaves the prepared receipt intact; do not treat a returned error as proof
   that no final file exists. Unscheduled ZIP/encrypted formats and APIs remain
   unchanged.
5. After restart, the only successful completion path for an unresolved occurrence is
   explicit `ReconcileScheduled` at its exact journal-owned final name. It
   rejects a missing receipt, unsafe/missing path, unavailable/wrong key, different size
   or ciphertext hash, invalid inner ZIP, or different canonical manifest
   hash. After inner ZIP verification, recheck the exact final name, native
   file identity, single link and ciphertext hash. A valid archive re-encrypted
   with another salt is still a mismatch. Reconciliation can authenticate the
   final archive even if the original source directory was lost.
   On failure, retain `needs_review` and any prepared receipt; the original
   review reason is preserved. Only exact authenticated matching evidence can
   transition to `verified`. Cancellation never fabricates a review or verified
   result; after a canceled/uncertain journal write, reopen the journal and
   inspect its durable state. A run without a receipt cannot be verified.
6. If recovery is impossible or the operator explicitly declines further
   reconciliation, `AcknowledgeScheduledReview` requires the exact current
   authority, sequence, occurrence ID and previously recorded review reason.
   It appends an `abandon` event, preserves the receipt (if any) and original
   reason in terminal `abandoned` history, and does not alter the advanced
   cursor. It neither proves archive absence nor touches an artifact. Only a
   distinct later due occurrence can be admitted; no automatic execution or
   abandonment is introduced. Older journal readers that do not know the new
   event/reason fail closed, rather than silently interpreting it as verified.
   No overwrite, archive deletion, alternate destination or plaintext fallback
   exists.

Schedule configuration/runtime admission belongs to a future coordinator.
Core must be stopped before backup; the existing source lock enforces this.
Do not stop Core or alter services/autostart automatically. No UI, real key
provisioning, notifications, operator review UI, journal rollover workflow or
retention deletion is implemented. A future coordinator must load the existing
journal, display the exact unresolved occurrence and proof, obtain explicit
authority/key access and call one of the three above adapters with the observed
CAS sequence. It must not automatically create a missing journal, retry a
running/prepared occurrence, select a new destination or invoke abandonment.
The retention planner remains advisory; count only
exact verified journal-owned archives with current path/hash revalidation,
preserve newest/pinned backups, and require separate explicit future removal.

The archive schema and portable redaction policy are unchanged: cover draft,
receipt and asset provenance stay in the existing strict backup path; an
independent resource-budget ledger retains measured and unresolved charges,
with mandatory unverified restore continuity. Unknown operational settings,
including workflow candidate authority, remain omitted. Operation-owned
temporary archive/restore paths are cleaned only if their original file
identity still matches; a new file or directory at the old stage name is
preserved. SQLite snapshot reads reject changing source file identity, length
or modification time in addition to the cooperative source lock. Cancellation
errors from SQLite verification are surfaced as caller cancellation when
observed before publication. Native blocking disk I/O and power-loss durability
remain outside the synthetic guarantee.

Focused synthetic tests for this seam:

```powershell
$env:GOPROXY='off'; $env:GOSUMDB='off'; $env:CGO_ENABLED='0'
$env:GOMAXPROCS='2'; $env:GOTOOLCHAIN='local'
& .\.tools\go\bin\go.exe test -p 1 ./internal/backupschedule ./internal/backup -run '^(TestJournal.*|TestScheduled.*|TestBackupOwnedTemporaryCleanupPreservesReplacement|TestResourceBudget.*|TestCoverBackupRestoreAndCorruptReceipt|TestEncryptedEnvelopeCancellationAndBounds|TestEncryptedBackupFullRestore|TestUnknownSchemaAndCancelledOperation)$' -count=1 -timeout 90s -v
```

The new fixtures cover no occurrence admission on stale authority/busy source/
occupied destination/key denial/cancellation, explicit review acknowledgment
and replay, reserved recovery slots, wrong/unavailable keys, source loss after
publication, exact scheduled encrypted restore of budget charges and a cover
draft, and preservation of replacement stage paths. They do not use real keys,
providers, installed data, retention deletion or native process-kill tests.

Acceptance still open: real installed Windows/Linux process-kill and
power-loss recovery; Linux runtime journal tests; large and disk-full media
tests; key recovery workflow; scheduler wiring and operator review UI;
retention UI, failure notifications and cross-disk disaster recovery. Synthetic
Windows tests and fake commit faults establish bounded local behavior, not
production/native installer or long-run acceptance.
