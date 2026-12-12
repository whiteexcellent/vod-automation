package remote

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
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

func artifactConfig() Config {
	return Config{LeaseTTL: time.Minute, AllowedKinds: []string{"media_probe", "media_download", "media_hls_download"}, Artifacts: &ArtifactConfig{MaxFileBytes: MaxArtifactBytes, MaxTotalBytes: MaxArtifactTotal}}
}

func openArtifactTest(t *testing.T, cfg Config) (*Coordinator, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "remote.sqlite")
	s, err := Open(context.Background(), path, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s, path
}

func artifactJob(t *testing.T, s *Coordinator, scope, key string, permit bool) Job {
	t.Helper()
	j, err := s.Enqueue(context.Background(), scope, "media_download", key, json.RawMessage(`{"url":"https://example.com/synthetic.mp4","name":"synthetic.mp4","authorized":true}`))
	if err != nil {
		t.Fatal(err)
	}
	if permit {
		if err = s.AuthorizeArtifact(context.Background(), j.ID); err != nil {
			t.Fatal(err)
		}
	}
	return j
}

func claimArtifact(t *testing.T, c *Client, cred Credentials, j Job) ArtifactLease {
	t.Helper()
	l, err := c.Claim(context.Background(), cred.Bearer, ClaimRequest{AttemptID: token(t)})
	if err != nil || l == nil || l.Job.ID != j.ID || l.Job.OwnerID != cred.Device.ID || l.Job.Scope != cred.Device.Scope {
		t.Fatalf("claim: %+v %v", l, err)
	}
	return ArtifactLease{JobID: j.ID, Fence: l.Fence, PayloadSHA256: l.Job.PayloadSHA256}
}

func digest(data []byte) string {
	h := sha256.Sum256(data)
	return hex.EncodeToString(h[:])
}

func beginRequest(l ArtifactLease, data []byte) ArtifactBeginRequest {
	return ArtifactBeginRequest{ArtifactLease: l, Size: int64(len(data)), SHA256: digest(data)}
}

func finishArtifactJob(t *testing.T, c *Client, cred Credentials, l ArtifactLease, state string) {
	t.Helper()
	_, err := c.Finish(context.Background(), cred.Bearer, FinishRequest{JobID: l.JobID, Fence: l.Fence, PayloadSHA256: l.PayloadSHA256, State: state, Result: json.RawMessage(`{"fixture":true}`)})
	if err != nil {
		t.Fatal(err)
	}
}

func TestArtifactTLSResumeSealAndAtomicPublication(t *testing.T) {
	ctx := context.Background()
	cfg := artifactConfig()
	s, path := openArtifactTest(t, cfg)
	client, server := testClient(t, s)
	cred := enrolled(t, s, "studio")
	sameScope := enrolled(t, s, "studio")
	otherScope := enrolled(t, s, "other")
	j := artifactJob(t, s, "studio", "transfer", true)
	if err := s.AuthorizeArtifact(ctx, j.ID); err != nil {
		t.Fatal("identical queued permit must be idempotent", err)
	}
	l := claimArtifact(t, client, cred, j)
	expectErr(t, s.AuthorizeArtifact(ctx, j.ID), ErrConflict)
	data := bytes.Repeat([]byte("synthetic media bytes; no real content\n"), 3000)
	if len(data) <= 2*ArtifactChunkBytes {
		t.Fatal("fixture too short")
	}
	req := beginRequest(l, data)
	for _, outsider := range []Credentials{sameScope, otherScope} {
		_, err := client.BeginArtifact(ctx, outsider.Bearer, req)
		expectErr(t, err, ErrConflict)
	}
	wrong := req
	wrong.Fence = token(t)
	_, err := client.BeginArtifact(ctx, cred.Bearer, wrong)
	expectErr(t, err, ErrConflict)
	_, err = client.BeginArtifact(ctx, token(t), req)
	expectErr(t, err, ErrUnauthorized)
	status, err := client.BeginArtifact(ctx, cred.Bearer, req)
	if err != nil || status.Received != 0 || status.Sealed || status.Scope != "studio" || status.DeviceID != cred.Device.ID || status.JobID != j.ID {
		t.Fatalf("begin: %+v %v", status, err)
	}
	changed := req
	changed.SHA256 = strings.Repeat("a", 64)
	_, err = client.BeginArtifact(ctx, cred.Bearer, changed)
	expectErr(t, err, ErrConflict)
	_, err = client.ReadArtifactChunk(ctx, cred.Bearer, ArtifactReadRequest{ArtifactLease: l})
	expectErr(t, err, ErrConflict)
	_, err = client.SealArtifact(ctx, cred.Bearer, l)
	expectErr(t, err, ErrConflict)
	_, err = client.AppendArtifact(ctx, cred.Bearer, ArtifactAppendRequest{ArtifactLease: l, Offset: ArtifactChunkBytes, Data: data[ArtifactChunkBytes : 2*ArtifactChunkBytes]})
	expectErr(t, err, ErrConflict)
	first := ArtifactAppendRequest{ArtifactLease: l, Data: data[:ArtifactChunkBytes]}
	status, err = client.AppendArtifact(ctx, cred.Bearer, first)
	if err != nil || status.Received != ArtifactChunkBytes {
		t.Fatalf("append: %+v %v", status, err)
	}
	status, err = client.AppendArtifact(ctx, cred.Bearer, first)
	if err != nil || status.Received != ArtifactChunkBytes {
		t.Fatalf("exact replay: %+v %v", status, err)
	}
	conflicting := first
	conflicting.Data = bytes.Clone(first.Data)
	conflicting.Data[0] ^= 1
	_, err = client.AppendArtifact(ctx, cred.Bearer, conflicting)
	expectErr(t, err, ErrConflict)
	// Simulate process restart while the SAME durable lease remains valid.
	// No new claim is made and no expired lease is resurrected.
	server.Close()
	client.CloseIdleConnections()
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s2, err := Open(ctx, path, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	c2, _ := testClient(t, s2)
	status, err = c2.BeginArtifact(ctx, cred.Bearer, req)
	if err != nil || status.Received != ArtifactChunkBytes {
		t.Fatalf("durable resume: %+v %v", status, err)
	}
	for off := status.Received; off < int64(len(data)); {
		end := min(int64(len(data)), off+ArtifactChunkBytes)
		status, err = c2.AppendArtifact(ctx, cred.Bearer, ArtifactAppendRequest{ArtifactLease: l, Offset: off, Data: data[off:end]})
		if err != nil || status.Received != end {
			t.Fatalf("append at %d: %+v %v", off, status, err)
		}
		off = end
	}
	sealed, err := c2.SealArtifact(ctx, cred.Bearer, l)
	if err != nil || !sealed.Sealed || sealed.Received != int64(len(data)) || sealed.SHA256 != digest(data) {
		t.Fatalf("seal: %+v %v", sealed, err)
	}
	if replay, err := c2.SealArtifact(ctx, cred.Bearer, l); err != nil || replay != sealed {
		t.Fatalf("seal replay: %+v %v", replay, err)
	}
	var readback bytes.Buffer
	for off := int64(0); off < sealed.Size; {
		chunk, err := c2.ReadArtifactChunk(ctx, cred.Bearer, ArtifactReadRequest{ArtifactLease: l, Offset: off})
		if err != nil || chunk.Status != sealed || chunk.Offset != off {
			t.Fatalf("read at %d: %+v %v", off, chunk.Status, err)
		}
		readback.Write(chunk.Data)
		off += int64(len(chunk.Data))
	}
	if !bytes.Equal(readback.Bytes(), data) {
		t.Fatal("readback mismatch")
	}
	_, err = c2.ReadArtifactChunk(ctx, sameScope.Bearer, ArtifactReadRequest{ArtifactLease: l})
	expectErr(t, err, ErrConflict)
	_, err = s2.PublishedArtifact(ctx, "studio", j.ID)
	expectErr(t, err, ErrConflict)
	dir := t.TempDir()
	_, err = s2.PublishArtifact(ctx, "studio", j.ID, dir)
	expectErr(t, err, ErrConflict)
	assertEmptyDir(t, dir)
	finishArtifactJob(t, c2, cred, l, StateSucceeded)
	_, err = c2.ReadArtifactChunk(ctx, cred.Bearer, ArtifactReadRequest{ArtifactLease: l})
	expectErr(t, err, ErrConflict)
	_, err = s2.PublishedArtifact(ctx, "other", j.ID)
	expectErr(t, err, ErrConflict)
	got, err := s2.PublishArtifact(ctx, "studio", j.ID, dir)
	if err != nil || got != sealed {
		t.Fatalf("publish: %+v %v", got, err)
	}
	file := filepath.Join(dir, j.ID+".artifact")
	actual, err := os.ReadFile(file)
	if err != nil || !bytes.Equal(actual, data) {
		t.Fatalf("published content: %v", err)
	}
	if _, err = s2.PublishArtifact(ctx, "studio", j.ID, dir); err == nil {
		t.Fatal("existing artifact overwritten")
	}
	actual, err = os.ReadFile(file)
	if err != nil || !bytes.Equal(actual, data) {
		t.Fatal("failed replay damaged original file", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 || entries[0].Name() != j.ID+".artifact" {
		t.Fatalf("temporary file leaked: %+v %v", entries, err)
	}
}

func assertEmptyDir(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 0 {
		t.Fatalf("unexpected file publication: %+v %v", entries, err)
	}
}

func TestArtifactExplicitOptInAndUnchangedJobSemantics(t *testing.T) {
	ctx := context.Background()
	for _, enabled := range []bool{false, true} {
		t.Run(fmt.Sprint(enabled), func(t *testing.T) {
			cfg := artifactConfig()
			if !enabled {
				cfg.Artifacts = nil
			}
			s, _ := openArtifactTest(t, cfg)
			c, server := testClient(t, s)
			cred := enrolled(t, s, "studio")
			j := artifactJob(t, s, "studio", "no-permission", false)
			l := claimArtifact(t, c, cred, j)
			_, err := c.BeginArtifact(ctx, cred.Bearer, beginRequest(l, []byte("fixture")))
			if enabled {
				expectErr(t, err, ErrConflict)
			} else {
				expectErr(t, err, ErrNotFound)
				expectErr(t, s.AuthorizeArtifact(ctx, j.ID), ErrNotFound)
				var count int
				if err = s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM sqlite_master WHERE name LIKE 'remote_artifact%'").Scan(&count); err != nil || count != 0 {
					t.Fatalf("disabled schema modified: %d %v", count, err)
				}
			}
			finishArtifactJob(t, c, cred, l, StateSucceeded)
			if got, err := s.Get(ctx, j.ID); err != nil || got.State != StateSucceeded {
				t.Fatalf("ordinary job semantics changed: %+v %v", got, err)
			}
			probe := queued(t, s, "studio", "probe")
			if enabled {
				expectErr(t, s.AuthorizeArtifact(ctx, probe.ID), ErrConflict)
			}
			// A wire caller cannot grant its own transfer permission.
			req, _ := http.NewRequest(http.MethodPost, server.URL+ProtocolPrefix+"artifact/authorize", strings.NewReader(`{}`))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer "+cred.Bearer)
			res, err := server.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			res.Body.Close()
			if res.StatusCode != 404 {
				t.Fatalf("wire permit status %d", res.StatusCode)
			}
		})
	}
	for _, limits := range []ArtifactConfig{{}, {MaxFileBytes: MaxArtifactBytes + 1, MaxTotalBytes: MaxArtifactTotal}, {MaxFileBytes: 10, MaxTotalBytes: 9}, {MaxFileBytes: 10, MaxTotalBytes: MaxArtifactTotal + 1}} {
		path := filepath.Join(t.TempDir(), "invalid.sqlite")
		_, err := Open(ctx, path, Config{Artifacts: &limits})
		expectErr(t, err, ErrInvalid)
		if _, err = os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("invalid limits created database: %v", err)
		}
	}
}

func TestArtifactWrongHashAndQuotaDoNotPublishOrReset(t *testing.T) {
	ctx := context.Background()
	cfg := artifactConfig()
	cfg.Artifacts = &ArtifactConfig{MaxFileBytes: 10, MaxTotalBytes: 12}
	s, _ := openArtifactTest(t, cfg)
	c, _ := testClient(t, s)
	cred := enrolled(t, s, "studio")
	j := artifactJob(t, s, "studio", "wrong-hash", true)
	l := claimArtifact(t, c, cred, j)
	req := beginRequest(l, []byte("1234567890"))
	if _, err := c.BeginArtifact(ctx, cred.Bearer, req); err != nil {
		t.Fatal(err)
	}
	_, err := c.AppendArtifact(ctx, cred.Bearer, ArtifactAppendRequest{ArtifactLease: l, Data: []byte("short")})
	expectErr(t, err, ErrConflict)
	if _, err = c.AppendArtifact(ctx, cred.Bearer, ArtifactAppendRequest{ArtifactLease: l, Data: []byte("abcdefghij")}); err != nil {
		t.Fatal(err)
	}
	_, err = c.SealArtifact(ctx, cred.Bearer, l)
	expectErr(t, err, ErrConflict)
	status, err := c.BeginArtifact(ctx, cred.Bearer, req)
	if err != nil || status.Sealed || status.Received != 10 {
		t.Fatalf("bad digest changed state: %+v %v", status, err)
	}
	finishArtifactJob(t, c, cred, l, StateSucceeded)
	_, err = s.PublishedArtifact(ctx, "studio", j.ID)
	expectErr(t, err, ErrConflict)
	dir := t.TempDir()
	_, err = s.PublishArtifact(ctx, "studio", j.ID, dir)
	expectErr(t, err, ErrConflict)
	assertEmptyDir(t, dir)
	// Even a failed/abandoned manifest consumes its reservation. A second
	// scope cannot escape the global logical quota or reset an existing one.
	other := enrolled(t, s, "other")
	j2 := artifactJob(t, s, "other", "quota", true)
	l2 := claimArtifact(t, c, other, j2)
	_, err = c.BeginArtifact(ctx, other.Bearer, beginRequest(l2, []byte("123")))
	expectErr(t, err, ErrConflict)
	status, err = c.BeginArtifact(ctx, other.Bearer, beginRequest(l2, []byte("12")))
	if err != nil || status.Size != 2 {
		t.Fatalf("quota exact remainder: %+v %v", status, err)
	}
	var reserved int64
	if err = s.db.QueryRowContext(ctx, "SELECT SUM(size) FROM remote_artifacts").Scan(&reserved); err != nil || reserved != 12 {
		t.Fatalf("reservation total %d %v", reserved, err)
	}
}

func TestArtifactRevocationCancelAndExpiryFailClosed(t *testing.T) {
	for _, reason := range []string{"cancel", "revoke", "expire", "clock_rollback", "failed_finish"} {
		t.Run(reason, func(t *testing.T) {
			ctx := context.Background()
			s, _ := openArtifactTest(t, artifactConfig())
			advance := testClock(s)
			c, _ := testClient(t, s)
			cred := enrolled(t, s, "studio")
			j := artifactJob(t, s, "studio", reason, true)
			l := claimArtifact(t, c, cred, j)
			data := []byte("synthetic")
			req := beginRequest(l, data)
			if _, err := c.BeginArtifact(ctx, cred.Bearer, req); err != nil {
				t.Fatal(err)
			}
			appendReq := ArtifactAppendRequest{ArtifactLease: l, Data: data}
			if _, err := c.AppendArtifact(ctx, cred.Bearer, appendReq); err != nil {
				t.Fatal(err)
			}
			if _, err := c.SealArtifact(ctx, cred.Bearer, l); err != nil {
				t.Fatal(err)
			}
			want := ErrConflict
			switch reason {
			case "cancel":
				if _, err := s.Cancel(ctx, j.ID); err != nil {
					t.Fatal(err)
				}
			case "revoke":
				if err := s.Revoke(ctx, cred.Device.ID); err != nil {
					t.Fatal(err)
				}
				want = ErrUnauthorized
			case "expire":
				advance(time.Minute + time.Second)
			case "clock_rollback":
				advance(-time.Second)
				want = ErrClock
			case "failed_finish":
				finishArtifactJob(t, c, cred, l, StateFailed)
			}
			_, err := c.BeginArtifact(ctx, cred.Bearer, req)
			expectErr(t, err, want)
			_, err = c.AppendArtifact(ctx, cred.Bearer, appendReq)
			expectErr(t, err, want)
			_, err = c.SealArtifact(ctx, cred.Bearer, l)
			expectErr(t, err, want)
			_, err = c.ReadArtifactChunk(ctx, cred.Bearer, ArtifactReadRequest{ArtifactLease: l})
			expectErr(t, err, want)
			if reason == "clock_rollback" {
				advance(2 * time.Second)
			}
			dir := t.TempDir()
			_, err = s.PublishArtifact(ctx, "studio", j.ID, dir)
			expectErr(t, err, ErrConflict)
			assertEmptyDir(t, dir)
		})
	}
}

func TestArtifactWireStrictnessAndCorruptStorage(t *testing.T) {
	ctx := context.Background()
	s, _ := openArtifactTest(t, artifactConfig())
	c, server := testClient(t, s)
	cred := enrolled(t, s, "studio")
	j := artifactJob(t, s, "studio", "strict", true)
	l := claimArtifact(t, c, cred, j)
	data := []byte("fixture")
	if _, err := c.BeginArtifact(ctx, cred.Bearer, beginRequest(l, data)); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		path, body string
		status     int
	}{
		{artifactAppendRoute, fmt.Sprintf(`{"job_id":%q,"fence":%q,"data":"Zml4dHVyZQ=="}`, l.JobID, l.Fence), 400},
		{artifactAppendRoute, fmt.Sprintf(`{"job_id":%q,"fence":%q,"offset":null,"data":"Zml4dHVyZQ=="}`, l.JobID, l.Fence), 400},
		{artifactAppendRoute, fmt.Sprintf(`{"job_id":%q,"fence":%q,"offset":0,"offset":0,"data":"Zml4dHVyZQ=="}`, l.JobID, l.Fence), 400},
		{artifactAppendRoute, fmt.Sprintf(`{"job_id":%q,"fence":%q,"offset":0,"data":"Zml4dHVyZQ==","path":"../escape"}`, l.JobID, l.Fence), 400},
		{artifactAppendRoute, fmt.Sprintf(`{"job_id":%q,"fence":%q,"offset":0,"data":"not base64"}`, l.JobID, l.Fence), 400},
		{artifactAppendRoute, fmt.Sprintf(`{"job_id":%q,"fence":%q,"offset":0,"data":[102,105,120,116,117,114,101]}`, l.JobID, l.Fence), 400},
		{artifactAppendRoute, strings.Repeat(" ", maxBody+1), 413},
		{artifactReadRoute + "?fence=" + l.Fence, `{}`, 400},
		{"artifact/../finish", `{}`, 404},
	} {
		r, err := http.NewRequest(http.MethodPost, server.URL+ProtocolPrefix+tc.path, strings.NewReader(tc.body))
		if err != nil {
			t.Fatal(err)
		}
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Authorization", "Bearer "+cred.Bearer)
		res, err := server.Client().Do(r)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(res.Body)
		res.Body.Close()
		if res.StatusCode != tc.status || bytes.Contains(body, []byte(cred.Bearer)) || bytes.Contains(body, []byte(l.Fence)) {
			t.Fatalf("wire status=%d expected=%d body=%s", res.StatusCode, tc.status, body)
		}
	}
	plain := httptest.NewRequest(http.MethodPost, ProtocolPrefix+artifactAppendRoute, strings.NewReader(`{}`))
	plain.Header.Set("X-Forwarded-Proto", "https")
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, plain)
	if w.Code != 403 {
		t.Fatal("TLS bypass")
	}
	if _, err := c.AppendArtifact(ctx, cred.Bearer, ArtifactAppendRequest{ArtifactLease: l, Data: data}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.SealArtifact(ctx, cred.Bearer, l); err != nil {
		t.Fatal(err)
	}
	finishArtifactJob(t, c, cred, l, StateSucceeded)
	// Simulate local disk/database corruption, not a remotely accessible path.
	if _, err := s.db.ExecContext(ctx, "UPDATE remote_artifact_chunks SET data=? WHERE job_id=? AND offset=0", []byte("corrupt"), j.ID); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	_, err := s.PublishArtifact(ctx, "studio", j.ID, dir)
	expectErr(t, err, ErrConflict)
	assertEmptyDir(t, dir)
	// Both manifest scope and exact device/fence are checked in the local join.
	if _, err = s.db.ExecContext(ctx, "UPDATE remote_artifacts SET fence_hash=? WHERE job_id=?", hashToken(token(t)), j.ID); err != nil {
		t.Fatal(err)
	}
	_, err = s.PublishedArtifact(ctx, "studio", j.ID)
	expectErr(t, err, ErrConflict)
}

func TestArtifactSchemaUpgradeKeepsOriginalJobs(t *testing.T) {
	ctx := context.Background()
	s, path := openArtifactTest(t, Config{AllowedKinds: []string{"media_download"}})
	j := artifactJob(t, s, "studio", "old", false)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s2, err := Open(ctx, path, artifactConfig())
	if err != nil {
		t.Fatal(err)
	}
	if got, err := s2.Get(ctx, j.ID); err != nil || got.State != StateQueued || got.ID != j.ID {
		t.Fatalf("old job lost: %+v %v", got, err)
	}
	if err = s2.AuthorizeArtifact(ctx, j.ID); err != nil {
		t.Fatal(err)
	}
	if err = s2.Close(); err != nil {
		t.Fatal(err)
	}
	s3, err := Open(ctx, path, Config{AllowedKinds: []string{"media_download"}})
	if err != nil {
		t.Fatal(err)
	}
	defer s3.Close()
	if _, err = s3.PublishedArtifact(ctx, "studio", j.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("disabled artifact read: %v", err)
	}
	var count int
	if err = s3.db.QueryRowContext(ctx, "SELECT count(*) FROM remote_artifacts WHERE job_id=?", j.ID).Scan(&count); err != nil || count != 1 {
		t.Fatalf("disable destroyed durable permission: %d %v", count, err)
	}
	var version int
	if err = s3.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil || version != 1 {
		t.Fatalf("base schema changed: %d %v", version, err)
	}
}

func TestArtifactLateLeaseLossRollsBackMutation(t *testing.T) {
	for _, stage := range []string{"begin", "append", "seal"} {
		t.Run(stage, func(t *testing.T) {
			ctx := context.Background()
			s, _ := openArtifactTest(t, artifactConfig())
			c, _ := testClient(t, s)
			cred := enrolled(t, s, "studio")
			j := artifactJob(t, s, "studio", stage, true)
			l := claimArtifact(t, c, cred, j)
			data := []byte("synthetic")
			req := beginRequest(l, data)
			appendReq := ArtifactAppendRequest{ArtifactLease: l, Data: data}
			if stage != "begin" {
				if _, err := c.BeginArtifact(ctx, cred.Bearer, req); err != nil {
					t.Fatal(err)
				}
			}
			if stage == "seal" {
				if _, err := c.AppendArtifact(ctx, cred.Bearer, appendReq); err != nil {
					t.Fatal(err)
				}
			}
			leased, err := s.Get(ctx, j.ID)
			if err != nil {
				t.Fatal(err)
			}
			before := time.UnixMilli(leased.LeaseUntilMS - 100)
			after := time.UnixMilli(leased.LeaseUntilMS + 100)
			var calls atomic.Int32
			s.now = func() time.Time {
				// Transaction clock and pre-write check are live; the final
				// pre-commit check observes expiry after staging writes.
				if calls.Add(1) <= 2 {
					return before
				}
				return after
			}
			switch stage {
			case "begin":
				_, err = c.BeginArtifact(ctx, cred.Bearer, req)
			case "append":
				_, err = c.AppendArtifact(ctx, cred.Bearer, appendReq)
			case "seal":
				_, err = c.SealArtifact(ctx, cred.Bearer, l)
			}
			expectErr(t, err, ErrUnavailable)
			var size, received int64
			var sealed, chunks int
			if err = s.db.QueryRowContext(ctx, "SELECT size,received,sealed FROM remote_artifacts WHERE job_id=?", j.ID).Scan(&size, &received, &sealed); err != nil {
				t.Fatal(err)
			}
			if err = s.db.QueryRowContext(ctx, "SELECT count(*) FROM remote_artifact_chunks WHERE job_id=?", j.ID).Scan(&chunks); err != nil {
				t.Fatal(err)
			}
			if sealed != 0 || (stage == "begin" && (size != 0 || received != 0 || chunks != 0)) || (stage == "append" && (size != int64(len(data)) || received != 0 || chunks != 0)) || (stage == "seal" && (size != int64(len(data)) || received != size || chunks != 1)) {
				t.Fatalf("late %s mutation persisted: size=%d received=%d sealed=%d chunks=%d", stage, size, received, sealed, chunks)
			}
			got, err := s.Get(ctx, j.ID)
			if err != nil || got.State != StateNeedsReview || got.Reason != "lease_expired" {
				t.Fatalf("expired job: %+v %v", got, err)
			}
		})
	}
}

func TestArtifactConcurrentReservationsAcrossHandles(t *testing.T) {
	ctx := context.Background()
	cfg := artifactConfig()
	cfg.Artifacts = &ArtifactConfig{MaxFileBytes: 8, MaxTotalBytes: 10}
	s, path := openArtifactTest(t, cfg)
	s2, err := Open(ctx, path, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	c1, _ := testClient(t, s)
	c2, _ := testClient(t, s2)
	a := enrolled(t, s, "scope-a")
	b := enrolled(t, s2, "scope-b")
	j1 := artifactJob(t, s, "scope-a", "quota-one", true)
	j2 := artifactJob(t, s2, "scope-b", "quota-two", true)
	l1 := claimArtifact(t, c1, a, j1)
	l2 := claimArtifact(t, c2, b, j2)
	gate := make(chan struct{})
	results := make(chan error, 2)
	var wg sync.WaitGroup
	for _, item := range []struct {
		c    *Client
		cred Credentials
		l    ArtifactLease
	}{{c1, a, l1}, {c2, b, l2}} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-gate
			_, e := item.c.BeginArtifact(ctx, item.cred.Bearer, beginRequest(item.l, []byte("12345678")))
			results <- e
		}()
	}
	close(gate)
	wg.Wait()
	close(results)
	var success, conflict int
	for err := range results {
		if err == nil {
			success++
		} else if errors.Is(err, ErrConflict) {
			conflict++
		} else {
			t.Fatal(err)
		}
	}
	if success != 1 || conflict != 1 {
		t.Fatalf("quota race accepted %d, conflicted %d", success, conflict)
	}
	var reserved int64
	if err = s.db.QueryRowContext(ctx, "SELECT SUM(size) FROM remote_artifacts").Scan(&reserved); err != nil || reserved != 8 {
		t.Fatalf("quota exceeded: %d %v", reserved, err)
	}
}
