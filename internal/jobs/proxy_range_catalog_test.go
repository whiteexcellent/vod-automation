package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
)

func TestProxyRangeCatalogScopedPagesAndReadOnlyDataIdentity(t *testing.T) {
	ctx := context.Background()
	s := testStore(t)
	source := strings.Repeat("a", 32)
	other := strings.Repeat("b", 32)
	create := func(key, kind, raw string) Job {
		t.Helper()
		j, _, err := s.Create(ctx, Request{Kind: kind, Key: key, Payload: json.RawMessage(raw)})
		if err != nil {
			t.Fatal(err)
		}
		return j
	}
	zero := create("zero", "media_proxy", fmt.Sprintf(`{"asset_id":%q,"height":360,"end_ms":60000}`, source))
	legacy := create("legacy", "media_proxy", fmt.Sprintf(`{"ASSET_ID":%q,"HEIGHT":360,"START_MS":60000,"END_MS":120000}`, source))
	second := create("second", "media_proxy", fmt.Sprintf(`{"asset_id":%q,"height":360,"start_ms":60000,"end_ms":120000}`, source))
	if _, err := s.Cancel(ctx, second.ID); err != nil {
		t.Fatal(err)
	}
	create("far", "media_proxy", fmt.Sprintf(`{"asset_id":%q,"height":360,"start_ms":720000,"end_ms":780000}`, source))
	create("other-profile", "media_proxy", fmt.Sprintf(`{"asset_id":%q,"height":540,"start_ms":60000,"end_ms":120000}`, source))
	create("other-source", "media_proxy", fmt.Sprintf(`{"asset_id":%q,"height":360,"start_ms":60000,"end_ms":120000}`, other))
	create("other-kind", "media_probe", fmt.Sprintf(`{"asset_id":%q,"height":360,"start_ms":60000,"end_ms":120000}`, source))
	seen := map[string]ProxyCatalogItem{}
	cursor := ""
	for i := 0; i < 5; i++ {
		batch, next, err := s.ProxyRangeCatalog(ctx, source, 360, 0, 60000, cursor, 1)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range batch {
			if _, ok := seen[r.Job.ID]; ok {
				t.Fatal("duplicate catalog row")
			}
			seen[r.Job.ID] = r
		}
		if next == "" {
			break
		}
		if next <= cursor {
			t.Fatal("cursor not advanced")
		}
		cursor = next
	}
	if len(seen) != 3 || seen[zero.ID].Job.ID != zero.ID || seen[legacy.ID].Job.ID != legacy.ID || seen[second.ID].Job.State != Canceled {
		t.Fatalf("wrong scoped catalog %+v", seen)
	}
	batch, next, err := s.ProxyRangeCatalog(ctx, source, 360, 60000, 60000, "", 8)
	if err != nil || next != "" || len(batch) != 2 {
		t.Fatalf("exact start query %+v %q %v", batch, next, err)
	}
	for _, r := range batch {
		if r.Job.ID == zero.ID {
			t.Fatal("omitted zero start matched nonzero window")
		}
	}
	if _, _, err = s.ProxyRangeCatalog(ctx, source, 360, 0, 720000, "", 1); !errors.Is(err, ErrInvalid) {
		t.Fatal("oversized query accepted", err)
	}
	if _, err = s.ProxyCatalogJob(ctx, strings.Repeat("c", 32)); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	// A read-only query must not initialize a missing DataID. DataID() is
	// deliberately invoked only after proving the lookup did not write it.
	if _, err = s.db.ExecContext(ctx, `DELETE FROM settings WHERE key='data_id_v1'`); err != nil {
		t.Fatal(err)
	}
	if _, err = s.ProxyCatalogDataID(ctx); err == nil {
		t.Fatal("missing data identity accepted")
	}
	var count int
	if err = s.db.QueryRowContext(ctx, `SELECT count(*) FROM settings WHERE key='data_id_v1'`).Scan(&count); err != nil || count != 0 {
		t.Fatal("read-only lookup mutated settings", count, err)
	}
	id, err := s.DataID(ctx)
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.ProxyCatalogDataID(ctx)
	if err != nil || got != id {
		t.Fatalf("data identity %q %v", got, err)
	}
}
