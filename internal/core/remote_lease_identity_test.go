package core

import (
	"context"
	"crypto/x509"
	"database/sql"
	"encoding/json"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/jobs"
	"github.com/whiteexcellent/vod-automation/internal/remote"
)

// One small local coordinator and SQLite fault per case; no source fetch,
// real provider, media transfer, or separate agent process.
func leaseIdentityFixture(t *testing.T) (context.Context, *remote.Coordinator, *remote.Client, remote.Credentials, remote.Lease, string, time.Time) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	t.Cleanup(cancel)
	path := filepath.Join(t.TempDir(), "remote.sqlite")
	co, err := remote.Open(ctx, path, remote.Config{AllowedKinds: RemoteKinds()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { co.Close() })
	srv := httptest.NewTLSServer(co.Handler())
	t.Cleanup(srv.Close)
	pool := x509.NewCertPool()
	pool.AddCert(srv.Certificate())
	c, err := remote.NewClient(srv.URL, pool)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.CloseIdleConnections)
	code, err := co.IssueEnrollment(ctx, "fixture", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	cred, err := c.Enroll(ctx, remote.EnrollmentRequest{Code: code, Label: "Synthetic device"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = co.Enqueue(ctx, "fixture", "media_probe", "identity-fault", json.RawMessage(`{"asset_id":"0123456789abcdef0123456789abcdef"}`))
	if err != nil {
		t.Fatal(err)
	}
	attempt, err := remote.NewAttemptID()
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	lease, err := c.Claim(ctx, cred.Bearer, remote.ClaimRequest{AttemptID: attempt})
	if err != nil || lease == nil {
		t.Fatal("claim failed", err)
	}
	return ctx, co, c, cred, *lease, path, start
}

func mutateRemotePayloadFixture(t *testing.T, ctx context.Context, path, jobID string) {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.ToSlash(path))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	// Simulate persisted identity drift, preserving job ID, owner, scope,
	// active state and fence. This is not a supported production mutation.
	res, err := db.ExecContext(ctx, "UPDATE remote_jobs SET payload=? WHERE id=? AND state='leased'",
		[]byte(`{"asset_id":"abcdef0123456789abcdef0123456789"}`), jobID)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		t.Fatal("fixture mutation did not affect one lease", n, err)
	}
}

func TestAgentLeaseIdentitySQLitePayloadDrift(t *testing.T) {
	for _, recovered := range []bool{false, true} {
		name := "ordinary"
		if recovered {
			name = "recovered_lease_supervisor"
		}
		t.Run(name, func(t *testing.T) {
			ctx, co, c, cred, l, path, start := leaseIdentityFixture(t)
			a := &Agent{Client: c, Credentials: cred}
			mutateRemotePayloadFixture(t, ctx, path, l.Job.ID)
			if recovered {
				// The recovered supervisor is exercised directly using the
				// exact same transport/fence; no second transfer is necessary.
				leaseCtx, stop, err := a.recoveredLeaseContext(ctx, l, start)
				if err != nil {
					t.Fatal(err)
				}
				defer stop()
				select {
				case <-leaseCtx.Done():
					if ctx.Err() != nil {
						t.Fatal("supervisor did not reject changed payload")
					}
				case <-ctx.Done():
					t.Fatal("supervisor did not reject changed payload")
				}
			} else {
				a.Handlers = map[string]jobs.Handler{
					"media_probe": func(ctx context.Context, _ jobs.Job, _ func(int) error) jobs.Outcome {
						<-ctx.Done()
						// Even a late success must not send Finish after the
						// immutable identity check cancels the worker.
						return jobs.Outcome{State: jobs.Succeeded, Result: json.RawMessage(`{"duration_seconds":2}`)}
					},
				}
				a.Validate = func(context.Context, jobs.Request) error { return nil }
				a.execute(ctx, l, start)
				if ctx.Err() != nil || a.Status().State != "lease_lost" {
					t.Fatal("ordinary agent did not stop on identity drift", a.Status())
				}
			}
			got, err := co.Get(ctx, l.Job.ID)
			if err != nil || got.State != remote.StateLeased || len(got.Result) != 0 {
				t.Fatal("drift produced a terminal effect", got.State, err)
			}
		})
	}
}

func TestAgentLeaseIdentityFinishRejectsPayloadDrift(t *testing.T) {
	ctx, co, c, cred, l, path, start := leaseIdentityFixture(t)
	mutateRemotePayloadFixture(t, ctx, path, l.Job.ID)
	// Fast completion happens before the first heartbeat. The coordinator must
	// reject Finish against the changed enqueue-time payload pin; the agent must
	// not acknowledge the result locally or automatically retry Finish.
	a := &Agent{Client: c, Credentials: cred, Validate: func(context.Context, jobs.Request) error { return nil },
		Handlers: map[string]jobs.Handler{"media_probe": func(context.Context, jobs.Job, func(int) error) jobs.Outcome {
			return jobs.Outcome{State: jobs.Succeeded, Result: json.RawMessage(`{"duration_seconds":2}`)}
		}}}
	a.execute(ctx, l, start)
	if a.Status().State != "finish_uncertain" {
		t.Fatal("substituted terminal identity acknowledged", a.Status())
	}
	got, err := co.Get(ctx, l.Job.ID)
	if err != nil || got.State != remote.StateLeased || len(got.Result) != 0 {
		t.Fatal("payload drift must not commit a terminal result", got.State, err)
	}
}

func TestAgentLeaseIdentityChecksAllImmutableFields(t *testing.T) {
	_, _, _, _, l, _, _ := leaseIdentityFixture(t)
	next := l.Job
	next.UpdatedMS++
	if !validRemoteLeaseRenewal(l.Job, next, l.Job.UpdatedMS) {
		t.Fatal("valid renewal rejected")
	}
	for name, change := range map[string]func(*remote.Job){
		"id":       func(j *remote.Job) { j.ID += "x" },
		"scope":    func(j *remote.Job) { j.Scope += "x" },
		"owner":    func(j *remote.Job) { j.OwnerID += "x" },
		"kind":     func(j *remote.Job) { j.Kind = "media_download" },
		"key":      func(j *remote.Job) { j.Key += "x" },
		"created":  func(j *remote.Job) { j.CreatedMS++ },
		"payload":  func(j *remote.Job) { j.Payload = json.RawMessage(`{"asset_id":"different"}`) },
		"reason":   func(j *remote.Job) { j.Reason = "lease_expired" },
		"result":   func(j *remote.Job) { j.Result = json.RawMessage(`{}`) },
		"state":    func(j *remote.Job) { j.State = remote.StateSucceeded },
		"rollback": func(j *remote.Job) { j.UpdatedMS-- },
	} {
		t.Run(name, func(t *testing.T) {
			bad := next
			change(&bad)
			if validRemoteLeaseRenewal(l.Job, bad, next.UpdatedMS) {
				t.Fatal("changed lease accepted")
			}
		})
	}
}
