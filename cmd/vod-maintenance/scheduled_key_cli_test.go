package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/backup"
	"github.com/whiteexcellent/vod-automation/internal/backupkey"
	"github.com/whiteexcellent/vod-automation/internal/backupschedule"
	"github.com/whiteexcellent/vod-automation/internal/jobs"
)

func committedScheduledFixture(t *testing.T) (scheduledCLIFixture, []string) {
	t.Helper()
	f := newScheduledCLIFixture(t)
	ctx := context.Background()
	in := encryptedCLIPipe(t, []byte(fixtureCLIKey))
	defer in.Close()
	var out bytes.Buffer
	err := runWithInput(ctx, []string{"backup-schedule-key-reference", "--installation-id", "fixture-local-installation",
		"--data-id", f.dataID, "--key-stdin", "--confirm-recoverable-key"}, in, &out, io.Discard)
	var report struct {
		KeyRef string `json:"key_ref"`
	}
	if err != nil || json.Unmarshal(out.Bytes(), &report) != nil || bytes.Contains(out.Bytes(), []byte(fixtureCLIKey)) ||
		!backupkey.MatchesReference("fixture-local-installation", f.dataID, report.KeyRef, []byte(fixtureCLIKey)) {
		t.Fatal("reference dispatch failed or key leaked", err)
	}
	a := f.authority()
	a[len(a)-1] = report.KeyRef
	return f, a
}

func invokeCommitted(t *testing.T, f scheduledCLIFixture, a []string, cmd string, key io.Reader, now time.Time, opts ...string) ([]byte, error) {
	t.Helper()
	return scheduledCLIInvoke(t, context.Background(), cmd, append(append([]string{}, a...), opts...), key, now)
}

func initCommitted(t *testing.T, f scheduledCLIFixture, a []string) {
	t.Helper()
	raw, err := invokeCommitted(t, f, a, "backup-schedule-init", nil, f.now,
		"--enabled=true", "--interval", "1m", "--next-due-utc", f.now.Format(time.RFC3339), "--max-verified", "1", "--confirm")
	if s := decodeScheduledState(t, raw, err); s.Sequence != 1 {
		t.Fatal(s)
	}
}

func committedState(t *testing.T, f scheduledCLIFixture, a []string) backupschedule.JournalState {
	t.Helper()
	raw, err := invokeCommitted(t, f, a, "backup-schedule-status", nil, f.now)
	return decodeScheduledState(t, raw, err)
}

func TestCLIScheduledCommittedReferenceRejectsWrongRawKeyBeforeAdmission(t *testing.T) {
	f, a := committedScheduledFixture(t)
	initCommitted(t, f, a)
	key := encryptedCLIPipe(t, bytes.Repeat([]byte{0x42}, 32))
	defer key.Close()
	_, err := invokeCommitted(t, f, a, "backup-schedule-run", key, f.now,
		"--expected-sequence", "1", "--key-stdin", "--confirm")
	if !errors.Is(err, backup.ErrScheduledKeyUnavailable) {
		t.Fatal("wrong key admitted under committed reference", err)
	}
	if s := committedState(t, f, a); s.Sequence != 1 || s.Current != nil {
		t.Fatal("wrong key consumed occurrence")
	}
}

func TestCLIScheduledProtectedKeyLifecycle(t *testing.T) {
	f, a := committedScheduledFixture(t)
	initCommitted(t, f, a)
	dir := filepath.Join(f.root, "protected-key")
	opts := []string{"--expected-sequence", "1", "--protected-key-dir", dir}
	raw, err := invokeCommitted(t, f, a, "backup-schedule-key-status", nil, f.now, opts...)
	var report scheduledKeyReport
	if err != nil || json.Unmarshal(raw, &report) != nil || report.Available || report.InstalledScheduler ||
		report.NativeProviderSupported != backupkey.Supported() || report.InstallationAuthority != "independent_operator_supplied" {
		t.Fatal("incorrect unprovisioned capability", report, err)
	}
	if !backupkey.Supported() {
		_, err = invokeCommitted(t, f, a, "backup-schedule-key-provision", nil, f.now, append(opts, "--key-stdin", "--confirm-recoverable-key", "--confirm")...)
		if !errors.Is(err, backupkey.ErrUnsupported) {
			t.Fatal("unsupported platform accepted provision", err)
		}
		encryptedCLIMissing(t, dir)
		return
	}
	if _, err = invokeCommitted(t, f, a, "backup-schedule-key-provision", nil, f.now, append(opts, "--key-stdin", "--confirm")...); !errors.Is(err, errScheduledArgs) {
		t.Fatal("provision without recovery consent accepted", err)
	}
	badAuthority := append([]string{}, a...)
	badAuthority[5] = strings.Repeat("b", 32) // data ID
	_, err = invokeCommitted(t, f, badAuthority, "backup-schedule-key-provision", nil, f.now,
		append(opts, "--key-stdin", "--confirm-recoverable-key", "--confirm")...)
	if !errors.Is(err, backup.ErrScheduledAuthority) {
		t.Fatal("mismatched authority attempted provision", err)
	}
	encryptedCLIMissing(t, dir)
	key := encryptedCLIPipe(t, []byte(fixtureCLIKey))
	_, err = invokeCommitted(t, f, a, "backup-schedule-key-provision", key, f.now,
		append(opts, "--key-stdin", "--confirm-recoverable-key", "--confirm")...)
	key.Close()
	if err != nil {
		t.Fatal(err)
	}
	if s := committedState(t, f, a); s.Sequence != 1 {
		t.Fatal("provision changed journal sequence")
	}
	raw, err = invokeCommitted(t, f, a, "backup-schedule-key-status", nil, f.now, opts...)
	if err != nil || json.Unmarshal(raw, &report) != nil || !report.Available || report.InstalledScheduler {
		t.Fatal("protected key unavailable or scheduler incorrectly enabled", err)
	}
	if _, err = invokeCommitted(t, f, a, "backup-schedule-run", nil, f.now, append(opts, "--confirm", "--key-stdin")...); !errors.Is(err, errScheduledArgs) {
		t.Fatal("multiple key sources accepted", err)
	}
	_, err = invokeCommitted(t, f, a, "backup-schedule-run", nil, f.now, append(opts, "--confirm")...)
	if err != nil {
		t.Fatal(err)
	}
	state := committedState(t, f, a)
	if state.Sequence != 4 || len(state.History) != 1 || state.History[0].Status != backupschedule.Verified {
		t.Fatal(state)
	}
	// A missing protected key must stop the next due run even when a pipe
	// happens to be available. There is no automatic alternate resolver.
	if err = os.Remove(filepath.Join(dir, backupschedule.ProtectedKeyRecordName())); err != nil {
		t.Fatal(err)
	}
	key = encryptedCLIPipe(t, []byte(fixtureCLIKey))
	_, err = invokeCommitted(t, f, a, "backup-schedule-run", key, f.now.Add(time.Minute),
		"--expected-sequence", "4", "--protected-key-dir", dir, "--confirm")
	key.Close()
	if !errors.Is(err, backup.ErrScheduledKeyUnavailable) {
		t.Fatal("missing native key fell back or admitted occurrence", err)
	}
	if s := committedState(t, f, a); s.Sequence != 4 || s.Current != nil || len(s.History) != 1 {
		t.Fatal("failed key lookup altered schedule")
	}
	// Explicit independent recovery key remains sufficient to restore the
	// already verified archive, without the original DPAPI record/account.
	restore := filepath.Join(f.root, "restore")
	if _, err = backup.RestoreEncrypted(context.Background(), state.History[0].Occurrence.ArchivePath, restore, []byte(fixtureCLIKey)); err != nil {
		t.Fatal(err)
	}
	encryptedCLIMissing(t, filepath.Join(restore, backupschedule.ProtectedKeyRecordName()))
	s, err := jobs.Open(context.Background(), filepath.Join(restore, "studio.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	id, err := s.DataID(context.Background())
	closeErr := s.Close()
	if err != nil || closeErr != nil || id == f.dataID {
		t.Fatal("restored source did not obtain independent data identity", err, closeErr)
	}
	key = encryptedCLIPipe(t, []byte(fixtureCLIKey))
	_, err = invokeCommitted(t, f, a, "backup-schedule-run", key, f.now.Add(time.Minute),
		"--expected-sequence", "4", "--key-stdin", "--confirm")
	key.Close()
	if err != nil {
		t.Fatal("explicit same-key recovery failed", err)
	}
	if s := committedState(t, f, a); s.Sequence != 7 || len(s.History) != 2 {
		t.Fatal("recovered exact key did not advance one due occurrence")
	}
}
