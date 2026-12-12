package jobs

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/resource"
	"github.com/whiteexcellent/vod-automation/internal/transferbudget"
)

func TestLocalDownloadBudgetScopeRevisionLeaseAndRestart(t *testing.T) {
	ctx := context.Background()
	s, path := budgetTestStore(t)
	budgetTestStart(t, s) // isolated fixture activation, never production startup
	other, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	a := queueChannel(t, s, "alpha")
	b := queueChannel(t, s, "bravo")
	first := resourceAdmissionJob(t, s, a.ID, "media_download", "scoped-first", 1)
	second := resourceAdmissionJob(t, s, b.ID, "media_hls_download", "scoped-second", 0)
	j, admission, err := s.claimForRunner(ctx, time.Minute, true)
	if err != nil || j.ID != first.ID || admission == nil {
		t.Fatalf("scoped claim: %v", err)
	}
	bound := resourceAdmissionContext(ctx, admission)
	if !LocalDownloadBudgetOptedIn(bound, j) {
		t.Fatal("runner did not propagate local scope")
	}
	forged := j
	forged.ChannelID = b.ID
	if hooks, err := s.NewLocalDownloadBudgetHooks(bound, forged, 0); hooks != nil || !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("foreign channel accepted: %v", err)
	}
	hooks, err := s.NewLocalDownloadBudgetHooks(bound, j, 0)
	if err != nil || hooks == nil {
		t.Fatal(err)
	}
	payload := bytes.Repeat([]byte{0x31}, 64)
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		_, _ = w.Write(payload)
	}))
	defer server.Close()
	readBody := func(c context.Context, h *transferbudget.Hooks) (*transferbudget.Reservation, int64) {
		t.Helper()
		grant, err := h.Begin(c, resource.Download, 128)
		if err != nil || grant.Grant.Bytes != 128 {
			t.Fatalf("bounded reservation: %v", err)
		}
		req, err := http.NewRequestWithContext(grant.Context, http.MethodGet, server.URL, nil)
		if err != nil {
			grant.Cancel()
			t.Fatal(err)
		}
		resp, err := server.Client().Do(req)
		if err != nil {
			grant.Cancel()
			t.Fatal(err)
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, grant.Grant.Bytes))
		closeErr := resp.Body.Close()
		if readErr != nil || closeErr != nil || !bytes.Equal(body, payload) {
			grant.Cancel()
			t.Fatalf("bounded body: %v %v", readErr, closeErr)
		}
		return grant, int64(len(body))
	}
	measured, n := readBody(bound, hooks)
	defer measured.Cancel()
	// A second reservation simulates a crash before exact payload facts
	// become available. Never release it as zero on that assumption.
	unresolved, err := hooks.Begin(bound, resource.Download, 32)
	if err != nil {
		t.Fatal(err)
	}
	defer unresolved.Cancel()
	settings := resource.Default()
	settings.Transfer.DailyBytes = 4096
	if err = other.SetResources(ctx, settings); err != nil {
		t.Fatal(err)
	}
	if r, err := hooks.Begin(bound, resource.Download, 64); r != nil || !errors.Is(err, transferbudget.ErrDenied) {
		t.Fatalf("local scope obtained global quota authority: %v", err)
	}
	// Measurement from the already committed grant remains valid despite
	// the settings revision changing before its settlement.
	if err = measured.Finish(n); err != nil {
		t.Fatal(err)
	}
	measured.Cancel()
	if err = other.SetResources(ctx, resource.Default()); err != nil {
		t.Fatal(err)
	}
	if r, err := hooks.Begin(bound, resource.Download, 64); r != nil || !errors.Is(err, transferbudget.ErrDenied) {
		t.Fatalf("ABA policy change reused stale scope: %v", err)
	}
	if h, err := s.NewLocalDownloadBudgetHooks(bound, j, 0); h != nil || !errors.Is(err, ErrResourceAdmissionChanged) {
		t.Fatalf("old runner admission issued replacement hooks: %v", err)
	}
	// Expire and recover the lease in SQLite, rather than relying on a
	// process-local mutex. No new session or body is opened for this job.
	if _, err = other.db.ExecContext(ctx, "UPDATE jobs SET lease_until_ms=0 WHERE id=?", j.ID); err != nil {
		t.Fatal(err)
	}
	if n, err := other.RecoverExpired(ctx); err != nil || n != 1 {
		t.Fatalf("recover expired: %d %v", n, err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if err = reopened.SettleResourceBudget(ctx, j.ID, j.LeaseToken, unresolved.Grant.OperationID, 0); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("expired owner released uncertainty: %v", err)
	}
	prior, err := reopened.Get(ctx, j.ID)
	if err != nil || prior.State != NeedsReview {
		t.Fatalf("expired job was not quarantined: %v", err)
	}
	// Fixture supplies the trusted checkpoint authorization. The ledger
	// must independently refuse a replacement transfer with uncertain bytes.
	if _, err = reopened.ResumeDownload(ctx, prior, DownloadResumeCheckpoint); err != nil {
		t.Fatal(err)
	}
	resumed, admission, err := reopened.claimForRunner(ctx, time.Minute, true)
	if err != nil || resumed.ID != first.ID || resumed.Attempts != 2 || !resumed.DownloadResumeRequired {
		t.Fatalf("same-job claim: %v", err)
	}
	if h, err := reopened.NewLocalDownloadBudgetHooks(resourceAdmissionContext(ctx, admission), resumed, 0); h != nil || !errors.Is(err, ErrResourceBudgetUnresolved) {
		t.Fatalf("restart forgot outstanding reservation: %v", err)
	}
	if err = reopened.Finish(ctx, resumed.ID, resumed.LeaseToken, NeedsReview, nil, "unresolved reservation"); err != nil {
		t.Fatal(err)
	}
	next, admission, err := reopened.claimForRunner(ctx, time.Minute, true)
	if err != nil || next.ID != second.ID || next.ChannelID != b.ID {
		t.Fatalf("other channel starved: %v", err)
	}
	nextCtx := resourceAdmissionContext(ctx, admission)
	nextHooks, err := reopened.NewLocalDownloadBudgetHooks(nextCtx, next, 0)
	if err != nil {
		t.Fatal(err)
	}
	nextGrant, nextBytes := readBody(nextCtx, nextHooks)
	defer nextGrant.Cancel()
	if err = nextGrant.Finish(nextBytes); err != nil {
		t.Fatal(err)
	}
	nextGrant.Cancel()
	if err = reopened.Finish(ctx, next.ID, next.LeaseToken, Succeeded, nil, ""); err != nil {
		t.Fatal(err)
	}
	for _, expected := range []struct {
		job, op, channel string
		actual           *int64
	}{{first.ID, measured.Grant.OperationID, a.ID, &n},
		{first.ID, unresolved.Grant.OperationID, a.ID, nil},
		{second.ID, nextGrant.Grant.OperationID, b.ID, &nextBytes}} {
		row, err := reopened.GetResourceBudgetChunk(ctx, expected.job, expected.op)
		if err != nil || row.ChannelID != expected.channel ||
			(row.ActualBytes == nil) != (expected.actual == nil) ||
			(expected.actual != nil && *row.ActualBytes != *expected.actual) {
			t.Fatalf("durable measured/uncertain evidence changed: %v", err)
		}
	}
	status, err := reopened.ResourceBudgetStatus(ctx)
	if err != nil || status.Rows != 3 || requests.Load() != 2 {
		t.Fatalf("duplicate body or ledger effect: rows=%d requests=%d err=%v", status.Rows, requests.Load(), err)
	}
}

func TestLocalDownloadBudgetScopeRejectsChangedDataIdentity(t *testing.T) {
	ctx := context.Background()
	s, _ := budgetTestStore(t)
	budgetTestStart(t, s)
	created := resourceAdmissionJob(t, s, "", "media_download", "data-identity", 0)
	j, admission, err := s.claimForRunner(ctx, time.Minute, true)
	if err != nil || j.ID != created.ID {
		t.Fatal(err)
	}
	bound := resourceAdmissionContext(ctx, admission)
	hooks, err := s.NewLocalDownloadBudgetHooks(bound, j, 0)
	if err != nil {
		t.Fatal(err)
	}
	id, err := randomID()
	if err != nil {
		t.Fatal(err)
	}
	// Isolated fault injection, not a restore/reset API.
	if _, err = s.db.ExecContext(ctx, "UPDATE settings SET value=? WHERE key='data_id_v1'", id); err != nil {
		t.Fatal(err)
	}
	if grant, err := hooks.Begin(bound, resource.Download, 64); grant != nil || !errors.Is(err, transferbudget.ErrUncertain) {
		t.Fatalf("changed database identity reused old scope: %v", err)
	}
	status, err := s.ResourceBudgetStatus(ctx)
	if err != nil || status.Rows != 0 {
		t.Fatalf("identity failure mutated ledger: %v", err)
	}
}
