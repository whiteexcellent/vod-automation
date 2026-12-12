package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/diagnostics"
	"github.com/whiteexcellent/vod-automation/internal/jobs"
)

func TestDiagnosticJobOperationAndOutcomeMappings(t *testing.T) {
	for _, tc := range []struct {
		kind string
		want diagnostics.Operation
	}{
		{"youtube_upload", diagnostics.Provider},
		{jobs.ChannelArchiveKind, diagnostics.Archive},
		{"workflow_render", diagnostics.Workflow},
		{"vod_workflows", diagnostics.Workflow},
		{"media_export", diagnostics.Media},
		{"multitrack_mix", diagnostics.Media},
		{"composition_export", diagnostics.Media},
		{"chat_overlay", diagnostics.Media},
		{"audio_waveform", diagnostics.Media},
		{"unknown_job", diagnostics.Queue},
	} {
		if got := diagnosticOperationForJob(tc.kind); got != tc.want {
			t.Errorf("operation for %q = %v, want %v", tc.kind, got, tc.want)
		}
	}
	for _, tc := range []struct {
		state jobs.State
		want  diagnostics.Code
	}{
		{jobs.Succeeded, diagnostics.Completed},
		{jobs.Canceled, diagnostics.Interrupted},
		{jobs.NeedsReview, diagnostics.NeedsReview},
		{jobs.WaitingSpace, diagnostics.QuotaExceeded},
		{jobs.Failed, diagnostics.Failed},
		{jobs.Queued, diagnostics.Rejected},
	} {
		if got := diagnosticCodeForOutcome(jobs.Outcome{State: tc.state}); got != tc.want {
			t.Errorf("code for %q = %v, want %v", tc.state, got, tc.want)
		}
	}
}

func TestWrapDiagnosticsHandlerRecordsBoundedLifecycleAndPanic(t *testing.T) {
	ctx := context.Background()
	d := openDiagnosticsRuntime(ctx, privateDiagnosticsDir(t))
	if !d.Trusted() {
		t.Fatal("synthetic diagnostics runtime was not trusted")
	}
	defer d.Close()

	d.RecordCorrelated(diagnostics.Provider, diagnostics.Started, diagnostics.Correlation{})
	if got := d.Log.Stats().Retained; got != 0 {
		t.Fatalf("zero correlation was recorded: %d", got)
	}
	job := jobs.Job{ID: "sensitive-job-id", Payload: json.RawMessage(`{"secret":"private-payload"}`)}
	wrapped := wrapDiagnosticsHandler(d, "youtube_upload", func(context.Context, jobs.Job, func(int) error) jobs.Outcome {
		return jobs.Outcome{State: jobs.Succeeded}
	})
	if got := wrapped(ctx, job, nil); got.State != jobs.Succeeded {
		t.Fatalf("handler outcome changed: %+v", got)
	}
	snapshot, err := d.Log.Snapshot(diagnostics.Selection{Operations: diagnostics.Mask(diagnostics.Provider), MaxEvents: 8})
	if err != nil || len(snapshot.Events) != 2 || snapshot.Events[0].Code != "started" || snapshot.Events[1].Code != "completed" {
		t.Fatalf("provider lifecycle not recorded: %+v err=%v", snapshot, err)
	}

	panicWrapped := wrapDiagnosticsHandler(d, "media_export", func(context.Context, jobs.Job, func(int) error) jobs.Outcome {
		panic("secret panic text must not enter diagnostics")
	})
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("test handler panic was not propagated to Runner boundary")
			}
		}()
		panicWrapped(ctx, job, nil)
	}()
	media, err := d.Log.Snapshot(diagnostics.Selection{Operations: diagnostics.Mask(diagnostics.Media), MaxEvents: 8})
	if err != nil || len(media.Events) != 2 || media.Events[0].Code != "started" || media.Events[1].Code != "needs_review" {
		t.Fatalf("panic lifecycle not quarantined: %+v err=%v", media, err)
	}
	raw, err := json.Marshal(struct {
		Provider diagnostics.Snapshot `json:"provider"`
		Media    diagnostics.Snapshot `json:"media"`
	}{snapshot, media})
	if err != nil || strings.Contains(string(raw), "sensitive-job-id") || strings.Contains(string(raw), "private-payload") || strings.Contains(string(raw), "secret panic text") {
		t.Fatalf("diagnostics exposed job data: %s err=%v", raw, err)
	}
}

func TestDiagnosticsRuntimeCloseSerializesWithWritersAndReportHandler(t *testing.T) {
	d := openDiagnosticsRuntime(context.Background(), privateDiagnosticsDir(t))
	if !d.Trusted() {
		t.Fatal("synthetic diagnostics runtime was not trusted")
	}
	corr, err := diagnostics.NewCorrelation()
	if err != nil {
		t.Fatal(err)
	}
	d.RecordCorrelated(diagnostics.Core, diagnostics.Started, corr)
	if d.Log.Stats().Retained != 1 {
		t.Fatal("initial correlated event was not recorded")
	}

	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			for j := 0; j < 16; j++ {
				d.RecordCorrelated(diagnostics.Queue, diagnostics.Completed, corr)
			}
		}()
	}
	close(start)
	entered := make(chan struct{})
	release := make(chan struct{})
	handlerDone := make(chan struct{})
	guarded := d.guardHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(entered)
		<-release
		w.WriteHeader(http.StatusNoContent)
		close(handlerDone)
	}))
	go guarded.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "http://127.0.0.1/support-report", nil))
	<-entered
	closeDone := make(chan error, 1)
	go func() { closeDone <- d.Close() }()
	time.Sleep(25 * time.Millisecond)
	select {
	case closeErr := <-closeDone:
		t.Fatalf("Close did not wait for an in-flight support report: %v", closeErr)
	default:
	}
	close(release)
	<-handlerDone
	if err = <-closeDone; err != nil {
		t.Fatal(err)
	}
	wg.Wait()
	if d.Trusted() {
		t.Fatal("closed diagnostics runtime remained trusted")
	}
	retained := d.Log.Stats().Retained
	d.RecordCorrelated(diagnostics.Core, diagnostics.Completed, corr)
	d.Record(context.Background(), diagnostics.Core, diagnostics.Completed)
	if d.Log.Stats().Retained != retained {
		t.Fatal("closed diagnostics runtime accepted a late write")
	}
	if err = d.Close(); err != nil {
		t.Fatalf("Close is not idempotent: %v", err)
	}

	calls := 0
	guarded = d.guardHandler(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls++ }))
	w := httptest.NewRecorder()
	guarded.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "http://127.0.0.1/support-report", nil))
	if w.Code != http.StatusServiceUnavailable || calls != 0 {
		t.Fatalf("closed runtime served support report: status=%d calls=%d", w.Code, calls)
	}
}
