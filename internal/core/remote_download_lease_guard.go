package core

import (
	"context"
	"crypto/sha256"
	"sync"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/jobs"
	"github.com/whiteexcellent/vod-automation/internal/remote"
)

// remoteExecutionGuard is the lease boundary for a job owned by the remote
// coordinator. Such a job deliberately has no local jobs.Store lease token.
type remoteExecutionGuard interface {
	Matches(jobs.Job) bool
	Check(context.Context) error
	CheckFresh(context.Context) error
	CheckAdmission(context.Context) error
}

type remoteExecutionGuardKey struct{}

func withRemoteExecutionGuard(ctx context.Context, guard remoteExecutionGuard) context.Context {
	if ctx == nil || guard == nil {
		return ctx
	}
	return context.WithValue(ctx, remoteExecutionGuardKey{}, guard)
}

func remoteExecutionGuardFromContext(ctx context.Context) remoteExecutionGuard {
	if ctx == nil {
		return nil
	}
	guard, _ := ctx.Value(remoteExecutionGuardKey{}).(remoteExecutionGuard)
	return guard
}

// remoteLeaseGuard serializes handler-side effect checks with the agent's
// periodic heartbeat. Every check renews the exact claimed payload/fence and
// advances the monotonic deadline before a local download effect is allowed.
type remoteLeaseGuard struct {
	mu             sync.Mutex
	client         agentTransport
	bearer         string
	job            remote.Job
	fence          string
	lastUpdatedMS  int64
	deadline       time.Time
	checkedAt      time.Time
	timer          *time.Timer
	cancel         context.CancelFunc
	admissionCheck func(context.Context) error
	syntheticJobID string
	syntheticKind  string
	syntheticHash  [32]byte
}

func (g *remoteLeaseGuard) Check(ctx context.Context) error {
	return g.check(ctx, false)
}

func (g *remoteLeaseGuard) CheckFresh(ctx context.Context) error {
	return g.check(ctx, true)
}

func (g *remoteLeaseGuard) Matches(j jobs.Job) bool {
	if g == nil || j.ID != g.syntheticJobID || j.Kind != g.syntheticKind || len(j.Payload) == 0 {
		return false
	}
	return sha256.Sum256(j.Payload) == g.syntheticHash
}

func (g *remoteLeaseGuard) check(ctx context.Context, force bool) error {
	if g == nil || ctx == nil {
		return jobs.ErrLeaseLost
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if ctx.Err() != nil || g.client == nil || g.bearer == "" || g.fence == "" || time.Until(g.deadline) <= 0 {
		g.cancelLease()
		return jobs.ErrLeaseLost
	}
	if !force && !g.checkedAt.IsZero() && time.Since(g.checkedAt) < 250*time.Millisecond && time.Until(g.deadline) > 3*time.Second {
		return nil
	}
	started := time.Now()
	checkCtx, stop := context.WithDeadline(ctx, g.deadline)
	renewed, err := g.client.Heartbeat(checkCtx, g.bearer, remote.HeartbeatRequest{
		JobID: g.job.ID, Fence: g.fence, PayloadSHA256: g.job.PayloadSHA256,
	})
	stop()
	if err != nil || !validRemoteLeaseRenewal(g.job, renewed, g.lastUpdatedMS) {
		g.cancelLease()
		return jobs.ErrLeaseLost
	}
	next := started.Add(renewed.LeaseDuration() - time.Second)
	if time.Until(next) <= 0 {
		g.cancelLease()
		return jobs.ErrLeaseLost
	}
	if g.timer != nil {
		if !g.timer.Stop() {
			g.cancelLease()
			return jobs.ErrLeaseLost
		}
		g.timer.Reset(time.Until(next))
	}
	g.deadline = next
	g.lastUpdatedMS = renewed.UpdatedMS
	g.checkedAt = time.Now()
	return nil
}

func (g *remoteLeaseGuard) CheckAdmission(ctx context.Context) error {
	if g == nil || ctx == nil || ctx.Err() != nil {
		return jobs.ErrLeaseLost
	}
	if g.admissionCheck == nil {
		return jobs.ErrResourceBudgetInactive
	}
	return g.admissionCheck(ctx)
}

func (g *remoteLeaseGuard) Deadline() time.Time {
	if g == nil {
		return time.Time{}
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.deadline
}

func (g *remoteLeaseGuard) LastUpdatedMS() int64 {
	if g == nil {
		return 0
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.lastUpdatedMS
}

func (g *remoteLeaseGuard) cancelLease() {
	if g.cancel != nil {
		g.cancel()
	}
}
