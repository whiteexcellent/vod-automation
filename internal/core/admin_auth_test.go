package core

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/adminauth"
	"github.com/whiteexcellent/vod-automation/internal/chat"
	"github.com/whiteexcellent/vod-automation/internal/diagnostics"
	"github.com/whiteexcellent/vod-automation/internal/jobs"
	"github.com/whiteexcellent/vod-automation/internal/kick"
	"github.com/whiteexcellent/vod-automation/internal/remote"
)

const adminTestOrigin = "http://127.0.0.1:18765"

func TestAdminGrantUsesUTCForStudio(t *testing.T) {
	expiry := time.Date(2026, 12, 12, 1, 2, 3, 123000000, time.FixedZone("local", 3*60*60))
	w := httptest.NewRecorder()
	writeAdminGrant(w, adminauth.Grant{ExpiresAt: expiry, IdleExpiresAt: expiry.Add(-time.Minute)})
	var body map[string]string
	if json.Unmarshal(w.Body.Bytes(), &body) != nil || body["expires_at"] != "2026-12-11T22:02:03.123Z" || body["idle_expires_at"] != "2026-12-11T22:01:03.123Z" {
		t.Fatal("session deadlines must be UTC instants across date boundaries")
	}
}

const adminStudioTestWorker = "assets/admin-media-worker-0123456789abcdef.js"

func adminStudioTestFS() fstest.MapFS {
	return fstest.MapFS{
		"index.html": {Data: []byte(`<!doctype html>
<html lang="tr">
  <head>
    <meta charset="UTF-8" />
    <meta name="viewport" content="width=device-width, initial-scale=1.0" />
    <meta name="theme-color" content="#141820" />
    <title>VOD Automation Studio</title>
    <script type="module" crossorigin src="/assets/index-AbcDef12.js"></script>
    <link rel="stylesheet" crossorigin href="/assets/index-AbcDef13.css">
  </head>
  <body><div id="app"></div></body>
</html>
`)},
		"assets/index-AbcDef12.js":  {Data: []byte(`import("./index-AbcDef14.js");`)},
		"assets/index-AbcDef13.css": {Data: []byte(`body{margin:0}`)},
		"assets/index-AbcDef14.js":  {Data: []byte(`const worker="/assets/admin-media-worker-0123456789abcdef.js";`)},
		adminStudioTestWorker:       {Data: []byte("/* synthetic worker */")},
	}
}

func adminStudioTestPin(web fstest.MapFS) string {
	paths := make([]string, 0, len(web))
	for rel := range web {
		paths = append(paths, rel)
	}
	sort.Strings(paths)
	h := sha256.New()
	for _, rel := range paths {
		_, _ = fmt.Fprintf(h, "%x  %s\n", sha256.Sum256(web[rel].Data), rel)
	}
	return fmt.Sprintf("%x", h.Sum(nil))
}

func TestAdminPinnedStudioShellRejectsInvalidInventory(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(fstest.MapFS)
	}{
		{"duplicate worker", func(web fstest.MapFS) {
			web["assets/admin-media-worker-0123456789abcdee.js"] = &fstest.MapFile{Data: []byte("stale")}
		}},
		{"missing worker", func(web fstest.MapFS) { delete(web, adminStudioTestWorker) }},
		{"stale hashed chunk", func(web fstest.MapFS) { web["assets/index-AbcDef15.js"] = &fstest.MapFile{Data: []byte("stale")} }},
		{"stale worker reference", func(web fstest.MapFS) {
			web["assets/index-AbcDef14.js"].Data = []byte(`const worker="/assets/admin-media-worker-0123456789abcdee.js";`)
		}},
		{"unknown name", func(web fstest.MapFS) { web["assets/unknown-AbcDef15.js"] = &fstest.MapFile{Data: []byte("unknown")} }},
		{"case collision", func(web fstest.MapFS) { web["assets/index-abcdef12.js"] = &fstest.MapFile{Data: []byte("collision")} }},
		{"extra root", func(web fstest.MapFS) { web["favicon.ico"] = &fstest.MapFile{Data: []byte("extra")} }},
		{"extra nested", func(web fstest.MapFS) {
			web["assets/nested/index-AbcDef15.js"] = &fstest.MapFile{Data: []byte("extra")}
		}},
		{"source map", func(web fstest.MapFS) { web["assets/index-AbcDef12.js.map"] = &fstest.MapFile{Data: []byte("map")} }},
		{"symlink", func(web fstest.MapFS) {
			web[adminStudioTestWorker].Mode = fs.ModeSymlink
			web[adminStudioTestWorker].Data = []byte("index-AbcDef12.js")
		}},
		{"empty worker", func(web fstest.MapFS) { web[adminStudioTestWorker].Data = nil }},
		{"missing entry", func(web fstest.MapFS) { delete(web, "assets/index-AbcDef12.js") }},
		{"duplicate index reference", func(web fstest.MapFS) {
			web["index.html"].Data = bytes.ReplaceAll(web["index.html"].Data, []byte("</head>"), []byte(`<script type="module" crossorigin src="/assets/index-AbcDef12.js"></script>
  </head>`))
		}},
		{"remote index script", func(web fstest.MapFS) {
			web["index.html"].Data = bytes.ReplaceAll(web["index.html"].Data, []byte("/assets/index-AbcDef12.js"), []byte("https://example.invalid/index-AbcDef12.js"))
		}},
		{"inline index script", func(web fstest.MapFS) {
			web["index.html"].Data = bytes.ReplaceAll(web["index.html"].Data, []byte("</head>"), []byte("<script>inline</script>\n  </head>"))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			web := adminStudioTestFS()
			tc.edit(web)
			// Even a matching manifest pin does not waive structure checks.
			if shell, paths, err := AdminPinnedStudioShell(web, adminStudioTestPin(web)); err == nil || shell != nil || paths != nil {
				t.Fatal("invalid pinned inventory accepted")
			}
		})
	}
	for _, pin := range []string{"", strings.Repeat("A", 64), strings.Repeat("0", 64)} {
		if shell, paths, err := AdminPinnedStudioShell(adminStudioTestFS(), pin); err == nil || shell != nil || paths != nil {
			t.Fatal("invalid pin accepted")
		}
	}
}

func TestAdminPinnedStudioShellGateAndExactWorkerScope(t *testing.T) {
	web := adminStudioTestFS()
	shell, paths, err := AdminPinnedStudioShell(web, adminStudioTestPin(web))
	if err != nil || len(paths) != len(web)+1 {
		t.Fatalf("verified synthetic shell: %v", err)
	}
	// The response must be based on captured bytes, not the mutable filesystem.
	original := string(web[adminStudioTestWorker].Data)
	web[adminStudioTestWorker].Data = []byte("replaced after verification")
	m, secret := adminTestManager(t)
	gate, err := NewAdminStartupGate(AdminStartupPolicy{Mode: "server", Origin: adminTestOrigin, AuthRequired: true, Manager: m, PublicShell: shell, PublicPaths: paths})
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	h := gate.WrapManagement(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if err := RecheckAdminLease(r.Context()); err != nil {
			t.Fatal("missing authenticated lease")
		}
		switch r.URL.Path {
		case "/api/v1/health":
			_, _ = io.WriteString(w, "synthetic private health")
		case "/api/v1/assets/synthetic/media":
			http.ServeContent(w, r, "media.bin", time.Time{}, strings.NewReader("private media"))
		default:
			http.NotFound(w, r)
		}
	}))
	for _, p := range paths {
		for _, method := range []string{http.MethodGet, http.MethodHead} {
			w := adminCall(h, adminTestRequest(method, p, nil, adminTestGrant{}))
			want := ""
			if p == "/"+adminStudioTestWorker {
				want = "/"
			}
			if w.Code != 200 || w.Header().Get("Service-Worker-Allowed") != want || w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("X-Content-Type-Options") != "nosniff" {
				t.Fatalf("shell %s %s: %d header=%q", method, p, w.Code, w.Header().Get("Service-Worker-Allowed"))
			}
			if p == "/"+adminStudioTestWorker && method == http.MethodGet && w.Body.String() != original {
				t.Fatal("worker snapshot reopened mutable bytes")
			}
		}
	}
	for _, p := range []string{"/api/v1/health", "/api/v1/assets/synthetic/media", "/assets/admin-media-worker-0123456789abcdee.js", "/" + adminStudioTestWorker + "?cache=1", "/" + adminStudioTestWorker + "?session=synthetic", "/assets/unknown.js"} {
		r := adminTestRequest(http.MethodGet, p, nil, adminTestGrant{})
		r.Header.Set("Range", "bytes=0-2")
		w := adminCall(h, r)
		if w.Code != 401 || w.Header().Get("Service-Worker-Allowed") != "" || w.Header().Get("Content-Range") != "" {
			t.Fatalf("unauthorized path %q: %d", p, w.Code)
		}
	}
	for _, r := range []*http.Request{
		adminTestRequest(http.MethodPost, "/"+adminStudioTestWorker, nil, adminTestGrant{}),
		adminTestRequest(http.MethodGet, "/assets/%61dmin-media-worker-0123456789abcdef.js", nil, adminTestGrant{}),
	} {
		w := adminCall(h, r)
		if (w.Code != 401 && w.Code != 403) || w.Header().Get("Service-Worker-Allowed") != "" {
			t.Fatal("noncanonical or mutating worker request received scope")
		}
	}
	if calls != 0 {
		t.Fatal("public shell requests reached management")
	}
	grant := adminLogin(t, h, secret)
	w := adminCall(h, adminTestRequest(http.MethodGet, "/api/v1/health", nil, grant))
	if w.Code != 200 || w.Body.String() != "synthetic private health" || w.Header().Get("Service-Worker-Allowed") != "" {
		t.Fatal("login did not authorize health")
	}
	r := adminTestRequest(http.MethodGet, "/api/v1/assets/synthetic/media", nil, grant)
	r.Header.Set("Range", "bytes=0-2")
	w = adminCall(h, r)
	if w.Code != 206 || w.Body.String() != "pri" || w.Header().Get("Service-Worker-Allowed") != "" {
		t.Fatal("login did not authorize bounded media range")
	}
	if calls != 2 {
		t.Fatal("unexpected management calls")
	}
}

// Synthetic recorder with explicit deadline support. No network listener.
type adminTestWriter struct {
	*httptest.ResponseRecorder
	writeDeadline, readDeadline time.Time
	afterWrite                  func()
}

func newAdminTestWriter() *adminTestWriter {
	return &adminTestWriter{ResponseRecorder: httptest.NewRecorder()}
}
func (w *adminTestWriter) SetWriteDeadline(t time.Time) error { w.writeDeadline = t; return nil }
func (w *adminTestWriter) SetReadDeadline(t time.Time) error  { w.readDeadline = t; return nil }
func (w *adminTestWriter) Write(p []byte) (int, error) {
	n, err := w.ResponseRecorder.Write(p)
	if w.afterWrite != nil {
		f := w.afterWrite
		w.afterWrite = nil
		f()
	}
	return n, err
}

type adminTestGrant struct {
	Session       string    `json:"session"`
	CSRF          string    `json:"csrf"`
	ExpiresAt     time.Time `json:"expires_at"`
	IdleExpiresAt time.Time `json:"idle_expires_at"`
}

func adminTestManager(t *testing.T) (*adminauth.Manager, adminauth.Secret) {
	t.Helper()
	record, secret, err := adminauth.Enroll()
	if err != nil {
		t.Fatal(err)
	}
	m, err := adminauth.New(record, adminauth.Config{Origin: adminTestOrigin, SessionTTL: 5 * time.Minute, IdleTTL: time.Minute, MaxSessions: 8})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)
	return m, secret
}
func adminTestRequest(method, p string, body io.Reader, g adminTestGrant) *http.Request {
	r := httptest.NewRequest(method, p, body)
	r.Host = "127.0.0.1:18765"
	r.RemoteAddr = "127.0.0.1:32123"
	r.Header.Set("Origin", adminTestOrigin)
	r.Header.Set("Sec-Fetch-Site", "same-origin")
	if g.Session != "" {
		r.Header.Set("Authorization", "Bearer "+g.Session)
	}
	if g.CSRF != "" {
		r.Header.Set(adminauth.CSRFHeader, g.CSRF)
	}
	return r
}
func adminCall(h http.Handler, r *http.Request) *adminTestWriter {
	w := newAdminTestWriter()
	h.ServeHTTP(w, r)
	return w
}
func adminDecodeGrant(t *testing.T, w *adminTestWriter) adminTestGrant {
	t.Helper()
	var g adminTestGrant
	if w.Code != 200 || w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Set-Cookie") != "" || json.Unmarshal(w.Body.Bytes(), &g) != nil || len(g.Session) != adminauth.TokenLength || len(g.CSRF) != adminauth.TokenLength || g.Session == g.CSRF || g.ExpiresAt.IsZero() || g.IdleExpiresAt.IsZero() {
		t.Fatal("invalid grant response")
	}
	return g
}
func adminLogin(t *testing.T, h http.Handler, s adminauth.Secret) adminTestGrant {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"credential": s.Reveal()})
	r := adminTestRequest("POST", AdminLoginPath, bytes.NewReader(body), adminTestGrant{})
	r.Header.Set("Content-Type", "application/json")
	w := adminCall(h, r)
	if w.readDeadline.IsZero() || w.writeDeadline.IsZero() {
		t.Fatal("missing login I/O deadline")
	}
	return adminDecodeGrant(t, w)
}

func TestAdminGateStartupPolicy(t *testing.T) {
	m, _ := adminTestManager(t)
	for _, tt := range []struct {
		name, mode string
		proof      AdminEnrollmentProof
		configured bool
		manager    *adminauth.Manager
		want       int
	}{
		{"unknown", "pc", EnrollmentUnknown, false, nil, 503},
		{"required-missing", "pc", EnrollmentRequired, false, nil, 503},
		{"configured-missing", "pc", EnrollmentNever, true, nil, 503},
		{"configured-unknown", "pc", EnrollmentUnknown, true, m, 503},
		{"manager-conflict", "pc", EnrollmentNever, false, m, 503},
		{"server-legacy", "server", EnrollmentNever, false, nil, 503},
		{"hybrid-legacy", "hybrid", EnrollmentNever, false, nil, 503},
		{"invalid-mode", "other", EnrollmentNever, false, nil, 503},
		{"verified-pc-legacy", "pc", EnrollmentNever, false, nil, 200},
		{"verified-required", "pc", EnrollmentRequired, false, m, 401},
	} {
		t.Run(tt.name, func(t *testing.T) {
			calls := 0
			g := NewAdminGate(AdminGateConfig{Mode: tt.mode, Enrollment: tt.proof, AuthConfigured: tt.configured, Origin: adminTestOrigin, Manager: tt.manager})
			h := g.WrapManagement(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				if RecheckAdminLease(r.Context()) != nil {
					t.Fatal("missing proof")
				}
				w.WriteHeader(200)
			}))
			w := adminCall(h, adminTestRequest("GET", "/api/v1/health", nil, adminTestGrant{}))
			if w.Code != tt.want || (tt.want == 200) != (calls == 1) {
				t.Fatalf("status %d calls %d", w.Code, calls)
			}
			if tt.want == 200 {
				remote := adminTestRequest("GET", "/api/v1/jobs", nil, adminTestGrant{})
				remote.RemoteAddr = "203.0.113.1:443"
				if w = adminCall(h, remote); w.Code != 403 || calls != 1 {
					t.Fatal("legacy remote allowed")
				}
			}
		})
	}
	var nilGate *AdminGate
	if w := adminCall(nilGate.WrapManagement(http.NotFoundHandler()), adminTestRequest("GET", "/", nil, adminTestGrant{})); w.Code != 503 {
		t.Fatal("nil gate not closed")
	}
	if !errors.Is(RecheckAdminLease(context.Background()), adminauth.ErrUnauthorized) {
		t.Fatal("missing lease accepted")
	}
}

func TestAdminStartupGateRequiresExplicitPolicy(t *testing.T) {
	m, _ := adminTestManager(t)
	for _, tc := range []struct {
		name    string
		policy  AdminStartupPolicy
		wantErr bool
	}{
		{name: "no policy", policy: AdminStartupPolicy{Mode: "pc", Origin: adminTestOrigin}, wantErr: true},
		{name: "auth missing manager", policy: AdminStartupPolicy{Mode: "pc", Origin: adminTestOrigin, AuthRequired: true}, wantErr: true},
		{name: "conflicting policies", policy: AdminStartupPolicy{Mode: "pc", Origin: adminTestOrigin, AuthRequired: true, LegacyLocal: true, Manager: m}, wantErr: true},
		{name: "legacy server denied", policy: AdminStartupPolicy{Mode: "server", Origin: adminTestOrigin, LegacyLocal: true}, wantErr: true},
		{name: "legacy hybrid denied", policy: AdminStartupPolicy{Mode: "hybrid", Origin: adminTestOrigin, LegacyLocal: true}, wantErr: true},
		{name: "legacy pc explicit", policy: AdminStartupPolicy{Mode: "pc", Origin: adminTestOrigin, LegacyLocal: true}},
		{name: "authenticated pc", policy: AdminStartupPolicy{Mode: "pc", Origin: adminTestOrigin, AuthRequired: true, Manager: m}},
		{name: "authenticated server", policy: AdminStartupPolicy{Mode: "server", Origin: adminTestOrigin, AuthRequired: true, Manager: m}},
		{name: "invalid origin", policy: AdminStartupPolicy{Mode: "pc", Origin: "http://example.invalid:18765", AuthRequired: true, Manager: m}, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gate, err := NewAdminStartupGate(tc.policy)
			if tc.wantErr {
				if err == nil || gate != nil {
					t.Fatal("invalid startup policy was accepted")
				}
				return
			}
			if err != nil || gate == nil {
				t.Fatalf("valid startup policy denied: %v", err)
			}
		})
	}
}

func TestDiagnosticsRoutesRequireAuthenticatedGateAndBoundIdentity(t *testing.T) {
	health := &diagnostics.HealthStore{}
	if err := health.Observe(diagnostics.QueuePending, 2, time.Now(), true); err != nil {
		t.Fatal(err)
	}
	manager, secret := adminTestManager(t)
	gate := NewAdminGate(AdminGateConfig{Mode: "pc", Enrollment: EnrollmentRequired, Origin: adminTestOrigin, Manager: manager})
	expected := SupportReportIdentity{InstanceID: "instance-current", DataID: "data-current"}
	current := expected
	log, err := diagnostics.New(diagnostics.Config{})
	if err != nil {
		t.Fatal(err)
	}
	report := NewSupportReportHandler(SupportReportConfig{
		Origin: adminTestOrigin,
		Authorize: BoundSupportReportAuthorizer(gate, expected, func(context.Context) (SupportReportIdentity, error) {
			return current, nil
		}),
		Log: log, Health: health,
	})
	server := &Server{
		DiagnosticsHealth: health, DiagnosticsEnabled: true, SupportReport: report,
		InstanceID: expected.InstanceID, AllowedHosts: map[string]bool{"127.0.0.1:18765": true},
	}
	protected := gate.WrapManagement(server.Handler())
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/api/v1/diagnostics/health"},
		{http.MethodPost, SupportReportPath},
	} {
		if w := adminCall(protected, adminTestRequest(tc.method, tc.path, strings.NewReader(reportHealthRequest), adminTestGrant{})); w.Code != http.StatusUnauthorized {
			t.Fatalf("unauthenticated diagnostics route %s: %d", tc.path, w.Code)
		}
	}
	grant := adminLogin(t, protected, secret)
	healthResponse := adminCall(protected, adminTestRequest(http.MethodGet, "/api/v1/diagnostics/health", nil, grant))
	if healthResponse.Code != http.StatusOK || healthResponse.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("authenticated health response: %d %v", healthResponse.Code, healthResponse.Header())
	}
	var healthDoc struct {
		ObservedAt string                             `json:"observed_at"`
		Samples    map[string]diagnostics.Measurement `json:"samples"`
	}
	var rawHealth map[string]json.RawMessage
	if json.Unmarshal(healthResponse.Body.Bytes(), &healthDoc) != nil ||
		json.Unmarshal(healthResponse.Body.Bytes(), &rawHealth) != nil ||
		healthDoc.ObservedAt == "" || len(healthDoc.Samples) == 0 || len(rawHealth) != 2 ||
		healthDoc.Samples[string(diagnostics.QueuePending)].Value == nil ||
		*healthDoc.Samples[string(diagnostics.QueuePending)].Value != 2 ||
		healthDoc.Samples[string(diagnostics.QueuePending)].State != "current" {
		t.Fatal("health endpoint returned untyped or untrusted health data")
	}
	if strings.Contains(healthResponse.Body.String(), "private-fixture") || strings.Contains(healthResponse.Body.String(), "access_token") ||
		strings.Contains(healthResponse.Body.String(), "path") || strings.Contains(healthResponse.Body.String(), "error") {
		t.Fatal("health endpoint disclosed raw or private data")
	}
	if w := adminCall(protected, adminTestRequest(http.MethodGet, "/api/v1/diagnostics/health?path=private-fixture", nil, grant)); w.Code != http.StatusNotFound {
		t.Fatalf("health query accepted: %d", w.Code)
	}
	invalidReportPath := adminTestRequest(http.MethodPost, SupportReportPath+"?path=private-fixture", strings.NewReader(reportHealthRequest), grant)
	invalidReportPath.Header.Set("Content-Type", "application/json")
	if w := adminCall(protected, invalidReportPath); w.Code != http.StatusForbidden {
		t.Fatalf("support report query accepted: %d", w.Code)
	}
	r := adminTestRequest(http.MethodPost, SupportReportPath, strings.NewReader(reportHealthRequest), grant)
	r.Header.Set("Content-Type", "application/json")
	r.Header.Del(adminauth.CSRFHeader)
	if w := adminCall(protected, r); w.Code != http.StatusForbidden {
		t.Fatalf("support report without CSRF accepted: %d", w.Code)
	}
	r = adminTestRequest(http.MethodPost, SupportReportPath, strings.NewReader(reportHealthRequest), grant)
	r.Header.Set("Content-Type", "application/json")
	reportEntries(t, adminCall(protected, r))
	current.DataID = "different-data"
	r = adminTestRequest(http.MethodPost, SupportReportPath, strings.NewReader(reportHealthRequest), grant)
	r.Header.Set("Content-Type", "application/json")
	checkReportError(t, adminCall(protected, r), http.StatusForbidden)
	current = expected
	current.InstanceID = "different-instance"
	r = adminTestRequest(http.MethodPost, SupportReportPath, strings.NewReader(reportHealthRequest), grant)
	r.Header.Set("Content-Type", "application/json")
	checkReportError(t, adminCall(protected, r), http.StatusForbidden)

	// A legacy local gate receives no diagnostics route even when it can reach
	// the rest of the historical PC management surface.
	legacyServer := (&Server{AllowedHosts: map[string]bool{"127.0.0.1:18765": true}}).Handler()
	legacy := NewAdminGate(AdminGateConfig{Mode: "pc", Enrollment: EnrollmentLegacyLocal, Origin: adminTestOrigin}).WrapManagement(legacyServer)
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/api/v1/diagnostics/health"},
		{http.MethodPost, SupportReportPath},
	} {
		if w := adminCall(legacy, adminTestRequest(tc.method, tc.path, strings.NewReader(reportHealthRequest), adminTestGrant{})); w.Code != http.StatusNotFound {
			t.Fatalf("legacy diagnostics route %s was registered: %d", tc.path, w.Code)
		}
	}
	absent := (&Server{AllowedHosts: map[string]bool{"127.0.0.1:18765": true}}).Handler()
	if w := adminCall(absent, adminTestRequest(http.MethodGet, "/api/v1/diagnostics/health", nil, adminTestGrant{})); w.Code != http.StatusNotFound {
		t.Fatalf("missing diagnostics handler did not remain absent: %d", w.Code)
	}
}

func TestAdminStaticShellIsExactAndBounded(t *testing.T) {
	web := fstest.MapFS{
		"index.html":            {Data: []byte("<html>login shell</html>")},
		"favicon.ico":           {Data: []byte("icon")},
		"assets/app-123.js":     {Data: []byte("console.log('login')")},
		"assets/app-123.css":    {Data: []byte("body{margin:0}")},
		"assets/app-123.js.map": {Data: []byte("private map")},
		"assets/nested/evil.js": {Data: []byte("nested")},
		"assets/.secret.js":     {Data: []byte("hidden")},
	}
	shell, paths, err := AdminStaticShell(web)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{"/": true, "/index.html": true, "/favicon.ico": true, "/assets/app-123.js": true, "/assets/app-123.css": true}
	if len(paths) != len(want) {
		t.Fatalf("unexpected shell paths: %v", paths)
	}
	for _, p := range paths {
		if !want[p] {
			t.Fatalf("unreviewed shell path %q", p)
		}
	}
	for _, tc := range []struct {
		path, method string
		status       int
		body         string
	}{
		{path: "/", method: http.MethodGet, status: 200, body: "login shell"},
		{path: "/assets/app-123.js", method: http.MethodGet, status: 200, body: "console.log"},
		{path: "/assets/nested/evil.js", method: http.MethodGet, status: 404},
		{path: "/assets/app-123.js.map", method: http.MethodGet, status: 404},
		{path: "/?cache=1", method: http.MethodGet, status: 404},
		{path: "/", method: http.MethodPost, status: 404},
	} {
		r := httptest.NewRequest(tc.method, tc.path, nil)
		w := httptest.NewRecorder()
		shell.ServeHTTP(w, r)
		if w.Code != tc.status || (tc.body != "" && !strings.Contains(w.Body.String(), tc.body)) {
			t.Fatalf("shell %s %s: %d %q", tc.method, tc.path, w.Code, w.Body.String())
		}
	}
	record, secret, err := adminauth.Enroll()
	if err != nil {
		t.Fatal(err)
	}
	manager, err := adminauth.New(record, adminauth.Config{Origin: adminTestOrigin, SessionTTL: 5 * time.Minute, IdleTTL: time.Minute, MaxSessions: 2})
	if err != nil || !record.MatchesSecret(secret) {
		t.Fatalf("test manager: %v", err)
	}
	t.Cleanup(manager.Close)
	gate := NewAdminGate(AdminGateConfig{Mode: "server", Enrollment: EnrollmentRequired, Origin: adminTestOrigin, Manager: manager, PublicShell: shell, PublicPaths: paths})
	h := gate.WrapManagement(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	if w := adminCall(h, adminTestRequest("GET", "/", nil, adminTestGrant{})); w.Code != 200 || w.Header().Get("Content-Security-Policy") == "" {
		t.Fatal("exact login shell not served with security headers")
	}
	for _, p := range []string{"/api/v1/health", "/assets/app-123.js.map", "/assets/nested/evil.js"} {
		if w := adminCall(h, adminTestRequest("GET", p, nil, adminTestGrant{})); w.Code != 401 {
			t.Fatalf("non-shell path %q escaped session gate: %d", p, w.Code)
		}
	}
	bad := fstest.MapFS{
		"index.html":       {Data: []byte("index")},
		"assets":           {Mode: fs.ModeDir},
		"assets/escape.js": {Mode: fs.ModeSymlink},
	}
	if _, _, err = AdminStaticShell(bad); err == nil {
		t.Fatal("symlink build asset accepted")
	}
	placeholder, placeholderPaths := AdminAuthUnavailableShell()
	if len(placeholderPaths) != 1 || placeholderPaths[0] != "/" {
		t.Fatalf("unexpected unavailable shell paths: %v", placeholderPaths)
	}
	placeholderRec := httptest.NewRecorder()
	placeholder.ServeHTTP(placeholderRec, httptest.NewRequest(http.MethodGet, "/", nil))
	if placeholderRec.Code != http.StatusOK || !strings.Contains(placeholderRec.Body.String(), "login interface is not available") {
		t.Fatal("authenticated UI absence was not reported truthfully")
	}
	placeholderManager, _ := adminTestManager(t)
	placeholderGate := NewAdminGate(AdminGateConfig{Mode: "pc", Enrollment: EnrollmentRequired, Origin: adminTestOrigin,
		Manager: placeholderManager, PublicShell: placeholder, PublicPaths: placeholderPaths})
	placeholderManagement := placeholderGate.WrapManagement(http.NotFoundHandler())
	if w := adminCall(placeholderManagement, adminTestRequest(http.MethodGet, "/", nil, adminTestGrant{})); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "login interface is not available") || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("authenticated startup did not expose its bounded unavailable state")
	}
	if w := adminCall(placeholderManagement, adminTestRequest(http.MethodGet, "/api/v1/health", nil, adminTestGrant{})); w.Code != http.StatusUnauthorized {
		t.Fatal("health escaped authenticated management while UI is unavailable")
	}
	for _, p := range []string{"/index.html", "/api/v1/health", "/assets/app.js"} {
		w := httptest.NewRecorder()
		placeholder.ServeHTTP(w, httptest.NewRequest(http.MethodGet, p, nil))
		if w.Code != http.StatusNotFound {
			t.Fatalf("unavailable shell exposed %s: %d", p, w.Code)
		}
	}
}

func TestAdminGateDefaultDenyAndExactStatic(t *testing.T) {
	m, _ := adminTestManager(t)
	shellCalls, managementCalls := 0, 0
	g := NewAdminGate(AdminGateConfig{Mode: "server", Enrollment: EnrollmentRequired, AuthConfigured: true, Origin: adminTestOrigin, Manager: m, PublicShell: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { shellCalls++; w.WriteHeader(200) }), PublicPaths: []string{"/", "/index.html", "/assets/index-123.js"}})
	h := g.WrapManagement(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { managementCalls++; w.WriteHeader(200) }))
	for _, p := range []string{"/api/v1/health", "/api/v1/jobs", "/api/v1/remote/devices", "/api/v1/remote/agent", "/api/v1/events", "/api/v1/assets/fixture/content", "/api/v1/chat/export", "/api/v1/future", "/webhook", "/webhooks/kick", "/oauth/callback", "/api/v1/oauth/callback", "/assets/unlisted.js", "/?token=fixture"} {
		r := adminTestRequest("GET", p, nil, adminTestGrant{})
		r.Header.Set("Range", "bytes=0-10")
		if w := adminCall(h, r); w.Code != 401 {
			t.Fatalf("unprotected route %s status %d", p, w.Code)
		}
	}
	for _, p := range []string{"/", "/index.html", "/assets/index-123.js"} {
		if w := adminCall(h, adminTestRequest("HEAD", p, nil, adminTestGrant{})); w.Code != 200 {
			t.Fatal("exact shell denied")
		}
	}
	if shellCalls != 3 || managementCalls != 0 {
		t.Fatal("shell routing escaped allowlist")
	}
	for _, p := range []string{"/api//v1/health", "/api/v1/../v1/health", "/api/v1/admin/session/%6cogin", "/assets/../index.html"} {
		if w := adminCall(h, adminTestRequest("GET", p, nil, adminTestGrant{})); w.Code != 403 {
			t.Fatal("path alias not rejected")
		}
	}
	for _, kind := range []string{"origin", "peer", "host", "forwarded", "same-site", "duplicate-origin"} {
		r := adminTestRequest("GET", "/", nil, adminTestGrant{})
		switch kind {
		case "origin":
			r.Header.Set("Origin", "http://localhost:18765")
		case "peer":
			r.RemoteAddr = "192.0.2.2:1234"
		case "host":
			r.Host = "example.invalid:18765"
		case "forwarded":
			r.Header.Set("X-Forwarded-For", "127.0.0.1")
		case "same-site":
			r.Header.Set("Sec-Fetch-Site", "same-site")
		case "duplicate-origin":
			r.Header.Add("Origin", adminTestOrigin)
		}
		if w := adminCall(h, r); w.Code != 403 {
			t.Fatalf("boundary %s accepted", kind)
		}
	}
	for _, p := range []string{"/api/v1/health", "/assets/../index.html", "/assets/nested/file.js", "/assets/private.json"} {
		bad := NewAdminGate(AdminGateConfig{Mode: "pc", Enrollment: EnrollmentRequired, Origin: adminTestOrigin, Manager: m, PublicShell: http.NotFoundHandler(), PublicPaths: []string{p}})
		if w := adminCall(bad.WrapManagement(http.NotFoundHandler()), adminTestRequest("GET", "/", nil, adminTestGrant{})); w.Code != 503 {
			t.Fatal("unsafe shell allowlist not closed")
		}
	}
}

func TestAdminGateSessionAndCSRF(t *testing.T) {
	m, s := adminTestManager(t)
	calls := 0
	h := NewAdminGate(AdminGateConfig{Mode: "hybrid", Enrollment: EnrollmentRequired, Origin: adminTestOrigin, Manager: m}).WrapManagement(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if RecheckAdminLease(r.Context()) != nil {
			t.Fatal("missing lease")
		}
		w.Header().Set("Cache-Control", "public")
		_, _ = io.WriteString(w, "fixture")
	}))
	if w := adminCall(h, adminTestRequest("GET", AdminLoginPath, nil, adminTestGrant{})); w.Code != 403 {
		t.Fatal("GET login accepted")
	}
	bad := adminTestRequest("POST", AdminLoginPath, strings.NewReader(`{"credential":"invalid"}`), adminTestGrant{})
	bad.Header.Set("Content-Type", "application/json")
	if w := adminCall(h, bad); w.Code != 401 || strings.Contains(w.Body.String(), "invalid") {
		t.Fatal("bad login error")
	}
	g := adminLogin(t, h, s)
	if w := adminCall(h, adminTestRequest("GET", "/api/v1/jobs", nil, adminTestGrant{Session: g.Session})); w.Code != 200 || w.Header().Get("Cache-Control") != "no-store" || w.Body.String() != "fixture" {
		t.Fatal("authenticated read failed")
	}
	if w := adminCall(h, adminTestRequest("POST", "/api/v1/jobs", nil, adminTestGrant{Session: g.Session})); w.Code != 403 {
		t.Fatal("missing CSRF permitted")
	}
	if w := adminCall(h, adminTestRequest("POST", "/api/v1/jobs", nil, g)); w.Code != 200 {
		t.Fatal("authenticated mutation failed")
	}
	if w := adminCall(h, adminTestRequest("GET", "/api/v1/jobs?session="+g.Session, nil, adminTestGrant{})); w.Code != 401 {
		t.Fatal("URL token accepted")
	}
	cookie := adminTestRequest("GET", "/api/v1/jobs", nil, adminTestGrant{})
	cookie.Header.Set("Cookie", "session="+g.Session)
	if w := adminCall(h, cookie); w.Code != 401 {
		t.Fatal("cookie token accepted")
	}
	if w := adminCall(h, adminTestRequest("POST", AdminRotatePath, strings.NewReader("{}"), g)); w.Code != 403 {
		t.Fatal("ambiguous rotate body allowed")
	}
	g2 := adminDecodeGrant(t, adminCall(h, adminTestRequest("POST", AdminRotatePath, nil, g)))
	if g2.Session == g.Session || !g2.ExpiresAt.Equal(g.ExpiresAt) {
		t.Fatal("rotation renewed or reused session")
	}
	if w := adminCall(h, adminTestRequest("GET", "/api/v1/jobs", nil, g)); w.Code != 401 {
		t.Fatal("old session remained valid")
	}
	if w := adminCall(h, adminTestRequest("POST", AdminRevokePath, nil, g2)); w.Code != 204 {
		t.Fatal("revoke failed")
	}
	if w := adminCall(h, adminTestRequest("GET", "/api/v1/jobs", nil, g2)); w.Code != 401 {
		t.Fatal("revoked session remained valid")
	}
	if calls != 2 {
		t.Fatalf("management called %d times", calls)
	}
}

func TestAdminGateRevokeCancelsSSEAndBlocksWrites(t *testing.T) {
	m, s := adminTestManager(t)
	entered := make(chan struct{})
	done := make(chan error, 1)
	h := NewAdminGate(AdminGateConfig{Mode: "pc", Enrollment: EnrollmentRequired, Origin: adminTestOrigin, Manager: m}).WrapManagement(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, err := io.WriteString(w, "before")
		if err != nil {
			done <- err
			return
		}
		if err = http.NewResponseController(w).Flush(); err != nil {
			done <- err
			return
		}
		close(entered)
		select {
		case <-r.Context().Done():
			if RecheckAdminLease(r.Context()) == nil {
				done <- errors.New("revoked lease still valid")
				return
			}
			_, err = io.WriteString(w, "after")
			if err == nil {
				done <- errors.New("revoked stream write succeeded")
				return
			}
			if http.NewResponseController(w).Flush() == nil {
				done <- errors.New("revoked stream flush succeeded")
				return
			}
			done <- nil
		case <-time.After(3 * time.Second):
			done <- errors.New("stream not canceled")
		}
	}))
	g := adminLogin(t, h, s)
	w := newAdminTestWriter()
	finished := make(chan struct{})
	go func() { h.ServeHTTP(w, adminTestRequest("GET", "/api/v1/events", nil, g)); close(finished) }()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("stream not entered")
	}
	if revoke := adminCall(h, adminTestRequest("POST", AdminRevokePath, nil, g)); revoke.Code != 204 {
		t.Fatal("stream revoke failed")
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("stream not finished")
	}
	select {
	case <-finished:
	case <-time.After(3 * time.Second):
		t.Fatal("stream handler not finished")
	}
	if w.Body.String() != "before" {
		t.Fatal("post-revocation stream data delivered")
	}
}

func TestAdminGateMediaRangeStopsAfterRevocation(t *testing.T) {
	m, s := adminTestManager(t)
	data := bytes.Repeat([]byte{'x'}, 150<<10)
	h := NewAdminGate(AdminGateConfig{Mode: "pc", Enrollment: EnrollmentRequired, Origin: adminTestOrigin, Manager: m}).WrapManagement(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, ok := w.(io.ReaderFrom); ok {
			t.Fatal("unguarded ReaderFrom")
		}
		if _, ok := w.(interface{ Unwrap() http.ResponseWriter }); ok {
			t.Fatal("unguarded response writer")
		}
		http.ServeContent(w, r, "fixture.mp4", time.Unix(1, 0), bytes.NewReader(data))
	}))
	g := adminLogin(t, h, s)
	r := adminTestRequest("GET", "/api/v1/assets/fixture/content", nil, g)
	r.Header.Set("Range", "bytes=0-131071")
	w := newAdminTestWriter()
	w.afterWrite = func() {
		if revoke := adminCall(h, adminTestRequest("POST", AdminRevokePath, nil, g)); revoke.Code != 204 {
			t.Fatal("range revoke failed")
		}
	}
	h.ServeHTTP(w, r)
	if w.Code != 206 || w.Body.Len() == 0 || w.Body.Len() > 64<<10 || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("range delivered unexpected length %d", w.Body.Len())
	}
}

func TestAdminGateTransportWithoutDeadlinesFailsClosed(t *testing.T) {
	m, s := adminTestManager(t)
	calls := 0
	h := NewAdminGate(AdminGateConfig{Mode: "pc", Enrollment: EnrollmentRequired, Origin: adminTestOrigin, Manager: m}).WrapManagement(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls++ }))
	body, _ := json.Marshal(map[string]string{"credential": s.Reveal()})
	r := adminTestRequest("POST", AdminLoginPath, bytes.NewReader(body), adminTestGrant{})
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 503 || strings.Contains(w.Body.String(), "session") {
		t.Fatal("unbounded login transport accepted")
	}
	g := adminLogin(t, h, s)
	w = httptest.NewRecorder()
	h.ServeHTTP(w, adminTestRequest("POST", "/api/v1/jobs", nil, g))
	if w.Code != 503 || calls != 0 {
		t.Fatal("unbounded protected transport invoked handler")
	}
}

func TestAdminGatePrewriteRevocationSuppressesHeaders(t *testing.T) {
	m, s := adminTestManager(t)
	var g adminTestGrant
	h := NewAdminGate(AdminGateConfig{Mode: "pc", Enrollment: EnrollmentRequired, Origin: adminTestOrigin, Manager: m}).WrapManagement(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Fixture-Sensitive", "synthetic")
		w.Header().Set("Content-Length", "99999")
		if err := m.Revoke(adminTestRequest("POST", AdminRevokePath, nil, g)); err != nil {
			t.Fatal(err)
		}
		w.WriteHeader(200)
		if _, err := w.Write([]byte("synthetic")); err == nil {
			t.Fatal("revoked write accepted")
		}
	}))
	g = adminLogin(t, h, s)
	w := adminCall(h, adminTestRequest("GET", "/api/v1/jobs", nil, g))
	if w.Code != 401 || w.Header().Get("X-Fixture-Sensitive") != "" || w.Header().Get("Content-Length") != "" || strings.Contains(w.Body.String(), "synthetic") {
		t.Fatal("prewrite revocation exposed handler representation")
	}
}

func TestAdminGateRevokeAfterRateExhaustion(t *testing.T) {
	m, s := adminTestManager(t)
	h := NewAdminGate(AdminGateConfig{Mode: "pc", Enrollment: EnrollmentRequired, Origin: adminTestOrigin, Manager: m}).WrapManagement(http.NotFoundHandler())
	g := adminLogin(t, h, s)
	for i := 0; i < adminauth.APIPeerRate; i++ {
		if _, err := m.Authorize(adminTestRequest("GET", "/api/v1/jobs", nil, g)); err != nil {
			t.Fatal("unexpected early limit")
		}
	}
	if w := adminCall(h, adminTestRequest("GET", "/api/v1/jobs", nil, g)); w.Code != 429 || w.Header().Get("Retry-After") != "60" {
		t.Fatal("API budget not exhausted")
	}
	if w := adminCall(h, adminTestRequest("POST", AdminRevokePath, nil, g)); w.Code != 204 {
		t.Fatal("revocation blocked by exhausted ordinary API budget")
	}
}

func TestAdminGateDoesNotReplaceSeparateWebhookAndAgentContracts(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	store, err := jobs.Open(ctx, filepath.Join(root, "jobs.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	archive, err := chat.Open(ctx, filepath.Join(root, "chat.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer archive.Close()
	webhook := WebhookHandler(&kick.Verifier{Subscriptions: map[string]kick.Subscription{}}, archive, store, jobs.NewBus())
	webhookReq := httptest.NewRequest(http.MethodPost, "/webhooks/kick", strings.NewReader("{}"))
	webhookReq.Header.Set("Content-Type", "application/json")
	webhookRec := httptest.NewRecorder()
	webhook.ServeHTTP(webhookRec, webhookReq)
	if webhookRec.Code != http.StatusForbidden || strings.Contains(webhookRec.Body.String(), "Admin request rejected") {
		t.Fatalf("Kick signature boundary was replaced by admin gate: %d %s", webhookRec.Code, webhookRec.Body.String())
	}

	coordinator, err := remote.Open(ctx, filepath.Join(root, "remote.sqlite"), remote.Config{AllowedKinds: []string{"media_probe"}})
	if err != nil {
		t.Fatal(err)
	}
	defer coordinator.Close()
	agentTLS := RemoteResumableHandler(coordinator, nil)
	agentReq := adminTestRequest(http.MethodPost, remote.ProtocolPrefix+"claim", strings.NewReader("{}"), adminTestGrant{})
	agentReq.Header.Set("Content-Type", "application/json")
	agentRec := httptest.NewRecorder()
	agentTLS.ServeHTTP(agentRec, agentReq)
	if agentRec.Code != http.StatusForbidden || !strings.Contains(agentRec.Body.String(), "tls_required") {
		t.Fatalf("agent TLS boundary was replaced by admin gate: %d %s", agentRec.Code, agentRec.Body.String())
	}

	// OAuth uses its own random-port loopback callback and single-use state;
	// that handler is never mounted in the Core management mux.
	m, _ := adminTestManager(t)
	management := NewAdminGate(AdminGateConfig{Mode: "pc", Enrollment: EnrollmentRequired, Origin: adminTestOrigin, Manager: m}).WrapManagement(http.NotFoundHandler())
	for _, p := range []string{"/oauth/callback", "/api/v1/remote/agent", "/webhooks/kick"} {
		if w := adminCall(management, adminTestRequest(http.MethodGet, p, nil, adminTestGrant{})); w.Code != http.StatusUnauthorized {
			t.Fatalf("separate protocol path %s gained a management path exemption: %d", p, w.Code)
		}
	}
}
