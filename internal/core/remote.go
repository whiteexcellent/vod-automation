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

	"github.com/whiteexcellent/vod-automation/internal/jobs"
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
		var p struct {
			downloadPayload
			Authorized bool `json:"authorized"`
		}
		if strictJSON(raw, &p) != nil || !p.Authorized {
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
				Scope   string          `json:"scope"`
				Kind    string          `json:"kind"`
				Key     string          `json:"key"`
				Payload json.RawMessage `json:"payload"`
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
			j, e := s.Remote.Enqueue(r.Context(), p.Scope, p.Kind, p.Key, payload)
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
	}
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
	mu          sync.Mutex
	status      AgentStatus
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
func (a *Agent) Run(ctx context.Context) {
	defer a.set("stopped", "", 0, false)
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
		start := time.Now()
		c, cancel := context.WithTimeout(ctx, 10*time.Second)
		l, e := a.Client.Claim(c, a.Credentials.Bearer, remote.ClaimRequest{AttemptID: attempt})
		cancel()
		if e != nil {
			if errors.Is(e, remote.ErrUnauthorized) {
				a.set("revoked", "", 0, false)
				<-ctx.Done()
				return
			}
			a.set("offline_or_uncertain", "", 0, false)
			// A lost claim may have leased a job. The coordinator quarantines it on expiry.
			if !agentWait(ctx, 15*time.Second) {
				return
			}
			continue
		}
		if l == nil {
			a.set("idle", "", 0, true)
			if !agentWait(ctx, 5*time.Second) {
				return
			}
			continue
		}
		a.execute(ctx, *l, start)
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
	j := l.Job
	if j.OwnerID != a.Credentials.Device.ID || j.Scope != a.Credentials.Device.Scope {
		return
	}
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
	a.set("working", j.ID, 0, true)
	result := make(chan jobs.Outcome, 1)
	go func() {
		o := jobs.Outcome{State: jobs.NeedsReview, Message: "Agent execution did not finish."}
		defer func() {
			if recover() != nil {
				o = jobs.Outcome{State: jobs.NeedsReview, Message: "Agent panic; inspect local effects."}
			}
			result <- o
		}()
		raw, e := remotePayload(j.Kind, j.Payload)
		if e != nil {
			o = jobs.Outcome{State: jobs.Failed, Message: "Invalid remote job."}
			return
		}
		if j.Kind != "media_probe" {
			var p struct {
				downloadPayload
				Authorized bool `json:"authorized"`
			}
			if strictJSON(raw, &p) != nil {
				o = jobs.Outcome{State: jobs.Failed}
				return
			}
			raw, _ = json.Marshal(p.downloadPayload)
		}
		handler := a.Handlers[j.Kind]
		if handler == nil || a.Validate == nil || a.Validate(ctx, jobs.Request{Kind: j.Kind, Payload: raw}) != nil {
			o = jobs.Outcome{State: jobs.Failed, Message: "Job unavailable or local asset missing."}
			return
		}
		sum := sha256.Sum256([]byte("remote:" + j.ID))
		id := hex.EncodeToString(sum[:16])
		o = handler(ctx, jobs.Job{ID: id, Kind: j.Kind, Payload: raw}, func(p int) error { a.set("working", j.ID, p, false); return ctx.Err() })
	}()
	tick := time.NewTicker(3 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			cancel()
			<-result
			a.set("lease_lost", j.ID, 0, false)
			return
		case o := <-result:
			if ctx.Err() != nil || time.Until(deadline) <= 0 {
				a.set("lease_lost", j.ID, 0, false)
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
			b, e := json.Marshal(map[string]any{"device_id": a.Credentials.Device.ID, "local_result": data, "artifact_location": "agent_only", "local_state": o.State})
			if e != nil {
				state = remote.StateNeedsReview
				b = []byte("{}")
			}
			c, stop := context.WithDeadline(parent, deadline)
			_, e = a.Client.Finish(c, a.Credentials.Bearer, remote.FinishRequest{JobID: j.ID, Fence: l.Fence, State: state, Result: b})
			stop()
			if e != nil {
				a.set("finish_uncertain", j.ID, 0, false)
			} else {
				a.set("idle", "", 100, true)
			}
			return
		case <-tick.C:
			hbStart := time.Now()
			c, stop := context.WithDeadline(ctx, deadline)
			renewed, e := a.Client.Heartbeat(c, a.Credentials.Bearer, remote.HeartbeatRequest{JobID: j.ID, Fence: l.Fence})
			stop()
			next := hbStart.Add(renewed.LeaseDuration() - time.Second)
			if e != nil || renewed.OwnerID != j.OwnerID || renewed.Scope != j.Scope || ctx.Err() != nil || time.Until(next) <= 0 {
				cancel()
				<-result
				a.set("lease_lost", j.ID, 0, false)
				return
			}
			deadline = next
			if !timer.Stop() {
				cancel()
				<-result
				a.set("lease_lost", j.ID, 0, false)
				return
			}
			timer.Reset(time.Until(deadline))
			a.set("working", j.ID, a.Status().Progress, true)
		}
	}
}
