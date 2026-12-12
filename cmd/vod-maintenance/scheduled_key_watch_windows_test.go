//go:build windows

package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/backup"
	"github.com/whiteexcellent/vod-automation/internal/backupschedule"
)

func TestCLIScheduledProtectedWatchReloadsKeyAndStopsOnLoss(t *testing.T) {
	f, a := committedScheduledFixture(t)
	initCommitted(t, f, a)
	dir := filepath.Join(f.root, "watch-protected-key")
	key := encryptedCLIPipe(t, []byte(fixtureCLIKey))
	_, err := invokeCommitted(t, f, a, "backup-schedule-key-provision", key, f.now,
		"--expected-sequence", "1", "--protected-key-dir", dir, "--key-stdin", "--confirm-recoverable-key", "--confirm")
	key.Close()
	if err != nil {
		t.Fatal(err)
	}
	now, calls := f.now, 0
	clock := func() time.Time {
		calls++
		now = now.Add(time.Minute)
		// First plan/admission/prepare/complete are four observations.
		// Simulate loss before the next due run in this scratch fixture.
		if calls == 5 {
			if err := os.Remove(filepath.Join(dir, "backup-key.dpapi")); err != nil {
				t.Fatal(err)
			}
		}
		if calls > 6 {
			t.Fatal("failed protected lookup was silently retried")
		}
		return now
	}
	args := append(append([]string{}, a...), "--expected-sequence", "1", "--protected-key-dir", dir,
		"--max-runtime", "30s", "--max-runs", "2", "--confirm")
	var out bytes.Buffer
	err = runScheduledCLIWithClock(context.Background(), "backup-schedule-watch", args, nil, &out, clock)
	if !errors.Is(err, backup.ErrScheduledKeyUnavailable) || out.Len() != 0 || calls != 6 {
		t.Fatal("watch retained a stale key or reported unverified success", calls, err)
	}
	state := committedState(t, f, a)
	if state.Sequence != 4 || state.Current != nil || len(state.History) != 1 || state.History[0].Status != backupschedule.Verified {
		t.Fatal("key loss consumed or retried an occurrence")
	}
}
