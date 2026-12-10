package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	coreAddress  = "127.0.0.1:18765"
	coreURL      = "http://" + coreAddress
	startTimeout = 20 * time.Second
	stopTimeout  = 25 * time.Second
	maxResponse  = 1 << 20
)

type configuration struct {
	core, studio, data, web, mode string
	exe                           string
}

type health struct {
	Status     string `json:"status"`
	Version    string `json:"version"`
	Mode       string `json:"mode"`
	InstanceID string `json:"instance_id"`
	Paused     *bool  `json:"paused"`
	Resources  struct {
		Profile string `json:"profile"`
		Threads int    `json:"threads"`
	} `json:"resources"`
}

type managedChild struct {
	input     io.WriteCloser
	done      chan struct{}
	pid       uint32
	closeOnce sync.Once
	err       error // accessed only after done is closed
}

func (p *managedChild) alive() bool {
	if p == nil {
		return false
	}
	select {
	case <-p.done:
		return false
	default:
		return true
	}
}
func (p *managedChild) stop(ctx context.Context) error {
	if p == nil {
		return nil
	}
	p.closeOnce.Do(func() { _ = p.input.Close() })
	select {
	case <-p.done:
		if p.err != nil {
			return fmt.Errorf("child exited unsuccessfully: %w", p.err)
		}
		return nil
	case <-ctx.Done():
		return errors.New("child did not finish graceful shutdown; retry after it has stopped")
	}
}

type launchProcess func(exe string, args []string, workDir, logPath string) (*managedChild, error)

type controller struct {
	cfg                 configuration
	client              *http.Client
	baseURL, address    string
	launch              launchProcess
	openBrowser         func(string) error
	core, studio        *managedChild
	instance            string
	startWait, stopWait time.Duration
}

func newController(cfg configuration, launch launchProcess, browser func(string) error) *controller {
	return &controller{
		cfg:     cfg,
		client:  &http.Client{Timeout: 3 * time.Second, Transport: &http.Transport{Proxy: nil, DisableKeepAlives: true}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		baseURL: coreURL, address: coreAddress, launch: launch, openBrowser: browser,
		startWait: startTimeout, stopWait: stopTimeout,
	}
}

func (c *controller) request(ctx context.Context, method, path string, out any) error {
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, nil)
	if err != nil {
		return errors.New("could not construct local request")
	}
	req.Header.Set("Accept", "application/json")
	if c.instance != "" && method == http.MethodPost {
		req.Header.Set("X-VOD-Instance-ID", c.instance)
	}
	if method == http.MethodPost {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return errors.New("local Core is not reachable")
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("local Core returned HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse+1))
	if err != nil || len(body) > maxResponse {
		return errors.New("invalid local Core response")
	}
	if out != nil && json.Unmarshal(body, out) != nil {
		return errors.New("invalid local Core JSON")
	}
	return nil
}

func (c *controller) ownedHealth(ctx context.Context) (health, error) {
	if !c.core.alive() || c.instance == "" {
		return health{}, errors.New("Core is not running under this tray")
	}
	var h health
	if err := c.request(ctx, http.MethodGet, "/api/v1/health", &h); err != nil {
		return health{}, err
	}
	if h.Status != "ok" || h.Version == "" || h.Mode != c.cfg.mode || h.InstanceID != c.instance || h.Paused == nil {
		return health{}, errors.New("local Core instance could not be verified")
	}
	return h, nil
}

func isRegular(path string) bool {
	st, err := os.Stat(path)
	return err == nil && st.Mode().IsRegular()
}

func (c *controller) start() error {
	if c.core.alive() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_, err := c.ownedHealth(ctx)
		return err
	}
	c.core = nil
	c.instance = ""
	if c.studio != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		err := c.studio.stop(ctx)
		cancel()
		if c.studio.alive() {
			return err
		}
		c.studio = nil
	}
	// Avoid launching against an existing independent service. The random
	// instance ID then closes the race between this check and child startup.
	dialer := net.Dialer{Timeout: 500 * time.Millisecond}
	if conn, err := dialer.Dial("tcp", c.address); err == nil {
		conn.Close()
		return errors.New("local Core port is already occupied; the tray will not control an unrelated process")
	}
	if !isRegular(c.cfg.core) {
		return errors.New("vod-core.exe was not found beside the tray")
	}
	if !isRegular(filepath.Join(c.cfg.web, "index.html")) {
		return errors.New("built Studio web/dist/index.html was not found; reinstall or rebuild the distribution")
	}
	if err := os.MkdirAll(c.cfg.data, 0700); err != nil {
		return errors.New("could not create application data directory")
	}
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return errors.New("could not create Core instance identity")
	}
	c.instance = hex.EncodeToString(b)
	args := []string{"--listen", c.address, "--data-dir", c.cfg.data, "--web-dir", c.cfg.web, "--mode", c.cfg.mode, "--shutdown-stdin", "--instance-id", c.instance}
	// FFmpeg is optional. Use explicitly packaged binaries only when both
	// are present; otherwise Core resolves the user's own PATH installation.
	ffmpeg := filepath.Join(filepath.Dir(c.cfg.core), "ffmpeg", "ffmpeg.exe")
	ffprobe := filepath.Join(filepath.Dir(c.cfg.core), "ffmpeg", "ffprobe.exe")
	if isRegular(ffmpeg) && isRegular(ffprobe) {
		args = append(args, "--ffmpeg", ffmpeg, "--ffprobe", ffprobe)
	}
	child, err := c.launch(c.cfg.core, args, filepath.Dir(c.cfg.core), filepath.Join(c.cfg.data, "core.log"))
	if err != nil {
		c.instance = ""
		return fmt.Errorf("could not launch Core: %w", err)
	}
	c.core = child
	ctx, cancel := context.WithTimeout(context.Background(), c.startWait)
	defer cancel()
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	for {
		if !child.alive() {
			break
		}
		if _, err = c.ownedHealth(ctx); err == nil {
			return nil
		}
		select {
		case <-child.done:
			// The child failed before proving ownership.
		case <-ctx.Done():
		case <-ticker.C:
			continue
		}
		break
	}
	shutdown, stop := context.WithTimeout(context.Background(), c.stopWait)
	defer stop()
	if err := child.stop(shutdown); err != nil && child.alive() {
		return errors.New("Core startup failed and its shutdown is still pending; see core.log")
	}
	c.core = nil
	c.instance = ""
	return errors.New("Core did not report matching readiness; see core.log in the application data directory")
}

func (c *controller) stop() error {
	// A separately launched browser belongs to the user and is never killed.
	// The native Studio, if this tray launched it, receives its own EOF.
	if c.studio != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		err := c.studio.stop(ctx)
		cancel()
		if c.studio.alive() {
			return err
		}
		c.studio = nil
	}
	if c.core == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), c.stopWait)
	defer cancel()
	err := c.core.stop(ctx)
	if c.core.alive() {
		return err
	}
	c.core = nil
	c.instance = ""
	return err
}

func (c *controller) openStudio(browserOnly bool) error {
	if err := c.start(); err != nil {
		return err
	}
	if browserOnly || !isRegular(c.cfg.studio) || !webviewRuntimeAvailable() {
		return c.openBrowser(c.baseURL + "/")
	}
	// If a native Studio window exists, its parent pipe remains owned by
	// the tray. Ask Windows to focus that child instead of launching duplicates.
	if c.studio.alive() {
		if focusStudioWindow(c.studio) {
			return nil
		}
		return errors.New("Studio is already starting or running; use its taskbar button")
	}
	p, err := c.launch(c.cfg.studio, []string{"--instance-id", c.instance, "--shutdown-stdin", "--data-dir", filepath.Join(c.cfg.data, "webview2")}, filepath.Dir(c.cfg.studio), filepath.Join(c.cfg.data, "studio.log"))
	if err != nil {
		return c.openBrowser(c.baseURL + "/")
	}
	c.studio = p
	// A missing WebView2 runtime or a failed native start may exit quickly.
	// Offer a browser fallback without affecting the Core.
	select {
	case <-p.done:
		c.studio = nil
		if p.err == nil {
			return nil
		}
		return c.openBrowser(c.baseURL + "/")
	case <-time.After(700 * time.Millisecond):
		return nil
	}
}

func (c *controller) setPaused(paused bool) error {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	if _, err := c.ownedHealth(ctx); err != nil {
		return err
	}
	action := "resume"
	if paused {
		action = "pause"
	}
	return c.request(ctx, http.MethodPost, "/api/v1/automation/"+action, nil)
}

func (c *controller) status() (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	h, err := c.ownedHealth(ctx)
	if err != nil {
		return "", err
	}
	var jobs struct {
		Items []struct {
			State  string `json:"state"`
			Status string `json:"status"`
		} `json:"items"`
		NextCursor string `json:"next_cursor"`
	}
	if err = c.request(ctx, http.MethodGet, "/api/v1/jobs?limit=50", &jobs); err != nil {
		return "", err
	}
	state := "Running"
	if *h.Paused {
		state = "Paused"
	}
	summary := fmt.Sprintf("Core: %s\nVersion: %s\nMode: %s\nRecent jobs: %d", state, h.Version, h.Mode, len(jobs.Items))
	if h.Resources.Profile != "" {
		summary += fmt.Sprintf("\nResource profile: %s (%d threads per codec/filter)", h.Resources.Profile, h.Resources.Threads)
	}
	if jobs.NextCursor != "" {
		summary += " (first page)"
	}
	return summary + "\n\nData: " + c.cfg.data, nil
}

func (c *controller) setProfile(profile string) error {
	switch profile {
	case "eco", "balanced", "performance":
	default:
		return errors.New("invalid profile")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	if _, err := c.ownedHealth(ctx); err != nil {
		return err
	}
	return c.request(ctx, http.MethodPost, "/api/v1/settings/resources/profile/"+profile, nil)
}

func validatePath(raw string) (string, error) {
	if strings.TrimSpace(raw) == "" {
		return "", errors.New("empty application path")
	}
	abs, err := filepath.Abs(raw)
	if err != nil {
		return "", err
	}
	for _, p := range strings.Split(strings.ToLower(filepath.ToSlash(abs)), "/") {
		if p == ".legacy-local" {
			return "", errors.New("legacy data paths are not permitted")
		}
	}
	// Reject indirect paths (including junctions) before opening logs or
	// launching executables. Check the nearest existing ancestor too.
	for probe := abs; ; probe = filepath.Dir(probe) {
		st, err := os.Lstat(probe)
		if err == nil {
			resolved, err := filepath.EvalSymlinks(probe)
			if err != nil || st.Mode()&os.ModeSymlink != 0 || !strings.EqualFold(filepath.Clean(resolved), filepath.Clean(probe)) {
				return "", errors.New("indirect application paths are not permitted")
			}
			break
		}
		if !errors.Is(err, os.ErrNotExist) || filepath.Dir(probe) == probe {
			return "", errors.New("could not validate application path")
		}
	}
	return abs, nil
}
