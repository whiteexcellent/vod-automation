package core

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/assets"
	"github.com/whiteexcellent/vod-automation/internal/jobs"
)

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
