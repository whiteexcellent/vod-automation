package core

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/jobs"
	"github.com/whiteexcellent/vod-automation/internal/media"
)

func TestMediaExportFailureReceipt(t *testing.T) {
	ctx := context.Background()
	store, err := jobs.Open(ctx, filepath.Join(t.TempDir(), "queue.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	report := media.Report{
		Mode: media.ModeEncode, RequestedEncoder: "h264_amf", UsedEncoder: "h264_amf",
		Inputs:       []media.MediaInfo{{Path: "C:\\private\\source.mp4"}},
		OutputSHA256: strings.Repeat("a", 64), FallbackDetail: "private stderr",
		Warnings: []string{"https://private.example/token"},
		Quality: &media.QualityReport{Status: media.QualityRegression, Blocking: true, Checks: []media.QualityCheck{
			{Field: "evidence.video.decodedFrameCount", Status: media.QualityRegression, Expected: "90", Actual: "89", Blocking: true, Detail: "frame count changed"},
			{Field: "unexpected", Status: media.QualityUnknown, Detail: "C:\\private\\output.mp4"},
		}},
	}
	for i := 0; i < 300; i++ {
		report.Quality.Checks = append(report.Quality.Checks, media.QualityCheck{Field: "optional", Status: media.QualityUnknown})
	}
	sources := []exportSourceProof{{AssetID: strings.Repeat("b", 32), SHA256: strings.Repeat("c", 64), Bytes: 10}}
	out := mediaExportFailure(report, sources, media.ErrExportQuality, nil)
	if out.State != jobs.Failed || len(out.Result) > 256<<10 {
		t.Fatalf("invalid failure state or result size: %s %d", out.State, len(out.Result))
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(out.Result, &raw); err != nil {
		t.Fatal(err)
	}
	if _, ok := raw["asset"]; ok {
		t.Fatal("failure claims an asset")
	}
	var safe media.Report
	if err := json.Unmarshal(raw["quality"], &safe); err != nil {
		t.Fatal(err)
	}
	if safe.OutputSHA256 != "" || safe.Output.Path != "" || len(safe.Inputs) != 0 || safe.Quality == nil ||
		safe.Quality.Status != media.QualityRegression || !safe.Quality.Blocking ||
		safe.Quality.Checks[0].Field != "evidence.video.decodedFrameCount" || len(safe.Quality.Checks) > 258 {
		t.Fatalf("invalid retained receipt: %+v", safe)
	}
	for _, private := range []string{"private", "outputSha256", "fallbackDetail"} {
		if strings.Contains(string(out.Result), private) {
			t.Fatalf("receipt leaks %q", private)
		}
	}
	j, _, err := store.Create(ctx, jobs.Request{Kind: "media_export", Key: "quality-failure", Payload: json.RawMessage("{}")})
	if err != nil {
		t.Fatal(err)
	}
	claimed, err := store.Claim(ctx, time.Minute)
	if err != nil || claimed.ID != j.ID {
		t.Fatalf("claim: %+v %v", claimed, err)
	}
	if err := store.Finish(ctx, j.ID, claimed.LeaseToken, out.State, out.Result, out.Message); err != nil {
		t.Fatal(err)
	}
	got, err := store.Get(ctx, j.ID)
	if err != nil || got.State != jobs.Failed || string(got.Result) != string(out.Result) {
		t.Fatalf("failure receipt not durable: %+v %v", got, err)
	}
	if _, err := store.CatalogAsset(ctx, j.ID); !errors.Is(err, jobs.ErrNotFound) {
		t.Fatalf("failure created or referenced catalog asset: %v", err)
	}
}

func TestMediaExportFailureStates(t *testing.T) {
	for _, tc := range []struct {
		name       string
		err, guard error
		published  bool
		want       jobs.State
	}{
		{"unknown probe", errors.New("probe unknown"), nil, false, jobs.Failed},
		{"cancellation", context.Canceled, nil, false, jobs.Canceled},
		{"reserve", context.Canceled, media.ErrOutputLimit, false, jobs.WaitingSpace},
		{"unknown reserve", context.Canceled, errors.New("cannot verify free bytes"), false, jobs.Failed},
		{"output limit", media.ErrOutputLimit, nil, false, jobs.WaitingSpace},
		{"cleanup uncertainty", errors.Join(media.ErrOutputLimit, media.ErrExportCleanup), nil, false, jobs.NeedsReview},
		{"preexisting destination", media.ErrExportDestinationExists, nil, false, jobs.NeedsReview},
		{"published interruption", context.Canceled, nil, true, jobs.NeedsReview},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := media.Report{HardwareProbe: &media.HardwareProbeResult{Encoder: media.EncoderAMF, State: media.HardwareProbeUnknown, Reason: "timeout"}}
			if tc.published {
				r.Output.Path = "published.mp4"
			}
			o := mediaExportFailure(r, nil, tc.err, tc.guard)
			if o.State != tc.want || len(o.Result) == 0 {
				t.Fatalf("wrong outcome: %+v", o)
			}
			var receipt struct{ Quality media.Report }
			if err := json.Unmarshal(o.Result, &receipt); err != nil {
				t.Fatal(err)
			}
			if receipt.Quality.Quality == nil || receipt.Quality.Quality.Status != media.QualityUnknown ||
				!receipt.Quality.Quality.Blocking || receipt.Quality.Output.Path != "" ||
				receipt.Quality.HardwareProbe == nil || receipt.Quality.HardwareProbe.State != media.HardwareProbeUnknown {
				t.Fatalf("wrong quality evidence: %+v", receipt)
			}
		})
	}
}
