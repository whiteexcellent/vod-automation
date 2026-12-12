package core

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/assets"
	"github.com/whiteexcellent/vod-automation/internal/jobs"
)

func TestFullRenderAvailableBudget(t *testing.T) {
	const mib int64 = 1 << 20
	for _, v := range []struct {
		name                     string
		used                     int64
		free                     uint64
		reserve, cap, head, want int64
		err                      error
	}{
		{"library cap", 0, 1024 << 20, 64 * mib, 10 * mib, 64 * mib, 10 * mib, nil},
		{"physical headroom", 0, 200 << 20, 64 * mib, 100 * mib, 64 * mib, 72 * mib, nil},
		{"logical headroom", fullRenderStagingQuota - 100*mib, 1 << 40, 0, 100 * mib, 64 * mib, 36 * mib, nil},
		{"at reserve", 0, 64 << 20, 64 * mib, 100 * mib, 0, 0, assets.ErrSpace},
		{"scratch exceeds room", 0, 100 << 20, 64 * mib, 100 * mib, 64 * mib, 0, assets.ErrSpace},
		{"quota exhausted", fullRenderStagingQuota, 1 << 40, 0, 100 * mib, 0, 0, assets.ErrSpace},
		{"uint64 bounds", 0, ^uint64(0), 0, 100 * mib, 0, 100 * mib, nil},
		{"invalid reserve", 0, 1 << 40, -1, 100 * mib, 0, 0, jobs.ErrInvalid},
	} {
		t.Run(v.name, func(t *testing.T) {
			got, e := fullRenderAvailable(v.used, v.free, v.reserve, v.cap, v.head)
			if got != v.want || !errors.Is(e, v.err) {
				t.Fatalf("budget=%d err=%v want=%d %v", got, e, v.want, v.err)
			}
		})
	}
}

func TestFullRenderDiskGuardInjected(t *testing.T) {
	var free atomic.Uint64
	free.Store(100)
	var fail atomic.Bool
	ctx, stop := fullRenderDiskGuardWith(context.Background(), func() (uint64, error) {
		if fail.Load() {
			return 0, errors.New("injected stat failure")
		}
		return free.Load(), nil
	}, 50, time.Millisecond)
	free.Store(50)
	select {
	case <-ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("disk guard did not cancel")
	}
	if !errors.Is(context.Cause(ctx), assets.ErrSpace) {
		t.Fatal(context.Cause(ctx))
	}
	if got := fullRenderStop(ctx, ctx.Err(), "test"); got.State != jobs.WaitingSpace {
		t.Fatalf("%+v", got)
	}
	stop()
	free.Store(100)
	fail.Store(true)
	ctx, stop = fullRenderDiskGuardWith(context.Background(), func() (uint64, error) { return 0, errors.New("injected stat failure") }, 50, time.Millisecond)
	defer stop()
	select {
	case <-ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("disk guard did not cancel")
	}
	if got := fullRenderStop(ctx, ctx.Err(), "test"); got.State != jobs.NeedsReview {
		t.Fatalf("%+v", got)
	}
}
