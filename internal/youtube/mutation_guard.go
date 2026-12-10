package youtube

import (
	"context"
	"errors"
	"fmt"
	"net/http"
)

// ErrMutationGuard identifies a local denial before a mutation was dispatched.
// errors.Is also matches the original callback error. A denied later chunk
// does not imply that earlier requests in the operation had no effects.
var ErrMutationGuard = errors.New("youtube: mutation authorization denied")

type mutationGuardError struct{ cause error }

func (e *mutationGuardError) Error() string        { return ErrMutationGuard.Error() }
func (e *mutationGuardError) Unwrap() error        { return e.cause }
func (e *mutationGuardError) Is(target error) bool { return target == ErrMutationGuard }

type mutationGuardKey struct{}

// WithMutationGuard binds a per-operation authorization callback to ctx.
// It is invoked after token acquisition, immediately before each mutating
// RoundTrip, including explicit retransmissions. Reads and validated upload
// status probes do not call it. If Config.BeforeMutation is also configured,
// both must succeed (configuration guard first, context guard second).
// A nil guard leaves ctx unchanged. The most recent non-nil context guard wins.
func WithMutationGuard(ctx context.Context, guard func(context.Context) error) context.Context {
	if guard == nil {
		return ctx
	}
	return context.WithValue(ctx, mutationGuardKey{}, guard)
}

// Only probe() can mark a request as a status-only resumable PUT. Check the
// exact session, range, and absence of a body rather than exempting all PUTs
// with a zero content length or an arbitrary Content-Range header.
type uploadProbeKey struct{}
type uploadProbe struct {
	session string
	total   int64
}

func isMutation(req *http.Request) bool {
	if req.Method == http.MethodGet || req.Method == http.MethodHead {
		return false
	}
	if p, ok := req.Context().Value(uploadProbeKey{}).(uploadProbe); ok &&
		req.Method == http.MethodPut && req.URL.String() == p.session && p.total > 0 &&
		req.ContentLength == 0 && (req.Body == nil || req.Body == http.NoBody) &&
		req.Header.Get("Content-Range") == fmt.Sprintf("bytes */%d", p.total) {
		return false
	}
	return true
}

// mutationTransport gates each actual delegation to the configured transport.
// A supplied RoundTripper must not independently retry a transmitted mutation;
// explicit resumable retries are managed by Upload and gated individually.
type mutationTransport struct {
	next   http.RoundTripper
	before func(context.Context) error
}

func (t mutationTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if isMutation(req) {
		ctx := req.Context()
		guard, _ := ctx.Value(mutationGuardKey{}).(func(context.Context) error)
		for _, before := range []func(context.Context) error{t.before, guard} {
			if before != nil {
				if err := before(ctx); err != nil {
					if req.Body != nil {
						_ = req.Body.Close()
					}
					return nil, &mutationGuardError{cause: err}
				}
			}
		}
		if err := ctx.Err(); err != nil {
			if req.Body != nil {
				_ = req.Body.Close()
			}
			return nil, err
		}
	}
	return t.next.RoundTrip(req)
}

func (t mutationTransport) CloseIdleConnections() {
	if next, ok := t.next.(interface{ CloseIdleConnections() }); ok {
		next.CloseIdleConnections()
	}
}
