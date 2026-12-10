package chat

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestArchiveDedupPaginationAndCoverage(t *testing.T) {
	ctx := context.Background()
	s, e := Open(ctx, filepath.Join(t.TempDir(), "chat.sqlite"))
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	m := Message{Channel: "Example", ID: "a", EventID: "evt1", UserID: "9007199254740993", Username: "user", Content: "hello", Timestamp: start.Add(time.Second), Source: "official_webhook"}
	if new, e := s.Append(ctx, m); e != nil || !new {
		t.Fatalf("first: %v %v", new, e)
	}
	if new, e := s.Append(ctx, m); e != nil || new {
		t.Fatalf("duplicate: %v %v", new, e)
	}
	bad := m
	bad.ID = "b"
	if _, e = s.Append(ctx, bad); !errors.Is(e, ErrConflict) {
		t.Fatalf("reused delivery: %v", e)
	}
	bad = m
	bad.Content = "changed"
	if _, e = s.Append(ctx, bad); !errors.Is(e, ErrConflict) {
		t.Fatalf("conflicting message: %v", e)
	}
	m.ID = "b"
	m.EventID = "evt2"
	if new, e := s.Append(ctx, m); e != nil || !new {
		t.Fatalf("second: %v %v", new, e)
	}
	m.ID = "c"
	m.EventID = "evt3"
	m.Timestamp = start.Add(3 * time.Second)
	if _, e = s.Append(ctx, m); e != nil {
		t.Fatal(e)
	}
	page, next, e := s.Range(ctx, "example", start, start.Add(5*time.Second), Cursor{}, 1)
	if e != nil || len(page) != 1 || page[0].ID != "a" || page[0].OffsetMS != 1000 || page[0].UserID != "9007199254740993" || next == nil {
		t.Fatalf("page %v %v %v", page, next, e)
	}
	page, next, e = s.Range(ctx, "example", start, start.Add(5*time.Second), *next, 2)
	if e != nil || len(page) != 2 || page[0].ID != "b" || page[1].ID != "c" || next != nil {
		t.Fatalf("page2 %v %v %v", page, next, e)
	}
	coverage, e := s.Coverage(ctx, "example", start, start.Add(5*time.Second))
	if e != nil || coverage.Complete || coverage.ObservedCount != 3 {
		t.Fatalf("coverage %v %v", coverage, e)
	}
	var out bytes.Buffer
	if e = s.ExportJSONL(ctx, &out, "example", start, start.Add(5*time.Second)); e != nil {
		t.Fatal(e)
	}
	s2, e := Open(ctx, filepath.Join(t.TempDir(), "copy.sqlite"))
	if e != nil {
		t.Fatal(e)
	}
	defer s2.Close()
	if r, e := s2.ImportJSONL(ctx, strings.NewReader(out.String())); e != nil || r.Inserted != 3 {
		t.Fatalf("import %v %v", r, e)
	}
	if r, e := s2.ImportJSONL(ctx, strings.NewReader(out.String())); e != nil || r.Duplicates != 3 {
		t.Fatalf("retry %v %v", r, e)
	}
}

func TestEscapedArchiveRoundTrip(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "chat.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	metadata := json.RawMessage(`["` + strings.Repeat("<", 16000) + `"]`)
	m := Message{Channel: "example", ID: "large", EventID: "evt1", UserID: "9007199254740993", Username: "test", Content: strings.Repeat("\x00", 16384), Timestamp: start, Source: "official_webhook", Badges: metadata, Emotes: metadata}
	if inserted, err := s.Append(ctx, m); err != nil || !inserted {
		t.Fatalf("append: %v %v", inserted, err)
	}
	var out bytes.Buffer
	if err = s.ExportJSONL(ctx, &out, "example", start, start.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if out.Len() <= 256<<10 || out.Len() >= maxJSONLLineBytes {
		t.Fatalf("fixture did not exercise the encoded bound: %d", out.Len())
	}
	copyStore, err := Open(ctx, filepath.Join(t.TempDir(), "copy.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer copyStore.Close()
	if result, err := copyStore.ImportJSONL(ctx, bytes.NewReader(out.Bytes())); err != nil || result.Inserted != 1 || result.FailedLine != 0 {
		t.Fatalf("reimport: %+v %v", result, err)
	}
	items, _, err := copyStore.Range(ctx, "example", start, start.Add(time.Second), Cursor{}, 5)
	if err != nil || len(items) != 1 {
		t.Fatalf("range: %v %v", len(items), err)
	}
	got := items[0]
	if got.Content != m.Content || got.UserID != m.UserID || got.Source != "imported" || got.EventID != "" {
		t.Fatal("roundtrip lost identity, content or import provenance")
	}
	for _, raw := range []json.RawMessage{got.Badges, got.Emotes} {
		var values []string
		if json.Unmarshal(raw, &values) != nil || len(values) != 1 || values[0] != strings.Repeat("<", 16000) {
			t.Fatal("roundtrip lost metadata")
		}
	}
	if result, err := copyStore.ImportJSONL(ctx, bytes.NewReader(out.Bytes())); err != nil || result.Duplicates != 1 {
		t.Fatalf("retry: %+v %v", result, err)
	}
}

func TestImportPhysicalFailureLineAndRetry(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "chat.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	makeLine := func(id string) string {
		b, err := json.Marshal(Message{Channel: "example", ID: id, EventID: "not-trusted", Username: "sample", Content: "message", Timestamp: start, Source: "official_webhook"})
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	first := makeLine("first")
	last := makeLine("last")
	bad := strings.Replace(makeLine("bad"), "message\"", "invalid\xff\"", 1)
	result, err := s.ImportJSONL(ctx, strings.NewReader(first+"\n \n"+bad+"\n"+last+"\n"))
	if !errors.Is(err, ErrInvalid) || result != (ImportResult{Inserted: 1, Lines: 2, FailedLine: 3}) || !strings.Contains(err.Error(), "line 3") {
		t.Fatalf("bad UTF-8: %+v %v", result, err)
	}
	result, err = s.ImportJSONL(ctx, strings.NewReader(first+"\n \n"+last+"\n"))
	if err != nil || result != (ImportResult{Inserted: 1, Duplicates: 1, Lines: 2}) {
		t.Fatalf("retry: %+v %v", result, err)
	}
	result, err = s.ImportJSONL(ctx, strings.NewReader(first+"\n"+strings.Repeat("x", maxJSONLLineBytes)+"\n"))
	if err == nil || result != (ImportResult{Duplicates: 1, Lines: 1, FailedLine: 2}) || !strings.Contains(err.Error(), "line 2") {
		t.Fatalf("oversized line: %+v %v", result, err)
	}
	rows, _, err := s.Range(ctx, "example", start, start.Add(time.Second), Cursor{}, 5)
	if err != nil || len(rows) != 2 || rows[0].ID != "first" || rows[1].ID != "last" || rows[0].Source != "imported" || rows[0].EventID != "" {
		t.Fatalf("stored rows: %+v %v", rows, err)
	}
}

func TestCoverageBoundsAndOrderedTruncation(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "chat.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	first := start.Add(time.Minute)
	last := first.Add(102 * 6 * time.Minute)
	end := last.Add(time.Minute)
	for i := 0; i <= 102; i++ {
		m := Message{Channel: "example", ID: fmt.Sprintf("%03d", i), Content: "fixture", Timestamp: first.Add(time.Duration(i) * 6 * time.Minute), Source: "imported"}
		if _, err = s.Append(ctx, m); err != nil {
			t.Fatal(err)
		}
	}
	for _, m := range []Message{
		{Channel: "example", ID: "same-time", Timestamp: first, Source: "imported"},
		{Channel: "example", ID: "end-excluded", Timestamp: end, Source: "imported"},
		{Channel: "other", ID: "unrelated", Timestamp: first.Add(time.Minute), Source: "imported"},
	} {
		if _, err = s.Append(ctx, m); err != nil {
			t.Fatal(err)
		}
	}
	c, err := s.Coverage(ctx, "EXAMPLE", start, end)
	if err != nil || c.Complete || c.ObservedCount != 104 || !c.Truncated || c.First == nil || !c.First.Equal(first) || c.Last == nil || !c.Last.Equal(last) || len(c.Unobserved) != 102 {
		t.Fatalf("coverage: %+v %v", c, err)
	}
	if g := c.Unobserved[0]; g.Reason != "before_first_observation" || !g.Start.Equal(start) || !g.End.Equal(first) {
		t.Fatalf("first gap: %+v", g)
	}
	for i := 1; i <= 100; i++ {
		g := c.Unobserved[i]
		if g.Reason != "silence_or_delivery_gap" || !g.Start.Equal(first.Add(time.Duration(i-1)*6*time.Minute)) || !g.End.Equal(first.Add(time.Duration(i)*6*time.Minute)) {
			t.Fatalf("internal gap %d: %+v", i, g)
		}
	}
	if g := c.Unobserved[101]; g.Reason != "after_last_observation" || !g.Start.Equal(last) || !g.End.Equal(end) {
		t.Fatalf("last gap: %+v", g)
	}
	empty, err := s.Coverage(ctx, "empty", start, end)
	if err != nil || empty.Complete || empty.ObservedCount != 0 || empty.First != nil || empty.Last != nil || len(empty.Unobserved) != 1 || empty.Unobserved[0].Reason != "no_observations" {
		t.Fatalf("empty coverage: %+v %v", empty, err)
	}
}
func TestSignedEndReplacesObservedBound(t *testing.T) {
	ctx := context.Background()
	s, e := Open(ctx, filepath.Join(t.TempDir(), "chat.sqlite"))
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	stream := Stream{Channel: "example", BroadcasterID: "42", StartedAt: start, LastObserved: start.Add(time.Minute), Title: "test"}
	if e = s.ObserveStream(ctx, stream, true, ""); e != nil {
		t.Fatal(e)
	}
	stream.LastObserved = start.Add(5 * time.Minute)
	if e = s.ObserveStream(ctx, stream, false, ""); e != nil {
		t.Fatal(e)
	}
	rows, e := s.Streams(ctx, "example", 10)
	if e != nil || len(rows) != 1 || rows[0].EndSource != "observed_offline" {
		t.Fatalf("observed %v %v", rows, e)
	}
	end := start.Add(4 * time.Minute)
	stream.EndedAt = &end
	stream.EndSource = "signed_webhook"
	if e = s.ObserveStream(ctx, stream, false, "end1"); e != nil {
		t.Fatal(e)
	}
	if e = s.ObserveStream(ctx, stream, false, "end1"); e != nil {
		t.Fatal(e)
	}
	rows, e = s.Streams(ctx, "example", 10)
	if e != nil || len(rows) != 1 || rows[0].EndedAt == nil || !rows[0].EndedAt.Equal(end) || rows[0].EndSource != "signed_webhook" {
		t.Fatalf("signed %v %v", rows, e)
	}
}

func TestStreamObservationsPreserveExactEndAndRejectConflicts(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "chat.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	stream := Stream{Channel: "example", BroadcasterID: "42", StartedAt: start, LastObserved: start.Add(time.Minute), Title: "original"}
	observe := func(value Stream, live bool, event string) {
		t.Helper()
		if err := s.ObserveStream(ctx, value, live, event); err != nil {
			t.Fatal(err)
		}
	}
	row := func() Stream {
		t.Helper()
		rows, err := s.Streams(ctx, "EXAMPLE", 10)
		if err != nil || len(rows) != 1 {
			t.Fatalf("rows: %+v %v", rows, err)
		}
		return rows[0]
	}
	observe(stream, true, "")
	offline := stream
	offline.LastObserved = start.Add(3 * time.Minute)
	observe(offline, false, "")
	stale := stream
	stale.Title = "stale title"
	observe(stale, true, "")
	if got := row(); got.EndSource != "observed_offline" || got.Title != "original" {
		t.Fatalf("stale observation replaced a later one: %+v", got)
	}
	resumed := stream
	resumed.Title = "new observation"
	resumed.LastObserved = start.Add(4 * time.Minute)
	observe(resumed, true, "")
	if got := row(); got.EndedAt != nil || got.EndSource != "" || got.Title != resumed.Title || got.VODStatus != "stream_open_or_unknown" {
		t.Fatalf("later live observation did not clear polling bound: %+v", got)
	}
	exact := resumed
	end := start.Add(5 * time.Minute)
	exact.EndedAt = &end
	exact.EndSource = "signed_webhook"
	exact.LastObserved = start.Add(6 * time.Minute)
	observe(exact, false, "end-one")
	resumed.LastObserved = start.Add(7 * time.Minute)
	observe(resumed, true, "")
	if got := row(); got.EndedAt == nil || !got.EndedAt.Equal(end) || got.EndSource != "signed_webhook" || got.VODStatus != "unverified" {
		t.Fatalf("signed end was lost: %+v", got)
	}
	otherEnd := end.Add(time.Second)
	conflict := exact
	conflict.EndedAt = &otherEnd
	if err = s.ObserveStream(ctx, conflict, false, "end-two"); !errors.Is(err, ErrConflict) {
		t.Fatalf("incompatible signed end: %v", err)
	}
	// A failed delivery must not be consumed; a corrected event with the
	// same ID can still be accepted without changing the exact end.
	var consumed int
	if err = s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM stream_events WHERE event_id=?", "end-two").Scan(&consumed); err != nil || consumed != 0 {
		t.Fatalf("conflicting event was consumed: %d %v", consumed, err)
	}
	observe(exact, false, "end-two")
	conflict = resumed
	conflict.BroadcasterID = "43"
	if err = s.ObserveStream(ctx, conflict, true, "identity-conflict"); !errors.Is(err, ErrConflict) {
		t.Fatalf("incompatible broadcaster: %v", err)
	}
	if got := row(); got.BroadcasterID != "42" || got.EndedAt == nil || !got.EndedAt.Equal(end) {
		t.Fatalf("conflict altered stream: %+v", got)
	}
}
