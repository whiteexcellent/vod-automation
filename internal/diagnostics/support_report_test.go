package diagnostics

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
)

const supportTestSecret = "TEST-SECRET-NEVER-EXPORT"

func supportTestRead(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func supportTestWrite(t *testing.T, name string, data []byte) {
	t.Helper()
	if err := os.WriteFile(name, data, 0600); err != nil {
		t.Fatal(err)
	}
}

func supportTestNames(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}

func supportTestExporter(t *testing.T, dir string) *Exporter {
	t.Helper()
	if runtime.GOOS != "windows" && runtime.GOOS != "linux" {
		t.Skip("native private directory export unsupported on this platform")
	}
	e, err := OpenExporter(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := e.Close(); err != nil {
			t.Error(err)
		}
	})
	return e
}

func supportTestRequest() SupportRequest {
	return SupportRequest{Consent: true, IncludeHealth: true}
}

func supportTestArchive(t *testing.T, raw []byte) (map[string][]byte, []string) {
	t.Helper()
	if len(raw) == 0 || len(raw) > MaxSupportBundleBytes {
		t.Fatal("archive outside bounded size")
	}
	r, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		t.Fatal(err)
	}
	if len(r.File) < 2 || len(r.File) > MaxSupportBundleFiles || r.Comment != "" {
		t.Fatal("archive count or comment")
	}
	parts := make(map[string][]byte, len(r.File))
	order := make([]string, 0, len(r.File))
	total := uint64(0)
	for _, f := range r.File {
		if f.Name != "manifest.json" && f.Name != "health.json" && f.Name != "diagnostics.json" {
			t.Fatal("unexpected name")
		}
		if _, exists := parts[f.Name]; exists || f.Method != zip.Store || f.CompressedSize64 != f.UncompressedSize64 || !f.Mode().IsRegular() || f.Mode().Perm() != 0600 || f.Comment != "" || f.Modified.Year() != 1980 {
			t.Fatal("unsafe ZIP entry")
		}
		if f.UncompressedSize64 > uint64(MaxSupportBundleBytes)-total {
			t.Fatal("uncompressed size outside limit")
		}
		total += f.UncompressedSize64
		reader, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		data, readErr := io.ReadAll(io.LimitReader(reader, int64(f.UncompressedSize64)+1))
		closeErr := reader.Close()
		if readErr != nil || closeErr != nil || uint64(len(data)) != f.UncompressedSize64 || !json.Valid(data) {
			t.Fatal("archive entry integrity failed")
		}
		parts[f.Name] = data
		order = append(order, f.Name)
	}
	var manifest supportManifest
	if err := json.Unmarshal(parts["manifest.json"], &manifest); err != nil || manifest.Version != 1 || len(manifest.Entries) != len(parts)-1 || order[0] != "manifest.json" {
		t.Fatal("manifest identity failed")
	}
	for i, item := range manifest.Entries {
		data, ok := parts[item.Name]
		digest := sha256.Sum256(data)
		if !ok || item.Name != order[i+1] || len(data) != item.Bytes || item.SHA256 != hex.EncodeToString(digest[:]) {
			t.Fatal("manifest digest mismatch")
		}
	}
	return parts, order
}

func TestSupportReportConsentAndClosedRequest(t *testing.T) {
	ctx := context.Background()
	l := mustLog(t, Config{})
	for _, tc := range []struct {
		name string
		raw  string
		want error
	}{
		{"absent", `{}`, ErrConsentRequired},
		{"false", `{"consent":false,"include_health":true}`, ErrConsentRequired},
		{"nothing-selected", `{"consent":true}`, ErrInvalid},
		{"duplicate", `{"consent":true,"consent":false,"include_health":true}`, ErrInvalid},
		{"escaped-duplicate", `{"consent":true,"conse\u006et":true,"include_health":true}`, ErrInvalid},
		{"case-alias", `{"Consent":true,"include_health":true}`, ErrInvalid},
		{"null", `{"consent":null,"include_health":true}`, ErrInvalid},
		{"wrong-type", `{"consent":"true","include_health":true}`, ErrInvalid},
		{"extra-object", `{"consent":true,"include_health":true} {}`, ErrInvalid},
		{"array", `[]`, ErrInvalid},
		{"unknown-mask", `{"consent":true,"operations":32768,"max_events":1}`, ErrInvalid},
		{"too-many", `{"consent":true,"operations":1,"max_events":1025}`, ErrInvalid},
		{"negative", `{"consent":true,"operations":1,"max_events":-1}`, ErrInvalid},
		{"no-mask", `{"consent":true,"max_events":1}`, ErrInvalid},
		{"no-count", `{"consent":true,"operations":1}`, ErrInvalid},
		{"correlation-alone", `{"consent":true,"include_health":true,"include_correlation":true}`, ErrInvalid},
		{"token", `{"consent":true,"include_health":true,"token":"` + supportTestSecret + `"}`, ErrInvalid},
		{"private-url", `{"consent":true,"include_health":true,"url":"https://private.invalid/?token=secret"}`, ErrInvalid},
		{"chat-content", `{"consent":true,"include_health":true,"chat":"PRIVATE CHAT TEXT"}`, ErrInvalid},
		{"path", `{"consent":true,"include_health":true,"path":"C:\\Users\\private\\chat.txt"}`, ErrInvalid},
		{"account", `{"consent":true,"include_health":true,"account_label":"PRIVATE ACCOUNT"}`, ErrInvalid},
		{"provider-response", `{"consent":true,"include_health":true,"provider_response":{"secret":"raw"}}`, ErrInvalid},
		{"health-injection", `{"consent":true,"include_health":{"core":"` + supportTestSecret + `"}}`, ErrInvalid},
		{"oversized", strings.Repeat(" ", MaxSupportRequestBytes+1), ErrInvalid},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := DecodeSupportRequest([]byte(tc.raw))
			if err != tc.want || got != (SupportRequest{}) {
				t.Fatalf("invalid selection accepted: %v", err)
			}
			if strings.Contains(err.Error(), supportTestSecret) || strings.Contains(err.Error(), "private.invalid") || strings.Contains(err.Error(), "PRIVATE CHAT") {
				t.Fatal("raw error leaked")
			}
		})
	}
	var reused = supportTestRequest()
	if err := json.Unmarshal([]byte(`{"consent":false,"include_health":true}`), &reused); err != ErrConsentRequired || reused != (SupportRequest{}) {
		t.Fatal("failed decoder retained old consent")
	}
	good := []byte(`{"consent":true,"include_health":true,"operations":1,"max_events":2,"include_correlation":false}`)
	if err := json.Unmarshal(good, &reused); err != nil || reused != (SupportRequest{Consent: true, IncludeHealth: true, Diagnostics: Selection{Mask(Core), 2, false}}) {
		t.Fatal("valid request rejected", err)
	}
	if r, err := DecodeSupportRequest([]byte{0xff}); err != ErrInvalid || r != (SupportRequest{}) {
		t.Fatal("invalid UTF-8 accepted")
	}
	var health SupportHealth
	if err := json.Unmarshal([]byte(`{"core":1,"message":"`+supportTestSecret+`"}`), &health); err != ErrInvalid || health != (SupportHealth{}) {
		t.Fatal("client-supplied health accepted")
	}
	if err := json.Unmarshal([]byte(`{"core":1}`), &health); err != ErrInvalid {
		t.Fatal("client-supplied health claim accepted")
	}
	if raw, err := BuildSupportReport(ctx, l, SupportRequest{}, SupportHealth{}); err != ErrConsentRequired || raw != nil {
		t.Fatal("implicit consent")
	}
	if raw, err := BuildSupportReport(ctx, nil, SupportRequest{Consent: true}, SupportHealth{}); err != ErrInvalid || raw != nil {
		t.Fatal("empty report")
	}
}

func TestSupportReportDeterministicAllowlist(t *testing.T) {
	ctx := context.Background()
	l := mustLog(t, Config{})
	c, err := NewCorrelation()
	if err != nil {
		t.Fatal(err)
	}
	var forged Correlation
	if err := json.Unmarshal([]byte(`{"nonce":"`+supportTestSecret+`","path":"C:/PRIVATE/chat.txt","correlation":"https://private.invalid","chat":"PRIVATE CHAT"}`), &forged); err != nil || forged != (Correlation{}) {
		t.Fatal("forged correlation accepted")
	}
	record(t, l, Core, Completed, c)
	record(t, l, Provider, Failed, c)
	record(t, l, Archive, NeedsReview, forged)
	if err := l.Record(Operation(255), Failed, c); err != ErrInvalid {
		t.Fatal("unknown operation entered log")
	}
	if err := l.Record(Core, Code(255), c); err != ErrInvalid {
		t.Fatal("unknown code entered log")
	}
	r := SupportRequest{Consent: true, IncludeHealth: true, Diagnostics: Selection{Mask(Core) | Mask(Archive), 2, false}}
	h := SupportHealth{Version: SupportVersion{Known: true, Minor: 6, Development: true}, Freshness: SupportStale, Core: SupportReady, Database: SupportDegraded, FFmpeg: SupportNotConfigured, FFprobe: SupportUnavailable, Multitrack: SupportReady}
	first, err := BuildSupportReport(ctx, l, r, h)
	if err != nil {
		t.Fatal(err)
	}
	second, err := BuildSupportReport(ctx, l, r, h)
	if err != nil || !bytes.Equal(first, second) || sha256.Sum256(first) != sha256.Sum256(second) {
		t.Fatal("same snapshot is not deterministic")
	}
	parts, order := supportTestArchive(t, first)
	if !reflect.DeepEqual(order, []string{"manifest.json", "health.json", "diagnostics.json"}) {
		t.Fatal("noncanonical order", order)
	}
	for _, forbidden := range []string{supportTestSecret, "private.invalid", "PRIVATE CHAT", "C:/PRIVATE", "PRIVATE ACCOUNT", "token=", hex.EncodeToString(c.nonce[:])} {
		if bytes.Contains(first, []byte(forbidden)) {
			t.Fatal("forbidden data in archive")
		}
	}
	var snapshot Snapshot
	if err := json.Unmarshal(parts["diagnostics.json"], &snapshot); err != nil || len(snapshot.Events) != 2 || snapshot.Events[0].Operation != "core" || snapshot.Events[0].Code != "completed" || snapshot.Events[1].Operation != "archive" || snapshot.Events[1].Code != "needs_review" || snapshot.IncludesCorrelation || snapshot.Truncated {
		t.Fatal("wrong diagnostic selection", err)
	}
	for _, event := range snapshot.Events {
		if event.Correlation != "" {
			t.Fatal("default correlation leak")
		}
	}
	var health map[string]json.RawMessage
	if err := json.Unmarshal(parts["health.json"], &health); err != nil || len(health) != 4 || string(health["version"]) != "1" {
		t.Fatal("unexpected system envelope")
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(health["health"], &fields); err != nil || len(fields) != 22 {
		t.Fatal("unexpected health schema", err)
	}
	for _, key := range []string{"application_version", "freshness", "core", "database", "disk", "cpu", "memory", "queue", "network", "kick_api", "webhook", "chat_coverage", "youtube_oauth", "provider_quota", "remote_agents", "backup", "ffmpeg", "ffprobe", "multitrack", "hardware_encoding", "remote_transfer", "backup_restore"} {
		if _, exists := fields[key]; !exists {
			t.Fatal("missing allowlisted field", key)
		}
	}
	if string(fields["freshness"]) != `"stale"` || string(fields["core"]) != `"ready"` || string(fields["database"]) != `"degraded"` || string(fields["disk"]) != `"unknown"` || string(fields["ffmpeg"]) != `"not_configured"` || string(fields["ffprobe"]) != `"unavailable"` {
		t.Fatal("status semantics changed")
	}
	r.IncludeHealth = false
	r.Diagnostics.IncludeCorrelation = true
	correlated, err := BuildSupportReport(ctx, l, r, SupportHealth{Core: SupportStatus(255)})
	if err != nil {
		t.Fatal(err)
	}
	parts, order = supportTestArchive(t, correlated)
	if !reflect.DeepEqual(order, []string{"manifest.json", "diagnostics.json"}) || json.Unmarshal(parts["diagnostics.json"], &snapshot) != nil || !snapshot.IncludesCorrelation || snapshot.Events[0].Correlation != hex.EncodeToString(c.nonce[:]) || snapshot.Events[1].Correlation != "" {
		t.Fatal("explicit correlation or unselected health contract")
	}
	healthOnly, err := BuildSupportReport(ctx, nil, supportTestRequest(), h)
	if err != nil {
		t.Fatal(err)
	}
	_, order = supportTestArchive(t, healthOnly)
	if !reflect.DeepEqual(order, []string{"manifest.json", "health.json"}) {
		t.Fatal("unselected diagnostics included")
	}
}

func TestSupportReportBoundsAndArchiveGuards(t *testing.T) {
	ctx := context.Background()
	l := mustLog(t, Config{MaxSegments, MaxEventsPerSegment})
	c, err := NewCorrelation()
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < MaxEvents; i++ {
		record(t, l, Authentication, IntegrityMismatch, c)
	}
	r := SupportRequest{Consent: true, IncludeHealth: true, Diagnostics: Selection{AllOperations, MaxEvents, true}}
	raw, err := BuildSupportReport(ctx, l, r, SupportHealth{})
	if err != nil {
		t.Fatal(err)
	}
	parts, _ := supportTestArchive(t, raw)
	var snapshot Snapshot
	if err := json.Unmarshal(parts["diagnostics.json"], &snapshot); err != nil || len(snapshot.Events) != MaxEvents || snapshot.Truncated {
		t.Fatal("maximum log snapshot incomplete")
	}
	r.Diagnostics.MaxEvents++
	if raw, err := BuildSupportReport(ctx, l, r, SupportHealth{}); raw != nil || err != ErrInvalid {
		t.Fatal("unbounded selection accepted")
	}
	for _, health := range []SupportHealth{{Core: SupportStatus(255)}, {Freshness: SupportFreshness(255)}, {Version: SupportVersion{Minor: 1}}} {
		if raw, err := BuildSupportReport(ctx, nil, supportTestRequest(), health); raw != nil || err != ErrInvalid {
			t.Fatal("invalid health accepted")
		}
	}
	valid := []byte(`{}`)
	for _, tc := range []struct {
		name  string
		parts []supportPart
		want  error
	}{
		{"empty", nil, ErrInvalid},
		{"unknown", []supportPart{{"other.json", valid}}, ErrInvalid},
		{"duplicate", []supportPart{{"health.json", valid}, {"health.json", valid}}, ErrInvalid},
		{"reserved", []supportPart{{"manifest.json", valid}}, ErrInvalid},
		{"traversal", []supportPart{{"../health.json", valid}}, ErrInvalid},
		{"absolute", []supportPart{{"/health.json", valid}}, ErrInvalid},
		{"windows-path", []supportPart{{`C:\PRIVATE\health.json`, valid}}, ErrInvalid},
		{"case-alias", []supportPart{{"Health.json", valid}}, ErrInvalid},
		{"too-many", []supportPart{{"health.json", valid}, {"diagnostics.json", valid}, {"health.json", valid}}, ErrInvalid},
		{"malformed", []supportPart{{"health.json", []byte("not json")}}, ErrInvalid},
		{"entry-size", []supportPart{{"health.json", bytes.Repeat([]byte("x"), MaxSupportBundleBytes+1)}}, ErrQuota},
		{"total-size", []supportPart{{"health.json", append(append([]byte(`"`), bytes.Repeat([]byte("x"), MaxSupportBundleBytes/2)...), '"')}, {"diagnostics.json", append(append([]byte(`"`), bytes.Repeat([]byte("x"), MaxSupportBundleBytes/2)...), '"')}}, ErrQuota},
		{"manifest-overhead", []supportPart{{"health.json", append(append([]byte(`"`), bytes.Repeat([]byte("x"), MaxSupportBundleBytes-2)...), '"')}}, ErrQuota},
		{"zip-overhead", []supportPart{{"health.json", append(append([]byte(`"`), bytes.Repeat([]byte("x"), MaxSupportBundleBytes-300)...), '"')}}, ErrQuota},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if raw, err := encodeSupportArchive(ctx, tc.parts); raw != nil || err != tc.want {
				t.Fatalf("invalid archive accepted: %v", err)
			}
		})
	}
	// The actual output writer is independently bounded, even if future
	// archive metadata accounting is wrong.
	w := &supportZipBuffer{ctx: ctx}
	if n, err := w.Write(make([]byte, MaxSupportBundleBytes)); err != nil || n != MaxSupportBundleBytes {
		t.Fatal("writer rejected exact limit")
	}
	if n, err := w.Write([]byte{1}); n != 0 || err != ErrQuota || w.buf.Len() != MaxSupportBundleBytes {
		t.Fatal("writer exceeded hard limit")
	}
}

func TestSupportReportLocalExportPrivacyAndCollision(t *testing.T) {
	ctx := context.Background()
	dir := privateDiagnosticsDir(t)
	e := supportTestExporter(t, dir)
	plant := []byte(supportTestSecret + " https://private.invalid/chat?token=secret PRIVATE CHAT TEXT C:/Users/PRIVATE/chat.txt PRIVATE ACCOUNT raw provider response")
	priorName := "private-account-label.txt"
	supportTestWrite(t, filepath.Join(dir, priorName), plant)
	if out, err := e.ExportSupportReport(ctx, nil, SupportRequest{}, SupportHealth{}); err != ErrConsentRequired || out.Published || len(supportTestNames(t, dir)) != 1 {
		t.Fatal("no-consent export altered directory")
	}
	r := supportTestRequest()
	h := SupportHealth{Core: SupportReady}
	id := [16]byte{1}
	name, stage := supportReportNames(id)
	supportTestWrite(t, filepath.Join(dir, name), plant)
	if out, err := e.exportSupportReport(ctx, nil, r, h, id); err != ErrCollision || out.Published {
		t.Fatal("final collision not denied")
	}
	id = [16]byte{2}
	_, otherStage := supportReportNames(id)
	supportTestWrite(t, filepath.Join(dir, otherStage), plant)
	if out, err := e.exportSupportReport(ctx, nil, r, h, id); err != ErrCollision || out.Published {
		t.Fatal("staging collision not denied")
	}
	if !bytes.Equal(supportTestRead(t, filepath.Join(dir, name)), plant) || !bytes.Equal(supportTestRead(t, filepath.Join(dir, otherStage)), plant) {
		t.Fatal("existing file modified")
	}
	if _, err := os.Lstat(filepath.Join(dir, stage)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("collision left stage")
	}
	out, err := e.ExportSupportReport(ctx, nil, r, h)
	if err != nil || !out.Published || !strings.HasPrefix(out.Name, "support-report-") || !strings.HasSuffix(out.Name, ".zip") || filepath.Base(out.Name) != out.Name {
		t.Fatalf("valid local export %v", err)
	}
	raw := supportTestRead(t, filepath.Join(dir, out.Name))
	digest := sha256.Sum256(raw)
	if len(raw) != out.Bytes || out.SHA256 != hex.EncodeToString(digest[:]) || bytes.Contains(raw, plant) || bytes.Contains(raw, []byte(supportTestSecret)) || bytes.Contains(raw, []byte(priorName)) || bytes.Contains(raw, []byte(dir)) || len(supportTestNames(t, dir)) != 4 {
		t.Fatal("export readback/privacy mismatch")
	}
	supportTestArchive(t, raw)
	if !bytes.Equal(supportTestRead(t, filepath.Join(dir, priorName)), plant) {
		t.Fatal("unrelated file modified")
	}
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	if out, err := e.ExportSupportReport(ctx, nil, r, h); err != ErrClosed || out.Published {
		t.Fatal("closed exporter wrote report")
	}
}

type supportTestContext struct {
	context.Context
	check func() error
}

func (c supportTestContext) Err() error { return c.check() }

func TestSupportReportCancellationAndNoReplace(t *testing.T) {
	dir := privateDiagnosticsDir(t)
	e := supportTestExporter(t, dir)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	r := supportTestRequest()
	if raw, err := BuildSupportReport(ctx, nil, r, SupportHealth{}); raw != nil || !errors.Is(err, context.Canceled) {
		t.Fatal("pre-canceled build accepted")
	}
	if out, err := e.ExportSupportReport(ctx, nil, r, SupportHealth{}); out.Published || !errors.Is(err, context.Canceled) || len(supportTestNames(t, dir)) != 0 {
		t.Fatal("pre-canceled export wrote data")
	}
	l := mustLog(t, Config{MaxSegments, MaxEventsPerSegment})
	for i := 0; i < MaxEvents; i++ {
		record(t, l, Core, Completed, Correlation{})
	}
	raw, err := BuildSupportReport(context.Background(), l, SupportRequest{Consent: true, Diagnostics: Selection{Mask(Core), MaxEvents, false}}, SupportHealth{})
	if err != nil || len(raw) <= 32<<10 {
		t.Fatal("bounded large fixture required", err)
	}
	for _, late := range []bool{false, true} {
		t.Run(fmt.Sprintf("cancel-before-publish-late=%t", late), func(t *testing.T) {
			id := [16]byte{3}
			_, stage := supportReportNames(id)
			seen := false
			hook := supportTestContext{context.Background(), func() error {
				st, err := os.Stat(filepath.Join(dir, stage))
				if err == nil && ((!late && st.Size() >= 32<<10) || (late && st.Size() == int64(len(raw)))) {
					seen = true
					return context.Canceled
				}
				return nil
			}}
			out, err := publishSupportReport(hook, e.root, raw, id)
			if !seen || !errors.Is(err, context.Canceled) || out.Published || len(supportTestNames(t, dir)) != 0 {
				t.Fatalf("cancellation not fenced: %v", err)
			}
		})
	}
	// Competing creation immediately before the real no-replace link.
	id := [16]byte{4}
	name, stage := supportReportNames(id)
	prior := []byte("preserve competing final")
	created := false
	hook := supportTestContext{context.Background(), func() error {
		st, err := os.Stat(filepath.Join(dir, stage))
		if err == nil && st.Size() == int64(len(raw)) && !created {
			created = true
			supportTestWrite(t, filepath.Join(dir, name), prior)
		}
		return nil
	}}
	out, err := publishSupportReport(hook, e.root, raw, id)
	if !created || out.Published || !errors.Is(err, ErrCollision) || len(supportTestNames(t, dir)) != 1 || !bytes.Equal(supportTestRead(t, filepath.Join(dir, name)), prior) {
		t.Fatal("no-replace publication fence failed", err)
	}
}

func TestSupportReportDirectoryLimitsAndSymlinks(t *testing.T) {
	ctx := context.Background()
	r := supportTestRequest()
	t.Run("file-count", func(t *testing.T) {
		dir := privateDiagnosticsDir(t)
		e := supportTestExporter(t, dir)
		for i := 0; i < MaxDirectoryFiles-1; i++ {
			supportTestWrite(t, filepath.Join(dir, fmt.Sprintf("old-%d", i)), nil)
		}
		if out, err := e.ExportSupportReport(ctx, nil, r, SupportHealth{}); err != ErrQuota || out.Published || len(supportTestNames(t, dir)) != MaxDirectoryFiles-1 {
			t.Fatal("directory file-count quota failed")
		}
	})
	t.Run("byte-count", func(t *testing.T) {
		dir := privateDiagnosticsDir(t)
		e := supportTestExporter(t, dir)
		name := filepath.Join(dir, "unrelated-large-file")
		supportTestWrite(t, name, nil)
		if err := os.Truncate(name, MaxDirectoryBytes); err != nil {
			t.Fatal(err)
		}
		if out, err := e.ExportSupportReport(ctx, nil, r, SupportHealth{}); err != ErrQuota || out.Published || len(supportTestNames(t, dir)) != 1 {
			t.Fatal("directory byte quota failed")
		}
	})
	t.Run("traversal", func(t *testing.T) {
		dir := privateDiagnosticsDir(t)
		for _, name := range []string{"relative", dir + string(filepath.Separator) + "..", dir + string(filepath.Separator) + ".legacy-local"} {
			if e, err := OpenExporter(name); err != ErrInvalid || e != nil {
				t.Fatal("invalid directory accepted")
			}
		}
	})
	t.Run("symlink-directory", func(t *testing.T) {
		target := t.TempDir()
		link := filepath.Join(t.TempDir(), "linked")
		if err := os.Symlink(target, link); err != nil {
			t.Skip("native symlink creation unavailable")
		}
		if e, err := OpenExporter(link); err != ErrUnavailable || e != nil {
			t.Fatal("symlink directory accepted")
		}
		if len(supportTestNames(t, target)) != 0 {
			t.Fatal("symlink target changed")
		}
	})
	for _, kind := range []string{"final", "stage"} {
		t.Run("symlink-"+kind, func(t *testing.T) {
			dir := privateDiagnosticsDir(t)
			e := supportTestExporter(t, dir)
			target := filepath.Join(t.TempDir(), "private-file")
			prior := []byte(supportTestSecret)
			supportTestWrite(t, target, prior)
			id := [16]byte{5}
			name, stage := supportReportNames(id)
			if kind == "stage" {
				name = stage
			}
			if err := os.Symlink(target, filepath.Join(dir, name)); err != nil {
				t.Skip("native symlink creation unavailable")
			}
			if out, err := e.exportSupportReport(ctx, nil, r, SupportHealth{}, id); out.Published || err != ErrQuota || len(supportTestNames(t, dir)) != 1 || !bytes.Equal(supportTestRead(t, target), prior) {
				t.Fatal("symlink file not fenced", err)
			}
		})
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
