package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func testConfig(t *testing.T) configuration {
	t.Helper()
	dir := t.TempDir()
	core := filepath.Join(dir, "vod-core.exe")
	web := filepath.Join(dir, "web", "dist")
	if err := os.MkdirAll(web, 0700); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{core, filepath.Join(web, "index.html")} {
		if err := os.WriteFile(p, []byte("synthetic fixture"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	return configuration{core: core, studio: filepath.Join(dir, "vod-studio.exe"), data: filepath.Join(dir, "data"), web: web, mode: "pc", exe: filepath.Join(dir, "vod-tray.exe")}
}

func testChild(onStop func()) *managedChild {
	reader, writer := io.Pipe()
	child := &managedChild{input: writer, done: make(chan struct{})}
	go func() {
		_, _ = io.Copy(io.Discard, reader)
		reader.Close()
		if onStop != nil {
			onStop()
		}
		close(child.done)
	}()
	return child
}
func argValue(args []string, key string) string {
	for i := range args {
		if args[i] == key && i+1 < len(args) {
			return args[i+1]
		}
	}
	return ""
}

func TestControllerOwnsOneCoreAndStopsThroughPipe(t *testing.T) {
	cfg := testConfig(t)
	var c *controller
	var launched int
	var paused atomic.Bool
	var wrong atomic.Bool
	var posts atomic.Int32
	var instance string
	var browsed string
	launcher := func(exe string, args []string, dir, log string) (*managedChild, error) {
		launched++
		if exe != cfg.core || dir != filepath.Dir(cfg.core) || argValue(args, "--data-dir") != cfg.data || argValue(args, "--web-dir") != cfg.web || argValue(args, "--mode") != "pc" || !strings.Contains(strings.Join(args, " "), "--shutdown-stdin") || !strings.Contains(strings.Join(args, " "), "--admin-auth-legacy-local") {
			t.Errorf("unexpected launch args: %v", args)
		}
		instance = argValue(args, "--instance-id")
		if len(instance) != 64 {
			t.Error("missing instance identity")
		}
		if !strings.Contains(strings.Join(args, " "), "--disable-media") || argValue(args, "--ffmpeg") != "" || argValue(args, "--ffprobe") != "" {
			t.Errorf("degraded start should explicitly disable media: %v", args)
		}
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPost && r.Header.Get("X-VOD-Instance-ID") != instance {
				t.Error("wrong request identity")
			}
			if r.Method == http.MethodGet && r.Header.Get("X-VOD-Instance-ID") != "" {
				t.Error("health/read requests must not disclose the expected identity")
			}
			switch r.URL.Path {
			case "/api/v1/health":
				id := instance
				if wrong.Load() {
					id = "foreign"
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"status": "ok", "version": "test", "mode": "pc", "instance_id": id, "paused": paused.Load(), "capabilities": map[string]any{"media_probe": map[string]bool{"available": false}}})
			case "/api/v1/automation/pause", "/api/v1/automation/resume":
				if r.Method != http.MethodPost {
					t.Error("not POST")
				}
				posts.Add(1)
				paused.Store(strings.HasSuffix(r.URL.Path, "/pause"))
				_, _ = io.WriteString(w, `{"ok":true}`)
			case "/api/v1/jobs":
				_, _ = io.WriteString(w, `{"items":[{},{}],"next_cursor":"more"}`)
			default:
				w.WriteHeader(404)
			}
		}))
		c.baseURL = s.URL
		c.address = strings.TrimPrefix(s.URL, "http://")
		return testChild(s.Close), nil
	}
	c = newController(cfg, launcher, func(raw string) error { browsed = raw; return nil })
	c.inspectMedia = func(string) mediaSetup { return mediaSetup{bundled: "missing", path: "missing"} }
	c.address = "127.0.0.1:0"
	c.startWait = time.Second
	c.stopWait = time.Second
	t.Cleanup(func() { _ = c.stop() })
	if err := c.start(); err != nil {
		t.Fatal(err)
	}
	first := c.core
	if err := c.start(); err != nil || launched != 1 || c.core != first {
		t.Fatalf("duplicate start: %v", err)
	}
	if err := c.setPaused(true); err != nil || !paused.Load() {
		t.Fatalf("pause: %v", err)
	}
	if text, err := c.status(); err != nil || !strings.Contains(text, "Paused") || !strings.Contains(text, "Recent jobs: 2 (first page)") || !strings.Contains(text, "Media analysis: unavailable") || !strings.Contains(text, "Preview proxy: not reported") {
		t.Fatalf("status %q: %v", text, err)
	}
	if err := c.setPaused(false); err != nil || paused.Load() {
		t.Fatalf("resume: %v", err)
	}
	if err := c.openStudio(true); err != nil || browsed != c.baseURL+"/" {
		t.Fatalf("browser: %v", err)
	}
	wrong.Store(true)
	if err := c.setPaused(true); err == nil || posts.Load() != 2 {
		t.Fatal("foreign instance received a mutation")
	}
	if err := c.openStudio(true); err == nil {
		t.Fatal("foreign instance opened in browser")
	}
	if err := c.stop(); err != nil || first.alive() || c.core != nil || c.instance != "" {
		t.Fatalf("stop: %v", err)
	}
	if err := c.stop(); err != nil {
		t.Fatalf("repeated stop: %v", err)
	}
}

func TestControllerRefusesServerAndHybridWithoutAuthenticatedTrayClient(t *testing.T) {
	for _, mode := range []string{"server", "hybrid"} {
		t.Run(mode, func(t *testing.T) {
			cfg := testConfig(t)
			cfg.mode = mode
			launched := false
			c := newController(cfg, func(string, []string, string, string) (*managedChild, error) {
				launched = true
				return nil, errors.New("unexpected launch")
			}, nil)
			if err := c.start(); err == nil || !strings.Contains(err.Error(), "pre-enrolled admin store") {
				t.Fatalf("server/hybrid tray policy was not refused: %v", err)
			}
			if launched || c.core != nil || c.instance != "" {
				t.Fatal("unsupported tray mode launched a Core process")
			}
			if !strings.Contains(c.setupStatus(), "unavailable: server/hybrid require") {
				t.Fatal("setup diagnostics did not explain the missing authenticated tray client")
			}
		})
	}
}

func TestControllerUsesVerifiedMediaPairWithoutRepeatedProbes(t *testing.T) {
	cfg := testConfig(t)
	a := filepath.Join(filepath.Dir(cfg.core), "ffmpeg", "ffmpeg.exe")
	b := filepath.Join(filepath.Dir(cfg.core), "ffmpeg", "ffprobe.exe")
	var c *controller
	var checks, launches int
	c = newController(cfg, func(_ string, args []string, _, _ string) (*managedChild, error) {
		launches++
		if argValue(args, "--ffmpeg") != a || argValue(args, "--ffprobe") != b || strings.Contains(strings.Join(args, " "), "--disable-media") || !strings.Contains(strings.Join(args, " "), "--admin-auth-legacy-local") {
			t.Errorf("incorrect media launch arguments: %v", args)
		}
		id := argValue(args, "--instance-id")
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{"status": "ok", "version": "test", "mode": "pc", "instance_id": id, "paused": false})
		}))
		c.baseURL = s.URL
		return testChild(s.Close), nil
	}, nil)
	c.address = "127.0.0.1:0"
	c.startWait, c.stopWait = time.Second, time.Second
	c.inspectMedia = func(string) mediaSetup {
		checks++
		return mediaSetup{ffmpeg: a, ffprobe: b, source: "bundled", bundled: "version checks passed", path: "not needed"}
	}
	t.Cleanup(func() { _ = c.stop() })
	if err := c.start(); err != nil {
		t.Fatal(err)
	}
	if err := c.start(); err != nil || checks != 1 || launches != 1 || c.takeSetupNotice() != "" {
		t.Fatalf("unexpected repeated check or notice: checks=%d launches=%d err=%v", checks, launches, err)
	}
}

func TestOccupiedPortIsNotAdoptedOrStopped(t *testing.T) {
	var requests atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		_, _ = io.WriteString(w, `{"status":"ok"}`)
	}))
	defer s.Close()
	cfg := testConfig(t)
	c := newController(cfg, func(string, []string, string, string) (*managedChild, error) {
		t.Fatal("launched another Core")
		return nil, nil
	}, func(string) error { t.Fatal("foreign browser opened"); return nil })
	c.address = strings.TrimPrefix(s.URL, "http://")
	c.baseURL = s.URL
	if err := c.start(); err == nil || !strings.Contains(err.Error(), "occupied") {
		t.Fatalf("port: %v", err)
	}
	if err := c.setPaused(true); err == nil {
		t.Fatal("foreign mutation permitted")
	}
	if err := c.stop(); err != nil {
		t.Fatal(err)
	}
	if requests.Load() != 0 {
		t.Fatal("foreign service received an HTTP request")
	}
}

func TestStartupWithWrongIdentityClosesOnlyOwnedChild(t *testing.T) {
	var c *controller
	var p *managedChild
	cfg := testConfig(t)
	c = newController(cfg, func(string, []string, string, string) (*managedChild, error) {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, `{"status":"ok","mode":"pc","version":"test","instance_id":"wrong","paused":false}`)
		}))
		c.baseURL = s.URL
		p = testChild(s.Close)
		return p, nil
	}, func(string) error { return errors.New("unexpected browser") })
	c.inspectMedia = func(string) mediaSetup { return mediaSetup{bundled: "missing", path: "missing"} }
	c.address = "127.0.0.1:0"
	c.startWait = 300 * time.Millisecond
	c.stopWait = time.Second
	if err := c.start(); err == nil || p == nil || p.alive() || c.core != nil {
		t.Fatalf("wrong identity: %v", err)
	}
}

type countCloser struct {
	mu    sync.Mutex
	count int
}

func (c *countCloser) Write(p []byte) (int, error) { return len(p), nil }
func (c *countCloser) Close() error                { c.mu.Lock(); defer c.mu.Unlock(); c.count++; return nil }

func TestShutdownTimeoutDoesNotForceOrForgetChild(t *testing.T) {
	input := &countCloser{}
	p := &managedChild{input: input, done: make(chan struct{})}
	c := newController(testConfig(t), nil, nil)
	c.core = p
	c.instance = "owned"
	c.stopWait = 20 * time.Millisecond
	if err := c.stop(); err == nil || !p.alive() || c.core != p {
		t.Fatalf("unexpected shutdown result: %v", err)
	}
	close(p.done)
	if err := c.stop(); err != nil || c.core != nil || input.count != 1 {
		t.Fatalf("retry: %v, closes=%d", err, input.count)
	}
}

func TestShutdownReportsFailedStudioAndStillStopsCore(t *testing.T) {
	c := newController(testConfig(t), nil, nil)
	studioFailure := errors.New("studio shutdown failed")
	c.studio = &managedChild{input: &countCloser{}, done: make(chan struct{}), err: studioFailure}
	close(c.studio.done)
	core := testChild(nil)
	c.core = core
	c.stopWait = time.Second
	if err := c.stop(); !errors.Is(err, studioFailure) || core.alive() || c.studio != nil || c.core != nil {
		t.Fatalf("shutdown lost a child failure or left Core active: %v", err)
	}
}

func TestDataAndStaticTreeMustNotOverlap(t *testing.T) {
	root := t.TempDir()
	data := filepath.Join(root, "data")
	web := filepath.Join(root, "web", "dist")
	if err := validateLayout(data, web); err != nil {
		t.Fatal(err)
	}
	for _, pair := range [][2]string{{web, web}, {filepath.Join(web, "data"), web}, {root, web}, {data, filepath.Join(data, "web")}} {
		if err := validateLayout(pair[0], pair[1]); err == nil {
			t.Fatalf("accepted overlapping data and web paths: %v", pair)
		}
	}
}

func TestRequestRejectsRedirect(t *testing.T) {
	var external atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { external.Add(1) }))
	defer other.Close()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL, http.StatusTemporaryRedirect)
	}))
	defer s.Close()
	c := newController(testConfig(t), nil, nil)
	c.baseURL = s.URL
	if err := c.request(context.Background(), http.MethodGet, "/api/v1/health", nil); err == nil || external.Load() != 0 {
		t.Fatal("redirect followed")
	}
}

func TestStatusUsesOnlyOwnedLocalReadEndpointsAndLabelsPartialCounts(t *testing.T) {
	c := newController(testConfig(t), nil, nil)
	c.core = testChild(nil)
	c.instance = "owned"
	c.stopWait = time.Second
	t.Cleanup(func() { _ = c.stop() })
	var healthReads atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Error("unexpected mutation")
			w.WriteHeader(500)
			return
		}
		switch r.URL.Path {
		case "/api/v1/health":
			healthReads.Add(1)
			_, _ = io.WriteString(w, `{"status":"ok","version":"test","mode":"pc","instance_id":"owned","paused":false}`)
		case "/api/v1/jobs":
			_, _ = io.WriteString(w, `{"items":[{"state":"running"},{"state":"waiting_space"},{"state":"future"}],"next_cursor":"more"}`)
		case "/api/v1/storage":
			_, _ = io.WriteString(w, `{"free_bytes":0,"reserve_bytes":20}`)
		case "/api/v1/youtube/accounts":
			_, _ = io.WriteString(w, `{"items":[{"id":"local"}]}`)
		default:
			t.Errorf("unexpected endpoint: %s", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer s.Close()
	c.baseURL = s.URL
	summary, err := c.status()
	if err != nil || healthReads.Load() != 2 {
		t.Fatalf("status: %q %v", summary, err)
	}
	for _, expected := range []string{"first page only; totals unknown", "running 1", "waiting for space 1", "unknown 1", "at or below reserve", "1 locally registered; connection not verified", "Live transfer rates and provider connection health: not reported"} {
		if !strings.Contains(summary, expected) {
			t.Fatalf("missing %q in %q", expected, summary)
		}
	}
}
