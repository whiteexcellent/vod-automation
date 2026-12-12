package jobs

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func gcStoreFixture(t *testing.T) (*Store, string, Job, Asset) {
	t.Helper()
	ctx := context.Background()
	s := testStore(t)
	id, err := s.DataID(ctx)
	if err != nil {
		t.Fatal(err)
	}
	sourceID := strings.Repeat("b", 32)
	if _, err := s.AddAsset(ctx, Asset{ID: sourceID, Name: "source.mp4", Filename: sourceID + ".mp4", Bytes: 2000, SHA256: strings.Repeat("c", 64)}); err != nil {
		t.Fatal(err)
	}
	payload, _ := json.Marshal(map[string]any{"asset_id": sourceID})
	j, _, err := s.Create(ctx, Request{Kind: "media_proxy", Key: "gc-fixture", Payload: payload})
	if err != nil {
		t.Fatal(err)
	}
	running, err := s.Claim(ctx, time.Minute)
	if err != nil || running.ID != j.ID {
		t.Fatalf("claim %+v %v", running, err)
	}
	a, err := s.AddAssetForJob(ctx, j.ID, running.LeaseToken, Asset{ID: j.ID, Name: "preview.mp4", Filename: j.ID + ".mp4", Bytes: 123, SHA256: strings.Repeat("a", 64)})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(map[string]any{"asset": a, "historical_quality": "original", "source_asset_id": sourceID})
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Finish(ctx, j.ID, running.LeaseToken, Succeeded, raw, ""); err != nil {
		t.Fatal(err)
	}
	j, err = s.Get(ctx, j.ID)
	if err != nil {
		t.Fatal(err)
	}
	return s, id, j, a
}

func TestProxyEvictionReceiptRejectsAmbiguity(t *testing.T) {
	now := time.Now().UTC()
	r := ProxyEvictionReceipt{Version: 1, DataID: strings.Repeat("a", 32), AssetID: strings.Repeat("b", 32), SHA256: strings.Repeat("c", 64), Bytes: 42, Status: ProxyEvictionComplete, StartedAt: now, CompletedAt: &now}
	raw, err := proxyResultWithReceipt(json.RawMessage(`{"asset":{"id":"historical"}}`), r)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := ReadProxyEviction(raw); err != nil || got == nil || got.Status != ProxyEvictionComplete {
		t.Fatalf("valid receipt rejected %+v %v", got, err)
	}
	for _, malformed := range []string{
		strings.Replace(string(raw), `"proxy_eviction":`, `"PROXY_EVICTION":`, 1),
		strings.Replace(string(raw), `"proxy_eviction":`, `"proxy_eviction":null,"proxy_eviction":`, 1),
		strings.Replace(string(raw), `"status":"unlinked"`, `"status":"unlink_pending","status":"unlinked"`, 1),
		strings.Replace(string(raw), `"status":"unlinked"`, `"Status":"unlinked"`, 1),
		strings.Replace(string(raw), `"status":"unlinked"`, `"status":"unlink_pending"`, 1),
		`{"proxy_eviction":null}`,
		`null`,
	} {
		if got, err := ReadProxyEviction(json.RawMessage(malformed)); err == nil || got != nil {
			t.Fatalf("ambiguous receipt accepted: %s %+v %v", malformed, got, err)
		}
	}
}

func TestProxyEvictionAtomicReceiptAndCAS(t *testing.T) {
	ctx := context.Background()
	s, id, j, a := gcStoreFixture(t)
	visit := func(ProxyGCReference) error { return nil }
	// A stale result, even if it remains successful, cannot authorize removal.
	stale := j
	stale.Result = json.RawMessage(`{"different":true}`)
	if _, err := s.PrepareProxyEviction(ctx, id, stale, a, visit, true); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale job accepted %v", err)
	}
	staleAsset := a
	staleAsset.SHA256 = strings.Repeat("b", 64)
	if _, err := s.PrepareProxyEviction(ctx, id, j, staleAsset, visit, true); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale asset accepted %v", err)
	}
	// Inject a failure AFTER the result UPDATE but at the asset DELETE. A
	// TEMP trigger is local to this test connection, never persisted.
	if _, err := s.db.ExecContext(ctx, `CREATE TEMP TRIGGER gc_fail_delete BEFORE DELETE ON assets BEGIN SELECT RAISE(ABORT,'simulated delete failure'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.PrepareProxyEviction(ctx, id, j, a, visit, true); err == nil {
		t.Fatal("transaction did not fail")
	}
	after, err := s.Get(ctx, j.ID)
	if err != nil || !bytes.Equal(after.Result, j.Result) {
		t.Fatalf("partial result mutation %s %v", after.Result, err)
	}
	if current, err := s.Asset(ctx, a.ID); err != nil || !gcSameAsset(current, a) {
		t.Fatalf("partial row removal %+v %v", current, err)
	}
	if _, err = s.db.ExecContext(ctx, "DROP TRIGGER gc_fail_delete"); err != nil {
		t.Fatal(err)
	}
	pending, err := s.PrepareProxyEviction(ctx, id, j, a, visit, true)
	if err != nil || pending.Status != ProxyEvictionPending {
		t.Fatalf("prepare %+v %v", pending, err)
	}
	if _, err = s.Asset(ctx, a.ID); !errors.Is(err, ErrNotFound) {
		t.Fatal("row remains", err)
	}
	after, err = s.Get(ctx, j.ID)
	if err != nil {
		t.Fatal(err)
	}
	got, err := ReadProxyEviction(after.Result)
	if err != nil || got == nil || got.Status != ProxyEvictionPending || got.SHA256 != a.SHA256 || got.AssetID != j.ID || got.DataID != id || got.Bytes != a.Bytes {
		t.Fatalf("receipt %+v %v", got, err)
	}
	if _, err = s.PrepareProxyEviction(ctx, id, j, a, visit, true); err == nil {
		t.Fatal("receipt replay authorized another mutation")
	}
	wrong := pending
	wrong.SHA256 = strings.Repeat("b", 64)
	if _, err = s.CompleteProxyEviction(ctx, wrong); !errors.Is(err, ErrConflict) {
		t.Fatalf("wrong receipt completion %v", err)
	}
	done, err := s.CompleteProxyEviction(ctx, pending)
	if err != nil || done.Status != ProxyEvictionComplete || done.CompletedAt == nil {
		t.Fatalf("complete %+v %v", done, err)
	}
	after, err = s.Get(ctx, j.ID)
	if err != nil {
		t.Fatal(err)
	}
	got, err = ReadProxyEviction(after.Result)
	if err != nil || got == nil || got.Status != ProxyEvictionComplete {
		t.Fatalf("complete persisted %+v %v", got, err)
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(after.Result, &fields) != nil || string(fields["historical_quality"]) != `"original"` || after.State != Succeeded || !after.UpdatedAt.Equal(j.UpdatedAt) {
		t.Fatal("original producer provenance lost")
	}
}

func TestProxyEvictionReferenceSnapshotRollback(t *testing.T) {
	ctx := context.Background()
	s, id, j, a := gcStoreFixture(t)
	if _, _, err := s.Create(ctx, Request{Kind: "media_probe", Key: "late", DependsOn: []string{a.ID}, Payload: json.RawMessage("{}")}); err != nil {
		t.Fatal(err)
	}
	refErr := errors.New("dependency protected")
	visit := func(v ProxyGCReference) error {
		if v.Kind == "dependency" && v.Value == a.ID {
			return refErr
		}
		return nil
	}
	if _, err := s.PrepareProxyEviction(ctx, id, j, a, visit, true); !errors.Is(err, refErr) {
		t.Fatalf("missed dependency %v", err)
	}
	if current, err := s.Asset(ctx, a.ID); err != nil || !gcSameAsset(current, a) {
		t.Fatal("reference scan modified asset", err)
	}
	after, err := s.Get(ctx, j.ID)
	if err != nil || !bytes.Equal(after.Result, j.Result) {
		t.Fatal("reference scan modified result", err)
	}
}

func TestProxyMaintenanceNeverCreatesOrMigratesDatabase(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, "absent.sqlite")
	id := strings.Repeat("a", 32)
	if s, err := OpenProxyMaintenance(ctx, path, id, false); err == nil {
		s.Close()
		t.Fatal("opened absent database")
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("created absent database", err)
	}
	db, err := sql.Open("sqlite", filepath.ToSlash(path))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.ExecContext(ctx, "PRAGMA user_version=4"); err != nil {
		t.Fatal(err)
	}
	db.Close()
	if s, err := OpenProxyMaintenance(ctx, path, id, false); err == nil {
		s.Close()
		t.Fatal("opened old schema")
	}
	db, err = sql.Open("sqlite", filepath.ToSlash(path))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var version int
	if err = db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil || version != 4 {
		t.Fatalf("schema changed %d %v", version, err)
	}
	var count int
	if err = db.QueryRowContext(ctx, "SELECT COUNT(*) FROM sqlite_schema WHERE type='table'").Scan(&count); err != nil || count != 0 {
		t.Fatalf("created tables %d %v", count, err)
	}
}
