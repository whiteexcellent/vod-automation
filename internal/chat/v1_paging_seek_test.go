package chat

import (
	"context"
	"errors"
	"math"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func TestV1ChatCursorSeekPreservesWindowAndLiteralFilters(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "chat.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.FixedZone("UTC+3", 3*3600))
	end := start.Add(5 * time.Millisecond)
	const literal = "100%_literal' OR 1=1"
	const identity = "18446744073709551615"
	type fixture struct {
		id, channel, username, text string
		ms                          int64
	}
	for _, f := range []fixture{
		{"before", "example", "Viewer", literal, -1},
		{"start", "example", "Viewer", literal, 0},
		{"a", "example", "Viewer", literal, 2},
		{"b", "example", "viewer", literal, 2},
		{"c", "example", "Viewer", literal, 2},
		{"d", "example", "Viewer", "100XYliteral' OR 1=1", 2},
		{"z", "other", "Viewer", literal, 2},
		{"later", "example", "Viewer", literal, 4},
		{"end", "example", "Viewer", literal, 5},
	} {
		m := Message{Channel: f.channel, ID: f.id, UserID: identity, Username: f.username, Content: f.text, Timestamp: start.Add(time.Duration(f.ms) * time.Millisecond), Source: "imported"}
		if inserted, e := s.Append(ctx, m); e != nil || !inserted {
			t.Fatalf("append %s: %t %v", f.id, inserted, e)
		}
	}
	filter := Filter{Username: "Viewer", Text: literal}
	tests := []struct {
		name    string
		after   Cursor
		filter  Filter
		want    []string
		offsets []int64
	}{
		{"first", Cursor{}, Filter{}, []string{"start", "a", "b", "c", "d", "later"}, []int64{0, 2, 2, 2, 2, 4}},
		{"before interval", Cursor{TimestampMS: start.UnixMilli() - 1, ID: "zzzz"}, Filter{}, []string{"start", "a", "b", "c", "d", "later"}, []int64{0, 2, 2, 2, 2, 4}},
		{"start tie", Cursor{TimestampMS: start.UnixMilli(), ID: "start"}, Filter{}, []string{"a", "b", "c", "d", "later"}, []int64{2, 2, 2, 2, 4}},
		{"interior tie", Cursor{TimestampMS: start.UnixMilli() + 2, ID: "a"}, Filter{}, []string{"b", "c", "d", "later"}, []int64{2, 2, 2, 4}},
		{"interior nonexistent id", Cursor{TimestampMS: start.UnixMilli() + 2, ID: "bb"}, Filter{}, []string{"c", "d", "later"}, []int64{2, 2, 4}},
		{"interior filtered", Cursor{TimestampMS: start.UnixMilli() + 2, ID: "a"}, filter, []string{"c", "later"}, []int64{2, 4}},
		{"empty millisecond", Cursor{TimestampMS: start.UnixMilli() + 3, ID: "anything"}, Filter{}, []string{"later"}, []int64{4}},
		{"exclusive end", Cursor{TimestampMS: end.UnixMilli()}, Filter{}, nil, nil},
		{"after end", Cursor{TimestampMS: end.UnixMilli() + 1}, filter, nil, nil},
		{"max cursor", Cursor{TimestampMS: math.MaxInt64}, Filter{}, nil, nil},
		{"min cursor", Cursor{TimestampMS: math.MinInt64}, filter, []string{"start", "a", "c", "later"}, []int64{0, 2, 2, 4}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cursor := tc.after
			var got []string
			var offsets []int64
			// Page size one forces a new seek on every row, including ties.
			for i := 0; i <= len(tc.want); i++ {
				page, next, e := s.RangeFiltered(ctx, "EXAMPLE", start, end, cursor, 1, tc.filter)
				if e != nil {
					t.Fatal(e)
				}
				if len(page) > 1 {
					t.Fatal("page limit violated")
				}
				for _, row := range page {
					if row.UserID != identity || row.Timestamp.Location() != time.UTC || row.Timestamp.UnixMilli() != start.UnixMilli()+row.OffsetMS {
						t.Fatalf("lost precision/UTC: %+v", row)
					}
					got = append(got, row.ID)
					offsets = append(offsets, row.OffsetMS)
				}
				if next == nil {
					break
				}
				if len(page) != 1 || next.ID != page[0].ID || next.TimestampMS != page[0].Timestamp.UnixMilli() || *next == cursor {
					t.Fatalf("bad cursor: %+v", next)
				}
				cursor = *next
				if i == len(tc.want) {
					t.Fatal("cursor did not terminate")
				}
			}
			if !reflect.DeepEqual(got, tc.want) || !reflect.DeepEqual(offsets, tc.offsets) {
				t.Fatalf("got ids=%v offsets=%v want=%v offsets=%v", got, offsets, tc.want, tc.offsets)
			}
		})
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, _, err := s.RangeFiltered(canceled, "example", start, end, Cursor{TimestampMS: start.UnixMilli() + 2, ID: "a"}, 1, filter); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled cursor seek: %v", err)
	}
}

func TestV1ChatCursorSeekSnapshotStableAfterInteriorPage(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "chat.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	end := start.Add(10 * time.Second)
	add := func(id string, offset time.Duration) {
		t.Helper()
		if inserted, e := s.Append(ctx, Message{Channel: "example", ID: id, UserID: "9007199254740993", Username: "user", Content: "%_literal", Timestamp: start.Add(offset), Source: "imported"}); e != nil || !inserted {
			t.Fatalf("append %s: %t %v", id, inserted, e)
		}
	}
	add("a", 2*time.Second)
	add("c", 2*time.Second)
	add("d", 3*time.Second)
	filter := Filter{Username: "user", Text: "%_"}
	err = s.WithArchiveSnapshot(ctx, func(r ArchiveReader) error {
		page, next, e := r.RangeFiltered(ctx, "example", start, end, Cursor{}, 1, filter)
		if e != nil || len(page) != 1 || page[0].ID != "a" || page[0].OffsetMS != 2000 || next == nil {
			t.Fatalf("first page %+v %v %v", page, next, e)
		}
		add("b", 2*time.Second)
		add("e", 4*time.Second)
		page, next, e = r.RangeFiltered(ctx, "example", start, end, *next, 10, filter)
		if e != nil || len(page) != 2 || page[0].ID != "c" || page[1].ID != "d" || page[0].OffsetMS != 2000 || page[1].OffsetMS != 3000 || next != nil {
			t.Fatalf("unstable snapshot %+v %v %v", page, next, e)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	page, next, err := s.RangeFiltered(ctx, "example", start, end, Cursor{TimestampMS: start.UnixMilli() + 2000, ID: "a"}, 10, filter)
	if err != nil || len(page) != 4 || page[0].ID != "b" || page[1].ID != "c" || page[2].ID != "d" || page[3].ID != "e" || next != nil {
		t.Fatalf("live range %+v %v %v", page, next, err)
	}
}
