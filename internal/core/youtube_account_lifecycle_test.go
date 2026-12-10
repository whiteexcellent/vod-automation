package core

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/jobs"
)

func addTestYouTubeAccount(t *testing.T, m *YouTubeManager, ctx context.Context) jobs.YouTubeAccount {
	t.Helper()
	a := jobs.YouTubeAccount{ID: strings.Repeat("e", 32), Label: "Test account", ChannelID: "UC" + strings.Repeat("a", 22)}
	if err := m.store.AddYouTubeAccount(ctx, a); err != nil {
		t.Fatal(err)
	}
	credentials, _ := json.Marshal(ytCredentials{ClientID: "desktop.apps.googleusercontent.com", ClientSecret: "synthetic-secret"})
	blob, err := m.file(a.ID, ".client")
	if err != nil {
		t.Fatal(err)
	}
	if err = blob.Save(ctx, credentials); err != nil {
		t.Fatal(err)
	}
	return a
}

func TestYouTubeVerifyRequiresSavedTokenAndMarksFailure(t *testing.T) {
	m, ctx := newYouTubeTestManager(t), context.Background()
	a := addTestYouTubeAccount(t, m, ctx)
	s := &Server{YouTube: m}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/youtube/accounts/"+a.ID+"/verify", nil)
	req.SetPathValue("id", a.ID)
	rec := httptest.NewRecorder()
	s.verifyYouTube(rec, req)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("verify status=%d body=%s", rec.Code, rec.Body.String())
	}
	status, err := m.Status(ctx, a.ID)
	if err != nil || status["status"] != "verification_failed" || status["verified_at"] != nil {
		t.Fatalf("verification status=%v err=%v", status, err)
	}
}

func TestYouTubeAccountDeleteProtectsQueuedWorkAndRemovesSecrets(t *testing.T) {
	m, ctx := newYouTubeTestManager(t), context.Background()
	a := addTestYouTubeAccount(t, m, ctx)
	payload, _ := json.Marshal(map[string]string{"account_id": a.ID})
	job, _, err := m.store.Create(ctx, jobs.Request{Kind: "youtube_upload", Key: "account-delete-guard-test", Payload: payload})
	if err != nil {
		t.Fatal(err)
	}
	checkpointPath := filepath.Join(m.root, "checkpoints", a.ID+"-"+job.ID+".dpapi")
	checkpoint, err := m.protected(checkpointPath)
	if err != nil {
		t.Fatal(err)
	}
	if err = checkpoint.Save(ctx, []byte("synthetic checkpoint")); err != nil {
		t.Fatal(err)
	}
	s := &Server{YouTube: m}
	deleteRequest := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodDelete, "/api/v1/youtube/accounts/"+a.ID, nil)
		req.SetPathValue("id", a.ID)
		rec := httptest.NewRecorder()
		s.deleteYouTubeAccount(rec, req)
		return rec
	}
	if rec := deleteRequest(); rec.Code != http.StatusConflict {
		t.Fatalf("delete with queued upload status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, err = m.credential(ctx, a.ID); err != nil {
		t.Fatalf("credentials were removed despite conflict: %v", err)
	}
	if _, err = m.store.Cancel(ctx, job.ID); err != nil {
		t.Fatal(err)
	}
	if rec := deleteRequest(); rec.Code != http.StatusConflict {
		t.Fatalf("unresolved legacy checkpoint did not block deletion: %d %s", rec.Code, rec.Body.String())
	}
	if _, err = checkpoint.Load(ctx); err != nil {
		t.Fatal("unresolved checkpoint was removed")
	}
	// Simulate a separately reviewed, removed synthetic checkpoint. The
	// production DELETE endpoint itself must never abandon it implicitly.
	if err = checkpoint.Delete(ctx); err != nil {
		t.Fatal(err)
	}
	if rec := deleteRequest(); rec.Code != http.StatusNoContent {
		t.Fatalf("delete after cancel status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, err = m.store.YouTubeAccount(ctx, a.ID); err != jobs.ErrNotFound {
		t.Fatalf("account remains after delete: %v", err)
	}
	if _, err = m.credential(ctx, a.ID); err == nil {
		t.Fatal("client credentials remain after account deletion")
	}
	if _, err = checkpoint.Load(ctx); err == nil {
		t.Fatal("upload checkpoint remains after account deletion")
	}
}

func TestYouTubeWaitingSpaceWithoutCheckpointCanStartFreshButNeedsReviewCannot(t *testing.T) {
	m, ctx := newYouTubeTestManager(t), context.Background()
	accountID := strings.Repeat("f", 32)
	payload, _ := json.Marshal(uploadPayload{AccountID: accountID, Title: "Test", Privacy: "private"})
	job, _, err := m.store.Create(ctx, jobs.Request{Kind: "youtube_upload", Key: "waiting-space-no-checkpoint-test", Payload: payload})
	if err != nil {
		t.Fatal(err)
	}
	claimed, err := m.store.Claim(ctx, 30*time.Second)
	if err != nil || claimed.ID != job.ID {
		t.Fatalf("claim: %+v %v", claimed, err)
	}
	if err = m.store.Finish(ctx, claimed.ID, claimed.LeaseToken, jobs.WaitingSpace, nil, "preflight space"); err != nil {
		t.Fatal(err)
	}
	waiting, err := m.store.Get(ctx, job.ID)
	if err != nil || !waiting.FreshUploadRetry {
		t.Fatalf("missing durable fresh provenance: %+v %v", waiting, err)
	}
	if err = m.CanResume(ctx, waiting); err != nil {
		t.Fatalf("waiting-space job without checkpoint should restart safely: %v", err)
	}
	needsReview := job
	needsReview.State = jobs.NeedsReview
	if err = m.CanResume(ctx, needsReview); err != jobs.ErrConflict {
		t.Fatalf("needs-review job without checkpoint error=%v, want conflict", err)
	}
}
