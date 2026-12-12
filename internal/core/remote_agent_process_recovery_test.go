package core

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/assets"
	"github.com/whiteexcellent/vod-automation/internal/download"
	"github.com/whiteexcellent/vod-automation/internal/jobs"
	"github.com/whiteexcellent/vod-automation/internal/media"
	"github.com/whiteexcellent/vod-automation/internal/remote"
)

const agentProcessRecoveryHelper = "VOD_TEST_AGENT_PROCESS_RECOVERY"
const agentProcessSourceIdentity = "https://agent-process-fixture.invalid/fixture.ts"
const agentProcessSourcePath = "/synthetic-fixture-source"

// The fixture is deliberately synthetic, with a TS signature and enough bytes
// to require two chunks. The test probes exact bytes, not media decodability.
func agentProcessFixtureBytes() []byte {
	data := make([]byte, remote.ResumableChunkBytes+1234)
	for i := range data {
		data[i] = byte(i % 251)
	}
	data[0], data[188], data[376] = 0x47, 0x47, 0x47
	return data
}

type agentProcessRecoveryConfig struct {
	Mode        string
	Origin      string
	Certificate []byte
	Directory   string
	Credentials remote.Credentials
	Lease       remote.Lease
	ClaimStart  time.Time
}

// This is a separate invocation of the real Core test executable. The
// credential and original fence travel only via a private stdin pipe. The
// production downloader intentionally cannot reach a loopback origin, so the
// injected first download fetches a synthetic fixture over pinned loopback TLS
// and constructs a synthetic published receipt that the real inspector checks.
// The Agent's publication, transfer, lease and recovery paths are real.
func TestAgentProcessRecoveryChild(t *testing.T) {
	if os.Getenv(agentProcessRecoveryHelper) != "1" {
		return
	}
	var cfg agentProcessRecoveryConfig
	if err := json.NewDecoder(io.LimitReader(os.Stdin, 64<<10)).Decode(&cfg); err != nil {
		t.Fatal("invalid subprocess fixture input")
	}
	origin, err := url.Parse(cfg.Origin)
	if err != nil || origin.Scheme != "https" || !net.ParseIP(origin.Hostname()).IsLoopback() {
		t.Fatal("subprocess fixture requires loopback HTTPS")
	}
	cert, err := x509.ParseCertificate(cfg.Certificate)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(cert)
	client, err := remote.NewClient(cfg.Origin, roots)
	if err != nil {
		t.Fatal(err)
	}
	defer client.CloseIdleConnections()
	ctx, cancel := context.WithTimeout(context.Background(), 35*time.Second)
	defer cancel()
	store, err := jobs.Open(ctx, filepath.Join(cfg.Directory, "agent.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	lib, err := assets.Open(filepath.Join(cfg.Directory, "agent-media"), store, 0, 16<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer lib.Close()
	expected := agentProcessFixtureBytes()
	a := &Agent{
		Client: client, Credentials: cfg.Credentials, ResumableLibrary: lib,
		ResumableProbe: func(_ context.Context, path string) (media.MediaInfo, error) {
			b, e := os.ReadFile(path)
			if e != nil || !bytes.Equal(b, expected) {
				return media.MediaInfo{}, errors.New("subprocess fixture probe rejected bytes")
			}
			return media.MediaInfo{SizeBytes: int64(len(b)), DurationSeconds: 2, Streams: []media.Stream{{Type: "video", Width: 640, Height: 360}}}, nil
		},
	}
	switch cfg.Mode {
	case "first":
		transport := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}}
		defer transport.CloseIdleConnections()
		source := &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		a.executeWithRemoteDownload(ctx, cfg.Lease, cfg.ClaimStart, func(c context.Context, req download.Request, hls bool) (download.Result, download.HLSResult, error) {
			if hls || req.URL != agentProcessSourceIdentity || req.CheckpointID != remoteAssetID(cfg.Lease.Job) || req.MaxBytes < int64(len(expected)) {
				return download.Result{}, download.HLSResult{}, errors.New("unexpected subprocess source identity")
			}
			request, e := http.NewRequestWithContext(c, http.MethodGet, cfg.Origin+agentProcessSourcePath, nil)
			if e != nil {
				return download.Result{}, download.HLSResult{}, e
			}
			resp, e := source.Do(request)
			if e != nil {
				return download.Result{}, download.HLSResult{}, e
			}
			defer resp.Body.Close()
			data, e := io.ReadAll(io.LimitReader(resp.Body, int64(len(expected))+1))
			if e != nil || resp.StatusCode != http.StatusOK || !bytes.Equal(data, expected) {
				return download.Result{}, download.HLSResult{}, errors.New("synthetic source mismatch")
			}
			if e = req.CheckSpace(c, int64(len(data))); e != nil {
				return download.Result{}, download.HLSResult{}, e
			}
			return agentRecoveryPublishedFixture(c, req, data)
		})
		t.Fatalf("first agent unexpectedly returned before process kill: state=%s", a.Status().State)
	case "recover":
		finished, e := a.RecoverResumableJob(ctx, cfg.Lease.Job.ID)
		if e != nil || finished.State != remote.StateSucceeded || finished.ID != cfg.Lease.Job.ID {
			t.Fatalf("explicit subprocess recovery: state=%s err=%v", finished.State, e)
		}
		durable, e := loadAgentRecoveryByID(ctx, lib, cfg.Lease.Job.ID, cfg.Credentials.Device.Scope, cfg.Credentials.Device.ID)
		if e != nil || durable.Phase != agentRecoveryFinished || durable.LeaseGeneration != 2 ||
			durable.LeaseFingerprintSHA256 == agentRecoveryLeaseFingerprint(cfg.Lease.Fence) || !validAgentSealedProof(durable) {
			t.Fatalf("subprocess failed to record new lease and seal: phase=%s generation=%d err=%v", durable.Phase, durable.LeaseGeneration, e)
		}
		if _, e = a.RecoverResumableJob(ctx, cfg.Lease.Job.ID); !errors.Is(e, jobs.ErrConflict) {
			t.Fatalf("finished subprocess job recovered twice: %v", e)
		}
	default:
		t.Fatal("invalid subprocess fixture mode")
	}
}

func agentProcessCommand(t *testing.T, ctx context.Context, cfg agentProcessRecoveryConfig) *exec.Cmd {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(ctx, exe, "-test.run=^TestAgentProcessRecoveryChild$", "-test.count=1", "-test.timeout=40s")
	cmd.Env = append(os.Environ(), agentProcessRecoveryHelper+"=1")
	cmd.Stdin = bytes.NewReader(raw)
	return cmd
}

// Kill an actual agent subprocess after the coordinator commits the first
// chunk but before the HTTP acknowledgement can reach the agent. A different
// process explicitly recovers the same local data under a new live fence.
func TestAgentProcessRecoveryAcrossTLSLease(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	dir := t.TempDir()
	co, err := remote.Open(ctx, filepath.Join(dir, "remote.sqlite"), remote.Config{AllowedKinds: RemoteKinds(), LeaseTTL: 10 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer co.Close()
	rec, err := remote.OpenResumableArtifacts(ctx, co, remote.ResumableArtifactConfig{
		Directory: t.TempDir(), MaxFileBytes: 16 << 20, MaxTotalBytes: 32 << 20,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rec.Close()

	data := agentProcessFixtureBytes()
	digest := sha256.Sum256(data)
	var sourceRequests, appends, zeroAppends, recoverRequests atomic.Int32
	firstCommit := make(chan int, 1)
	releaseResponse := make(chan struct{})
	next := RemoteResumableHandler(co, rec)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case agentProcessSourcePath:
			sourceRequests.Add(1)
			if r.Method != http.MethodGet || r.Header.Get("Authorization") != "" {
				http.Error(w, "invalid fixture request", http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "video/mp2t")
			_, _ = w.Write(data)
			return
		case remote.ResumableArtifactPrefix + "recover":
			recoverRequests.Add(1)
		case remote.ResumableArtifactPrefix + "append":
			n := appends.Add(1)
			if r.Header.Get("X-Remote-Offset") == "0" {
				zeroAppends.Add(1)
			}
			if n == 1 {
				// Commit via the real handler, then withhold the reply.
				// The parent kills the child before releasing this handler.
				wr := httptest.NewRecorder()
				next.ServeHTTP(wr, r)
				firstCommit <- wr.Code
				select {
				case <-releaseResponse:
				case <-ctx.Done():
				}
				return
			}
		}
		next.ServeHTTP(w, r)
	}))
	defer srv.Close()
	defer close(releaseResponse)
	pool := x509.NewCertPool()
	pool.AddCert(srv.Certificate())
	client, err := remote.NewClient(srv.URL, pool)
	if err != nil {
		t.Fatal(err)
	}
	defer client.CloseIdleConnections()
	code, err := co.IssueEnrollment(ctx, "fixture", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	cred, err := client.Enroll(ctx, remote.EnrollmentRequest{Code: code, Label: "Subprocess recovery fixture"})
	if err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(remoteDownloadPayload{
		downloadPayload: downloadPayload{URL: agentProcessSourceIdentity, Name: "fixture.ts"},
		Authorized:      true, Resumable: true, ResumableMaxBytes: 16 << 20,
	})
	if err != nil {
		t.Fatal(err)
	}
	j, err := rec.EnqueueAuthorized(ctx, cred.Device.Scope, "media_download", "process-recovery-fixture", payload, 16<<20)
	if err != nil {
		t.Fatal(err)
	}
	attempt, err := remote.NewAttemptID()
	if err != nil {
		t.Fatal(err)
	}
	claimStart := time.Now()
	l, err := client.Claim(ctx, cred.Bearer, remote.ClaimRequest{AttemptID: attempt, Resumable: true})
	if err != nil || l == nil || l.Job.ID != j.ID {
		t.Fatal("initial subprocess lease could not be claimed", err)
	}
	cfg := agentProcessRecoveryConfig{Mode: "first", Origin: srv.URL, Certificate: srv.Certificate().Raw,
		Directory: dir, Credentials: cred, Lease: *l, ClaimStart: claimStart}
	first := agentProcessCommand(t, ctx, cfg)
	var output bytes.Buffer
	first.Stdout, first.Stderr = &output, &output
	if err = first.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- first.Wait() }()
	// Always reap the child before temp cleanup, including assertion failures.
	reaped := false
	defer func() {
		if !reaped {
			_ = first.Process.Kill()
			<-done
		}
	}()
	select {
	case status := <-firstCommit:
		if status != http.StatusOK {
			t.Fatalf("first chunk was not committed: HTTP %d", status)
		}
	case e := <-done:
		reaped = true
		t.Fatalf("first agent exited before crash boundary: %v\n%s", e, output.String())
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if err = first.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	if err = <-done; err == nil {
		reaped = true
		t.Fatal("killed agent returned a successful exit")
	}
	reaped = true
	if first.ProcessState.Success() {
		t.Fatal("first process did not terminate abnormally")
	}
	checkpointPath := filepath.Join(dir, "agent-media", agentRecoveryDir, agentRecoveryFilename(j))
	raw, err := os.ReadFile(checkpointPath)
	if err != nil {
		t.Fatal(err)
	}
	var checkpoint agentRecoveryRecord
	if err = json.Unmarshal(raw, &checkpoint); err != nil || checkpoint.Phase != agentRecoveryTransferring ||
		checkpoint.LeaseGeneration != 1 || checkpoint.SpoolBytes != int64(len(data)) ||
		checkpoint.SpoolSHA256 != hex.EncodeToString(digest[:]) || checkpoint.LeaseFingerprintSHA256 != agentRecoveryLeaseFingerprint(l.Fence) {
		t.Fatalf("crashed process did not preserve exact checkpoint: phase=%s err=%v", checkpoint.Phase, err)
	}
	for _, secret := range []string{cred.Bearer, l.Fence, agentProcessSourceIdentity} {
		if bytes.Contains(raw, []byte(secret)) {
			t.Fatal("raw credential or source persisted in subprocess checkpoint")
		}
	}
	if sourceRequests.Load() != 1 || appends.Load() != 1 || zeroAppends.Load() != 1 {
		t.Fatal("unexpected effects before process death")
	}

	// Heartbeats may have renewed the lease before the first chunk arrived.
	// Observe the coordinator's final lease after the old process has died.
	old, err := co.Get(ctx, j.ID)
	if err != nil || old.State != remote.StateLeased || old.OwnerID != cred.Device.ID {
		t.Fatalf("old process finished unexpectedly: state=%s err=%v", old.State, err)
	}
	timer := time.NewTimer(time.Until(time.UnixMilli(old.LeaseUntilMS)) + 150*time.Millisecond)
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	cfg.Mode = "recover"
	second := agentProcessCommand(t, ctx, cfg)
	if out, e := second.CombinedOutput(); e != nil {
		t.Fatalf("reopened subprocess recovery failed: %v\n%s", e, out)
	}
	if sourceRequests.Load() != 1 || recoverRequests.Load() != 1 || zeroAppends.Load() != 1 || appends.Load() != 2 {
		t.Fatalf("unexpected repeated effect: sources=%d recoveries=%d zero-offset=%d appends=%d",
			sourceRequests.Load(), recoverRequests.Load(), zeroAppends.Load(), appends.Load())
	}
	if _, err = client.Heartbeat(ctx, cred.Bearer, remote.HeartbeatRequest{JobID: j.ID, Fence: l.Fence, PayloadSHA256: l.Job.PayloadSHA256}); !errors.Is(err, remote.ErrConflict) {
		t.Fatalf("old process fence survived: %v", err)
	}
	finished, err := co.Get(ctx, j.ID)
	if err != nil || finished.State != remote.StateSucceeded || finished.OwnerID != cred.Device.ID {
		t.Fatalf("coordinator did not record successful recovery: state=%s err=%v", finished.State, err)
	}
	dest := t.TempDir()
	proof, err := rec.Publish(ctx, j.Scope, j.ID, dest)
	if err != nil || !proof.Sealed || proof.SHA256 != hex.EncodeToString(digest[:]) {
		t.Fatalf("recovered publication proof mismatch: %v", err)
	}
	again, err := rec.Publish(ctx, j.Scope, j.ID, dest)
	if err != nil || again != proof {
		t.Fatalf("repeated publication differed: %v", err)
	}
	final, err := os.ReadFile(filepath.Join(dest, j.ID+".artifact"))
	if err != nil || !bytes.Equal(final, data) {
		t.Fatalf("recovered publication changed bytes: %v", err)
	}
}
