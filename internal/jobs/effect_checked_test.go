package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"
)

func TestBeginEffectCheckedRejectsChangedUploadPayloadBeforeRetryMarker(t *testing.T) {
	ctx := context.Background()
	s := testStore(t)
	created, _, err := s.Create(ctx, Request{Kind: "youtube_upload", Key: "effect-payload-drift", Payload: json.RawMessage("{\"account_id\":\"original\"}")})
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := s.Claim(ctx, time.Minute)
	if err != nil || snapshot.ID != created.ID || snapshot.PayloadSHA256 == "" {
		t.Fatalf("claim=%+v err=%v", snapshot, err)
	}
	if _, err = s.db.ExecContext(ctx, "UPDATE jobs SET payload=?,updated_ms=updated_ms+1 WHERE id=?", []byte("{\"account_id\":\"changed\"}"), snapshot.ID); err != nil {
		t.Fatal(err)
	}
	if err = s.BeginEffectChecked(ctx, snapshot); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale provider effect was authorized: %v", err)
	}
	var markers int
	if err = s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM settings WHERE key=?", uploadRetryPrefix+snapshot.ID).Scan(&markers); err != nil || markers != 0 {
		t.Fatalf("stale effect consumed upload retry marker: count=%d err=%v", markers, err)
	}
	current, err := s.Get(ctx, snapshot.ID)
	if err != nil || current.State != Running || current.LeaseToken != snapshot.LeaseToken {
		t.Fatalf("stale effect changed job state: %+v err=%v", current, err)
	}
}

func TestBeginEffectCheckedAllowsSamePayloadAfterProgress(t *testing.T) {
	ctx := context.Background()
	s := testStore(t)
	created, _, err := s.Create(ctx, Request{Kind: "youtube_upload", Key: "effect-payload-stable", Payload: json.RawMessage("{\"account_id\":\"same\"}")})
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := s.Claim(ctx, time.Minute)
	if err != nil || snapshot.ID != created.ID {
		t.Fatalf("claim=%+v err=%v", snapshot, err)
	}
	if err = s.Progress(ctx, snapshot.ID, snapshot.LeaseToken, 10); err != nil {
		t.Fatal(err)
	}
	if err = s.BeginEffectChecked(ctx, snapshot); err != nil {
		t.Fatalf("same payload after progress rejected: %v", err)
	}
	var marker string
	if err = s.db.QueryRowContext(ctx, "SELECT value FROM settings WHERE key=?", uploadRetryPrefix+snapshot.ID).Scan(&marker); err != nil || marker != "ambiguous" {
		t.Fatalf("upload effect marker=%q err=%v", marker, err)
	}
}

func TestBeginEffectCheckedFencesCancellation(t *testing.T) {
	ctx := context.Background()
	s := testStore(t)
	created, _, err := s.Create(ctx, Request{Kind: "youtube_upload", Key: "effect-payload-cancel", Payload: json.RawMessage("{\"account_id\":\"cancel\"}")})
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := s.Claim(ctx, time.Minute)
	if err != nil || snapshot.ID != created.ID {
		t.Fatalf("claim=%+v err=%v", snapshot, err)
	}
	if _, err = s.Cancel(ctx, snapshot.ID); err != nil {
		t.Fatal(err)
	}
	if err = s.BeginEffectChecked(ctx, snapshot); !errors.Is(err, ErrCancelRequested) {
		t.Fatalf("canceled upload effect authorized: %v", err)
	}
}
