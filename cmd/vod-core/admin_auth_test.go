package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/adminauth"
	"github.com/whiteexcellent/vod-automation/internal/core"
	"github.com/whiteexcellent/vod-automation/internal/diagnostics"
	"github.com/whiteexcellent/vod-automation/internal/jobs"
	_ "modernc.org/sqlite"
)

type diagnosticsTestResponseWriter struct {
	*httptest.ResponseRecorder
}

func (w *diagnosticsTestResponseWriter) SetReadDeadline(time.Time) error  { return nil }
func (w *diagnosticsTestResponseWriter) SetWriteDeadline(time.Time) error { return nil }

func newDiagnosticsTestResponseWriter() *diagnosticsTestResponseWriter {
	return &diagnosticsTestResponseWriter{ResponseRecorder: httptest.NewRecorder()}
}

func TestAdminOriginForListenRequiresCanonicalLoopback(t *testing.T) {
	for _, tc := range []struct {
		address string
		want    string
		bad     bool
	}{
		{address: "127.0.0.1:18765", want: "http://127.0.0.1:18765"},
		{address: "[::1]:18765", want: "http://[::1]:18765"},
		{address: "127.0.0.1:0", bad: true},
		{address: "127.0.0.1:018765", bad: true},
		{address: "localhost:18765", bad: true},
		{address: "0.0.0.0:18765", bad: true},
		{address: "192.0.2.1:18765", bad: true},
	} {
		t.Run(tc.address, func(t *testing.T) {
			got, err := adminOriginForListen(tc.address)
			if tc.bad {
				if err == nil || got != "" {
					t.Fatalf("noncanonical listener accepted: %q", got)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("origin %q err=%v want=%q", got, err, tc.want)
			}
		})
	}
}

func TestAdminRuntimeRequiresAnExplicitStartupPolicy(t *testing.T) {
	data := t.TempDir()
	dataID := "0123456789abcdef0123456789abcdef"
	for _, tc := range []struct {
		name, mode, store string
		required, legacy  bool
		wantErr           bool
	}{
		{name: "missing policy", mode: "pc", wantErr: true},
		{name: "server missing policy", mode: "server", wantErr: true},
		{name: "hybrid missing policy", mode: "hybrid", wantErr: true},
		{name: "server legacy", mode: "server", legacy: true, wantErr: true},
		{name: "hybrid legacy", mode: "hybrid", legacy: true, wantErr: true},
		{name: "both policies", mode: "pc", required: true, legacy: true, wantErr: true},
		{name: "store without required flag", mode: "pc", store: filepath.Join(data, "auth"), wantErr: true},
		{name: "required without store", mode: "pc", required: true, wantErr: true},
		{name: "explicit pc legacy", mode: "pc", legacy: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runtime, err := openAdminRuntime(context.Background(), tc.mode, "127.0.0.1:18765", data, dataID, tc.required, tc.legacy, tc.store, nil)
			if tc.wantErr {
				if err == nil || runtime != nil {
					t.Fatal("invalid startup policy accepted")
				}
				return
			}
			if err != nil || runtime == nil || runtime.Gate == nil || runtime.Manager != nil || runtime.Verifier != nil {
				t.Fatalf("legacy local runtime not explicitly selected: %+v %v", runtime, err)
			}
			runtime.Close()
		})
	}
}

func TestAdminRequiredEmptyStoreRefusesBeforeAnyListener(t *testing.T) {
	root := filepath.Join(t.TempDir(), "auth")
	data := filepath.Join(t.TempDir(), "data")
	for _, dir := range []string{root, data} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := probe.Addr().String()
	if err = probe.Close(); err != nil {
		t.Fatal(err)
	}
	runtime, err := openAdminRuntime(context.Background(), "pc", address, data, "0123456789abcdef0123456789abcdef", true, false, root, nil)
	if err == nil || runtime != nil {
		t.Fatal("empty or unsupported verifier store allowed authenticated startup")
	}
	entries, readErr := os.ReadDir(root)
	if readErr != nil {
		t.Fatal(readErr)
	}
	for _, entry := range entries {
		if entry.Name() != "auth.lock" {
			t.Fatalf("startup created enrollment evidence %q", entry.Name())
		}
	}
	listener, listenErr := net.Listen("tcp", address)
	if listenErr != nil {
		t.Fatalf("management listener was opened before auth verification: %v", listenErr)
	}
	_ = listener.Close()
}

// Exercise run itself, not merely the later gate: unsupported auth and
// inconsistent policies must stop before even creating the Core directory,
// acquiring its lock, or initializing/migrating SQLite. These invocations
// have no external provider settings and use only synthetic test paths.
func TestAdminStartupPreflightRefusesBeforeCreatingCoreState(t *testing.T) {
	for _, tc := range []struct {
		name        string
		args        []string
		want        string
		unsupported bool
	}{
		{name: "missing-policy", want: "select exactly one"},
		{name: "both-policies", args: []string{"--admin-auth-required", "--admin-auth-legacy-local"}, want: "select exactly one"},
		{name: "server-legacy", args: []string{"--mode", "server", "--admin-auth-legacy-local"}, want: "PC-only"},
		{name: "missing-store", args: []string{"--admin-auth-required"}, want: "existing absolute canonical"},
		{name: "unsupported-platform", args: []string{"--admin-auth-required"}, want: "startup refused", unsupported: true},
		{name: "studio-legacy", args: []string{"--admin-auth-legacy-local", "--admin-auth-studio-sha256", strings.Repeat("a", 64)}, want: "pin requires authenticated management"},
		{name: "studio-no-policy", args: []string{"--admin-auth-studio-sha256", strings.Repeat("a", 64)}, want: "pin requires authenticated management"},
		{name: "studio-empty-pin", args: []string{"--admin-auth-required", "--admin-auth-studio-sha256", ""}, want: "invalid --admin-auth-studio-sha256"},
		{name: "studio-invalid-pin", args: []string{"--admin-auth-required", "--admin-auth-studio-sha256", strings.Repeat("A", 64)}, want: "invalid --admin-auth-studio-sha256"},
		{name: "studio-unsupported-platform", args: []string{"--admin-auth-required", "--admin-auth-studio-sha256", strings.Repeat("a", 64)}, want: "startup refused", unsupported: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.unsupported && !errors.Is(adminauth.NativeStoreAvailability(), adminauth.ErrStoreUnsupported) {
				t.Skip("native backend available; this case verifies unsupported-platform refusal")
			}
			base := t.TempDir()
			data := filepath.Join(base, "absent-data")
			root := filepath.Join(base, "existing-auth")
			if err := os.Mkdir(root, 0700); err != nil {
				t.Fatal(err)
			}
			marker := filepath.Join(root, "synthetic-marker")
			if err := os.WriteFile(marker, []byte("unchanged"), 0600); err != nil {
				t.Fatal(err)
			}
			args := append([]string{"vod-core", "--data-dir", data, "--disable-media"}, tc.args...)
			if tc.unsupported {
				args = append(args, "--admin-auth-store", root)
			}
			oldArgs, oldFlags := os.Args, flag.CommandLine
			os.Args = args
			flag.CommandLine = flag.NewFlagSet("vod-core", flag.ContinueOnError)
			defer func() { os.Args, flag.CommandLine = oldArgs, oldFlags }()
			err := run()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("startup refusal = %v; want %q", err, tc.want)
			}
			if tc.unsupported && !errors.Is(err, adminauth.ErrStoreUnsupported) {
				t.Fatal("unsupported native backend lost its error class")
			}
			if _, err := os.Lstat(data); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("refused startup touched Core data directory: %v", err)
			}
			entries, err := os.ReadDir(root)
			if err != nil || len(entries) != 1 || entries[0].Name() != "synthetic-marker" {
				t.Fatalf("refused startup touched verifier directory: %v", err)
			}
			if got, err := os.ReadFile(marker); err != nil || string(got) != "unchanged" {
				t.Fatalf("refused startup changed verifier evidence: %v", err)
			}
		})
	}
}

func TestDiagnosticsRuntimeUsesDedicatedHistoryAndClosesDatabase(t *testing.T) {
	ctx := context.Background()
	dir := privateDiagnosticsDir(t)
	runtime := openDiagnosticsRuntime(ctx, dir)
	if !runtime.Trusted() || runtime.Health == nil || runtime.Log == nil || runtime.History == nil {
		t.Fatal("private diagnostics history was not initialized")
	}
	path := filepath.Join(dir, "diagnostics.sqlite")
	info, err := os.Lstat(path)
	if err != nil || !privateDiagnosticsFile(info) {
		t.Fatalf("diagnostics database is not a private regular file: %v", err)
	}
	for _, other := range []string{"studio.sqlite", "chat.sqlite", "remote.sqlite"} {
		if _, err := os.Lstat(filepath.Join(dir, other)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("diagnostics startup touched application database %s: %v", other, err)
		}
	}
	runtime.Record(ctx, diagnostics.Core, diagnostics.Started)
	if got := runtime.Log.Stats().Retained; got != 1 {
		t.Fatalf("in-memory log did not receive event: %d", got)
	}
	db := runtime.DB
	if err = runtime.Close(); err != nil {
		t.Fatal(err)
	}
	if err = db.PingContext(ctx); err == nil {
		t.Fatal("diagnostics SQLite database remained open after close")
	}
	reopened := openDiagnosticsRuntime(ctx, dir)
	defer reopened.Close()
	if !reopened.Trusted() || reopened.Log.Stats().Retained != 1 {
		t.Fatal("diagnostics history did not restore its persisted event")
	}
}

func TestDiagnosticsRuntimeFailsSoftWhenDedicatedPathIsUntrusted(t *testing.T) {
	ctx := context.Background()
	dir := privateDiagnosticsDir(t)
	if err := os.Mkdir(filepath.Join(dir, "diagnostics.sqlite"), 0700); err != nil {
		t.Fatal(err)
	}
	runtime := openDiagnosticsRuntime(ctx, dir)
	defer runtime.Close()
	if runtime == nil || runtime.Health == nil || runtime.Trusted() {
		t.Fatal("untrusted diagnostics path enabled persistent health or reports")
	}
	if st, err := os.Stat(filepath.Join(dir, "diagnostics.sqlite")); err != nil || !st.IsDir() {
		t.Fatal("fail-soft startup modified the untrusted diagnostics path")
	}
}

func TestDiagnosticsRuntimeFailsSoftWhenHistoryRestoreFails(t *testing.T) {
	ctx := context.Background()
	dir := privateDiagnosticsDir(t)
	path := filepath.Join(dir, "diagnostics.sqlite")
	db, err := sql.Open("sqlite", filepath.ToSlash(path))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.ExecContext(ctx, "CREATE TABLE diagnostic_event (broken INTEGER NOT NULL)"); err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	if err = os.Chmod(path, 0600); err != nil {
		t.Fatal(err)
	}

	runtime := openDiagnosticsRuntime(ctx, dir)
	defer runtime.Close()
	if runtime == nil || runtime.Health == nil || runtime.Trusted() || runtime.DB != nil || runtime.History != nil || runtime.Log != nil {
		t.Fatal("failed history restore exposed a partially trusted diagnostics runtime")
	}

	check, err := sql.Open("sqlite", filepath.ToSlash(path))
	if err != nil {
		t.Fatal(err)
	}
	defer check.Close()
	var columns int
	if err = check.QueryRowContext(ctx, "SELECT count(*) FROM pragma_table_info('diagnostic_event')").Scan(&columns); err != nil || columns != 1 {
		t.Fatalf("failed restore modified the pre-existing diagnostics database: columns=%d err=%v", columns, err)
	}
}

func TestDiagnosticsPublisherUsesOnlyVerifiedLocalObservations(t *testing.T) {
	dir := privateDiagnosticsDir(t)
	store, err := jobs.Open(context.Background(), filepath.Join(dir, "studio.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	diag := openDiagnosticsRuntime(context.Background(), dir)
	defer diag.Close()
	if !diag.Trusted() {
		t.Fatal("trusted diagnostics runtime unavailable")
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := startDiagnosticsPublisher(ctx, store, diag, false, dir, 0)
	now := time.Now()
	samples := diag.Health.Snapshot(now, 2*time.Minute)
	if q := samples[diagnostics.QueuePending]; q.Value == nil || *q.Value != 0 || q.State != "current" {
		t.Fatalf("queue observation did not come from the real empty store: %+v", q)
	}
	if samples[diagnostics.FFmpegReady].Value != nil || samples[diagnostics.FFprobeReady].Value != nil {
		t.Fatal("media readiness was inferred without a successful engine construction")
	}
	cancel()
	<-done

	ctx, cancel = context.WithCancel(context.Background())
	done = startDiagnosticsPublisher(ctx, store, diag, true, dir, 0)
	samples = diag.Health.Snapshot(time.Now(), 2*time.Minute)
	if f := samples[diagnostics.FFmpegReady]; f.Value == nil || *f.Value != 1 || f.State != "current" {
		t.Fatalf("verified FFmpeg readiness missing: %+v", f)
	}
	if f := samples[diagnostics.FFprobeReady]; f.Value == nil || *f.Value != 1 || f.State != "current" {
		t.Fatalf("verified FFprobe readiness missing: %+v", f)
	}
	cancel()
	<-done
}

func TestBoundSupportReportHandlerReadsLiveStoreIdentity(t *testing.T) {
	ctx := context.Background()
	dir := privateDiagnosticsDir(t)
	storePath := filepath.Join(dir, "studio.sqlite")
	store, err := jobs.Open(ctx, storePath)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	dataID, err := store.DataID(ctx)
	if err != nil {
		t.Fatal(err)
	}
	diag := openDiagnosticsRuntime(ctx, dir)
	defer diag.Close()
	if !diag.Trusted() {
		t.Fatal("trusted diagnostics history unavailable")
	}
	record, secret, err := adminauth.Enroll()
	if err != nil {
		t.Fatal(err)
	}
	const origin = "http://127.0.0.1:18765"
	manager, err := adminauth.New(record, adminauth.Config{Origin: origin, SessionTTL: 5 * time.Minute, IdleTTL: time.Minute, MaxSessions: 2})
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()
	gate := core.NewAdminGate(core.AdminGateConfig{Mode: "pc", Enrollment: core.EnrollmentRequired, Origin: origin, Manager: manager})
	const instanceID = "diagnostics-instance"
	report := boundSupportReportHandler(gate, origin, instanceID, dataID, store, diag)
	if report == nil {
		t.Fatal("trusted report handler was not constructed")
	}
	server := (&core.Server{
		Store: store, InstanceID: instanceID, DiagnosticsHealth: diag.Health,
		DiagnosticsEnabled: true, SupportReport: report,
		AllowedHosts: map[string]bool{"127.0.0.1:18765": true},
	}).Handler()
	protected := gate.WrapManagement(server)
	loginBody, _ := json.Marshal(map[string]string{"credential": secret.Reveal()})
	login := httptest.NewRequest(http.MethodPost, core.AdminLoginPath, bytes.NewReader(loginBody))
	login.Host = "127.0.0.1:18765"
	login.RemoteAddr = "127.0.0.1:32123"
	login.Header.Set("Origin", origin)
	login.Header.Set("Sec-Fetch-Site", "same-origin")
	login.Header.Set("Content-Type", "application/json")
	loginResponse := newDiagnosticsTestResponseWriter()
	protected.ServeHTTP(loginResponse, login)
	var grant struct {
		Session string `json:"session"`
		CSRF    string `json:"csrf"`
	}
	if loginResponse.Code != http.StatusOK || json.Unmarshal(loginResponse.Body.Bytes(), &grant) != nil || grant.Session == "" || grant.CSRF == "" {
		t.Fatalf("synthetic local login failed: %d", loginResponse.Code)
	}
	const selection = `{"consent":true,"include_health":true,"operations":2,"max_events":1}`
	makeReport := func(session, csrf, instanceHeader string) *diagnosticsTestResponseWriter {
		t.Helper()
		r := httptest.NewRequest(http.MethodPost, core.SupportReportPath, strings.NewReader(selection))
		r.Host = "127.0.0.1:18765"
		r.RemoteAddr = "127.0.0.1:32123"
		r.Header.Set("Origin", origin)
		r.Header.Set("Sec-Fetch-Site", "same-origin")
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Accept", "application/json")
		if session != "" {
			r.Header.Set("Authorization", "Bearer "+session)
		}
		if csrf != "" {
			r.Header.Set(adminauth.CSRFHeader, csrf)
		}
		if instanceHeader != "" {
			r.Header.Set("X-VOD-Instance-ID", instanceHeader)
		}
		w := newDiagnosticsTestResponseWriter()
		protected.ServeHTTP(w, r)
		return w
	}
	if w := makeReport("", "", ""); w.Code != http.StatusUnauthorized {
		t.Fatalf("report without session: %d", w.Code)
	}
	if w := makeReport(grant.Session, "", ""); w.Code != http.StatusForbidden {
		t.Fatalf("report without CSRF: %d", w.Code)
	}
	if w := makeReport(grant.Session, grant.CSRF, "different-instance"); w.Code != http.StatusConflict {
		t.Fatalf("report with stale instance: %d", w.Code)
	}
	if w := makeReport(grant.Session, grant.CSRF, ""); w.Code != http.StatusOK ||
		w.Header().Get("Content-Type") != "application/json" ||
		w.Header().Get("Content-Disposition") != `attachment; filename="support-report.json"` {
		t.Fatalf("bound report failed: %d %v", w.Code, w.Header())
	}
	raw, err := sql.Open("sqlite", filepath.ToSlash(storePath))
	if err != nil {
		t.Fatal(err)
	}
	differentID := strings.Repeat("0", 32)
	if differentID == dataID {
		differentID = strings.Repeat("1", 32)
	}
	_, err = raw.ExecContext(ctx, "UPDATE settings SET value=? WHERE key='data_id_v1'", differentID)
	closeErr := raw.Close()
	if err != nil || closeErr != nil {
		t.Fatalf("synthetic data identity change: %v %v", err, closeErr)
	}
	if w := makeReport(grant.Session, grant.CSRF, ""); w.Code != http.StatusForbidden {
		t.Fatalf("report ignored live data identity change: %d", w.Code)
	}
	if unavailable := boundSupportReportHandler(gate, origin, instanceID, dataID, store, &diagnosticsRuntime{Health: &diagnostics.HealthStore{}}); unavailable != nil {
		t.Fatal("support report was exposed without trusted persistent history")
	}
}

// Exercise the actual rooted snapshot reader on disk without enrolling a
// native verifier, opening a listener or building real web assets.
func TestAdminStudioSnapshotDiskPin(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "assets"), 0700); err != nil {
		t.Fatal(err)
	}
	const worker = "assets/admin-media-worker-0123456789abcdef.js"
	const main = "assets/index-AbcDef12.js"
	const index = `<!doctype html>
<html lang="tr">
  <head>
    <meta charset="UTF-8" />
    <meta name="viewport" content="width=device-width, initial-scale=1.0" />
    <meta name="theme-color" content="#141820" />
    <title>VOD Automation Studio</title>
    <script type="module" crossorigin src="/assets/index-AbcDef12.js"></script>
  </head>
  <body><div id="app"></div></body>
</html>
`
	// Deliberately enumerate in canonical ascending path order and hash
	// independently of the production implementation.
	fixture := []struct{ rel, body string }{
		{worker, "/* synthetic worker */"},
		{main, `const worker="/assets/admin-media-worker-0123456789abcdef.js";`},
		{"index.html", index},
	}
	h := sha256.New()
	for _, file := range fixture {
		if err := os.WriteFile(filepath.Join(dir, filepath.FromSlash(file.rel)), []byte(file.body), 0600); err != nil {
			t.Fatal(err)
		}
		_, _ = fmt.Fprintf(h, "%x  %s\n", sha256.Sum256([]byte(file.body)), file.rel)
	}
	pin := fmt.Sprintf("%x", h.Sum(nil))
	if snap, err := prepareAdminStudioSnapshot(dir, strings.Repeat("0", 64)); err == nil || snap != nil {
		t.Fatal("wrong snapshot pin accepted")
	}
	snap, err := prepareAdminStudioSnapshot(dir, pin)
	if err != nil || snap == nil || len(snap.paths) != 4 {
		t.Fatalf("valid snapshot refused: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, filepath.FromSlash(worker)), []byte("changed after snapshot"), 0600); err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	snap.handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/"+worker, nil))
	if w.Code != 200 || w.Body.String() != fixture[0].body || w.Header().Get("Service-Worker-Allowed") != "/" {
		t.Fatal("snapshot response did not retain verified worker bytes")
	}
	if snap, err := prepareAdminStudioSnapshot(dir, pin); err == nil || snap != nil {
		t.Fatal("changed bundle accepted at next startup")
	}
}

// Go creates the numbered child of T.TempDir with 0777 minus umask.
// Model the owner-only data directory even when the runner uses 0022.
func privateDiagnosticsDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	return dir
}
