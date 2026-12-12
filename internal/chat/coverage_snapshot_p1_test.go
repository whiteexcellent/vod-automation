package chat

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"
)

func TestP1LongCoverageProvenanceAndOmittedGapTotals(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "chat.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	end := start.Add(18 * time.Hour)
	for i := 0; i < 105; i++ {
		m := Message{Channel: "fixture", ID: fmt.Sprintf("msg-%d", i), Timestamp: start.Add(time.Minute + time.Duration(i)*10*time.Minute), Source: "imported"}
		if i%2 == 0 {
			m.Source = "official_webhook"
			m.EventID = fmt.Sprintf("evt-%d", i)
		}
		if _, err = s.Append(ctx, m); err != nil {
			t.Fatal(err)
		}
	}
	c, err := s.Coverage(ctx, "fixture", start, end)
	if err != nil || c.Complete || c.ObservedCount != 105 || c.OfficialCount != 53 || c.ImportedCount != 52 || c.OtherSourceCount != 0 || c.InteriorGapCount != 104 || c.OmittedInteriorGaps != 4 || !c.Truncated || len(c.Unobserved) != 102 || c.UnobservedMS != end.Sub(start).Milliseconds() {
		t.Fatalf("long coverage %+v %v", c, err)
	}
	empty, err := s.Coverage(ctx, "absent", start, end)
	if err != nil || empty.Complete || empty.ObservedCount != 0 || empty.UnobservedMS != end.Sub(start).Milliseconds() || len(empty.Unobserved) != 1 {
		t.Fatalf("empty %+v %v", empty, err)
	}
}

func TestP1ArchiveSnapshotDoesNotBlockSameStoreWriter(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "chat.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	m := Message{Channel: "fixture", ID: "a", Timestamp: start, Source: "imported"}
	if _, err = s.Append(ctx, m); err != nil {
		t.Fatal(err)
	}
	err = s.WithArchiveSnapshot(ctx, func(r ArchiveReader) error {
		// The snapshot must already be pinned at callback entry.
		m.ID = "b"
		m.Timestamp = start.Add(time.Second)
		if _, e := s.Append(ctx, m); e != nil {
			return e
		}
		rows, _, e := r.Range(ctx, "fixture", start, start.Add(time.Minute), Cursor{}, 10)
		if e != nil || len(rows) != 1 || rows[0].ID != "a" {
			t.Fatalf("snapshot changed %+v %v", rows, e)
		}
		c, e := r.Coverage(ctx, "fixture", start, start.Add(time.Minute))
		if e != nil || c.ObservedCount != 1 || c.Complete {
			t.Fatalf("incoherent coverage %+v %v", c, e)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	c, err := s.Coverage(ctx, "fixture", start, start.Add(time.Minute))
	if err != nil || c.ObservedCount != 2 {
		t.Fatalf("new snapshot %+v %v", c, err)
	}
}
