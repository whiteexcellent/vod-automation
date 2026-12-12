package chat

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/dbscaletest"
)

const v1ScaleUserID = "18446744073709551615"

func v1ScaleMessageID(i int) string { return fmt.Sprintf("%032d", i+1) }
func v1ScaleChannel(i, channels int) string {
	// Most messages remain on a hot channel so multi-million-row paging is
	// exercised; the remainder are spread across the other channel fixtures.
	if channels == 1 || i%10 != 0 {
		return "scale_hot"
	}
	return fmt.Sprintf("scale_%02d", 1+(i/10)%(channels-1))
}
func v1ScaleText(i int) string {
	if i%37 == 0 {
		return "synthetic rare marker"
	}
	return "synthetic archive message"
}
func v1ScaleUsername(i int) string { return fmt.Sprintf("user_%02d", i%17) }

// Opt-in synthetic scale. SQL batches seed actual migrated tables; measured
// paging, filtered paging and maintenance writes use production Store calls.
func TestV1ChatSQLiteScale(t *testing.T) {
	n, budget := dbscaletest.Config(t, "VOD_DB_SCALE_CHAT", 10000, 100000, 1000000, 5000000)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Minute)
	defer cancel()
	path := filepath.Join(t.TempDir(), "chat.db")
	s, err := Open(ctx, path)
	dbscaletest.Must(t, err)
	defer func() {
		if s != nil {
			s.Close()
		}
	}()
	dbscaletest.Pragmas(t, ctx, s.db, -2048)
	var version int
	dbscaletest.Must(t, s.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version))
	if version != 1 {
		t.Fatalf("schema=%d", version)
	}
	m := dbscaletest.NewMeter(t, ctx, s.db, path, budget)
	channels := 1
	if n >= 100000 {
		channels = 10
	}
	if n >= 1000000 {
		channels = 50
	}
	start := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	end := start.Add(time.Duration(n/3+2) * time.Millisecond)
	dbscaletest.BatchInsert(t, ctx, s.db, m, n, `INSERT INTO messages(channel,message_id,event_id,user_id,username,content,ts_ms,color,badges,emotes,source) VALUES(?,?,NULL,?,?,?,?,?,'[]','[]','imported')`, func(i int) []any {
		return []any{v1ScaleChannel(i, channels), v1ScaleMessageID(i), v1ScaleUserID, v1ScaleUsername(i), v1ScaleText(i), start.UnixMilli() + int64(i/3), ""}
	})
	t.Logf("fixture messages=%d channels=%d hot_channel_fraction~=90%% (100%% for smoke); three rows share timestamp", n, channels)

	filter := Filter{Username: "user_00", Text: "rare marker"}
	for _, f := range []Filter{{}, filter} {
		after := Cursor{TimestampMS: start.UnixMilli() + int64(n/6), ID: v1ScaleMessageID(n / 2)}
		query, args := rangeArchiveQuery("scale_hot", start, end, after, 500, f)
		label := "range"
		if f != (Filter{}) {
			label = "filtered range"
		}
		dbscaletest.Explain(t, ctx, s.db, label, query, "messages_time", args...)
		t.Logf("plan %s effective time lower=%v original=%d cursor=%d", label, args[1], start.UnixMilli(), after.TimestampMS)
	}
	for _, f := range []Filter{{}, filter} {
		var timings []time.Duration
		cursor := Cursor{}
		seen, expected := 0, 0
		match := func(i int) bool {
			return v1ScaleChannel(i, channels) == "scale_hot" && (f.Username == "" || v1ScaleUsername(i) == f.Username) && (f.Text == "" || strings.Contains(v1ScaleText(i), f.Text))
		}
		for {
			begin := time.Now()
			page, next, err := s.RangeFiltered(ctx, "scale_hot", start, end, cursor, 500, f)
			timings = append(timings, time.Since(begin))
			dbscaletest.Must(t, err)
			for _, p := range page {
				for expected < n && !match(expected) {
					expected++
				}
				if expected == n || p.ID != v1ScaleMessageID(expected) || p.Timestamp.Location() != time.UTC || p.OffsetMS != int64(expected/3) || p.UserID != v1ScaleUserID {
					t.Fatalf("range mismatch at %d: %+v", expected, p)
				}
				seen++
				expected++
			}
			m.Sample(t)
			if next == nil {
				break
			}
			if len(page) != 500 || *next == cursor || next.ID != page[len(page)-1].ID || next.TimestampMS != page[len(page)-1].Timestamp.UnixMilli() {
				t.Fatal("range cursor mismatch")
			}
			cursor = *next
		}
		for expected < n && !match(expected) {
			expected++
		}
		if expected != n {
			t.Fatalf("range skipped tail at %d", expected)
		}
		label := "chat_range_500"
		if f != (Filter{}) {
			label = "chat_filtered_500"
		}
		dbscaletest.Latency(t, label, timings)
		if quarter := len(timings) / 4; quarter > 0 {
			dbscaletest.Latency(t, label+"_first_quarter", timings[:quarter])
			dbscaletest.Latency(t, label+"_last_quarter", timings[len(timings)-quarter:])
		}
		t.Logf("%s validated_rows=%d", label, seen)
	}
	// Probe actual Append normalization, offset/UTC and exact decimal ID on
	// the wire; duplicate delivery must not add a row.
	precisionAt := end.Add(time.Second).In(time.FixedZone("UTC+3", 3*3600))
	precision := Message{Channel: "scale_hot", ID: "precision", EventID: "precision-event", UserID: v1ScaleUserID, Username: "precision", Content: "precision", Timestamp: precisionAt, Source: "official_webhook"}
	added, err := s.Append(ctx, precision)
	dbscaletest.Must(t, err)
	if !added {
		t.Fatal("precision insert missing")
	}
	added, err = s.Append(ctx, precision)
	dbscaletest.Must(t, err)
	if added {
		t.Fatal("duplicate appended")
	}
	checkPrecision := func() {
		page, next, err := s.Range(ctx, "scale_hot", precisionAt.Add(-time.Millisecond), precisionAt.Add(time.Millisecond), Cursor{}, 1)
		dbscaletest.Must(t, err)
		if len(page) != 1 || next != nil || page[0].ID != "precision" || page[0].UserID != v1ScaleUserID || page[0].Timestamp.Location() != time.UTC || !page[0].Timestamp.Equal(precisionAt) || page[0].OffsetMS != 1 {
			t.Fatal("precision range mismatch")
		}
		raw, err := json.Marshal(page[0])
		dbscaletest.Must(t, err)
		var wire map[string]any
		dbscaletest.Must(t, json.Unmarshal(raw, &wire))
		if wire["user_id"] != v1ScaleUserID {
			t.Fatalf("precision wire user_id=%v", wire["user_id"])
		}
	}
	checkPrecision()
	t.Log("precision: exact 20-digit unsigned decimal user ID as JSON string, UTC millisecond time, duplicate delivery idempotent")

	// Snapshot API itself must allow a concurrent writer on the primary
	// connection and keep its own old view until it returns.
	snapshotAt := precisionAt.Add(time.Second)
	snapshotMessage := Message{Channel: "scale_hot", ID: "snapshot-new", UserID: v1ScaleUserID, Timestamp: snapshotAt, Source: "imported"}
	dbscaletest.Must(t, s.WithArchiveSnapshot(ctx, func(reader ArchiveReader) error {
		page, _, err := reader.Range(ctx, "scale_hot", snapshotAt, snapshotAt.Add(time.Second), Cursor{}, 10)
		if err != nil || len(page) != 0 {
			return fmt.Errorf("snapshot initial page: %d %v", len(page), err)
		}
		added, err := s.Append(ctx, snapshotMessage)
		if err != nil || !added {
			return fmt.Errorf("snapshot concurrent append: %t %v", added, err)
		}
		page, _, err = reader.Range(ctx, "scale_hot", snapshotAt, snapshotAt.Add(time.Second), Cursor{}, 10)
		if err != nil || len(page) != 0 {
			return fmt.Errorf("snapshot changed: %d %v", len(page), err)
		}
		return nil
	}))
	page, _, err := s.Range(ctx, "scale_hot", snapshotAt, snapshotAt.Add(time.Second), Cursor{}, 10)
	dbscaletest.Must(t, err)
	if len(page) != 1 || page[0].ID != "snapshot-new" {
		t.Fatal("snapshot commit visibility mismatch")
	}
	m.Sample(t)
	t.Log("WithArchiveSnapshot concurrent Append and stable view=ok")

	peer := dbscaletest.OpenPeer(t, ctx, path)
	sequence := 0
	dbscaletest.Maintenance(t, ctx, s.db, peer, m, "messages", func() error {
		sequence++
		added, err := s.Append(ctx, Message{Channel: "scale_hot", ID: fmt.Sprintf("maintenance-%d", sequence), UserID: v1ScaleUserID, Timestamp: snapshotAt.Add(time.Duration(sequence) * time.Second), Source: "imported"})
		if err == nil && !added {
			return fmt.Errorf("maintenance duplicate")
		}
		return err
	}, func() error {
		_, _, err := s.Range(ctx, "scale_hot", start, end, Cursor{}, 10)
		return err
	})
	dbscaletest.Must(t, peer.Close())
	var count int
	dbscaletest.Must(t, s.db.QueryRowContext(ctx, "SELECT count(*) FROM messages").Scan(&count))
	if count != n+5 {
		t.Fatalf("durable count=%d want=%d", count, n+5)
	}
	m.Report(t)
	dbscaletest.Must(t, s.Close())
	s = nil
	s, err = Open(ctx, path)
	dbscaletest.Must(t, err)
	dbscaletest.Must(t, s.db.QueryRowContext(ctx, "SELECT count(*) FROM messages").Scan(&count))
	if count != n+5 {
		t.Fatalf("reopen count=%d want=%d", count, n+5)
	}
	checkPrecision()
	dbscaletest.Integrity(t, ctx, s.db)
	t.Logf("reopen count=%d precision retained", count)
}
