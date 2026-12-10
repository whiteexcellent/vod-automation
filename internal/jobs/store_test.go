package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func testStore(t *testing.T) *Store {
	t.Helper()
	s, err := Open(context.Background(), filepath.Join(t.TempDir(), "test.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}
func request(key string) Request {
	return Request{Kind: "media_probe", Key: key, Payload: json.RawMessage(`{"asset_id":"a"}`)}
}

func TestIdempotencyAndFencedLifecycle(t *testing.T) {
	ctx := context.Background()
	s := testStore(t)
	a, new, err := s.Create(ctx, request("one"))
	if err != nil || !new {
		t.Fatalf("create: %+v %v %v", a, new, err)
	}
	b, new, err := s.Create(ctx, request("one"))
	if err != nil || new || a.ID != b.ID {
		t.Fatalf("duplicate: %+v %v %v", b, new, err)
	}
	conflict := request("one")
	conflict.Payload = json.RawMessage(`{"asset_id":"b"}`)
	if _, _, err = s.Create(ctx, conflict); !errors.Is(err, ErrConflict) {
		t.Fatalf("want conflict, got %v", err)
	}
	if err = s.SetPaused(ctx, true); err != nil {
		t.Fatal(err)
	}
	if _, err = s.Claim(ctx, 30*time.Second); !errors.Is(err, ErrNotFound) {
		t.Fatalf("paused claim: %v", err)
	}
	if err = s.SetPaused(ctx, false); err != nil {
		t.Fatal(err)
	}
	j, err := s.Claim(ctx, 30*time.Second)
	if err != nil || j.State != Running || j.ID != a.ID || j.Attempts != 1 {
		t.Fatalf("claim: %+v %v", j, err)
	}
	if _, _, err = s.Create(ctx, request("two")); err != nil {
		t.Fatal(err)
	}
	if _, err = s.Claim(ctx, 30*time.Second); !errors.Is(err, ErrNotFound) {
		t.Fatalf("concurrent claim: %v", err)
	}
	if err = s.Progress(ctx, j.ID, "wrong", 30); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("wrong owner: %v", err)
	}
	if err = s.Progress(ctx, j.ID, j.LeaseToken, 30); err != nil {
		t.Fatal(err)
	}
	if err = s.Progress(ctx, j.ID, j.LeaseToken, 10); err != nil {
		t.Fatal(err)
	}
	current, err := s.Get(ctx, j.ID)
	if err != nil || current.Progress != 30 {
		t.Fatalf("progress regressed: %+v %v", current, err)
	}
	if _, err = s.Cancel(ctx, j.ID); err != nil {
		t.Fatal(err)
	}
	canceled, err := s.Heartbeat(ctx, j.ID, j.LeaseToken, 30*time.Second)
	if err != nil || !canceled {
		t.Fatalf("cancel not visible: %v %v", canceled, err)
	}
	if err = s.Finish(ctx, j.ID, "wrong", Canceled, nil, ""); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("stale finish: %v", err)
	}
	if err = s.Finish(ctx, j.ID, j.LeaseToken, Canceled, nil, ""); err != nil {
		t.Fatal(err)
	}
	other, err := s.Claim(ctx, 30*time.Second)
	if err != nil || other.ID == j.ID {
		t.Fatalf("next claim: %+v %v", other, err)
	}
	if _, err = s.db.ExecContext(ctx, "UPDATE jobs SET lease_until_ms=0 WHERE id=?", other.ID); err != nil {
		t.Fatal(err)
	}
	if n, err := s.RecoverExpired(ctx); err != nil || n != 1 {
		t.Fatalf("recover %d %v", n, err)
	}
	recovered, err := s.Get(ctx, other.ID)
	if err != nil || recovered.State != NeedsReview {
		t.Fatalf("recovery: %+v %v", recovered, err)
	}
	if err = s.Finish(ctx, other.ID, other.LeaseToken, Succeeded, nil, ""); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("expired owner completed: %v", err)
	}
	if _, err = s.Claim(ctx, 30*time.Second); !errors.Is(err, ErrNotFound) {
		t.Fatalf("uncertain job automatically retried: %v", err)
	}
}

func TestConcurrentClaimAndRestart(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "persistent.sqlite")
	a, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	b, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	for _, key := range []string{"first", "second"} {
		if _, _, err = a.Create(ctx, request(key)); err != nil {
			t.Fatal(err)
		}
	}
	var wg sync.WaitGroup
	type result struct {
		j   Job
		err error
	}
	results := make(chan result, 2)
	for _, s := range []*Store{a, b} {
		wg.Add(1)
		go func(s *Store) { defer wg.Done(); j, e := s.Claim(ctx, 30*time.Second); results <- result{j, e} }(s)
	}
	wg.Wait()
	close(results)
	var claimed Job
	count := 0
	for r := range results {
		if r.err == nil {
			count++
			claimed = r.j
		} else if !errors.Is(r.err, ErrNotFound) {
			t.Fatal(r.err)
		}
	}
	if count != 1 {
		t.Fatalf("got %d claims", count)
	}
	if err = b.Finish(ctx, claimed.ID, claimed.LeaseToken, Succeeded, json.RawMessage(`{"verified":true}`), ""); err != nil {
		t.Fatal(err)
	}
	if err = a.SetPaused(ctx, true); err != nil {
		t.Fatal(err)
	}
	c, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	paused, err := c.Paused(ctx)
	if err != nil || !paused {
		t.Fatalf("pause did not persist %v %v", paused, err)
	}
	j, err := c.Get(ctx, claimed.ID)
	if err != nil || j.State != Succeeded || j.Progress != 100 {
		t.Fatalf("persisted result: %+v %v", j, err)
	}
	first, next, err := c.List(ctx, "", 1)
	if err != nil || len(first) != 1 || next == "" {
		t.Fatalf("page1: %+v %q %v", first, next, err)
	}
	second, next, err := c.List(ctx, next, 1)
	if err != nil || len(second) != 1 || next != "" || first[0].ID == second[0].ID {
		t.Fatalf("page2: %+v %q %v", second, next, err)
	}
}

func TestLeaseExpiryWhileWaitingForDatabase(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	s := testStore(t)
	_, _, err := s.Create(ctx, request("lease-contention"))
	if err != nil {
		t.Fatal(err)
	}
	j, err := s.Claim(ctx, time.Second)
	if err != nil {
		t.Fatal(err)
	}

	// Hold the store's only connection so every operation is submitted
	// under a live lease but cannot execute until that lease has expired.
	conn, err := s.db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	var expiry int64
	if err = conn.QueryRowContext(ctx, "SELECT lease_until_ms FROM jobs WHERE id=?", j.ID).Scan(&expiry); err != nil {
		t.Fatal(err)
	}
	operations := map[string]func() error{
		"heartbeat": func() error { _, err := s.Heartbeat(ctx, j.ID, j.LeaseToken, time.Minute); return err },
		"success":   func() error { return s.Finish(ctx, j.ID, j.LeaseToken, Succeeded, nil, "") },
		"failure":   func() error { return s.Finish(ctx, j.ID, j.LeaseToken, Failed, nil, "") },
	}
	type outcome struct {
		name string
		err  error
	}
	results := make(chan outcome, len(operations))
	waiters := s.db.Stats().WaitCount + int64(len(operations))
	for name, operation := range operations {
		go func() {
			results <- outcome{name, operation()}
		}()
	}
	for s.db.Stats().WaitCount < waiters && ctx.Err() == nil {
		time.Sleep(time.Millisecond)
	}
	if time.Now().UnixMilli() >= expiry || ctx.Err() != nil {
		t.Fatal("operations did not reach database before lease expiry")
	}
	time.Sleep(time.Until(time.UnixMilli(expiry).Add(5 * time.Millisecond)))
	if err = conn.Close(); err != nil {
		t.Fatal(err)
	}
	for range operations {
		result := <-results
		if !errors.Is(result.err, ErrLeaseLost) {
			t.Errorf("%s after expiry returned %v", result.name, result.err)
		}
	}
	if n, err := s.RecoverExpired(ctx); n != 1 || err != nil {
		t.Fatalf("expired task recovery: count=%d error=%v", n, err)
	}
}

func TestProjectRevisionAndChannelDedup(t *testing.T) {
	ctx := context.Background()
	s := testStore(t)
	c, err := s.CreateChannel(ctx, "kick", "Example")
	if err != nil {
		t.Fatal(err)
	}
	d, err := s.CreateChannel(ctx, "kick", "example")
	if err != nil || d.ID != c.ID {
		t.Fatalf("duplicate channel: %+v %v", d, err)
	}
	p, err := s.CreateProject(ctx, "Timeline", json.RawMessage(`{"layers":[]}`))
	if err != nil {
		t.Fatal(err)
	}
	p2, err := s.UpdateProject(ctx, p.ID, p.Name, json.RawMessage(`{"layers":[1]}`), p.Revision)
	if err != nil || p2.Revision != 2 {
		t.Fatalf("revision: %+v %v", p2, err)
	}
	if _, err = s.UpdateProject(ctx, p.ID, p.Name, p.Document, p.Revision); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale write: %v", err)
	}
}
