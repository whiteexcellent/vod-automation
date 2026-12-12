package youtube

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/resource"
	"github.com/whiteexcellent/vod-automation/internal/transferbudget"
)

type uploadMeter struct {
	t              *testing.T
	now            time.Time
	limit, actual  int64
	pending        map[string]int64
	seen           map[string]bool
	failSettlement bool
}

func newUploadMeter(t *testing.T, limit int64) *uploadMeter {
	return &uploadMeter{t: t, now: time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC), limit: limit, pending: map[string]int64{}, seen: map[string]bool{}}
}

func (m *uploadMeter) hooks() *transferbudget.Hooks {
	return &transferbudget.Hooks{
		Clock: func() time.Time { return m.now },
		Reserve: func(ctx context.Context, req transferbudget.Request) (transferbudget.Grant, error) {
			if ctx.Err() != nil || req.Direction != resource.Upload || len(req.OperationID) != 32 || m.seen[req.OperationID] || req.Bytes <= 0 || req.Bytes > resource.MaxTransferChunkBytes {
				m.t.Fatal("invalid reservation", req)
			}
			m.seen[req.OperationID] = true
			available := m.limit - m.actual
			for _, n := range m.pending {
				available -= n
			}
			if available <= 0 {
				return transferbudget.Grant{}, nil
			}
			n := min(available, req.Bytes)
			m.pending[req.OperationID] = n
			return transferbudget.Grant{OperationID: req.OperationID, Allowed: true, Bytes: n, NotAfter: m.now.Add(time.Minute)}, nil
		},
		Settle: func(ctx context.Context, id string, n int64) error {
			if ctx.Err() != nil || n < 0 || m.pending[id] == 0 || n > m.pending[id] {
				m.t.Fatal("invalid settlement", id, n)
			}
			if m.failSettlement {
				return errors.New("uncertain settlement")
			}
			m.actual += n
			delete(m.pending, id)
			return nil
		},
	}
}

func TestAccountingUploadPartialACKRetryAndTerminalReplay(t *testing.T) {
	ctx := context.Background()
	path, data := fixture(t, int(2*ChunkAlignment+17))
	store := &memoryStore{data: map[string]Checkpoint{}}
	m := newUploadMeter(t, int64(len(data))+ChunkAlignment)
	var server *httptest.Server
	offset, posts, puts, probes := 0, 0, 0, 0
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			posts++
			w.Header().Set("Location", server.URL+"/upload/youtube/v3/videos?upload_id=accounting")
			w.WriteHeader(http.StatusOK)
			return
		}
		if r.ContentLength == 0 {
			probes++
			ack(w, offset)
			return
		}
		puts++
		chunk := verifyChunk(t, r, data, offset)
		if puts == 2 {
			offset += len(chunk) / 2
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		offset += len(chunk)
		if offset == len(data) {
			completion(w, "private")
			return
		}
		ack(w, offset)
	}))
	defer server.Close()
	req := UploadRequest{Key: "job", Path: path, Metadata: Metadata{Title: "Test"}, Accounting: m.hooks()}
	c := testClient(t, server, -1)
	_, err := c.Upload(ctx, req, store)
	if !errors.Is(err, ErrRetryExhausted) || m.actual != 2*ChunkAlignment || store.data["job"].Offset != ChunkAlignment {
		t.Fatal("first attempt", err, m.actual, store.data["job"].Offset)
	}
	v, err := c.Upload(ctx, req, store)
	if err != nil || v.ID != "video-test" || m.actual != int64(len(data))+ChunkAlignment/2 || posts != 1 || puts != 3 || probes != 1 || len(m.pending) != 0 {
		t.Fatal("resume", err, v.ID, m.actual, posts, puts, probes, m.pending)
	}
	n := len(m.seen)
	v, err = c.Upload(ctx, req, store)
	if err != nil || v.ID != "video-test" || len(m.seen) != n || posts != 1 || puts != 3 || probes != 1 {
		t.Fatal("replay", err, v.ID, posts, puts, probes)
	}
}

func TestAccountingUploadTooSmallGrantAndUncertainFinalSettlement(t *testing.T) {
	path, data := fixture(t, int(ChunkAlignment+17))
	store := &memoryStore{data: map[string]Checkpoint{}}
	m := newUploadMeter(t, ChunkAlignment-1)
	var server *httptest.Server
	offset, posts, puts, probes := 0, 0, 0, 0
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			posts++
			w.Header().Set("Location", server.URL+"/upload/youtube/v3/videos?upload_id=accounting")
			w.WriteHeader(http.StatusOK)
			return
		}
		if r.ContentLength == 0 {
			probes++
			ack(w, offset)
			return
		}
		puts++
		offset += len(verifyChunk(t, r, data, offset))
		if offset == len(data) {
			completion(w, "private")
			return
		}
		ack(w, offset)
	}))
	defer server.Close()
	req := UploadRequest{Key: "job", Path: path, Metadata: Metadata{Title: "Test"}, Accounting: m.hooks()}
	c := testClient(t, server, -1)
	_, err := c.Upload(context.Background(), req, store)
	if !errors.Is(err, transferbudget.ErrDenied) || posts != 1 || puts != 0 || m.actual != 0 || len(m.pending) != 0 || store.data["job"].SessionURL == "" {
		t.Fatal("tiny grant", err, posts, puts, m.actual, m.pending)
	}
	m.limit = ChunkAlignment
	_, err = c.Upload(context.Background(), req, store)
	if !errors.Is(err, transferbudget.ErrDenied) || puts != 1 || m.actual != ChunkAlignment || store.data["job"].Offset != ChunkAlignment || posts != 1 || probes != 1 {
		t.Fatal("partial", err, puts, m.actual, posts, probes)
	}
	m.limit = int64(len(data))
	m.failSettlement = true
	v, err := c.Upload(context.Background(), req, store)
	if !errors.Is(err, transferbudget.ErrUncertain) || v.ID != "video-test" || store.data["job"].Video.ID != v.ID || puts != 2 || posts != 1 || probes != 2 || m.actual != ChunkAlignment || len(m.pending) != 1 {
		t.Fatal("known remote ID lost", err, v.ID, puts, posts, probes, m.actual, m.pending)
	}
	before := len(m.seen)
	v, err = c.Upload(context.Background(), req, store)
	if err != nil || v.ID != "video-test" || len(m.seen) != before || len(m.pending) != 1 || puts != 2 || posts != 1 || probes != 2 {
		t.Fatal("terminal replay changed remote effect or uncertainty", err, v.ID, puts, posts, probes)
	}
}

type accountingRoundTripper func(*http.Request) (*http.Response, error)

func (f accountingRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestAccountingUploadPartialBodyLostACKCancellationAndReplay(t *testing.T) {
	for _, mode := range []string{"partial", "lost-final", "cancel", "deadline", "reserve-error"} {
		t.Run(mode, func(t *testing.T) {
			path, data := fixture(t, 113)
			m := newUploadMeter(t, 1000)
			store := &memoryStore{data: map[string]Checkpoint{}}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			const root = "http://127.0.0.1:12345"
			const session = root + "/upload/youtube/v3/videos?upload_id=accounting"
			posts, puts, probes := 0, 0, 0
			offset := 0
			var priorBody io.ReadCloser
			first := true
			reply := func(code int, headers http.Header, body string) *http.Response {
				if headers == nil {
					headers = make(http.Header)
				}
				return &http.Response{StatusCode: code, Header: headers, Body: io.NopCloser(strings.NewReader(body))}
			}
			finishJSON := `{"id":"video-test","status":{"privacyStatus":"private"}}`
			transport := accountingRoundTripper(func(r *http.Request) (*http.Response, error) {
				if r.Method == http.MethodPost {
					posts++
					r.Body.Close()
					return reply(200, http.Header{"Location": {session}}, ""), nil
				}
				if r.ContentLength == 0 {
					probes++
					if offset == len(data) {
						return reply(201, nil, finishJSON), nil
					}
					headers := make(http.Header)
					if offset > 0 {
						headers.Set("Range", fmt.Sprintf("bytes=0-%d", offset-1))
					}
					return reply(308, headers, ""), nil
				}
				puts++
				if r.URL.String() != session || r.Header.Get("Content-Range") != fmt.Sprintf("bytes %d-%d/%d", offset, len(data)-1, len(data)) {
					t.Fatal("wrong resumed identity", r.Header)
				}
				if first {
					first = false
					priorBody = r.Body
					n := 17
					if mode == "lost-final" {
						n = len(data)
					}
					got, err := io.ReadAll(io.LimitReader(r.Body, int64(n)))
					if err != nil || string(got) != string(data[:n]) {
						t.Fatal("wrong partial body", err, len(got))
					}
					offset = n
					if mode == "cancel" {
						cancel()
					}
					if mode == "deadline" {
						m.now = m.now.Add(2 * time.Minute)
					}
					// The transport may close asynchronously after returning.
					// Intentionally retain the reader to test the local freeze.
					return nil, errors.New("lost transport response")
				}
				got, err := io.ReadAll(r.Body)
				r.Body.Close()
				if err != nil || string(got) != string(data[offset:]) {
					t.Fatal("wrong resumed payload", err, len(got))
				}
				offset += len(got)
				return reply(201, nil, finishJSON), nil
			})
			c, err := NewClient(Config{BaseURL: root + "/youtube/v3", UploadBaseURL: root + "/upload/youtube/v3", HTTPClient: &http.Client{Transport: transport}, TokenSource: func(context.Context) (string, error) { return "token", nil }, ChunkSize: ChunkAlignment, MaxRetries: -1})
			if err != nil {
				t.Fatal(err)
			}
			hooks := m.hooks()
			if mode == "reserve-error" {
				hooks.Reserve = func(context.Context, transferbudget.Request) (transferbudget.Grant, error) {
					return transferbudget.Grant{}, errors.New("ambiguous grant")
				}
			}
			req := UploadRequest{Key: "job", Path: path, Metadata: Metadata{Title: "Test"}, Accounting: hooks}
			_, err = c.Upload(ctx, req, store)
			switch mode {
			case "cancel":
				if !errors.Is(err, context.Canceled) || m.actual != 17 || len(m.pending) != 0 {
					t.Fatal("canceled", err, m.actual, m.pending)
				}
			case "deadline":
				if !errors.Is(err, transferbudget.ErrUncertain) || m.actual != 0 || len(m.pending) != 1 {
					t.Fatal("deadline", err, m.actual, m.pending)
				}
			case "reserve-error":
				if !errors.Is(err, transferbudget.ErrUncertain) || puts != 0 || m.actual != 0 || probes != 0 || posts != 1 {
					t.Fatal("uncertain reserve dispatched", err, puts, posts, probes)
				}
			default:
				if !errors.Is(err, ErrRetryExhausted) || m.actual != int64(offset) || len(m.pending) != 0 {
					t.Fatal("lost ACK", err, m.actual, offset, m.pending)
				}
			}
			if priorBody != nil {
				buf := make([]byte, 1)
				if n, err := priorBody.Read(buf); n != 0 || err == nil {
					t.Fatal("late body read after settlement", n, err)
				}
				priorBody.Close()
			}
			if mode != "partial" && mode != "lost-final" {
				return
			}
			v, err := c.Upload(context.Background(), req, store)
			wantPuts := 2
			if mode == "lost-final" {
				wantPuts = 1
			}
			if err != nil || v.ID != "video-test" || m.actual != int64(len(data)) || posts != 1 || puts != wantPuts || probes != 1 || len(m.pending) != 0 {
				t.Fatal("resume", err, v.ID, m.actual, posts, puts, probes)
			}
		})
	}
}
