package core

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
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

// The production downloader deliberately exposes no injectable transport to
// Core. Seed only its completed local receipt (as a crash fixture), then use
// the real downloader, probe, asset registration, recovery and upload paths.
// Raw network/Range/HLS acquisition is tested separately in internal/download.
func TestP0WorkflowSignedEndDurablePublicationAndPrivateUpload(t *testing.T) {
	for _, tc := range []struct {
		name               string
		cancelAfterSession bool
	}{
		{name: "restart_and_lost_upload_response"},
		{name: "cancel_after_session", cancelAfterSession: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
			defer cancel()
			root := t.TempDir()
			service, err := media.New(media.Config{ProbeTimeout: 10 * time.Second})
			if err != nil {
				t.Skipf("real FFmpeg/FFprobe fixture unavailable: %v", err)
			}
			fixture := filepath.Join(root, "fixture.mp4")
			size := "160x90"
			if tc.cancelAfterSession {
				size = "192x108"
			}
			cmd := exec.CommandContext(ctx, "ffmpeg", "-nostdin", "-hide_banner", "-loglevel", "error", "-f", "lavfi", "-i", "testsrc2=size="+size+":rate=60", "-t", "1", "-c:v", "mpeg4", "-threads", "1", "-q:v", "6", "-movflags", "+faststart", fixture)
			if output, e := cmd.CombinedOutput(); e != nil {
				t.Fatalf("local video fixture: %v %s", e, output)
			}
			data, err := os.ReadFile(fixture)
			if err != nil || len(data) == 0 || len(data) > int(assets.MiB) {
				t.Fatalf("fixture size=%d err=%v", len(data), err)
			}
			db := filepath.Join(root, "jobs.sqlite")
			chatDB := filepath.Join(root, "chat.sqlite")
			libraryDir := filepath.Join(root, "media")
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
			reopen := func() {
				t.Helper()
				closeStores()
				var e error
				store, e = jobs.Open(ctx, db)
				if e != nil {
					t.Fatal(e)
				}
				library, e = assets.Open(libraryDir, store, 0, 4*assets.MiB)
				if e != nil {
					t.Fatal(e)
				}
				archive, e = chat.Open(ctx, chatDB)
				if e != nil {
					t.Fatal(e)
				}
				manager = &YouTubeManager{root: filepath.Join(root, "youtube"), ctx: ctx, store: store, library: library, busy: map[string]bool{}, auth: map[string]string{}, protected: protected}
				if transport != nil {
					manager.httpClient = &http.Client{Transport: transport}
				}
				server = &Server{Store: store, Library: library, Chat: archive, Bus: jobs.NewBus(), YouTube: manager, ReconcileDownload: NewDownloadReconciler(library, service.Probe), Capabilities: map[string]Capability{"media_download": {Available: true}, "youtube_upload": {Available: true}}}
			}
			reopen()
			reg, err := store.CreateChannel(ctx, "kick", "e2efixture")
			if err != nil {
				t.Fatal(err)
			}
			a := addTestYouTubeAccount(t, manager, ctx)
			tokens, err := manager.tokenStore(a.ID)
			if err != nil {
				t.Fatal(err)
			}
			if err = tokens.Save(ctx, oauth.Token{AccessToken: "fixture-token", RefreshToken: "fixture-refresh", TokenType: "Bearer", Expiry: time.Now().Add(time.Hour), Scope: oauth.ScopeYouTube}); err != nil {
				t.Fatal(err)
			}

			// The signed end only records observation; it must never silently
			// create a VOD download or choose media on the user's behalf.
			observed := p0E2ESignedEnd(t, ctx, server, reg.Slug)
			if rows, _, e := store.Workflows(ctx, "", 10); e != nil || len(rows) != 0 {
				t.Fatalf("webhook created workflow: %+v %v", rows, e)
			}
			if _, e := store.Claim(ctx, time.Minute); !errors.Is(e, jobs.ErrNotFound) {
				t.Fatalf("webhook queued work: %v", e)
			}

			var posts, mediaPuts, probes, reads int
			videoJSON := fmt.Sprintf(`{"id":"MockVideo01","snippet":{"channelId":%q},"status":{"privacyStatus":"private"}}`, a.ChannelID)
			var workflowID string
			response := func(code int, body string) *http.Response {
				return &http.Response{StatusCode: code, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}
			}
			transport = studioMockTransport(func(r *http.Request) (*http.Response, error) {
				if r.Body != nil {
					defer r.Body.Close()
				}
				if r.URL.Scheme != "https" || r.URL.Host != "www.googleapis.com" || r.Header.Get("Authorization") != "Bearer fixture-token" {
					t.Errorf("unexpected mock request %s %s", r.Method, r.URL)
					return nil, errors.New("unexpected mock destination")
				}
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/youtube/v3/channels" && r.URL.Query().Get("mine") == "true":
					reads++
					return response(200, fmt.Sprintf(`{"items":[{"id":%q}]}`, a.ChannelID)), nil
				case r.Method == http.MethodPost && r.URL.Path == "/upload/youtube/v3/videos":
					posts++
					var body struct {
						Snippet youtube.Snippet `json:"snippet"`
						Status  youtube.Status  `json:"status"`
					}
					if e := json.NewDecoder(r.Body).Decode(&body); e != nil || body.Status.Privacy != youtube.Private || body.Status.MadeForKids == nil || *body.Status.MadeForKids || body.Snippet.Title != "Fixture stream | e2efixture" || r.URL.Query().Get("uploadType") != "resumable" || r.URL.Query().Get("notifySubscribers") != "false" {
						t.Errorf("unexpected upload metadata: %+v %v", body, e)
					}
					res := response(200, "")
					res.Header.Set("Location", "https://www.googleapis.com/upload/youtube/v3/videos?upload_id=e2e-fixture-session")
					if tc.cancelAfterSession {
						if _, e := store.CancelWorkflow(ctx, workflowID); e != nil {
							t.Error(e)
						}
					}
					return res, nil
				case r.Method == http.MethodPut && r.URL.Path == "/upload/youtube/v3/videos" && r.URL.Query().Get("upload_id") == "e2e-fixture-session":
					if strings.HasPrefix(r.Header.Get("Content-Range"), "bytes */") {
						probes++
						if mediaPuts != 1 {
							t.Error("status probe without prior media transfer")
						}
						return response(200, videoJSON), nil
					}
					mediaPuts++
					got, e := io.ReadAll(r.Body)
					if e != nil || !bytes.Equal(got, data) || r.Header.Get("Content-Range") != fmt.Sprintf("bytes 0-%d/%d", len(data)-1, len(data)) {
						t.Errorf("incorrect media bytes/range: bytes=%d err=%v", len(got), e)
					}
					// The remote side accepted all bytes, but the response was
					// lost. The real resumable client must probe, never POST again.
					return nil, errors.New("fixture lost response after remote acceptance")
				default:
					t.Errorf("unexpected mock provider request: %s %s", r.Method, r.URL.Path)
					return nil, errors.New("unexpected mock request")
				}
			})
			manager.httpClient = &http.Client{Transport: transport}
			if status, e := manager.Verify(ctx, a.ID); e != nil || status["status"] != "connected" {
				t.Fatalf("mock account verification: %+v %v", status, e)
			}
			kids := false
			spec := jobs.WorkflowSpec{Channel: observed.Channel, SourceID: "explicit-source-" + tc.name, SourceTitle: observed.Title, Start: observed.StartedAt, End: *observed.EndedAt, URL: "https://media.example.test/" + tc.name + ".mp4", Name: "fixture.mp4", AccountID: a.ID, TitleTemplate: "{source_title} | {channel}", MadeForKids: &kids, StreamBroadcasterID: observed.BroadcasterID}
			create := func(spec jobs.WorkflowSpec, authorized bool, want int) jobs.Workflow {
				t.Helper()
				b, e := json.Marshal(workflowInput{WorkflowSpec: spec, Authorized: authorized})
				if e != nil {
					t.Fatal(e)
				}
				req := httptest.NewRequest("POST", "/api/v1/workflows", bytes.NewReader(b)).WithContext(ctx)
				req.Header.Set("Content-Type", "application/json")
				rec := httptest.NewRecorder()
				server.createWorkflow(rec, req)
				if rec.Code != want {
					t.Fatalf("create status=%d want=%d body=%s", rec.Code, want, rec.Body.String())
				}
				var w jobs.Workflow
				if want < 300 {
					if e = json.Unmarshal(rec.Body.Bytes(), &w); e != nil {
						t.Fatal(e)
					}
				}
				return w
			}
			create(spec, false, 400)
			wrongInterval := spec
			wrongInterval.End = wrongInterval.End.Add(-time.Second)
			create(wrongInterval, true, 409)
			workflow := create(spec, true, 201)
			workflowID = workflow.ID
			if again := create(spec, true, 200); again.ID != workflow.ID || again.DownloadJobID != workflow.DownloadJobID {
				t.Fatalf("non-idempotent workflow: %+v", again)
			}
			changed := spec
			changed.Name = "different.mp4"
			create(changed, true, 409)
			alias := spec
			alias.SourceID += "-alias"
			create(alias, true, 409)
			alias.URL = "https://media.example.test/alternate.mp4"
			create(alias, true, 409)
			alias.StreamBroadcasterID = ""
			alias.URL = spec.URL
			create(alias, true, 409)

			// An actual reserve check blocks the production downloader before
			// it can make even a DNS lookup. No upload dependency is runnable.
			j, err := store.Claim(ctx, time.Minute)
			if err != nil || j.ID != workflow.DownloadJobID || j.ChannelID != reg.ID {
				t.Fatalf("claim download: %+v %v", j, err)
			}
			progress := func(n int) error { return store.Progress(ctx, j.ID, j.LeaseToken, n) }
			library.Reserve = math.MaxInt64
			out := GuardWorkflowStream(store, archive, (MediaJobs{Library: library, Engine: service}).Handlers()["media_download"])(ctx, j, progress)
			if out.State != jobs.WaitingSpace || out.RequireCheckpoint {
				t.Fatalf("disk reserve: %+v", out)
			}
			if err = store.Finish(ctx, j.ID, j.LeaseToken, out.State, out.Result, out.Message); err != nil {
				t.Fatal(err)
			}
			if n, e := store.AdvanceWorkflows(ctx, true); e != nil || n != 0 || posts != 0 || mediaPuts != 0 {
				t.Fatalf("premature upload n=%d err=%v posts=%d puts=%d", n, e, posts, mediaPuts)
			}

			reopen() // SQLite and asset handles are closed and reconstructed.
			if got, e := archive.Streams(ctx, reg.Slug, 10); e != nil || len(got) != 1 || got[0].EndedAt == nil || !got[0].EndedAt.Equal(*observed.EndedAt) {
				t.Fatalf("lost signed stream after reopen: %+v %v", got, e)
			}
			waiting, err := store.Get(ctx, j.ID)
			if err != nil || waiting.State != jobs.WaitingSpace {
				t.Fatalf("lost waiting state: %+v %v", waiting, err)
			}
			if _, err = server.resumeDownload(ctx, waiting); err != nil {
				t.Fatal(err)
			}
			j, err = store.Claim(ctx, time.Minute)
			if err != nil || j.ID != workflow.DownloadJobID || j.Attempts != 2 {
				t.Fatalf("same-job retry: %+v %v", j, err)
			}
			var p downloadPayload
			if err = json.Unmarshal(j.Payload, &p); err != nil {
				t.Fatal(err)
			}
			request, err := downloadRequestForJob(library, j, p, 0)
			if err != nil {
				t.Fatal(err)
			}
			p0E2ESeedReadyReceipt(t, request, data)
			proof, err := download.InspectCheckpoint(ctx, request, false)
			if err != nil || proof.State != download.CheckpointReady {
				t.Fatalf("seeded local checkpoint: %+v %v", proof, err)
			}
			out = GuardWorkflowStream(store, archive, (MediaJobs{Library: library, Engine: service}).Handlers()["media_download"])(ctx, j, progress)
			if out.State != jobs.Succeeded {
				t.Fatalf("real durable publication/probe: %+v", out)
			}
			proof, err = download.InspectCheckpoint(ctx, request, false)
			if err != nil || proof.State != download.CheckpointPublished {
				t.Fatalf("receipt missing before durable result: %+v %v", proof, err)
			}
			asset, err := store.Asset(ctx, j.ID)
			if err != nil || asset.SHA256 != coreFixtureDigest(data) || asset.Bytes != int64(len(data)) {
				t.Fatalf("verified registered media: %+v %v", asset, err)
			}

			// Model the crash window between handler success and durable queue
			// completion. Reconciliation must commit the original output, then
			// and only then remove the completed download receipt.
			if _, err = store.Heartbeat(ctx, j.ID, j.LeaseToken, time.Second); err != nil {
				t.Fatal(err)
			}
			reopen()
			// Let the original worker's shortened lease expire without Finish.
			// RecoverExpired must discover the actual running row on restart.
			deadline := time.Now().Add(4 * time.Second)
			for {
				n, e := store.RecoverExpired(ctx)
				if e != nil {
					t.Fatal(e)
				}
				if n == 1 {
					break
				}
				if n != 0 || time.Now().After(deadline) {
					t.Fatalf("expired download recovery count=%d", n)
				}
				time.Sleep(30 * time.Millisecond)
			}
			review, err := store.Get(ctx, j.ID)
			if err != nil || review.State != jobs.NeedsReview {
				t.Fatalf("lost review state: %+v %v", review, err)
			}
			if n, e := store.AdvanceWorkflows(ctx, true); e != nil || n != 0 {
				t.Fatalf("upload before reconciled result: %d %v", n, e)
			}
			if final, e := server.resumeDownload(ctx, review); e != nil || final.State != jobs.Succeeded || len(final.Result) == 0 {
				t.Fatalf("reconcile published download: %+v %v", final, e)
			}
			if _, e := os.Stat(filepath.Join(library.Path, ".vod-"+j.ID+".checkpoint.json")); !os.IsNotExist(e) {
				t.Fatalf("completed receipt not cleaned: %v", e)
			}
			if n, e := store.AdvanceWorkflows(ctx, true); e != nil || n != 1 {
				t.Fatalf("dependency advance: %d %v", n, e)
			}
			if n, e := store.AdvanceWorkflows(ctx, true); e != nil || n != 0 {
				t.Fatalf("duplicate upload: %d %v", n, e)
			}

			reopen()
			if again := create(spec, true, 200); again.ID != workflowID || again.UploadJobID == "" {
				t.Fatalf("replay lost dependency: %+v", again)
			}
			u, err := store.Claim(ctx, time.Minute)
			if err != nil || u.Kind != "youtube_upload" || u.ChannelID != reg.ID || len(u.DependsOn) != 1 || u.DependsOn[0] != j.ID {
				t.Fatalf("claimed upload dependency: %+v %v", u, err)
			}
			out = GuardWorkflowStream(store, archive, manager.Handlers()["youtube_upload"])(ctx, u, func(n int) error { return store.Progress(ctx, u.ID, u.LeaseToken, n) })
			want := jobs.Succeeded
			if tc.cancelAfterSession {
				want = jobs.NeedsReview
			}
			if out.State != want || posts != 1 || reads == 0 {
				t.Fatalf("upload outcome=%+v posts=%d reads=%d puts=%d probes=%d", out, posts, reads, mediaPuts, probes)
			}
			if tc.cancelAfterSession {
				if mediaPuts != 0 || probes != 0 {
					t.Fatalf("provider writes after cancel: puts=%d probes=%d", mediaPuts, probes)
				}
			} else if mediaPuts != 1 || probes != 1 {
				t.Fatalf("lost response created duplicate transfer: puts=%d probes=%d", mediaPuts, probes)
			}
			if err = store.Finish(ctx, u.ID, u.LeaseToken, out.State, out.Result, out.Message); err != nil {
				t.Fatal(err)
			}
			reopen()
			final, err := store.Workflow(ctx, workflowID)
			if err != nil || final.DownloadState != jobs.Succeeded || final.UploadState != want || final.UploadJobID != u.ID || final.Canceled != tc.cancelAfterSession {
				t.Fatalf("durable workflow result: %+v %v", final, err)
			}
			cp, err := manager.checkpoint(a.ID, u.ID, nil)
			if err != nil {
				t.Fatal(err)
			}
			saved, err := cp.Load(ctx, u.ID)
			if err != nil {
				t.Fatal(err)
			}
			if tc.cancelAfterSession {
				if saved.SessionURL == "" || saved.Video.ID != "" {
					t.Fatalf("ambiguous session lost: %+v", saved)
				}
			} else {
				completed, e := store.Get(ctx, u.ID)
				var result struct {
					Video youtube.Video `json:"video"`
				}
				if e != nil || json.Unmarshal(completed.Result, &result) != nil || result.Video.ID != "MockVideo01" || result.Video.Status.Privacy != youtube.Private || saved.Video.ID != result.Video.ID || saved.SessionURL != "" {
					t.Fatalf("durable upload result: %+v checkpoint=%+v err=%v", completed, saved, e)
				}
			}
			if n, e := store.AdvanceWorkflows(ctx, true); e != nil || n != 0 {
				t.Fatalf("duplicate upload on restart: %d %v", n, e)
			}
			if _, _, e := store.Create(ctx, jobs.Request{Kind: "youtube_upload", Key: "different-key-same-video", Payload: u.Payload}); !errors.Is(e, jobs.ErrDuplicateTransfer) {
				t.Fatalf("duplicate upload under a different key: %v", e)
			}
			if _, e := store.Claim(ctx, time.Minute); !errors.Is(e, jobs.ErrNotFound) {
				t.Fatalf("unexpected work after finalization: %v", e)
			}
			if rows, _, e := store.Assets(ctx, "", 10); e != nil || len(rows) != 1 || rows[0].ID != j.ID {
				t.Fatalf("duplicate media: %+v %v", rows, e)
			}
		})
	}
}

func p0E2ESignedEnd(t *testing.T, ctx context.Context, server *Server, slug string) chat.Stream {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	public := string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))
	keys := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]string{"public_key": public}})
	}))
	defer keys.Close()
	v := &kick.Verifier{KeyURL: keys.URL}
	const broadcaster = int64(9007199254740993)
	if err = v.ReplaceSubscriptions(map[string]kick.Subscription{"fixture-live": {BroadcasterID: "9007199254740993", Channel: slug, Event: kick.EventLivestreamStatus, Version: 1}}); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Millisecond)
	start, end := now.Add(-time.Hour), now.Add(-time.Minute)
	handler := WebhookHandler(v, server.Chat, server.Store, server.Bus)
	send := func(id string, live bool, valid bool, expected int) {
		t.Helper()
		payload := map[string]any{"broadcaster": map[string]any{"user_id": broadcaster, "channel_slug": slug}, "is_live": live, "title": "Fixture stream", "started_at": start}
		if !live {
			payload["ended_at"] = end
		}
		body, e := json.Marshal(payload)
		if e != nil {
			t.Fatal(e)
		}
		stamp := now.Format(time.RFC3339Nano)
		digest := sha256.Sum256(append([]byte(id+"."+stamp+"."), body...))
		sig, e := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
		if e != nil {
			t.Fatal(e)
		}
		if !valid {
			sig[0] ^= 1
		}
		req := httptest.NewRequest("POST", "/webhooks/kick", bytes.NewReader(body)).WithContext(ctx)
		for k, value := range map[string]string{"Kick-Event-Message-Id": id, "Kick-Event-Subscription-Id": "fixture-live", "Kick-Event-Type": kick.EventLivestreamStatus, "Kick-Event-Version": "1", "Kick-Event-Message-Timestamp": stamp, "Kick-Event-Signature": base64.StdEncoding.EncodeToString(sig)} {
			req.Header.Set(k, value)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != expected {
			t.Fatalf("signed event status=%d expected=%d %s", rec.Code, expected, rec.Body.String())
		}
	}
	send("fixture-start", true, true, 204)
	send("fixture-invalid-end", false, false, 403)
	rows, err := server.Chat.Streams(ctx, slug, 10)
	if err != nil || len(rows) != 1 || rows[0].EndedAt != nil {
		t.Fatalf("unsigned end changed stream: %+v %v", rows, err)
	}
	send("fixture-end", false, true, 204)
	send("fixture-end", false, true, 204)
	rows, err = server.Chat.Streams(ctx, slug, 10)
	if err != nil || len(rows) != 1 || rows[0].BroadcasterID != "9007199254740993" || rows[0].EndedAt == nil || !rows[0].EndedAt.Equal(end) || rows[0].EndSource != "signed_webhook" {
		t.Fatalf("signed end replay: %+v %v", rows, err)
	}
	return rows[0]
}

// This fixture writes only private downloader sidecars in an isolated test
// directory. No HTTP/API path can mint a completed receipt this way.
func p0E2ESeedReadyReceipt(t *testing.T, req download.Request, data []byte) {
	t.Helper()
	dest, err := filepath.Abs(req.Destination)
	if err != nil {
		t.Fatal(err)
	}
	binding, err := json.Marshal(struct {
		ID, Destination, URL string
		HLS, AllowQuery      bool
		MaxBytes             int64
		QualityHeight        int
	}{req.CheckpointID, dest, req.URL, false, req.AllowQuery, req.MaxBytes, req.QualityHeight})
	if err != nil {
		t.Fatal(err)
	}
	sha := coreFixtureDigest(data)
	receipt := coreFixtureReceipt{
		Version: 1, Binding: coreFixtureDigest(binding), Committed: int64(len(data)), PrefixSHA256: sha, Complete: true,
		Direct: &coreFixtureDirect{Final: coreFixtureStringDigest(req.URL), Validator: coreFixtureStringDigest(`"e2e-fixture"`), Expected: int64(len(data)), ContentType: "video/mp4"},
		Result: download.Result{Bytes: int64(len(data)), ContentType: "video/mp4", SHA256: sha},
	}
	raw, err := json.Marshal(receipt)
	if err != nil {
		t.Fatal(err)
	}
	prefix := filepath.Join(filepath.Dir(dest), ".vod-"+req.CheckpointID)
	for path, b := range map[string][]byte{prefix + ".part": data, prefix + ".checkpoint.json": raw, prefix + ".lock": nil} {
		if err = os.WriteFile(path, b, 0600); err != nil {
			t.Fatal(err)
		}
	}
}
