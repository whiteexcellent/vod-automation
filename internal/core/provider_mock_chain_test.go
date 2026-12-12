package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/assets"
	"github.com/whiteexcellent/vod-automation/internal/chat"
	"github.com/whiteexcellent/vod-automation/internal/download"
	"github.com/whiteexcellent/vod-automation/internal/jobs"
	"github.com/whiteexcellent/vod-automation/internal/kick"
	"github.com/whiteexcellent/vod-automation/internal/media"
	"github.com/whiteexcellent/vod-automation/internal/oauth"
	"github.com/whiteexcellent/vod-automation/internal/youtube"
)

// The poller must keep exact local identity even if an app token is rejected,
// a provider is unavailable, or a later result has no explicit live flag.
// No completed-media discovery is implied by any successful poll.
func TestProviderMockChainKickOutageAndTokenRenewal(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	root := t.TempDir()
	s, err := jobs.Open(ctx, filepath.Join(root, "jobs.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ch, err := chat.Open(ctx, filepath.Join(root, "chat.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer ch.Close()
	reg, err := s.CreateChannel(ctx, "kick", "fixture")
	if err != nil {
		t.Fatal(err)
	}
	var tokens, polls atomic.Int32
	const id = "9007199254740993"
	start := time.Now().UTC().Add(-time.Hour).Truncate(time.Millisecond)
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/oauth/token":
			if r.ParseForm() != nil || r.Form.Get("grant_type") != "client_credentials" {
				t.Error("unexpected app token request")
				w.WriteHeader(400)
				return
			}
			fmt.Fprintf(w, `{"access_token":"app-%d","expires_in":3600}`, tokens.Add(1))
		case r.Method == http.MethodGet && r.URL.Path == "/public/v1/channels":
			n := polls.Add(1)
			q := r.URL.Query()
			if n == 1 {
				if q.Get("slug") != reg.Slug || q.Has("broadcaster_user_id") {
					t.Error("initial lookup not scoped to the registration")
				}
			} else if q.Get("broadcaster_user_id") != id || q.Has("slug") {
				t.Error("subsequent lookup lost the pinned decimal identity")
			}
			wantToken := "Bearer app-1"
			if n >= 3 {
				wantToken = "Bearer app-2"
			}
			if r.Header.Get("Authorization") != wantToken {
				t.Error("unexpected app token")
			}
			switch n {
			case 1:
				fmt.Fprintf(w, `{"data":[{"broadcaster_user_id":%s,"slug":"fixture","stream_title":"Stream","stream":{"is_live":true,"start_time":%q}}]}`, id, start.Format(time.RFC3339Nano))
			case 2:
				w.WriteHeader(401)
			case 3:
				w.Header().Set("Retry-After", "7")
				w.WriteHeader(503)
			case 4:
				fmt.Fprint(w, `{"data":[{"broadcaster_user_id":9007199254740994,"slug":"fixture"}]}`)
			case 5:
				fmt.Fprintf(w, `{"data":[{"broadcaster_user_id":%s,"slug":"renamed","stream":{}}]}`, id)
			default:
				t.Error("unexpected repeat poll")
				w.WriteHeader(500)
			}
		default:
			t.Error("unexpected provider path")
			w.WriteHeader(400)
		}
	}))
	defer mock.Close()
	client, err := kick.New(kick.Config{ClientID: "fixture", ClientSecret: "fixture", APIBase: mock.URL, TokenURL: mock.URL + "/oauth/token", HTTPClient: mock.Client()})
	if err != nil {
		t.Fatal(err)
	}
	m := KickMonitor{Client: client, Channels: s, Chat: ch, Bus: jobs.NewBus()}
	checkObservation := func() {
		t.Helper()
		rows, e := ch.Streams(ctx, reg.Slug, 10)
		if e != nil || len(rows) != 1 || rows[0].BroadcasterID != id || rows[0].EndedAt != nil || !rows[0].StartedAt.Equal(start) {
			t.Fatalf("poll changed live evidence: %+v %v", rows, e)
		}
		if workflows, _, e := s.Workflows(ctx, "", 10); e != nil || len(workflows) != 0 {
			t.Fatalf("poll invented a workflow: %+v %v", workflows, e)
		}
		if _, e := s.Claim(ctx, time.Minute); !errors.Is(e, jobs.ErrNotFound) {
			t.Fatalf("poll queued work: %v", e)
		}
	}
	if err = m.poll(ctx); err != nil {
		t.Fatal(err)
	}
	checkObservation()
	var he *kick.HTTPError
	if err = m.poll(ctx); !errors.As(err, &he) || he.Status != 401 || polls.Load() != 2 || tokens.Load() != 1 {
		t.Fatalf("401 silently replayed or not surfaced: %v calls=%d tokens=%d", err, polls.Load(), tokens.Load())
	}
	checkObservation()
	if err = m.poll(ctx); !errors.As(err, &he) || he.Status != 503 || he.RetryAfter != 7*time.Second || tokens.Load() != 2 {
		t.Fatalf("renewed token/outage evidence: %v tokens=%d", err, tokens.Load())
	}
	checkObservation()
	if err = m.poll(ctx); err == nil {
		t.Fatal("foreign broadcaster accepted")
	}
	checkObservation()
	if err = m.poll(ctx); err != nil {
		t.Fatal(err)
	}
	checkObservation()
	got, err := s.RegisteredChannel(ctx, "kick", reg.Slug)
	if err != nil || got.ID != reg.ID || got.BroadcasterID != id || got.ProviderSlug != "renamed" || polls.Load() != 5 || tokens.Load() != 2 {
		t.Fatalf("renewal/rename binding: %+v %v polls=%d tokens=%d", got, err, polls.Load(), tokens.Load())
	}
}

// Uses a synthetic completed receipt and an injected probe, the production
// receipt publisher/reconciler, real SQLite, and a deny-by-default HTTP
// transport. No FFmpeg, FFprobe, browser, remote provider or source GET.
func TestProviderMockChainPausedReceiptPrivateThumbnailRecovery(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	root := t.TempDir()
	var store *jobs.Store
	var library *assets.Library
	var archive *chat.Store
	var manager *YouTubeManager
	var server *Server
	blobs := map[string]*youtubeTestBlob{}
	protected := func(path string) (oauth.BytesStore, error) {
		if blobs[path] == nil {
			blobs[path] = &youtubeTestBlob{}
		}
		return blobs[path], nil
	}
	var transport http.RoundTripper
	closeStores := func() {
		if archive != nil {
			_ = archive.Close()
			archive = nil
		}
		if library != nil {
			_ = library.Close()
			library = nil
		}
		if store != nil {
			_ = store.Close()
			store = nil
		}
	}
	defer closeStores()
	probeCalls := 0
	reopen := func() {
		t.Helper()
		closeStores()
		var err error
		store, err = jobs.Open(ctx, filepath.Join(root, "jobs.sqlite"))
		if err != nil {
			t.Fatal(err)
		}
		library, err = assets.Open(filepath.Join(root, "media"), store, 0, 4*assets.MiB)
		if err != nil {
			t.Fatal(err)
		}
		archive, err = chat.Open(ctx, filepath.Join(root, "chat.sqlite"))
		if err != nil {
			t.Fatal(err)
		}
		manager = &YouTubeManager{root: filepath.Join(root, "youtube"), ctx: ctx, store: store, library: library, busy: map[string]bool{}, auth: map[string]string{}, protected: protected}
		if transport != nil {
			manager.httpClient = &http.Client{Transport: transport}
		}
		server = &Server{Store: store, Library: library, Chat: archive, Bus: jobs.NewBus(), YouTube: manager, Capabilities: map[string]Capability{"media_download": {Available: true}, "youtube_upload": {Available: true}}}
		server.ReconcileDownload = NewDownloadReconciler(library, func(_ context.Context, path string) (media.MediaInfo, error) {
			probeCalls++
			st, e := os.Stat(path)
			if e != nil {
				return media.MediaInfo{}, e
			}
			return media.MediaInfo{SizeBytes: st.Size(), DurationSeconds: 12, Streams: []media.Stream{{Type: "video", Width: 1280, Height: 720, AverageFrameRate: "60/1", FrameRate: "60/1"}}}, nil
		})
	}
	reopen()
	reg, err := store.CreateChannel(ctx, "kick", "chainfixture")
	if err != nil {
		t.Fatal(err)
	}
	observed := p0E2ESignedEnd(t, ctx, server, reg.Slug)
	noClaim := func() {
		t.Helper()
		if _, e := store.Claim(ctx, time.Minute); !errors.Is(e, jobs.ErrNotFound) {
			t.Fatalf("unexpected runnable job: %v", e)
		}
	}
	advance := func(want int) {
		t.Helper()
		if n, e := store.AdvanceWorkflows(ctx, true); e != nil || n != want {
			t.Fatalf("advanced %d wanted %d: %v", n, want, e)
		}
	}
	noClaim()
	advance(0)
	a := addTestYouTubeAccount(t, manager, ctx)
	tokenStore, err := manager.tokenStore(a.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err = tokenStore.Save(ctx, oauth.Token{AccessToken: "expired-access", RefreshToken: "original-refresh", TokenType: "Bearer", Expiry: time.Now().Add(-time.Hour), Scope: oauth.ScopeYouTube}); err != nil {
		t.Fatal(err)
	}
	var cover bytes.Buffer
	if err = png.Encode(&cover, image.NewRGBA(image.Rect(0, 0, 2, 2))); err != nil {
		t.Fatal(err)
	}
	thumb, err := library.Import(ctx, "cover.png", int64(cover.Len()), bytes.NewReader(cover.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	data := bytes.Repeat([]byte{0x42}, 2048)
	copy(data, []byte{0, 0, 0, 24, 'f', 't', 'y', 'p', 'i', 's', 'o', 'm'})
	refreshes, channelReads, posts, puts, probes, thumbnails, videoReads := 0, 0, 0, 0, 0, 0, 0
	const videoID = "MockVideo01"
	video := fmt.Sprintf(`{"id":%q,"snippet":{"channelId":%q},"status":{"privacyStatus":"private"}}`, videoID, a.ChannelID)
	transport = studioMockTransport(func(r *http.Request) (*http.Response, error) {
		if r.Body != nil {
			defer r.Body.Close()
		}
		if r.URL.Scheme != "https" {
			t.Fatal("unexpected scheme")
		}
		if r.URL.Host == "oauth2.googleapis.com" && r.URL.Path == "/token" && r.Method == http.MethodPost {
			refreshes++
			if r.ParseForm() != nil || r.Form.Get("grant_type") != "refresh_token" || r.Form.Get("refresh_token") != "original-refresh" {
				t.Fatal("unexpected OAuth refresh")
			}
			if refreshes == 1 {
				return effectResponse(r, "", 503), nil
			}
			return effectResponse(r, `{"access_token":"renewed-access","refresh_token":"rotated-refresh","token_type":"Bearer","expires_in":3600}`, 200), nil
		}
		if r.URL.Host != "www.googleapis.com" || r.Header.Get("Authorization") != "Bearer renewed-access" {
			t.Fatalf("unexpected mock request %s %s", r.Method, r.URL.Path)
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/youtube/v3/channels":
			channelReads++
			if r.URL.Query().Get("mine") != "true" {
				t.Fatal("unscoped owner check")
			}
			return effectResponse(r, fmt.Sprintf(`{"items":[{"id":%q}]}`, a.ChannelID), 200), nil
		case r.Method == http.MethodPost && r.URL.Path == "/upload/youtube/v3/videos":
			posts++
			var metadata struct {
				Snippet youtube.Snippet `json:"snippet"`
				Status  youtube.Status  `json:"status"`
			}
			if e := json.NewDecoder(r.Body).Decode(&metadata); e != nil || metadata.Status.Privacy != youtube.Private || metadata.Status.MadeForKids == nil || *metadata.Status.MadeForKids || metadata.Snippet.Title != "Fixture stream | chainfixture" || r.URL.Query().Get("notifySubscribers") != "false" || r.URL.Query().Get("uploadType") != "resumable" {
				t.Fatalf("unexpected upload metadata: %+v %v", metadata, e)
			}
			res := effectResponse(r, "", 200)
			res.Header.Set("Location", "https://www.googleapis.com/upload/youtube/v3/videos?upload_id=chain-fixture")
			return res, nil
		case r.Method == http.MethodPut && r.URL.Path == "/upload/youtube/v3/videos" && r.URL.Query().Get("upload_id") == "chain-fixture":
			if r.Header.Get("Content-Range") == fmt.Sprintf("bytes */%d", len(data)) {
				probes++
				if puts != 1 {
					t.Fatal("status probe before media delivery")
				}
				return effectResponse(r, video, 200), nil
			}
			puts++
			b, e := io.ReadAll(r.Body)
			if e != nil || !bytes.Equal(b, data) || r.Header.Get("Content-Range") != fmt.Sprintf("bytes 0-%d/%d", len(data)-1, len(data)) {
				t.Fatalf("wrong media transfer: %d bytes, %v", len(b), e)
			}
			return nil, errors.New("synthetic lost acknowledgement after acceptance")
		case r.Method == http.MethodGet && r.URL.Path == "/youtube/v3/videos":
			videoReads++
			if r.URL.Query().Get("id") != videoID {
				t.Fatal("lookup on wrong video")
			}
			return effectResponse(r, `{"items":[`+video+`]}`, 200), nil
		case r.Method == http.MethodPost && r.URL.Path == "/upload/youtube/v3/thumbnails/set":
			thumbnails++
			b, e := io.ReadAll(r.Body)
			if e != nil || !bytes.Equal(b, cover.Bytes()) || r.URL.Query().Get("videoId") != videoID || r.Header.Get("Content-Type") != "image/png" {
				t.Fatalf("wrong thumbnail transfer: %d bytes, %v", len(b), e)
			}
			if thumbnails == 1 {
				return effectResponse(r, "", 503), nil
			}
			return effectResponse(r, "", 200), nil
		default:
			t.Fatalf("unexpected provider operation %s %s", r.Method, r.URL.Path)
			return nil, errors.New("unexpected mock operation")
		}
	})
	manager.httpClient = &http.Client{Transport: transport}
	if _, err = manager.Verify(ctx, a.ID); err == nil || refreshes != 1 || channelReads != 0 {
		t.Fatalf("outage did not stop verification: %v refreshes=%d reads=%d", err, refreshes, channelReads)
	}
	kids := false
	spec := jobs.WorkflowSpec{Channel: reg.Slug, SourceID: "operator-source", SourceTitle: observed.Title, Start: observed.StartedAt, End: *observed.EndedAt, StreamBroadcasterID: observed.BroadcasterID, URL: "https://media.example.test/fixture.mp4", Name: "fixture.mp4", AccountID: a.ID, TitleTemplate: "{source_title} | {channel}", MadeForKids: &kids, ThumbnailAssetID: thumb.ID}
	create := func(spec jobs.WorkflowSpec, authorized bool, want int) jobs.Workflow {
		t.Helper()
		b, e := json.Marshal(workflowInput{WorkflowSpec: spec, Authorized: authorized})
		if e != nil {
			t.Fatal(e)
		}
		r := httptest.NewRequest("POST", "/api/v1/workflows", bytes.NewReader(b)).WithContext(ctx)
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		server.createWorkflow(w, r)
		if w.Code != want {
			t.Fatalf("workflow status=%d want=%d %s", w.Code, want, w.Body.String())
		}
		var result jobs.Workflow
		if want < 300 && json.Unmarshal(w.Body.Bytes(), &result) != nil {
			t.Fatal("invalid workflow response")
		}
		return result
	}
	create(spec, false, 400)
	create(spec, true, 409) // verification failed; no upload authority
	noClaim()
	if status, e := manager.Verify(ctx, a.ID); e != nil || status["status"] != "connected" || refreshes != 2 {
		t.Fatalf("renewal: %+v %v refreshes=%d", status, e, refreshes)
	}
	if saved, e := tokenStore.Load(ctx); e != nil || saved.RefreshToken != "rotated-refresh" {
		t.Fatalf("rotated token not retained: %v", e)
	}
	if err = store.SetPaused(ctx, true); err != nil {
		t.Fatal(err)
	}
	wrong := spec
	wrong.StreamBroadcasterID = "9007199254740994"
	create(wrong, true, 409)
	wrong = spec
	wrong.Start = wrong.Start.Add(time.Nanosecond)
	create(wrong, true, 409)
	w := create(spec, true, 201)
	if again := create(spec, true, 200); again.ID != w.ID || again.DownloadJobID != w.DownloadJobID {
		t.Fatal("duplicate create did not return original job")
	}
	wrong = spec
	wrong.URL = "https://media.example.test/other.mp4"
	create(wrong, true, 409)
	noClaim()
	advance(0)
	reopen()
	if paused, e := store.Paused(ctx); e != nil || !paused {
		t.Fatalf("pause did not survive reopen: %v %v", paused, e)
	}
	noClaim()
	if err = store.SetPaused(ctx, false); err != nil {
		t.Fatal(err)
	}
	j, err := store.Claim(ctx, time.Minute)
	if err != nil || j.ID != w.DownloadJobID || j.ChannelID != reg.ID {
		t.Fatalf("wrong download job: %+v %v", j, err)
	}
	advance(0)
	// Test-only receipt simulates a completed transfer. Its publisher checks
	// the actual bytes and binding; RequireCheckpoint prevents a source GET.
	f := &coreDownloadFixture{store: store, library: library, job: j}
	if err = json.Unmarshal(j.Payload, &f.payload); err != nil {
		t.Fatal(err)
	}
	if got := f.writeReceipt(t, download.CheckpointPublished, false); !bytes.Equal(got, data) {
		t.Fatal("unexpected fixture bytes")
	}
	if err = store.Finish(ctx, j.ID, j.LeaseToken, jobs.NeedsReview, nil, "synthetic crash after publication"); err != nil {
		t.Fatal(err)
	}
	reopen()
	advance(0)
	noClaim()
	j, err = store.Get(ctx, j.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err = store.SetPaused(ctx, true); err != nil {
		t.Fatal(err)
	}
	if result, e := server.resumeDownload(ctx, j); e != nil || result.State != jobs.Succeeded || probeCalls != 1 {
		t.Fatalf("receipt reconciliation: %+v %v probes=%d", result, e, probeCalls)
	}
	asset, err := store.Asset(ctx, j.ID)
	if err != nil || asset.SHA256 != coreFixtureDigest(data) || asset.Bytes != int64(len(data)) {
		t.Fatalf("asset proof: %+v %v", asset, err)
	}
	if _, e := os.Stat(filepath.Join(library.Path, ".vod-"+j.ID+".checkpoint.json")); !os.IsNotExist(e) {
		t.Fatalf("completed receipt not cleaned after durable result: %v", e)
	}
	advance(0)
	noClaim()
	if posts+puts+probes+thumbnails != 0 {
		t.Fatal("provider writes before resume")
	}
	if err = store.SetPaused(ctx, false); err != nil {
		t.Fatal(err)
	}
	advance(1)
	advance(0)
	u, err := store.Claim(ctx, time.Minute)
	if err != nil || u.Kind != "youtube_upload" || u.ChannelID != reg.ID || len(u.DependsOn) != 1 || u.DependsOn[0] != j.ID {
		t.Fatalf("wrong upload job: %+v %v", u, err)
	}
	run := func() jobs.Outcome {
		t.Helper()
		out := GuardWorkflowStream(store, archive, manager.Handlers()["youtube_upload"])(ctx, u, func(n int) error { return store.Progress(ctx, u.ID, u.LeaseToken, n) })
		if e := store.Finish(ctx, u.ID, u.LeaseToken, out.State, out.Result, out.Message); e != nil {
			t.Fatal(e)
		}
		return out
	}
	out := run()
	if out.State != jobs.NeedsReview || posts != 1 || puts != 1 || probes != 1 || thumbnails != 1 || !strings.Contains(string(out.Result), `"review_stage":"thumbnail"`) {
		t.Fatalf("lost ACK/thumbnail outage: %+v POST=%d PUT=%d probe=%d thumb=%d", out, posts, puts, probes, thumbnails)
	}
	reopen()
	noClaim()
	advance(0)
	u, err = store.Get(ctx, u.ID)
	if err != nil || u.State != jobs.NeedsReview {
		t.Fatalf("review not durable: %+v %v", u, err)
	}
	cp, err := manager.checkpoint(a.ID, u.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	if saved, e := cp.Load(ctx, u.ID); e != nil || saved.Video.ID != videoID || saved.Video.Status.Privacy != youtube.Private || saved.ChannelID != a.ChannelID || saved.SourceSHA256 != asset.SHA256 || saved.SessionURL != "" {
		t.Fatalf("protected completed identity was not retained: %v", e)
	}
	if err = store.SetPaused(ctx, true); err != nil {
		t.Fatal(err)
	}
	// Explicit resume is a local requeue, not an immediate provider mutation.
	r := httptest.NewRequest("POST", "/api/v1/jobs/"+u.ID+"/resume", nil).WithContext(ctx)
	r.SetPathValue("id", u.ID)
	rec := httptest.NewRecorder()
	server.resumeJob(rec, r)
	if rec.Code != 200 {
		t.Fatalf("thumbnail resume: %d %s", rec.Code, rec.Body.String())
	}
	noClaim()
	if thumbnails != 1 {
		t.Fatal("resume mutated provider while paused")
	}
	if err = store.SetPaused(ctx, false); err != nil {
		t.Fatal(err)
	}
	id := u.ID
	u, err = store.Claim(ctx, time.Minute)
	if err != nil || u.ID != id || u.Attempts != 2 {
		t.Fatalf("retry did not claim original upload: %+v %v", u, err)
	}
	out = run()
	if out.State != jobs.Succeeded || posts != 1 || puts != 1 || probes != 1 || thumbnails != 2 || videoReads < 3 || refreshes != 2 || !strings.Contains(string(out.Result), `"thumbnail_set":true`) {
		t.Fatalf("thumbnail retry changed transfer identity: %+v POST=%d PUT=%d probe=%d thumb=%d reads=%d refresh=%d", out, posts, puts, probes, thumbnails, videoReads, refreshes)
	}
	reopen()
	final, err := store.Workflow(ctx, w.ID)
	if err != nil || final.DownloadState != jobs.Succeeded || final.UploadState != jobs.Succeeded || final.UploadJobID != id {
		t.Fatalf("final workflow: %+v %v", final, err)
	}
	advance(0)
	noClaim()
}
