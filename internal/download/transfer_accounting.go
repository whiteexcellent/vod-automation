package download

import (
	"context"
	"io"
	"net/http"
	"sync"

	"github.com/whiteexcellent/vod-automation/internal/resource"
	"github.com/whiteexcellent/vod-automation/internal/transferbudget"
)

// Wrap every consumed HTTP response body, including redirects (net/http may
// read them internally), playlists and revalidation. Never count headers,
// transport buffering, disk bytes or an unconsumed representation as payload.
type budgetTransport struct {
	next    http.RoundTripper
	hooks   *transferbudget.Hooks
	rate    int64
	mu      sync.Mutex
	failure error
}

func accountTransport(req Request, transport http.RoundTripper) http.RoundTripper {
	if req.BeforeRequest != nil {
		transport = effectTransport{next: transport, check: req.BeforeRequest}
	}
	if req.Accounting == nil {
		return transport
	}
	return &budgetTransport{next: transport, hooks: req.Accounting, rate: req.BytesPerSecond}
}

type effectTransport struct {
	next  http.RoundTripper
	check func(context.Context) error
}

func (t effectTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if err := t.check(req.Context()); err != nil {
		return nil, ErrEffectDenied
	}
	return t.next.RoundTrip(req)
}

func downloadRate(req Request) int64 {
	if req.Accounting != nil {
		return 0
	} // budget body pacing replaces disk-write pacing
	return req.BytesPerSecond
}

func (t *budgetTransport) blocked() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.failure
}

func (t *budgetTransport) block(err error) error {
	if transferbudget.IsBlocked(err) {
		t.mu.Lock()
		if t.failure == nil {
			t.failure = err
		}
		t.mu.Unlock()
	}
	return err
}

func (t *budgetTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if err := t.blocked(); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(req.Context())
	resp, err := t.next.RoundTrip(req.WithContext(ctx))
	if err != nil || resp == nil || resp.Body == nil {
		cancel()
		return resp, err
	}
	resp.Body = &budgetBody{body: resp.Body, ctx: ctx, cancel: cancel, transport: t, remaining: resp.ContentLength}
	return resp, nil
}

func budgetFailure(client *http.Client) error {
	if t, ok := client.Transport.(*budgetTransport); ok {
		return t.blocked()
	}
	return nil
}

type budgetBody struct {
	body      io.ReadCloser
	ctx       context.Context
	cancel    context.CancelFunc
	transport *budgetTransport
	remaining int64
}

func (b *budgetBody) fail(err error) (int, error) {
	if transferbudget.IsBlocked(err) {
		b.cancel()
	}
	return 0, b.transport.block(err)
}

func (b *budgetBody) Close() error {
	b.cancel()
	return b.body.Close()
}

func (b *budgetBody) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if err := b.transport.blocked(); err != nil {
		return 0, err
	}
	if err := b.ctx.Err(); err != nil {
		return 0, err
	}
	// Content-Length is enforced by net/http framing. No extra reservation is
	// needed for EOF at that boundary. Unknown lengths must reserve to observe EOF.
	if b.remaining == 0 {
		return 0, io.EOF
	}
	want := min(int64(len(p)), int64(bufferSize))
	if b.remaining > 0 {
		want = min(want, b.remaining)
	}
	r, err := b.transport.hooks.Begin(b.ctx, resource.Download, want)
	if err != nil {
		return b.fail(err)
	}
	defer r.Cancel()
	// The HTTP response request is canceled if a grant deadline expires while
	// a network read is blocked. Stop the callback before normal grant cleanup.
	stop := context.AfterFunc(r.Context, b.cancel)
	if err = r.Wait(r.Grant.Bytes, b.transport.rate); err != nil {
		stop()
		if settleErr := r.Finish(0); settleErr != nil {
			err = settleErr
		}
		return b.fail(err)
	}
	n, readErr := b.body.Read(p[:int(r.Grant.Bytes)])
	stop()
	if err = r.Finish(int64(n)); err != nil {
		return b.fail(err)
	}
	if b.remaining >= 0 {
		b.remaining -= int64(n)
	}
	return n, readErr
}
