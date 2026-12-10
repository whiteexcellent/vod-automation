package core

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/jobs"
)

func TestWorkflowTitleIstanbul(t *testing.T) {
	spec := jobs.WorkflowSpec{Channel: "example", SourceTitle: "Source", Start: time.Date(2026, 12, 10, 22, 30, 0, 0, time.UTC), TitleTemplate: "{channel} | {source_title} | {date}"}
	title, e := workflowTitle(spec)
	if e != nil || title != "example | Source | 2026-12-11" {
		t.Fatalf("%q %v", title, e)
	}
	spec.TitleTemplate = "{unknown}"
	if _, e = workflowTitle(spec); e == nil {
		t.Fatal("unknown placeholder accepted")
	}
}

func TestCreateWorkflowDuplicatePrecedesMutableCapabilityChecks(t *testing.T) {
	ctx := context.Background()
	store, err := jobs.Open(ctx, filepath.Join(t.TempDir(), "workflow.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if _, err = store.CreateChannel(ctx, "kick", "jantoo"); err != nil {
		t.Fatal(err)
	}
	s := &Server{
		Store:        store,
		Bus:          jobs.NewBus(),
		Capabilities: map[string]Capability{"media_download": {Available: true}},
		ValidateJob:  func(context.Context, jobs.Request) error { return nil },
	}
	now := time.Now().UTC()
	spec := jobs.WorkflowSpec{
		Channel: "jantoo", SourceID: "123456789", SourceTitle: "Test VOD",
		Start: now.Add(-2 * time.Hour), End: now.Add(-time.Hour),
		URL: "https://cdn.kick.com/test.mp4", Name: "test.mp4",
	}
	request := func(p jobs.WorkflowSpec) *httptest.ResponseRecorder {
		t.Helper()
		body, marshalErr := json.Marshal(workflowInput{WorkflowSpec: p, Authorized: true})
		if marshalErr != nil {
			t.Fatal(marshalErr)
		}
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("POST", "/api/v1/workflows", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		s.createWorkflow(rec, req)
		return rec
	}
	if rec := request(spec); rec.Code != 201 {
		t.Fatalf("initial create status=%d body=%s", rec.Code, rec.Body.String())
	}
	// A retry is identity resolution, not a new create attempt. It must still
	// return the existing workflow when the provider/capability is unavailable.
	s.Capabilities["media_download"] = Capability{Available: false}
	s.ValidateJob = nil
	if rec := request(spec); rec.Code != 200 {
		t.Fatalf("exact retry status=%d body=%s", rec.Code, rec.Body.String())
	}
	changed := spec
	changed.URL = "file:///etc/passwd"
	if rec := request(changed); rec.Code != 409 {
		t.Fatalf("changed source identity status=%d body=%s", rec.Code, rec.Body.String())
	}
}
