package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/whiteexcellent/vod-automation/internal/assets"
	"github.com/whiteexcellent/vod-automation/internal/jobs"
	"github.com/whiteexcellent/vod-automation/internal/media"
)

func TestHardwareExportJobSelection(t *testing.T) {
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
	body := []byte("synthetic source bytes; no encoder")
	a, err := lib.Import(ctx, "source.mp4", int64(len(body)), bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	m := MediaJobs{Library: lib}
	for _, tc := range []struct {
		name, mode string
		candidate  media.HardwareEncoder
		valid      bool
	}{
		{"default", "", "", true},
		{"software", "encode", "", true},
		{"nvenc", "encode", media.EncoderNVENC, true},
		{"qsv", "encode", media.EncoderQSV, true},
		{"amf", "encode", media.EncoderAMF, true},
		{"vaapi", "encode", media.EncoderVAAPI, true},
		{"copy", "copy", media.EncoderAMF, false},
		{"auto", "auto", media.EncoderAMF, false},
		{"implicit", "", media.EncoderAMF, false},
		{"arbitrary", "encode", "libx264", false},
		{"injection", "encode", "h264_amf -i other", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := exportPayload{Segments: []segmentPayload{{AssetID: a.ID}}, Mode: tc.mode, HardwareEncoder: tc.candidate}
			raw, err := json.Marshal(p)
			if err != nil {
				t.Fatal(err)
			}
			err = m.Validate(ctx, jobs.Request{Kind: "media_export", Payload: raw})
			if tc.valid && err != nil || !tc.valid && !errors.Is(err, jobs.ErrInvalid) {
				t.Fatalf("validation: %v", err)
			}
			if !tc.valid {
				// Old/persisted jobs can reach a handler directly; the same fence
				// must run before library access or any configured media process.
				out := (MediaJobs{}).export(ctx, jobs.Job{Payload: raw}, func(int) error { return nil })
				if out.State != jobs.Failed {
					t.Fatalf("handler accepted invalid selection: %+v", out)
				}
			}
		})
	}
	// Unknown fields remain rejected; callers cannot supply a probe proof or flags.
	for _, raw := range []string{`{"mode":"encode","hardwareEncoder":"h264_amf"}`, `{"mode":"encode","hardware_encoder":"h264_amf","hardware_probe":{"state":"sample_verified"}}`} {
		if err := m.Validate(ctx, jobs.Request{Kind: "media_export", Payload: json.RawMessage(raw)}); !errors.Is(err, jobs.ErrInvalid) {
			t.Fatalf("unexpected payload accepted: %s (%v)", raw, err)
		}
	}
	path, err := lib.LocalPath(ctx, a.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, body) {
		t.Fatalf("source changed during validation: %v", err)
	}
	if err := lib.VerifyIntegrity(ctx, a.ID); err != nil {
		t.Fatal(err)
	}
	// Valid hardware requests still verify the original digest before reaching
	// the engine. Deliberately omit the engine to prove that ordering.
	if err := os.WriteFile(path, bytes.Repeat([]byte("x"), len(body)), 0600); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(exportPayload{Segments: []segmentPayload{{AssetID: a.ID}}, Mode: "encode", HardwareEncoder: media.EncoderAMF})
	if err != nil {
		t.Fatal(err)
	}
	id := "0123456789abcdef0123456789abcdef"
	out := m.export(ctx, jobs.Job{ID: id, Payload: raw}, func(int) error { return nil })
	if out.State != jobs.Failed || out.Message != "asset integrity check failed" {
		t.Fatalf("corrupt source: %+v", out)
	}
	if _, err := os.Stat(filepath.Join(lib.Path, id+".mp4")); !os.IsNotExist(err) {
		t.Fatalf("unexpected output: %v", err)
	}
}

func TestHardwareExportSourceProofRehashesAfterRender(t *testing.T) {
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
	body := []byte("original source bytes")
	a, err := lib.Import(ctx, "source.mp4", int64(len(body)), bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	pin := []exportSourceProof{{AssetID: a.ID, SHA256: a.SHA256, Bytes: a.Bytes}}
	if err := verifyExportSources(ctx, lib, pin); err != nil {
		t.Fatalf("unchanged source rejected: %v", err)
	}
	path, err := lib.LocalPath(ctx, a.ID)
	if err != nil {
		t.Fatal(err)
	}
	// Simulate an out-of-band same-size edit while an export is running.
	changed := bytes.Repeat([]byte("x"), len(body))
	if err := os.WriteFile(path, changed, 0600); err != nil {
		t.Fatal(err)
	}
	if err := verifyExportSources(ctx, lib, pin); err == nil || !strings.Contains(err.Error(), "asset integrity check failed") {
		t.Fatalf("post-render source mutation was not detected: %v", err)
	}
	if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, changed) {
		t.Fatalf("verification modified source: %v", err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if err := verifyExportSources(canceled, lib, pin); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled post-render verification: %v", err)
	}
}
