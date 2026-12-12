package core

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/download"
	"github.com/whiteexcellent/vod-automation/internal/jobs"
	"github.com/whiteexcellent/vod-automation/internal/media"
	"github.com/whiteexcellent/vod-automation/internal/remote"
)

// Give the first real TLS upload its own deadline while leaving the live
// lease and heartbeat context intact. This exercises a delayed response,
// not an injected transport error or a dropped connection.
type agentDeadlineUploadClient struct {
	*remote.Client
	first    atomic.Bool
	observed atomic.Bool
}

func (c *agentDeadlineUploadClient) UploadResumableArtifact(ctx context.Context, bearer string, manifest remote.ArtifactBeginRequest, source io.ReaderAt) (remote.ResumableArtifactStatus, error) {
	if !c.first.CompareAndSwap(false, true) {
		return c.Client.UploadResumableArtifact(ctx, bearer, manifest, source)
	}
	requestCtx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()
	proof, err := c.Client.UploadResumableArtifact(requestCtx, bearer, manifest, source)
	c.observed.Store(errors.Is(err, context.DeadlineExceeded) && errors.Is(err, remote.ErrUnavailable) && ctx.Err() == nil)
	return proof, err
}

// Exercise the normal execution return, rather than killing a process or
// fabricating an expired job. All source traffic is synthetic loopback TLS.
func TestAgentTransferUncertaintyTLS(t *testing.T) {
	for _, mode := range []string{
		"append_timeout", "append_timeout_stale", "append_timeout_canceled", "append_timeout_revoked", "append_deadline",
		"finish_ack_committed", "finish_ack_uncommitted", "transfer_conflict",
		"seal_save_before_write", "seal_save_before_replace", "seal_save_after_replace", "seal_save_corrupt",
	} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 35*time.Second)
			defer cancel()
			co, err := remote.Open(ctx, filepath.Join(t.TempDir(), "remote.sqlite"), remote.Config{
				AllowedKinds: RemoteKinds(), LeaseTTL: 5 * time.Second,
			})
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
			var sources, appends, zeroAppends, finishes, recoveries, claims, reconciles atomic.Int32
			var delayed atomic.Bool
			next := RemoteResumableHandler(co, rec)
			drop := func(w http.ResponseWriter) {
				conn, _, e := http.NewResponseController(w).Hijack()
				if e != nil {
					t.Errorf("could not drop synthetic TLS response: %v", e)
					return
				}
				_ = conn.Close()
			}
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case agentProcessSourcePath:
					sources.Add(1)
					if r.Method != http.MethodGet || r.Header.Get("Authorization") != "" {
						http.Error(w, "invalid fixture request", http.StatusBadRequest)
						return
					}
					w.Header().Set("Content-Type", "video/mp2t")
					_, _ = w.Write(data)
					return
				case remote.ResumableArtifactPrefix + "append":
					n := appends.Add(1)
					if r.Header.Get("X-Remote-Offset") == "0" {
						zeroAppends.Add(1)
					}
					if n == 1 && (strings.HasPrefix(mode, "append_timeout") || mode == "append_deadline") {
						wr := httptest.NewRecorder()
						next.ServeHTTP(wr, r)
						if wr.Code != http.StatusOK {
							t.Errorf("first chunk did not commit: HTTP %d", wr.Code)
						}
						if mode == "append_deadline" {
							select {
							case <-r.Context().Done():
								delayed.Store(true)
							case <-time.After(4 * time.Second):
								t.Error("delayed TLS request did not reach its actual deadline")
							}
						} else {
							drop(w)
						}
						return
					}
					if n == 1 && mode == "transfer_conflict" {
						http.Error(w, "synthetic integrity conflict", http.StatusConflict)
						return
					}
				case remote.ProtocolPrefix + "finish":
					n := finishes.Add(1)
					if n == 1 && mode == "finish_ack_committed" {
						wr := httptest.NewRecorder()
						next.ServeHTTP(wr, r)
						if wr.Code != http.StatusOK {
							t.Errorf("Finish did not commit: HTTP %d", wr.Code)
						}
						drop(w)
						return
					}
					if n == 1 && mode == "finish_ack_uncommitted" {
						drop(w)
						return
					}
				case remote.ResumableArtifactPrefix + "recover":
					recoveries.Add(1)
				case remote.ResumableArtifactPrefix + "reconcile-finish":
					reconciles.Add(1)
				case remote.ProtocolPrefix + "claim":
					claims.Add(1)
				}
				next.ServeHTTP(w, r)
			}))
			defer srv.Close()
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
			cred, err := client.Enroll(ctx, remote.EnrollmentRequest{Code: code, Label: "Transfer timeout fixture"})
			if err != nil {
				t.Fatal(err)
			}
			p := remoteDownloadPayload{
				downloadPayload: downloadPayload{URL: agentProcessSourceIdentity, Name: "fixture.ts"},
				Authorized:      true, Resumable: true, ResumableMaxBytes: 16 << 20,
			}
			payload, err := json.Marshal(p)
			if err != nil {
				t.Fatal(err)
			}
			j, err := rec.EnqueueAuthorized(ctx, cred.Device.Scope, "media_download", "normal-exit-fixture", payload, p.ResumableMaxBytes)
			if err != nil {
				t.Fatal(err)
			}
			attempt, err := remote.NewAttemptID()
			if err != nil {
				t.Fatal(err)
			}
			start := time.Now()
			l, err := client.Claim(ctx, cred.Bearer, remote.ClaimRequest{AttemptID: attempt, Resumable: true})
			if err != nil || l == nil || l.Job.ID != j.ID {
				t.Fatal("claim failed", err)
			}
			lib := remoteLibraryFixture(t, ctx)
			a := &Agent{
				Client: client, Credentials: cred, ResumableLibrary: lib,
				transferResumeWait: 500 * time.Millisecond,
				ResumableProbe: func(_ context.Context, path string) (media.MediaInfo, error) {
					b, e := os.ReadFile(path)
					if e != nil || !bytes.Equal(b, data) {
						return media.MediaInfo{}, errors.New("synthetic probe rejected bytes")
					}
					return media.MediaInfo{SizeBytes: int64(len(b)), DurationSeconds: 2,
						Streams: []media.Stream{{Type: "video", Width: 640, Height: 360}}}, nil
				},
			}
			deadlineClient := &agentDeadlineUploadClient{Client: client}
			if mode == "append_deadline" {
				a.Client = deadlineClient
			}
			var injected atomic.Int32
			if strings.HasPrefix(mode, "seal_save_") {
				a.sealRecoveryWriteFault = func(stage string) error {
					if mode == "seal_save_"+stage || (mode == "seal_save_corrupt" && stage == "before_replace") {
						injected.Add(1)
						if mode == "seal_save_corrupt" {
							dir, e := agentRecoveryDirectory(lib)
							if e != nil {
								return e
							}
							if e = os.WriteFile(filepath.Join(dir, agentRecoveryFilename(l.Job)), []byte(`{"broken":true}`), 0600); e != nil {
								return e
							}
						}
						return errors.New("injected sealed journal write failure")
					}
					return nil
				}
			}
			done := make(chan struct{})
			go func() {
				defer close(done)
				a.executeWithRemoteDownload(ctx, *l, start, func(c context.Context, req download.Request, hls bool) (download.Result, download.HLSResult, error) {
					if hls || req.URL != agentProcessSourceIdentity {
						return download.Result{}, download.HLSResult{}, jobs.ErrInvalid
					}
					request, e := http.NewRequestWithContext(c, http.MethodGet, srv.URL+agentProcessSourcePath, nil)
					if e != nil {
						return download.Result{}, download.HLSResult{}, e
					}
					resp, e := srv.Client().Do(request)
					if e != nil {
						return download.Result{}, download.HLSResult{}, e
					}
					defer resp.Body.Close()
					got, e := io.ReadAll(io.LimitReader(resp.Body, int64(len(data))+1))
					if e != nil || resp.StatusCode != http.StatusOK || !bytes.Equal(got, data) {
						return download.Result{}, download.HLSResult{}, jobs.ErrConflict
					}
					return agentRecoveryPublishedFixture(c, req, got)
				})
			}()
			// Always join the worker before closing its fixture on failure.
			defer func() { cancel(); <-done }()
			waitObserved := false
			tick := time.NewTicker(10 * time.Millisecond)
			defer tick.Stop()
		execute:
			for {
				select {
				case <-done:
					break execute
				case <-tick.C:
					if a.Status().State == "transfer_waiting_resume" {
						waitObserved = true
					}
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
			}
			if sources.Load() != 1 || zeroAppends.Load() != 1 {
				t.Fatalf("first execution repeated source or offset zero: %d/%d", sources.Load(), zeroAppends.Load())
			}
			old, err := co.Get(ctx, j.ID)
			if err != nil {
				t.Fatal(err)
			}
			if strings.HasPrefix(mode, "append_timeout") || mode == "append_deadline" {
				if !waitObserved || a.Status().State != "recovery_uncertain" || finishes.Load() != 0 ||
					old.State != remote.StateLeased || len(old.Result) != 0 || appends.Load() != 1 {
					t.Fatalf("normal timeout terminalized or skipped wait: wait=%t agent=%s coordinator=%s finish=%d append=%d",
						waitObserved, a.Status().State, old.State, finishes.Load(), appends.Load())
				}
				assertAgentTransferInventory(t, ctx, a, j.ID, "transferring", true)
				if mode == "append_deadline" && (!delayed.Load() || !deadlineClient.observed.Load()) {
					t.Fatal("expected actual TLS deadline while lease remained live")
				}
				if mode == "append_timeout" {
					// The next ordinary claim receives a busy response while
					// the abandoned fence is live. The explicit recovery
					// status must remain visible, not become an idle/unknown
					// state immediately after the original execution exits.
					func() {
						runCtx, stopRun := context.WithCancel(ctx)
						runDone := make(chan struct{})
						go func() { defer close(runDone); a.Run(runCtx) }()
						defer func() { stopRun(); <-runDone }()
						limit := time.NewTimer(2 * time.Second)
						defer limit.Stop()
						for {
							a.mu.Lock()
							settled := claims.Load() >= 2 && !a.claiming
							state, id := a.status.State, a.status.JobID
							a.mu.Unlock()
							if settled {
								if state != "recovery_uncertain" || id != j.ID {
									t.Fatalf("busy claim erased recoverable status: %s", state)
								}
								return
							}
							select {
							case <-tick.C:
							case <-limit.C:
								t.Fatal("ordinary busy claim did not settle")
							case <-ctx.Done():
								t.Fatal(ctx.Err())
							}
						}
					}()
				}
			} else if strings.HasPrefix(mode, "seal_save_") && mode != "seal_save_corrupt" {
				if injected.Load() != 1 || waitObserved || a.Status().State != "recovery_uncertain" || finishes.Load() != 0 || old.State != remote.StateLeased || len(old.Result) != 0 || appends.Load() != 2 {
					t.Fatalf("seal save ambiguity became terminal: injected=%d agent=%s job=%s finishes=%d", injected.Load(), a.Status().State, old.State, finishes.Load())
				}
				phase := "sealed"
				if mode == "seal_save_before_write" {
					phase = "transferring"
				}
				assertAgentTransferInventory(t, ctx, a, j.ID, phase, true)
			} else if mode == "transfer_conflict" || mode == "seal_save_corrupt" {
				if waitObserved || finishes.Load() != 1 || old.State != remote.StateNeedsReview || len(old.Result) == 0 {
					t.Fatal("integrity conflict did not remain an ordinary terminal review")
				}
				if mode == "seal_save_corrupt" && (injected.Load() != 1 || appends.Load() != 2) {
					t.Fatal("corrupt seal journal fixture not reached")
				}
				if _, err = a.RecoverResumableJob(ctx, j.ID); !errors.Is(err, remote.ErrConflict) && !(mode == "seal_save_corrupt" && errors.Is(err, jobs.ErrConflict)) {
					t.Fatalf("terminal integrity conflict was recoverable: %v", err)
				}
				return
			} else {
				if a.Status().State != "finish_uncertain" || finishes.Load() != 1 || appends.Load() != 2 {
					t.Fatalf("Finish ACK ambiguity misclassified: state=%s finish=%d append=%d", a.Status().State, finishes.Load(), appends.Load())
				}
				assertAgentTransferInventory(t, ctx, a, j.ID, "sealed", true)
				if mode == "finish_ack_committed" {
					if old.State != remote.StateSucceeded {
						t.Fatal("lost ACK fixture did not actually commit Finish")
					}
					finished, e := a.RecoverResumableJob(ctx, j.ID)
					if e != nil || finished.State != remote.StateSucceeded || finishes.Load() != 1 || appends.Load() != 2 || recoveries.Load() != 0 || reconciles.Load() != 1 || sources.Load() != 1 || zeroAppends.Load() != 1 {
						t.Fatalf("committed Finish was not reconciled exactly or was replayed: %v", e)
					}
					assertAgentTransferInventory(t, ctx, a, j.ID, "finished", false)
					return
				}
				if old.State != remote.StateLeased || len(old.Result) != 0 {
					t.Fatal("uncommitted Finish became terminal")
				}
			}
			// A valid published record is not permission to rotate a live fence.
			if _, err = a.RecoverResumableJob(ctx, j.ID); !errors.Is(err, remote.ErrConflict) {
				t.Fatalf("active lease replaced: %v", err)
			}
			req, err := agentDownloadRequest(lib, l.Job, p)
			if err != nil {
				t.Fatal(err)
			}
			switch mode {
			case "append_timeout_stale":
				tampered := append([]byte(nil), data...)
				tampered[len(tampered)-1] ^= 1
				if err = os.WriteFile(req.Destination, tampered, 0600); err != nil {
					t.Fatal(err)
				}
				before := recoveries.Load()
				if _, err = a.RecoverResumableJob(ctx, j.ID); !errors.Is(err, jobs.ErrConflict) || recoveries.Load() != before {
					t.Fatalf("tampered source reached coordinator: %v", err)
				}
				assertAgentTransferInventory(t, ctx, a, j.ID, "needs_review", false)
				return
			case "append_timeout_canceled":
				if _, err = co.Cancel(ctx, j.ID); err != nil {
					t.Fatal(err)
				}
				if _, err = a.RecoverResumableJob(ctx, j.ID); !errors.Is(err, remote.ErrConflict) {
					t.Fatalf("canceled job recovered: %v", err)
				}
				return
			case "append_timeout_revoked":
				if err = co.Revoke(ctx, cred.Device.ID); err != nil {
					t.Fatal(err)
				}
				if _, err = a.RecoverResumableJob(ctx, j.ID); !errors.Is(err, remote.ErrUnauthorized) {
					t.Fatalf("revoked job recovered: %v", err)
				}
				return
			}
			wait := time.NewTimer(time.Until(time.UnixMilli(old.LeaseUntilMS)) + 100*time.Millisecond)
			defer wait.Stop()
			select {
			case <-wait.C:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			expired, err := co.Get(ctx, j.ID)
			if err != nil || expired.State != remote.StateNeedsReview || expired.Reason != "lease_expired" || len(expired.Result) != 0 {
				t.Fatalf("job not eligible after lease expiry: state=%s reason=%s err=%v", expired.State, expired.Reason, err)
			}
			finished, err := a.RecoverResumableJob(ctx, j.ID)
			if err != nil || finished.State != remote.StateSucceeded || sources.Load() != 1 || zeroAppends.Load() != 1 || appends.Load() != 2 {
				t.Fatalf("explicit recovery repeated an effect or failed: state=%s sources=%d zero=%d append=%d err=%v",
					finished.State, sources.Load(), zeroAppends.Load(), appends.Load(), err)
			}
			wantFinishes := int32(1)
			if mode == "finish_ack_uncommitted" {
				wantFinishes = 2
			}
			if finishes.Load() != wantFinishes {
				t.Fatalf("Finish count=%d want=%d", finishes.Load(), wantFinishes)
			}
			if _, err = client.Heartbeat(ctx, cred.Bearer, remote.HeartbeatRequest{JobID: j.ID, Fence: l.Fence, PayloadSHA256: l.Job.PayloadSHA256}); !errors.Is(err, remote.ErrConflict) {
				t.Fatalf("old fence survived explicit recovery: %v", err)
			}
			// Finished inventory must use the durable terminal record, even
			// after the synthetic local spool is removed.
			if err = os.Remove(req.Destination); err != nil {
				t.Fatal(err)
			}
			assertAgentTransferInventory(t, ctx, a, j.ID, "finished", false)
			dest := t.TempDir()
			if _, err = rec.Publish(ctx, j.Scope, j.ID, dest); err != nil {
				t.Fatal(err)
			}
			got, err := os.ReadFile(filepath.Join(dest, j.ID+".artifact"))
			if err != nil || !bytes.Equal(got, data) {
				t.Fatal("recovered publication differs", err)
			}
		})
	}
}

func assertAgentTransferInventory(t *testing.T, ctx context.Context, a *Agent, id, phase string, available bool) {
	t.Helper()
	list, err := a.RecoveryStatuses(ctx)
	if err != nil || len(list) != 1 || list[0].JobID != id || list[0].Phase != phase || list[0].RecoveryAvailable != available {
		t.Fatalf("unexpected inventory: %+v err=%v", list, err)
	}
	if available && (!list[0].SourceVerified || !list[0].SpoolVerified) {
		t.Fatal("published source proof was not verified")
	}
	if phase == "finished" && (!list[0].CoordinatorProof || list[0].SourceVerified || list[0].SpoolVerified || list[0].Reason != "already_finished") {
		t.Fatal("finished inventory represented stale local evidence as current")
	}
}

func TestAgentInventoryPublishedReceiptPending(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	lib, job, lease, payload := agentRecoveryFixture(t)
	payload.Name = "fixture.ts"
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	job.Payload = raw
	lease.Job = job
	req, err := agentDownloadRequest(lib, job, payload)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = agentRecoveryDirectory(lib); err != nil {
		t.Fatal(err)
	}
	record, err := newAgentRecoveryRecord(ctx, lib, lease, payload, req, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = saveAgentRecovery(ctx, lib, job, record, 0); err != nil {
		t.Fatal(err)
	}
	a := &Agent{ResumableLibrary: lib, Credentials: remote.Credentials{
		Device: remote.Device{ID: job.OwnerID, Scope: job.Scope},
	}}
	assertAgentTransferInventory(t, ctx, a, job.ID, "needs_review", false)
	if _, _, err = agentRecoveryPublishedFixture(ctx, req, agentProcessFixtureBytes()); err != nil {
		t.Fatal(err)
	}
	// The downloader has published its receipt, but the agent did not
	// yet advance its own record. Inventory must expose this exact case.
	assertAgentTransferInventory(t, ctx, a, job.ID, "downloading", true)
	list, err := a.RecoveryStatuses(ctx)
	if err != nil || len(list) != 1 || list[0].Reason != "published_receipt_pending_recovery" || list[0].CoordinatorProof {
		t.Fatalf("pending receipt state missing: %+v err=%v", list, err)
	}
}
