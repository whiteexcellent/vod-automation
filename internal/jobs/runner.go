package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"sync"
	"time"
)

// Outcome reports whether a failed or interrupted operation may have produced
// external effects. Handlers must explicitly select a terminal state.
type Outcome struct {
	State   State
	Result  json.RawMessage
	Message string
}
type Handler func(context.Context, Job, func(int) error) Outcome

type Event struct {
	Type  string `json:"type"`
	ID    string `json:"id,omitempty"`
	State State  `json:"state,omitempty"`
}
type Bus struct {
	mu          sync.Mutex
	subscribers map[chan Event]struct{}
}

func NewBus() *Bus { return &Bus{subscribers: make(map[chan Event]struct{})} }
func (b *Bus) Subscribe() (chan Event, func()) {
	ch := make(chan Event, 8)
	b.mu.Lock()
	b.subscribers[ch] = struct{}{}
	b.mu.Unlock()
	return ch, func() { b.mu.Lock(); delete(b.subscribers, ch); b.mu.Unlock() }
}
func (b *Bus) Publish(e Event) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for ch := range b.subscribers {
		select {
		case ch <- e:
		default:
		}
	}
}

type Runner struct {
	Store    *Store
	Bus      *Bus
	Handlers map[string]Handler
	Logger   *slog.Logger
}

func (r *Runner) Run(ctx context.Context) {
	if r.Logger == nil {
		r.Logger = slog.Default()
	}
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		if ctx.Err() != nil {
			return
		}
		if n, err := r.Store.RecoverExpired(ctx); err != nil {
			r.Logger.Error("queue recovery failed", "error", err)
		} else if n > 0 {
			r.Bus.Publish(Event{Type: "job", State: NeedsReview})
		}
		if n, err := r.Store.AdvanceWorkflows(ctx, r.Handlers["youtube_upload"] != nil); err != nil {
			r.Logger.Error("workflow advancement failed", "error", err)
		} else if n > 0 {
			r.Bus.Publish(Event{Type: "refresh"})
		}
		j, err := r.Store.Claim(ctx, 30*time.Second)
		if err == nil {
			r.execute(ctx, j)
			continue
		}
		if !errors.Is(err, ErrNotFound) && ctx.Err() == nil {
			r.Logger.Error("queue claim failed", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}
func (r *Runner) execute(parent context.Context, j Job) {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	// Claim and handler invocation are separate operations. Do not rely on
	// the first periodic heartbeat to notice cancellation in that interval.
	if err := r.Store.CheckLease(ctx, j.ID, j.LeaseToken); err != nil {
		if errors.Is(err, ErrCancelRequested) || ctx.Err() != nil {
			r.finish(j, Outcome{State: Canceled, Message: "Operation canceled before handler start."}, true)
		} else {
			r.finish(j, Outcome{State: NeedsReview, Message: "Could not verify job ownership before handler start."}, false)
		}
		return
	}
	r.Bus.Publish(Event{Type: "job", ID: j.ID, State: Running})
	handler, ok := r.Handlers[j.Kind]
	if !ok {
		r.finish(j, Outcome{State: NeedsReview, Message: "No configured handler for this job kind."}, false)
		return
	}
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		t := time.NewTicker(3 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ctx.Done():
				return
			case <-t.C:
				hb, hbcancel := context.WithTimeout(ctx, 2*time.Second)
				requested, err := r.Store.Heartbeat(hb, j.ID, j.LeaseToken, 30*time.Second)
				hbcancel()
				if err != nil || requested {
					cancel()
					return
				}
			}
		}
	}()
	progress := func(p int) error {
		err := r.Store.Progress(ctx, j.ID, j.LeaseToken, p)
		if err != nil {
			cancel()
			return err
		}
		r.Bus.Publish(Event{Type: "job", ID: j.ID, State: Running})
		return nil
	}
	outcome := func() (out Outcome) {
		defer func() {
			if recover() != nil {
				out = Outcome{State: NeedsReview, Message: "Worker panicked; inspect partial effects."}
			}
		}()
		if ctx.Err() != nil {
			return Outcome{State: Canceled, Message: "Operation canceled before handler start."}
		}
		return handler(ctx, j, progress)
	}()
	close(stop)
	<-done
	if outcome.State == "" {
		outcome = Outcome{State: NeedsReview, Message: "Worker did not report a terminal result."}
	}
	r.finish(j, outcome, ctx.Err() != nil || outcome.State == Canceled)
}

func (r *Runner) finish(j Job, outcome Outcome, interrupted bool) {
	// Finish even during shutdown; only a current lease owner may write.
	finishCtx, finishCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer finishCancel()
	state, err := r.Store.finish(finishCtx, j.ID, j.LeaseToken, outcome.State, outcome.Result, outcome.Message, interrupted)
	if err != nil {
		r.Logger.Error("queue finish failed", "id", j.ID, "error", err)
		return
	}
	r.Bus.Publish(Event{Type: "job", ID: j.ID, State: state})
}
