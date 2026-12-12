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

func TestCLIScheduledWatchBoundedKeyReuseAndDispatch(t *testing.T) {
	ctx := context.Background()
	f := newScheduledCLIFixture(t)
	f.initialize(t, "true", f.now)
	opts := []string{"--expected-sequence", "1", "--max-runtime", "30s", "--max-runs", "2",
		"--key-stdin", "--retain-key-in-memory", "--confirm"}
	args := append(f.authority(), opts...)
	// Advance the synthetic UTC clock on each observation to admit two
	// distinct due slots without a long real wait. Only one pipe key exists.
	now := f.now
	clock := func() time.Time {
		now = now.Add(time.Minute)
		return now
	}
	in := encryptedCLIPipe(t, []byte(fixtureCLIKey))
	defer in.Close()
	var out bytes.Buffer
	err := runScheduledCLIWithClock(ctx, "backup-schedule-watch", args, in, &out, clock)
	if err != nil {
		t.Fatal(err)
	}
	var result backup.ScheduledWatchResult
	if err = json.Unmarshal(out.Bytes(), &result); err != nil || result.StopReason != "run_limit" ||
		result.Sequence != 7 || len(result.VerifiedIDs) != 2 || result.VerifiedIDs[0] == result.VerifiedIDs[1] ||
		bytes.Contains(out.Bytes(), []byte(fixtureCLIKey)) {
		t.Fatal("watch did not complete two bounded runs", result, err)
	}
	state := f.status(t)
	if state.Sequence != 7 || state.Current != nil || len(state.History) != 2 {
		t.Fatal(state)
	}
	for i, rec := range state.History {
		if rec.Status != backupschedule.Verified || rec.Occurrence.ID != result.VerifiedIDs[i] {
			t.Fatal(rec)
		}
		if _, err := backup.VerifyEncrypted(ctx, rec.Occurrence.ArchivePath, []byte(fixtureCLIKey)); err != nil {
			t.Fatal(err)
		}
	}
	records, err := os.ReadDir(f.journal)
	if err != nil {
		t.Fatal(err)
	}
	for _, record := range records {
		if !strings.HasSuffix(record.Name(), ".json") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(f.journal, record.Name()))
		if err != nil || bytes.Contains(raw, []byte(fixtureCLIKey)) {
			t.Fatal("key persisted in journal", err)
		}
	}
	out.Reset()
	if err := runWithInput(ctx, []string{"backup-schedule-watch", "--help"}, nil, &out, io.Discard); err != nil ||
		!strings.Contains(out.String(), "--retain-key-in-memory") || !strings.Contains(out.String(), "--max-runtime") {
		t.Fatal("watch dispatch/help missing", err)
	}
}

func TestCLIScheduledWatchRequiresExplicitBoundsAndMemoryConsent(t *testing.T) {
	ctx := context.Background()
	f := newScheduledCLIFixture(t)
	f.initialize(t, "true", f.now)
	base := []string{"--expected-sequence", "1", "--key-stdin", "--confirm"}
	for _, extra := range [][]string{
		{"--max-runtime", "1m", "--max-runs", "2"}, // no memory consent
		{"--max-runtime", "1m", "--max-runs", "2", "--retain-key-in-memory=false"},
		{"--max-runtime", "1h1s", "--max-runs", "2", "--retain-key-in-memory"},
		{"--max-runtime", "1m", "--max-runs", "9", "--retain-key-in-memory"},
		{"--max-runtime", "1m", "--retain-key-in-memory"},
		{"--max-runs", "2", "--retain-key-in-memory"},
		{"--max-runtime", "1m", "--max-runs", "2", "--retain-key-in-memory", "--max-runs", "1"},
	} {
		options := append(append([]string{}, base...), extra...)
		if _, err := f.invoke(t, ctx, "backup-schedule-watch", nil, f.now, options...); !errors.Is(err, errScheduledArgs) {
			t.Fatal("unsafe watch arguments accepted", err)
		}
	}
	if state := f.status(t); state.Sequence != 1 || state.Current != nil || len(state.History) != 0 {
		t.Fatal("invalid watch changed schedule")
	}
}
