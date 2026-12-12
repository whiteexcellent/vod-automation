package core

import (
	"bytes"
	"context"
	"encoding/json"
	"math"
	"os"
	"testing"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/download"
	"github.com/whiteexcellent/vod-automation/internal/jobs"
	"github.com/whiteexcellent/vod-automation/internal/media"
)

func TestAuthorizedDownloadQualityIndependentProbeGate(t *testing.T) {
	for _, tc := range []struct {
		name   string
		kind   string
		mutate func(*media.MediaInfo)
		ok     bool
	}{
		{"HLS measured 59.94 and synchronized audio", "media_hls_download", func(*media.MediaInfo) {}, true},
		{"HLS 30 instead of 60", "media_hls_download", func(m *media.MediaInfo) { m.Streams[0].AverageFrameRate = "30/1" }, false},
		{"HLS nominal only", "media_hls_download", func(m *media.MediaInfo) { m.Streams[0].AverageFrameRate = "0/0" }, false},
		{"HLS malformed average", "media_hls_download", func(m *media.MediaInfo) { m.Streams[0].AverageFrameRate = "60/0" }, false},
		{"HLS lower resolution", "media_hls_download", func(m *media.MediaInfo) { m.Streams[0].Height = 480 }, false},
		{"HLS wrong demuxed container", "media_hls_download", func(m *media.MediaInfo) { m.Format = "matroska,webm" }, false},
		{"HLS truncated video masked by audio", "media_hls_download", func(m *media.MediaInfo) { m.Streams[0].DurationSeconds = 8 }, false},
		{"HLS audio start offset", "media_hls_download", func(m *media.MediaInfo) { x := 4.0; m.Streams[1].StartSeconds = &x }, false},
		{"HLS audio end offset", "media_hls_download", func(m *media.MediaInfo) { m.Streams[1].DurationSeconds = 10.5 }, false},
		{"direct independent metadata", "media_download", func(*media.MediaInfo) {}, true},
		{"direct VFR nominal base is not average", "media_download", func(m *media.MediaInfo) {
			m.Streams[0].AverageFrameRate = "30000/1001"
			m.Streams[0].FrameRate = "90000/1"
		}, true},
		{"direct invalid dimensions", "media_download", func(m *media.MediaInfo) { m.Streams[0].Width = 0 }, false},
		{"direct invalid timestamp", "media_download", func(m *media.MediaInfo) { x := math.Inf(1); m.Streams[1].StartSeconds = &x }, false},
		{"direct malformed nominal FPS", "media_download", func(m *media.MediaInfo) { m.Streams[0].FrameRate = "60/0" }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			f, data := readyCleanupFixture(t, tc.kind)
			var err error
			f.job, err = f.store.Claim(ctx, 30*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			var observed media.MediaInfo
			out := (MediaJobs{Library: f.library}).runDownload(ctx, f.job, func(p int) error {
				return f.store.Progress(ctx, f.job.ID, f.job.LeaseToken, p)
			}, func(c context.Context, path string) (media.MediaInfo, error) {
				info, err := fixtureProbe(c, path)
				if err != nil {
					return info, err
				}
				info.Format = "mov,mp4,m4a,3gp,3g2,mj2"
				if f.hls {
					info.Format = "mpegts"
				}
				vstart, astart := 1.4, 1.42
				info.Streams[0].Codec = "h264"
				info.Streams[0].AverageFrameRate = "60000/1001"
				info.Streams[0].FrameRate = "60/1"
				info.Streams[0].StartSeconds = &vstart
				info.Streams[0].DurationSeconds = 12
				info.Streams = append(info.Streams, media.Stream{Type: "audio", Codec: "aac", SampleRate: 48000, Channels: 2, StartSeconds: &astart, DurationSeconds: 11.98})
				tc.mutate(&info)
				observed = info
				return info, nil
			})
			proof, err := download.InspectCheckpoint(ctx, f.req(t), f.hls)
			if err != nil || proof.State != download.CheckpointPublished || proof.Result.SHA256 != coreFixtureDigest(data) {
				t.Fatalf("lost exact publication evidence %+v %v", proof, err)
			}
			actual, err := os.ReadFile(f.req(t).Destination)
			if err != nil || !bytes.Equal(actual, data) {
				t.Fatal("original publication changed", err)
			}
			if !tc.ok {
				if out.State != jobs.NeedsReview || !out.RequireCheckpoint || out.Retry != nil {
					t.Fatalf("unproven quality escaped review %+v", out)
				}
				requireNoAsset(t, f)
				// The same validator is also used by the recovery path; review
				// must not silently turn a rejected publication into an asset.
				f.finish(t, jobs.NeedsReview, nil)
				if result, e := NewDownloadReconciler(f.library, func(context.Context, string) (media.MediaInfo, error) { return observed, nil })(ctx, f.job); e == nil || len(result) != 0 {
					t.Fatalf("reconciliation bypassed quality gate: %v %s", e, result)
				}
				requireNoAsset(t, f)
				return
			}
			if out.State != jobs.Succeeded {
				t.Fatalf("valid measured quality rejected %+v", out)
			}
			var report struct {
				Asset     jobs.Asset      `json:"asset"`
				Source    media.MediaInfo `json:"source"`
				Reencoded bool            `json:"reencoded"`
				HLS       map[string]any  `json:"hls"`
			}
			if err = json.Unmarshal(out.Result, &report); err != nil || report.Reencoded || report.Asset.SHA256 != coreFixtureDigest(data) || report.Source.Path != "" {
				t.Fatalf("bad report %+v %v", report, err)
			}
			if report.Source.Streams[0].AverageFrameRate != observed.Streams[0].AverageFrameRate || report.Source.Streams[0].FrameRate != observed.Streams[0].FrameRate || report.Source.Streams[1].SampleRate != 48000 || report.Source.Streams[1].Channels != 2 || (f.hls && report.HLS["advertised_fps"] != float64(60)) {
				t.Fatalf("advertised values overwrote independent evidence %+v", report)
			}
		})
	}
}

func TestAuthorizedDownloadQualityRejectsLongTimingDriftAndInvalidReceipt(t *testing.T) {
	variant := download.HLSResult{Result: download.Result{Bytes: 188 * 3600, ContentType: "video/mp2t"}, Width: 1280, Height: 720, FPS: 60, Bandwidth: 1000, DurationMS: 7200000, Segments: 3600}
	info := media.MediaInfo{Format: "mpegts", SizeBytes: variant.Bytes, DurationSeconds: 7200, Streams: []media.Stream{{Type: "video", Width: 1280, Height: 720, AverageFrameRate: "60/1", DurationSeconds: 7200}}}
	if !verifiedHLSQuality(info, variant) {
		t.Fatal("valid long receipt was rejected")
	}
	info.DurationSeconds = 7185 // formerly passed the 1% (72-second) tolerance
	if verifiedHLSQuality(info, variant) {
		t.Fatal("long timing drift accepted")
	}
	info.DurationSeconds = 7200
	for _, corrupt := range []func(*download.HLSResult){
		func(h *download.HLSResult) { h.Width = 0 },
		func(h *download.HLSResult) { h.FPS = math.NaN() },
		func(h *download.HLSResult) { h.FPS = 60.0001 },
		func(h *download.HLSResult) { h.Bandwidth = 0 },
		func(h *download.HLSResult) { h.Bandwidth = 1<<62 + 1 },
		func(h *download.HLSResult) { h.Segments = 0 },
		func(h *download.HLSResult) { h.Segments = 3601 },
		func(h *download.HLSResult) { h.DurationMS = 3599 },
	} {
		invalid := variant
		corrupt(&invalid)
		if verifiedHLSQuality(info, invalid) {
			t.Fatalf("malformed quality receipt accepted %+v", invalid)
		}
	}
}
