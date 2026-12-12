package remote

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"testing"
)

func TestResumableOptInClaimAndExactFinishProof(t *testing.T) {
	ctx := context.Background()
	s, r, _, cfg := resumableFixture(t, 16<<20)
	limit := int64(2 * ResumableChunkBytes)
	raw := json.RawMessage(`{"url":"https://example.com/a.mp4","name":"a.mp4","authorized":true,"resumable":true,"resumable_max_bytes":2097152}`)
	_, err := s.Enqueue(ctx, "studio", "media_download", "forged", raw)
	expectErr(t, err, ErrInvalid)
	_, err = r.EnqueueAuthorized(ctx, "studio", "media_download", "mismatched", raw, limit-1)
	expectErr(t, err, ErrInvalid)
	j, err := r.EnqueueAuthorized(ctx, "studio", "media_download", "opt-in", raw, limit)
	if err != nil {
		t.Fatal(err)
	}
	cred := enrolled(t, s, "studio")
	if l, e := s.Claim(ctx, cred.Bearer, ClaimRequest{AttemptID: token(t)}); e != nil || l != nil {
		t.Fatalf("legacy claim consumed marked job: %+v %v", l, e)
	}
	if err = r.Close(); err != nil {
		t.Fatal(err)
	}
	if l, e := s.Claim(ctx, cred.Bearer, ClaimRequest{AttemptID: token(t), Resumable: true}); e != nil || l != nil {
		t.Fatalf("disabled receiver job consumed: %+v %v", l, e)
	}
	r, err = OpenResumableArtifacts(ctx, s, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	l, err := s.Claim(ctx, cred.Bearer, ClaimRequest{AttemptID: token(t), Resumable: true})
	if err != nil || l == nil || l.Job.ID != j.ID {
		t.Fatalf("opt-in claim failed: %+v %v", l, err)
	}
	al := ArtifactLease{JobID: j.ID, Fence: l.Fence, PayloadSHA256: l.Job.PayloadSHA256}
	data := bytes.Repeat([]byte("proof"), 3000)
	_, err = r.Begin(ctx, cred.Bearer, ArtifactBeginRequest{ArtifactLease: al, Size: limit + 1, SHA256: digest(data)})
	expectErr(t, err, ErrConflict)
	_, err = r.Begin(ctx, cred.Bearer, beginRequest(al, data))
	if err != nil {
		t.Fatal(err)
	}
	_, err = r.Append(ctx, cred.Bearer, resumableAppendFixture(al, 0, data))
	if err != nil {
		t.Fatal(err)
	}
	proof, err := r.Seal(ctx, cred.Bearer, al)
	if err != nil {
		t.Fatal(err)
	}
	bad := proof
	bad.PrefixProof = digest([]byte("different receipt"))
	result := ResumableJobResult{DeviceID: cred.Device.ID, LocalResult: bad, Location: "coordinator_sealed", State: StateSucceeded, PayloadSHA256: l.Job.PayloadSHA256}
	b, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.Finish(ctx, cred.Bearer, FinishRequest{JobID: j.ID, Fence: l.Fence, PayloadSHA256: l.Job.PayloadSHA256, State: StateSucceeded, Result: b})
	expectErr(t, err, ErrConflict)
	result.LocalResult = proof
	b, err = json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	if got, e := s.Finish(ctx, cred.Bearer, FinishRequest{JobID: j.ID, Fence: l.Fence, PayloadSHA256: l.Job.PayloadSHA256, State: StateSucceeded, Result: b}); e != nil || got.State != StateSucceeded {
		t.Fatalf("exact finish failed: %+v %v", got, e)
	}
}

func TestResumableStageRejectsUnavailablePhysicalReserve(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "remote.sqlite"), resumableCoordinatorConfig())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	dir := t.TempDir()
	r, err := OpenResumableArtifacts(ctx, s, ResumableArtifactConfig{Directory: dir, MaxFileBytes: 4 << 20, MaxTotalBytes: 4 << 20, MinFreeBytes: math.MaxInt64})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	j := artifactJob(t, s, "studio", "reserve", false)
	if err = r.Authorize(ctx, j.ID); err != nil {
		t.Fatal(err)
	}
	cred := enrolled(t, s, "studio")
	l, err := s.Claim(ctx, cred.Bearer, ClaimRequest{AttemptID: token(t)})
	if err != nil || l == nil {
		t.Fatalf("claim: %+v %v", l, err)
	}
	al := ArtifactLease{JobID: j.ID, Fence: l.Fence, PayloadSHA256: l.Job.PayloadSHA256}
	_, err = r.Begin(ctx, cred.Bearer, beginRequest(al, []byte("reserve proof")))
	expectErr(t, err, ErrUnavailable)
	var size int64
	if err = s.db.QueryRowContext(ctx, "SELECT size FROM resumable_artifacts WHERE job_id=?", j.ID).Scan(&size); err != nil || size != 0 {
		t.Fatalf("rejected reserve allocated manifest: %d %v", size, err)
	}
	if _, err = os.Lstat(filepath.Join(dir, resumableStage(j.ID))); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("rejected reserve created stage: %v", err)
	}
}
