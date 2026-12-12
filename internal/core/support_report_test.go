package core

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/adminauth"
	"github.com/whiteexcellent/vod-automation/internal/diagnostics"
)

const reportHealthRequest = `{"consent":true,"include_health":true}`

func reportRequest(body string) *http.Request {
	r := adminTestRequest(http.MethodPost, SupportReportPath, strings.NewReader(body), adminTestGrant{})
	r.Header.Set("Content-Type", "application/json")
	return r
}

func reportConfig() SupportReportConfig {
	return SupportReportConfig{Origin: adminTestOrigin, Authorize: func(context.Context) error { return nil }}
}

func checkReportError(t *testing.T, w *adminTestWriter, status int) {
	t.Helper()
	if w.Code != status || w.Header().Get("Content-Disposition") != "" || w.Header().Get("Content-Type") != "application/json" || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("unexpected report failure response: %d %v", w.Code, w.Header())
	}
	if !json.Valid(w.Body.Bytes()) || strings.Contains(w.Body.String(), "private-fixture") || bytes.Contains(w.Body.Bytes(), []byte("PK\x03\x04")) {
		t.Fatal("invalid or disclosing error response")
	}
}

func reportEntries(t *testing.T, w *adminTestWriter) map[string][]byte {
	t.Helper()
	if w.Code != 200 || w.Header().Get("Content-Type") != "application/zip" || w.Header().Get("Content-Disposition") != `attachment; filename="support-report.zip"` || w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("X-Content-Type-Options") != "nosniff" || w.Header().Get("Content-Length") != strconv.Itoa(w.Body.Len()) || w.Body.Len() > diagnostics.MaxSupportBundleBytes {
		t.Fatalf("invalid report response: %d %v", w.Code, w.Header())
	}
	archive, err := zip.NewReader(bytes.NewReader(w.Body.Bytes()), int64(w.Body.Len()))
	if err != nil {
		t.Fatal(err)
	}
	entries := make(map[string][]byte)
	for _, f := range archive.File {
		if f.Method != zip.Store || (f.Name != "manifest.json" && f.Name != "health.json" && f.Name != "diagnostics.json") || entries[f.Name] != nil {
			t.Fatal("unexpected archive member")
		}
		r, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(io.LimitReader(r, diagnostics.MaxSupportBundleBytes+1))
		_ = r.Close()
		if err != nil || len(data) > diagnostics.MaxSupportBundleBytes || !json.Valid(data) {
			t.Fatal("invalid entry")
		}
		entries[f.Name] = data
	}
	if len(entries) > 3 || entries["manifest.json"] == nil {
		t.Fatal("invalid report manifest")
	}
	return entries
}

func TestSupportReportHandlerAuthorization(t *testing.T) {
	for _, cfg := range []SupportReportConfig{{}, {Origin: adminTestOrigin}, {Origin: "https://example.invalid", Authorize: reportConfig().Authorize}} {
		checkReportError(t, adminCall(NewSupportReportHandler(cfg), reportRequest(reportHealthRequest)), 503)
	}
	cfg := reportConfig()
	cfg.Authorize = func(context.Context) error { return errors.New("private-fixture") }
	checkReportError(t, adminCall(NewSupportReportHandler(cfg), reportRequest(reportHealthRequest)), 403)
	cfg.Authorize = AuthorizeSupportReportOperator
	h := NewSupportReportHandler(cfg)
	checkReportError(t, adminCall(h, reportRequest(reportHealthRequest)), 403)
	legacy := NewAdminGate(AdminGateConfig{Mode: "pc", Enrollment: EnrollmentNever, Origin: adminTestOrigin}).WrapManagement(h)
	checkReportError(t, adminCall(legacy, reportRequest(reportHealthRequest)), 403)
	// An actual synthetic authenticated gate supplies the private proof and
	// CSRF check. No persisted credential, native verifier or listener.
	m, secret := adminTestManager(t)
	gate := NewAdminGate(AdminGateConfig{Mode: "pc", Enrollment: EnrollmentRequired, Origin: adminTestOrigin, Manager: m}).WrapManagement(h)
	grant := adminLogin(t, gate, secret)
	r := adminTestRequest(http.MethodPost, SupportReportPath, strings.NewReader(reportHealthRequest), grant)
	r.Header.Set("Content-Type", "application/json")
	r.Header.Del(adminauth.CSRFHeader)
	w := adminCall(gate, r)
	if w.Code < 400 || w.Header().Get("Content-Disposition") != "" {
		t.Fatal("missing CSRF granted report")
	}
	r = adminTestRequest(http.MethodPost, SupportReportPath, strings.NewReader(reportHealthRequest), grant)
	r.Header.Set("Content-Type", "application/json")
	reportEntries(t, adminCall(gate, r))
}

func TestSupportReportHandlerBoundaryAndConsent(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*http.Request)
		want   int
	}{
		{"peer", func(r *http.Request) { r.RemoteAddr = "192.0.2.2:32123" }, 403},
		{"wrong-host", func(r *http.Request) { r.Host = "localhost:18765" }, 403},
		{"missing-origin", func(r *http.Request) { r.Header.Del("Origin") }, 403},
		{"cross-site", func(r *http.Request) { r.Header.Set("Sec-Fetch-Site", "same-site") }, 403},
		{"forwarded", func(r *http.Request) { r.Header.Set("X-Forwarded-For", "127.0.0.1") }, 403},
		{"query", func(r *http.Request) { r.URL.RawQuery = "path=private-fixture" }, 403},
		{"force-query", func(r *http.Request) { r.URL.ForceQuery = true }, 403},
		{"raw-path", func(r *http.Request) { r.URL.RawPath = "/api/v1/diagnostics/%73upport-report" }, 403},
		{"wrong-method", func(r *http.Request) { r.Method = http.MethodGet }, 405},
		{"form", func(r *http.Request) { r.Header.Set("Content-Type", "application/x-www-form-urlencoded") }, 400},
		{"duplicate-type", func(r *http.Request) { r.Header.Add("Content-Type", "application/json") }, 400},
		{"alias-type", func(r *http.Request) { r.Header["content-type"] = []string{"application/json"} }, 400},
		{"encoded", func(r *http.Request) { r.Header.Set("Content-Encoding", "gzip") }, 400},
		{"oversize-header", func(r *http.Request) { r.ContentLength = diagnostics.MaxSupportRequestBytes + 1 }, 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := reportRequest(reportHealthRequest)
			tc.mutate(r)
			checkReportError(t, adminCall(NewSupportReportHandler(reportConfig()), r), tc.want)
		})
	}
	for _, raw := range []string{
		`{"include_health":true}`, `{"consent":false,"include_health":true}`, `{"consent":true}`,
		`{"consent":true,"include_health":true,"path":"private-fixture"}`,
		`{"consent":true,"include_health":true,"health":{"core":"ready"}}`,
		`{"consent":true,"include_health":true,"destination":"private-fixture"}`,
		`{"consent":true,"\u0063onsent":true,"include_health":true}`,
		`{"Consent":true,"include_health":true}`, `{"consent":true,"include_health":null}`,
		`{"consent":true,"operations":2048,"max_events":1}`, `{"consent":true,"operations":1,"max_events":1025}`,
		`{"consent":true,"include_health":true} {}`, reportHealthRequest + strings.Repeat(" ", diagnostics.MaxSupportRequestBytes),
	} {
		r := reportRequest(raw)
		r.ContentLength = -1 // also exercise actual streamed byte bound
		checkReportError(t, adminCall(NewSupportReportHandler(reportConfig()), r), 400)
	}
	// A successful request does not retain consent for the next request.
	h := NewSupportReportHandler(reportConfig())
	reportEntries(t, adminCall(h, reportRequest(reportHealthRequest)))
	checkReportError(t, adminCall(h, reportRequest(`{"include_health":true}`)), 400)
	plain := httptest.NewRecorder() // unsupported I/O deadlines
	h.ServeHTTP(plain, reportRequest(reportHealthRequest))
	if plain.Code != 503 || plain.Header().Get("Content-Disposition") != "" {
		t.Fatal("unsupported deadline writer admitted")
	}
}

func TestSupportReportHandlerTypedObservationsAndSelection(t *testing.T) {
	obs := &SupportReportObservations{}
	cfg := reportConfig()
	cfg.Observations = obs
	h := NewSupportReportHandler(cfg)
	entries := reportEntries(t, adminCall(h, reportRequest(reportHealthRequest)))
	if len(entries) != 2 || !bytes.Contains(entries["health.json"], []byte(`"core":"unknown"`)) || !bytes.Contains(entries["health.json"], []byte(`"freshness":"unknown"`)) {
		t.Fatal("missing health was inferred ready")
	}
	observed := diagnostics.SupportHealth{Core: diagnostics.SupportReady, Freshness: diagnostics.SupportCurrent, FFmpeg: diagnostics.SupportUnavailable}
	obs.Observe(observed, time.Now().Add(-10*time.Minute))
	entries = reportEntries(t, adminCall(h, reportRequest(reportHealthRequest)))
	for _, want := range []string{`"core":"ready"`, `"freshness":"stale"`, `"ffmpeg":"unavailable"`, `"youtube_oauth":"unknown"`} {
		if !bytes.Contains(entries["health.json"], []byte(want)) {
			t.Fatalf("missing typed observation: %s", want)
		}
	}
	obs.Observe(observed, time.Now().Add(time.Hour))
	entries = reportEntries(t, adminCall(h, reportRequest(reportHealthRequest)))
	if !bytes.Contains(entries["health.json"], []byte(`"core":"unknown"`)) {
		t.Fatal("future observation admitted")
	}
	obs.Observe(diagnostics.SupportHealth{Core: 255}, time.Now())
	checkReportError(t, adminCall(h, reportRequest(reportHealthRequest)), 503)
	checkReportError(t, adminCall(h, reportRequest(`{"consent":true,"operations":1,"max_events":1}`)), 503)
	log, err := diagnostics.New(diagnostics.Config{})
	if err != nil {
		t.Fatal(err)
	}
	correlation, err := diagnostics.NewCorrelation()
	if err != nil {
		t.Fatal(err)
	}
	if err := log.Record(diagnostics.Core, diagnostics.Completed, correlation); err != nil {
		t.Fatal(err)
	}
	if err := log.Record(diagnostics.Provider, diagnostics.Failed, correlation); err != nil {
		t.Fatal(err)
	}
	cfg.Log = log
	entries = reportEntries(t, adminCall(NewSupportReportHandler(cfg), reportRequest(`{"consent":true,"operations":1,"max_events":1}`)))
	if len(entries) != 2 || entries["health.json"] != nil || !bytes.Contains(entries["diagnostics.json"], []byte(`"operation":"core"`)) || bytes.Contains(entries["diagnostics.json"], []byte(`"operation":"provider"`)) || bytes.Contains(entries["diagnostics.json"], []byte(`"correlation":`)) {
		t.Fatal("unselected data leaked")
	}
}

func TestSupportReportHandlerRechecksAndBusy(t *testing.T) {
	for _, denyAt := range []int{1, 2, 3, 4} {
		calls := 0
		cfg := reportConfig()
		cfg.Authorize = func(context.Context) error {
			calls++
			if calls >= denyAt {
				return adminauth.ErrUnauthorized
			}
			return nil
		}
		checkReportError(t, adminCall(NewSupportReportHandler(cfg), reportRequest(reportHealthRequest)), 403)
	}
	h := NewSupportReportHandler(reportConfig()).(*supportReportHandler)
	h.mu.Lock()
	checkReportError(t, adminCall(h, reportRequest(reportHealthRequest)), 429)
	h.mu.Unlock()
	reportEntries(t, adminCall(h, reportRequest(reportHealthRequest)))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	checkReportError(t, adminCall(h, reportRequest(reportHealthRequest).WithContext(ctx)), 403)
	log, err := diagnostics.New(diagnostics.Config{Segments: 8, EventsPerSegment: 128})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 500; i++ {
		if err := log.Record(diagnostics.Core, diagnostics.Completed, diagnostics.Correlation{}); err != nil {
			t.Fatal(err)
		}
	}
	cfg := reportConfig()
	cfg.Log = log
	allowed := true
	cfg.Authorize = func(context.Context) error {
		if !allowed {
			return adminauth.ErrUnauthorized
		}
		return nil
	}
	w := newAdminTestWriter()
	w.afterWrite = func() { allowed = false }
	NewSupportReportHandler(cfg).ServeHTTP(w, reportRequest(`{"consent":true,"operations":1,"max_events":500}`))
	expected, _ := strconv.Atoi(w.Header().Get("Content-Length"))
	if w.Body.Len() != 32<<10 || w.Body.Len() >= expected {
		t.Fatal("revoked response was not truncated before next chunk")
	}
}

func TestSupportReportIdentityBoundPreview(t *testing.T) {
	m, secret := adminTestManager(t)
	g := NewAdminGate(AdminGateConfig{Mode: "pc", Enrollment: EnrollmentRequired, Origin: adminTestOrigin, Manager: m})
	expected := SupportReportIdentity{"core-1", "data-1"}
	current := expected
	cfg := reportConfig()
	cfg.Authorize = BoundSupportReportAuthorizer(g, expected, func(context.Context) (SupportReportIdentity, error) { return current, nil })
	gate := g.WrapManagement(NewSupportReportHandler(cfg))
	grant := adminLogin(t, gate, secret)
	call := func() *adminTestWriter {
		r := adminTestRequest(http.MethodPost, SupportReportPath, strings.NewReader(reportHealthRequest), grant)
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Accept", "application/json")
		return adminCall(gate, r)
	}
	w := call()
	var parts map[string]json.RawMessage
	if w.Code != 200 || w.Header().Get("Content-Disposition") != `attachment; filename="support-report.json"` || json.Unmarshal(w.Body.Bytes(), &parts) != nil || len(parts) != 1 || parts["health.json"] == nil {
		t.Fatal(w.Code)
	}
	current.DataID = "other"
	checkReportError(t, call(), 403)
	current = expected
	current.InstanceID = "other"
	checkReportError(t, call(), 403)
}

func TestSupportReportUsesSharedHistoryAndHealth(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "events.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	history, err := diagnostics.OpenHistory(t.Context(), db)
	if err != nil {
		t.Fatal(err)
	}
	if err = history.Record(t.Context(), diagnostics.Queue, diagnostics.Started, diagnostics.Correlation{}); err != nil {
		t.Fatal(err)
	}
	var store diagnostics.HealthStore
	if err = store.Observe(diagnostics.FFmpegReady, 1, time.Now(), true); err != nil {
		t.Fatal(err)
	}
	cfg := reportConfig()
	cfg.History = history
	cfg.Health = &store
	r := reportRequest(`{"consent":true,"include_health":true,"operations":2,"max_events":1}`)
	r.Header.Set("Accept", "application/json")
	w := adminCall(NewSupportReportHandler(cfg), r)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"ffmpeg":"ready"`) || !strings.Contains(w.Body.String(), `"queue"`) {
		t.Fatal(w.Code, w.Body.String())
	}
}

func TestV2ReportDigest(t *testing.T) {
	r := reportRequest(reportHealthRequest)
	r.Header.Set("Accept", "application/json")
	w := adminCall(NewSupportReportHandler(reportConfig()), r)
	sum := sha256.Sum256(w.Body.Bytes())
	if w.Code != 200 || w.Header().Get("X-Report-Sha256") != hex.EncodeToString(sum[:]) {
		t.Fatal(w.Code)
	}
}
