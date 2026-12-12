package jobs

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"testing"
	"time"
)

func TestCheckedRetryAndFinishRejectChangedPayload(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		run  func(*Store, Job) error
	}{
		{
			name: "retry",
			run: func(s *Store, snapshot Job) error {
				_, err := s.scheduleRetryChecked(ctx, snapshot, RetryDirective{}, "temporary")
				return err
			},
		},
		{
			name: "finish review",
			run: func(s *Store, snapshot Job) error {
				_, err := s.finishWithRecoveryChecked(ctx, snapshot, NeedsReview, nil, "inspect", false, false, 0)
				return err
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := testStore(t)
			created, _, err := s.Create(ctx, request("payload-fence-"+tc.name))
			if err != nil {
				t.Fatal(err)
			}
			snapshot, err := s.Claim(ctx, time.Minute)
			if err != nil || snapshot.ID != created.ID || snapshot.PayloadSHA256 == "" {
				t.Fatalf("claim=%+v err=%v", snapshot, err)
			}
			if _, err = s.db.ExecContext(ctx, "UPDATE jobs SET payload=?,updated_ms=updated_ms+1 WHERE id=?", []byte(`{"asset_id":"changed"}`), snapshot.ID); err != nil {
				t.Fatal(err)
			}
			if err = tc.run(s, snapshot); !errors.Is(err, ErrConflict) {
				t.Fatalf("stale payload accepted: %v", err)
			}
			current, err := s.Get(ctx, snapshot.ID)
			if err != nil || current.State != Running || current.LeaseToken != snapshot.LeaseToken || len(current.Result) != 0 {
				t.Fatalf("stale mutation changed job: %+v err=%v", current, err)
			}
		})
	}
}

func TestCheckedFinishAllowsProgressOnSamePayload(t *testing.T) {
	ctx := context.Background()
	s := testStore(t)
	created, _, err := s.Create(ctx, request("payload-fence-progress"))
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := s.Claim(ctx, time.Minute)
	if err != nil || snapshot.ID != created.ID {
		t.Fatalf("claim=%+v err=%v", snapshot, err)
	}
	if err = s.Progress(ctx, snapshot.ID, snapshot.LeaseToken, 40); err != nil {
		t.Fatal(err)
	}
	if _, err = s.finishWithRecoveryChecked(ctx, snapshot, Succeeded, json.RawMessage(`{"ok":true}`), "", false, false, 0); err != nil {
		t.Fatalf("same payload finish after progress: %v", err)
	}
	current, err := s.Get(ctx, snapshot.ID)
	if err != nil || current.State != Succeeded || current.PayloadSHA256 != snapshot.PayloadSHA256 {
		t.Fatalf("finish=%+v err=%v", current, err)
	}
}

func TestCheckedLeaseAndProgressRejectChangedPayload(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		run  func(*Store, Job) error
	}{
		{name: "lease check", run: func(s *Store, snapshot Job) error { return s.CheckLeaseChecked(ctx, snapshot) }},
		{name: "heartbeat", run: func(s *Store, snapshot Job) error {
			_, err := s.HeartbeatChecked(ctx, snapshot, time.Minute)
			return err
		}},
		{name: "progress", run: func(s *Store, snapshot Job) error { return s.ProgressChecked(ctx, snapshot, 50) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := testStore(t)
			created, _, err := s.Create(ctx, request("payload-fence-"+tc.name))
			if err != nil {
				t.Fatal(err)
			}
			snapshot, err := s.Claim(ctx, time.Minute)
			if err != nil || snapshot.ID != created.ID {
				t.Fatalf("claim=%+v err=%v", snapshot, err)
			}
			if _, err = s.db.ExecContext(ctx, "UPDATE jobs SET payload=?,updated_ms=updated_ms+1 WHERE id=?", []byte(`{"asset_id":"changed"}`), snapshot.ID); err != nil {
				t.Fatal(err)
			}
			if err = tc.run(s, snapshot); !errors.Is(err, ErrConflict) {
				t.Fatalf("stale payload accepted: %v", err)
			}
			current, err := s.Get(ctx, snapshot.ID)
			if err != nil || current.State != Running || current.LeaseToken != snapshot.LeaseToken {
				t.Fatalf("stale lease mutation changed job: %+v err=%v", current, err)
			}
		})
	}
}

func TestCheckedDownloadReviewRejectsChangedPayload(t *testing.T) {
	ctx := context.Background()
	s := testStore(t)
	created, _, err := s.Create(ctx, Request{Kind: "media_download", Key: "payload-fence-review", Payload: json.RawMessage(`{"url":"https://cdn.kick.com/vod.mp4","name":"vod.mp4"}`)})
	if err != nil {
		t.Fatal(err)
	}
	claimed, err := s.Claim(ctx, time.Minute)
	if err != nil || claimed.ID != created.ID {
		t.Fatalf("claim=%+v err=%v", claimed, err)
	}
	if err = s.Finish(ctx, claimed.ID, claimed.LeaseToken, NeedsReview, nil, "worker interrupted"); err != nil {
		t.Fatal(err)
	}
	snapshot, err := s.Get(ctx, claimed.ID)
	if err != nil || snapshot.State != NeedsReview || snapshot.PayloadSHA256 == "" {
		t.Fatalf("review snapshot=%+v err=%v", snapshot, err)
	}
	content := []byte("synthetic verified media")
	digest := sha256.Sum256(content)
	asset := Asset{ID: claimed.ID, Name: "vod.mp4", Filename: claimed.ID + ".mp4", Bytes: int64(len(content)), SHA256: hex.EncodeToString(digest[:])}
	if _, err = s.AddAsset(ctx, asset); err != nil {
		t.Fatal(err)
	}
	result, err := json.Marshal(map[string]any{"asset": asset, "source": map[string]any{"size_bytes": asset.Bytes, "duration_seconds": 60, "streams": []map[string]any{{"codec_type": "video", "width": 1280, "height": 720}}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.ExecContext(ctx, "UPDATE jobs SET payload=?,updated_ms=updated_ms+1 WHERE id=?", []byte(`{"url":"https://cdn.kick.com/changed.mp4","name":"vod.mp4"}`), claimed.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = s.ReconcileDownloadedAssetChecked(ctx, snapshot, result); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale review snapshot accepted: %v", err)
	}
	current, err := s.Get(ctx, claimed.ID)
	if err != nil || current.State != NeedsReview || len(current.Result) != 0 {
		t.Fatalf("stale review mutation changed job: %+v err=%v", current, err)
	}
}

func TestCheckedRetryExhaustionPreservesCheckpointAndProviderDelayForReview(t *testing.T) {
	ctx := context.Background()
	s := testStore(t)
	created, _, err := s.Create(ctx, Request{Kind: "media_download", Key: "payload-fence-retry-review", Payload: json.RawMessage(`{"url":"https://cdn.kick.com/vod.mp4","name":"vod.mp4"}`)})
	if err != nil {
		t.Fatal(err)
	}
	claimed, err := s.Claim(ctx, time.Minute)
	if err != nil || claimed.ID != created.ID {
		t.Fatalf("claim=%+v err=%v", claimed, err)
	}
	if _, err = s.db.ExecContext(ctx, "UPDATE jobs SET attempts=3,updated_ms=updated_ms+1 WHERE id=?", claimed.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.ExecContext(ctx, "INSERT INTO settings(key,value) VALUES(?,'checkpoint')", downloadResumePrefix+claimed.ID); err != nil {
		t.Fatal(err)
	}
	snapshot, err := s.Get(ctx, claimed.ID)
	if err != nil || !snapshot.DownloadResumeRequired || snapshot.Attempts != maxAutomaticAttempts {
		t.Fatalf("retry review snapshot=%+v err=%v", snapshot, err)
	}
	if scheduled, err := s.scheduleRetryChecked(ctx, snapshot, RetryDirective{After: time.Minute, RequireCheckpoint: true}, "transient"); scheduled || !errors.Is(err, errRetryCheckpointReview) {
		t.Fatalf("retry result scheduled=%v err=%v", scheduled, err)
	}
	current, err := s.Get(ctx, claimed.ID)
	if err != nil || current.State != NeedsReview || !current.DownloadResumeRequired || current.LeaseToken != "" || current.RetryNotBefore == nil || current.RetryNotBefore.Before(time.Now().Add(50*time.Second)) {
		t.Fatalf("checkpoint review was not durably preserved: %+v err=%v", current, err)
	}
}
