package chat

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestP1ChatLiteralFilterArchiveRoundTrip(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "archive.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	base := Message{Channel: "example", UserID: "9007199254740993", Username: "Viewer", Content: "literal %_' OR 1=1 --", Timestamp: start, Color: "#ABCD12", Badges: json.RawMessage(`[{"type":"moderator","text":"Mod","count":1}]`), Emotes: json.RawMessage(`[{"emote_id":"9007199254740993","positions":[{"s":0,"e":2}]}]`), Source: "official_webhook"}
	add := func(id, username, content, channel string, offset time.Duration) {
		t.Helper()
		m := base
		m.ID = id
		m.EventID = "delivery-" + id
		m.Username = username
		m.Content = content
		m.Channel = channel
		m.Timestamp = start.Add(offset)
		if ok, e := s.Append(ctx, m); e != nil || !ok {
			t.Fatalf("append %v %v", ok, e)
		}
	}
	add("a", base.Username, base.Content, base.Channel, time.Millisecond)
	add("b", base.Username, base.Content, base.Channel, time.Millisecond)
	add("c", "viewer", base.Content, base.Channel, time.Millisecond)
	add("d", "Viewer2", base.Content, base.Channel, time.Millisecond)
	add("e", base.Username, "ordinary text", base.Channel, time.Millisecond)
	add("f", base.Username, base.Content, "other", time.Millisecond)
	add("g", base.Username, base.Content, base.Channel, time.Second)
	filter := Filter{Username: "Viewer", Text: "%_' OR 1=1 --"}
	first, next, err := s.RangeFiltered(ctx, "EXAMPLE", start, start.Add(time.Second), Cursor{}, 1, filter)
	if err != nil || len(first) != 1 || first[0].ID != "a" || next == nil || first[0].OffsetMS != 1 {
		t.Fatalf("first %+v %v %v", first, next, err)
	}
	second, next, err := s.RangeFiltered(ctx, "example", start, start.Add(time.Second), *next, 1, filter)
	if err != nil || len(second) != 1 || second[0].ID != "b" || next != nil {
		t.Fatalf("second %+v %v %v", second, next, err)
	}
	var buf bytes.Buffer
	if err = s.ExportJSONLFiltered(ctx, &buf, "example", start, start.Add(time.Second), filter); err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		var row Positioned
		if e := json.Unmarshal([]byte(line), &row); e != nil || row.EventID == "" || row.UserID != base.UserID || row.Source != "official_webhook" || row.Color != base.Color || string(row.Badges) != string(base.Badges) || string(row.Emotes) != string(base.Emotes) || row.OffsetMS != 1 {
			t.Fatalf("metadata lost %+v %v", row, e)
		}
	}
	copyDB, err := Open(ctx, filepath.Join(t.TempDir(), "copy.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer copyDB.Close()
	result, err := copyDB.ImportJSONL(ctx, bytes.NewReader(buf.Bytes()))
	if err != nil || result.Inserted != 2 {
		t.Fatalf("import %+v %v", result, err)
	}
	got, _, err := copyDB.RangeFiltered(ctx, "example", start, start.Add(time.Second), Cursor{}, 10, filter)
	if err != nil || len(got) != 2 || got[0].Source != "imported" || got[0].EventID != "" || string(got[0].Badges) != string(base.Badges) || string(got[0].Emotes) != string(base.Emotes) {
		t.Fatalf("archive roundtrip %+v %v", got, err)
	}
	for _, f := range []Filter{{Username: strings.Repeat("a", 129)}, {Text: strings.Repeat("a", 1025)}, {Text: "bad\x00"}, {Username: "\xff"}} {
		if _, _, e := s.RangeFiltered(ctx, "example", start, start.Add(time.Second), Cursor{}, 10, f); !errors.Is(e, ErrInvalid) {
			t.Fatalf("invalid filter %+v %v", f, e)
		}
	}
	coverage, err := s.Coverage(ctx, "example", start, start.Add(time.Second))
	if err != nil || coverage.Complete || coverage.ObservedCount != 5 {
		t.Fatalf("filter changed coverage %+v %v", coverage, err)
	}
}

func TestP1ArchiveSnapshotIsStableAcrossPages(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "chat.sqlite")
	s, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	writer, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	m := Message{Channel: "example", ID: "a", Username: "u", Content: "hello", Timestamp: start, Source: "imported"}
	if _, err = s.Append(ctx, m); err != nil {
		t.Fatal(err)
	}
	m.ID = "c"
	if _, err = s.Append(ctx, m); err != nil {
		t.Fatal(err)
	}
	err = s.WithArchiveSnapshot(ctx, func(r ArchiveReader) error {
		page, next, e := r.RangeFiltered(ctx, "example", start, start.Add(time.Second), Cursor{}, 1, Filter{Username: "u"})
		if e != nil || len(page) != 1 || next == nil || page[0].ID != "a" {
			t.Fatalf("first %+v %v %v", page, next, e)
		}
		m.ID = "b"
		if _, e = writer.Append(ctx, m); e != nil {
			t.Fatal(e)
		}
		page, next, e = r.Range(ctx, "example", start, start.Add(time.Second), *next, 10)
		if e != nil || len(page) != 1 || page[0].ID != "c" || next != nil {
			t.Fatalf("snapshot changed %+v %v %v", page, next, e)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	rows, _, err := s.Range(ctx, "example", start, start.Add(time.Second), Cursor{}, 10)
	if err != nil || len(rows) != 3 || rows[1].ID != "b" {
		t.Fatalf("new snapshot %+v %v", rows, err)
	}
}
