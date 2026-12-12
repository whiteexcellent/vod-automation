package remote

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/x509"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func openTest(t *testing.T) (*Coordinator, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "remote.sqlite")
	s, err := Open(context.Background(), path, Config{LeaseTTL: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s, path
}
func token(t *testing.T) string {
	t.Helper()
	x, err := NewAttemptID()
	if err != nil {
		t.Fatal(err)
	}
	return x
}
func enrolled(t *testing.T, s *Coordinator, scope string) Credentials {
	t.Helper()
	ctx := context.Background()
	code, err := s.IssueEnrollment(ctx, scope, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	d, err := s.Enroll(ctx, EnrollmentRequest{Code: code, Label: "fixture"})
	if err != nil {
		t.Fatal(err)
	}
	return d
}
func queued(t *testing.T, s *Coordinator, scope, key string) Job {
	t.Helper()
	j, err := s.Enqueue(context.Background(), scope, "media_probe", key, json.RawMessage(`{"asset_id":"fixture"}`))
	if err != nil {
		t.Fatal(err)
	}
	return j
}
func expectErr(t *testing.T, err, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("got %v, want %v", err, want)
	}
}
func testClient(t *testing.T, s *Coordinator) (*Client, *httptest.Server) {
	t.Helper()
	server := httptest.NewTLSServer(s.Handler())
	t.Cleanup(server.Close)
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	client, err := NewClient(server.URL, roots)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.CloseIdleConnections)
	return client, server
}
func testClock(s *Coordinator) func(time.Duration) {
	var millis atomic.Int64
	millis.Store(time.Now().Add(time.Second).UnixMilli())
	s.now = func() time.Time { return time.UnixMilli(millis.Load()) }
	return func(delta time.Duration) { millis.Add(delta.Milliseconds()) }
}

func TestTLSLifecycleAndScope(t *testing.T) {
	ctx := context.Background()
	s, _ := openTest(t)
	advance := testClock(s)
	c, server := testClient(t, s)
	code, err := s.IssueEnrollment(ctx, "studio", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	// An untrusted certificate must fail without consuming the code.
	untrusted, err := NewClient(server.URL, x509.NewCertPool())
	if err != nil {
		t.Fatal(err)
	}
	defer untrusted.CloseIdleConnections()
	_, err = untrusted.Enroll(ctx, EnrollmentRequest{Code: code, Label: "fixture"})
	expectErr(t, err, ErrUnavailable)
	a, err := c.Enroll(ctx, EnrollmentRequest{Code: code, Label: "fixture"})
	if err != nil {
		t.Fatal(err)
	}
	if a.Device.Scope != "studio" || a.Device.Role != RoleAgent || a.Device.LastSeenMS != a.Device.CreatedMS {
		t.Fatal("identity mismatch")
	}
	_, err = c.Enroll(ctx, EnrollmentRequest{Code: code, Label: "fixture"})
	expectErr(t, err, ErrUnauthorized)
	other := enrolled(t, s, "studio")
	outside := enrolled(t, s, "other")
	j := queued(t, s, "studio", "job-1")
	same, err := s.Enqueue(ctx, "studio", "media_probe", "job-1", json.RawMessage(`{ "asset_id": "fixture" }`))
	if err != nil || same.ID != j.ID {
		t.Fatal("idempotent enqueue failed", err)
	}
	_, err = s.Enqueue(ctx, "studio", "media_probe", "job-1", json.RawMessage(`{"asset_id":"different"}`))
	expectErr(t, err, ErrConflict)
	_, err = s.Enqueue(ctx, "studio", "shell", "not-allowed", json.RawMessage(`{}`))
	expectErr(t, err, ErrInvalid)
	empty := ClaimRequest{AttemptID: token(t)}
	l, err := c.Claim(ctx, outside.Bearer, empty)
	if err != nil || l != nil {
		t.Fatal("scope leak", err)
	}
	queued(t, s, "other", "job-1")
	_, err = c.Claim(ctx, outside.Bearer, empty)
	expectErr(t, err, ErrConflict)
	attempt := ClaimRequest{AttemptID: token(t)}
	l, err = c.Claim(ctx, a.Bearer, attempt)
	if err != nil || l == nil {
		t.Fatal("claim failed", err)
	}
	if l.Job.ID != j.ID || l.Job.OwnerID != a.Device.ID || l.Job.LeaseDuration() != 5*time.Second {
		t.Fatal("lease mismatch")
	}
	_, err = c.Claim(ctx, a.Bearer, attempt)
	expectErr(t, err, ErrConflict)
	queued(t, s, "studio", "job-2")
	_, err = c.Claim(ctx, a.Bearer, ClaimRequest{AttemptID: token(t)})
	expectErr(t, err, ErrConflict)
	hb := HeartbeatRequest{JobID: j.ID, Fence: l.Fence, PayloadSHA256: l.Job.PayloadSHA256}
	_, err = c.Heartbeat(ctx, other.Bearer, hb)
	expectErr(t, err, ErrConflict)
	_, err = c.Heartbeat(ctx, outside.Bearer, hb)
	expectErr(t, err, ErrConflict)
	_, err = c.Heartbeat(ctx, a.Bearer, HeartbeatRequest{JobID: j.ID, Fence: token(t), PayloadSHA256: l.Job.PayloadSHA256})
	expectErr(t, err, ErrConflict)
	advance(2 * time.Second)
	h, err := c.Heartbeat(ctx, a.Bearer, hb)
	if err != nil {
		t.Fatal(err)
	}
	if h.LeaseUntilMS != l.Job.LeaseUntilMS+2000 {
		t.Fatal("heartbeat did not extend lease")
	}
	result := FinishRequest{JobID: j.ID, Fence: l.Fence, PayloadSHA256: l.Job.PayloadSHA256, State: StateSucceeded, Result: json.RawMessage(`{"done":true,"text":"<ok>"}`)}
	_, err = c.Finish(ctx, other.Bearer, result)
	expectErr(t, err, ErrConflict)
	_, err = c.Finish(ctx, outside.Bearer, result)
	expectErr(t, err, ErrConflict)
	finished, err := c.Finish(ctx, a.Bearer, result)
	if err != nil || finished.State != StateSucceeded {
		t.Fatal("finish", err)
	}
	again, err := c.Finish(ctx, a.Bearer, result)
	if err != nil || again.UpdatedMS != finished.UpdatedMS {
		t.Fatal("finish replay", err)
	}
	result.State = StateFailed
	_, err = c.Finish(ctx, a.Bearer, result)
	expectErr(t, err, ErrConflict)
	result.State = StateSucceeded
	result.Result = json.RawMessage(`{"done":false}`)
	_, err = c.Finish(ctx, a.Bearer, result)
	expectErr(t, err, ErrConflict)
	_, err = c.Heartbeat(ctx, a.Bearer, hb)
	expectErr(t, err, ErrConflict)
	devices, err := s.ListDevices(ctx, "studio", 100)
	if err != nil || len(devices) != 2 {
		t.Fatal("device list", err)
	}
	jobs, err := s.ListJobs(ctx, "studio", 100)
	if err != nil || len(jobs) != 2 {
		t.Fatal("job list", err)
	}
	l, err = c.Claim(ctx, a.Bearer, ClaimRequest{AttemptID: token(t)})
	if err != nil || l == nil {
		t.Fatal("next claim", err)
	}
	if err = s.Revoke(ctx, a.Device.ID); err != nil {
		t.Fatal(err)
	}
	_, err = c.Heartbeat(ctx, a.Bearer, HeartbeatRequest{JobID: l.Job.ID, Fence: l.Fence, PayloadSHA256: l.Job.PayloadSHA256})
	expectErr(t, err, ErrUnauthorized)
	_, err = c.Finish(ctx, a.Bearer, FinishRequest{JobID: l.Job.ID, Fence: l.Fence, PayloadSHA256: l.Job.PayloadSHA256, State: StateSucceeded, Result: json.RawMessage(`{}`)})
	expectErr(t, err, ErrUnauthorized)
	got, err := s.Get(ctx, l.Job.ID)
	if err != nil || got.State != StateNeedsReview || got.Reason != "device_revoked" {
		t.Fatal("revoked job not quarantined", err)
	}
	l, err = c.Claim(ctx, other.Bearer, ClaimRequest{AttemptID: token(t)})
	if err != nil || l != nil {
		t.Fatal("revoked job requeued", err)
	}
	_, err = c.Claim(ctx, a.Bearer, ClaimRequest{AttemptID: token(t)})
	expectErr(t, err, ErrUnauthorized)
}

func TestExpiryAndClockRollback(t *testing.T) {
	ctx := context.Background()
	s, _ := openTest(t)
	advance := testClock(s)
	a := enrolled(t, s, "studio")
	b := enrolled(t, s, "studio")
	j := queued(t, s, "studio", "expiry")
	l, err := s.Claim(ctx, a.Bearer, ClaimRequest{AttemptID: token(t)})
	if err != nil || l == nil {
		t.Fatal("claim", err)
	}
	advance(5 * time.Second)
	_, err = s.Heartbeat(ctx, a.Bearer, HeartbeatRequest{JobID: j.ID, Fence: l.Fence, PayloadSHA256: l.Job.PayloadSHA256})
	expectErr(t, err, ErrConflict)
	_, err = s.Finish(ctx, a.Bearer, FinishRequest{JobID: j.ID, Fence: l.Fence, PayloadSHA256: l.Job.PayloadSHA256, State: StateSucceeded, Result: json.RawMessage(`{}`)})
	expectErr(t, err, ErrConflict)
	got, err := s.Get(ctx, j.ID)
	if err != nil || got.State != StateNeedsReview || got.Reason != "lease_expired" {
		t.Fatal("expiry not durable", err)
	}
	none, err := s.Claim(ctx, b.Bearer, ClaimRequest{AttemptID: token(t)})
	if err != nil || none != nil {
		t.Fatal("expired job requeued", err)
	}
	j = queued(t, s, "studio", "rollback")
	l, err = s.Claim(ctx, a.Bearer, ClaimRequest{AttemptID: token(t)})
	if err != nil || l == nil {
		t.Fatal("claim", err)
	}
	code, err := s.IssueEnrollment(ctx, "studio", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	advance(-time.Second)
	_, err = s.Sweep(ctx)
	expectErr(t, err, ErrClock)
	advance(2 * time.Second)
	got, err = s.Get(ctx, j.ID)
	if err != nil || got.State != StateNeedsReview || got.Reason != "clock_rollback" {
		t.Fatal("clock rollback not quarantined", err)
	}
	_, err = s.Enroll(ctx, EnrollmentRequest{Code: code, Label: "fixture"})
	expectErr(t, err, ErrUnauthorized)
	expired, err := s.IssueEnrollment(ctx, "studio", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	advance(time.Second)
	_, err = s.Enroll(ctx, EnrollmentRequest{Code: expired, Label: "fixture"})
	expectErr(t, err, ErrUnauthorized)
}

func TestConcurrentClaimsAndEnrollment(t *testing.T) {
	ctx := context.Background()
	s, path := openTest(t)
	second, err := Open(ctx, path, Config{LeaseTTL: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	code, err := s.IssueEnrollment(ctx, "studio", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	var enrollCount atomic.Int32
	errs := make(chan error, 16)
	for _, db := range []*Coordinator{s, second} {
		wg.Add(1)
		go func(db *Coordinator) {
			defer wg.Done()
			_, e := db.Enroll(ctx, EnrollmentRequest{Code: code, Label: "fixture"})
			if e == nil {
				enrollCount.Add(1)
			} else if !errors.Is(e, ErrUnauthorized) {
				errs <- e
			}
		}(db)
	}
	wg.Wait()
	if enrollCount.Load() != 1 {
		t.Fatalf("enrollment winners: %d", enrollCount.Load())
	}
	j := queued(t, s, "studio", "race")
	const count = 8
	devices := make([]Credentials, count)
	attempts := make([]ClaimRequest, count)
	for i := range devices {
		devices[i] = enrolled(t, s, "studio")
		attempts[i] = ClaimRequest{AttemptID: token(t)}
	}
	start := make(chan struct{})
	leases := make(chan *Lease, count)
	for i := range devices {
		db := s
		if i%2 == 1 {
			db = second
		}
		wg.Add(1)
		go func(db *Coordinator, d Credentials, a ClaimRequest) {
			defer wg.Done()
			<-start
			l, e := db.Claim(ctx, d.Bearer, a)
			if e != nil {
				errs <- e
				return
			}
			if l != nil {
				leases <- l
			}
		}(db, devices[i], attempts[i])
	}
	close(start)
	wg.Wait()
	close(leases)
	close(errs)
	for e := range errs {
		t.Fatal(e)
	}
	if len(leases) != 1 {
		t.Fatalf("lease winners: %d", len(leases))
	}
	l := <-leases
	if l.Job.ID != j.ID {
		t.Fatal("wrong job")
	}
	got, err := second.Get(ctx, j.ID)
	if err != nil || got.OwnerID != l.Job.OwnerID || got.State != StateLeased {
		t.Fatal("durable owner mismatch", err)
	}
}

func TestRestartOfflineExpiryAndHashedSecrets(t *testing.T) {
	ctx := context.Background()
	s, path := openTest(t)
	code, err := s.IssueEnrollment(ctx, "studio", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	a, err := s.Enroll(ctx, EnrollmentRequest{Code: code, Label: "fixture"})
	if err != nil {
		t.Fatal(err)
	}
	j := queued(t, s, "studio", "restart")
	req := ClaimRequest{AttemptID: token(t)}
	l, err := s.Claim(ctx, a.Bearer, req)
	if err != nil || l == nil {
		t.Fatal("claim", err)
	}
	// Verify actual persisted columns are digests, not merely redacted API fields.
	for _, check := range []struct{ query, raw string }{
		{"SELECT code_hash FROM enrollments", code},
		{"SELECT secret_hash FROM devices", a.Bearer},
		{"SELECT fence_hash FROM remote_jobs", l.Fence},
	} {
		var stored []byte
		if err = s.db.QueryRowContext(ctx, check.query).Scan(&stored); err != nil {
			t.Fatal(err)
		}
		digest := sha256.Sum256([]byte(check.raw))
		if !bytes.Equal(stored, digest[:]) {
			t.Fatal("digest mismatch")
		}
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s2, err := Open(ctx, path, Config{LeaseTTL: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	_, err = s2.Claim(ctx, a.Bearer, req)
	expectErr(t, err, ErrConflict)
	got, err := s2.Get(ctx, j.ID)
	if err != nil || got.State != StateLeased || got.OwnerID != a.Device.ID {
		t.Fatal("lease lost on restart", err)
	}
	if err = s2.Close(); err != nil {
		t.Fatal(err)
	}
	// Actual elapsed offline time, not a process-local fake clock.
	time.Sleep(time.Until(time.UnixMilli(l.Job.LeaseUntilMS)) + 100*time.Millisecond)
	s3, err := Open(ctx, path, Config{LeaseTTL: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer s3.Close()
	got, err = s3.Get(ctx, j.ID)
	if err != nil || got.State != StateNeedsReview || got.Reason != "lease_expired" {
		t.Fatal("offline lease not quarantined", err)
	}
	_, err = s3.Finish(ctx, a.Bearer, FinishRequest{JobID: j.ID, Fence: l.Fence, PayloadSHA256: l.Job.PayloadSHA256, State: StateSucceeded, Result: json.RawMessage(`{}`)})
	expectErr(t, err, ErrConflict)
	_, err = s3.Claim(ctx, a.Bearer, req)
	expectErr(t, err, ErrConflict)
	if err = s3.Close(); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{code, a.Bearer, l.Fence} {
		if bytes.Contains(raw, []byte(secret)) {
			t.Fatal("plaintext secret found")
		}
	}
}

func TestStrictHTTPAndClientLimits(t *testing.T) {
	s, _ := openTest(t)
	_, server := testClient(t, s)
	a := enrolled(t, s, "studio")
	client := server.Client()
	for _, tc := range []struct {
		name, method, path, body, auth, contentType, encoding string
		status                                                int
	}{
		{"wrong method", "GET", "claim", "{}", a.Bearer, "application/json", "", 405},
		{"query", "POST", "claim?x=1", "{}", a.Bearer, "application/json", "", 400},
		{"admin", "POST", "revoke", "{}", a.Bearer, "application/json", "", 404},
		{"missing bearer", "POST", "claim", "{}", "", "application/json", "", 401},
		{"unknown bearer", "POST", "claim", fmt.Sprintf(`{"attempt_id":%q}`, token(t)), token(t), "application/json", "", 401},
		{"unknown key", "POST", "claim", fmt.Sprintf(`{"attempt_id":%q,"scope":"other"}`, token(t)), a.Bearer, "application/json", "", 400},
		{"duplicate key", "POST", "claim", fmt.Sprintf(`{"attempt_id":%q,"attempt_id":%q}`, token(t), token(t)), a.Bearer, "application/json", "", 400},
		{"case alias", "POST", "claim", fmt.Sprintf(`{"Attempt_ID":%q}`, token(t)), a.Bearer, "application/json", "", 400},
		{"trailing JSON", "POST", "claim", "{}{}", a.Bearer, "application/json", "", 400},
		{"null", "POST", "claim", "null", a.Bearer, "application/json", "", 400},
		{"array", "POST", "claim", "[]", a.Bearer, "application/json", "", 400},
		{"wrong type", "POST", "claim", `{"attempt_id":42}`, a.Bearer, "application/json", "", 400},
		{"large", "POST", "claim", strings.Repeat(" ", maxBody+1), a.Bearer, "application/json", "", 413},
		{"text", "POST", "claim", "{}", a.Bearer, "text/plain", "", 415},
		{"compressed", "POST", "claim", "{}", a.Bearer, "application/json", "gzip", 415},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, err := http.NewRequest(tc.method, server.URL+ProtocolPrefix+tc.path, strings.NewReader(tc.body))
			if err != nil {
				t.Fatal(err)
			}
			if tc.auth != "" {
				r.Header.Set("Authorization", "Bearer "+tc.auth)
			}
			r.Header.Set("Content-Type", tc.contentType)
			if tc.encoding != "" {
				r.Header.Set("Content-Encoding", tc.encoding)
			}
			res, err := client.Do(r)
			if err != nil {
				t.Fatal(err)
			}
			defer res.Body.Close()
			body, _ := io.ReadAll(res.Body)
			if res.StatusCode != tc.status {
				t.Fatalf("status=%d want=%d body=%s", res.StatusCode, tc.status, body)
			}
			if res.Header.Get("Cache-Control") != "no-store" || bytes.Contains(body, []byte(a.Bearer)) {
				t.Fatal("unsafe response")
			}
		})
	}
	r := httptest.NewRequest(http.MethodPost, ProtocolPrefix+"enroll", strings.NewReader("{}"))
	r.Header.Set("X-Forwarded-Proto", "https")
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	if w.Code != http.StatusForbidden {
		t.Fatal("plaintext TLS bypass")
	}
	// Duplicate Authorization header is not accepted.
	r, err := http.NewRequest(http.MethodPost, server.URL+ProtocolPrefix+"claim", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	r.Header.Set("Content-Type", "application/json")
	r.Header.Add("Authorization", "Bearer "+a.Bearer)
	r.Header.Add("Authorization", "Bearer "+a.Bearer)
	res, err := client.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusUnauthorized {
		t.Fatal("duplicate auth accepted")
	}
	// No unsafe destination normalization or insecure URL is accepted.
	for _, origin := range []string{"http://localhost", "https://user:pass@localhost", "https://localhost/path", "https://localhost?x=1", "https://localhost#"} {
		_, err = NewClient(origin, nil)
		expectErr(t, err, ErrInvalid)
	}
	var followed atomic.Int32
	redirect := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redirected" {
			followed.Add(1)
			w.WriteHeader(http.StatusOK)
			return
		}
		http.Redirect(w, r, "/redirected", http.StatusTemporaryRedirect)
	}))
	defer redirect.Close()
	roots := x509.NewCertPool()
	roots.AddCert(redirect.Certificate())
	c, err := NewClient(redirect.URL, roots)
	if err != nil {
		t.Fatal(err)
	}
	defer c.CloseIdleConnections()
	_, err = c.Claim(context.Background(), a.Bearer, ClaimRequest{AttemptID: token(t)})
	expectErr(t, err, ErrUnavailable)
	if followed.Load() != 0 {
		t.Fatal("redirect followed")
	}
	large := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, strings.Repeat(" ", maxBody+1))
	}))
	defer large.Close()
	roots = x509.NewCertPool()
	roots.AddCert(large.Certificate())
	c2, err := NewClient(large.URL, roots)
	if err != nil {
		t.Fatal(err)
	}
	defer c2.CloseIdleConnections()
	_, err = c2.Claim(context.Background(), a.Bearer, ClaimRequest{AttemptID: token(t)})
	expectErr(t, err, ErrUnavailable)
}

func TestForeignDatabaseAndJSON(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "foreign.sqlite")
	db, err := sql.Open("sqlite", filepath.ToSlash(path))
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.ExecContext(ctx, "CREATE TABLE unrelated(id INTEGER PRIMARY KEY)")
	if err != nil {
		t.Fatal(err)
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	s, err := Open(ctx, path, Config{})
	if err == nil {
		_ = s.Close()
		t.Fatal("foreign db accepted")
	}
	db, err = sql.Open("sqlite", filepath.ToSlash(path))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var n int
	if err = db.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_master WHERE type='table'").Scan(&n); err != nil || n != 1 {
		t.Fatal("foreign db changed", err)
	}
	for _, raw := range []string{
		`{"x":{"a":1,"a":2}}`, `{"x":null} {}`, `[]`, `null`,
		`{"x":` + strings.Repeat("[", 34) + "0" + strings.Repeat("]", 34) + "}",
	} {
		if _, err = canonicalObject(json.RawMessage(raw)); !errors.Is(err, ErrInvalid) {
			t.Fatal("invalid JSON accepted", err)
		}
	}
	if _, err = canonicalObject(json.RawMessage(`{"x":[1,{"a":2}],"y":null}`)); err != nil {
		t.Fatal(err)
	}
}
