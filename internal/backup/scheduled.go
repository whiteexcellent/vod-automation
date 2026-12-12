package backup

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/backupkey"
	"github.com/whiteexcellent/vod-automation/internal/backupschedule"
	"github.com/whiteexcellent/vod-automation/internal/instance"
)

var (
	ErrSourceIdentity          = errors.New("scheduled backup source identity missing or mismatched")
	ErrScheduledReview         = errors.New("scheduled backup occurrence requires explicit reconciliation; do not retry")
	ErrScheduledAuthority      = errors.New("scheduled backup authority does not match the journal configuration")
	ErrScheduledKeyUnavailable = errors.New("scheduled backup key unavailable or invalid")
	errPreparedMismatch        = errors.New("prepared scheduled ciphertext proof mismatch")
)

type scheduledReceipt = backupschedule.Receipt

type scheduledBackup struct {
	occurrence backupschedule.Occurrence
	sourceDir  string
	prepare    func(context.Context, scheduledReceipt) error
	receipt    scheduledReceipt
	// A trusted local RunScheduled caller can retain the actual Core lock
	// from preflight through journal completion. Other internal callers use
	// backupEncryptedWithSchedule's existing lock acquisition.
	sourceLock *instance.Lock
}

// ScheduledAuthority is supplied independently by a trusted local operator
// or coordinator. It is not a bearer credential, and a journal entry is not
// sufficient authority to choose a source, destination or key. The explicit
// local key capability does not establish installed-app identity or authorize
// an unattended scheduler.
type ScheduledAuthority struct {
	InstallationID, DataID            string
	Revision                          uint64
	SourceDir, DestinationDir, KeyRef string
	Mode                              backupschedule.Mode
}

func (a ScheduledAuthority) matches(c backupschedule.Config) bool {
	return a.InstallationID == c.InstallationID && a.DataID == c.DataID && a.Revision == c.Revision &&
		a.SourceDir == c.SourceDir && a.DestinationDir == c.DestinationDir && a.KeyRef == c.KeyRef && a.Mode == c.Mode
}

// ScheduledKeyResolver is a trusted, explicitly supplied local capability.
// It must return the recoverable key bound to the exact requested reference;
// this package cannot establish key ownership, entropy or recoverability.
// The returned slice remains caller-owned and must not change while copied.
// No key bytes or resolver errors are persisted or exposed in diagnostics.
type ScheduledKeyResolver func(context.Context, string) ([]byte, error)

func resolveScheduledKey(ctx context.Context, authority ScheduledAuthority, resolve ScheduledKeyResolver) ([32]byte, error) {
	var owned [32]byte
	if err := ctx.Err(); err != nil {
		return owned, err
	}
	if resolve == nil {
		return owned, ErrScheduledKeyUnavailable
	}
	key, err := resolve(ctx, authority.KeyRef)
	if e := ctx.Err(); e != nil {
		return owned, e
	}
	if err != nil || len(key) != len(owned) {
		return owned, ErrScheduledKeyUnavailable
	}
	// A committed protected-key reference also fences explicit raw-pipe
	// recovery. The same scheduled identity cannot silently change keys.
	if backupkey.IsCommittedReference(authority.KeyRef) &&
		!backupkey.MatchesReference(authority.InstallationID, authority.DataID, authority.KeyRef, key) {
		return owned, ErrScheduledKeyUnavailable
	}
	copy(owned[:], key)
	return owned, nil
}

func (s *scheduledBackup) valid(data, archive string, includeMedia bool) bool {
	return s.occurrence.Validate() == nil && s.sourceDir == data && s.occurrence.ArchivePath == archive && s.prepare != nil && (s.occurrence.Mode == backupschedule.Full) == includeMedia
}

type ciphertextProof struct {
	bytes int64
	sha   string
}

// Hash exactly the ciphertext stream authenticated by the envelope reader,
// not a separate reopened path or a hash of the decrypted ZIP.
func readCiphertextProof(ctx context.Context, path string, dst io.Writer, key []byte) ([sha256.Size]byte, ciphertextProof, os.FileInfo, error) {
	return readCiphertextProofExpected(ctx, path, dst, key, 0)
}

func readCiphertextProofExpected(ctx context.Context, path string, dst io.Writer, key []byte, expectedBytes int64) ([sha256.Size]byte, ciphertextProof, os.FileInfo, error) {
	var zero [sha256.Size]byte
	if err := checkEncryptedArgs(ctx, key); err != nil {
		return zero, ciphertextProof{}, nil, err
	}
	f, err := openRegular(path)
	if err != nil {
		return zero, ciphertextProof{}, nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return zero, ciphertextProof{}, nil, err
	}
	if expectedBytes != 0 && st.Size() != expectedBytes {
		return zero, ciphertextProof{}, nil, errors.Join(ErrIntegrity, errPreparedMismatch)
	}
	h := sha256.New()
	sum, err := openEnvelope(ctx, dst, io.TeeReader(f, h), st.Size(), key)
	if err != nil {
		return zero, ciphertextProof{}, nil, err
	}
	after, err := f.Stat()
	if err != nil || !os.SameFile(st, after) || after.Size() != st.Size() || !after.ModTime().Equal(st.ModTime()) {
		return zero, ciphertextProof{}, nil, ErrIntegrity
	}
	return sum, ciphertextProof{bytes: st.Size(), sha: hex.EncodeToString(h.Sum(nil))}, st, nil
}

// A hash match with the already authenticated prepared ciphertext proves
// the same bytes, without another decrypted ZIP on disk. Check both the
// staged path after receipt persistence and the final path after rename.
func checkPreparedCiphertext(ctx context.Context, path string, p scheduledReceipt, original os.FileInfo) error {
	if ctx == nil {
		return ErrPath
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if original == nil || p.CiphertextBytes < envelopeSize(22) || p.CiphertextBytes > envelopeSize(envelopeMaxZIP) || !hexDigest(p.CiphertextSHA256) {
		return ErrIntegrity
	}
	f, err := openRegular(path)
	if err != nil {
		return err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !os.SameFile(original, st) || st.Size() != p.CiphertextBytes {
		return errors.Join(ErrIntegrity, errPreparedMismatch)
	}
	h := sha256.New()
	n, err := io.CopyBuffer(h, contextReader{ctx, io.LimitReader(f, p.CiphertextBytes+1)}, make([]byte, bufferSize))
	if err != nil {
		return err
	}
	after, err := f.Stat()
	if err != nil || n != p.CiphertextBytes || !os.SameFile(st, after) || after.Size() != st.Size() || !after.ModTime().Equal(st.ModTime()) || hex.EncodeToString(h.Sum(nil)) != p.CiphertextSHA256 {
		return errors.Join(ErrIntegrity, errPreparedMismatch)
	}
	// Recheck the current name too: a read handle can remain valid while the
	// directory entry changes. This detects accidental replacement during
	// verification under the trusted-parent filesystem contract.
	current, err := os.Lstat(path)
	if err != nil || !current.Mode().IsRegular() || !os.SameFile(st, current) || singleLink(f) != nil {
		return errors.Join(ErrIntegrity, errPreparedMismatch)
	}
	canonical, err := canonicalHandle(f)
	if err != nil || !samePath(path, canonical) || filepath.Base(path) != filepath.Base(canonical) {
		return errors.Join(ErrIntegrity, errPreparedMismatch)
	}
	return ctx.Err()
}

func makeScheduledReceipt(o backupschedule.Occurrence, sourceID string, c ciphertextProof, m Manifest) (scheduledReceipt, error) {
	if o.Validate() != nil || sourceID != o.DataID || (o.Mode == backupschedule.Full && m.Policy != policyVersion) || (o.Mode == backupschedule.Catalog && m.Policy != catalogPolicy) {
		return scheduledReceipt{}, ErrIntegrity
	}
	// The existing ZIP verifier requires raw manifest bytes to equal this
	// canonical encoding, so the digest is the exact manifest.json digest.
	raw, err := json.Marshal(m)
	if err != nil || len(raw) > maxManifestBytes {
		return scheduledReceipt{}, ErrIntegrity
	}
	h := sha256.Sum256(raw)
	r := scheduledReceipt{OccurrenceID: o.ID, SourceDataID: sourceID, CiphertextBytes: c.bytes, CiphertextSHA256: c.sha, ManifestSHA256: hex.EncodeToString(h[:])}
	if !r.ValidFor(o) {
		return scheduledReceipt{}, ErrIntegrity
	}
	return r, nil
}

func readScheduledProof(ctx context.Context, path string, dst io.Writer, key []byte, o backupschedule.Occurrence, sourceID string, m Manifest) ([sha256.Size]byte, scheduledReceipt, os.FileInfo, error) {
	sum, c, info, err := readCiphertextProof(ctx, path, dst, key)
	if err != nil {
		return sum, scheduledReceipt{}, nil, err
	}
	r, err := makeScheduledReceipt(o, sourceID, c, m)
	return sum, r, info, err
}

// RunScheduled is an explicit one-shot offline operation, not a scheduler.
// The caller supplies the current journal CAS sequence, independent source,
// destination and key-reference authority, explicit key resolver and a clock.
// A persisted running occurrence is never retried, even if no final file
// exists. Lock order is journal first, then the source core.lock through
// publication and journal completion.
func RunScheduled(ctx context.Context, j *backupschedule.Journal, expected uint64, authority ScheduledAuthority, resolve ScheduledKeyResolver, clock func() time.Time) (Manifest, error) {
	return runScheduled(ctx, j, expected, authority, resolve, clock, "", nil)
}

// The installed adapter additionally pins the full journal proof and durably
// admits its intent under the source and journal locks before resolving a key
// or beginning an occurrence. The public manual contract remains unchanged.
func runScheduled(ctx context.Context, j *backupschedule.Journal, expected uint64, authority ScheduledAuthority, resolve ScheduledKeyResolver, clock func() time.Time, proof string, beforeEffect func(backupschedule.Occurrence) error) (Manifest, error) {
	if ctx == nil || j == nil || clock == nil {
		return Manifest{}, ErrPath
	}
	var m Manifest
	err := j.WithSession(ctx, func(s *backupschedule.Session) error {
		state, err := s.Snapshot(ctx)
		if err != nil {
			return err
		}
		if state.Sequence != expected || state.Current != nil {
			return backupschedule.ErrJournalConflict
		}
		if proof != "" && backupschedule.JournalProof(state) != proof {
			return backupschedule.ErrInstalledReview
		}
		if !authority.matches(state.Config) {
			return ErrScheduledAuthority
		}
		if resolve == nil {
			return ErrScheduledKeyUnavailable
		}
		now := clock()
		if now.IsZero() || now.UTC().Truncate(time.Second).Before(state.LastUTC) {
			return backupschedule.ErrJournalConflict
		}
		if expected >= backupschedule.MaxJournalRecords-3 {
			return backupschedule.ErrJournalLimit
		}
		decision, err := backupschedule.Plan(state.Config, now.UTC().Truncate(time.Second), nil)
		if err != nil {
			return err
		}
		if decision.Kind != backupschedule.PlanRun {
			return backupschedule.ErrNotDue
		}
		// Reject unavailable or already occupied destinations, missing key
		// authority and a busy source before consuming an occurrence. Hold
		// the actual source lock (never merely probe and release it).
		if err = s.CheckPaths(ctx, expected, true); err != nil {
			return err
		}
		data, err := existingPath(state.Config.SourceDir, true)
		if err != nil {
			return err
		}
		dest, err := absentPath(decision.Occurrence.ArchivePath)
		if err != nil {
			return err
		}
		if !samePath(data, state.Config.SourceDir) || !samePath(dest, decision.Occurrence.ArchivePath) || filepath.Base(dest) != filepath.Base(decision.Occurrence.ArchivePath) || inside(data, dest) {
			return ErrPath
		}
		lock, err := acquireBackupLock(data)
		if err != nil {
			return err
		}
		defer lock.Close()
		if beforeEffect != nil {
			if err = beforeEffect(decision.Occurrence); err != nil {
				return err
			}
		}
		key, err := resolveScheduledKey(ctx, authority, resolve)
		if err != nil {
			return err
		}
		defer clear(key[:])
		state, err = s.Begin(ctx, expected, now)
		if err != nil {
			if errors.Is(err, backupschedule.ErrJournalUncertain) {
				return errors.Join(ErrScheduledReview, err)
			}
			return err
		}
		o := state.Current.Occurrence
		preparedSeq := uint64(0)
		schedule := &scheduledBackup{occurrence: o, sourceDir: state.Config.SourceDir, sourceLock: lock}
		schedule.prepare = func(ctx context.Context, p scheduledReceipt) error {
			prepared, e := s.Prepare(ctx, state.Sequence, o.ID, p, clock())
			if e == nil {
				preparedSeq = prepared.Sequence
			}
			return e
		}
		m, err = backupEncryptedWithSchedule(ctx, state.Config.SourceDir, o.ArchivePath, key[:], o.Mode == backupschedule.Full, schedule)
		if err != nil {
			return errors.Join(ErrScheduledReview, err)
		}
		// Successful no-replace publication has been checked to identify the
		// same authenticated temporary file. Only then acknowledge completion.
		if preparedSeq == 0 || !schedule.receipt.ValidFor(o) {
			return ErrScheduledReview
		}
		if _, err = s.Complete(ctx, preparedSeq, o.ID, schedule.receipt, clock()); err != nil {
			return errors.Join(ErrScheduledReview, err)
		}
		return nil
	})
	if err != nil {
		return Manifest{}, err
	}
	return m, nil
}

// verifyScheduledFinal authenticates the exact final path once, hashes that
// same ciphertext stream, and verifies all inner ZIP contents before returning
// the observed receipt. The source ID is local prepared evidence, deliberately
// absent from the portable sanitized archive. It is not inferred from media.
func verifyScheduledFinal(ctx context.Context, o backupschedule.Occurrence, prepared scheduledReceipt, key []byte) (Manifest, scheduledReceipt, error) {
	if err := checkEncryptedArgs(ctx, key); err != nil {
		return Manifest{}, scheduledReceipt{}, err
	}
	if !prepared.ValidFor(o) {
		return Manifest{}, scheduledReceipt{}, ErrIntegrity
	}
	path, err := existingPath(o.ArchivePath, false)
	if err != nil {
		return Manifest{}, scheduledReceipt{}, err
	}
	if !samePath(path, o.ArchivePath) || filepath.Base(path) != filepath.Base(o.ArchivePath) {
		return Manifest{}, scheduledReceipt{}, ErrPath
	}
	stage, err := privateTemp()
	if err != nil {
		return Manifest{}, scheduledReceipt{}, err
	}
	defer os.RemoveAll(stage)
	plain := filepath.Join(stage, "sanitized.zip")
	f, err := os.OpenFile(plain, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return Manifest{}, scheduledReceipt{}, err
	}
	defer f.Close()
	_, c, info, err := readCiphertextProofExpected(ctx, path, f, key, prepared.CiphertextBytes)
	if err != nil {
		return Manifest{}, scheduledReceipt{}, err
	}
	if c.sha != prepared.CiphertextSHA256 {
		return Manifest{}, scheduledReceipt{}, errors.Join(ErrIntegrity, errPreparedMismatch)
	}
	if err = f.Close(); err != nil {
		return Manifest{}, scheduledReceipt{}, err
	}
	m, err := Verify(ctx, plain)
	if err != nil {
		return Manifest{}, scheduledReceipt{}, err
	}
	r, err := makeScheduledReceipt(o, prepared.SourceDataID, c, m)
	if err != nil {
		return Manifest{}, scheduledReceipt{}, err
	}
	// ZIP verification can take significant time after the encrypted handle
	// was closed. Recheck the exact final identity and ciphertext at the
	// completion boundary, not just the earlier private decrypted copy.
	if r != prepared {
		return Manifest{}, scheduledReceipt{}, errors.Join(ErrIntegrity, errPreparedMismatch)
	}
	if err = checkPreparedCiphertext(ctx, path, prepared, info); err != nil {
		return Manifest{}, scheduledReceipt{}, err
	}
	return m, r, nil
}

// ReconcileScheduled performs no new backup or publication. Only a persisted
// prepared receipt and an authenticated exact final artifact can complete an
// occurrence. Missing receipt/file, mismatch or authentication failure leaves
// a fenced needs_review state. It never adopts an unrelated valid archive.
func ReconcileScheduled(ctx context.Context, j *backupschedule.Journal, expected uint64, authority ScheduledAuthority, resolve ScheduledKeyResolver, clock func() time.Time) (Manifest, error) {
	if ctx == nil || j == nil || clock == nil {
		return Manifest{}, ErrPath
	}
	var m Manifest
	err := j.WithSession(ctx, func(s *backupschedule.Session) error {
		state, err := s.Snapshot(ctx)
		if err != nil {
			return err
		}
		if state.Sequence != expected || state.Current == nil {
			return backupschedule.ErrJournalConflict
		}
		if !authority.matches(state.Config) {
			return ErrScheduledAuthority
		}
		run := state.Current
		o := run.Occurrence
		review := func(reason backupschedule.ReviewReason, cause error) error {
			if err := ctx.Err(); err != nil {
				return errors.Join(ErrScheduledReview, err)
			}
			if run.Status != backupschedule.NeedsReview {
				if _, err := s.MarkReview(ctx, expected, o.ID, reason, clock()); err != nil {
					return errors.Join(ErrScheduledReview, cause, err)
				}
			}
			return errors.Join(ErrScheduledReview, cause)
		}
		if run.Receipt == nil {
			return review(backupschedule.MissingReceipt, nil)
		}
		if _, err = os.Lstat(o.ArchivePath); errors.Is(err, os.ErrNotExist) {
			return review(backupschedule.MissingArchive, nil)
		}
		if err = s.CheckPaths(ctx, expected, false); err != nil {
			return review(backupschedule.VerificationFailed, err)
		}
		ownedKey, err := resolveScheduledKey(ctx, authority, resolve)
		if err != nil {
			return review(backupschedule.KeyUnavailable, err)
		}
		defer clear(ownedKey[:])
		var observed scheduledReceipt
		m, observed, err = verifyScheduledFinal(ctx, o, *run.Receipt, ownedKey[:])
		if err != nil {
			if errors.Is(err, errPreparedMismatch) {
				return review(backupschedule.ProofMismatch, err)
			}
			return review(backupschedule.VerificationFailed, err)
		}
		if observed != *run.Receipt {
			return review(backupschedule.ProofMismatch, ErrIntegrity)
		}
		if _, err = s.Complete(ctx, expected, o.ID, observed, clock()); err != nil {
			return errors.Join(ErrScheduledReview, err)
		}
		return nil
	})
	if err != nil {
		return Manifest{}, err
	}
	return m, nil
}

// AcknowledgeScheduledReview is a separate, explicit operator decision for an
// unrecoverable or intentionally abandoned reviewed occurrence. It needs no
// key or live source, changes only the journal, preserves all file/proof
// evidence and never marks the archive verified or retries that occurrence.
func AcknowledgeScheduledReview(ctx context.Context, j *backupschedule.Journal, expected uint64, authority ScheduledAuthority, occurrenceID string, reason backupschedule.ReviewReason, clock func() time.Time) error {
	if ctx == nil || j == nil || clock == nil {
		return ErrPath
	}
	return j.WithSession(ctx, func(s *backupschedule.Session) error {
		state, err := s.Snapshot(ctx)
		if err != nil {
			return err
		}
		if state.Sequence != expected || state.Current == nil {
			return backupschedule.ErrJournalConflict
		}
		if !authority.matches(state.Config) {
			return ErrScheduledAuthority
		}
		_, err = s.AbandonReview(ctx, expected, occurrenceID, reason, clock())
		return err
	})
}
