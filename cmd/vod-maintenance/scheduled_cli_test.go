package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/backup"
	"github.com/whiteexcellent/vod-automation/internal/backupschedule"
	"github.com/whiteexcellent/vod-automation/internal/instance"
	"github.com/whiteexcellent/vod-automation/internal/jobs"
)

type scheduledCLIFixture struct {
	root, journal, data, dest string
	dataID                    string
	now                       time.Time
}

func newScheduledCLIFixture(t *testing.T) scheduledCLIFixture {
	t.Helper()
	root, data, _, _ := encryptedCLIFixture(t)
	s, err := jobs.Open(context.Background(), filepath.Join(data, "studio.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	id, err := s.DataID(context.Background())
	closeErr := s.Close()
	if err != nil || closeErr != nil {
		t.Fatal(err, closeErr)
	}
	dest := filepath.Join(root, "archives")
	if err = os.Mkdir(dest, 0700); err != nil {
		t.Fatal(err)
	}
	return scheduledCLIFixture{root: root, journal: filepath.Join(root, "schedule"), data: data,
		dest: dest, dataID: id, now: time.Now().UTC().Truncate(time.Second)}
}

func (f scheduledCLIFixture) authority() []string {
	return []string{"--journal-dir", f.journal, "--installation-id", "fixture-local-installation",
		"--data-id", f.dataID, "--revision", "1", "--data-dir", f.data, "--destination-dir", f.dest,
		"--mode", "catalog", "--key-ref", "fixture-recoverable-key-reference"}
}

func (f scheduledCLIFixture) invoke(t *testing.T, ctx context.Context, cmd string, in io.Reader, now time.Time, options ...string) ([]byte, error) {
	t.Helper()
	return scheduledCLIInvoke(t, ctx, cmd, append(f.authority(), options...), in, now)
}

func scheduledCLIInvoke(t *testing.T, ctx context.Context, cmd string, args []string, in io.Reader, now time.Time) ([]byte, error) {
	t.Helper()
	var out bytes.Buffer
	err := runScheduledCLIWithClock(ctx, cmd, args, in, &out, func() time.Time { return now })
	if bytes.Contains(out.Bytes(), []byte(fixtureCLIKey)) || err != nil && strings.Contains(err.Error(), fixtureCLIKey) {
		t.Fatal("key leaked")
	}
	if err != nil && out.Len() != 0 {
		t.Fatal("failed command emitted success data", err)
	}
	return out.Bytes(), err
}

func (f scheduledCLIFixture) initialize(t *testing.T, enabled string, due time.Time) backupschedule.JournalState {
	t.Helper()
	out, err := f.invoke(t, context.Background(), "backup-schedule-init", nil, f.now,
		"--enabled="+enabled, "--interval", "1m", "--next-due-utc", due.Format(time.RFC3339), "--max-verified", "1", "--confirm")
	return decodeScheduledState(t, out, err)
}

func decodeScheduledState(t *testing.T, raw []byte, err error) backupschedule.JournalState {
	t.Helper()
	var state backupschedule.JournalState
	if err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(raw, &state); err != nil {
		t.Fatal(err)
	}
	return state
}

func (f scheduledCLIFixture) status(t *testing.T) backupschedule.JournalState {
	t.Helper()
	out, err := f.invoke(t, context.Background(), "backup-schedule-status", nil, f.now)
	return decodeScheduledState(t, out, err)
}

func TestCLIScheduledOfflineAdmissionReopenRestoreRetention(t *testing.T) {
	ctx := context.Background()
	f := newScheduledCLIFixture(t)
	due := f.now.Add(time.Minute)
	initial := f.initialize(t, "true", due)
	if initial.Sequence != 1 || !initial.Config.Enabled || !initial.Config.NextDueUTC.Equal(due) {
		t.Fatal(initial)
	}
	// The CLI is wired through the real command dispatcher.
	var status bytes.Buffer
	if err := runWithInput(ctx, append([]string{"backup-schedule-status"}, f.authority()...), nil, &status, io.Discard); err != nil {
		t.Fatal(err)
	}
	if got := decodeScheduledState(t, status.Bytes(), nil); !reflect.DeepEqual(initial, got) {
		t.Fatal("public dispatch returned different status")
	}
	runOpts := []string{"--expected-sequence", "1", "--key-stdin", "--confirm"}
	if _, err := f.invoke(t, ctx, "backup-schedule-run", nil, f.now, runOpts...); !errors.Is(err, backupschedule.ErrNotDue) {
		t.Fatal("not due should not read key or admit", err)
	}
	bad := f
	bad.dataID = strings.Repeat("f", 32)
	if _, err := bad.invoke(t, ctx, "backup-schedule-run", nil, due, runOpts...); !errors.Is(err, backup.ErrScheduledAuthority) {
		t.Fatal("mismatched authority accepted", err)
	}
	lock, err := instance.Acquire(f.data)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.invoke(t, ctx, "backup-schedule-run", nil, due, runOpts...)
	lock.Close()
	if !errors.Is(err, instance.ErrLocked) {
		t.Fatal("busy source not rejected before key", err)
	}
	short := encryptedCLIPipe(t, []byte("short"))
	_, err = f.invoke(t, ctx, "backup-schedule-run", short, due, runOpts...)
	short.Close()
	if !errors.Is(err, backup.ErrScheduledKeyUnavailable) {
		t.Fatal("malformed key accepted", err)
	}
	if got := f.status(t); !reflect.DeepEqual(initial, got) {
		t.Fatal("denied operations changed schedule")
	}
	key := encryptedCLIPipe(t, []byte(fixtureCLIKey))
	_, err = f.invoke(t, ctx, "backup-schedule-run", key, due, runOpts...)
	key.Close()
	if err != nil {
		t.Fatal(err)
	}
	first := f.status(t)
	if first.Sequence != 4 || first.Current != nil || len(first.History) != 1 || first.History[0].Status != backupschedule.Verified {
		t.Fatal(first)
	}
	archive := first.History[0].Occurrence.ArchivePath
	restore := filepath.Join(f.root, "restore")
	key = encryptedCLIPipe(t, []byte(fixtureCLIKey))
	var restored bytes.Buffer
	err = runWithInput(ctx, []string{"restore-encrypted", "--archive", archive, "--data-dir", restore, "--key-stdin"}, key, &restored, io.Discard)
	key.Close()
	if err != nil {
		t.Fatal(err)
	}
	s, err := jobs.Open(ctx, filepath.Join(restore, "studio.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	id, err := s.DataID(ctx)
	closeErr := s.Close()
	if err != nil || closeErr != nil || id == f.dataID {
		t.Fatal("restore did not produce separate identity", err, closeErr)
	}
	if _, err = f.invoke(t, ctx, "backup-schedule-run", nil, due, runOpts...); !errors.Is(err, backupschedule.ErrJournalConflict) {
		t.Fatal("stale sequence admitted", err)
	}
	if _, err = f.invoke(t, ctx, "backup-schedule-run", nil, due, "--expected-sequence", "4", "--key-stdin", "--confirm"); !errors.Is(err, backupschedule.ErrNotDue) {
		t.Fatal("same occurrence admitted again", err)
	}
	key = encryptedCLIPipe(t, []byte(fixtureCLIKey))
	_, err = f.invoke(t, ctx, "backup-schedule-run", key, due.Add(time.Minute), "--expected-sequence", "4", "--key-stdin", "--confirm")
	key.Close()
	if err != nil {
		t.Fatal(err)
	}
	unknown := filepath.Join(f.dest, "unrelated.vodenc")
	if err = os.WriteFile(unknown, []byte("unrelated synthetic data"), 0600); err != nil {
		t.Fatal(err)
	}
	second := f.status(t)
	raw, err := f.invoke(t, ctx, "backup-schedule-retention", nil, due.Add(time.Minute), "--expected-sequence", "7")
	var advice scheduledRetentionReport
	if err != nil || json.Unmarshal(raw, &advice) != nil || !advice.AdvisoryOnly || advice.Reverified ||
		len(advice.Candidates) != 1 || advice.Candidates[0].ID != first.History[0].Occurrence.ID {
		t.Fatal("unexpected retention advice", advice, err)
	}
	for _, p := range []string{archive, second.History[1].Occurrence.ArchivePath, unknown} {
		if _, err = os.Stat(p); err != nil {
			t.Fatal("retention deleted a file", err)
		}
	}
	// Disabling is a separately confirmed CAS revision; old authority cannot
	// be reused and the new revision cannot admit a due occurrence.
	raw, err = f.invoke(t, ctx, "backup-schedule-configure", nil, due.Add(time.Minute),
		"--expected-sequence", "7", "--enabled=false", "--interval", "1m",
		"--next-due-utc", due.Add(2*time.Minute).Format(time.RFC3339), "--max-verified", "1", "--confirm")
	disabled := decodeScheduledState(t, raw, err)
	if disabled.Sequence != 8 || disabled.Config.Enabled || disabled.Config.Revision != 2 {
		t.Fatal(disabled)
	}
	if _, err = f.invoke(t, ctx, "backup-schedule-status", nil, due); !errors.Is(err, backup.ErrScheduledAuthority) {
		t.Fatal("stale authority survived configure", err)
	}
	newAuthority := f.authority()
	newAuthority[7] = "2" // revision
	if _, err = scheduledCLIInvoke(t, ctx, "backup-schedule-run", append(newAuthority, "--expected-sequence", "8", "--key-stdin", "--confirm"), nil, due.Add(3*time.Minute)); !errors.Is(err, backupschedule.ErrNotDue) {
		t.Fatal("disabled schedule admitted", err)
	}
}

func TestCLIScheduledPublishedButUnacknowledgedReconciliation(t *testing.T) {
	ctx := context.Background()
	f := newScheduledCLIFixture(t)
	initial := f.initialize(t, "true", f.now)
	if initial.Sequence != 1 {
		t.Fatal(initial)
	}
	key := encryptedCLIPipe(t, []byte(fixtureCLIKey))
	_, err := f.invoke(t, ctx, "backup-schedule-run", key, f.now, "--expected-sequence", "1", "--key-stdin", "--confirm")
	key.Close()
	if err != nil {
		t.Fatal(err)
	}
	done := f.status(t)
	r := done.History[0]
	before, err := os.ReadFile(r.Occurrence.ArchivePath)
	if err != nil {
		t.Fatal(err)
	}
	// Only in this isolated fixture: remove the final acknowledgement record
	// to reproduce a process loss after the no-replace archive publication.
	// The original prepared record and exact final artifact remain intact.
	if err = os.Remove(filepath.Join(f.journal, "record-000004.json")); err != nil {
		t.Fatal(err)
	}
	pending := f.status(t)
	if pending.Sequence != 3 || pending.Current.Status != backupschedule.Prepared {
		t.Fatal(pending)
	}
	if _, err = f.invoke(t, ctx, "backup-schedule-run", nil, f.now, "--expected-sequence", "3", "--key-stdin", "--confirm"); !errors.Is(err, backupschedule.ErrJournalConflict) {
		t.Fatal("prepared occurrence retried", err)
	}
	if _, err = f.invoke(t, ctx, "backup-schedule-retention", nil, f.now, "--expected-sequence", "3"); !errors.Is(err, backup.ErrScheduledReview) {
		t.Fatal("retention advised during uncertain occurrence", err)
	}
	// Lost source is permitted for exact publication reconciliation.
	if err = os.Rename(f.data, filepath.Join(f.root, "lost-source")); err != nil {
		t.Fatal(err)
	}
	key = encryptedCLIPipe(t, []byte(fixtureCLIKey))
	_, err = f.invoke(t, ctx, "backup-schedule-reconcile", key, f.now, "--expected-sequence", "3", "--key-stdin", "--confirm")
	key.Close()
	if err != nil {
		t.Fatal(err)
	}
	after := f.status(t)
	got, err := os.ReadFile(r.Occurrence.ArchivePath)
	if err != nil || !bytes.Equal(before, got) || after.Sequence != 4 || after.Current != nil ||
		len(after.History) != 1 || !reflect.DeepEqual(after.History[0], r) {
		t.Fatal("reconciliation did not preserve exact publication", err)
	}
}

func TestCLIScheduledReviewAbandonAndCancellation(t *testing.T) {
	ctx := context.Background()
	f := newScheduledCLIFixture(t)
	f.initialize(t, "true", f.now)
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	cancelCtx, cancel := context.WithTimeout(ctx, 60*time.Millisecond)
	defer cancel()
	if _, err = f.invoke(t, cancelCtx, "backup-schedule-run", r, f.now, "--expected-sequence", "1", "--key-stdin", "--confirm"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("cancellation failed", err)
	}
	if state := f.status(t); state.Sequence != 1 || state.Current != nil {
		t.Fatal("canceled admission changed journal")
	}
	j, err := backupschedule.OpenJournal(ctx, f.journal, "fixture-local-installation")
	if err != nil {
		t.Fatal(err)
	}
	var occurrence backupschedule.Occurrence
	err = j.WithSession(ctx, func(s *backupschedule.Session) error {
		state, e := s.Begin(ctx, 1, f.now)
		if e == nil {
			occurrence = state.Current.Occurrence
		}
		return e
	})
	if err != nil {
		t.Fatal(err)
	}
	marker := []byte("unproven archive, preserve for review")
	if err = os.WriteFile(occurrence.ArchivePath, marker, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = f.invoke(t, ctx, "backup-schedule-reconcile", nil, f.now, "--expected-sequence", "2", "--key-stdin", "--confirm"); !errors.Is(err, backup.ErrScheduledReview) {
		t.Fatal("unproven artifact adopted", err)
	}
	state := f.status(t)
	if state.Sequence != 3 || state.Current.Status != backupschedule.NeedsReview || state.Current.Reason != backupschedule.MissingReceipt {
		t.Fatal(state)
	}
	options := []string{"--expected-sequence", "3", "--occurrence-id", occurrence.ID, "--reason", string(backupschedule.MissingReceipt)}
	if _, err = f.invoke(t, ctx, "backup-schedule-abandon", nil, f.now, options...); !errors.Is(err, errScheduledArgs) {
		t.Fatal("unconfirmed abandonment accepted", err)
	}
	if _, err = f.invoke(t, ctx, "backup-schedule-abandon", nil, f.now, append(options, "--confirm")...); err != nil {
		t.Fatal(err)
	}
	after := f.status(t)
	got, err := os.ReadFile(occurrence.ArchivePath)
	if err != nil || !bytes.Equal(got, marker) || after.Sequence != 4 || after.Current != nil ||
		len(after.History) != 1 || after.History[0].Status != backupschedule.Abandoned {
		t.Fatal("abandon removed or adopted artifact", err)
	}
}

func TestCLIScheduledRejectsMalformedArgumentsBeforeEffects(t *testing.T) {
	ctx := context.Background()
	f := newScheduledCLIFixture(t)
	base := f.authority()
	initOpts := []string{"--interval", "1m", "--next-due-utc", f.now.Format(time.RFC3339), "--max-verified", "1"}
	for _, extra := range [][]string{
		{"--confirm"},      // no explicit enabled decision
		{"--enabled=true"}, // no confirm
		{"--enabled=true", "--confirm", "--key", fixtureCLIKey},
		{"--enabled=true", "--confirm", "--revision", "1"},
		{"--enabled=true", "--confirm", "--next-due-utc", f.now.Format(time.RFC3339)},
	} {
		args := append(append(append([]string{}, base...), initOpts...), extra...)
		if _, err := scheduledCLIInvoke(t, ctx, "backup-schedule-init", args, nil, f.now); !errors.Is(err, errScheduledArgs) {
			t.Fatal("malformed arguments accepted", err)
		}
		encryptedCLIMissing(t, f.journal)
	}
}
