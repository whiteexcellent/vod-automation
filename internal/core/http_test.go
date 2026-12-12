package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/assets"
	"github.com/whiteexcellent/vod-automation/internal/diagnostics"
	"github.com/whiteexcellent/vod-automation/internal/jobs"
)

func TestHTTPFailureLogDoesNotExposeRawError(t *testing.T) {
	var log bytes.Buffer
	s := &Server{Logger: slog.New(slog.NewTextHandler(&log, nil))}
	w := httptest.NewRecorder()
	s.failure(w, errors.New("fixture-secret-token /private/path provider response"))
	if w.Code != http.StatusInternalServerError || strings.Contains(log.String(), "fixture-secret-token") ||
		strings.Contains(log.String(), "/private/path") || strings.Contains(log.String(), "provider response") ||
		!strings.Contains(log.String(), "class=internal") {
		t.Fatalf("unsafe error diagnostics: %s", log.String())
	}
}

func TestDiagnosticsHealthRequiresTrustedEnablement(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		s := &Server{
			DiagnosticsHealth:  &diagnostics.HealthStore{},
			DiagnosticsEnabled: enabled,
			AllowedHosts:       map[string]bool{"127.0.0.1:8765": true},
		}
		r := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8765/api/v1/diagnostics/health", nil)
		r.Host = "127.0.0.1:8765"
		r.RemoteAddr = "127.0.0.1:1234"
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, r)
		if !enabled {
			if w.Code != http.StatusNotFound || strings.Contains(w.Body.String(), "samples") || strings.Contains(w.Body.String(), "observed_at") {
				t.Fatalf("untrusted diagnostics route was exposed: status=%d headers=%v body=%s", w.Code, w.Header(), w.Body.String())
			}
			continue
		}
		if w.Code != http.StatusOK || w.Header().Get("Cache-Control") != "no-store" || !strings.Contains(w.Body.String(), `"state":"unknown"`) {
			t.Fatalf("trusted diagnostics snapshot invalid: status=%d headers=%v body=%s", w.Code, w.Header(), w.Body.String())
		}
	}
}

func TestSupportReportRouteRequiresTrustedDiagnostics(t *testing.T) {
	calls := 0
	s := &Server{
		SupportReport: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			calls++
			w.WriteHeader(http.StatusNoContent)
		}),
		AllowedHosts: map[string]bool{"127.0.0.1:8765": true},
	}
	request := func() *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8765"+SupportReportPath, nil)
		r.Host = "127.0.0.1:8765"
		r.RemoteAddr = "127.0.0.1:1234"
		r.Header.Set("Origin", "http://127.0.0.1:8765")
		r.Header.Set("Sec-Fetch-Site", "same-origin")
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, r)
		return w
	}
	if w := request(); w.Code != http.StatusNotFound || calls != 0 {
		t.Fatalf("untrusted support-report route was exposed: status=%d calls=%d body=%s", w.Code, calls, w.Body.String())
	}
	s.DiagnosticsEnabled = true
	if w := request(); w.Code != http.StatusNotFound || calls != 0 {
		t.Fatalf("support-report route mounted without a trusted health store: status=%d calls=%d body=%s", w.Code, calls, w.Body.String())
	}
	s.DiagnosticsHealth = &diagnostics.HealthStore{}
	if w := request(); w.Code != http.StatusNoContent || calls != 1 {
		t.Fatalf("trusted support-report route was not mounted: status=%d calls=%d body=%s", w.Code, calls, w.Body.String())
	}
}

func TestHTTPAndMediaArchive(t *testing.T) {
	dir := t.TempDir()
	store, err := jobs.Open(context.Background(), filepath.Join(dir, "test.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	library, err := assets.Open(filepath.Join(dir, "media"), store, 0, 4*assets.MiB)
	if err != nil {
		t.Fatal(err)
	}
	defer library.Close()
	s := &Server{Store: store, Library: library, Bus: jobs.NewBus(), Mode: "pc", AllowedHosts: map[string]bool{"127.0.0.1:8765": true}, Capabilities: map[string]Capability{"media_probe": {Available: true}}, ValidateJob: func(context.Context, jobs.Request) error { return nil }}
	handler := s.Handler()
	req := func(method, path, body, host, origin, ct string, headers map[string]string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "http://127.0.0.1:8765"+path, strings.NewReader(body))
		r.Host = host
		r.RemoteAddr = "127.0.0.1:1234"
		r.Header.Set("Content-Type", ct)
		if origin != "" {
			r.Header.Set("Origin", origin)
		}
		for k, v := range headers {
			r.Header.Set(k, v)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w
	}
	const host = "127.0.0.1:8765"
	reg, err := store.CreateChannel(context.Background(), "kick", "fixture")
	if err != nil {
		t.Fatal(err)
	}
	channelPath := "/api/v1/channels/" + reg.ID
	if w := req("PUT", channelPath+"/tracking", `{"enabled":false,"collect_chat":false}`, host, "", "application/json", nil); w.Code != 200 {
		t.Fatalf("tracking: %d %s", w.Code, w.Body.String())
	}
	if w := req("PUT", channelPath+"/queue", `{}`, host, "", "application/json", nil); w.Code != 400 {
		t.Fatalf("invalid queue update: %d", w.Code)
	}
	if w := req("PUT", channelPath+"/queue", `{"paused":true}`, host, "", "application/json", nil); w.Code != 200 {
		t.Fatalf("channel pause: %d %s", w.Code, w.Body.String())
	}
	if w := req("POST", "/api/v1/jobs", `{"kind":"media_probe","idempotency_key":"scoped","channel_id":"`+reg.ID+`","payload":{}}`, host, "", "application/json", nil); w.Code != 201 {
		t.Fatalf("scoped job: %d %s", w.Code, w.Body.String())
	}
	if w := req("GET", channelPath+"/queue", "", host, "", "", nil); w.Code != 200 || !strings.Contains(w.Body.String(), `"paused":true`) || !strings.Contains(w.Body.String(), `"queued":1`) {
		t.Fatalf("queue snapshot: %d %s", w.Code, w.Body.String())
	}
	if w := req("GET", channelPath+"/jobs", "", host, "", "", nil); w.Code != 200 || !strings.Contains(w.Body.String(), `"channel_paused":true`) {
		t.Fatalf("scoped list: %d %s", w.Code, w.Body.String())
	}
	if w := req("GET", "/api/v1/storage/inventory", "", host, "", "", nil); w.Code != 200 {
		t.Fatalf("inventory: %d %s", w.Code, w.Body.String())
	}
	if w := req("GET", "/api/v1/health", "", "attacker.example", "", "", nil); w.Code != 403 {
		t.Fatalf("rebinding code %d", w.Code)
	}
	if w := req("POST", "/api/v1/automation/pause", "", host, "https://attacker.example", "", nil); w.Code != 403 {
		t.Fatalf("cross-origin code %d", w.Code)
	}
	if w := req("GET", "/api/v1/health", "", host, "", "", nil); w.Code != 200 {
		t.Fatalf("health: %d %s", w.Code, w.Body.String())
	}
	if w := req("POST", "/api/v1/automation/pause", "", host, "", "", map[string]string{"X-VOD-Instance-ID": "stale-instance"}); w.Code != 409 {
		t.Fatalf("stale instance mutation: %d", w.Code)
	}
	if w := req("POST", "/api/v1/projects", `{"name":"wrong data","document":{}}`, host, "", "application/json", map[string]string{"X-VOD-Data-ID": "stale-data"}); w.Code != 409 {
		t.Fatalf("stale data mutation: %d", w.Code)
	}
	if p, _, err := store.Projects(context.Background(), "", 10); err != nil || len(p) != 0 {
		t.Fatalf("stale mutation wrote a project: %+v %v", p, err)
	}
	if w := req("POST", "/api/v1/jobs", `{"kind":"youtube_upload","idempotency_key":"test","payload":{}}`, host, "", "application/json", nil); w.Code != 422 {
		t.Fatalf("unsupported job: %d", w.Code)
	}
	data := bytes.Repeat([]byte("12345678"), 1024)
	w := req("POST", "/api/v1/assets", string(data), host, "", "application/octet-stream", map[string]string{"X-Filename": "example.mp4"})
	if w.Code != 201 {
		t.Fatalf("import: %d %s", w.Code, w.Body.String())
	}
	var asset jobs.Asset
	if err = json.Unmarshal(w.Body.Bytes(), &asset); err != nil || asset.Bytes != int64(len(data)) || len(asset.SHA256) != 64 {
		t.Fatalf("asset: %+v %v", asset, err)
	}
	w = req("GET", "/api/v1/assets/"+asset.ID+"/content", "", host, "", "", map[string]string{"Range": "bytes=3-9"})
	if w.Code != http.StatusPartialContent || !bytes.Equal(w.Body.Bytes(), data[3:10]) {
		t.Fatalf("range: %d %q", w.Code, w.Body.Bytes())
	}
	dataID, err := store.DataID(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	assetPath := "/api/v1/assets/" + asset.ID
	w = req("GET", assetPath, "", host, "", "", map[string]string{"X-VOD-Data-ID": dataID})
	var current jobs.CatalogAsset
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &current) != nil || current.ID != asset.ID || current.Role != "source" || current.SHA256 != asset.SHA256 {
		t.Fatalf("current asset: %d %s", w.Code, w.Body.String())
	}
	if w = req("GET", assetPath, "", host, "", "", map[string]string{"X-VOD-Data-ID": "wrong"}); w.Code != 409 {
		t.Fatalf("stale data: %d", w.Code)
	}
	if err = os.Rename(filepath.Join(library.Path, asset.ID+".mp4"), filepath.Join(library.Path, asset.ID+".missing")); err != nil {
		t.Fatal(err)
	}
	if w = req("GET", assetPath, "", host, "", "", nil); w.Code != 404 {
		t.Fatalf("missing physical output: %d %s", w.Code, w.Body.String())
	}
	if err = os.Rename(filepath.Join(library.Path, asset.ID+".missing"), filepath.Join(library.Path, asset.ID+".mp4")); err != nil {
		t.Fatal(err)
	}
	w = req("POST", "/api/v1/assets", "not allowed", host, "", "application/octet-stream", map[string]string{"X-Filename": "script.html"})
	if w.Code != 400 {
		t.Fatalf("file allowlist: %d", w.Code)
	}
	if w = req("POST", "/api/v1/jobs", `{"kind":"media_probe","idempotency_key":"one","payload":{}}`, host, "", "application/json", nil); w.Code != 201 {
		t.Fatalf("create: %d %s", w.Code, w.Body.String())
	}
	if w = req("POST", "/api/v1/jobs", `{"kind":"media_probe","idempotency_key":"one","payload":{}}`, host, "", "application/json", nil); w.Code != 200 {
		t.Fatalf("idempotent create: %d %s", w.Code, w.Body.String())
	}
	var job jobs.Job
	if err := json.Unmarshal(w.Body.Bytes(), &job); err != nil {
		t.Fatal(err)
	}
	url := "/api/v1/jobs/" + job.ID + "/schedule"
	for _, tc := range []struct {
		body   string
		status int
	}{
		{`{}`, 400}, {`{"priority":2}`, 400}, {`{"priority":1,"not_before":"tomorrow"}`, 400},
		{`{"priority":1,"expected":{}}`, 400}, {`{"priority":1,"expected":{"priority":null}}`, 400},
		{`{"priority":1,"not_before":"2035-01-01T12:00:00+03:00","expected":{"priority":0}}`, 200},
		{`{"priority":0,"expected":{"priority":0}}`, 409},
	} {
		if result := req("PUT", url, tc.body, host, "", "application/json", nil); result.Code != tc.status {
			t.Fatalf("schedule %s: %d %s", tc.body, result.Code, result.Body.String())
		}
	}
	w = req("GET", "/api/v1/jobs/"+job.ID, "", host, "", "", nil)
	if err := json.Unmarshal(w.Body.Bytes(), &job); err != nil || job.Priority != 1 || job.NotBefore == nil || job.NotBefore.Format(time.RFC3339) != "2035-01-01T09:00:00Z" {
		t.Fatalf("stored plan: %s, %v", w.Body.String(), err)
	}
}
