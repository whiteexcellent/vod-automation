//go:build windows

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
	"github.com/whiteexcellent/vod-automation/internal/backupschedule"
)

func TestCLIInstalledBackupNativeLifecycle(t *testing.T) {
	f, a := committedScheduledFixture(t)
	initCommitted(t, f, a)
	ctx := context.Background()
	keyDir := filepath.Join(f.root, "installed-key")
	bindingDir := filepath.Join(f.root, "installed-binding")
	installDir := filepath.Join(f.root, "installed-binaries")
	if err := os.Mkdir(installDir, 0700); err != nil {
		t.Fatal(err)
	}
	key := encryptedCLIPipe(t, []byte(fixtureCLIKey))
	_, err := invokeCommitted(t, f, a, "backup-schedule-key-provision", key, f.now,
		"--expected-sequence", "1", "--protected-key-dir", keyDir, "--key-stdin", "--confirm-recoverable-key", "--confirm")
	key.Close()
	if err != nil {
		t.Fatal(err)
	}
	arm := append(append([]string{}, a...), "--binding-dir", bindingDir, "--protected-key-dir", keyDir, "--expected-sequence", "1")
	// The installed interface deliberately has no key pipe or policy flags.
	target := []string{"--binding-dir", bindingDir, "--installation-id", "fixture-local-installation", "--data-dir", f.data}
	now := f.now
	invoke := func(cmd string, args ...string) (backup.InstalledBackupReport, error) {
		var out bytes.Buffer
		err := runInstalledBackupCLIAt(ctx, cmd, args, &out, installDir, func() time.Time { return now })
		if bytes.Contains(out.Bytes(), []byte(fixtureCLIKey)) {
			t.Fatal("key leaked")
		}
		var r backup.InstalledBackupReport
		if out.Len() != 0 && json.Unmarshal(out.Bytes(), &r) != nil {
			t.Fatal("bad report", out.String())
		}
		return r, err
	}
	if _, err := invoke("backup-installed-arm", arm...); !errors.Is(err, errScheduledArgs) {
		t.Fatal("arm without consent", err)
	}
	encryptedCLIMissing(t, bindingDir)
	if r, err := invoke("backup-installed-arm", append(arm, "--confirm")...); err != nil || r.Status != "armed" {
		t.Fatal(r, err)
	}
	if _, err := invoke("backup-installed-tick", append(append([]string{}, target...), "--confirm", "--key-stdin")...); !errors.Is(err, errScheduledArgs) {
		t.Fatal("installed tick accepted pipe", err)
	}
	tick := append(append([]string{}, target...), "--confirm")
	if r, err := invoke("backup-installed-tick", tick...); err != nil || r.Status != "verified" || r.JournalSequence != 4 {
		t.Fatal(r, err)
	}
	if r, err := invoke("backup-installed-status", target...); err != nil || r.Status != "armed" {
		t.Fatal(r, err)
	}
	if err := os.Remove(filepath.Join(keyDir, backupschedule.ProtectedKeyRecordName())); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Minute)
	if r, err := invoke("backup-installed-tick", tick...); !errors.Is(err, backup.ErrScheduledKeyUnavailable) || r.Status != "needs_review" {
		t.Fatal(r, err)
	}
	if r, err := invoke("backup-installed-tick", tick...); !errors.Is(err, backupschedule.ErrInstalledReview) || r.Status != "needs_review" {
		t.Fatal(r, err)
	}
	if s := committedState(t, f, a); s.Sequence != 4 || len(s.History) != 1 || s.Current != nil {
		t.Fatal("replay or key loss changed schedule")
	}
	var out bytes.Buffer
	if err := runWithInput(ctx, []string{"backup-installed-tick", "--help"}, nil, &out, io.Discard); err != nil || !strings.Contains(out.String(), "backup-installed-arm") {
		t.Fatal("dispatch missing", err)
	}
}
