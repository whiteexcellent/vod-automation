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
// external effects. Handlers must explicitly select a terminal state. Only a
// failed, effect-free outcome may optionally request a bounded retry.
type Outcome struct {
	State   State
	Result  json.RawMessage
	Message string
	Retry   *RetryDirective
	// A download which retained (or may have retained) partial data must
	// never be restarted from an empty destination after a disk wait or
	// review. This is independent of whether automatic retry is authorized.
	RequireCheckpoint bool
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
	// Optional shorter deadlines for individual job kinds. Overrides cannot
	// disable or increase the built-in hard maximum.
	Timeouts map[string]time.Duration
	// Trusted runtime opt-in for the local direct/HLS accounting path only.
	// The default is unarmed. Neither this flag nor a migration marker
	// establishes global transfer coverage or enables a quota.
	LocalDownloadBudgetOptIn bool
	// Trusted startup opt-in for direct/HLS downloads and YouTube video/image
	// payload accounting. Do not enable until the ledger is verified and any
	// unaccounted remote transfers are fenced by the runtime.
	LocalTransferBudgetOptIn bool
	// AfterSuccess runs only after the fenced terminal success transaction
	// commits. It receives the job ID, not the handler's uncommitted result.
	// It is best effort, bounded, and must honor the supplied context.
	AfterSuccess func(context.Context, string) error
}

func (r *Runner) jobTimeout(kind string) time.Duration {
	var limit time.Duration
	switch kind {
	case "media_probe", "media_waveform":
		limit = 2 * time.Minute
	case "media_download", "media_hls_download", "media_verify_import":
		limit = 25 * time.Hour // 24h transfer ceiling plus local verification
	case "media_export", "composition_export", "chat_overlay", "multitrack_full_export":
		limit = 24 * time.Hour // covers multiple bounded FFmpeg stages
	case "youtube_upload":
		limit = 24 * time.Hour
	case "youtube_metadata", "youtube_thumbnail", "youtube_playlist_add":
		limit = 10 * time.Minute
	default:
		limit = time.Hour
	}
	if v := r.Timeouts[kind]; v > 0 && v < limit {
		return v
	}
	return limit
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
		if n, err := r.Store.AdvanceWorkflowArchives(ctx, r.Handlers[ChannelArchiveKind] != nil); err != nil {
			r.Logger.Error("workflow archive advancement failed", "error", err)
		} else if n > 0 {
			r.Bus.Publish(Event{Type: "refresh"})
		}
		j, admission, err := r.Store.claimForRunner(ctx, 30*time.Second, r.LocalDownloadBudgetOptIn, r.LocalTransferBudgetOptIn)
		if err == nil {
			jobCtx := ctx
			if admission != nil {
				jobCtx = context.WithValue(jobCtx, runnerTransferAdmissionKey{}, admission)
			}
			r.execute(jobCtx, j)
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
	ctx, cancel := context.WithTimeout(parent, r.jobTimeout(j.Kind))
	defer cancel()
	// Claim and handler invocation are separate operations. Do not rely on
	// the first periodic heartbeat to notice cancellation in that interval.
	if err := r.Store.CheckLeaseChecked(ctx, j); err != nil {
		if errors.Is(err, ErrCancelRequested) || ctx.Err() != nil {
			r.finish(j, Outcome{State: Canceled, Message: "Operation canceled before handler start."}, true)
		} else {
			r.finish(j, Outcome{State: NeedsReview, Message: "Could not verify job ownership before handler start."}, false)
		}
		return
	}
	if err := r.Store.CheckRunnerTransferAdmission(ctx, j); err != nil {
		if errors.Is(err, ErrCancelRequested) || ctx.Err() != nil {
			r.finish(j, Outcome{State: Canceled, Message: "Operation canceled before handler start."}, true)
			return
		}
		r.finish(j, Outcome{State: NeedsReview, Message: "Transfer admission changed before handler start; no new provider effect authorized.", RequireCheckpoint: j.DownloadResumeRequired}, false)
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
				requested, err := r.Store.HeartbeatChecked(hb, j, 30*time.Second)
				hbcancel()
				if err != nil || requested {
					cancel()
					return
				}
			}
		}
	}()
	progress := func(p int) error {
		err := r.Store.ProgressChecked(ctx, j, p)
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
	// Never retry a canceled/expired attempt, an outcome carrying effect
	// evidence, or an uncertain mutation. The database independently checks
	// cancellation and ownership when changing the attempt back to queued.
	if ctx.Err() == nil && outcome.State == Failed && outcome.Retry != nil && len(outcome.Result) == 0 {
		retryCtx, retryCancel := context.WithTimeout(ctx, 5*time.Second)
		directive := *outcome.Retry
		directive.RequireCheckpoint = directive.RequireCheckpoint || outcome.RequireCheckpoint
		scheduled, err := r.Store.scheduleRetryChecked(retryCtx, j, directive, outcome.Message)
		retryCancel()
		if scheduled {
			r.Bus.Publish(Event{Type: "job", ID: j.ID, State: Queued})
			return
		}
		if errors.Is(err, ErrCancelRequested) {
			r.finish(j, outcome, true)
			return
		}
		if errors.Is(err, ErrLeaseLost) {
			return // the new owner or the recovery pass decides the outcome
		}
		if errors.Is(err, errRetryEffectEvidence) {
			r.finish(j, Outcome{State: NeedsReview, Result: j.Result, Message: "Existing result or registered output requires reconciliation before retrying."}, false)
			return
		}
		if errors.Is(err, errRetryCheckpointReview) {
			// The retry transaction already durably quarantined the job.
			r.Bus.Publish(Event{Type: "job", ID: j.ID, State: NeedsReview})
			return
		}
		if err != nil {
			r.Logger.Error("queue retry scheduling failed", "id", j.ID, "error", err)
			if isDownloadKind(j.Kind) && (directive.RequireCheckpoint || j.DownloadResumeRequired) {
				r.finish(j, Outcome{State: NeedsReview, Message: "Partial download retained; retry could not be safely scheduled.", Retry: &directive, RequireCheckpoint: true}, ctx.Err() != nil)
				return
			}
		}
	}
	r.finish(j, outcome, ctx.Err() != nil || outcome.State == Canceled)
}

func (r *Runner) finish(j Job, outcome Outcome, interrupted bool) {
	// Finish even during shutdown; only a current lease owner may write.
	finishCtx, finishCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer finishCancel()
	requireCheckpoint := outcome.RequireCheckpoint
	var retryAfter time.Duration
	if outcome.Retry != nil {
		requireCheckpoint = requireCheckpoint || outcome.Retry.RequireCheckpoint
		retryAfter = outcome.Retry.After
	}
	state, err := r.Store.finishWithRecoveryChecked(finishCtx, j, outcome.State, outcome.Result, outcome.Message, interrupted, requireCheckpoint, retryAfter)
	if err != nil {
		r.Logger.Error("queue finish failed", "id", j.ID, "error", err)
		return
	}
	r.Bus.Publish(Event{Type: "job", ID: j.ID, State: state})
	if state == Succeeded && r.AfterSuccess != nil {
		// A cleanup failure cannot undo or retry a committed successful job.
		// Independent budget permits cleanup during shutdown as well.
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cleanupCancel()
		cleanupErr := func() (err error) {
			defer func() {
				if recover() != nil {
					err = errors.New("post-success callback panicked")
				}
			}()
			return r.AfterSuccess(cleanupCtx, j.ID)
		}()
		if cleanupErr != nil {
			// Do not log arbitrary filesystem paths or provider data from a
			// callback. Startup reconciliation can retry retained evidence.
			logger := r.Logger
			if logger == nil {
				logger = slog.Default()
			}
			logger.Warn("post-success cleanup deferred", "id", j.ID)
		}
	}
}
