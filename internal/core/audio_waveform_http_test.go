package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/composition"
	"github.com/whiteexcellent/vod-automation/internal/jobs"
)

func TestAudioWaveformHTTPQueueAndCancellation(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	lib, store, source, p := waveformFixture(t)
	before, err := os.ReadFile(filepath.Join(lib.Path, source.Filename))
	if err != nil {
		t.Fatal(err)
	}
	dataID, err := store.DataID(ctx)
	if err != nil {
		t.Fatal(err)
	}
	bus := jobs.NewBus()
	m := AudioWaveformJobs{Library: lib, Engine: waveformEngineFunc(func(c context.Context, path string, r composition.AudioWaveformRequest) (composition.AudioWaveformAnalysis, error) {
		if err := c.Err(); err != nil {
			return composition.AudioWaveformAnalysis{}, err
		}
		if path != filepath.Join(lib.Path, source.Filename) || r != p.request() {
			return composition.AudioWaveformAnalysis{}, errors.New("unexpected decoder source or interval")
		}
		return waveformTestAnalysis(r), nil
	})}
	server := &Server{Store: store, Library: lib, Bus: bus, Mode: "pc", InstanceID: "waveform-instance",
		AllowedHosts: map[string]bool{"127.0.0.1:8765": true},
		Capabilities: map[string]Capability{AudioWaveformKind: {Available: true}, "media_probe": {Available: true}},
		ValidateJob: func(c context.Context, r jobs.Request) error {
			if r.Kind == "media_probe" {
				return nil
			}
			return m.Validate(c, r)
		}}
	handler := server.Handler()
	call := func(method, path, body, data, instance string, status int) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, "http://127.0.0.1:8765"+path, strings.NewReader(body)).WithContext(ctx)
		r.RemoteAddr = "127.0.0.1:1234"
		r.Header.Set("Content-Type", "application/json")
		if data != "" {
			r.Header.Set("X-VOD-Data-ID", data)
		}
		if instance != "" {
			r.Header.Set("X-VOD-Instance-ID", instance)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != status {
			t.Fatalf("%s %s: status %d want %d: %s", method, path, w.Code, status, w.Body.String())
		}
		return w
	}
	post := func(body string, status int) *httptest.ResponseRecorder {
		return call(http.MethodPost, "/api/v1/jobs", body, dataID, server.InstanceID, status)
	}
	t.Run("health_resource_snapshot", func(t *testing.T) {
		var health struct {
			DataID    string `json:"data_id"`
			Resources struct {
				DataID   string `json:"data_id"`
				Revision *int64 `json:"revision"`
			} `json:"resources"`
		}
		w := call(http.MethodGet, "/api/v1/health", "", "", "", 200)
		if err := json.Unmarshal(w.Body.Bytes(), &health); err != nil || health.DataID != dataID ||
			health.Resources.DataID != dataID || health.Resources.Revision == nil || *health.Resources.Revision != 0 {
			t.Fatalf("health resource snapshot mismatch: %+v %v", health, err)
		}
	})
	jobFrom := func(w *httptest.ResponseRecorder) jobs.Job {
		t.Helper()
		var j jobs.Job
		if err := json.Unmarshal(w.Body.Bytes(), &j); err != nil || !localID.MatchString(j.ID) {
			t.Fatalf("job response: %v", err)
		}
		return j
	}
	raw, _ := json.Marshal(p)
	envelope := func(key, payload string) string {
		return `{"kind":"media_waveform","idempotency_key":"` + key + `","payload":` + payload + `}`
	}
	key := waveformRunPrefix + strings.Repeat("1", 32)
	valid := envelope(key, string(raw))
	t.Run("strict_create_and_scope", func(t *testing.T) {
		call(http.MethodPost, "/api/v1/jobs", valid, "", server.InstanceID, 409)
		call(http.MethodPost, "/api/v1/jobs", valid, dataID, "", 409)
		call(http.MethodPost, "/api/v1/jobs", valid, strings.Repeat("f", 32), server.InstanceID, 409)
		call(http.MethodPost, "/api/v1/jobs", valid, dataID, "stale-instance", 409)
		for name, malformed := range map[string]string{
			"outer_duplicate":    strings.Replace(valid, `"kind":"media_waveform"`, `"kind":"media_probe","kind":"media_waveform"`, 1),
			"outer_case":         strings.Replace(valid, `"kind"`, `"Kind"`, 1),
			"outer_schedule":     strings.TrimSuffix(valid, "}") + `,"priority":0}`,
			"outer_dependency":   strings.TrimSuffix(valid, "}") + `,"depends_on":[]}`,
			"outer_null":         strings.TrimSuffix(valid, "}") + `,"channel_id":null}`,
			"payload_duplicate":  envelope(key, strings.TrimSuffix(string(raw), "}")+`,"bins":7}`),
			"payload_case":       envelope(key, strings.Replace(string(raw), `"bins"`, `"Bins"`, 1)),
			"payload_path":       envelope(key, strings.TrimSuffix(string(raw), "}")+`,"path":"C:/outside.wav"}`),
			"invalid_run_key":    envelope("waveform-run:bad", string(raw)),
			"generic_run_key":    envelope(strings.Repeat("1", 32), string(raw)),
			"namespace_reserved": strings.Replace(valid, AudioWaveformKind, "media_probe", 1),
		} {
			t.Run(name, func(t *testing.T) { post(malformed, 400) })
		}
		bad := p
		bad.SourceSHA256 = strings.Repeat("e", 64)
		body, _ := json.Marshal(bad)
		post(envelope(key, string(body)), 409)
		server.Capabilities[AudioWaveformKind] = Capability{}
		post(valid, 422)
		server.Capabilities[AudioWaveformKind] = Capability{Available: true}
	})
	first := jobFrom(post(valid, 201))
	// Same explicit run: retransmission is idempotent, key cannot change
	// its payload. A separate run always obtains a new queue identity.
	again := jobFrom(post(valid, 200))
	if first.ID != again.ID {
		t.Fatal("same run was duplicated")
	}
	different := p
	different.Bins++
	changed, _ := json.Marshal(different)
	post(envelope(key, string(changed)), 409)
	second := jobFrom(post(envelope(waveformRunPrefix+strings.Repeat("2", 32), string(raw)), 201))
	queuedCancel := jobFrom(post(envelope(waveformRunPrefix+strings.Repeat("3", 32), string(raw)), 201))
	if first.ID == second.ID || first.ID == queuedCancel.ID || second.ID == queuedCancel.ID {
		t.Fatal("fresh runs were conflated")
	}
	t.Run("schedule_scope", func(t *testing.T) {
		path := "/api/v1/jobs/" + first.ID + "/schedule"
		body := `{"priority":1,"expected":{"priority":0}}`
		if _, err := store.SetSchedule(ctx, first.ID, jobs.Schedule{Priority: 1}, &first.Schedule); !errors.Is(err, jobs.ErrConflict) {
			t.Fatalf("generic store schedule bypassed waveform identity: %v", err)
		}
		if _, err := store.SetWaveformSchedule(ctx, first.ID, jobs.Schedule{Priority: 1}, &first.Schedule, strings.Repeat("f", 32)); !errors.Is(err, jobs.ErrConflict) {
			t.Fatalf("stale data identity accepted: %v", err)
		}
		call(http.MethodPut, path, body, "", server.InstanceID, 409)
		call(http.MethodPut, path, body, dataID, "", 409)
		call(http.MethodPut, path, body, dataID, "stale-instance", 409)
		call(http.MethodPut, path, body, strings.Repeat("f", 32), server.InstanceID, 409)
		call(http.MethodPut, path, `{"priority":1}`, dataID, server.InstanceID, 409)
		if updated := jobFrom(call(http.MethodPut, path, body, dataID, server.InstanceID, 200)); updated.Schedule.Priority != 1 {
			t.Fatalf("authorized schedule not applied: %+v", updated)
		}
		call(http.MethodPut, path, body, dataID, server.InstanceID, 409)
	})
	call(http.MethodPost, "/api/v1/jobs/"+queuedCancel.ID+"/cancel", "", dataID, "", 409)
	canceled := jobFrom(call(http.MethodPost, "/api/v1/jobs/"+queuedCancel.ID+"/cancel", "", dataID, server.InstanceID, 200))
	if canceled.State != jobs.Canceled || !canceled.CancelRequested || len(canceled.Result) != 0 {
		t.Fatalf("queued cancellation %+v", canceled)
	}

	// A true runner queue integration. The decoder adapter is a bounded
	// synthetic fixture (real FFmpeg proof belongs to its separate test).
	// Hold the second handler after its final successful lease check to
	// force the exact cancel-vs-terminal-commit race.
	ready := make(chan jobs.Outcome, 1)
	release := make(chan struct{})
	runner := &jobs.Runner{Store: store, Bus: bus, Handlers: map[string]jobs.Handler{
		AudioWaveformKind: func(c context.Context, j jobs.Job, progress func(int) error) jobs.Outcome {
			out := m.Render(c, j, progress)
			if j.ID == second.ID {
				ready <- out
				select {
				case <-release:
				case <-c.Done():
				}
			}
			return out
		},
	}}
	runDone := make(chan struct{})
	go func() { defer close(runDone); runner.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-runDone:
		case <-time.After(3 * time.Second):
			t.Error("runner did not stop")
		}
	})
	select {
	case out := <-ready:
		if out.State != jobs.Succeeded || len(out.Result) == 0 {
			t.Fatalf("fixture did not reach precommit success: %+v", out)
		}
	case <-ctx.Done():
		t.Fatal("bounded runner did not reach cancellation race")
	}
	canceled = jobFrom(call(http.MethodPost, "/api/v1/jobs/"+second.ID+"/cancel", "", dataID, server.InstanceID, 200))
	if canceled.State != jobs.Running || !canceled.CancelRequested || len(canceled.Result) != 0 {
		t.Fatalf("running cancel request %+v", canceled)
	}
	close(release)
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		j, e := store.Get(ctx, second.ID)
		if e != nil {
			t.Fatal(e)
		}
		if j.State == jobs.Canceled {
			if len(j.Result) != 0 || !j.CancelRequested {
				t.Fatalf("late cancel preserved result %+v", j)
			}
			// A tied creation timestamp can cause the second job to run
			// before the first. Await both, not an assumed queue order.
			firstDone, e := store.Get(ctx, first.ID)
			if e != nil {
				t.Fatal(e)
			}
			if firstDone.State == jobs.Succeeded {
				break
			}
			if firstDone.State != jobs.Queued && firstDone.State != jobs.Running {
				t.Fatalf("first analysis ended in %s", firstDone.State)
			}
		}
		if j.State != jobs.Running && j.State != jobs.Canceled {
			t.Fatalf("late cancel terminal state %s", j.State)
		}
		select {
		case <-deadline.C:
			t.Fatal("terminal cancellation timeout")
		case <-ticker.C:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	done := jobFrom(call(http.MethodGet, "/api/v1/jobs/"+first.ID, "", dataID, server.InstanceID, 200))
	var result AudioWaveformResult
	if done.State != jobs.Succeeded || done.CancelRequested || json.Unmarshal(done.Result, &result) != nil || result.AssetID != source.ID ||
		result.Profile != composition.AudioWaveformProfile || result.RequestedBins != p.Bins || result.SourceSHA256 != source.SHA256 {
		t.Fatalf("verified durable analysis not returned %+v", done)
	}
	result.Analysis.DecoderSHA256 = result.DecoderSHA256
	if !validAudioWaveformAnalysis(result.Analysis, p) {
		t.Fatal("persisted analysis invalid")
	}
	for _, j := range []jobs.Job{first, second, queuedCancel} {
		if _, err = store.Asset(ctx, j.ID); !errors.Is(err, jobs.ErrNotFound) {
			t.Fatal("waveform registered output artifact", err)
		}
	}
	got, err := os.ReadFile(filepath.Join(lib.Path, source.Filename))
	entries, e := os.ReadDir(lib.Path)
	if err != nil || e != nil || !bytes.Equal(got, before) || len(entries) != 1 || entries[0].Name() != source.Filename {
		t.Fatalf("waveform modified source or produced scratch: %v %v %v", err, e, entries)
	}
}
