package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/jobs"
	"github.com/whiteexcellent/vod-automation/internal/oauth"
	"github.com/whiteexcellent/vod-automation/internal/youtube"
)

const reconcileVideoID = "MockVideo01"

func effectReviewJob(t *testing.T, m *YouTubeManager, kind string, payload any, canceled bool, result json.RawMessage) jobs.Job {
	t.Helper()
	ctx := context.Background()
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	created, _, err := m.store.Create(ctx, jobs.Request{Kind: kind, Key: "review-" + kind, Payload: raw})
	if err != nil {
		t.Fatal(err)
	}
	j, err := m.store.Claim(ctx, 30*time.Second)
	if err != nil || j.ID != created.ID {
		t.Fatalf("claim: %v", err)
	}
	if canceled {
		if _, err := m.store.Cancel(ctx, j.ID); err != nil {
			t.Fatal(err)
		}
	}
	if err := m.store.Finish(ctx, j.ID, j.LeaseToken, jobs.NeedsReview, result, "synthetic uncertain effect"); err != nil {
		t.Fatal(err)
	}
	j, err = m.store.Get(ctx, j.ID)
	if err != nil || j.State != jobs.NeedsReview || j.CancelRequested != canceled {
		t.Fatalf("review fixture: %+v %v", j, err)
	}
	return j
}

func effectMockAccount(t *testing.T, m *YouTubeManager) jobs.YouTubeAccount {
	t.Helper()
	ctx := context.Background()
	a := addTestYouTubeAccount(t, m, ctx)
	tokenStore, err := m.tokenStore(a.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err = tokenStore.Save(ctx, oauth.Token{AccessToken: "fixture-access", RefreshToken: "fixture-refresh", TokenType: "Bearer", Scope: oauth.ScopeYouTube, Expiry: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	a, err = m.store.YouTubeAccount(ctx, a.ID)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func effectResponse(r *http.Request, body string, status int) *http.Response {
	return &http.Response{Request: r, StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}
}

func requireEffectRead(t *testing.T, r *http.Request) {
	t.Helper()
	if r.Method != http.MethodGet || r.Header.Get("Authorization") != "Bearer fixture-access" || r.URL.Host != "www.googleapis.com" {
		t.Fatal("reconciliation dispatched an unexpected request")
	}
}

func requireReviewUnchanged(t *testing.T, m *YouTubeManager, original jobs.Job) {
	t.Helper()
	current, err := m.store.Get(context.Background(), original.ID)
	if err != nil || current.State != jobs.NeedsReview || !current.UpdatedAt.Equal(original.UpdatedAt) ||
		current.Attempts != original.Attempts || current.Error != original.Error || current.CancelRequested != original.CancelRequested ||
		!bytes.Equal(current.Result, original.Result) || !bytes.Equal(current.Payload, original.Payload) {
		t.Fatalf("review job was altered: %+v %v", current, err)
	}
}

func TestYouTubeMetadataEffectReadOnlyPositiveReconciliation(t *testing.T) {
	ctx := context.Background()
	m := newYouTubeTestManager(t)
	a := effectMockAccount(t, m)
	title, description, category := "New title", "New description", "24"
	tags := []string{"one", "two"}
	p := videoEditPayload{AccountID: a.ID, VideoID: reconcileVideoID, Title: &title, Description: &description, CategoryID: &category, Tags: &tags}
	old := json.RawMessage(fmt.Sprintf(`{"video":{"id":%q,"snippet":{"channelId":%q,"title":"Old title"}}}`, reconcileVideoID, a.ChannelID))
	j := effectReviewJob(t, m, "youtube_metadata", p, false, old)
	var currentTitle, owner = "Old title", a.ChannelID
	mode := "present"
	reads := 0
	m.httpClient = &http.Client{Transport: studioMockTransport(func(r *http.Request) (*http.Response, error) {
		requireEffectRead(t, r)
		reads++
		switch r.URL.Path {
		case "/youtube/v3/channels":
			return effectResponse(r, fmt.Sprintf(`{"items":[{"id":%q}]}`, a.ChannelID), 200), nil
		case "/youtube/v3/videos":
			if r.URL.Query().Get("id") != reconcileVideoID {
				t.Fatal("metadata proof queried a different video")
			}
			if mode == "unavailable" {
				return effectResponse(r, "", 503), nil
			}
			return effectResponse(r, fmt.Sprintf(`{"items":[{"id":%q,"snippet":{"channelId":%q,"title":%q,"description":%q,"categoryId":%q,"tags":["one","two"]},"status":{"privacyStatus":"private"}}]}`, reconcileVideoID, owner, currentTitle, description, category), 200), nil
		default:
			t.Fatal("unexpected metadata proof endpoint")
			return nil, nil
		}
	})}
	for _, mismatch := range []string{"stale title", "foreign owner", "unavailable"} {
		switch mismatch {
		case "foreign owner":
			currentTitle, owner = title, "UC"+strings.Repeat("z", 22)
		case "unavailable":
			owner, mode = a.ChannelID, "unavailable"
		}
		if _, err := m.ReconcileEffect(ctx, j); !errors.Is(err, jobs.ErrConflict) {
			t.Fatalf("%s: expected review conflict, got %v", mismatch, err)
		}
		requireReviewUnchanged(t, m, j)
	}
	mode = "present"
	stale := j
	stale.UpdatedAt = stale.UpdatedAt.Add(-time.Millisecond)
	if _, err := m.ReconcileEffect(ctx, stale); !errors.Is(err, jobs.ErrConflict) {
		t.Fatalf("stale snapshot committed: %v", err)
	}
	requireReviewUnchanged(t, m, j)
	out, err := m.ReconcileEffect(ctx, j)
	if err != nil || out.ID != j.ID || out.State != jobs.Succeeded || out.Progress != 100 || out.Attempts != j.Attempts || out.Error != "" || !out.UpdatedAt.After(j.UpdatedAt) {
		t.Fatalf("positive metadata proof did not commit: %+v %v", out, err)
	}
	var report struct {
		Video      youtube.Video `json:"video"`
		Reconciled bool          `json:"reconciled"`
		Proof      string        `json:"proof"`
	}
	if json.Unmarshal(out.Result, &report) != nil || !report.Reconciled || report.Proof != "current_provider_state" || report.Video.ID != reconcileVideoID || report.Video.Snippet.Title != title || reads != 10 {
		t.Fatalf("incorrect metadata proof result: %s reads=%d", out.Result, reads)
	}
	if _, err := m.ReconcileEffect(ctx, j); !errors.Is(err, jobs.ErrConflict) {
		t.Fatalf("stale positive observation reused after commit: %v", err)
	}
}

func TestYouTubePlaylistEffectReadOnlyPositiveReconciliation(t *testing.T) {
	ctx := context.Background()
	m := newYouTubeTestManager(t)
	a := effectMockAccount(t, m)
	p := playlistPayload{AccountID: a.ID, PlaylistID: "PLfixture", VideoID: reconcileVideoID}
	j := effectReviewJob(t, m, "youtube_playlist_add", p, false, nil)
	present, wrong := false, false
	reads := 0
	m.httpClient = &http.Client{Transport: studioMockTransport(func(r *http.Request) (*http.Response, error) {
		requireEffectRead(t, r)
		reads++
		switch r.URL.Path {
		case "/youtube/v3/channels":
			return effectResponse(r, fmt.Sprintf(`{"items":[{"id":%q,"contentDetails":{"relatedPlaylists":{"uploads":"UUfixture"}}}]}`, a.ChannelID), 200), nil
		case "/youtube/v3/videos":
			return effectResponse(r, fmt.Sprintf(`{"items":[{"id":%q,"snippet":{"channelId":%q}}]}`, p.VideoID, a.ChannelID), 200), nil
		case "/youtube/v3/playlists":
			return effectResponse(r, fmt.Sprintf(`{"items":[{"id":%q,"snippet":{"channelId":%q}}]}`, p.PlaylistID, a.ChannelID), 200), nil
		case "/youtube/v3/playlistItems":
			if r.URL.Query().Get("playlistId") != p.PlaylistID || r.URL.Query().Get("videoId") != p.VideoID {
				t.Fatal("wrong playlist membership query")
			}
			if !present {
				return effectResponse(r, `{"items":[]}`, 200), nil
			}
			playlist := p.PlaylistID
			if wrong {
				playlist = "PLforeign"
			}
			return effectResponse(r, fmt.Sprintf(`{"items":[{"id":"item1","snippet":{"playlistId":%q,"resourceId":{"kind":"youtube#video","videoId":%q}},"contentDetails":{"videoId":%q}}]}`, playlist, p.VideoID, p.VideoID), 200), nil
		default:
			t.Fatal("unexpected playlist proof endpoint")
			return nil, nil
		}
	})}
	if _, err := m.ReconcileEffect(ctx, j); !errors.Is(err, jobs.ErrConflict) {
		t.Fatalf("absent membership replayed or confirmed: %v", err)
	}
	requireReviewUnchanged(t, m, j)
	present, wrong = true, true
	if _, err := m.ReconcileEffect(ctx, j); !errors.Is(err, jobs.ErrConflict) {
		t.Fatalf("foreign playlist membership accepted: %v", err)
	}
	requireReviewUnchanged(t, m, j)
	wrong = false
	out, err := m.ReconcileEffect(ctx, j)
	if err != nil || out.ID != j.ID || out.State != jobs.Succeeded || out.Attempts != j.Attempts || out.Progress != 100 {
		t.Fatalf("playlist proof did not commit: %+v %v", out, err)
	}
	var report struct {
		Reconciled     bool   `json:"reconciled"`
		AlreadyPresent bool   `json:"already_present"`
		VideoID        string `json:"video_id"`
		PlaylistID     string `json:"playlist_id"`
	}
	if json.Unmarshal(out.Result, &report) != nil || !report.Reconciled || !report.AlreadyPresent || report.VideoID != p.VideoID || report.PlaylistID != p.PlaylistID || reads != 15 {
		t.Fatalf("incorrect membership proof: %s reads=%d", out.Result, reads)
	}
}

func TestYouTubeEffectReconciliationCanceledAndContradictoryEvidence(t *testing.T) {
	ctx := context.Background()
	for _, canceled := range []bool{true, false} {
		t.Run(fmt.Sprintf("canceled_%t", canceled), func(t *testing.T) {
			m := newYouTubeTestManager(t)
			a := effectMockAccount(t, m)
			title := "Desired"
			p := videoEditPayload{AccountID: a.ID, VideoID: reconcileVideoID, Title: &title}
			contradiction := json.RawMessage(fmt.Sprintf(`{"video":{"id":%q,"snippet":{"channelId":%q}}}`, reconcileVideoID, "UC"+strings.Repeat("z", 22)))
			j := effectReviewJob(t, m, "youtube_metadata", p, canceled, contradiction)
			reads := 0
			m.httpClient = &http.Client{Transport: studioMockTransport(func(r *http.Request) (*http.Response, error) {
				requireEffectRead(t, r)
				reads++
				if canceled {
					t.Fatal("canceled review reached provider")
				}
				if r.URL.Path == "/youtube/v3/channels" {
					return effectResponse(r, fmt.Sprintf(`{"items":[{"id":%q}]}`, a.ChannelID), 200), nil
				}
				return effectResponse(r, fmt.Sprintf(`{"items":[{"id":%q,"snippet":{"channelId":%q,"title":%q}}]}`, p.VideoID, a.ChannelID, title), 200), nil
			})}
			if _, err := m.ReconcileEffect(ctx, j); !errors.Is(err, jobs.ErrConflict) {
				t.Fatalf("canceled or contradictory evidence committed: %v", err)
			}
			requireReviewUnchanged(t, m, j)
			if !canceled && reads != 2 {
				t.Fatal("test did not reach the positive provider proof and CAS")
			}
		})
	}
}

func TestYouTubeEffectReconcileConcurrentCommitWinsCAS(t *testing.T) {
	ctx := context.Background()
	m := newYouTubeTestManager(t)
	a := effectMockAccount(t, m)
	title := "Desired"
	p := videoEditPayload{AccountID: a.ID, VideoID: reconcileVideoID, Title: &title}
	j := effectReviewJob(t, m, "youtube_metadata", p, false, nil)
	var winner jobs.Job
	reads := 0
	m.httpClient = &http.Client{Transport: studioMockTransport(func(r *http.Request) (*http.Response, error) {
		requireEffectRead(t, r)
		reads++
		if r.URL.Path == "/youtube/v3/channels" {
			return effectResponse(r, fmt.Sprintf(`{"items":[{"id":%q}]}`, a.ChannelID), 200), nil
		}
		// Simulate another trusted observer committing its positive proof
		// while the first caller is waiting for the provider response.
		v := youtube.Video{ID: p.VideoID, Snippet: youtube.Snippet{ChannelID: a.ChannelID, Title: title}}
		proof, err := json.Marshal(map[string]any{
			"reconciled": true, "proof": "current_provider_state", "account_id": a.ID,
			"channel_id": a.ChannelID, "video": v, "observation": "competing-commit",
		})
		if err != nil {
			t.Fatal(err)
		}
		winner, err = m.store.ReconcileYouTubeEffect(ctx, j, a, proof)
		if err != nil || winner.State != jobs.Succeeded {
			t.Fatalf("competing observer did not commit: %v", err)
		}
		return effectResponse(r, fmt.Sprintf(`{"items":[{"id":%q,"snippet":{"channelId":%q,"title":%q}}]}`, p.VideoID, a.ChannelID, title), 200), nil
	})}
	if _, err := m.ReconcileEffect(ctx, j); !errors.Is(err, jobs.ErrConflict) {
		t.Fatalf("late observer overwrote competing proof: %v", err)
	}
	final, err := m.store.Get(ctx, j.ID)
	if err != nil || final.State != jobs.Succeeded || final.Attempts != j.Attempts || !bytes.Equal(final.Result, winner.Result) ||
		!final.UpdatedAt.Equal(winner.UpdatedAt) || reads != 2 {
		t.Fatalf("winner's durable proof changed: %v", err)
	}
}

func TestYouTubeReauthorizationMarkerInvalidatesFreshStatus(t *testing.T) {
	m := newYouTubeTestManager(t)
	ctx := context.Background()
	a := effectMockAccount(t, m)
	m.setAuth(a.ID, "connected")
	store, err := m.tokenStore(a.ID)
	if err != nil {
		t.Fatal(err)
	}
	token, err := store.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	token.ReauthorizationRequired = true
	if err = store.Save(ctx, token); err != nil {
		t.Fatal(err)
	}
	m.httpClient = &http.Client{Transport: studioMockTransport(func(r *http.Request) (*http.Response, error) {
		t.Fatal("revoked token reached provider")
		return nil, nil
	})}
	for _, verify := range []bool{false, true} {
		if verify {
			if _, err := m.Verify(ctx, a.ID); !errors.Is(err, oauth.ErrReauthorize) {
				t.Fatalf("revoked token verification: %v", err)
			}
		}
		status, err := m.Status(ctx, a.ID)
		if err != nil || status["status"] != "reauthorization_required" || status["verified_at"] != nil {
			t.Fatalf("revoked account incorrectly connected: %v %v", status, err)
		}
	}
}

func TestYouTubeResumeRejectsWrongOrUnboundPartialCheckpoint(t *testing.T) {
	m := newYouTubeTestManager(t)
	ctx := context.Background()
	a := effectMockAccount(t, m)
	j := effectReviewJob(t, m, "youtube_upload", uploadPayload{AccountID: a.ID, Title: "Fixture"}, false, nil)
	cpStore, err := m.checkpoint(a.ID, j.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	partial := youtube.Checkpoint{SourceSize: 100, SourceSHA256: strings.Repeat("ab", 32), Offset: 10, SessionURL: "https://www.googleapis.com/upload/youtube/v3/videos?upload_id=fixture"}
	for _, channel := range []string{"", "UC" + strings.Repeat("z", 22), a.ChannelID} {
		partial.ChannelID = channel
		if err := cpStore.Save(ctx, j.ID, partial); err != nil {
			t.Fatal(err)
		}
		err = m.CanResume(ctx, j)
		if channel == a.ChannelID {
			if err != nil {
				t.Fatalf("exact bound checkpoint rejected: %v", err)
			}
		} else if !errors.Is(err, jobs.ErrConflict) {
			t.Fatalf("foreign or unbound checkpoint accepted: %v", err)
		}
	}
}
