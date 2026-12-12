package chat

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func TestP0SignedCompletedStreamEvidenceExactAndRestart(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "chat.sqlite")
	s, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Date(2026, 1, 1, 0, 0, 0, 123456789, time.UTC)
	end := start.Add(10*time.Minute + 300*time.Nanosecond)
	signed := Stream{Channel: "fixture", BroadcasterID: "9007199254740993", Title: "fixture", StartedAt: start, EndedAt: &end, EndSource: "signed_webhook", LastObserved: end.Add(time.Minute)}
	// A signed end can arrive before its corresponding start.
	if err = s.ObserveStream(ctx, signed, false, "end"); err != nil {
		t.Fatal(err)
	}
	live := signed
	live.EndedAt = nil
	live.EndSource = ""
	live.LastObserved = end.Add(2 * time.Minute)
	if err = s.ObserveStream(ctx, live, true, "late-start"); err != nil {
		t.Fatal(err)
	}
	if err = s.ObserveStream(ctx, signed, false, "end"); err != nil {
		t.Fatal(err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	got, err := s.MatchCompletedStream(ctx, "fixture", signed.BroadcasterID, start, end)
	if err != nil || got.EndedAt == nil || !got.EndedAt.Equal(end) || !got.StartedAt.Equal(start) || got.EndSource != "signed_webhook" || got.VODStatus != "unverified" {
		t.Fatalf("exact signed match %+v %v", got, err)
	}
	rows, err := s.Streams(ctx, "fixture", 20)
	if err != nil || len(rows) != 1 || !rows[0].StartedAt.Equal(start) || !rows[0].EndedAt.Equal(end) {
		t.Fatalf("exact API time %+v %v", rows, err)
	}
	for _, tc := range []struct {
		channel, bid string
		start, end   time.Time
	}{
		{"other", signed.BroadcasterID, start, end},
		{"fixture", "9007199254740992", start, end},
		{"fixture", signed.BroadcasterID, start.Truncate(time.Millisecond), end},
		{"fixture", signed.BroadcasterID, start, end.Add(time.Nanosecond)},
	} {
		if _, err = s.MatchCompletedStream(ctx, tc.channel, tc.bid, tc.start, tc.end); !errors.Is(err, ErrConflict) {
			t.Fatalf("unsafe match %+v: %v", tc, err)
		}
	}
	// A changed payload under an already consumed ID is a durable conflict,
	// not a successful idempotent acknowledgement or a replacement.
	bad := signed
	bad.Title = "incompatible delivery"
	if err = s.ObserveStream(ctx, bad, false, "end"); !errors.Is(err, ErrConflict) {
		t.Fatalf("changed delivery %v", err)
	}
	if _, err = s.MatchCompletedStream(ctx, "fixture", signed.BroadcasterID, start, end); !errors.Is(err, ErrConflict) {
		t.Fatalf("conflict did not block association %v", err)
	}
	rows, err = s.Streams(ctx, "fixture", 20)
	if err != nil || len(rows) != 1 || rows[0].Title != "fixture" || rows[0].VODStatus != "lifecycle_conflict" {
		t.Fatalf("original evidence changed %+v %v", rows, err)
	}
}

func TestP0SignedStreamGapBoundsAndOverlap(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "chat.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	bid := "42"
	observe := func(start time.Time, end *time.Time, when time.Time, event string) {
		t.Helper()
		v := Stream{Channel: "fixture", BroadcasterID: bid, StartedAt: start, EndedAt: end, LastObserved: when}
		if end != nil {
			v.EndSource = "signed_webhook"
		}
		if e := s.ObserveStream(ctx, v, end == nil, event); e != nil {
			t.Fatal(e)
		}
	}
	older := base
	later := base.Add(time.Hour)
	laterEnd := later.Add(time.Hour)
	observe(later, &laterEnd, laterEnd.Add(time.Second), "later-end")
	// The delayed start establishes an earlier stream but cannot invent its
	// exact end. A subsequent known start is only an upper bound.
	observe(older, nil, laterEnd.Add(time.Minute), "older-start")
	rows, e := s.Streams(ctx, "fixture", 10)
	if e != nil || len(rows) != 2 || rows[1].EndSource != "observed_superseded" || !rows[1].EndedAt.Equal(later) {
		t.Fatalf("gap bounds %+v %v", rows, e)
	}
	if _, e = s.MatchCompletedStream(ctx, "fixture", bid, older, later); !errors.Is(e, ErrConflict) {
		t.Fatalf("inferred bound treated as exact %v", e)
	}
	if _, e = s.MatchCompletedStream(ctx, "fixture", bid, later, laterEnd); e != nil {
		t.Fatalf("bounded later stream not matchable %v", e)
	}
	// Actual signed adjacent endpoint is safe.
	observe(older, &later, laterEnd.Add(2*time.Minute), "older-end")
	if _, e = s.MatchCompletedStream(ctx, "fixture", bid, later, laterEnd); e != nil {
		t.Fatalf("exact adjacency rejected %v", e)
	}
	// A same-millisecond, sub-ms overlap must not be rounded away.
	next := laterEnd.Add(-100 * time.Nanosecond)
	nextEnd := laterEnd.Add(time.Hour)
	observe(next, &nextEnd, nextEnd.Add(time.Second), "overlap-end")
	if _, e = s.MatchCompletedStream(ctx, "fixture", bid, later, laterEnd); !errors.Is(e, ErrConflict) {
		t.Fatalf("sub-ms overlap allowed %v", e)
	}
	if _, e = s.MatchCompletedStream(ctx, "fixture", bid, next, nextEnd); !errors.Is(e, ErrConflict) {
		t.Fatalf("reverse overlap allowed %v", e)
	}
}

func TestP0StreamDeliveryCrossEventAndLegacyMigration(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "chat.sqlite")
	s, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	end := base.Add(time.Hour)
	v := Stream{Channel: "fixture", BroadcasterID: "42", StartedAt: base, EndedAt: &end, LastObserved: end, EndSource: "signed_webhook"}
	msg := Message{Channel: "fixture", ID: "msg", EventID: "chat", UserID: "42", Timestamp: base, Source: "official_webhook"}
	if _, err = s.Append(ctx, msg); err != nil {
		t.Fatal(err)
	}
	if err = s.ObserveStream(ctx, v, false, "chat"); !errors.Is(err, ErrConflict) {
		t.Fatalf("cross event reused %v", err)
	}
	if err = s.ObserveStream(ctx, v, false, "stream"); err != nil {
		t.Fatal(err)
	}
	msg.EventID = "stream"
	msg.ID = "second"
	if _, err = s.Append(ctx, msg); !errors.Is(err, ErrConflict) {
		t.Fatalf("stream ID reused by chat %v", err)
	}
	// Recreate a legacy archive with ID-only delivery evidence.
	for _, q := range []string{"DROP TABLE stream_event_evidence", "DROP TABLE stream_lifecycle_conflicts", "PRAGMA user_version=0"} {
		if _, err = s.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var version int
	if err = s.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != 1 {
		t.Fatalf("schema %d %v", version, err)
	}
	if _, err = s.MatchCompletedStream(ctx, "fixture", "42", base, end); !errors.Is(err, ErrConflict) {
		t.Fatalf("legacy end falsely exact %v", err)
	}
	if err = s.ObserveStream(ctx, v, false, "stream"); !errors.Is(err, ErrConflict) {
		t.Fatalf("legacy ID falsely authenticated %v", err)
	}
	if err = s.ObserveStream(ctx, v, false, "new-signed-evidence"); err != nil {
		t.Fatal(err)
	}
	if _, err = s.MatchCompletedStream(ctx, "fixture", "42", base, end); err != nil {
		t.Fatalf("fresh exact evidence unavailable %v", err)
	}
}

func TestP0OfflinePollingResponseDoesNotCloseLaterLive(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "chat.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	live := Stream{Channel: "fixture", BroadcasterID: "42", StartedAt: base, LastObserved: base.Add(2 * time.Minute)}
	if err = s.ObserveStream(ctx, live, true, ""); err != nil {
		t.Fatal(err)
	}
	offline := Stream{Channel: "fixture", BroadcasterID: "42", ObservationStarted: base.Add(time.Minute), LastObserved: base.Add(3 * time.Minute)}
	if err = s.ObserveStream(ctx, offline, false, ""); err != nil {
		t.Fatal(err)
	}
	rows, err := s.Streams(ctx, "fixture", 10)
	if err != nil || len(rows) != 1 || rows[0].EndedAt != nil {
		t.Fatalf("stale offline response closed newer live %+v %v", rows, err)
	}
}
