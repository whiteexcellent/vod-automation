package core

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/assets"
	"github.com/whiteexcellent/vod-automation/internal/jobs"
)

func TestMediaJobsRejectSameSizeCorruption(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	store, err := jobs.Open(ctx, filepath.Join(dir, "jobs.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	lib, err := assets.Open(filepath.Join(dir, "media"), store, 0, 4*assets.MiB)
	if err != nil {
		t.Fatal(err)
	}
	defer lib.Close()
	original := []byte("original media")
	a, err := lib.Import(ctx, "original.mp4", int64(len(original)), bytes.NewReader(original))
	if err != nil {
		t.Fatal(err)
	}
	path, err := lib.LocalPath(ctx, a.ID)
	if err != nil {
		t.Fatal(err)
	}
	modified := bytes.Repeat([]byte("x"), len(original))
	if err = os.WriteFile(path, modified, 0600); err != nil {
		t.Fatal(err)
	}
	// Deliberately no engine: all jobs must fail before touching FFmpeg.
	m := MediaJobs{Library: lib}
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		kind    string
		payload any
		handler jobs.Handler
	}{
		{"probe", probePayload{AssetID: a.ID}, m.probe},
		{"export", exportPayload{Segments: []segmentPayload{{AssetID: a.ID}}}, m.export},
		{"overlay-source", exportPayload{Segments: []segmentPayload{{AssetID: a.ID}}}, func(c context.Context, j jobs.Job, p func(int) error) jobs.Outcome {
			return m.exportMedia(c, j, exportPayload{Segments: []segmentPayload{{AssetID: a.ID}}}, &overlayPayload{AssetID: a.ID, Channel: "test", Start: start, End: start.Add(time.Second)}, p)
		}},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			raw, e := json.Marshal(tc.payload)
			if e != nil {
				t.Fatal(e)
			}
			id := "0123456789abcdef0123456789abcdef"
			got := tc.handler(ctx, jobs.Job{ID: id, Payload: raw}, func(int) error { return nil })
			if got.State != jobs.Failed || !strings.Contains(got.Message, "asset integrity check failed") {
				t.Fatalf("unexpected result: %+v", got)
			}
			if _, e = os.Stat(filepath.Join(lib.Path, id+".mp4")); !os.IsNotExist(e) {
				t.Fatalf("unexpected export: %v", e)
			}
		})
	}
	got, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(got, modified) {
		t.Fatal("source was modified by a rejected job", err)
	}
}
