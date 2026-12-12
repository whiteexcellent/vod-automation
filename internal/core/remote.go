package core

import (
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/assets"
	"github.com/whiteexcellent/vod-automation/internal/jobs"
	"github.com/whiteexcellent/vod-automation/internal/media"
	"github.com/whiteexcellent/vod-automation/internal/oauth"
	"github.com/whiteexcellent/vod-automation/internal/remote"
	"github.com/whiteexcellent/vod-automation/internal/securestore"
)

// The coordinator is a separate TLS-only service; the admin handlers are
// registered only on the existing loopback Studio listener.
func RemoteKinds() []string { return []string{"media_probe", "media_download", "media_hls_download"} }

func remotePayload(kind string, raw json.RawMessage) (json.RawMessage, error) {
	switch kind {
	case "media_probe":
		var p probePayload
		if strictJSON(raw, &p) != nil || !localID.MatchString(p.AssetID) {
			return nil, jobs.ErrInvalid
		}
		return json.Marshal(p)
	case "media_download", "media_hls_download":
		var p remoteDownloadPayload
		if strictJSON(raw, &p) != nil || !p.Authorized {
			return nil, jobs.ErrInvalid
		}
		if (p.Resumable && (p.ResumableMaxBytes <= 0 || p.ResumableMaxBytes > remote.MaxResumableFileBytes)) ||
			(!p.Resumable && p.ResumableMaxBytes != 0) {
			return nil, jobs.ErrInvalid
		}
		validate := validateDownload
		if kind == "media_hls_download" {
			validate = validateHLSDownload
		}
		if validate(p.downloadPayload) != nil {
			return nil, jobs.ErrInvalid
		}
		return json.Marshal(p)
	}
	return nil, jobs.ErrInvalid
}
func remoteFailure(s *Server, w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, remote.ErrInvalid):
		err = jobs.ErrInvalid
	case errors.Is(err, remote.ErrConflict):
		err = jobs.ErrConflict
	case errors.Is(err, remote.ErrNotFound):
		err = jobs.ErrNotFound
	}
	s.failure(w, err)
}
func (s *Server) registerRemote(mux *http.ServeMux) {
	if s.Store != nil {
		if s.Remote != nil {
			s.Remote.SetTransferAdmission(s.Store.CheckUnaccountedTransfer)
		}
		if s.Agent != nil {
			s.Agent.SetTransferAdmission(s.Store.CheckUnaccountedTransfer)
		}
	}
	if s.Remote != nil {
		mux.HandleFunc("GET /api/v1/remote/devices", func(w http.ResponseWriter, r *http.Request) {
			v, e := s.Remote.ListDevices(r.Context(), r.URL.Query().Get("scope"), 100)
			if e != nil {
				remoteFailure(s, w, e)
				return
			}
			jsonResponse(w, 200, v)
		})
		mux.HandleFunc("GET /api/v1/remote/jobs", func(w http.ResponseWriter, r *http.Request) {
			v, e := s.Remote.ListJobs(r.Context(), r.URL.Query().Get("scope"), 100)
			if e != nil {
				remoteFailure(s, w, e)
				return
			}
			jsonResponse(w, 200, v)
		})
		mux.HandleFunc("POST /api/v1/remote/enrollments", func(w http.ResponseWriter, r *http.Request) {
			var p struct {
				Scope string `json:"scope"`
			}
			if e := readJSON(w, r, &p); e != nil {
				s.failure(w, e)
				return
			}
			code, e := s.Remote.IssueEnrollment(r.Context(), p.Scope, 10*time.Minute)
			if e != nil {
				remoteFailure(s, w, e)
				return
			}
			jsonResponse(w, 201, map[string]any{"code": code, "expires_in_seconds": 600})
		})
		mux.HandleFunc("POST /api/v1/remote/devices/{id}/revoke", func(w http.ResponseWriter, r *http.Request) {
			if e := s.Remote.Revoke(r.Context(), r.PathValue("id")); e != nil {
				remoteFailure(s, w, e)
				return
			}
			jsonResponse(w, 200, map[string]bool{"revoked": true})
		})
		mux.HandleFunc("POST /api/v1/remote/jobs", func(w http.ResponseWriter, r *http.Request) {
			var p struct {
				Scope     string          `json:"scope"`
				Kind      string          `json:"kind"`
				Key       string          `json:"key"`
				Payload   json.RawMessage `json:"payload"`
				Resumable bool            `json:"resumable,omitempty"`
			}
			if e := readJSON(w, r, &p); e != nil {
				s.failure(w, e)
				return
			}
			payload, e := remotePayload(p.Kind, p.Payload)
			if e != nil {
				s.failure(w, e)
				return
			}
			j, e := s.enqueueRemote(r.Context(), p.Scope, p.Kind, p.Key, payload, p.Resumable)
			if e != nil {
				remoteFailure(s, w, e)
				return
			}
			jsonResponse(w, 201, j)
		})
		mux.HandleFunc("POST /api/v1/remote/jobs/{id}/cancel", func(w http.ResponseWriter, r *http.Request) {
			j, e := s.Remote.Cancel(r.Context(), r.PathValue("id"))
			if e != nil {
				remoteFailure(s, w, e)
				return
			}
			jsonResponse(w, 200, j)
		})
	}
	if s.Agent != nil {
		mux.HandleFunc("GET /api/v1/remote/agent", func(w http.ResponseWriter, r *http.Request) { jsonResponse(w, 200, s.Agent.Status()) })
		mux.HandleFunc("GET /api/v1/remote/agent/recovery", func(w http.ResponseWriter, r *http.Request) {
			// Inspection may hash retained multi-hour local spools. Enforce
			// the same bounded lifetime as other local publication checks.
			ctx, cancel := context.WithTimeout(r.Context(), 30*time.Minute)
			defer cancel()
			statuses, err := s.Agent.RecoveryStatuses(ctx)
			if err != nil {
				s.failure(w, err)
				return
			}
			jsonResponse(w, http.StatusOK, map[string]any{
				"capability": AgentRecoveryCapability,
				"agent":      s.Agent.Status(),
				"jobs":       statuses,
			})
		})
		mux.HandleFunc("GET /api/v1/remote/agent/recovery-page", func(w http.ResponseWriter, r *http.Request) {
			query := r.URL.Query()
			if len(query) > 1 || (len(query) == 1 && len(query["cursor"]) != 1) {
				s.failure(w, jobs.ErrInvalid)
				return
			}
			ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
			defer cancel()
			page, err := s.Agent.RecoveryStatusPage(ctx, query.Get("cursor"))
			if err != nil {
				s.failure(w, err)
				return
			}
			jsonResponse(w, http.StatusOK, map[string]any{"capability": AgentRecoveryCapability, "agent": s.Agent.Status(), "jobs": page.Jobs, "next_cursor": page.NextCursor, "complete": page.Complete, "advisory": page.Advisory})
		})
		mux.HandleFunc("GET /api/v1/remote/agent/{id}/recovery", func(w http.ResponseWriter, r *http.Request) {
			if r.URL.RawQuery != "" || r.URL.ForceQuery {
				s.failure(w, jobs.ErrInvalid)
				return
			}
			ctx, cancel := context.WithTimeout(r.Context(), 30*time.Minute)
			defer cancel()
			status, err := s.Agent.RecoveryStatus(ctx, r.PathValue("id"))
			if err != nil {
				s.failure(w, err)
				return
			}
			jsonResponse(w, http.StatusOK, map[string]any{"capability": AgentRecoveryCapability, "agent": s.Agent.Status(), "job": status})
		})
		mux.HandleFunc("POST /api/v1/remote/agent/{id}/recover", func(w http.ResponseWriter, r *http.Request) {
			var p struct{}
			if err := readJSON(w, r, &p); err != nil {
				s.failure(w, err)
				return
			}
			if err := s.Agent.StartRecovery(r.PathValue("id")); err != nil {
				s.failure(w, err)
				return
			}
			jsonResponse(w, http.StatusAccepted, map[string]any{
				"capability":       AgentRecoveryCapability,
				"recovery_started": true,
				"job_id":           r.PathValue("id"),
			})
		})
	}
	s.registerRemoteResumable(mux)
}

// Agent credentials are bound to the explicit coordinator origin, not to an
// arbitrary job URL. No plaintext fallback is permitted.
type agentRecord struct {
	Origin      string             `json:"origin"`
	Credentials remote.Credentials `json:"credentials"`
}

func agentStorage(root, key, origin string) (oauth.BytesStore, error) {
	h := sha256.Sum256([]byte(origin))
	base := filepath.Join(root, "agent-"+hex.EncodeToString(h[:16]))
	if runtime.GOOS == "linux" {
		if key == "" {
			return nil, securestore.ErrKeyUnavailable
		}
		abs, e := filepath.Abs(key)
		if e != nil {
			return nil, e
		}
		b, e := securestore.Open(securestore.Config{KeyFile: abs, File: base + ".aesgcm", Account: hex.EncodeToString(h[:])})
		if e != nil {
			return nil, e
		}
		return linuxProtected{b}, nil
	}
	if key != "" {
		return nil, securestore.ErrUnsupported
	}
	return oauth.NewDPAPIBytesStore(base + ".dpapi")
}
func AgentClient(origin, caFile string) (*remote.Client, error) {
	var roots *x509.CertPool
	if caFile != "" {
		f, e := os.Open(caFile)
		if e != nil {
			return nil, errors.New("cannot open coordinator CA")
		}
		defer f.Close()
		b, e := io.ReadAll(io.LimitReader(f, 1<<20+1))
		if e != nil || len(b) > 1<<20 {
			return nil, errors.New("invalid coordinator CA")
		}
		roots = x509.NewCertPool()
		if !roots.AppendCertsFromPEM(b) {
			return nil, errors.New("invalid coordinator CA")
		}
	}
	return remote.NewClient(origin, roots)
}
func EnrollAgent(ctx context.Context, client *remote.Client, root, key, origin, label, code string) error {
	storage, e := agentStorage(root, key, origin)
	if e != nil {
		return e
	}
	if _, e = storage.Load(ctx); e == nil {
		return errors.New("agent already enrolled for this origin; revoke before replacing credentials")
	} else if !errors.Is(e, oauth.ErrNoProtectedData) {
		return e
	}
	c, e := client.Enroll(ctx, remote.EnrollmentRequest{Code: code, Label: label})
	if e != nil {
		return e
	}
	b, e := json.Marshal(agentRecord{Origin: origin, Credentials: c})
	if e != nil {
		return e
	}
	if e = storage.Save(ctx, b); e != nil {
		return errors.New("credential save failed after enrollment; revoke device on coordinator before retry")
	}
	return nil
}

type AgentStatus struct {
	DeviceID      string `json:"device_id"`
	Scope         string `json:"scope"`
	State         string `json:"state"`
	JobID         string `json:"job_id,omitempty"`
	Progress      int    `json:"progress"`
	LastContactMS int64  `json:"last_contact_ms,omitempty"`
}
type agentTransport interface {
	Claim(context.Context, string, remote.ClaimRequest) (*remote.Lease, error)
	Heartbeat(context.Context, string, remote.HeartbeatRequest) (remote.Job, error)
	Finish(context.Context, string, remote.FinishRequest) (remote.Job, error)
}
type Agent struct {
	Client      agentTransport
	Credentials remote.Credentials
	Handlers    map[string]jobs.Handler
	Validate    func(context.Context, jobs.Request) error
	Paused      func(context.Context) (bool, error)
	// Both are configured only for the explicit resumable agent opt-in.
	ResumableLibrary  *assets.Library
	ResumableProbe    func(context.Context, string) (media.MediaInfo, error)
	admissionMu       sync.RWMutex
	transferAdmission func(context.Context) error
	mu                sync.Mutex
	status            AgentStatus
	transferResume    chan struct{}
	// Optional shorter continuation window for deterministic local tests.
	transferResumeWait time.Duration
	// Optional deterministic fault injection at the sealed journal write boundary.
	sealRecoveryWriteFault func(string) error
	recoveryInventoryMu    sync.Mutex
	recoveryInventory      *agentRecoveryInventoryCursor
	runContext             context.Context
	claiming               bool
	recoveryJobID          string
}

func (a *Agent) SetTransferAdmission(check func(context.Context) error) {
	if a == nil {
		return
	}
	a.admissionMu.Lock()
	a.transferAdmission = check
	a.admissionMu.Unlock()
}

func (a *Agent) transferAdmissionDenied(ctx context.Context) bool {
	return a.transferAdmissionCheck(ctx) != nil
}

func (a *Agent) transferAdmissionCheck(ctx context.Context) error {
	if a == nil || ctx == nil {
		return jobs.ErrInvalid
	}
	a.admissionMu.RLock()
	check := a.transferAdmission
	a.admissionMu.RUnlock()
	if check == nil {
		return nil
	}
	return check(ctx)
}

// Non-resumable remote downloads have no durable per-job transfer ledger, so
// they require an explicitly installed local unaccounted-transfer policy.
// Preserve the existing resumable agent contract separately.
func (a *Agent) remoteDownloadAdmissionCheck(ctx context.Context) error {
	if a == nil || ctx == nil {
		return jobs.ErrInvalid
	}
	a.admissionMu.RLock()
	check := a.transferAdmission
	a.admissionMu.RUnlock()
	if check == nil {
		return jobs.ErrResourceBudgetInactive
	}
	return check(ctx)
}

func OpenAgent(ctx context.Context, client *remote.Client, root, key, origin string, handlers map[string]jobs.Handler, validate func(context.Context, jobs.Request) error) (*Agent, error) {
	s, e := agentStorage(root, key, origin)
	if e != nil {
		return nil, e
	}
	b, e := s.Load(ctx)
	if e != nil {
		return nil, errors.New("agent enrollment required")
	}
	var rec agentRecord
	if strictJSON(b, &rec) != nil || rec.Origin != origin || rec.Credentials.Device.Role != remote.RoleAgent || rec.Credentials.Bearer == "" || rec.Credentials.Device.ID == "" {
		return nil, errors.New("invalid protected agent credential")
	}
	a := &Agent{Client: client, Credentials: rec.Credentials, Handlers: handlers, Validate: validate}
	a.set("idle", "", 0, false)
	return a, nil
}
func (a *Agent) Status() AgentStatus { a.mu.Lock(); defer a.mu.Unlock(); return a.status }
func (a *Agent) set(state, id string, progress int, contact bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.status.DeviceID = a.Credentials.Device.ID
	a.status.Scope = a.Credentials.Device.Scope
	a.status.State = state
	a.status.JobID = id
	a.status.Progress = progress
	if contact {
		a.status.LastContactMS = time.Now().UnixMilli()
	}
}

// An empty claim, or a busy response from the still-live abandoned lease,
// is not evidence that an uncertain transfer or Finish has been resolved.
// Clear claiming and publish status atomically so a concurrent explicit
// recovery request cannot be overwritten by the claim loop.
func (a *Agent) completeClaimWithoutLease(state string, contact, preserveUncertain bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.status.DeviceID = a.Credentials.Device.ID
	a.status.Scope = a.Credentials.Device.Scope
	if !preserveUncertain || (a.status.State != "recovery_uncertain" &&
		a.status.State != "finish_uncertain" && a.status.State != "finished_receipt_pending") {
		a.status.State = state
		a.status.JobID = ""
		a.status.Progress = 0
	}
	if contact {
		a.status.LastContactMS = time.Now().UnixMilli()
	}
	a.claiming = false
}

func (a *Agent) Run(ctx context.Context) {
	a.mu.Lock()
	if a.runContext != nil {
		a.mu.Unlock()
		return
	}
	a.runContext = ctx
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		a.runContext = nil
		a.recoveryJobID = ""
		a.claiming = false
		a.mu.Unlock()
		a.set("stopped", "", 0, false)
	}()
	for ctx.Err() == nil {
		if a.Paused != nil {
			p, e := a.Paused(ctx)
			if e != nil || p {
				a.set("paused", "", 0, false)
				if !agentWait(ctx, 3*time.Second) {
					return
				}
				continue
			}
		}
		attempt, e := remote.NewAttemptID()
		if e != nil {
			return
		}
		a.mu.Lock()
		recoveryID := a.recoveryJobID
		if recoveryID == "" {
			a.claiming = true
		}
		a.mu.Unlock()
		if recoveryID != "" {
			_, err := a.RecoverResumableJob(ctx, recoveryID)
			a.mu.Lock()
			a.recoveryJobID = ""
			if err != nil && a.status.JobID == recoveryID && a.status.State != "revoked" &&
				a.status.State != "recovery_uncertain" && a.status.State != "finish_uncertain" &&
				a.status.State != "finished_receipt_pending" {
				a.status.State = "recovery_review"
			}
			a.mu.Unlock()
			if errors.Is(err, remote.ErrUnauthorized) {
				<-ctx.Done()
				return
			}
			if !agentWait(ctx, 5*time.Second) {
				return
			}
			continue
		}
		start := time.Now()
		c, cancel := context.WithTimeout(ctx, 10*time.Second)
		_, canTransfer := a.Client.(remoteResumableTransport)
		l, e := a.Client.Claim(c, a.Credentials.Bearer, remote.ClaimRequest{AttemptID: attempt, Resumable: canTransfer && a.ResumableLibrary != nil && a.ResumableProbe != nil})
		cancel()
		if e != nil {
			if errors.Is(e, remote.ErrUnauthorized) {
				a.completeClaimWithoutLease("revoked", false, false)
				<-ctx.Done()
				return
			}
			busy := errors.Is(e, remote.ErrConflict)
			a.completeClaimWithoutLease("offline_or_uncertain", busy, busy)
			// A lost claim may have leased a job. The coordinator quarantines it on expiry.
			if !agentWait(ctx, 15*time.Second) {
				return
			}
			continue
		}
		if l == nil {
			a.completeClaimWithoutLease("idle", true, true)
			if !agentWait(ctx, 5*time.Second) {
				return
			}
			continue
		}
		a.execute(ctx, *l, start)
		a.mu.Lock()
		a.claiming = false
		a.mu.Unlock()
	}
}
func agentWait(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
func (a *Agent) execute(parent context.Context, l remote.Lease, start time.Time) {
	a.executeWithRemoteDownload(parent, l, start, fetchRemoteDownload)
}

func (a *Agent) executeWithRemoteDownload(parent context.Context, l remote.Lease, start time.Time, fetch remoteDownloadFetcher) {
	j := l.Job
	if j.OwnerID != a.Credentials.Device.ID || j.Scope != a.Credentials.Device.Scope {
		return
	}
	raw, payloadErr := remotePayload(j.Kind, j.Payload)
	var p remoteDownloadPayload
	if payloadErr == nil && j.Kind != "media_probe" && strictJSON(raw, &p) != nil {
		payloadErr = jobs.ErrInvalid
	}
	handlerPayload := raw
	if payloadErr == nil && j.Kind != "media_probe" && !p.Resumable {
		handlerPayload, payloadErr = json.Marshal(p.downloadPayload)
	}
	sum := sha256.Sum256([]byte("remote:" + j.ID))
	syntheticID := hex.EncodeToString(sum[:16])
	payloadHash := sha256.Sum256(handlerPayload)
	useRemoteGuard := payloadErr == nil && (j.Kind == "media_download" || j.Kind == "media_hls_download") && !p.Resumable
	// A monotonic deadline is measured from request start, conservatively
	// shorter than the server lease. Heartbeats renew only while work is owned.
	deadline := start.Add(j.LeaseDuration() - time.Second)
	if time.Until(deadline) <= 0 {
		return
	}
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	timer := time.AfterFunc(time.Until(deadline), cancel)
	defer timer.Stop()
	var leaseGuard *remoteLeaseGuard
	if useRemoteGuard {
		leaseGuard = &remoteLeaseGuard{
			client: a.Client, bearer: a.Credentials.Bearer, job: j, fence: l.Fence,
			lastUpdatedMS: j.UpdatedMS, deadline: deadline, timer: timer, cancel: cancel,
			admissionCheck: a.remoteDownloadAdmissionCheck, syntheticJobID: syntheticID,
			syntheticKind: j.Kind, syntheticHash: payloadHash,
		}
		ctx = withRemoteExecutionGuard(ctx, leaseGuard)
	}
	a.set("working", j.ID, 0, true)
	result := make(chan agentRemoteOutcome, 1)
	go func() {
		o := jobs.Outcome{State: jobs.NeedsReview, Message: "Agent execution did not finish."}
		var uncertainty *recoverableTransferUncertainty
		defer func() {
			if recover() != nil {
				o = jobs.Outcome{State: jobs.NeedsReview, Message: "Agent panic; inspect local effects."}
				uncertainty = nil
			}
			result <- agentRemoteOutcome{Outcome: o, transferUncertainty: uncertainty}
		}()
		if j.Kind == "media_download" || j.Kind == "media_hls_download" {
			if a.transferAdmissionDenied(ctx) {
				o = jobs.Outcome{State: jobs.NeedsReview, Message: "Local transfer accounting does not permit this remote download."}
				return
			}
		}
		if payloadErr != nil {
			o = jobs.Outcome{State: jobs.Failed, Message: "Invalid remote job."}
			return
		}
		if j.Kind != "media_probe" {
			if p.Resumable {
				o, uncertainty = a.runResumableDownload(ctx, l, p, fetch)
				return
			}
		}
		handler := a.Handlers[j.Kind]
		if handler == nil || a.Validate == nil || a.Validate(ctx, jobs.Request{Kind: j.Kind, Payload: handlerPayload}) != nil {
			o = jobs.Outcome{State: jobs.Failed, Message: "Job unavailable or local asset missing."}
			return
		}
		o = handler(ctx, jobs.Job{ID: syntheticID, Kind: j.Kind, Payload: handlerPayload}, func(p int) error { a.set("working", j.ID, p, false); return ctx.Err() })
	}()
	tick := time.NewTicker(3 * time.Second)
	defer tick.Stop()
	lastUpdatedMS := j.UpdatedMS
	for {
		select {
		case <-ctx.Done():
			cancel()
			<-result
			a.set("lease_lost", j.ID, 0, false)
			return
		case o := <-result:
			finishDeadline := deadline
			finishUpdatedMS := lastUpdatedMS
			if leaseGuard != nil {
				finishDeadline = leaseGuard.Deadline()
				finishUpdatedMS = leaseGuard.LastUpdatedMS()
			}
			if ctx.Err() != nil || time.Until(finishDeadline) <= 0 {
				a.set("lease_lost", j.ID, 0, false)
				return
			}
			// A lost transfer response after durable local publication is not a
			// terminal agent result. Stop renewing this fence; only explicit,
			// same-device recovery after expiry may verify and resume it.
			if o.transferUncertainty != nil && isResumableRemoteJob(j) {
				a.set("recovery_uncertain", j.ID, 75, false)
				return
			}
			state := remote.StateNeedsReview
			if o.State == jobs.Succeeded {
				state = remote.StateSucceeded
			} else if o.State == jobs.Failed {
				state = remote.StateFailed
			}
			// Do not transmit local paths or arbitrary provider diagnostics. Results are
			// metadata only; media remains on the executing device.
			var data any
			if state == remote.StateSucceeded && len(o.Result) > 0 && len(o.Result) <= 24<<10 {
				data = json.RawMessage(o.Result)
			} else if state == remote.StateSucceeded {
				state = remote.StateNeedsReview
			}
			location := "agent_only"
			if state == remote.StateSucceeded && isResumableRemoteJob(j) {
				location = "coordinator_sealed"
			}
			b, e := json.Marshal(map[string]any{"device_id": a.Credentials.Device.ID, "local_result": data, "artifact_location": location, "local_state": o.State, "payload_sha256": j.PayloadSHA256})
			if e != nil {
				state = remote.StateNeedsReview
				b = []byte("{}")
			}
			c, stop := context.WithDeadline(parent, finishDeadline)
			finished, e := a.Client.Finish(c, a.Credentials.Bearer, remote.FinishRequest{JobID: j.ID, Fence: l.Fence, PayloadSHA256: j.PayloadSHA256, State: state, Result: b})
			stop()
			if e != nil || !validRemoteLeaseFinish(j, finished, state, b, finishUpdatedMS) {
				a.set("finish_uncertain", j.ID, 0, false)
			} else {
				if state == remote.StateSucceeded && isResumableRemoteJob(j) && len(o.Result) > 0 {
					receiptCtx, receiptStop := context.WithTimeout(context.WithoutCancel(parent), 5*time.Second)
					markErr := a.markAgentRecoveryFinished(receiptCtx, l, o.Result)
					receiptStop()
					if markErr != nil {
						a.set("finished_receipt_pending", j.ID, 100, true)
					} else {
						a.set("idle", "", 100, true)
					}
				} else {
					a.set("idle", "", 100, true)
				}
			}
			return
		case <-tick.C:
			if leaseGuard != nil {
				if err := leaseGuard.CheckFresh(ctx); err != nil || ctx.Err() != nil {
					cancel()
					<-result
					a.set("lease_lost", j.ID, 0, false)
					return
				}
				a.markContact(j.ID)
				continue
			}
			hbStart := time.Now()
			c, stop := context.WithDeadline(ctx, deadline)
			renewed, e := a.Client.Heartbeat(c, a.Credentials.Bearer, remote.HeartbeatRequest{JobID: j.ID, Fence: l.Fence, PayloadSHA256: j.PayloadSHA256})
			stop()
			next := hbStart.Add(renewed.LeaseDuration() - time.Second)
			if e != nil || !validRemoteLeaseRenewal(j, renewed, lastUpdatedMS) || ctx.Err() != nil || time.Until(next) <= 0 {
				cancel()
				<-result
				a.set("lease_lost", j.ID, 0, false)
				return
			}
			deadline = next
			lastUpdatedMS = renewed.UpdatedMS
			if !timer.Stop() {
				cancel()
				<-result
				a.set("lease_lost", j.ID, 0, false)
				return
			}
			timer.Reset(time.Until(deadline))
			a.markContact(j.ID)
		}
	}
}
