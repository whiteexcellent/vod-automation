package diagnostics

import (
	"testing"
	"time"
)

func TestHealthFreshnessAndIsolation(t *testing.T) {
	var s HealthStore
	now := time.Now()
	if s.Snapshot(now, time.Minute)[QueuePending].Value != nil {
		t.Fatal("unknown queue")
	}
	if err := s.Observe(QueuePending, 0, now, true); err != nil {
		t.Fatal(err)
	}
	x := s.Snapshot(now, time.Minute)[QueuePending]
	if x.State != "current" || *x.Value != 0 {
		t.Fatal(x)
	}
	*x.Value = 9
	if x = s.Snapshot(now.Add(time.Hour), time.Minute)[QueuePending]; x.State != "stale" || *x.Value != 0 {
		t.Fatal(x)
	}
	if err := s.Observe(SQLiteIntegrity, 0, now, false); err != nil {
		t.Fatal(err)
	}
	if x = s.Snapshot(now, time.Minute)[SQLiteIntegrity]; x.State != "unverified" || x.Value != nil {
		t.Fatal(x)
	}
}

func TestHealthSupportProjection(t *testing.T) {
	var s HealthStore
	now := time.Now()
	s.Observe(FFmpegReady, 0, now, true)
	s.Observe(DiskBytesFree, 1, now, true)
	s.Observe(DiskReserveBytes, 2, now, true)
	h := s.SupportView(now, time.Minute)
	if h.Disk != SupportDegraded || h.FFmpeg != SupportUnavailable || h.FFprobe != SupportUnknown {
		t.Fatal(h)
	}
	h = s.SupportView(now.Add(time.Hour), time.Minute)
	if h.Disk != SupportUnknown || h.Freshness != SupportStale {
		t.Fatal(h)
	}
}
