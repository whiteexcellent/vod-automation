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

func TestAssetPublicationCheckedOriginalClaim(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name  string
		kind  string
		fault func(*testing.T, *Store, *Job)
		want  error
	}{
		{"changed download", "media_download", changeAssetClaimPayload, ErrConflict},
		{"changed HLS", "media_hls_download", changeAssetClaimPayload, ErrConflict},
		{"changed render", "composition_export", changeAssetClaimPayload, ErrConflict},
		{"missing digest", "media_export", func(_ *testing.T, _ *Store, j *Job) { j.PayloadSHA256 = "" }, ErrConflict},
		{"malformed digest", "media_export", func(_ *testing.T, _ *Store, j *Job) { j.PayloadSHA256 = strings.Repeat("z", 64) }, ErrConflict},
		{"mutated caller payload", "media_export", func(_ *testing.T, _ *Store, j *Job) { j.Payload = json.RawMessage(`{"asset_id":"other"}`) }, ErrConflict},
		{"changed caller kind", "media_export", func(_ *testing.T, _ *Store, j *Job) { j.Kind = "chat_overlay" }, ErrConflict},
		{"stale lease", "media_export", func(_ *testing.T, _ *Store, j *Job) { j.LeaseToken = "stale" }, ErrLeaseLost},
		{"canceled", "media_export", func(t *testing.T, s *Store, j *Job) {
			if _, err := s.Cancel(ctx, j.ID); err != nil {
				t.Fatal(err)
			}
		}, ErrCancelRequested},
		{"progress same payload", "multitrack_preview", func(t *testing.T, s *Store, j *Job) {
			if err := s.ProgressChecked(ctx, *j, 50); err != nil {
				t.Fatal(err)
			}
		}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := testStore(t)
			created, _, err := s.Create(ctx, Request{Kind: tc.kind, Key: tc.name, Payload: json.RawMessage(`{"asset_id":"original"}`)})
			if err != nil {
				t.Fatal(err)
			}
			claim, err := s.Claim(ctx, time.Minute)
			if err != nil || claim.ID != created.ID || claim.PayloadSHA256 == "" {
				t.Fatalf("claim: %v", err)
			}
			snapshot := claim
			tc.fault(t, s, &snapshot)
			before, err := s.Get(ctx, claim.ID)
			if err != nil {
				t.Fatal(err)
			}
			a := Asset{ID: claim.ID, Name: "output.mp4", Filename: claim.ID + ".mp4", Bytes: 24, SHA256: strings.Repeat("a", 64)}
			registered, err := s.AddAssetForJobChecked(ctx, snapshot, a)
			if !errors.Is(err, tc.want) {
				t.Fatalf("registration error=%v want=%v", err, tc.want)
			}
			if tc.want == nil {
				if registered.ID != a.ID || registered.SHA256 != a.SHA256 || registered.Bytes != a.Bytes {
					t.Fatalf("registration=%+v", registered)
				}
				if _, err := s.Asset(ctx, a.ID); err != nil {
					t.Fatal(err)
				}
			} else if _, err := s.Asset(ctx, a.ID); !errors.Is(err, ErrNotFound) {
				t.Fatalf("blocked publication created a row: %v", err)
			}
			after, err := s.Get(ctx, claim.ID)
			if err != nil || before.State != after.State || before.LeaseToken != after.LeaseToken || before.PayloadSHA256 != after.PayloadSHA256 || !bytes.Equal(before.Payload, after.Payload) || before.CancelRequested != after.CancelRequested || !bytes.Equal(before.Result, after.Result) {
				t.Fatalf("registration mutated the job: %v", err)
			}
		})
	}
}

func changeAssetClaimPayload(t *testing.T, s *Store, j *Job) {
	t.Helper()
	ctx := context.Background()
	if _, err := s.db.ExecContext(ctx, "UPDATE jobs SET payload=? WHERE id=?", `{"asset_id":"changed"}`, j.ID); err != nil {
		t.Fatal(err)
	}
	// The legacy lease is still valid. The new payload must be the reason the
	// checked registration fails, not a lost lease or cancellation.
	if err := s.CheckLease(ctx, j.ID, j.LeaseToken); err != nil {
		t.Fatal(err)
	}
}

func TestAssetPublicationCheckedProxySourceAndPayload(t *testing.T) {
	ctx := context.Background()
	for _, mode := range []string{"changed height", "changed source role", "unchanged sealed source"} {
		t.Run(mode, func(t *testing.T) {
			s := testStore(t)
			source := atomicRoleProducer(t, s)
			j, pin, receipt, a, _ := overlaySealProxy(t, s, source, mode)
			if mode == "changed height" {
				var p map[string]any
				if err := json.Unmarshal(j.Payload, &p); err != nil {
					t.Fatal(err)
				}
				p["height"] = 540
				raw, err := json.Marshal(p)
				if err != nil {
					t.Fatal(err)
				}
				if _, err = s.db.ExecContext(ctx, "UPDATE jobs SET payload=? WHERE id=?", string(raw), j.ID); err != nil {
					t.Fatal(err)
				}
				if err = s.CheckLease(ctx, j.ID, j.LeaseToken); err != nil {
					t.Fatal(err)
				}
			} else if mode == "changed source role" {
				atomicRoleChange(t, s, source, "media_export", NeedsReview, false, "review")
			}
			_, err := s.AddAssetForJobChecked(ctx, j, a)
			if mode == "unchanged sealed source" {
				if err != nil {
					t.Fatal(err)
				}
			} else {
				if !errors.Is(err, ErrConflict) {
					t.Fatalf("publication accepted: %v", err)
				}
				if _, err := s.Asset(ctx, j.ID); !errors.Is(err, ErrNotFound) {
					t.Fatalf("blocked publication inserted: %v", err)
				}
			}
			overlayStageEvidence(t, s, j, pin, receipt)
		})
	}
}
