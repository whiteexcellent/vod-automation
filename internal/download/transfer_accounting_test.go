package download

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/resource"
	"github.com/whiteexcellent/vod-automation/internal/transferbudget"
)

type downloadMeter struct {
	t              *testing.T
	now            time.Time
	limit, actual  int64
	pending        map[string]int64
	seen           map[string]bool
	failSettlement bool
}

func newDownloadMeter(t *testing.T, limit int64) *downloadMeter {
	return &downloadMeter{t: t, now: time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC), limit: limit, pending: map[string]int64{}, seen: map[string]bool{}}
}

func (m *downloadMeter) hooks() *transferbudget.Hooks {
	return &transferbudget.Hooks{
		Clock: func() time.Time { return m.now },
		Reserve: func(ctx context.Context, req transferbudget.Request) (transferbudget.Grant, error) {
			if ctx.Err() != nil || req.Direction != resource.Download || len(req.OperationID) != 32 || m.seen[req.OperationID] || req.Bytes <= 0 || req.Bytes > bufferSize {
				m.t.Fatalf("invalid/replayed reservation %+v", req)
			}
			m.seen[req.OperationID] = true
			remaining := m.limit - m.actual
			for _, n := range m.pending {
				remaining -= n
			}
			if remaining <= 0 {
				return transferbudget.Grant{}, nil
			}
			n := min(remaining, req.Bytes)
			m.pending[req.OperationID] = n
			return transferbudget.Grant{OperationID: req.OperationID, Allowed: true, Bytes: n, NotAfter: m.now.Add(time.Minute)}, nil
		},
		Settle: func(ctx context.Context, id string, n int64) error {
			if ctx.Err() != nil || n < 0 || n > m.pending[id] || m.pending[id] == 0 {
				m.t.Fatalf("invalid settlement %s %d", id, n)
			}
			if m.failSettlement {
				return errors.New("lost settlement result")
			}
			delete(m.pending, id)
			m.actual += n
			return nil
		},
	}
}

func TestAccountingDurableDirectDenialResumeAndReplay(t *testing.T) {
	data := fixture(9000)
	req := durableRequest(t, int64(len(data)), false)
	m := newDownloadMeter(t, 2048)
	req.Accounting = m.hooks()
	_, err := download(context.Background(), req, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return directFixtureResponse(r, data, checkpointTag, bytes.NewReader(data)), nil
	}))
	if !errors.Is(err, transferbudget.ErrDenied) || m.actual != 2048 || len(m.pending) != 0 {
		t.Fatalf("denial %v bytes=%d pending=%v", err, m.actual, m.pending)
	}
	if _, retry := RetryDelay(err); retry {
		t.Fatal("budget denial became transport retry")
	}
	i, err := InspectCheckpoint(context.Background(), req, false)
	if err != nil || i.CommittedBytes != 2048 || i.State != CheckpointPartial {
		t.Fatalf("checkpoint %+v %v", i, err)
	}
	m.limit = int64(len(data))
	req.RequireCheckpoint = true
	if _, err = resumeDirect(t, req, data, 2048); err != nil {
		t.Fatal(err)
	}
	requirePublished(t, req, false, data)
	if m.actual != int64(len(data)) || len(m.pending) != 0 {
		t.Fatal("resume counted checkpoint or unused response", m.actual, m.pending)
	}
	count := len(m.seen)
	_, err = download(context.Background(), req, roundTripFunc(func(*http.Request) (*http.Response, error) { t.Fatal("published replay made request"); return nil, nil }))
	if !errors.Is(err, ErrDestination) || len(m.seen) != count {
		t.Fatal("replay charged bytes", err)
	}
}

func TestAccountingDirectInterruptedRangeAndRedirect(t *testing.T) {
	data := fixture(9000)
	req := testRequest(t, int64(len(data)))
	const redirectBody = "redirect"
	m := newDownloadMeter(t, int64(len(data)+len(redirectBody)+100))
	req.Accounting = m.hooks()
	calls := 0
	res, err := download(context.Background(), req, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		if calls == 1 {
			resp := response(r, 302, int64(len(redirectBody)), bytes.NewBufferString(redirectBody))
			resp.Header.Set("Location", "https://media.example.test/final.mp4")
			return resp, nil
		}
		if calls == 2 {
			return directFixtureResponse(r, data, checkpointTag, io.MultiReader(bytes.NewReader(data[:2048]), brokenReader{})), nil
		}
		if r.Header.Get("Range") != "bytes=2048-" || r.Header.Get("If-Range") != checkpointTag {
			t.Fatal("wrong retry", r.Header)
		}
		resp := response(r, 206, int64(len(data)-2048), bytes.NewReader(data[2048:]))
		resp.Header.Set("ETag", checkpointTag)
		resp.Header.Set("Content-Range", fmt.Sprintf("bytes 2048-%d/%d", len(data)-1, len(data)))
		return resp, nil
	}))
	if err != nil || res.SHA256 != digestBytes(data) || calls != 3 || m.actual != int64(len(data)+len(redirectBody)) || len(m.pending) != 0 {
		t.Fatalf("range/redirect %+v err=%v calls=%d bytes=%d", res, err, calls, m.actual)
	}
}

func TestAccountingDurableHLSCountsDiscardedAndRevalidatedPayload(t *testing.T) {
	a, b := tsFixture(2, 0x31), tsFixture(400, 0x32)
	prefix := b[:tsPacketSize*350]
	want := append(bytes.Clone(a), b...)
	req := durableRequest(t, int64(len(want)), true)
	m := newDownloadMeter(t, 1<<20)
	req.Accounting = m.hooks()
	attempt := 0
	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/v/master.m3u8":
			return playlistResponse(r, mediaVOD), nil
		case "/v/a.ts":
			return tsResponse(r, a), nil
		case "/v/b.ts":
			if attempt == 0 {
				resp := response(r, 200, int64(len(b)), io.MultiReader(bytes.NewReader(prefix), brokenReader{}))
				resp.Header.Set("Content-Type", "video/mp2t")
				return resp, nil
			}
			return tsResponse(r, b), nil
		default:
			t.Fatal("unexpected HLS path")
			return nil, nil
		}
	})
	_, err := downloadHLS(context.Background(), req, transport)
	if !errors.Is(err, ErrInterrupted) || m.actual != int64(len(mediaVOD)+len(a)+len(prefix)) {
		t.Fatal("partial HLS accounting", err, m.actual)
	}
	i, err := InspectCheckpoint(context.Background(), req, true)
	if err != nil || i.CommittedBytes != int64(len(a)) {
		t.Fatalf("bad HLS checkpoint %+v %v", i, err)
	}
	attempt++
	req.RequireCheckpoint = true
	if _, err = downloadHLS(context.Background(), req, transport); err != nil {
		t.Fatal(err)
	}
	requirePublished(t, req, true, want)
	if m.actual != int64(2*len(mediaVOD)+2*len(a)+len(prefix)+len(b)) || len(m.pending) != 0 {
		t.Fatal("missing retry/revalidation bytes", m.actual, m.pending)
	}
}

type accountingReadFunc func([]byte) (int, error)

func (f accountingReadFunc) Read(p []byte) (int, error) { return f(p) }

func TestAccountingDownloadBlocksOnSettlementDeadlineAndCancellation(t *testing.T) {
	for _, mode := range []string{"settlement", "deadline", "cancel", "denied", "invalid"} {
		t.Run(mode, func(t *testing.T) {
			data := fixture(9000)
			req := testRequest(t, int64(len(data)))
			m := newDownloadMeter(t, 1<<20)
			req.Accounting = m.hooks()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if mode == "settlement" {
				m.failSettlement = true
			}
			if mode == "denied" {
				m.limit = 0
			}
			if mode == "invalid" {
				req.Accounting.Settle = nil
			}
			reads, calls := 0, 0
			_, err := download(ctx, req, roundTripFunc(func(r *http.Request) (*http.Response, error) {
				calls++
				return directFixtureResponse(r, data, checkpointTag, accountingReadFunc(func(p []byte) (int, error) {
					reads++
					n := copy(p, data)
					if mode == "deadline" {
						m.now = m.now.Add(2 * time.Minute)
					}
					if mode == "cancel" {
						cancel()
					}
					return n, nil
				})), nil
			}))
			switch mode {
			case "settlement", "deadline":
				if !errors.Is(err, transferbudget.ErrUncertain) || len(m.pending) != 1 || m.actual != 0 || reads != 1 || calls != 1 {
					t.Fatal(err, m.actual, m.pending, reads, calls)
				}
			case "cancel":
				if !errors.Is(err, context.Canceled) || m.actual != 512 || len(m.pending) != 0 || reads != 1 || calls != 1 {
					t.Fatal(err, m.actual, m.pending, reads, calls)
				}
			case "denied":
				if !errors.Is(err, transferbudget.ErrDenied) || reads != 0 || calls != 1 || m.actual != 0 || len(m.pending) != 0 {
					t.Fatal(err, reads, calls)
				}
			case "invalid":
				if !errors.Is(err, transferbudget.ErrUncertain) || calls != 0 {
					t.Fatal(err, calls)
				}
			}
			assertClean(t, req, false)
		})
	}
}

func TestAccountingRedirectDenialCannotDispatchNextRequest(t *testing.T) {
	req := testRequest(t, 1000)
	m := newDownloadMeter(t, 0)
	req.Accounting = m.hooks()
	calls := 0
	_, err := download(context.Background(), req, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		resp := response(r, 302, 4, bytes.NewBufferString("move"))
		resp.Header.Set("Location", "https://media.example.test/final.mp4")
		return resp, nil
	}))
	if !errors.Is(err, transferbudget.ErrDenied) || calls != 1 {
		t.Fatal("redirect bypassed admission", err, calls)
	}
	assertClean(t, req, false)
}
