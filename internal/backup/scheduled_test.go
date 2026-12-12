package backup

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/backupschedule"
	"github.com/whiteexcellent/vod-automation/internal/instance"
)

func scheduledFixture(t *testing.T, mode backupschedule.Mode, wrongID bool) (fixture, *backupschedule.Journal, backupschedule.Config, string) {
	t.Helper()
	f := makeFixture(t)
	var sourceID string
	if err := f.db.QueryRow("SELECT value FROM settings WHERE key='data_id_v1'").Scan(&sourceID); err != nil || len(sourceID) != 32 {
		t.Fatal("fixture source ID", err)
	}
	if wrongID {
		if sourceID[0] == 'a' {
			sourceID = "b" + sourceID[1:]
		} else {
			sourceID = "a" + sourceID[1:]
		}
	}
	dest := filepath.Join(f.root, "scheduled-archives")
	mustMkdir(t, dest)
	c := backupschedule.Config{Enabled: true, InstallationID: "fixture-installation", DataID: sourceID, Revision: 1, Interval: 24 * time.Hour, NextDueUTC: time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC), Mode: mode, SourceDir: f.data, DestinationDir: dest, KeyRef: "synthetic-key-reference", MaxVerified: 2}
	dir := filepath.Join(f.root, "schedule-journal")
	j, err := backupschedule.CreateJournal(context.Background(), dir, c, c.NextDueUTC.Add(-time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	return f, j, c, dir
}

func scheduledState(t *testing.T, j *backupschedule.Journal) backupschedule.JournalState {
	t.Helper()
	ctx := context.Background()
	var state backupschedule.JournalState
	if err := j.WithSession(ctx, func(s *backupschedule.Session) error { var err error; state, err = s.Snapshot(ctx); return err }); err != nil {
		t.Fatal(err)
	}
	return state
}

func scheduledClock(c backupschedule.Config) func() time.Time {
	return func() time.Time { return c.NextDueUTC }
}

func scheduleAuthority(c backupschedule.Config) ScheduledAuthority {
	return ScheduledAuthority{InstallationID: c.InstallationID, DataID: c.DataID, Revision: c.Revision, SourceDir: c.SourceDir, DestinationDir: c.DestinationDir, KeyRef: c.KeyRef, Mode: c.Mode}
}

func fixtureKeyResolver(c backupschedule.Config, key []byte) ScheduledKeyResolver {
	return func(_ context.Context, ref string) ([]byte, error) {
		if ref != c.KeyRef {
			return nil, ErrScheduledKeyUnavailable
		}
		return key, nil
	}
}

func TestScheduledBackupVerifiedFullAndCatalog(t *testing.T) {
	for _, mode := range []backupschedule.Mode{backupschedule.Full, backupschedule.Catalog} {
		t.Run(string(mode), func(t *testing.T) {
			ctx := context.Background()
			f, j, c, dir := scheduledFixture(t, mode, false)
			key := syntheticBackupKey()
			m, err := RunScheduled(ctx, j, 1, scheduleAuthority(c), fixtureKeyResolver(c, key), scheduledClock(c))
			if err != nil {
				t.Fatal(err)
			}
			state := scheduledState(t, j)
			if state.Sequence != 4 || state.Current != nil || len(state.History) != 1 || state.History[0].Status != backupschedule.Verified {
				t.Fatal("run not durably verified")
			}
			r := state.History[0]
			p := r.Receipt
			if p == nil || !p.ValidFor(r.Occurrence) {
				t.Fatal("receipt invalid")
			}
			raw := mustRead(t, r.Occurrence.ArchivePath)
			sum := sha256.Sum256(raw)
			manifestJSON, err := json.Marshal(m)
			if err != nil {
				t.Fatal(err)
			}
			manifestSum := sha256.Sum256(manifestJSON)
			if p.CiphertextBytes != int64(len(raw)) || p.CiphertextSHA256 != hex.EncodeToString(sum[:]) || p.ManifestSHA256 != hex.EncodeToString(manifestSum[:]) || p.SourceDataID != c.DataID {
				t.Fatal("receipt does not bind exact publication")
			}
			if !bytes.HasPrefix(raw, []byte(envelopeMagic)) || bytes.Contains(raw, key) {
				t.Fatal("unexpected envelope or key disclosure")
			}
			if mode == backupschedule.Full && m.Version != 1 || mode == backupschedule.Catalog && m.Version != 2 {
				t.Fatal("backup mode changed")
			}
			reopened, err := backupschedule.OpenJournal(ctx, dir, c.InstallationID)
			if err != nil {
				t.Fatal(err)
			}
			if got := scheduledState(t, reopened); !reflect.DeepEqual(state, got) {
				t.Fatal("reopened journal differs")
			}
			if _, err = RunScheduled(ctx, reopened, 1, scheduleAuthority(c), fixtureKeyResolver(c, key), scheduledClock(c)); !errors.Is(err, backupschedule.ErrJournalConflict) {
				t.Fatal("stale CAS reran backup", err)
			}
			if _, err = RunScheduled(ctx, reopened, 4, scheduleAuthority(c), fixtureKeyResolver(c, key), scheduledClock(c)); !errors.Is(err, backupschedule.ErrNotDue) {
				t.Fatal("same occurrence reran", err)
			}
			dest := filepath.Join(f.root, "restored-scheduled")
			if _, err = RestoreEncrypted(ctx, r.Occurrence.ArchivePath, dest, key); err != nil {
				t.Fatal(err)
			}
			if bytes.Contains(mustRead(t, filepath.Join(dest, "studio.sqlite")), []byte(c.DataID)) {
				t.Fatal("source ID leaked into portable DB")
			}
		})
	}
}

// Exercise the exact crash boundary without killing a real process: return
// after authenticated no-replace publication, before the completion record.
// The prepare callback checks both the lock and durable receipt ordering.
func scheduledCrashAfterPublication(t *testing.T, j *backupschedule.Journal, c backupschedule.Config, dir string, key []byte) (Manifest, backupschedule.Occurrence, scheduledReceipt) {
	t.Helper()
	ctx := context.Background()
	var m Manifest
	var o backupschedule.Occurrence
	var receipt scheduledReceipt
	if err := j.WithSession(ctx, func(s *backupschedule.Session) error {
		state, err := s.Begin(ctx, 1, c.NextDueUTC)
		if err != nil {
			return err
		}
		o = state.Current.Occurrence
		schedule := &scheduledBackup{occurrence: o, sourceDir: c.SourceDir}
		schedule.prepare = func(ctx context.Context, p scheduledReceipt) error {
			assertEncryptedMissing(t, o.ArchivePath)
			if l, err := instance.Acquire(c.SourceDir); !errors.Is(err, instance.ErrLocked) {
				if l != nil {
					l.Close()
				}
				t.Fatalf("source lock released before publication: %v", err)
			}
			prepared, err := s.Prepare(ctx, state.Sequence, o.ID, p, c.NextDueUTC)
			if err != nil {
				return err
			}
			if prepared.Current.Status != backupschedule.Prepared || *prepared.Current.Receipt != p {
				t.Fatal("receipt state not prepared")
			}
			// A durable native record exists before the ciphertext final name.
			record := mustRead(t, filepath.Join(dir, "record-000003.json"))
			if !bytes.Contains(record, []byte(p.CiphertextSHA256)) || !bytes.Contains(record, []byte(p.ManifestSHA256)) || !bytes.Contains(record, []byte(p.SourceDataID)) {
				t.Fatal("prepared receipt not in durable record")
			}
			receipt = p
			return nil
		}
		m, err = backupEncryptedWithSchedule(ctx, c.SourceDir, o.ArchivePath, key, c.Mode == backupschedule.Full, schedule)
		return err // deliberately omit completion
	}); err != nil {
		t.Fatal(err)
	}
	if state := scheduledState(t, j); state.Sequence != 3 || state.Current.Status != backupschedule.Prepared || *state.Current.Receipt != receipt {
		t.Fatal("crash boundary not prepared")
	}
	return m, o, receipt
}

func TestScheduledBackupExactReconcileAfterPublication(t *testing.T) {
	ctx := context.Background()
	_, j, c, dir := scheduledFixture(t, backupschedule.Full, false)
	key := syntheticBackupKey()
	m, o, p := scheduledCrashAfterPublication(t, j, c, dir, key)
	before := mustRead(t, o.ArchivePath)
	reopened, err := backupschedule.OpenJournal(ctx, dir, c.InstallationID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = RunScheduled(ctx, reopened, 3, scheduleAuthority(c), fixtureKeyResolver(c, key), scheduledClock(c)); !errors.Is(err, backupschedule.ErrJournalConflict) {
		t.Fatal("prepared occurrence retried", err)
	}
	wrong := bytes.Clone(key)
	wrong[0] ^= 1
	if _, err = ReconcileScheduled(ctx, reopened, 3, scheduleAuthority(c), fixtureKeyResolver(c, wrong), scheduledClock(c)); !errors.Is(err, ErrAuthentication) || !errors.Is(err, ErrScheduledReview) {
		t.Fatal("wrong key reconciled", err)
	}
	state := scheduledState(t, reopened)
	if state.Sequence != 4 || state.Current.Status != backupschedule.NeedsReview || state.Current.Reason != backupschedule.VerificationFailed || *state.Current.Receipt != p {
		t.Fatal("review lost prepared evidence")
	}
	if got, err := ReconcileScheduled(ctx, reopened, 4, scheduleAuthority(c), fixtureKeyResolver(c, key), scheduledClock(c)); err != nil || !reflect.DeepEqual(m, got) {
		t.Fatal("exact artifact did not reconcile", err)
	}
	state = scheduledState(t, reopened)
	if state.Sequence != 5 || state.Current != nil || len(state.History) != 1 || *state.History[0].Receipt != p || !bytes.Equal(before, mustRead(t, o.ArchivePath)) {
		t.Fatal("reconciliation changed artifact or proof")
	}
}

func TestScheduledBackupRejectsAuthenticatedSubstitution(t *testing.T) {
	ctx := context.Background()
	f, j, c, dir := scheduledFixture(t, backupschedule.Catalog, false)
	key := syntheticBackupKey()
	_, o, _ := scheduledCrashAfterPublication(t, j, c, dir, key)
	var plain bytes.Buffer
	if _, err := readEnvelopeFile(ctx, o.ArchivePath, &plain, key); err != nil {
		t.Fatal(err)
	}
	// Same exact inner ZIP/manifest, different envelope salt/ciphertext.
	// Both are valid encrypted archives. Only the prepared bytes can reconcile.
	original := filepath.Join(f.root, "preserved-original.vodenc")
	if err := os.Rename(o.ArchivePath, original); err != nil {
		t.Fatal(err)
	}
	substitute := envelopeFixture(t, plain.Bytes(), key)
	mustWrite(t, o.ArchivePath, substitute)
	if _, err := VerifyEncrypted(ctx, o.ArchivePath, key); err != nil {
		t.Fatal("substitute fixture invalid", err)
	}
	if _, err := ReconcileScheduled(ctx, j, 3, scheduleAuthority(c), fixtureKeyResolver(c, key), scheduledClock(c)); !errors.Is(err, ErrIntegrity) || !errors.Is(err, ErrScheduledReview) {
		t.Fatal("substitution accepted", err)
	}
	state := scheduledState(t, j)
	if state.Sequence != 4 || state.Current.Status != backupschedule.NeedsReview || state.Current.Reason != backupschedule.ProofMismatch || !bytes.Equal(substitute, mustRead(t, o.ArchivePath)) {
		t.Fatal("substitute altered or adopted")
	}
	// Preserve both files. Explicitly return the exact prepared archive and
	// prove that no new backup is created by reconciliation.
	if err := os.Rename(o.ArchivePath, filepath.Join(f.root, "preserved-substitute.vodenc")); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(original, o.ArchivePath); err != nil {
		t.Fatal(err)
	}
	if _, err := ReconcileScheduled(ctx, j, 4, scheduleAuthority(c), fixtureKeyResolver(c, key), scheduledClock(c)); err != nil {
		t.Fatal("exact original did not reconcile", err)
	}
}

func TestScheduledBackupPrepareFailureCannotPublish(t *testing.T) {
	for _, landed := range []bool{false, true} {
		t.Run(map[bool]string{false: "before_receipt", true: "after_receipt"}[landed], func(t *testing.T) {
			ctx := context.Background()
			_, j, c, _ := scheduledFixture(t, backupschedule.Catalog, false)
			key := syntheticBackupKey()
			var o backupschedule.Occurrence
			if err := j.WithSession(ctx, func(s *backupschedule.Session) error {
				state, err := s.Begin(ctx, 1, c.NextDueUTC)
				if err != nil {
					return err
				}
				o = state.Current.Occurrence
				schedule := &scheduledBackup{occurrence: o, sourceDir: c.SourceDir, prepare: func(ctx context.Context, p scheduledReceipt) error {
					if landed {
						if _, err := s.Prepare(ctx, 2, o.ID, p, c.NextDueUTC); err != nil {
							return err
						}
					}
					return backupschedule.ErrJournalUncertain
				}}
				_, err = backupEncryptedWithSchedule(ctx, c.SourceDir, o.ArchivePath, key, false, schedule)
				if !errors.Is(err, backupschedule.ErrJournalUncertain) {
					t.Fatal("prepare fault not surfaced", err)
				}
				assertEncryptedMissing(t, o.ArchivePath)
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			state := scheduledState(t, j)
			if _, err := ReconcileScheduled(ctx, j, state.Sequence, scheduleAuthority(c), fixtureKeyResolver(c, key), scheduledClock(c)); !errors.Is(err, ErrScheduledReview) {
				t.Fatal("missing artifact reconciled", err)
			}
			state = scheduledState(t, j)
			want := backupschedule.MissingReceipt
			if landed {
				want = backupschedule.MissingArchive
			}
			if state.Current.Status != backupschedule.NeedsReview || state.Current.Reason != want {
				t.Fatal("wrong uncertainty state")
			}
			if _, err := RunScheduled(ctx, j, state.Sequence, scheduleAuthority(c), fixtureKeyResolver(c, key), scheduledClock(c)); !errors.Is(err, backupschedule.ErrJournalConflict) {
				t.Fatal("uncertain run retried", err)
			}
			assertEncryptedMissing(t, o.ArchivePath)
		})
	}
}

func TestScheduledBackupWrongSnapshotIdentityAndUnprovenArchive(t *testing.T) {
	ctx := context.Background()
	f, j, c, _ := scheduledFixture(t, backupschedule.Full, true)
	key := syntheticBackupKey()
	if _, err := RunScheduled(ctx, j, 1, scheduleAuthority(c), fixtureKeyResolver(c, key), scheduledClock(c)); !errors.Is(err, ErrSourceIdentity) || !errors.Is(err, ErrScheduledReview) {
		t.Fatal("wrong snapshot identity accepted", err)
	}
	state := scheduledState(t, j)
	if state.Sequence != 2 || state.Current.Status != backupschedule.Running || state.Current.Receipt != nil {
		t.Fatal("wrong source acquired receipt")
	}
	o := state.Current.Occurrence
	assertEncryptedMissing(t, o.ArchivePath)
	// A legitimate legacy encrypted archive at exactly that path still does
	// not prove the scheduled occurrence. Never adopt it by name/manifest.
	if _, err := BackupEncrypted(ctx, f.data, o.ArchivePath, key); err != nil {
		t.Fatal(err)
	}
	before := mustRead(t, o.ArchivePath)
	if _, err := ReconcileScheduled(ctx, j, 2, scheduleAuthority(c), fixtureKeyResolver(c, key), scheduledClock(c)); !errors.Is(err, ErrScheduledReview) {
		t.Fatal("unproven archive adopted", err)
	}
	state = scheduledState(t, j)
	if state.Current.Reason != backupschedule.MissingReceipt || state.Current.Receipt != nil || len(state.History) != 0 || !bytes.Equal(before, mustRead(t, o.ArchivePath)) {
		t.Fatal("unproven archive changed")
	}
	if _, err := RunScheduled(ctx, j, state.Sequence, scheduleAuthority(c), fixtureKeyResolver(c, key), scheduledClock(c)); !errors.Is(err, backupschedule.ErrJournalConflict) {
		t.Fatal("uncertain run retried", err)
	}
}

func TestScheduledBackupCancelAfterPrepareAndNoOverwrite(t *testing.T) {
	for _, mode := range []string{"cancel", "destination_appears", "staged_tamper"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			_, j, c, _ := scheduledFixture(t, backupschedule.Catalog, false)
			key := syntheticBackupKey()
			var o backupschedule.Occurrence
			marker := []byte("unrelated synthetic file")
			if err := j.WithSession(ctx, func(s *backupschedule.Session) error {
				state, err := s.Begin(ctx, 1, c.NextDueUTC)
				if err != nil {
					return err
				}
				o = state.Current.Occurrence
				schedule := &scheduledBackup{occurrence: o, sourceDir: c.SourceDir, prepare: func(ctx context.Context, p scheduledReceipt) error {
					if _, err := s.Prepare(ctx, 2, o.ID, p, c.NextDueUTC); err != nil {
						return err
					}
					if mode == "cancel" {
						cancel()
					} else if mode == "destination_appears" {
						mustWrite(t, o.ArchivePath, marker)
					} else {
						// Change a byte in the exact synthetic stage, preserving
						// its identity and length, after the receipt is durable.
						parts, e := filepath.Glob(filepath.Join(c.DestinationDir, ".vod-encrypted-backup-*.part"))
						if e != nil || len(parts) != 1 {
							t.Fatal("expected one stage", e)
						}
						f, e := os.OpenFile(parts[0], os.O_RDWR, 0600)
						if e != nil {
							t.Fatal(e)
						}
						var b [1]byte
						if _, e = f.ReadAt(b[:], envelopeHeader); e != nil {
							f.Close()
							t.Fatal(e)
						}
						b[0] ^= 1
						if _, e = f.WriteAt(b[:], envelopeHeader); e != nil {
							f.Close()
							t.Fatal(e)
						}
						if e = f.Close(); e != nil {
							t.Fatal(e)
						}
					}
					return nil
				}}
				_, err = backupEncryptedWithSchedule(ctx, c.SourceDir, o.ArchivePath, key, false, schedule)
				want := ErrExists
				if mode == "cancel" {
					want = context.Canceled
				} else if mode == "staged_tamper" {
					want = ErrIntegrity
				}
				if !errors.Is(err, want) {
					t.Fatal("publication failure not surfaced", err)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			state := scheduledState(t, j)
			if state.Current.Status != backupschedule.Prepared {
				t.Fatal("prepared proof lost")
			}
			if mode != "destination_appears" {
				assertEncryptedMissing(t, o.ArchivePath)
			} else {
				if !bytes.Equal(marker, mustRead(t, o.ArchivePath)) {
					t.Fatal("existing destination overwritten")
				}
			}
		})
	}
}

func TestScheduledRunClockRegressionAfterPublication(t *testing.T) {
	ctx := context.Background()
	_, j, c, _ := scheduledFixture(t, backupschedule.Catalog, false)
	key := syntheticBackupKey()
	calls := 0
	clock := func() time.Time {
		calls++
		if calls == 3 {
			if l, err := instance.Acquire(c.SourceDir); !errors.Is(err, instance.ErrLocked) {
				if l != nil {
					l.Close()
				}
				t.Fatalf("source lock released before journal completion: %v", err)
			}
			return c.NextDueUTC.Add(-time.Second)
		}
		return c.NextDueUTC
	}
	if _, err := RunScheduled(ctx, j, 1, scheduleAuthority(c), fixtureKeyResolver(c, key), clock); !errors.Is(err, ErrScheduledReview) || !errors.Is(err, backupschedule.ErrJournalConflict) {
		t.Fatal("clock regression acknowledged completion", err)
	}
	state := scheduledState(t, j)
	if calls != 3 || state.Sequence != 3 || state.Current.Status != backupschedule.Prepared || state.Current.Receipt == nil {
		t.Fatal("completion uncertainty lost receipt")
	}
	before := mustRead(t, state.Current.Occurrence.ArchivePath)
	if _, err := ReconcileScheduled(ctx, j, 3, scheduleAuthority(c), fixtureKeyResolver(c, key), scheduledClock(c)); err != nil {
		t.Fatal(err)
	}
	state = scheduledState(t, j)
	if len(state.History) != 1 || state.Current != nil || !bytes.Equal(before, mustRead(t, state.History[0].Occurrence.ArchivePath)) {
		t.Fatal("reconciliation changed publication")
	}
}

func TestScheduledProofRejectsLinkAndTruncation(t *testing.T) {
	ctx := context.Background()
	f, j, c, dir := scheduledFixture(t, backupschedule.Catalog, false)
	key := syntheticBackupKey()
	_, o, p := scheduledCrashAfterPublication(t, j, c, dir, key)
	alias := filepath.Join(f.root, "archive-link.vodenc")
	if err := os.Link(o.ArchivePath, alias); err != nil {
		t.Fatal(err)
	}
	if _, _, err := verifyScheduledFinal(ctx, o, p, key); err == nil {
		t.Fatal("hardlinked archive accepted")
	}
	if _, _, _, err := readCiphertextProof(ctx, alias, io.Discard, key); err == nil {
		t.Fatal("aliased ciphertext proof accepted")
	}
	// An independent synthetic truncated fixture fails authenticated parsing.
	truncated := filepath.Join(f.root, "truncated.vodenc")
	raw := mustRead(t, alias)
	mustWrite(t, truncated, raw[:len(raw)-1])
	if _, _, _, err := readCiphertextProof(ctx, truncated, io.Discard, key); err == nil {
		t.Fatal("truncated ciphertext accepted")
	}
}
