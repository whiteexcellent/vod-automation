package core

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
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

func TestResourceSettingsHTTPVersionedPatch(t *testing.T) {
	ctx := context.Background()
	store, err := jobs.Open(ctx, filepath.Join(t.TempDir(), "versioned.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	const host = "127.0.0.1:18765"
	s := &Server{Store: store, Bus: jobs.NewBus(), Mode: "pc", InstanceID: "test-resource", AllowedHosts: map[string]bool{host: true}}
	h := s.Handler()
	const path = "/api/v1/settings/resources"
	id, err := store.DataID(ctx)
	if err != nil {
		t.Fatal(err)
	}
	call := func(method, path, body, dataID, contentType string, status int) resource.VersionedPlan {
		t.Helper()
		r := httptest.NewRequest(method, "http://"+host+path, strings.NewReader(body))
		r.RemoteAddr = "127.0.0.1:12345"
		r.Header.Set("Content-Type", contentType)
		if dataID != "" {
			r.Header.Set("X-VOD-Data-ID", dataID)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != status {
			t.Fatalf("%s %s: got %d want %d: %s", method, body, w.Code, status, w.Body.String())
		}
		var p resource.VersionedPlan
		if status == 200 {
			if err := json.Unmarshal(w.Body.Bytes(), &p); err != nil || p.DataID != id {
				t.Fatalf("versioned response %+v: %v", p, err)
			}
		}
		return p
	}
	get := func() resource.VersionedPlan { return call("GET", path, "", "", "", 200) }
	put := func(body, dataID string, status int) resource.VersionedPlan {
		return call("PUT", path, body, dataID, "application/json", status)
	}
	if p := get(); p.Revision != 0 || p.Settings != resource.Default() {
		t.Fatalf("default: %+v", p)
	}
	p := put(`{"expected_revision":0,"profile":"custom","custom":{"threads":4,"concurrent_jobs":2,"proxy_height":480,"process_priority":"idle"},"transfer":{"daily_bytes":1234,"monthly_bytes":5678,"time_zone":"Europe/Istanbul","window_enabled":true,"start_minute":60,"end_minute":120,"block_metered":true,"live_bytes_per_second":65536}}`, id, 200)
	if p.Revision != 1 || p.Custom.Threads != 4 || p.Transfer.DailyBytes != 1234 || p.ConcurrentJobs != 2 || p.ProcessPriority != "idle" || p.ProxyHeight != 480 {
		t.Fatalf("modern save: %+v", p)
	}
	before := p.Settings
	p = put(`{"profile":"eco","download_bytes_per_second":131072}`, "", 200)
	before.Profile, before.DownloadBytesPerSecond = "eco", 131072
	if p.Revision != 2 || p.Settings != before {
		t.Fatalf("legacy save: %+v want %+v", p, before)
	}
	put(`{"expected_revision":1,"profile":"eco"}`, id, 409) // stale no-op
	put(`{"expected_revision":2,"profile":"eco"}`, strings.Repeat("f", 32), 409)
	put(`{"expected_revision":2,"profile":"eco"}`, "", 400)
	for _, body := range []string{
		`{"profile":"eco","profile":"eco"}`, `{"Profile":"eco"}`, `{"profile":null}`,
		`{"profile":"eco","custom":{"threads":0}}`, `{"transfer":{"daily_bytes":0}}`,
		`{"expected_revision":2,"transfer":{"daily_bytes":null}}`,
		`{"expected_revision":2,"custom":{"threads":0,"threads":1}}`,
		`{"expected_revision":2,"transfer":{"end_minute":60}}`,
		`{"expected_revision":2,"transfer":{"time_zone":"Not/A_Zone"}}`,
		`{"expected_revision":2,"unknown":true}`, `{"expected_revision":2}`,
		`{"profile":"eco"} {}`, `{"profile":"eco"}` + strings.Repeat(" ", resource.MaxSettingsJSONBytes),
	} {
		put(body, id, 400)
	}
	call("PUT", path, `{"profile":"eco"}`, id, "text/plain", 400)
	duplicate := httptest.NewRequest("PUT", "http://"+host+path, strings.NewReader(`{"expected_revision":2,"profile":"balanced"}`))
	duplicate.RemoteAddr = "127.0.0.1:12345"
	duplicate.Header.Set("Content-Type", "application/json")
	duplicate.Header.Add("X-VOD-Data-ID", id)
	duplicate.Header.Add("X-VOD-Data-ID", strings.Repeat("f", 32))
	duplicateResponse := httptest.NewRecorder()
	h.ServeHTTP(duplicateResponse, duplicate)
	if duplicateResponse.Code != 400 {
		t.Fatalf("ambiguous data ID accepted: %d", duplicateResponse.Code)
	}
	if got := get(); got != p {
		t.Fatalf("invalid edits changed snapshot: %+v vs %+v", got, p)
	}
	if got := put(`{"expected_revision":2,"profile":"eco"}`, id, 200); got != p {
		t.Fatalf("fresh no-op advanced revision: %+v", got)
	}
	p = call("POST", path+"/profile/balanced", "", id, "", 200)
	before.Profile = "balanced"
	if p.Revision != 3 || p.Settings != before {
		t.Fatalf("tray change: %+v", p)
	}
	p = put(`{"expected_revision":3,"custom":{"threads":0},"transfer":{"daily_bytes":0,"block_metered":false,"time_zone":""},"download_bytes_per_second":0}`, id, 200)
	before.Custom.Threads, before.Transfer.DailyBytes, before.Transfer.BlockMetered, before.Transfer.TimeZone, before.DownloadBytesPerSecond = 0, 0, false, "", 0
	if p.Revision != 4 || p.Settings != before || get() != p {
		t.Fatalf("explicit clear: %+v", p)
	}
}

func TestResourceSettingsHTTPHealthVersioned(t *testing.T) {
	ctx := context.Background()
	store, err := jobs.Open(ctx, filepath.Join(t.TempDir(), "health-versioned.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	const host = "127.0.0.1:18765"
	s := &Server{Store: store, Bus: jobs.NewBus(), Mode: "pc", InstanceID: "test-resource", AllowedHosts: map[string]bool{host: true}}
	if err := store.SetResources(ctx, resource.Settings{Profile: "custom", Custom: resource.CustomSettings{Threads: 3}, Transfer: resource.TransferSettings{DailyBytes: 1234}}); err != nil {
		t.Fatal(err)
	}
	snapshot, err := store.ResourceSnapshot(ctx)
	if err != nil || snapshot.Revision == 0 {
		t.Fatalf("fixture: %+v %v", snapshot, err)
	}
	// Health must expose the same atomic versioned resource snapshot.
	r := httptest.NewRequest("GET", "http://"+host+"/api/v1/health", nil)
	r.RemoteAddr = "127.0.0.1:12345"
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	var health struct {
		DataID    string                 `json:"data_id"`
		Resources resource.VersionedPlan `json:"resources"`
	}
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &health) != nil || health.DataID != snapshot.DataID || health.Resources != snapshot.Plan() {
		t.Fatalf("health not versioned: status=%d %+v", w.Code, health)
	}
}

func TestResourceSettingsHTTPIdentityFences(t *testing.T) {
	ctx := context.Background()
	store, err := jobs.Open(ctx, filepath.Join(t.TempDir(), "resource-identity.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	const host = "127.0.0.1:18765"
	const route = "/api/v1/settings/resources"
	id, err := store.DataID(ctx)
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{Store: store, Bus: jobs.NewBus(), Mode: "pc", InstanceID: "current-resource-instance", AllowedHosts: map[string]bool{host: true}}
	h := s.Handler()
	call := func(method, path, body string, dataIDs, instances []string, want int) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, "http://"+host+path, strings.NewReader(body))
		r.RemoteAddr = "127.0.0.1:12345"
		r.Header.Set("Content-Type", "application/json")
		for _, dataID := range dataIDs {
			r.Header.Add("X-VOD-Data-ID", dataID)
		}
		for _, instance := range instances {
			r.Header.Add("X-VOD-Instance-ID", instance)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s %s: got %d want %d: %s", method, path, w.Code, want, w.Body.String())
		}
		return w
	}
	current := []string{s.InstanceID}
	data := []string{id}
	const body = `{"expected_revision":0,"profile":"eco"}`
	for _, op := range []struct{ method, path, body string }{
		{"GET", route, ""}, {"PUT", route, body}, {"POST", route + "/profile/eco", ""},
	} {
		call(op.method, op.path, op.body, data, []string{"old-resource-instance"}, 409)
		call(op.method, op.path, op.body, data, []string{s.InstanceID, s.InstanceID}, 400)
		call(op.method, op.path, op.body, []string{id, id}, current, 400)
		call(op.method, op.path, op.body, data, []string{""}, 400)
		call(op.method, op.path, op.body, []string{""}, current, 400)
	}
	before, err := store.ResourceSnapshot(ctx)
	if err != nil || before.Revision != 0 || before.Settings != resource.Default() {
		t.Fatalf("rejected scope changed store: %+v %v", before, err)
	}
	w := call("PUT", route, body, data, current, 200)
	var saved resource.VersionedPlan
	if err := json.Unmarshal(w.Body.Bytes(), &saved); err != nil || saved.Revision != 1 || saved.DataID != id || saved.Profile != "eco" {
		t.Fatalf("scoped save: %+v %v", saved, err)
	}
	call("GET", route, "", data, current, 200)
	// The legacy tray shortcut remains profile-only and requires no header.
	w = call("POST", route+"/profile/balanced", "", nil, nil, 200)
	if err := json.Unmarshal(w.Body.Bytes(), &saved); err != nil || saved.Revision != 2 || saved.Profile != "balanced" {
		t.Fatalf("legacy tray: %+v %v", saved, err)
	}
	// Existing modern clients which used the data fence before this change
	// may omit the optional instance header; revision CAS still applies.
	call("PUT", route, `{"expected_revision":1,"profile":"eco"}`, data, nil, 409)
	call("PUT", route, `{"expected_revision":2,"profile":"eco"}`, data, nil, 200)
}

func TestResourceRevisionProxyGCScalar(t *testing.T) {
	visit := gcReferenceVisitor(context.Background(), jobs.Job{}, jobs.Asset{ID: strings.Repeat("a", 32)}, jobs.Asset{})
	for _, raw := range []string{"1", strconv.FormatInt(resource.MaxRevision, 10)} {
		if err := visit(jobs.ProxyGCReference{Kind: "setting", Owner: "resource_revision_v1", Value: raw}); err != nil {
			t.Fatalf("valid revision %s: %v", raw, err)
		}
	}
	for _, raw := range []string{"", "0", "01", "+1", "-1", " 1", "1.0", "9007199254740992", "null", `{"asset_id":"` + strings.Repeat("a", 32) + `"}`} {
		if err := visit(jobs.ProxyGCReference{Kind: "setting", Owner: "resource_revision_v1", Value: raw}); !errors.Is(err, jobs.ErrConflict) {
			t.Fatalf("invalid revision %q: %v", raw, err)
		}
	}
	if err := visit(jobs.ProxyGCReference{Kind: "setting", Owner: "resource_revision_v1:future", Value: "1"}); !errors.Is(err, jobs.ErrConflict) {
		t.Fatalf("unexpected namespace accepted: %v", err)
	}
}
