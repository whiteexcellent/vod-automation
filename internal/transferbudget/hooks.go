// Package transferbudget defines opt-in, lease-bound application payload I/O
// hooks. It neither activates a ledger nor grants provider-effect authority.
package transferbudget

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/resource"
)

var (
	ErrDenied    = errors.New("transfer budget denied payload")
	ErrUncertain = errors.New("transfer budget reservation or settlement uncertain")
	ErrExpired   = errors.New("transfer budget grant expired")
)

func IsBlocked(err error) bool {
	return errors.Is(err, ErrDenied) || errors.Is(err, ErrUncertain) || errors.Is(err, ErrExpired)
}

type Request struct {
	OperationID string
	Direction   resource.Direction
	Bytes       int64
}

type Grant struct {
	OperationID    string
	Allowed        bool
	Bytes          int64
	BytesPerSecond int64
	NotAfter       time.Time
}

// Hooks must be scoped to a single job/lease. Reserve must durably record the
// fresh operation ID before returning a grant. It must reject duplicate IDs.
// Settle records exact measured application payload, including failed attempts.
// An error or absent settlement MUST NOT release a reservation on assumption;
// only a confirmed authoritative settlement can release unused bytes. Callbacks
// must honor context cancellation and may be shared across concurrent jobs only
// through a concurrency-safe authority. Clock is optional (UTC wall time).
type Hooks struct {
	Reserve func(context.Context, Request) (Grant, error)
	Settle  func(context.Context, string, int64) error
	Clock   func() time.Time
}

func (h *Hooks) now() time.Time {
	if h.Clock != nil {
		return h.Clock()
	}
	return time.Now()
}

// Validate is deliberately distinct from nil (the legacy, unmetered path).
func (h *Hooks) Validate() error {
	if h != nil && (h.Reserve == nil || h.Settle == nil) {
		return ErrUncertain
	}
	return nil
}

type Reservation struct {
	Grant                 Grant
	Context               context.Context
	hooks                 *Hooks
	parent                context.Context
	started, realDeadline time.Time
	cancel                context.CancelFunc
	finished              bool
}

// Begin accepts only a fresh, exact, unexpired grant for a bounded amount.
// Ambiguous/invalid reserve results are never retried or settled as zero.
func (h *Hooks) Begin(ctx context.Context, direction resource.Direction, bytes int64) (*Reservation, error) {
	if h == nil || h.Validate() != nil || bytes <= 0 || bytes > resource.MaxTransferChunkBytes || (direction != resource.Download && direction != resource.Upload) {
		return nil, ErrUncertain
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return nil, ErrUncertain
	}
	id := hex.EncodeToString(raw[:])
	grant, err := h.Reserve(ctx, Request{OperationID: id, Direction: direction, Bytes: bytes})
	if err != nil {
		return nil, ErrUncertain
	}
	if !grant.Allowed {
		if grant.Bytes != 0 || grant.OperationID != "" && grant.OperationID != id {
			return nil, ErrUncertain
		}
		return nil, ErrDenied
	}
	now := h.now()
	if grant.OperationID != id || grant.Bytes <= 0 || grant.Bytes > bytes || !resource.ValidRate(grant.BytesPerSecond) || now.IsZero() || !now.Before(grant.NotAfter) {
		return nil, ErrUncertain
	}
	duration := grant.NotAfter.Sub(now)
	realDeadline := time.Now().Add(duration)
	grantCtx, cancel := context.WithDeadline(ctx, realDeadline)
	return &Reservation{Grant: grant, Context: grantCtx, hooks: h, parent: ctx, started: now, realDeadline: realDeadline, cancel: cancel}, nil
}

// Expired also detects a backward wall clock. Such a reservation cannot
// establish that bytes belong to its recorded calendar interval.
func (r *Reservation) Expired() bool {
	now := r.hooks.now()
	return now.Before(r.started) || !now.Before(r.Grant.NotAfter) || !time.Now().Before(r.realDeadline)
}

func (r *Reservation) Cancel() { r.cancel() }

// Wait paces at the tighter local/grant limit before the download body read.
// It is not a cross-job aggregate limiter; that belongs to the authority.
func (r *Reservation) Wait(bytes, localRate int64) error {
	if bytes <= 0 || bytes > r.Grant.Bytes || localRate < 0 {
		return ErrUncertain
	}
	if r.Expired() {
		return ErrExpired
	}
	if err := r.Context.Err(); err != nil {
		return err
	}
	rate := resource.Limit(localRate, r.Grant.BytesPerSecond)
	if rate > 0 {
		timer := time.NewTimer(time.Duration(bytes * int64(time.Second) / rate))
		defer timer.Stop()
		select {
		case <-r.Context.Done():
			return r.Context.Err()
		case <-timer.C:
		}
	}
	if r.Expired() {
		return ErrExpired
	}
	return r.Context.Err()
}

// Finish must be called only after body reads have stopped. A crossed deadline
// with nonzero bytes has no exact period proof, so leave it unresolved. Zero
// may be settled only when the caller positively observed no payload. Detached,
// bounded settlement permits facts to survive cancellation; it authorizes no I/O.
// The caller must Cancel the reservation context after consuming its response.
func (r *Reservation) Finish(actual int64) error {
	if r.finished {
		return ErrUncertain
	}
	r.finished = true
	if actual < 0 || actual > r.Grant.Bytes {
		return ErrUncertain
	}
	expired := r.Expired()
	if expired && actual != 0 {
		return ErrUncertain
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.parent), 5*time.Second)
	defer cancel()
	if err := r.hooks.Settle(ctx, r.Grant.OperationID, actual); err != nil {
		return ErrUncertain
	}
	if expired {
		return ErrExpired
	}
	return nil
}
