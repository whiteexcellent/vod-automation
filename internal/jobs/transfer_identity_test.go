package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestP0TransferIdentityTwoStoresDifferentKeys(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "studio.sqlite")
	a, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	b, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	p := json.RawMessage(`{"url":"https://media.example.test/one.mp4","name":"one.mp4"}`)
	type result struct {
		job Job
		err error
	}
	out := make(chan result, 2)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i, s := range []*Store{a, b} {
		wg.Add(1)
		go func(i int, s *Store) {
			defer wg.Done()
			<-start
			j, _, e := s.Create(ctx, Request{Kind: "media_download", Key: string(rune('a' + i)), Payload: p})
			out <- result{j, e}
		}(i, s)
	}
	close(start)
	wg.Wait()
	close(out)
	var original Job
	conflicts := 0
	for r := range out {
		if errors.Is(r.err, ErrDuplicateTransfer) {
			conflicts++
		} else if r.err != nil {
			t.Fatal(r.err)
		} else {
			original = r.job
		}
	}
	if conflicts != 1 || original.ID == "" {
		t.Fatalf("expected exactly one job: %d %+v", conflicts, original)
	}
	spec := workflowFixture()
	spec.URL = "https://media.example.test/one.mp4"
	if _, _, err = a.CreateWorkflow(ctx, spec); !errors.Is(err, ErrDuplicateTransfer) {
		t.Fatalf("workflow alias: %v", err)
	}
	claimed, err := a.Claim(ctx, time.Minute)
	if err != nil || claimed.ID != original.ID {
		t.Fatal(claimed, err)
	}
	if err = a.Finish(ctx, claimed.ID, claimed.LeaseToken, NeedsReview, nil, "unknown"); err != nil {
		t.Fatal(err)
	}
	if _, _, err = b.Create(ctx, Request{Kind: "media_download", Key: "third", Payload: p}); !errors.Is(err, ErrDuplicateTransfer) {
		t.Fatalf("unknown outcome replay: %v", err)
	}
}

func TestP0UploadContentIdentitySurvivesAccountReplacement(t *testing.T) {
	ctx := context.Background()
	s := testStore(t)
	acc := YouTubeAccount{ID: "old-account", Label: "fixture", ChannelID: "UCfixture"}
	if err := s.AddYouTubeAccount(ctx, acc); err != nil {
		t.Fatal(err)
	}
	digest := strings.Repeat("a", 64)
	for _, id := range []string{"source-a", "source-b"} {
		if _, err := s.AddAsset(ctx, Asset{ID: id, Name: "fixture.mp4", Filename: id + ".mp4", Bytes: 42, SHA256: digest}); err != nil {
			t.Fatal(err)
		}
	}
	req := func(account, asset, key string) Request {
		p, _ := json.Marshal(transferIdentity{AccountID: account, AssetID: asset})
		return Request{Kind: "youtube_upload", Key: key, Payload: p}
	}
	first, _, err := s.Create(ctx, req(acc.ID, "source-a", "first"))
	if err != nil {
		t.Fatal(err)
	}
	if replay, fresh, e := s.Create(ctx, req(acc.ID, "source-a", "first")); e != nil || fresh || replay.ID != first.ID {
		t.Fatal(replay, fresh, e)
	}
	if _, _, e := s.Create(ctx, req(acc.ID, "source-b", "alias")); !errors.Is(e, ErrDuplicateTransfer) {
		t.Fatalf("same bytes: %v", e)
	}
	j, err := s.Claim(ctx, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Finish(ctx, j.ID, j.LeaseToken, Succeeded, json.RawMessage(`{"video":{"id":"MockVideo01"}}`), ""); err != nil {
		t.Fatal(err)
	}
	if err = s.DeleteYouTubeAccount(ctx, acc.ID); err != nil {
		t.Fatal(err)
	}
	acc.ID = "replacement"
	if err = s.AddYouTubeAccount(ctx, acc); err != nil {
		t.Fatal(err)
	}
	if _, _, err = s.Create(ctx, req(acc.ID, "source-b", "replacement-attempt")); !errors.Is(err, ErrDuplicateTransfer) {
		t.Fatalf("account replacement repeated upload: %v", err)
	}
	acc.ID = "other-channel"
	acc.ChannelID = "UCother"
	if err = s.AddYouTubeAccount(ctx, acc); err != nil {
		t.Fatal(err)
	}
	if _, fresh, err := s.Create(ctx, req(acc.ID, "source-b", "other-channel")); err != nil || !fresh {
		t.Fatal(fresh, err)
	}
}

func TestP0WorkflowReservesUploadAndRejectsMismatchedResult(t *testing.T) {
	ctx := context.Background()
	s := testStore(t)
	spec := workflowFixture()
	if err := s.AddYouTubeAccount(ctx, YouTubeAccount{ID: spec.AccountID, Label: "fixture", ChannelID: "UCfixture"}); err != nil {
		t.Fatal(err)
	}
	id := strings.Repeat("a", 32)
	a, err := s.AddAsset(ctx, Asset{ID: id, Name: "local.mp4", Filename: id + ".mp4", Bytes: 42, SHA256: strings.Repeat("b", 64)})
	if err != nil {
		t.Fatal(err)
	}
	spec.URL = ""
	spec.LocalAssetID = a.ID
	spec.Name = a.Name
	w, _, err := s.CreateWorkflow(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	p, _ := json.Marshal(transferIdentity{AccountID: spec.AccountID, AssetID: id})
	if _, _, err = s.Create(ctx, Request{Kind: "youtube_upload", Key: "bypass", Payload: p}); !errors.Is(err, ErrDuplicateTransfer) {
		t.Fatalf("reservation bypass: %v", err)
	}
	j, err := s.Claim(ctx, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	a.Bytes++
	raw, _ := json.Marshal(map[string]any{"asset": a})
	if err = s.Finish(ctx, j.ID, j.LeaseToken, Succeeded, raw, ""); err != nil {
		t.Fatal(err)
	}
	if n, e := s.AdvanceWorkflows(ctx, true); e != nil || n != 0 {
		t.Fatal(n, e)
	}
	got, err := s.Workflow(ctx, w.ID)
	if err != nil || got.Error == "" || got.UploadJobID != "" {
		t.Fatalf("bad proof %+v %v", got, err)
	}
}
