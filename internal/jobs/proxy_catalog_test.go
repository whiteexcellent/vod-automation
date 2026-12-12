package jobs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestProxyCatalogPagesOnlyProxyJobsAndRegisteredIdentity(t *testing.T) {
	ctx := context.Background()
	s := testStore(t)
	sourceID := strings.Repeat("b", 32)
	if _, err := s.AddAsset(ctx, Asset{ID: sourceID, Name: "source.mp4", Filename: sourceID + ".mp4", Bytes: 20, SHA256: strings.Repeat("c", 64)}); err != nil {
		t.Fatal(err)
	}
	payload, _ := json.Marshal(map[string]any{"asset_id": sourceID, "height": 360})
	p, _, err := s.Create(ctx, Request{Kind: "media_proxy", Key: "producer", Payload: payload})
	if err != nil {
		t.Fatal(err)
	}
	j, err := s.Claim(ctx, 30*time.Second)
	if err != nil || j.ID != p.ID {
		t.Fatalf("claim %+v %v", j, err)
	}
	a, err := s.AddAssetForJob(ctx, j.ID, j.LeaseToken, Asset{ID: j.ID, Name: "Preview.mp4", Filename: j.ID + ".mp4", Bytes: 10, SHA256: strings.Repeat("a", 64)})
	if err != nil {
		t.Fatal(err)
	}
	result, _ := json.Marshal(map[string]any{"asset": a, "reused": false})
	if err = s.Finish(ctx, j.ID, j.LeaseToken, Succeeded, result, ""); err != nil {
		t.Fatal(err)
	}
	alias, _, err := s.Create(ctx, Request{Kind: "media_proxy", Key: "alias", Payload: payload})
	if err != nil {
		t.Fatal(err)
	}
	j, err = s.Claim(ctx, 30*time.Second)
	if err != nil || j.ID != alias.ID {
		t.Fatalf("claim %+v %v", j, err)
	}
	aliasResult, _ := json.Marshal(map[string]any{"asset": a, "reused": true, "reused_from_job_id": p.ID})
	if err = s.Finish(ctx, j.ID, j.LeaseToken, Succeeded, aliasResult, ""); err != nil {
		t.Fatal(err)
	}
	if _, _, err = s.Create(ctx, Request{Kind: "media_probe", Key: "other", Payload: json.RawMessage(`{}`)}); err != nil {
		t.Fatal(err)
	}
	pendingPayload, _ := json.Marshal(map[string]any{"asset_id": sourceID, "height": 540})
	pending, _, err := s.Create(ctx, Request{Kind: "media_proxy", Key: "pending", Payload: pendingPayload})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.Cancel(ctx, pending.ID); err != nil {
		t.Fatal(err)
	}
	seen := map[string]ProxyCatalogItem{}
	cursor := ""
	for i := 0; i < 4; i++ {
		batch, next, e := s.ProxyCatalog(ctx, cursor, 1)
		if e != nil {
			t.Fatal(e)
		}
		for _, item := range batch {
			if _, ok := seen[item.Job.ID]; ok {
				t.Fatal("duplicate page item")
			}
			seen[item.Job.ID] = item
		}
		if next == "" {
			break
		}
		if next <= cursor {
			t.Fatal("cursor did not advance")
		}
		cursor = next
	}
	if len(seen) != 3 {
		t.Fatalf("wrong proxy rows %v", seen)
	}
	producer := seen[p.ID]
	if producer.Asset == nil || producer.Asset.ID != a.ID || producer.Asset.Filename != a.Filename || producer.Asset.SHA256 != a.SHA256 || !producer.Asset.CreatedAt.Equal(a.CreatedAt) || producer.Job.State != Succeeded || !bytes.Equal(producer.Job.Result, result) {
		t.Fatalf("producer %+v", producer)
	}
	if seen[alias.ID].Asset != nil || !bytes.Equal(seen[alias.ID].Job.Result, aliasResult) {
		t.Fatalf("alias %+v", seen[alias.ID])
	}
	if seen[pending.ID].Asset != nil || seen[pending.ID].Job.State != Canceled || !seen[pending.ID].Job.CancelRequested {
		t.Fatalf("canceled %+v", seen[pending.ID])
	}
	if _, _, err = s.ProxyCatalog(ctx, "", 101); !errors.Is(err, ErrInvalid) {
		t.Fatal(err)
	}
}
