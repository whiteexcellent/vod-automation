package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/assets"
	"github.com/whiteexcellent/vod-automation/internal/jobs"
	"github.com/whiteexcellent/vod-automation/internal/media"
)

func rangeFixtureInfo(source jobs.Asset, duration float64) media.MediaInfo {
	zero := 0.0
	return media.MediaInfo{SizeBytes: source.Bytes, DurationSeconds: duration, Streams: []media.Stream{{Type: "video", Codec: "h264", Width: 320, Height: 180, PixelFormat: "yuv420p", AverageFrameRate: "25/1", StartSeconds: &zero, DurationSeconds: duration}}}
}

func rangeFixtureProbe(source jobs.Asset, duration float64) proxyRangeProbe {
	return func(ctx context.Context, _ string) (media.MediaInfo, error) {
		return rangeFixtureInfo(source, duration), ctx.Err()
	}
}

func rangeFixtureProducer(t *testing.T, m ProxyJobs, source jobs.Asset, p proxyPayload, key string, sourceDuration, videoDuration float64) (jobs.Job, jobs.Asset) {
	t.Helper()
	ctx := context.Background()
	j := claimRangeProxy(t, m.Library.Store, p, key)
	body := []byte("range proxy fixture " + key)
	if err := m.Library.Root.WriteFile(j.ID+".mp4", body, 0600); err != nil {
		t.Fatal(err)
	}
	input := rangeFixtureInfo(source, sourceDuration)
	end, duration, ok := proxyResolvedRange(p, input)
	if !ok {
		t.Fatal("invalid producer fixture range")
	}
	output := rangeFixtureInfo(jobs.Asset{Bytes: int64(len(body))}, duration)
	output.Streams[0].DurationSeconds = videoDuration
	q := media.ProxyReport{ProfileHeight: p.Height, StartMS: p.StartMS, EndMS: end, ExpectedDurationSeconds: duration, Input: input, Output: output, OutputSHA256: coreFixtureDigest(body), Reencoded: true, CadenceMode: "passthrough", Threads: 2}
	a, err := m.register(ctx, j, q)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(proxyJobResult{Asset: a, SourceAssetID: source.ID, SourceSHA256: source.SHA256, Height: p.Height, StartMS: p.StartMS, EndMS: end, Quality: q, ProfileVersion: ProxyProfileVersion, RequestedStartMS: p.StartMS, RequestedEndMS: p.EndMS})
	if err != nil {
		t.Fatal(err)
	}
	if err = m.Library.Store.Finish(ctx, j.ID, j.LeaseToken, jobs.Succeeded, raw, ""); err != nil {
		t.Fatal(err)
	}
	j, err = m.Library.Store.Get(ctx, j.ID)
	if err != nil {
		t.Fatal(err)
	}
	return j, a
}

func TestProxyRangeGridStableBoundariesAndTail(t *testing.T) {
	for _, tc := range []struct{ duration, position, start, end int64 }{
		{60050, 0, 0, 60050}, {60050, 60049, 0, 60050}, {120099, 119999, 60000, 120099}, {120099, 120098, 60000, 120099}, {120100, 120000, 120000, 120100}, {10800000, 3599999, 3540000, 3600000}, {10800000, 3600000, 3600000, 3660000}, {604800000, 604799999, 604740000, 604800000},
	} {
		s, e, ok := proxyGridBounds(tc.duration, tc.position)
		if !ok || s != tc.start || e != tc.end {
			t.Fatalf("grid %+v => %d %d %v", tc, s, e, ok)
		}
	}
	for _, tc := range []struct{ duration, position int64 }{{99, 0}, {60000, 60000}, {60000, -1}, {604800001, 0}} {
		if _, _, ok := proxyGridBounds(tc.duration, tc.position); ok {
			t.Fatal("invalid bounds accepted", tc)
		}
	}
	segments, err := planProxyGrid(ProxyRangeRequest{StartMS: 1, EndMS: 600001}, 10800000)
	if err != nil || len(segments) != 11 || segments[0].StartMS != 0 || segments[10].StartMS != 600000 {
		t.Fatalf("bounded maximum window %+v %v", segments, err)
	}
	if _, err = planProxyGrid(ProxyRangeRequest{StartMS: 1, EndMS: 600002}, 10800000); !errors.Is(err, jobs.ErrInvalid) {
		t.Fatal("unbounded window accepted", err)
	}
}

func TestProxyRangePlanLongTimelineCoverageAndStableMissingKeys(t *testing.T) {
	ctx := context.Background()
	lib, store := proxyLibrary(t)
	source := proxyImport(t, lib, []byte("three hour synthetic source"))
	m := ProxyJobs{Library: lib}
	const duration = 10800.05
	req := ProxyRangeRequest{AssetID: source.ID, Height: 360, StartMS: 3599000, EndMS: 3661000}
	probe := rangeFixtureProbe(source, duration)
	initial, err := m.planProxyRanges(ctx, req, probe)
	if err != nil || !initial.SourceVerified || !initial.CatalogComplete || initial.SourceComplete || initial.WindowComplete || initial.CoveredMS != 0 || len(initial.Segments) != 3 {
		t.Fatalf("initial %+v %v", initial, err)
	}
	for _, s := range initial.Segments {
		if s.State != "missing" || s.JobKey == "" || len(s.Payload) == 0 {
			t.Fatal("missing segment not actionable", s)
		}
	}
	if all, _, e := store.List(ctx, "", 20); e != nil || len(all) != 0 {
		t.Fatalf("planner wrote jobs %+v %v", all, e)
	}
	point, err := m.planProxyRanges(ctx, ProxyRangeRequest{AssetID: source.ID, Height: 360, StartMS: 3660000, EndMS: 3660001}, probe)
	if err != nil || len(point.Segments) != 1 || point.Segments[0].JobKey != initial.Segments[2].JobKey || !bytes.Equal(point.Segments[0].Payload, initial.Segments[2].Payload) {
		t.Fatalf("unstable grid key %+v %v", point, err)
	}
	// A nominal 60-second producer with a 50ms shorter video stream may
	// cover only its actual playable interval. The next segment is pending.
	producer, a := rangeFixtureProducer(t, m, source, proxySegmentPayload(source, 360, 3540000, 3600000), "first", duration, 59.95)
	pending, _, err := store.Create(ctx, jobs.Request{Kind: "media_proxy", Key: initial.Segments[1].JobKey, Payload: initial.Segments[1].Payload})
	if err != nil {
		t.Fatal(err)
	}
	plan, err := m.planProxyRanges(ctx, req, probe)
	if err != nil || plan.CoveredMS != 950 || plan.WindowComplete || plan.SourceComplete || len(plan.Segments) != 3 {
		t.Fatalf("partial plan %+v %v", plan, err)
	}
	s := plan.Segments[0]
	if s.State != "ready" || s.ProducerJobID != producer.ID || s.Asset == nil || s.Asset.ID != a.ID || s.PlaybackStartMS == nil || *s.PlaybackStartMS != 0 || s.PlaybackEndMS == nil || *s.PlaybackEndMS != 59950 || s.Reason != "partial_playback_bounds" {
		t.Fatalf("wrong ready segment %+v", s)
	}
	if plan.Segments[1].State != "pending" || plan.Segments[1].JobID != pending.ID || plan.Segments[1].JobKey != "" || plan.Segments[2].State != "missing" || plan.Segments[2].JobKey != initial.Segments[2].JobKey {
		t.Fatalf("wrong coverage states %+v", plan.Segments)
	}
	inside, err := m.planProxyRanges(ctx, ProxyRangeRequest{AssetID: source.ID, Height: 360, StartMS: 3599000, EndMS: 3599500}, probe)
	if err != nil || !inside.WindowComplete || inside.SourceComplete || inside.CoveredMS != 500 {
		t.Fatalf("inside coverage %+v %v", inside, err)
	}
	gap, err := m.planProxyRanges(ctx, ProxyRangeRequest{AssetID: source.ID, Height: 360, StartMS: 3599950, EndMS: 3600000}, probe)
	if err != nil || gap.WindowComplete || gap.CoveredMS != 0 {
		t.Fatalf("short tail falsely covered %+v %v", gap, err)
	}
	path, maxBytes := lib.Path, lib.MaxBytes
	if err = lib.Close(); err != nil {
		t.Fatal(err)
	}
	if err = store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = jobs.Open(ctx, filepath.Join(filepath.Dir(path), "jobs.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	lib, err = assets.Open(path, store, 0, maxBytes)
	if err != nil {
		t.Fatal(err)
	}
	defer lib.Close()
	m.Library = lib
	plan, err = m.planProxyRanges(ctx, req, probe)
	if err != nil || plan.CoveredMS != 950 || plan.Segments[0].ProducerJobID != producer.ID || plan.Segments[1].JobID != pending.ID {
		t.Fatalf("restart lost range coverage %+v %v", plan, err)
	}
	if err = lib.Root.WriteFile(a.Filename, bytes.Repeat([]byte{'x'}, int(a.Bytes)), 0600); err != nil {
		t.Fatal(err)
	}
	plan, err = m.planProxyRanges(ctx, req, probe)
	if err != nil || plan.CoveredMS != 0 || plan.Segments[0].State != "needs_review" || plan.Segments[0].JobID != producer.ID || plan.Segments[0].JobKey != "" {
		t.Fatalf("tamper falsely ready %+v %v", plan, err)
	}
}

func TestProxyRangePlanPinsAndIncompleteCatalog(t *testing.T) {
	ctx := context.Background()
	lib, store := proxyLibrary(t)
	source := proxyImport(t, lib, []byte("fixture"))
	m := ProxyJobs{Library: lib}
	req := ProxyRangeRequest{AssetID: source.ID, Height: 360, StartMS: 0, EndMS: 500}
	plan, err := m.planProxyRanges(ctx, req, rangeFixtureProbe(source, 2))
	if err != nil || len(plan.Segments) != 1 || plan.Segments[0].State != "missing" {
		t.Fatalf("plan %+v %v", plan, err)
	}
	var fields map[string]any
	if err = json.Unmarshal(plan.Segments[0].Payload, &fields); err != nil || fields["start_ms"] != float64(0) || fields["end_ms"] != float64(2000) || fields["profile_version"] != ProxyProfileVersion || fields["range_version"] != ProxyRangeVersion {
		t.Fatalf("payload %v %v", fields, err)
	}
	if err = m.Validate(ctx, jobs.Request{Kind: "media_proxy", Payload: plan.Segments[0].Payload}); err != nil {
		t.Fatal(err)
	}
	var p proxyPayload
	if err = json.Unmarshal(plan.Segments[0].Payload, &p); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []proxyPayload{
		{AssetID: source.ID, Height: 360, StartMS: 0, EndMS: 2000, SourceSHA256: source.SHA256},
		{AssetID: source.ID, Height: 360, StartMS: 0, EndMS: 2000, SourceSHA256: coreFixtureDigest([]byte("wrong")), SourceBytes: source.Bytes, RangeVersion: ProxyRangeVersion, ProfileVersion: ProxyProfileVersion},
		{AssetID: source.ID, Height: 360, StartMS: 1, EndMS: 2000, SourceSHA256: source.SHA256, SourceBytes: source.Bytes, RangeVersion: ProxyRangeVersion, ProfileVersion: ProxyProfileVersion},
	} {
		raw, _ := json.Marshal(bad)
		if err = m.Validate(ctx, jobs.Request{Kind: "media_proxy", Payload: raw}); err == nil {
			t.Fatalf("unsafe pin accepted %+v", bad)
		}
	}
	// A bounded lookup with incomplete enumeration can never authorize a
	// missing job. An exhausted hash budget similarly defers a known hit.
	plan.CatalogComplete = false
	remaining := int64(0)
	segment := ProxyRangeSegment{StartMS: 0, EndMS: 2000}
	s, err := m.resolveProxySegment(ctx, source, plan, segment, nil, &remaining)
	if err != nil || s.State != "deferred" || s.JobKey != "" {
		t.Fatalf("incomplete catalog %+v %v", s, err)
	}
	producer, _ := rangeFixtureProducer(t, m, source, p, "budget", 2, 2)
	item, err := store.ProxyCatalogJob(ctx, producer.ID)
	if err != nil {
		t.Fatal(err)
	}
	r, _, _, err := m.proxyRecordUsage(ctx, item)
	if err != nil {
		t.Fatal(err)
	}
	plan.CatalogComplete = true
	s, err = m.resolveProxySegment(ctx, source, plan, segment, []proxyCatalogRecord{r}, &remaining)
	if err != nil || s.State != "deferred" || s.JobKey != "" {
		t.Fatalf("hash budget %+v %v", s, err)
	}
	if err = lib.Root.WriteFile(source.Filename, []byte("changed"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = m.planProxyRanges(ctx, req, rangeFixtureProbe(source, 2)); err == nil {
		t.Fatal("source tamper accepted")
	}
	dead, cancel := context.WithCancel(ctx)
	cancel()
	if _, err = m.planProxyRanges(dead, req, rangeFixtureProbe(source, 2)); !errors.Is(err, context.Canceled) {
		t.Fatal("canceled plan", err)
	}
}

func TestProxyRangePlanFailedOrCanceledNeverOffersRetry(t *testing.T) {
	for _, state := range []jobs.State{jobs.Failed, jobs.Canceled, jobs.NeedsReview, jobs.WaitingSpace} {
		t.Run(string(state), func(t *testing.T) {
			ctx := context.Background()
			lib, store := proxyLibrary(t)
			source := proxyImport(t, lib, []byte("fixture"))
			m := ProxyJobs{Library: lib}
			p := proxySegmentPayload(source, 360, 0, 2000)
			j := claimRangeProxy(t, store, p, "prior")
			if err := store.Finish(ctx, j.ID, j.LeaseToken, state, nil, ""); err != nil {
				t.Fatal(err)
			}
			plan, err := m.planProxyRanges(ctx, ProxyRangeRequest{AssetID: source.ID, Height: 360, StartMS: 0, EndMS: 2000}, rangeFixtureProbe(source, 2))
			if err != nil || len(plan.Segments) != 1 {
				t.Fatalf("plan %+v %v", plan, err)
			}
			want := "needs_review"
			if state == jobs.WaitingSpace {
				want = "pending"
			}
			s := plan.Segments[0]
			if s.State != want || s.JobID != j.ID || s.JobKey != "" || len(s.Payload) != 0 {
				t.Fatalf("unsafe retry %+v", s)
			}
		})
	}
}

func TestProxyRangePlanFinalizedEvictionNewGeneration(t *testing.T) {
	ctx := context.Background()
	lib, store := proxyLibrary(t)
	source := proxyImport(t, lib, []byte("fixture"))
	m := ProxyJobs{Library: lib}
	req := ProxyRangeRequest{AssetID: source.ID, Height: 360, StartMS: 0, EndMS: 2000}
	probe := rangeFixtureProbe(source, 2)
	first, err := m.planProxyRanges(ctx, req, probe)
	if err != nil {
		t.Fatal(err)
	}
	p := proxySegmentPayload(source, 360, 0, 2000)
	producer, a := rangeFixtureProducer(t, m, source, p, first.Segments[0].JobKey, 2, 2)
	dataID, err := store.DataID(ctx)
	if err != nil {
		t.Fatal(err)
	}
	receipt, err := store.PrepareProxyEviction(ctx, dataID, producer, a, func(jobs.ProxyGCReference) error { return nil }, true)
	if err != nil {
		t.Fatal(err)
	}
	checkReview := func() {
		t.Helper()
		plan, e := m.planProxyRanges(ctx, req, probe)
		if e != nil || plan.Segments[0].State != "needs_review" || plan.Segments[0].JobKey != "" {
			t.Fatalf("uncertain eviction requeued %+v %v", plan, e)
		}
	}
	checkReview()
	// Emulate the offline maintenance effect on this disposable fixture only.
	if err = lib.Root.Remove(a.Filename); err != nil {
		t.Fatal(err)
	}
	checkReview()
	if _, err = store.CompleteProxyEviction(ctx, receipt); err != nil {
		t.Fatal(err)
	}
	plan, err := m.planProxyRanges(ctx, req, probe)
	if err != nil || plan.Segments[0].State != "missing" || plan.Segments[0].JobKey == "" || plan.Segments[0].JobKey == first.Segments[0].JobKey {
		t.Fatalf("finalized generation %+v %v", plan, err)
	}
	second, err := m.planProxyRanges(ctx, req, probe)
	if err != nil || second.Segments[0].JobKey != plan.Segments[0].JobKey {
		t.Fatalf("unstable generation %+v %v", second, err)
	}
	if err = lib.Root.WriteFile(a.Filename, []byte("unexpected resurrected file"), 0600); err != nil {
		t.Fatal(err)
	}
	checkReview()
}

func TestProxyRangePlanRealLocalTwoSegments(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	engine, err := media.New(media.Config{ProbeTimeout: 10 * time.Second, ProcessTimeout: 45 * time.Second})
	if err != nil {
		t.Skipf("FFmpeg unavailable: %v", err)
	}
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skipf("FFmpeg unavailable: %v", err)
	}
	path := filepath.Join(t.TempDir(), "source.mp4")
	args := []string{"-hide_banner", "-nostdin", "-loglevel", "error", "-n", "-filter_threads", "1", "-f", "lavfi", "-i", "color=c=blue:size=160x90:rate=25:duration=61", "-c:v", "libx264", "-threads:v", "1", "-preset", "veryfast", "-pix_fmt", "yuv420p", "-fs", "2097152", path}
	if b, e := exec.CommandContext(ctx, ffmpeg, args...).CombinedOutput(); e != nil {
		t.Fatalf("fixture %v %s", e, b)
	}
	body, err := os.ReadFile(path)
	if err != nil || len(body) > 2<<20 {
		t.Fatalf("fixture size %d %v", len(body), err)
	}
	lib, store := proxyLibrary(t)
	source := proxyImport(t, lib, body)
	m := ProxyJobs{Library: lib, Engine: engine}
	req := ProxyRangeRequest{AssetID: source.ID, Height: 360, StartMS: 59900, EndMS: 60100}
	plan, err := m.PlanProxyRanges(ctx, req)
	if err != nil || plan.SourceDurationMS != 61000 || len(plan.Segments) != 2 || plan.WindowComplete {
		t.Fatalf("initial real plan %+v %v", plan, err)
	}
	for i, s := range plan.Segments {
		if s.State != "missing" {
			t.Fatalf("initial state %+v", s)
		}
		created, fresh, e := store.Create(ctx, jobs.Request{Kind: "media_proxy", Key: s.JobKey, Payload: s.Payload})
		if e != nil || !fresh {
			t.Fatalf("explicit submit %+v %v", created, e)
		}
		j, e := store.Claim(ctx, 30*time.Second)
		if e != nil || j.ID != created.ID {
			t.Fatalf("claim %+v %v", j, e)
		}
		out := m.Render(ctx, j, func(n int) error { return store.Progress(ctx, j.ID, j.LeaseToken, n) })
		if out.State != jobs.Succeeded {
			t.Fatalf("render %d %+v", i, out)
		}
		if e = store.Finish(ctx, j.ID, j.LeaseToken, out.State, out.Result, ""); e != nil {
			t.Fatal(e)
		}
	}
	plan, err = m.PlanProxyRanges(ctx, req)
	if err != nil || !plan.WindowComplete || plan.SourceComplete || plan.CoveredMS != 200 || len(plan.Segments) != 2 {
		t.Fatalf("real crossing coverage %+v %v", plan, err)
	}
	for _, s := range plan.Segments {
		if s.State != "ready" || s.Asset == nil || s.PlaybackStartMS == nil || *s.PlaybackStartMS != 0 || s.PlaybackEndMS == nil || *s.PlaybackEndMS != s.EndMS-s.StartMS {
			t.Fatalf("real playable segment %+v", s)
		}
		if err = lib.VerifyIntegrity(ctx, s.Asset.ID); err != nil {
			t.Fatal(err)
		}
	}
	point, err := m.LookupProxyRange(ctx, source.ID, 360, 60000)
	if err != nil || !point.WindowComplete || len(point.Segments) != 1 || point.Segments[0].StartMS != 60000 || point.Segments[0].ProducerJobID != plan.Segments[1].ProducerJobID {
		t.Fatalf("point lookup %+v %v", point, err)
	}
	full, err := m.PlanProxyRanges(ctx, ProxyRangeRequest{AssetID: source.ID, Height: 360, StartMS: 0, EndMS: 61000})
	if err != nil || !full.SourceComplete || full.CoveredMS != 61000 {
		t.Fatalf("full verified source coverage %+v %v", full, err)
	}
	if err = lib.VerifyIntegrity(ctx, source.ID); err != nil {
		t.Fatal(err)
	}
	t.Logf("real 61s local VOD: %s", fmt.Sprintf("segments [%d,%d) and [%d,%d), verified %d ms", plan.Segments[0].StartMS, plan.Segments[0].EndMS, plan.Segments[1].StartMS, plan.Segments[1].EndMS, full.CoveredMS))
}
