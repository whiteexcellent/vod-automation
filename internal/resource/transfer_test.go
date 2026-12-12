package resource

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"runtime"
	"testing"
	"time"
)

func TestCustomSettingsCompatibility(t *testing.T) {
	const legacy = `{"profile":"balanced","download_bytes_per_second":131072,"upload_bytes_per_second":262144}`
	var s Settings
	if err := json.Unmarshal([]byte(legacy), &s); err != nil || s.Validate() != nil {
		t.Fatalf("legacy settings: %v", err)
	}
	raw, err := json.Marshal(s)
	if err != nil || string(raw) != legacy {
		t.Fatalf("legacy serialization: %s %v", raw, err)
	}
	s.Custom = CustomSettings{Threads: 6, ConcurrentJobs: 3, ProcessPriority: "below_normal", ProxyHeight: 480}
	if p := s.Plan(); p.Threads != min(2, runtime.NumCPU()) || p.ConcurrentJobs != 1 || p.ProcessPriority != "normal" || p.ProxyHeight != 0 {
		t.Fatalf("inactive custom preferences: %+v", p)
	}
	s.Profile = "custom"
	if err := s.Validate(); err != nil {
		t.Fatal(err)
	}
	if p := s.Plan(); p.Threads != min(6, runtime.NumCPU()) || p.ConcurrentJobs != 3 || p.ProcessPriority != "below_normal" || p.ProxyHeight != 480 {
		t.Fatalf("custom: %+v", p)
	}
	raw, err = json.Marshal(s.Plan())
	var roundtrip Plan
	if err != nil || json.Unmarshal(raw, &roundtrip) != nil || roundtrip != s.Plan() {
		t.Fatalf("plan JSON roundtrip: %s", raw)
	}
	s.Profile = "eco"
	if p := s.Plan(); p.Threads != 1 || p.Settings.Custom.Threads != 6 {
		t.Fatalf("switch loses settings: %+v", p)
	}
	s = Settings{Profile: "custom"}
	if p := s.Plan(); s.Validate() != nil || p.Threads != min(2, runtime.NumCPU()) || p.ConcurrentJobs != 1 || p.ProxyHeight != 0 {
		t.Fatalf("empty custom defaults: %+v", p)
	}
}

func TestRejectInvalidResourceSettings(t *testing.T) {
	for _, c := range []CustomSettings{
		{Threads: -1}, {Threads: MaxThreads + 1}, {ConcurrentJobs: -1},
		{ConcurrentJobs: MaxConcurrentJobs + 1}, {ProcessPriority: "realtime"},
		{ProxyHeight: 2160}, {ProxyHeight: -1},
	} {
		// Inactive saved preferences must also be valid so switching profiles
		// never revives malformed settings.
		if err := (Settings{Profile: "balanced", Custom: c}).Validate(); !errors.Is(err, ErrInvalid) {
			t.Errorf("accepted %+v: %v", c, err)
		}
	}
	for _, s := range []TransferSettings{
		{DailyBytes: -1}, {MonthlyBytes: math.MaxInt64}, {DailyBytes: MaxQuotaBytes + 1},
		{WindowEnabled: true}, {StartMinute: -1}, {EndMinute: 1440},
		{TimeZone: "Local"}, {TimeZone: "../UTC"}, {TimeZone: "No/Such_Zone"},
		{LiveBytesPerSecond: MinRate - 1}, {LiveBytesPerSecond: MaxRate + 1},
	} {
		if err := (Settings{Profile: "balanced", Transfer: s}).Validate(); !errors.Is(err, ErrInvalid) {
			t.Errorf("accepted %+v: %v", s, err)
		}
	}
}

func mustPolicy(t testing.TB, s Settings) TransferPolicy {
	t.Helper()
	p, err := s.CompileTransferPolicy()
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func mustDecision(t testing.TB, p TransferPolicy, req TransferRequest) TransferDecision {
	t.Helper()
	d, err := p.Plan(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestTransferPolicyWindowsAndPeriods(t *testing.T) {
	s := Default()
	s.Transfer = TransferSettings{TimeZone: "Europe/Istanbul", WindowEnabled: true, StartMinute: 22 * 60, EndMinute: 6 * 60}
	p := mustPolicy(t, s)
	for _, tc := range []struct {
		utc        time.Time
		allowed    bool
		day, month string
	}{
		{time.Date(2026, 12, 31, 18, 59, 59, 0, time.UTC), false, "2026-12-31", "2026-12"},
		{time.Date(2026, 12, 31, 19, 0, 0, 0, time.UTC), true, "2026-12-31", "2026-12"},
		{time.Date(2026, 12, 31, 21, 0, 0, 0, time.UTC), true, "2027-01-01", "2027-01"},
		{time.Date(2027, 1, 1, 2, 59, 59, 0, time.UTC), true, "2027-01-01", "2027-01"},
		{time.Date(2027, 1, 1, 3, 0, 0, 0, time.UTC), false, "2027-01-01", "2027-01"},
	} {
		d := mustDecision(t, p, TransferRequest{Direction: Download, Now: tc.utc, RequestedBytes: 1024})
		if d.Allowed != tc.allowed || d.Day != tc.day || d.Month != tc.month || d.Zone != "Europe/Istanbul" ||
			(!d.Allowed && (d.Reason != OutsideWindow || d.GrantBytes != 0)) {
			t.Errorf("%s: %+v", tc.utc, d)
		}
	}
	// DST rollback repeats 01:30 local twice; both are inside the same
	// wall-clock window and the same local day (not two quota buckets).
	s.Transfer = TransferSettings{TimeZone: "America/New_York", WindowEnabled: true, StartMinute: 60, EndMinute: 120}
	p = mustPolicy(t, s)
	first := mustDecision(t, p, TransferRequest{Direction: Upload, Now: time.Date(2026, 11, 1, 5, 30, 0, 0, time.UTC)})
	second := mustDecision(t, p, TransferRequest{Direction: Upload, Now: time.Date(2026, 11, 1, 6, 30, 0, 0, time.UTC)})
	end := mustDecision(t, p, TransferRequest{Direction: Upload, Now: time.Date(2026, 11, 1, 7, 0, 0, 0, time.UTC)})
	if !first.Allowed || !second.Allowed || first.PeriodKeys != second.PeriodKeys || end.Reason != OutsideWindow {
		t.Fatalf("DST repeated window: %+v %+v %+v", first, second, end)
	}
	// DST spring-forward omits the entire 02:00-03:00 local window.
	s.Transfer.StartMinute, s.Transfer.EndMinute = 120, 180
	p = mustPolicy(t, s)
	for _, h := range []int{6, 7} {
		d := mustDecision(t, p, TransferRequest{Direction: Upload, Now: time.Date(2026, 3, 8, h, 30, 0, 0, time.UTC)})
		if d.Reason != OutsideWindow {
			t.Fatalf("DST skipped window: %+v", d)
		}
	}
}

func TestTransferPolicyBudgetAndCaps(t *testing.T) {
	s := Settings{Profile: "custom", DownloadBytesPerSecond: 4 * MinRate, UploadBytesPerSecond: 3 * MinRate,
		Transfer: TransferSettings{DailyBytes: 1000, MonthlyBytes: 5000, BlockMetered: true, LiveBytesPerSecond: MinRate}}
	p := mustPolicy(t, s)
	req := TransferRequest{Direction: Download, Now: time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC), RequestedBytes: math.MaxInt64,
		Automatic: true, MeteredKnown: true, LiveKnown: true, ChannelBytesPerSecond: 2 * MinRate, JobBytesPerSecond: 3 * MinRate}
	keys, err := p.Period(req.Now)
	if err != nil {
		t.Fatal(err)
	}
	req.Usage = UsageSnapshot{Known: true, PeriodKeys: keys, DailyBytes: 900, MonthlyBytes: 4980}
	d := mustDecision(t, p, req)
	if !d.Allowed || d.GrantBytes != 20 || d.BytesPerSecond != 2*MinRate {
		t.Fatalf("tightest quota/rate: %+v", d)
	}
	req.Live = true
	if d = mustDecision(t, p, req); d.BytesPerSecond != MinRate {
		t.Fatalf("live cap: %+v", d)
	}
	req.Live = false
	req.Direction = Upload
	req.ChannelBytesPerSecond, req.JobBytesPerSecond = 0, 0
	if d = mustDecision(t, p, req); d.BytesPerSecond != 3*MinRate {
		t.Fatalf("upload cap: %+v", d)
	}
	req.Usage.MonthlyBytes = 5000
	if d = mustDecision(t, p, req); d.Reason != MonthlyQuotaReached || d.GrantBytes != 0 {
		t.Fatalf("monthly quota: %+v", d)
	}
	req.Usage.DailyBytes = 1000
	if d = mustDecision(t, p, req); d.Reason != DailyQuotaReached {
		t.Fatalf("daily quota: %+v", d)
	}
	req.Usage.DailyBytes, req.Usage.MonthlyBytes = 0, 0
	req.Metered = true
	if d = mustDecision(t, p, req); d.Reason != MeteredBlocked {
		t.Fatalf("metered: %+v", d)
	}
	req.MeteredKnown = false
	if d = mustDecision(t, p, req); d.Reason != MeteredUnknown {
		t.Fatalf("unknown metered: %+v", d)
	}
	req.Automatic = false
	if d = mustDecision(t, p, req); !d.Allowed {
		t.Fatalf("manual metered opt-in: %+v", d)
	}
	req.LiveKnown = false
	if d = mustDecision(t, p, req); d.Reason != LiveUnknown {
		t.Fatalf("unknown live: %+v", d)
	}
	req.LiveKnown = true
	for _, u := range []UsageSnapshot{
		{}, {Known: true, PeriodKeys: PeriodKeys{Zone: "Europe/Istanbul", Day: keys.Day, Month: keys.Month}},
		{Known: true, PeriodKeys: PeriodKeys{Zone: keys.Zone, Day: "2026-11-30", Month: keys.Month}},
		{Known: true, PeriodKeys: keys, DailyBytes: 10, MonthlyBytes: 1},
		{Known: true, PeriodKeys: keys, DailyBytes: -1},
	} {
		req.Usage = u
		if d = mustDecision(t, p, req); d.Reason != UsageUnavailable || d.GrantBytes != 0 {
			t.Errorf("invalid/stale usage %+v: %+v", u, d)
		}
	}
	// Very large reported totals cannot overflow remaining quota subtraction.
	req.Usage = UsageSnapshot{Known: true, PeriodKeys: keys, DailyBytes: math.MaxInt64, MonthlyBytes: math.MaxInt64}
	if d = mustDecision(t, p, req); d.Reason != DailyQuotaReached {
		t.Fatal(d)
	}
	s.Transfer = TransferSettings{}
	p = mustPolicy(t, s)
	req.Usage = UsageSnapshot{}
	if d = mustDecision(t, p, req); !d.Allowed || d.GrantBytes != MaxTransferChunkBytes {
		t.Fatalf("unlimited but bounded chunk: %+v", d)
	}
	req.RequestedBytes = 0
	if d = mustDecision(t, p, req); !d.Allowed || d.GrantBytes != 0 {
		t.Fatal(d)
	}
}

func TestTransferPolicyInvalidAndCanceled(t *testing.T) {
	p := mustPolicy(t, Default())
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	for _, req := range []TransferRequest{
		{Now: now}, {Direction: Download}, {Direction: Download, Now: now, RequestedBytes: -1},
		{Direction: Download, Now: now, ChannelBytesPerSecond: -1},
		{Direction: Download, Now: now, JobBytesPerSecond: MaxRate + 1},
	} {
		if _, err := p.Plan(context.Background(), req); !errors.Is(err, ErrInvalid) {
			t.Errorf("%+v: %v", req, err)
		}
	}
	req := TransferRequest{Direction: Download, Now: now}
	if _, err := (TransferPolicy{}).Plan(context.Background(), req); !errors.Is(err, ErrInvalid) {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := p.Plan(ctx, req); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, err := Default().PlanTransfer(ctx, req); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func BenchmarkTransferPolicyPlan(b *testing.B) {
	s := Default()
	s.Transfer = TransferSettings{TimeZone: "Europe/Istanbul", DailyBytes: MaxQuotaBytes, MonthlyBytes: MaxQuotaBytes, WindowEnabled: true, StartMinute: 0, EndMinute: 1439}
	p := mustPolicy(b, s)
	req := TransferRequest{Direction: Download, Now: time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC), RequestedBytes: MaxTransferChunkBytes}
	keys, err := p.Period(req.Now)
	if err != nil {
		b.Fatal(err)
	}
	req.Usage = UsageSnapshot{Known: true, PeriodKeys: keys}
	ctx := context.Background()
	b.ReportAllocs()
	for b.Loop() {
		d, err := p.Plan(ctx, req)
		if err != nil || !d.Allowed || d.GrantBytes != MaxTransferChunkBytes {
			b.Fatal(d, err)
		}
	}
}
