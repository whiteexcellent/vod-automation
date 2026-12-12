package remote

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

type readCounter struct {
	reads int
}

func (r *readCounter) Read(p []byte) (int, error) {
	r.reads++
	return 0, io.EOF
}

func (r *readCounter) Close() error { return nil }

func TestTransferAdmissionSkipsRemoteDownloadsAndRejectsArtifactBodyBeforeRead(t *testing.T) {
	ctx := context.Background()
	s, receiver, _, _ := resumableFixture(t, 2<<20)
	download, err := s.Enqueue(ctx, "studio", "media_download", "admission-download", []byte(`{"url":"https://example.com/a.mp4","name":"a.mp4"}`))
	if err != nil {
		t.Fatal(err)
	}
	probe, err := s.Enqueue(ctx, "studio", "media_probe", "admission-probe", []byte(`{"asset_id":"local"}`))
	if err != nil {
		t.Fatal(err)
	}
	cred := enrolled(t, s, "studio")
	s.SetTransferAdmission(func(context.Context) error { return ErrConflict })
	if _, err = s.Enqueue(ctx, "studio", "media_download", "admission-denied", []byte(`{"url":"https://example.com/b.mp4"}`)); !errors.Is(err, ErrConflict) {
		t.Fatalf("remote download enqueue error=%v, want conflict", err)
	}
	claimed, err := s.Claim(ctx, cred.Bearer, ClaimRequest{AttemptID: token(t)})
	if err != nil || claimed == nil || claimed.Job.ID != probe.ID {
		t.Fatalf("probe claim=%+v err=%v", claimed, err)
	}
	if _, err = s.Finish(ctx, cred.Bearer, FinishRequest{JobID: probe.ID, Fence: claimed.Fence, PayloadSHA256: claimed.Job.PayloadSHA256, State: StateSucceeded, Result: []byte(`{"ok":true}`)}); err != nil {
		t.Fatal(err)
	}
	if next, e := s.Claim(ctx, cred.Bearer, ClaimRequest{AttemptID: token(t)}); e != nil || next != nil {
		t.Fatalf("download claimed under active policy: %+v err=%v", next, e)
	}
	queued, err := s.Get(ctx, download.ID)
	if err != nil || queued.State != StateQueued {
		t.Fatalf("denied download was mutated: %+v err=%v", queued, err)
	}

	body := &readCounter{}
	req := httptest.NewRequest(http.MethodPost, "https://coordinator.invalid"+ProtocolPrefix+resumableBegin, nil)
	req.TLS = &tls.ConnectionState{Version: tls.VersionTLS12}
	req.Header.Set("Authorization", "Bearer "+cred.Bearer)
	req.Header.Set("Content-Type", "application/json")
	req.ContentLength = 2
	req.Body = body
	response := httptest.NewRecorder()
	receiver.Handler().ServeHTTP(response, req)
	if response.Code != http.StatusConflict || body.reads != 0 {
		t.Fatalf("artifact body read under active policy: status=%d reads=%d body=%s", response.Code, body.reads, response.Body.String())
	}
}

var _ io.ReadCloser = (*readCounter)(nil)
