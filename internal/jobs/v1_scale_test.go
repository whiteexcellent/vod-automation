package jobs

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/dbscaletest"
)

const v1ScaleEpoch int64 = 1735689600000
const v1ScaleLargeBytes int64 = 9007199254740993

func v1ScaleID(n int) string { return fmt.Sprintf("%032x", n) }

// Opt-in only: see docs/DB-SCALE-TESTS.md. Batch SQL builds metadata directly
// against the schema created by Open; measured reads, dispatch and writes use
// the actual Store API. No worker, provider or media file is involved.
func TestV1JobsSQLiteScale(t *testing.T) {
	n, budget := dbscaletest.Config(t, "VOD_DB_SCALE_JOBS", 1000, 10000, 100000)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Minute)
	defer cancel()
	path := filepath.Join(t.TempDir(), "jobs.db")
	s, err := Open(ctx, path)
	dbscaletest.Must(t, err)
	defer func() {
		if s != nil {
			s.Close()
		}
	}()
	dbscaletest.Pragmas(t, ctx, s.db, -4096)
	var foreignKeys, version int
	dbscaletest.Must(t, s.db.QueryRowContext(ctx, "PRAGMA foreign_keys").Scan(&foreignKeys))
	dbscaletest.Must(t, s.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version))
	if foreignKeys != 1 || version != 5 {
		t.Fatalf("foreign_keys=%d schema=%d", foreignKeys, version)
	}
	m := dbscaletest.NewMeter(t, ctx, s.db, path, budget)
	assets, channels, projects := 100, 1, 100
	if n >= 10000 {
		assets, channels, projects = 1000, 10, 1000
	}
	if n >= 100000 {
		assets, channels, projects = 10000, 50, 1000
	}
	dbscaletest.BatchInsert(t, ctx, s.db, m, channels, "INSERT INTO channels(id,platform,slug,created_ms) VALUES(?,'kick',?,?)", func(i int) []any { return []any{v1ScaleID(2000000 + i), fmt.Sprintf("scale_%02d", i), v1ScaleEpoch} })
	dbscaletest.BatchInsert(t, ctx, s.db, m, n, `INSERT INTO jobs(id,kind,idem_key,payload,state,created_ms,updated_ms,priority,not_before_ms,channel_id) VALUES(?,?,?,?,?,?,?,?,?,?)`, func(i int) []any {
		state, priority, future := "queued", 0, int64(0)
		switch i % 4 {
		case 0:
			state = "succeeded"
		case 1:
			priority, future = 1, int64(253402300799999)
		case 3:
			priority = -1
		}
		ts := v1ScaleEpoch + int64(i/4)
		return []any{v1ScaleID(i + 1), "scale_fixture", fmt.Sprintf("scale-fixture-%d", i), `{"source_id":"9007199254740993","value":9007199254740993}`, state, ts, ts, priority, future, v1ScaleID(2000000 + i%channels)}
	})
	// One dependency per selected queued job; prerequisite is already terminal.
	dbscaletest.BatchInsert(t, ctx, s.db, m, n/4, "INSERT INTO job_dependencies(job_id,prerequisite_id) VALUES(?,?)", func(i int) []any { return []any{v1ScaleID(i*4 + 3), v1ScaleID(i*4 + 1)} })
	dbscaletest.BatchInsert(t, ctx, s.db, m, assets, "INSERT INTO assets(id,name,filename,bytes,sha256,created_ms) VALUES(?,?,?,?,?,?)", func(i int) []any {
		id := v1ScaleID(1000000 + i)
		return []any{id, "metadata fixture", id + ".mp4", v1ScaleLargeBytes + int64(i), strings.Repeat("a", 64), v1ScaleEpoch}
	})
	dbscaletest.BatchInsert(t, ctx, s.db, m, projects, "INSERT INTO projects(id,name,document,created_ms,updated_ms) VALUES(?,?,?,?,?)", func(i int) []any {
		return []any{v1ScaleID(3000000 + i), "metadata fixture", `{"source_id":"9007199254740993"}`, v1ScaleEpoch, v1ScaleEpoch}
	})
	t.Logf("fixture jobs=%d dependencies=%d assets=%d channels=%d projects=%d", n, n/4, assets, channels, projects)

	dbscaletest.Explain(t, ctx, s.db, "history first", "SELECT "+columns+" FROM jobs ORDER BY created_ms DESC,id DESC LIMIT ?", "jobs_history", 201)
	dbscaletest.Explain(t, ctx, s.db, "history cursor", "SELECT "+columns+" FROM jobs WHERE (created_ms,id)<(?,?) ORDER BY created_ms DESC,id DESC LIMIT ?", "jobs_history", v1ScaleEpoch+int64(n/8), v1ScaleID(n/2), 201)
	dbscaletest.Explain(t, ctx, s.db, "due candidate", "SELECT "+nextDueJob, "jobs_dispatch", 0)
	dbscaletest.Explain(t, ctx, s.db, "asset cursor", catalogAssetSelect+" WHERE a.id>? ORDER BY a.id LIMIT ?", "sqlite_autoindex_assets_1", "", 201)
	dbscaletest.Explain(t, ctx, s.db, "project cursor", "SELECT "+projectCols+" FROM projects WHERE id>? ORDER BY id LIMIT ?", "sqlite_autoindex_projects_1", "", 101)

	var timings []time.Duration
	cursor := ""
	seen := 0
	for {
		begin := time.Now()
		page, next, err := s.List(ctx, cursor, 200)
		timings = append(timings, time.Since(begin))
		dbscaletest.Must(t, err)
		for _, j := range page {
			want := n - seen
			if want < 1 || j.ID != v1ScaleID(want) || j.CreatedAt.UnixMilli() != v1ScaleEpoch+int64((want-1)/4) || j.CreatedAt.Location() != time.UTC {
				t.Fatalf("history mismatch position=%d id=%s", seen, j.ID)
			}
			seen++
		}
		m.Sample(t)
		if next == "" {
			break
		}
		if len(page) != 200 || next != page[len(page)-1].ID || next == cursor {
			t.Fatal("history cursor mismatch")
		}
		cursor = next
	}
	if seen != n {
		t.Fatalf("history count=%d want=%d", seen, n)
	}
	dbscaletest.Latency(t, "jobs_list_200", timings)

	timings = nil
	cursor = ""
	seen = 0
	for {
		begin := time.Now()
		page, next, err := s.CatalogAssets(ctx, cursor, 200)
		timings = append(timings, time.Since(begin))
		dbscaletest.Must(t, err)
		for _, a := range page {
			if a.ID != v1ScaleID(1000000+seen) || a.Bytes != v1ScaleLargeBytes+int64(seen) || a.Role != "source" {
				t.Fatalf("asset precision/order mismatch at %d", seen)
			}
			seen++
		}
		m.Sample(t)
		if next == "" {
			break
		}
		if len(page) != 200 || next == cursor || next != page[len(page)-1].ID {
			t.Fatal("asset cursor mismatch")
		}
		cursor = next
	}
	if seen != assets {
		t.Fatalf("assets=%d want=%d", seen, assets)
	}
	dbscaletest.Latency(t, "assets_list_200", timings)

	timings = nil
	cursor = ""
	seen = 0
	for {
		begin := time.Now()
		page, next, err := s.Projects(ctx, cursor, 100)
		timings = append(timings, time.Since(begin))
		dbscaletest.Must(t, err)
		for _, p := range page {
			if p.ID != v1ScaleID(3000000+seen) || p.Revision != 1 || p.CreatedAt.Location() != time.UTC {
				t.Fatal("project mismatch")
			}
			seen++
		}
		m.Sample(t)
		if next == "" {
			break
		}
		if len(page) != 100 || next == cursor || next != page[len(page)-1].ID {
			t.Fatal("project cursor mismatch")
		}
		cursor = next
	}
	if seen != projects {
		t.Fatalf("projects=%d want=%d", seen, projects)
	}
	dbscaletest.Latency(t, "projects_list_100", timings)

	list, err := s.Channels(ctx)
	dbscaletest.Must(t, err)
	if len(list) != channels {
		t.Fatalf("channels=%d want=%d", len(list), channels)
	}
	active, err := s.ActiveKickChannels(ctx, "")
	dbscaletest.Must(t, err)
	if len(active) != channels {
		t.Fatalf("active channels=%d want=%d", len(active), channels)
	}
	m.Sample(t)
	timings = nil
	for i := 0; i < 32; i++ {
		begin := time.Now()
		j, err := s.Claim(ctx, 30*time.Second)
		timings = append(timings, time.Since(begin))
		dbscaletest.Must(t, err)
		if j.ID != v1ScaleID(i*4+3) || j.Priority != 0 || j.State != Running || j.DependencyStatus != DependenciesReady {
			t.Fatalf("dispatch order mismatch at %d: %+v", i, j)
		}
		dbscaletest.Must(t, s.Finish(ctx, j.ID, j.LeaseToken, Succeeded, json.RawMessage("{}"), ""))
		m.Sample(t)
	}
	dbscaletest.Latency(t, "jobs_claim", timings)

	// Real canonicalization and serialization keep decimal strings and exact
	// integer tokens; JavaScript Number cannot represent the latter precisely.
	const precisionPayload = `{"source_id":"9007199254740993","value":9007199254740993}`
	r := Request{Kind: "scale_fixture", Key: "precision", Payload: json.RawMessage(precisionPayload)}
	j, created, err := s.Create(ctx, r)
	dbscaletest.Must(t, err)
	if !created || string(j.Payload) != precisionPayload || j.CreatedAt.Location() != time.UTC {
		t.Fatal("precision create mismatch")
	}
	j2, created, err := s.Create(ctx, r)
	dbscaletest.Must(t, err)
	if created || j.ID != j2.ID {
		t.Fatal("idempotent create mismatch")
	}
	a, err := s.CatalogAsset(ctx, v1ScaleID(1000000))
	dbscaletest.Must(t, err)
	raw, err := json.Marshal(a)
	dbscaletest.Must(t, err)
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var decoded map[string]any
	dbscaletest.Must(t, dec.Decode(&decoded))
	if decoded["bytes"] != json.Number("9007199254740993") {
		t.Fatalf("asset wire bytes=%v", decoded["bytes"])
	}
	t.Log("precision: decimal ID string, exact JSON integer token, int64 asset bytes, UTC ms round-trip; browser Number precision not established")

	peer := dbscaletest.OpenPeer(t, ctx, path)
	sequence := 0
	dbscaletest.Maintenance(t, ctx, s.db, peer, m, "jobs", func() error {
		sequence++
		_, created, err := s.Create(ctx, Request{Kind: "scale_fixture", Key: fmt.Sprintf("maintenance-%d", sequence)})
		if err == nil && !created {
			return fmt.Errorf("maintenance duplicate")
		}
		return err
	}, func() error { _, err := s.Get(ctx, j.ID); return err })
	dbscaletest.Must(t, peer.Close())
	var count int
	dbscaletest.Must(t, s.db.QueryRowContext(ctx, "SELECT count(*) FROM jobs").Scan(&count))
	if count != n+4 {
		t.Fatalf("durable count=%d want=%d", count, n+4)
	}
	id, err := s.DataID(ctx)
	dbscaletest.Must(t, err)
	m.Report(t)
	dbscaletest.Must(t, s.Close())
	s = nil
	s, err = Open(ctx, path)
	dbscaletest.Must(t, err)
	reopenedID, err := s.DataID(ctx)
	dbscaletest.Must(t, err)
	dbscaletest.Must(t, s.db.QueryRowContext(ctx, "SELECT count(*) FROM jobs").Scan(&count))
	j2, err = s.Get(ctx, j.ID)
	dbscaletest.Must(t, err)
	if count != n+4 || reopenedID != id || string(j2.Payload) != precisionPayload {
		t.Fatal("reopen mismatch")
	}
	dbscaletest.Integrity(t, ctx, s.db)
	t.Logf("reopen count=%d data_id stable precision retained", count)
}
