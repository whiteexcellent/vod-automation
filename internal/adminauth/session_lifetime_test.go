package adminauth

import (
	"context"
	"net/http"
	"sync"
	"testing"
	"time"
)

func assertDone(t *testing.T, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(3 * time.Second):
		t.Fatal("revocation/expiry signal not delivered")
	}
}
func TestRevokeAfterRateExhaustion(t *testing.T) {
	m, _, credential, _ := fixture(t, testConfig())
	g := login(t, m, credential)
	lease, err := m.Authorize(authReq(http.MethodGet, g))
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i < APIPeerRate; i++ {
		if _, err = m.Authorize(authReq(http.MethodGet, g)); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < APIPeerRate; i++ {
		r := authReq(http.MethodGet, g)
		r.RemoteAddr = "[::1]:1234"
		if _, err = m.Authorize(r); err != nil {
			t.Fatal(err)
		}
	}
	_, err = m.Authorize(authReq(http.MethodGet, g))
	assertErr(t, err, ErrRateLimited)
	bad := authReq(http.MethodPost, g)
	bad.Header.Del(CSRFHeader)
	assertErr(t, m.Revoke(bad), ErrRateLimited)
	if err = m.Recheck(lease); err != nil {
		t.Fatal(err)
	}
	if err = m.Revoke(authReq(http.MethodPost, g)); err != nil {
		t.Fatal("valid revoke blocked", err)
	}
	assertDone(t, lease.Done())
	assertErr(t, m.Recheck(lease), ErrUnauthorized)
	assertErr(t, m.Revoke(authReq(http.MethodPost, g)), ErrRateLimited)
}

func TestLeaseWatchInvalidation(t *testing.T) {
	for _, action := range []string{"revoke", "rotate", "close", "parent_cancel", "expiry", "wall_regression"} {
		t.Run(action, func(t *testing.T) {
			record, credential, err := Enroll()
			if err != nil {
				t.Fatal(err)
			}
			var mu sync.Mutex
			now := time.Now()
			m, err := newManager(record, testConfig(), func() time.Time { mu.Lock(); defer mu.Unlock(); return now })
			if err != nil {
				t.Fatal(err)
			}
			defer m.Close()
			g := login(t, m, credential)
			lease, err := m.Authorize(authReq(http.MethodGet, g))
			if err != nil {
				t.Fatal(err)
			}
			parent, stop := context.WithCancel(context.Background())
			defer stop()
			ctx, cancel, err := m.Watch(parent, lease)
			if err != nil {
				t.Fatal(err)
			}
			defer cancel()
			switch action {
			case "revoke":
				if err = m.Revoke(authReq(http.MethodPost, g)); err != nil {
					t.Fatal(err)
				}
			case "rotate":
				if _, err = m.Rotate(authReq(http.MethodPost, g)); err != nil {
					t.Fatal(err)
				}
			case "close":
				m.Close()
			case "parent_cancel":
				stop()
			case "expiry":
				mu.Lock()
				now = now.Add(testConfig().IdleTTL).Round(0)
				mu.Unlock()
			case "wall_regression":
				mu.Lock()
				now = now.Add(-time.Second).Round(0)
				mu.Unlock()
			}
			assertDone(t, ctx.Done())
			if action != "parent_cancel" {
				assertDone(t, lease.Done())
			} else if err = m.Recheck(lease); err != nil {
				t.Fatal("caller cancellation revoked session", err)
			}
		})
	}
}
func TestLeaseWatchCapacity(t *testing.T) {
	m, _, credential, _ := fixture(t, testConfig())
	g := login(t, m, credential)
	l, err := m.Authorize(authReq(http.MethodGet, g))
	if err != nil {
		t.Fatal(err)
	}
	var contexts []context.Context
	for i := 0; i < MaxLeaseWatchers; i++ {
		ctx, cancel, err := m.Watch(context.Background(), l)
		if err != nil {
			t.Fatal(err)
		}
		defer cancel()
		contexts = append(contexts, ctx)
	}
	if _, _, err = m.Watch(context.Background(), l); err != ErrCapacity {
		t.Fatal("watch capacity not enforced", err)
	}
	m.Close()
	for _, ctx := range contexts {
		assertDone(t, ctx.Done())
	}
	assertDone(t, Lease{}.Done())
}
func TestDualClockPredicates(t *testing.T) {
	now := time.Now()
	if !clockRegressed(now.Add(-time.Nanosecond), now) || !clockRegressed(now.Add(-time.Second).Round(0), now) {
		t.Fatal("clock regression ignored")
	}
	if deadlineReached(now, now.Add(time.Second)) || !deadlineReached(now.Add(time.Second), now.Add(time.Second)) ||
		!deadlineReached(now.Add(time.Hour).Round(0), now.Add(time.Minute)) {
		t.Fatal("deadline reached check failed")
	}
}
