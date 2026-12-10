package core

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/jobs"
	"github.com/whiteexcellent/vod-automation/internal/remote"
)

func TestAgentTLSDispatchAndCancellation(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	co, e := remote.Open(ctx, filepath.Join(t.TempDir(), "remote.sqlite"), remote.Config{AllowedKinds: RemoteKinds()})
	if e != nil {
		t.Fatal(e)
	}
	defer co.Close()
	srv := httptest.NewTLSServer(co.Handler())
	defer srv.Close()
	pool := x509.NewCertPool()
	pool.AddCert(srv.Certificate())
	c, e := remote.NewClient(srv.URL, pool)
	if e != nil {
		t.Fatal(e)
	}
	defer c.CloseIdleConnections()
	code, e := co.IssueEnrollment(ctx, "test", time.Minute)
	if e != nil {
		t.Fatal(e)
	}
	cred, e := c.Enroll(ctx, remote.EnrollmentRequest{Code: code, Label: "Synthetic device"})
	if e != nil {
		t.Fatal(e)
	}
	raw := json.RawMessage(`{"asset_id":"0123456789abcdef0123456789abcdef"}`)
	j, e := co.Enqueue(ctx, "test", "media_probe", "probe", raw)
	if e != nil {
		t.Fatal(e)
	}
	a := &Agent{Client: c, Credentials: cred, Handlers: map[string]jobs.Handler{"media_probe": func(ctx context.Context, j jobs.Job, p func(int) error) jobs.Outcome {
		if e := p(50); e != nil {
			return jobs.Outcome{State: jobs.NeedsReview}
		}
		return jobs.Outcome{State: jobs.Succeeded, Result: json.RawMessage(`{"duration_seconds":2}`)}
	}}, Validate: func(context.Context, jobs.Request) error { return nil }}
	start := time.Now()
	id, _ := remote.NewAttemptID()
	lease, e := c.Claim(ctx, cred.Bearer, remote.ClaimRequest{AttemptID: id})
	if e != nil || lease == nil {
		t.Fatalf("claim %v", e)
	}
	a.execute(ctx, *lease, start)
	got, e := co.Get(ctx, j.ID)
	if e != nil || got.State != remote.StateSucceeded {
		t.Fatalf("finish %+v %v", got, e)
	}
	j, e = co.Enqueue(ctx, "test", "media_probe", "cancel", raw)
	if e != nil {
		t.Fatal(e)
	}
	start = time.Now()
	id, _ = remote.NewAttemptID()
	lease, e = c.Claim(ctx, cred.Bearer, remote.ClaimRequest{AttemptID: id})
	if e != nil || lease == nil {
		t.Fatalf("claim %v", e)
	}
	started := make(chan struct{})
	stopped := make(chan struct{})
	a.Handlers["media_probe"] = func(ctx context.Context, _ jobs.Job, _ func(int) error) jobs.Outcome {
		close(started)
		<-ctx.Done()
		close(stopped)
		return jobs.Outcome{State: jobs.NeedsReview}
	}
	done := make(chan struct{})
	go func() { defer close(done); a.execute(ctx, *lease, start) }()
	<-started
	if _, e = co.Cancel(ctx, j.ID); e != nil {
		t.Fatal(e)
	}
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("agent did not stop")
	}
	select {
	case <-stopped:
	default:
		t.Fatal("handler did not receive cancel")
	}
	got, e = co.Get(ctx, j.ID)
	if e != nil || got.State != remote.StateNeedsReview {
		t.Fatalf("canceled job %+v %v", got, e)
	}
}

func TestAgentRunRevocationCancelsActiveHandlerAndStops(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 18*time.Second)
	defer cancel()
	co, err := remote.Open(ctx, filepath.Join(t.TempDir(), "remote.sqlite"), remote.Config{AllowedKinds: RemoteKinds()})
	if err != nil {
		t.Fatal(err)
	}
	defer co.Close()
	srv := httptest.NewTLSServer(co.Handler())
	defer srv.Close()
	pool := x509.NewCertPool()
	pool.AddCert(srv.Certificate())
	client, err := remote.NewClient(srv.URL, pool)
	if err != nil {
		t.Fatal(err)
	}
	defer client.CloseIdleConnections()
	code, err := co.IssueEnrollment(ctx, "revocation-scope", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	credentials, err := client.Enroll(ctx, remote.EnrollmentRequest{Code: code, Label: "revocation fixture"})
	if err != nil {
		t.Fatal(err)
	}
	job, err := co.Enqueue(ctx, "revocation-scope", "media_probe", "active-revoke", json.RawMessage(`{"asset_id":"0123456789abcdef0123456789abcdef"}`))
	if err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	stopped := make(chan struct{})
	a := &Agent{
		Client:      client,
		Credentials: credentials,
		Handlers: map[string]jobs.Handler{"media_probe": func(handlerCtx context.Context, _ jobs.Job, _ func(int) error) jobs.Outcome {
			close(started)
			<-handlerCtx.Done()
			close(stopped)
			return jobs.Outcome{State: jobs.Canceled}
		}},
		Validate: func(context.Context, jobs.Request) error { return nil },
	}
	runDone := make(chan struct{})
	go func() {
		defer close(runDone)
		a.Run(ctx)
	}()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("agent did not start the leased handler")
	}
	if err = co.Revoke(ctx, credentials.Device.ID); err != nil {
		t.Fatal(err)
	}
	select {
	case <-stopped:
	case <-ctx.Done():
		t.Fatal("revocation did not cancel the active handler")
	}
	deadline := time.Now().Add(5 * time.Second)
	for a.Status().State != "revoked" && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if got := a.Status().State; got != "revoked" {
		t.Fatalf("agent did not latch revoked state: %q", got)
	}
	got, err := co.Get(ctx, job.ID)
	if err != nil || got.State != remote.StateNeedsReview || got.Reason != "device_revoked" {
		t.Fatalf("revoked active job was not quarantined: %+v, %v", got, err)
	}
	cancel()
	select {
	case <-runDone:
	case <-time.After(3 * time.Second):
		t.Fatal("agent Run did not stop after its parent context was canceled")
	}
	if got := a.Status().State; got != "stopped" {
		t.Fatalf("agent shutdown state = %q, want stopped", got)
	}
}

func TestRemotePayloadAllowlist(t *testing.T) {
	for _, raw := range []string{`{"url":"https://example.com/a.mp4","name":"a.mp4"}`, `{"url":"http://127.0.0.1/a.mp4","name":"a.mp4","authorized":true}`, `{"url":"https://example.com/a.mp4","name":"../a.mp4","authorized":true}`} {
		if _, e := remotePayload("media_download", json.RawMessage(raw)); e == nil {
			t.Fatal("accepted unsafe payload")
		}
	}
	if _, e := remotePayload("youtube_upload", json.RawMessage("{}")); e == nil {
		t.Fatal("remote upload unexpectedly allowed")
	}
	if _, e := remotePayload("media_download", json.RawMessage(`{"url":"https://example.com/a.mp4","name":"a.mp4","authorized":true}`)); e != nil {
		t.Fatal(e)
	}
}
