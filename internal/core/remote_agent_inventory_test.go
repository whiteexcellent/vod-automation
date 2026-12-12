package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/jobs"
	"github.com/whiteexcellent/vod-automation/internal/remote"
)

func TestAgentRecoveryPagedInventoryAndExactDetail(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	lib, job, lease, payload := agentRecoveryFixture(t)
	payload.Name = "fixture.ts"
	job.Payload, _ = json.Marshal(payload)
	lease.Job = job
	req, err := agentDownloadRequest(lib, job, payload)
	if err != nil {
		t.Fatal(err)
	}
	dir, err := agentRecoveryDirectory(lib)
	if err != nil {
		t.Fatal(err)
	}
	record, err := newAgentRecoveryRecord(ctx, lib, lease, payload, req, false)
	if err != nil {
		t.Fatal(err)
	}
	record, err = saveAgentRecovery(ctx, lib, job, record, 0)
	if err != nil {
		t.Fatal(err)
	}
	data := agentProcessFixtureBytes()
	if _, _, err = agentRecoveryPublishedFixture(ctx, req, data); err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{job.ID: true}
	// Both previous global inventory limits are exceeded. The additional
	// journals deliberately have no spool, so the advisory page cannot claim
	// source verification or trigger a source fetch.
	for i := 0; i < 140; i++ {
		id, e := remote.NewAttemptID()
		if e != nil {
			t.Fatal(e)
		}
		j := job
		j.ID = id
		r := record
		r.JobID = id
		r.SpoolFilename = remoteAssetID(j) + ".ts"
		b, e := json.Marshal(r)
		if e != nil || !validAgentRecoveryRecord(r) {
			t.Fatal("invalid journal fixture", e)
		}
		if e = os.WriteFile(filepath.Join(dir, agentRecoveryFilename(j)), b, 0600); e != nil {
			t.Fatal(e)
		}
		want[id] = true
	}
	for i := 0; i < 1030; i++ {
		if err = os.WriteFile(filepath.Join(dir, fmt.Sprintf("unrelated-%04d", i)), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err = os.WriteFile(filepath.Join(dir, ".invalid.agent-recovery.json"), []byte(`{"broken":true}`), 0600); err != nil {
		t.Fatal(err)
	}
	a := &Agent{ResumableLibrary: lib, Credentials: remote.Credentials{Device: remote.Device{ID: job.OwnerID, Scope: job.Scope}}}
	a.set("idle", "", 0, false)
	defer func() { a.recoveryInventoryMu.Lock(); a.closeRecoveryInventory(); a.recoveryInventoryMu.Unlock() }()
	seen := map[string]bool{}
	var cursor string
	invalid := 0
	for n := 0; n < 8; n++ {
		page, e := a.RecoveryStatusPage(ctx, cursor)
		if e != nil || !page.Advisory || len(page.Jobs) > 128 || page.Complete != (page.NextCursor == "") {
			t.Fatalf("page %d: %+v %v", n, page, e)
		}
		if cursor != "" {
			if _, e = a.RecoveryStatusPage(ctx, cursor); !errors.Is(e, jobs.ErrConflict) {
				t.Fatalf("cursor replay: %v", e)
			}
		}
		for _, r := range page.Jobs {
			if r.RecoveryAvailable || r.SourceVerified || r.SpoolVerified {
				t.Fatal("advisory page claimed verified local bytes")
			}
			if r.JobID == "" {
				if r.Phase != "needs_review" || r.Reason != "local_checkpoint_invalid" {
					t.Fatal("invalid journal not identified")
				}
				invalid++
				continue
			}
			if seen[r.JobID] || !want[r.JobID] || r.Reason != "inspect_exact_job" {
				t.Fatalf("unexpected advisory row %+v", r)
			}
			seen[r.JobID] = true
		}
		if page.Complete {
			break
		}
		cursor = page.NextCursor
	}
	if len(seen) != len(want) || invalid != 1 || a.recoveryInventory != nil {
		t.Fatalf("incomplete scan: %d/%d invalid=%d", len(seen), len(want), invalid)
	}
	// Inspect an exact journal independently of directory size. The Agent
	// has no coordinator transport: neither endpoint may contact a provider.
	status, err := a.RecoveryStatus(ctx, job.ID)
	if err != nil || !status.RecoveryAvailable || !status.SourceVerified || !status.SpoolVerified || status.Reason != "published_receipt_pending_recovery" {
		t.Fatalf("detail: %+v %v", status, err)
	}
	missing, err := remote.NewAttemptID()
	if err != nil {
		t.Fatal(err)
	}
	if _, err = a.RecoveryStatus(ctx, missing); !errors.Is(err, jobs.ErrNotFound) {
		t.Fatalf("missing exact record: %v", err)
	}
	foreign := &Agent{ResumableLibrary: lib, Credentials: remote.Credentials{Device: remote.Device{ID: missing, Scope: job.Scope}}}
	if _, err = foreign.RecoveryStatus(ctx, job.ID); !errors.Is(err, jobs.ErrConflict) {
		t.Fatalf("foreign device inspected exact record: %v", err)
	}
	// Verify actual local HTTP route envelopes, with no changed legacy shape.
	mux := http.NewServeMux()
	server := &Server{Agent: a}
	server.registerRemote(mux)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/remote/agent/recovery-page", nil))
	var pageEnvelope struct {
		Capability string      `json:"capability"`
		Agent      AgentStatus `json:"agent"`
		AgentRecoveryPage
	}
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &pageEnvelope) != nil || pageEnvelope.Capability != AgentRecoveryCapability || !pageEnvelope.Advisory || pageEnvelope.NextCursor == "" || pageEnvelope.Agent.DeviceID != job.OwnerID {
		t.Fatalf("page route: HTTP %d %+v", w.Code, pageEnvelope)
	}
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/remote/agent/"+job.ID+"/recovery", nil))
	var detailEnvelope struct {
		Capability string              `json:"capability"`
		Job        AgentRecoveryStatus `json:"job"`
	}
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &detailEnvelope) != nil || detailEnvelope.Capability != AgentRecoveryCapability || detailEnvelope.Job != status {
		t.Fatalf("detail route: HTTP %d %+v", w.Code, detailEnvelope)
	}
	// Expired and superseded cursors do not advance the new scan.
	a.recoveryInventoryMu.Lock()
	a.recoveryInventory.expires = time.Now().Add(-time.Second)
	a.recoveryInventoryMu.Unlock()
	if _, err = a.RecoveryStatusPage(ctx, pageEnvelope.NextCursor); !errors.Is(err, jobs.ErrConflict) {
		t.Fatalf("expired cursor accepted: %v", err)
	}
	data[len(data)-1] ^= 1
	if err = os.WriteFile(req.Destination, data, 0600); err != nil {
		t.Fatal(err)
	}
	status, err = a.RecoveryStatus(ctx, job.ID)
	if err != nil || status.RecoveryAvailable || status.Phase != "needs_review" {
		t.Fatalf("tampered local spool accepted: %+v %v", status, err)
	}
}
