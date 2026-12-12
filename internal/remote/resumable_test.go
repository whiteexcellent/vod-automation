package remote

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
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

func resumableFixture(t *testing.T, limit int64) (*Coordinator, *ResumableArtifacts, string, ResumableArtifactConfig) {
	t.Helper()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "remote.sqlite")
	s, e := Open(ctx, path, resumableCoordinatorConfig())
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { _ = s.Close() })
	cfg := ResumableArtifactConfig{Directory: t.TempDir(), MaxFileBytes: limit, MaxTotalBytes: limit}
	r, e := OpenResumableArtifacts(ctx, s, cfg)
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { _ = r.Close() })
	return s, r, path, cfg
}

func resumableCoordinatorConfig() Config {
	return Config{LeaseTTL: time.Minute, AllowedKinds: []string{"media_download", "media_hls_download", "media_probe"}}
}

func resumableTLS(t *testing.T, s *Coordinator, r *ResumableArtifacts, wrap func(http.Handler) http.Handler) (*Client, *httptest.Server) {
	t.Helper()
	mux := http.NewServeMux()
	h := r.Handler()
	if wrap != nil {
		h = wrap(h)
	}
	mux.Handle(ResumableArtifactPrefix, h)
	mux.Handle(ProtocolPrefix, s.Handler())
	server := httptest.NewTLSServer(mux)
	t.Cleanup(server.Close)
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	c, e := NewClient(server.URL, roots)
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(c.CloseIdleConnections)
	return c, server
}

func resumableClaim(t *testing.T, s *Coordinator, r *ResumableArtifacts, c *Client, key string, authorize bool) (Credentials, ArtifactLease) {
	t.Helper()
	j := artifactJob(t, s, "studio", key, false)
	if authorize {
		if e := r.Authorize(context.Background(), j.ID); e != nil {
			t.Fatal(e)
		}
	}
	cred := enrolled(t, s, "studio")
	return cred, claimArtifact(t, c, cred, j)
}

func resumableAppendFixture(l ArtifactLease, offset int64, part []byte) ResumableArtifactAppendRequest {
	return ResumableArtifactAppendRequest{ArtifactLease: l, Offset: offset, Data: part, SHA256: digest(part)}
}

func TestResumableTLSLostAcknowledgementRestartAndPublish(t *testing.T) {
	ctx := context.Background()
	s, r, db, cfg := resumableFixture(t, 16<<20)
	var lost atomic.Bool
	c, server := resumableTLS(t, s, r, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if req.URL.Path == ProtocolPrefix+resumableAppend && lost.CompareAndSwap(false, true) {
				// The real TLS request reaches the receiver and commits, but
				// its HTTP acknowledgement never reaches the sender.
				rec := httptest.NewRecorder()
				next.ServeHTTP(rec, req)
				if rec.Code != http.StatusOK {
					t.Errorf("first append did not commit: %d %s", rec.Code, rec.Body.String())
				}
				conn, _, e := http.NewResponseController(w).Hijack()
				if e != nil {
					t.Errorf("hijack: %v", e)
					return
				}
				_ = conn.Close()
				return
			}
			next.ServeHTTP(w, req)
		})
	})
	cred, l := resumableClaim(t, s, r, c, "large-resume", true)
	data := make([]byte, 9*ResumableChunkBytes+123)
	for i := range data {
		data[i] = byte((i*17 + i/ResumableChunkBytes) % 251)
	}
	manifest := beginRequest(l, data)
	a, e := c.UploadResumableArtifact(ctx, cred.Bearer, manifest, bytes.NewReader(data))
	if !errors.Is(e, ErrUnavailable) || a.Received != 0 || !lost.Load() {
		t.Fatalf("lost acknowledgement: %+v %v", a, e)
	}
	// No automatic replay, and the legacy handler remains disabled.
	oldServer := httptest.NewTLSServer(s.Handler())
	resp, e := oldServer.Client().Post(oldServer.URL+ProtocolPrefix+resumableBegin, "application/json", strings.NewReader("{}"))
	if e != nil {
		t.Fatal(e)
	}
	_ = resp.Body.Close()
	oldServer.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatal("v2 exposed on default handler")
	}
	server.Close()
	c.CloseIdleConnections()
	if e = r.Close(); e != nil {
		t.Fatal(e)
	}
	if e = s.Close(); e != nil {
		t.Fatal(e)
	}
	s2, e := Open(ctx, db, resumableCoordinatorConfig())
	if e != nil {
		t.Fatal(e)
	}
	defer s2.Close()
	r2, e := OpenResumableArtifacts(ctx, s2, cfg)
	if e != nil {
		t.Fatal(e)
	}
	defer r2.Close()
	var mu sync.Mutex
	var offsets []string
	c2, _ := resumableTLS(t, s2, r2, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if req.URL.Path == ProtocolPrefix+resumableAppend {
				mu.Lock()
				offsets = append(offsets, req.Header.Get(resumableOffsetHeader))
				mu.Unlock()
			}
			next.ServeHTTP(w, req)
		})
	})
	a, e = c2.BeginResumableArtifact(ctx, cred.Bearer, manifest)
	if e != nil || a.Received != ResumableChunkBytes || a.PrefixProof != nextPrefixProof(emptyPrefixProof, 0, ResumableChunkBytes, digest(data[:ResumableChunkBytes])) {
		t.Fatalf("durable receipt: %+v %v", a, e)
	}
	// A different prefix cannot be silently skipped on resume.
	changed := bytes.Clone(data)
	changed[0] ^= 1
	_, e = c2.UploadResumableArtifact(ctx, cred.Bearer, manifest, bytes.NewReader(changed))
	expectErr(t, e, ErrConflict)
	a, e = c2.UploadResumableArtifact(ctx, cred.Bearer, manifest, bytes.NewReader(data))
	if e != nil || !a.Sealed || a.Received != int64(len(data)) || a.SHA256 != digest(data) {
		t.Fatalf("resume: %+v %v", a, e)
	}
	mu.Lock()
	if len(offsets) != 9 || offsets[0] != "1048576" || offsets[len(offsets)-1] != "9437184" {
		t.Errorf("acknowledged chunk retransmitted or missing: %v", offsets)
	}
	mu.Unlock()
	again, e := c2.SealResumableArtifact(ctx, cred.Bearer, l)
	if e != nil || again != a {
		t.Fatalf("idempotent seal: %+v %v", again, e)
	}
	var receipts int
	if e = s2.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM resumable_artifact_receipts WHERE job_id=?", l.JobID).Scan(&receipts); e != nil || receipts != 10 {
		t.Fatalf("receipts %d %v", receipts, e)
	}
	dest := t.TempDir()
	_, e = r2.Publish(ctx, "studio", l.JobID, dest)
	expectErr(t, e, ErrConflict)
	finishArtifactJob(t, c2, cred, l, StateSucceeded)
	_, e = r2.Publish(ctx, "other", l.JobID, dest)
	expectErr(t, e, ErrConflict)
	final := filepath.Join(dest, l.JobID+".artifact")
	if e = os.WriteFile(final, []byte("unrelated"), 0600); e != nil {
		t.Fatal(e)
	}
	_, e = r2.Publish(ctx, "studio", l.JobID, dest)
	expectErr(t, e, ErrConflict)
	got, e := os.ReadFile(final)
	if e != nil || string(got) != "unrelated" {
		t.Fatal("overwrote existing file", e)
	}
	if e = os.Remove(final); e != nil {
		t.Fatal(e)
	}
	published, e := r2.Publish(ctx, "studio", l.JobID, dest)
	if e != nil || published != a {
		t.Fatalf("publish: %+v %v", published, e)
	}
	got, e = os.ReadFile(final)
	if e != nil || !bytes.Equal(got, data) {
		t.Fatal("publication mismatch", e)
	}
	published, e = r2.Publish(ctx, "studio", l.JobID, dest)
	if e != nil || published != a {
		t.Fatalf("idempotent publish: %+v %v", published, e)
	}
}

func TestResumableUnacknowledgedDiskTailAndIntegrity(t *testing.T) {
	ctx := context.Background()
	s, r, _, cfg := resumableFixture(t, 4<<20)
	c, _ := resumableTLS(t, s, r, nil)
	cred, l := resumableClaim(t, s, r, c, "tail", true)
	data := bytes.Repeat([]byte{0x37}, 2*ResumableChunkBytes+7)
	manifest := beginRequest(l, data)
	a, e := c.BeginResumableArtifact(ctx, cred.Bearer, manifest)
	if e != nil || a.Received != 0 {
		t.Fatalf("begin: %+v %v", a, e)
	}
	first := resumableAppendFixture(l, 0, data[:ResumableChunkBytes])
	a, e = c.AppendResumableArtifact(ctx, cred.Bearer, first)
	if e != nil || a.Received != ResumableChunkBytes {
		t.Fatalf("first: %+v %v", a, e)
	}
	again, e := c.AppendResumableArtifact(ctx, cred.Bearer, first)
	if e != nil || again != a {
		t.Fatalf("duplicate: %+v %v", again, e)
	}
	stage := filepath.Join(cfg.Directory, resumableStage(l.JobID))
	f, e := os.OpenFile(stage, os.O_WRONLY, 0600)
	if e != nil {
		t.Fatal(e)
	}
	// Inject the exact failure window: disk has a partial next chunk but
	// SQLite never advanced the acknowledged offset.
	if _, e = f.WriteAt(data[ResumableChunkBytes:ResumableChunkBytes+113], ResumableChunkBytes); e != nil {
		t.Fatal(e)
	}
	if e = f.Sync(); e != nil {
		t.Fatal(e)
	}
	_ = f.Close()
	bad := bytes.Clone(data[ResumableChunkBytes : 2*ResumableChunkBytes])
	bad[0] ^= 1
	_, e = c.AppendResumableArtifact(ctx, cred.Bearer, resumableAppendFixture(l, ResumableChunkBytes, bad))
	expectErr(t, e, ErrConflict)
	_, e = c.SealResumableArtifact(ctx, cred.Bearer, l)
	expectErr(t, e, ErrConflict)
	a, e = c.UploadResumableArtifact(ctx, cred.Bearer, manifest, bytes.NewReader(data))
	if e != nil || !a.Sealed {
		t.Fatalf("tail recovery: %+v %v", a, e)
	}
	// Corrupt a durable receipt while leaving actual bytes untouched.
	if _, e = s.db.ExecContext(ctx, "UPDATE resumable_artifact_receipts SET sha256=? WHERE job_id=? AND offset=0", strings.Repeat("a", 64), l.JobID); e != nil {
		t.Fatal(e)
	}
	_, e = c.SealResumableArtifact(ctx, cred.Bearer, l)
	expectErr(t, e, ErrConflict)
	if _, e = s.db.ExecContext(ctx, "UPDATE resumable_artifact_receipts SET sha256=? WHERE job_id=? AND offset=0", first.SHA256, l.JobID); e != nil {
		t.Fatal(e)
	}
	f, e = os.OpenFile(stage, os.O_WRONLY, 0600)
	if e != nil {
		t.Fatal(e)
	}
	if _, e = f.WriteAt([]byte{0xff}, 0); e != nil {
		t.Fatal(e)
	}
	_ = f.Close()
	_, e = c.SealResumableArtifact(ctx, cred.Bearer, l)
	expectErr(t, e, ErrConflict)
	finishArtifactJob(t, c, cred, l, StateSucceeded)
	_, e = r.Publish(ctx, "studio", l.JobID, t.TempDir())
	expectErr(t, e, ErrConflict)
}

func TestResumableAuthorizationLimitsAndExpiry(t *testing.T) {
	ctx := context.Background()
	s, r, _, cfg := resumableFixture(t, 2<<20)
	advance := testClock(s)
	c, server := resumableTLS(t, s, r, nil)
	cred, l := resumableClaim(t, s, r, c, "unauthorized", false)
	data := bytes.Repeat([]byte{1}, ResumableChunkBytes+8)
	manifest := beginRequest(l, data)
	_, e := c.BeginResumableArtifact(ctx, cred.Bearer, manifest)
	expectErr(t, e, ErrConflict)
	expectErr(t, r.Authorize(ctx, l.JobID), ErrConflict)
	finishArtifactJob(t, c, cred, l, StateFailed)
	cred, l = resumableClaim(t, s, r, c, "authorized", true)
	manifest = beginRequest(l, data)
	other := enrolled(t, s, "studio")
	_, e = c.BeginResumableArtifact(ctx, other.Bearer, manifest)
	expectErr(t, e, ErrConflict)
	wrong := manifest
	wrong.Fence = token(t)
	_, e = c.BeginResumableArtifact(ctx, cred.Bearer, wrong)
	expectErr(t, e, ErrConflict)
	_, e = c.BeginResumableArtifact(ctx, token(t), manifest)
	expectErr(t, e, ErrUnauthorized)
	wrong = manifest
	wrong.Size = cfg.MaxFileBytes + 1
	_, e = c.BeginResumableArtifact(ctx, cred.Bearer, wrong)
	expectErr(t, e, ErrInvalid)
	a, e := c.BeginResumableArtifact(ctx, cred.Bearer, manifest)
	if e != nil || a.Received != 0 {
		t.Fatalf("begin: %+v %v", a, e)
	}
	wrong = manifest
	wrong.SHA256 = strings.Repeat("a", 64)
	_, e = c.BeginResumableArtifact(ctx, cred.Bearer, wrong)
	expectErr(t, e, ErrConflict)
	_, e = c.AppendResumableArtifact(ctx, cred.Bearer, resumableAppendFixture(l, ResumableChunkBytes, data[ResumableChunkBytes:]))
	expectErr(t, e, ErrConflict)
	invalid := resumableAppendFixture(l, 0, data[:ResumableChunkBytes])
	invalid.SHA256 = strings.Repeat("a", 64)
	_, e = c.AppendResumableArtifact(ctx, cred.Bearer, invalid)
	expectErr(t, e, ErrInvalid)
	// Actual raw request over TLS, bypassing the client's local size check.
	req, e := http.NewRequest(http.MethodPost, server.URL+ProtocolPrefix+resumableAppend, bytes.NewReader(make([]byte, ResumableChunkBytes+1)))
	if e != nil {
		t.Fatal(e)
	}
	req.Header.Set("Authorization", "Bearer "+cred.Bearer)
	req.Header.Set("Content-Type", "application/octet-stream")
	resp, e := server.Client().Do(req)
	if e != nil {
		t.Fatal(e)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversize response %d", resp.StatusCode)
	}
	plain := httptest.NewRecorder()
	r.Handler().ServeHTTP(plain, httptest.NewRequest(http.MethodPost, ResumableArtifactPrefix+"begin", strings.NewReader("{}")))
	if plain.Code != http.StatusForbidden {
		t.Fatal("plaintext request accepted")
	}
	// A different DB cannot adopt the private receiver directory, and
	// reopening with changed caps cannot silently expand reservations.
	otherDB, e := Open(ctx, filepath.Join(t.TempDir(), "other.sqlite"), resumableCoordinatorConfig())
	if e != nil {
		t.Fatal(e)
	}
	defer otherDB.Close()
	_, e = OpenResumableArtifacts(ctx, otherDB, cfg)
	expectErr(t, e, ErrUnavailable)
	wider := cfg
	wider.MaxTotalBytes *= 2
	_, e = OpenResumableArtifacts(ctx, s, wider)
	expectErr(t, e, ErrUnavailable)
	advance(2 * time.Minute)
	_, e = c.AppendResumableArtifact(ctx, cred.Bearer, resumableAppendFixture(l, 0, data[:ResumableChunkBytes]))
	expectErr(t, e, ErrConflict)
	// Expired work still reserves bytes; a new authorized job cannot
	// reserve more than the configured aggregate limit.
	nextCred, nextLease := resumableClaim(t, s, r, c, "capacity", true)
	_, e = c.BeginResumableArtifact(ctx, nextCred.Bearer, beginRequest(nextLease, data))
	expectErr(t, e, ErrConflict)
	var count int
	if e = s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM resumable_artifact_receipts").Scan(&count); e != nil || count != 0 {
		t.Fatalf("denied append wrote receipts: %d %v", count, e)
	}
	// Local-only queued permit is restricted to download kinds.
	j, e := s.Enqueue(ctx, "studio", "media_probe", "probe-v2", json.RawMessage("{}"))
	if e != nil {
		t.Fatal(e)
	}
	expectErr(t, r.Authorize(ctx, j.ID), ErrConflict)
}

func TestResumableLateLeaseLossAndWrongManifest(t *testing.T) {
	for _, stage := range []string{"append", "seal", "wrong_digest"} {
		t.Run(stage, func(t *testing.T) {
			ctx := context.Background()
			s, r, _, cfg := resumableFixture(t, 2<<20)
			c, _ := resumableTLS(t, s, r, nil)
			cred, l := resumableClaim(t, s, r, c, stage, true)
			data := []byte("small exact fixture")
			manifest := beginRequest(l, data)
			if stage == "wrong_digest" {
				manifest.SHA256 = strings.Repeat("a", 64)
			}
			if _, e := c.BeginResumableArtifact(ctx, cred.Bearer, manifest); e != nil {
				t.Fatal(e)
			}
			appendReq := resumableAppendFixture(l, 0, data)
			if stage != "append" {
				if _, e := c.AppendResumableArtifact(ctx, cred.Bearer, appendReq); e != nil {
					t.Fatal(e)
				}
			}
			if stage != "wrong_digest" {
				j, e := s.Get(ctx, l.JobID)
				if e != nil {
					t.Fatal(e)
				}
				before := time.UnixMilli(j.LeaseUntilMS - 100)
				after := time.UnixMilli(j.LeaseUntilMS + 100)
				var calls atomic.Int32
				// Append loses its lease after the file Sync but before
				// receipt commit. Seal loses its lease while hashing.
				s.now = func() time.Time {
					if calls.Add(1) <= 2 {
						return before
					}
					return after
				}
			}
			if stage == "append" {
				_, e := c.AppendResumableArtifact(ctx, cred.Bearer, appendReq)
				expectErr(t, e, ErrUnavailable)
				// The synchronized but unacknowledged tail is retained
				// within the reservation, never represented as progress.
				actual, e := os.ReadFile(filepath.Join(cfg.Directory, resumableStage(l.JobID)))
				if e != nil || !bytes.Equal(actual, data) {
					t.Fatalf("unacknowledged tail: %v", e)
				}
			} else {
				_, e := c.SealResumableArtifact(ctx, cred.Bearer, l)
				expectErr(t, e, ErrConflict)
			}
			var received int64
			var sealed, receipts int
			if e := s.db.QueryRowContext(ctx, "SELECT received,sealed FROM resumable_artifacts WHERE job_id=?", l.JobID).Scan(&received, &sealed); e != nil {
				t.Fatal(e)
			}
			if e := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM resumable_artifact_receipts WHERE job_id=?", l.JobID).Scan(&receipts); e != nil {
				t.Fatal(e)
			}
			if sealed != 0 || (stage == "append" && (received != 0 || receipts != 0)) || (stage != "append" && (received != int64(len(data)) || receipts != 1)) {
				t.Fatalf("unexpected durable state: received=%d sealed=%d receipts=%d", received, sealed, receipts)
			}
			if stage == "wrong_digest" {
				finishArtifactJob(t, c, cred, l, StateSucceeded)
			} else {
				j, e := s.Get(ctx, l.JobID)
				if e != nil || j.State != StateNeedsReview {
					t.Fatalf("expired job: %+v %v", j, e)
				}
				_, e = c.BeginResumableArtifact(ctx, cred.Bearer, manifest)
				expectErr(t, e, ErrConflict)
			}
			_, e := r.Publish(ctx, "studio", l.JobID, t.TempDir())
			expectErr(t, e, ErrConflict)
		})
	}
}
