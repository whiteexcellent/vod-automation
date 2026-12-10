package core

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/whiteexcellent/vod-automation/internal/jobs"
	"github.com/whiteexcellent/vod-automation/internal/resource"
)

func TestResourceSettingsHTTPPersistence(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "resource.sqlite")
	store, err := jobs.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	const host = "127.0.0.1:18765"
	server := &Server{Store: store, Bus: jobs.NewBus(), Mode: "pc", AllowedHosts: map[string]bool{host: true}}
	handler := server.Handler()
	call := func(method, route, body string, want int) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, "http://"+host+route, strings.NewReader(body))
		r.RemoteAddr = "127.0.0.1:12345"
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s %s: got %d want %d: %s", method, route, w.Code, want, w.Body.String())
		}
		return w
	}
	const route = "/api/v1/settings/resources"
	readPlan := func(w *httptest.ResponseRecorder) resource.Plan {
		t.Helper()
		var p resource.Plan
		if e := json.Unmarshal(w.Body.Bytes(), &p); e != nil {
			t.Fatal(e)
		}
		return p
	}
	if p := readPlan(call(http.MethodGet, route, "", 200)); p.Settings != resource.Default() {
		t.Fatalf("default: %+v", p)
	}
	configured := resource.Settings{Profile: "balanced", DownloadBytesPerSecond: 131072, UploadBytesPerSecond: 262144}
	data, _ := json.Marshal(configured)
	if p := readPlan(call(http.MethodPut, route, string(data), 200)); p.Settings != configured {
		t.Fatalf("save: %+v", p)
	}
	configured.Profile = "eco"
	if p := readPlan(call(http.MethodPost, route+"/profile/eco", "", 200)); p.Settings != configured || p.Threads != 1 {
		t.Fatalf("profile changes limits: %+v", p)
	}
	call(http.MethodPut, route, `{"profile":"eco","download_bytes_per_second":1,"upload_bytes_per_second":0}`, 400)
	call(http.MethodPost, route+"/profile/invalid", "", 400)
	if err = store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = jobs.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	server.Store = store
	handler = server.Handler()
	if p := readPlan(call(http.MethodGet, route, "", 200)); p.Settings != configured || p.Threads != 1 {
		t.Fatalf("restart: %+v", p)
	}
	var health struct {
		Resources resource.Plan `json:"resources"`
	}
	if err = json.Unmarshal(call(http.MethodGet, "/api/v1/health", "", 200).Body.Bytes(), &health); err != nil || health.Resources.Settings != configured {
		t.Fatalf("health: %+v %v", health, err)
	}
}
