package core

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/assets"
	"github.com/whiteexcellent/vod-automation/internal/download"
	"github.com/whiteexcellent/vod-automation/internal/jobs"
	"github.com/whiteexcellent/vod-automation/internal/media"
	"github.com/whiteexcellent/vod-automation/internal/remote"
)

func remoteLocalPost(t *testing.T, h http.Handler, path, body string, want int) []byte {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	r.Host = "localhost"
	r.RemoteAddr = "127.0.0.1:12345"
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != want {
		t.Fatalf("POST %s got %d want %d: %s", path, w.Code, want, w.Body.String())
	}
	return w.Body.Bytes()
}

func remoteLibraryFixture(t *testing.T, ctx context.Context) *assets.Library {
	t.Helper()
	dir := t.TempDir()
	store, err := jobs.Open(ctx, filepath.Join(dir, "jobs.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	lib, err := assets.Open(filepath.Join(dir, "media"), store, 0, 16<<20)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lib.Close() })
	return lib
}

func remoteFixtureMedia(t *testing.T, ctx context.Context) ([]byte, func(context.Context, string) (media.MediaInfo, error)) {
	t.Helper()
	if os.Getenv("VOD_REMOTE_FFMPEG_TEST") != "1" {
		data := bytes.Repeat([]byte("synthetic media transfer fixture"), 80000)
		// The durable direct-file inspector also validates the container signature.
		data[0], data[188], data[376] = 0x47, 0x47, 0x47
		return data, func(_ context.Context, path string) (media.MediaInfo, error) {
			b, err := os.ReadFile(path)
			if err != nil || !bytes.Equal(b, data) {
				return media.MediaInfo{}, errors.New("fixture probe rejected bytes")
			}
			return media.MediaInfo{SizeBytes: int64(len(data)), DurationSeconds: 2, Streams: []media.Stream{{Type: "video", Width: 640, Height: 360}}}, nil
		}
	}
	path := filepath.Join(t.TempDir(), "fixture.ts")
	cmd := exec.CommandContext(ctx, "ffmpeg", "-hide_banner", "-loglevel", "error", "-f", "lavfi", "-i", "testsrc2=size=640x360:rate=30", "-t", "4", "-c:v", "mpeg2video", "-threads", "1", "-q:v", "2", "-muxrate", "8000000", "-f", "mpegts", "-n", path)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("generate synthetic video: %v %s", err, out)
	}
	data, err := os.ReadFile(path)
	if err != nil || len(data) <= remote.ResumableChunkBytes || len(data) > 8<<20 {
		t.Fatalf("fixture size %d, err %v", len(data), err)
	}
	engine, err := media.New(media.Config{})
	if err != nil {
		t.Fatal(err)
	}
	return data, engine.Probe
}

func TestRemoteResumableTLSFlow(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	co, err := remote.Open(ctx, filepath.Join(t.TempDir(), "remote.sqlite"), remote.Config{AllowedKinds: RemoteKinds(), LeaseTTL: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	defer co.Close()
	rec, err := remote.OpenResumableArtifacts(ctx, co, remote.ResumableArtifactConfig{Directory: t.TempDir(), MaxFileBytes: 16 << 20, MaxTotalBytes: 32 << 20})
	if err != nil {
		t.Fatal(err)
	}
	defer rec.Close()
	lib := remoteLibraryFixture(t, ctx)
	agentLib := remoteLibraryFixture(t, ctx)
	data, probe := remoteFixtureMedia(t, ctx)
	sum := sha256.Sum256(data)
	digest := hex.EncodeToString(sum[:])
	server := &Server{Remote: co, Library: lib, Store: lib.Store, AllowedHosts: map[string]bool{"localhost": true}}
	req := `{"scope":"fixture","kind":"media_download","key":"v2","resumable":true,"payload":{"url":"https://example.com/fixture.ts","name":"fixture.ts","authorized":true}}`
	remoteLocalPost(t, server.Handler(), "/api/v1/remote/jobs", req, http.StatusConflict)
	server.RemoteResumable = rec
	server.RemoteResumableProbe = probe
	admin := server.Handler()
	// An opt-in marker inside the payload cannot bypass explicit top-level
	// authorization. Metadata-only defaults remain canonical and unchanged.
	remoteLocalPost(t, admin, "/api/v1/remote/jobs", `{"scope":"fixture","kind":"media_download","key":"bad","payload":{"url":"https://example.com/fixture.ts","name":"fixture.ts","authorized":true,"resumable":true}}`, http.StatusBadRequest)
	metadata := remoteLocalPost(t, admin, "/api/v1/remote/jobs", `{"scope":"other","kind":"media_download","key":"default","payload":{"url":"https://example.com/fixture.ts","name":"fixture.ts","authorized":true}}`, http.StatusCreated)
	var v1 remote.Job
	if err = json.Unmarshal(metadata, &v1); err != nil || isResumableRemoteJob(v1) {
		t.Fatalf("default job is not metadata-only: %+v %v", v1, err)
	}
	var j, again remote.Job
	if err = json.Unmarshal(remoteLocalPost(t, admin, "/api/v1/remote/jobs", req, http.StatusCreated), &j); err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(remoteLocalPost(t, admin, "/api/v1/remote/jobs", req, http.StatusCreated), &again); err != nil || again.ID != j.ID || !isResumableRemoteJob(j) {
		t.Fatalf("idempotent opt-in failed: %+v %+v %v", j, again, err)
	}
	remoteLocalPost(t, admin, "/api/v1/remote/jobs/"+j.ID+"/publish", "{}", http.StatusConflict)
	// Deliver first binary chunk through real TLS to SQLite and disk, then
	// deliberately lose the response. Resume must not resend offset zero.
	var lost atomic.Bool
	var appends, zeroAppends atomic.Int32
	next := RemoteResumableHandler(co, rec)
	tlsServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == remote.ResumableArtifactPrefix+"append" {
			appends.Add(1)
			if r.Header.Get("X-Remote-Offset") == "0" {
				zeroAppends.Add(1)
			}
			if lost.CompareAndSwap(false, true) {
				wr := httptest.NewRecorder()
				next.ServeHTTP(wr, r)
				if wr.Code != http.StatusOK {
					t.Errorf("first append did not commit: %d %s", wr.Code, wr.Body.String())
				}
				conn, _, e := http.NewResponseController(w).Hijack()
				if e != nil {
					t.Errorf("fixture cannot drop TLS response: %v", e)
					return
				}
				_ = conn.Close()
				return
			}
		}
		next.ServeHTTP(w, r)
	}))
	defer tlsServer.Close()
	pool := x509.NewCertPool()
	pool.AddCert(tlsServer.Certificate())
	client, err := remote.NewClient(tlsServer.URL, pool)
	if err != nil {
		t.Fatal(err)
	}
	defer client.CloseIdleConnections()
	code, err := co.IssueEnrollment(ctx, "fixture", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	cred, err := client.Enroll(ctx, remote.EnrollmentRequest{Code: code, Label: "Local synthetic agent"})
	if err != nil {
		t.Fatal(err)
	}
	a := &Agent{Client: client, Credentials: cred, ResumableLibrary: agentLib, ResumableProbe: probe}
	localAgent := (&Server{Agent: a, Store: agentLib.Store, Library: agentLib, AllowedHosts: map[string]bool{"localhost": true}}).Handler()
	attempt, err := remote.NewAttemptID()
	if err != nil {
		t.Fatal(err)
	}
	if no, e := client.Claim(ctx, cred.Bearer, remote.ClaimRequest{AttemptID: attempt}); e != nil || no != nil {
		t.Fatalf("metadata-only agent claimed v2: %+v %v", no, e)
	}
	attempt, err = remote.NewAttemptID()
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	l, err := client.Claim(ctx, cred.Bearer, remote.ClaimRequest{AttemptID: attempt, Resumable: true})
	if err != nil || l == nil || l.Job.ID != j.ID {
		t.Fatalf("claim %+v %v", l, err)
	}
	if _, e := client.Finish(ctx, cred.Bearer, remote.FinishRequest{JobID: j.ID, Fence: l.Fence, PayloadSHA256: l.Job.PayloadSHA256, State: remote.StateSucceeded, Result: json.RawMessage(`{"false_success":true}`)}); !errors.Is(e, remote.ErrConflict) {
		t.Fatalf("unsealed job permitted success: %v", e)
	}
	var fetches atomic.Int32
	done := make(chan struct{})
	go func() {
		defer close(done)
		a.executeWithRemoteDownload(ctx, *l, start, func(c context.Context, req download.Request, hls bool) (download.Result, download.HLSResult, error) {
			fetches.Add(1)
			if hls || req.URL != "https://example.com/fixture.ts" || req.MaxBytes < int64(len(data)) || req.CheckpointID != remoteAssetID(j) {
				return download.Result{}, download.HLSResult{}, errors.New("unexpected download fixture request")
			}
			if e := req.CheckSpace(c, int64(len(data))); e != nil {
				return download.Result{}, download.HLSResult{}, e
			}
			return agentRecoveryPublishedFixture(c, req, data)
		})
	}()
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for a.Status().State != "transfer_waiting_resume" {
		select {
		case <-done:
			t.Fatalf("agent exited before explicit resume: %+v", a.Status())
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-ticker.C:
		}
	}
	// Waiting spans at least one heartbeat without implicit retransmission.
	select {
	case <-time.After(3200 * time.Millisecond):
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if a.Status().State != "transfer_waiting_resume" || appends.Load() != 1 || fetches.Load() != 1 {
		t.Fatalf("upload resumed automatically or state lost: %+v, chunks %d, fetches %d", a.Status(), appends.Load(), fetches.Load())
	}
	remoteLocalPost(t, localAgent, "/api/v1/remote/agent/wrong/resume-transfer", "{}", http.StatusConflict)
	remoteLocalPost(t, localAgent, "/api/v1/remote/agent/"+j.ID+"/resume-transfer", "{}", http.StatusAccepted)
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if zeroAppends.Load() != 1 || fetches.Load() != 1 || appends.Load() != int32((len(data)+remote.ResumableChunkBytes-1)/remote.ResumableChunkBytes) {
		t.Fatalf("resend or redownload: appends %d, offset zero %d, fetch %d", appends.Load(), zeroAppends.Load(), fetches.Load())
	}
	finished, err := co.Get(ctx, j.ID)
	if err != nil || finished.State != remote.StateSucceeded {
		t.Fatalf("finish %+v %v; status %+v", finished, err, a.Status())
	}
	remoteLocalPost(t, localAgent, "/api/v1/remote/agent/"+j.ID+"/resume-transfer", "{}", http.StatusConflict)
	var asset, repeated jobs.Asset
	if err = json.Unmarshal(remoteLocalPost(t, admin, "/api/v1/remote/jobs/"+j.ID+"/publish", "{}", http.StatusOK), &asset); err != nil {
		t.Fatal(err)
	}
	if asset.ID != remoteAssetID(j) || asset.SHA256 != digest || asset.Bytes != int64(len(data)) || asset.Name != "fixture.ts" {
		t.Fatalf("registered asset mismatch: %+v", asset)
	}
	if err = json.Unmarshal(remoteLocalPost(t, admin, "/api/v1/remote/jobs/"+j.ID+"/publish", "{}", http.StatusOK), &repeated); err != nil || repeated != asset {
		t.Fatalf("publication replay changed catalog: %+v %+v %v", asset, repeated, err)
	}
	path, err := lib.LocalPath(ctx, asset.ID)
	if err != nil {
		t.Fatal(err)
	}
	published, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(data, published) {
		t.Fatal("publication changed bytes", err)
	}
	// Never silently replace a same-size changed registered output.
	published[0] ^= 1
	if err = os.WriteFile(path, published, 0600); err != nil {
		t.Fatal(err)
	}
	remoteLocalPost(t, admin, "/api/v1/remote/jobs/"+j.ID+"/publish", "{}", http.StatusConflict)
	current, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(current, published) {
		t.Fatal("corrupt existing asset overwritten", err)
	}
}
