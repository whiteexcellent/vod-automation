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

	"github.com/whiteexcellent/vod-automation/internal/backupschedule"
	"github.com/whiteexcellent/vod-automation/internal/instance"
)

const (
	coreAddress  = "127.0.0.1:18765"
	coreURL      = "http://" + coreAddress
	startTimeout = 20 * time.Second
	stopTimeout  = 25 * time.Second
	maxResponse  = 1 << 20
)

type configuration struct {
	core, studio, data, web, mode     string
	exe                               string
	backupBinding, backupInstallation string
}

// These are read-only status selectors, never permission to run a backup
// or to install/activate a task. Use the actual tray installation directory.
func (cfg *configuration) configureBackupStatus(binding, installation string) error {
	if binding == "" && installation == "" {
		return nil
	}
	t := backupschedule.InstalledTarget{Directory: binding, InstallationID: installation,
		DataDir: cfg.data, InstallDir: filepath.Dir(cfg.exe)}
	if t.Validate() != nil {
		return errors.New("backup status requires the exact separate binding directory and installation ID")
	}
	canonical, err := validatePath(binding)
	if err != nil || canonical != binding {
		return errors.New("backup binding path must be canonical")
	}
	cfg.backupBinding, cfg.backupInstallation = binding, installation
	return nil
}

func (c *controller) backupStatus() string {
	const prefix = "Scheduled backup: "
	if c.cfg.backupBinding == "" {
		return prefix + "not configured in this tray; OS task state unknown"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	t := backupschedule.InstalledTarget{Directory: c.cfg.backupBinding, InstallationID: c.cfg.backupInstallation,
		DataDir: c.cfg.data, InstallDir: filepath.Dir(c.cfg.exe)}
	status := "unknown; inspect the installed binding"
	err := backupschedule.WithInstalled(ctx, t, func(s *backupschedule.InstalledSession) error {
		state := s.State()
		if state.Pending != nil {
			status = "review required; automatic replay blocked"
			return nil
		}
		j, err := backupschedule.OpenJournal(ctx, state.Binding.JournalDir, t.InstallationID)
		if err != nil {
			return err
		}
		return j.WithSession(ctx, func(session *backupschedule.Session) error {
			current, err := session.Snapshot(ctx)
			if err != nil {
				return err
			}
			if current.Sequence != state.JournalSequence || current.Current != nil ||
				!current.Config.Enabled || backupschedule.JournalProof(current) != state.JournalSHA256 {
				status = "review required; journal changed"
				return nil
			}
			status = "armed; next due " + current.Config.NextDueUTC.Format(time.RFC3339)
			return nil
		})
	})
	if errors.Is(err, instance.ErrLocked) {
		status = "busy; state not inspected"
	}
	return prefix + status + "; OS task and key availability unverified"
}

type health struct {
	Status       string `json:"status"`
	Version      string `json:"version"`
	Mode         string `json:"mode"`
	InstanceID   string `json:"instance_id"`
	Paused       *bool  `json:"paused"`
	Capabilities map[string]struct {
		Available bool `json:"available"`
	} `json:"capabilities"`
	Resources struct {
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
	inspectMedia        func(string) mediaSetup
	inspectDisk         func(string) (uint64, error)
	inspectOS           func() string
	media               mediaSetup
	mediaNoticeShown    bool
	studioNotice        string
	studioNoticeShown   string
}

func newController(cfg configuration, launch launchProcess, browser func(string) error) *controller {
	return &controller{
		cfg:     cfg,
		client:  &http.Client{Timeout: 3 * time.Second, Transport: &http.Transport{Proxy: nil, DisableKeepAlives: true}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		baseURL: coreURL, address: coreAddress, launch: launch, openBrowser: browser,
		startWait: startTimeout, stopWait: stopTimeout,
		inspectMedia: inspectLocalMedia,
		inspectDisk:  func(path string) (uint64, error) { return dataDiskReadiness(path, platformDiskFree) },
		inspectOS:    platformOSVersion,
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
	if !c.core.alive() {
		return health{}, errors.New("Core exited during readiness verification")
	}
	return h, nil
}

func isRegular(path string) bool {
	st, err := os.Stat(path)
	return err == nil && st.Mode().IsRegular()
}

func (c *controller) start() error {
	if c.cfg.mode != "pc" {
		return errors.New("the tray currently supports PC legacy local management only; server/hybrid require a pre-enrolled admin store and an authenticated tray client")
	}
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
	args := []string{"--listen", c.address, "--data-dir", c.cfg.data, "--web-dir", c.cfg.web, "--mode", c.cfg.mode, "--shutdown-stdin", "--instance-id", c.instance, "--admin-auth-legacy-local"}
	// A failed preflight still permits Studio and other non-media features.
	c.media = c.inspectMedia(c.cfg.core)
	c.mediaNoticeShown = false
	args = append(args, c.media.args()...)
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
	var studioErr error
	if c.studio != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		studioErr = c.studio.stop(ctx)
		cancel()
		if c.studio.alive() {
			return studioErr
		}
		c.studio = nil
	}
	if c.core == nil {
		return studioErr
	}
	ctx, cancel := context.WithTimeout(context.Background(), c.stopWait)
	defer cancel()
	err := c.core.stop(ctx)
	if c.core.alive() {
		return errors.Join(studioErr, err)
	}
	c.core = nil
	c.instance = ""
	return errors.Join(studioErr, err)
}

// The installer's application-owned web tree is replaceable. Never put
// database/media data inside it (or vice versa), including custom CLI paths.
func validateLayout(data, web string) error {
	contains := func(parent, child string) bool {
		rel, err := filepath.Rel(parent, child)
		return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
	}
	if contains(data, web) || contains(web, data) {
		return errors.New("application data and web distribution must be separate directories")
	}
	return nil
}

func (c *controller) openStudio(browserOnly bool) error {
	if err := c.start(); err != nil {
		return err
	}
	if browserOnly {
		return c.openBrowser(c.baseURL + "/")
	}
	if !isRegular(c.cfg.studio) {
		return c.browserFallback("Native Studio executable is missing. Reinstall or rebuild the Windows distribution.")
	}
	if !webviewRuntimeAvailable() {
		return c.browserFallback("Microsoft WebView2 Evergreen Runtime was not detected. Obtain it from Microsoft if you want the native Studio window.")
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
		return c.browserFallback("Native Studio could not start. Check the installed distribution and WebView2 runtime.")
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
		return c.browserFallback("Native Studio exited during startup. See studio.log in the application data directory.")
	case <-time.After(700 * time.Millisecond):
		return nil
	}
}

func (c *controller) browserFallback(reason string) error {
	if err := c.openBrowser(c.baseURL + "/"); err != nil {
		return fmt.Errorf("%s Browser fallback also failed: %w", reason, err)
	}
	if c.studioNoticeShown != reason {
		c.studioNotice = reason + " Studio was opened in your system browser instead."
		c.studioNoticeShown = reason
	}
	return nil
}

func (c *controller) takeSetupNotice() string {
	var notices []string
	if !c.media.ready() && !c.mediaNoticeShown {
		c.mediaNoticeShown = true
		notices = append(notices, c.media.diagnostics())
	}
	if c.studioNotice != "" {
		notices = append(notices, c.studioNotice)
		c.studioNotice = ""
	}
	return strings.Join(notices, "\n\n")
}

func (c *controller) setupStatus() string {
	fileStatus := func(path string) string {
		if isRegular(path) {
			return "present"
		}
		return "missing or invalid (reinstall/rebuild the distribution)"
	}
	runtime := "not detected (browser mode available)"
	if webviewRuntimeAvailable() {
		runtime = "detected"
	}
	disk := "unknown (local volume could not be inspected)"
	if free, err := c.inspectDisk(c.cfg.data); err == nil {
		disk = diskBytesText(free) + " available to this user (Core reserve and import limits not checked)"
	}
	policy := "explicit unauthenticated PC loopback (legacy)"
	if c.cfg.mode != "pc" {
		policy = "unavailable: server/hybrid require a pre-enrolled admin store and authenticated tray client"
	}
	return "OS: " + c.inspectOS() + " (version only; compatibility not certified)" +
		"\nData volume: " + disk +
		"\nManagement policy: " + policy +
		"\nCore executable: " + fileStatus(c.cfg.core) +
		"\nWeb interface: " + fileStatus(filepath.Join(c.cfg.web, "index.html")) +
		"\nNative Studio executable: " + fileStatus(c.cfg.studio) +
		"\n" + c.backupStatus() +
		"\nWebView2 runtime: " + runtime + "\n\n" +
		c.inspectMedia(c.cfg.core).diagnostics() +
		"\n\nNetwork and provider connections: not tested. This check does not create the data directory, start Core, or change its current configuration."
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
	var disk struct {
		Free    *uint64 `json:"free_bytes"`
		Reserve *uint64 `json:"reserve_bytes"`
	}
	diskText := "unknown"
	if err = c.request(ctx, http.MethodGet, "/api/v1/storage", &disk); err == nil && disk.Free != nil && disk.Reserve != nil {
		diskText = diskBytesText(*disk.Free) + " free; reserve " + diskBytesText(*disk.Reserve)
		if *disk.Free <= *disk.Reserve {
			diskText += " (at or below reserve; check space before new jobs)"
		}
	}
	// The account list is a local catalog. It does not prove OAuth validity,
	// target channel ownership, or network access. Never request live status.
	var accounts struct {
		Items []struct{} `json:"items"`
	}
	accountText := "unknown"
	if err = c.request(ctx, http.MethodGet, "/api/v1/youtube/accounts", &accounts); err == nil && accounts.Items != nil {
		accountText = fmt.Sprintf("%d locally registered; connection not verified", len(accounts.Items))
	}
	if _, err = c.ownedHealth(ctx); err != nil {
		return "", err
	}
	state := "Running"
	if *h.Paused {
		state = "Paused"
	}
	if !c.media.ready() {
		state += " (setup-only; local job execution disabled)"
	}
	summary := fmt.Sprintf("Core: %s\nVersion: %s\nMode: %s\nRecent jobs: %d", state, h.Version, h.Mode, len(jobs.Items))
	if h.Resources.Profile != "" {
		summary += fmt.Sprintf("\nResource profile: %s (%d threads per codec/filter)", h.Resources.Profile, h.Resources.Threads)
	}
	if jobs.NextCursor != "" {
		summary += " (first page)"
	}
	counts := map[string]int{}
	for _, job := range jobs.Items {
		counts[job.State]++
	}
	coverage := "listed jobs"
	if jobs.NextCursor != "" {
		coverage = "first page only; totals unknown"
	}
	known := counts["running"] + counts["queued"] + counts["waiting_space"] + counts["succeeded"] + counts["failed"] + counts["canceled"] + counts["needs_review"]
	summary += fmt.Sprintf("\nJob states (%s): running %d, queued %d, waiting for space %d, succeeded %d, failed %d, review %d, canceled %d, unknown %d", coverage, counts["running"], counts["queued"], counts["waiting_space"], counts["succeeded"], counts["failed"], counts["needs_review"], counts["canceled"], len(jobs.Items)-known)
	summary += "\nDisk: " + diskText + "\nYouTube accounts: " + accountText + "\nLive transfer rates and provider connection health: not reported by this check"
	summary += "\n" + c.backupStatus()
	summary += "\n\n" + c.media.summary()
	for _, cap := range []struct{ key, label string }{
		{"media_probe", "Media analysis"}, {"media_export", "Video export"}, {"media_proxy", "Preview proxy"},
		{"multitrack_export", "Multi-track export"}, {"chat_overlay", "Chat overlay"},
	} {
		status := "not reported"
		if reported, ok := h.Capabilities[cap.key]; ok {
			status = "unavailable"
			if reported.Available {
				status = "available"
			}
		}
		summary += "\n" + cap.label + ": " + status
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
