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
		if exe != cfg.core || dir != filepath.Dir(cfg.core) || argValue(args, "--data-dir") != cfg.data || argValue(args, "--web-dir") != cfg.web || argValue(args, "--mode") != "pc" || !strings.Contains(strings.Join(args, " "), "--shutdown-stdin") {
			t.Errorf("unexpected launch args: %v", args)
		}
		instance = argValue(args, "--instance-id")
		if len(instance) != 64 {
			t.Error("missing instance identity")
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
				_ = json.NewEncoder(w).Encode(map[string]any{"status": "ok", "version": "test", "mode": "pc", "instance_id": id, "paused": paused.Load()})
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
	if text, err := c.status(); err != nil || !strings.Contains(text, "Paused") || !strings.Contains(text, "Recent jobs: 2 (first page)") {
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
