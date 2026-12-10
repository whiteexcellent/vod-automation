package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/assets"
	"github.com/whiteexcellent/vod-automation/internal/chat"
	"github.com/whiteexcellent/vod-automation/internal/composition"
	"github.com/whiteexcellent/vod-automation/internal/core"
	"github.com/whiteexcellent/vod-automation/internal/instance"
	"github.com/whiteexcellent/vod-automation/internal/jobs"
	"github.com/whiteexcellent/vod-automation/internal/kick"
	"github.com/whiteexcellent/vod-automation/internal/media"
	"github.com/whiteexcellent/vod-automation/internal/remote"
	"github.com/whiteexcellent/vod-automation/internal/securestore"
)

func main() {
	if err := run(); err != nil {
		slog.Error("VOD Core stopped", "error", err)
		os.Exit(1)
	}
}
func run() error {
	configDir, err := os.UserConfigDir()
	if err != nil {
		return err
	}
	listen := flag.String("listen", "127.0.0.1:18765", "loopback listen address")
	dataDir := flag.String("data-dir", filepath.Join(configDir, "VODAutomationStudio"), "application-owned data directory")
	webDir := flag.String("web-dir", "web/dist", "built Studio static assets")
	mode := flag.String("mode", "pc", "pc, server, or hybrid profile")
	shutdownStdin := flag.Bool("shutdown-stdin", false, "exit gracefully on EOF from owning launcher")
	instanceID := flag.String("instance-id", "", "launcher-generated instance identifier")
	ffmpeg := flag.String("ffmpeg", "ffmpeg", "FFmpeg executable")
	ffprobe := flag.String("ffprobe", "ffprobe", "FFprobe executable")
	reserveMiB := flag.Int64("reserve-mib", 2048, "disk reserve in MiB")
	maxImportMiB := flag.Int64("max-import-mib", 65536, "maximum individual media import in MiB")
	kickClientFile := flag.String("kick-client-file", "", "explicit path to new Kick app credentials JSON")
	kickWebhookFile := flag.String("kick-webhook-config", "", "explicit path to verified Kick subscription configuration JSON")
	kickWebhookListen := flag.String("kick-webhook-listen", "", "optional separate loopback webhook address, e.g. 127.0.0.1:8766")
	credentialKey := flag.String("credential-key-file", "", "explicit private 32-byte Linux credential key file")
	generateKey := flag.String("generate-credential-key", "", "explicitly generate a new Linux credential key file and exit; parent must be private")
	remoteListen := flag.String("remote-tls-listen", "", "explicit separate agent TLS listener (server/hybrid only)")
	remoteCert := flag.String("remote-cert", "", "coordinator TLS certificate PEM")
	remoteKey := flag.String("remote-key", "", "coordinator TLS private key PEM")
	agentOrigin := flag.String("agent-origin", "", "explicit HTTPS coordinator origin (hybrid only)")
	agentCA := flag.String("agent-ca", "", "optional custom coordinator CA PEM")
	agentEnroll := flag.Bool("agent-enroll", false, "enroll once using a code from stdin and exit")
	agentLabel := flag.String("agent-label", "", "device label when enrolling")
	flag.Parse()
	if *generateKey != "" {
		p, e := filepath.Abs(*generateKey)
		if e != nil {
			return e
		}
		return securestore.GenerateKeyFile(p)
	}
	switch *mode {
	case "pc", "server", "hybrid":
	default:
		return errors.New("invalid mode")
	}
	coordinatorEnabled := *remoteListen != "" || *remoteCert != "" || *remoteKey != ""
	if coordinatorEnabled && (*mode == "pc" || *remoteListen == "" || *remoteCert == "" || *remoteKey == "" || *agentOrigin != "") {
		return errors.New("coordinator requires server/hybrid mode and all TLS options; cannot also run an agent")
	}
	if (*agentOrigin != "" && *mode != "hybrid") || (*agentOrigin == "" && (*agentCA != "" || *agentEnroll || *agentLabel != "")) || (*agentEnroll && (*agentLabel == "" || *shutdownStdin)) {
		return errors.New("agent requires hybrid mode and explicit origin; enrollment requires label and code via stdin")
	}
	host, _, err := net.SplitHostPort(*listen)
	if err != nil {
		return err
	}
	if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
		return errors.New("only explicit loopback addresses are supported until remote authentication is implemented")
	}
	if *reserveMiB < 0 || *reserveMiB > 1<<30 || *maxImportMiB < 1 || *maxImportMiB > 1<<20 {
		return errors.New("invalid disk limits")
	}
	dir, err := safeDataDir(*dataDir)
	if err != nil {
		return err
	}
	if strings.Contains(strings.ToLower(filepath.ToSlash(dir)), "/.legacy-local") {
		return errors.New("legacy data is not a permitted core data directory")
	}
	if err = os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	for _, name := range []string{"studio.sqlite", "studio.sqlite-wal", "studio.sqlite-shm", "chat.sqlite", "chat.sqlite-wal", "chat.sqlite-shm", "remote.sqlite", "remote.sqlite-wal", "remote.sqlite-shm", "media", "youtube", "core.lock"} {
		p := filepath.Join(dir, name)
		if st, e := os.Lstat(p); e == nil {
			if st.Mode()&os.ModeSymlink != 0 {
				return errors.New("data directory contains a symbolic link")
			}
			resolved, e := filepath.EvalSymlinks(p)
			if e != nil {
				return e
			}
			if !strings.EqualFold(filepath.Clean(resolved), filepath.Clean(p)) {
				return errors.New("data directory contains an indirect path")
			}
		} else if !errors.Is(e, os.ErrNotExist) {
			return e
		}
	}
	lock, err := instance.Acquire(dir)
	if err != nil {
		return err
	}
	defer lock.Close()
	rootCtx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	var agentClient *remote.Client
	if *agentOrigin != "" {
		ca := *agentCA
		if ca != "" {
			ca, err = safeDataDir(ca)
			if err != nil {
				return err
			}
		}
		agentClient, err = core.AgentClient(*agentOrigin, ca)
		if err != nil {
			return err
		}
		defer agentClient.CloseIdleConnections()
		if *agentEnroll {
			// Limit the input, never echo enrollment codes or place them in arguments.
			b, e := io.ReadAll(io.LimitReader(os.Stdin, 257))
			if e != nil || len(b) > 256 {
				return errors.New("invalid enrollment input")
			}
			code := strings.TrimSpace(string(b))
			if e = core.EnrollAgent(rootCtx, agentClient, dir, *credentialKey, *agentOrigin, *agentLabel, code); e != nil {
				return e
			}
			slog.Info("Agent enrollment stored securely")
			return nil
		}
	}
	if len(*instanceID) > 128 {
		return errors.New("invalid instance identifier")
	}
	if *shutdownStdin {
		go func() { _, _ = io.Copy(io.Discard, os.Stdin); cancel() }()
	}
	store, err := jobs.Open(rootCtx, filepath.Join(dir, "studio.sqlite"))
	if err != nil {
		return err
	}
	defer store.Close()
	library, err := assets.Open(filepath.Join(dir, "media"), store, *reserveMiB*assets.MiB, *maxImportMiB*assets.MiB)
	if err != nil {
		return err
	}
	defer library.Close()
	chatStore, err := chat.Open(rootCtx, filepath.Join(dir, "chat.sqlite"))
	if err != nil {
		return err
	}
	defer chatStore.Close()
	bus := jobs.NewBus()
	caps := map[string]core.Capability{
		"local_assets": {Available: true}, "projects": {Available: true}, "job_queue": {Available: true},
		"resource_profiles": {Available: true, Reason: "CPU thread and media transfer caps apply to future jobs; not operating-system quotas."},
		"chat_import":       {Available: true}, "chat_export": {Available: true},
		"kick_live_tracking":       {Reason: "Kick OAuth and tracking integration is not configured."},
		"kick_vod_download":        {Reason: kick.VODDiscoveryUnavailableReason},
		"chat_archive":             {Reason: "Verified webhook ingress is not yet connected."},
		"historical_chat":          {Reason: kick.HistoricalChatUnavailableReason},
		"youtube_upload":           {Reason: "YouTube OAuth and upload handler are not configured."},
		"advanced_render":          {Reason: "Layered composition is available separately; motion keyframes and inter-clip transitions are not implemented."},
		"remote_roles":             {Reason: "Dedicated TLS coordinator or enrolled agent is not configured."},
		"remote_artifact_transfer": {Reason: "Bounded transfer protocol is available for isolated tests; agent-to-library integration is not enabled."},
	}
	var monitor *core.KickMonitor
	if *kickClientFile != "" {
		var config struct {
			ClientID     string `json:"client_id"`
			ClientSecret string `json:"client_secret"`
		}
		if err = loadNewConfig(*kickClientFile, &config); err != nil {
			return err
		}
		client, e := kick.New(kick.Config{ClientID: config.ClientID, ClientSecret: config.ClientSecret})
		if e != nil {
			return e
		}
		monitor = &core.KickMonitor{Client: client, Channels: store, Chat: chatStore, Bus: bus}
		caps["kick_live_tracking"] = core.Capability{Available: true, Reason: "Configured; live provider access is verified by polling, not startup."}
	}
	var webhookServer *http.Server
	var webhookListener net.Listener
	if *kickWebhookFile != "" || *kickWebhookListen != "" {
		if *kickWebhookFile == "" || *kickWebhookListen == "" {
			return errors.New("Kick webhook requires both config and dedicated listener")
		}
		whHost, _, e := net.SplitHostPort(*kickWebhookListen)
		if e != nil {
			return e
		}
		if ip := net.ParseIP(whHost); ip == nil || !ip.IsLoopback() {
			return errors.New("Webhook listener must be loopback; configure an explicit public HTTPS relay separately")
		}
		var config struct {
			Subscriptions map[string]kick.Subscription `json:"subscriptions"`
		}
		if err = loadNewConfig(*kickWebhookFile, &config); err != nil {
			return err
		}
		if len(config.Subscriptions) < 1 || len(config.Subscriptions) > 2000 {
			return errors.New("invalid webhook subscription configuration")
		}
		for id, sub := range config.Subscriptions {
			if id == "" || sub.BroadcasterID == "" || sub.Channel == "" || (sub.Event != "chat.message.sent" && sub.Event != "livestream.status.updated") {
				return errors.New("invalid webhook subscription entry")
			}
		}
		webhookListener, err = net.Listen("tcp", *kickWebhookListen)
		if err != nil {
			return err
		}
		defer webhookListener.Close()
		webhookServer = &http.Server{Handler: core.WebhookHandler(&kick.Verifier{Subscriptions: config.Subscriptions}, chatStore, store, bus), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second, WriteTimeout: 20 * time.Second, MaxHeaderBytes: 16 << 10, BaseContext: func(net.Listener) context.Context { return rootCtx }}
		caps["chat_archive"] = core.Capability{Available: true, Reason: "Signed webhook listener configured; subscription delivery and completeness are not yet proven."}
	}
	handlers := map[string]jobs.Handler{}
	validators := map[string]func(context.Context, jobs.Request) error{}
	engine, err := media.New(media.Config{FFmpeg: *ffmpeg, FFprobe: *ffprobe, MaxConcurrent: 1})
	if err == nil {
		mj := core.MediaJobs{Library: library, Engine: engine, Chat: chatStore}
		handlers = mj.Handlers()
		validators["media_probe"] = mj.Validate
		validators["media_export"] = mj.Validate
		validators["media_download"] = mj.Validate
		validators["media_hls_download"] = mj.Validate
		caps["media_probe"] = core.Capability{Available: true}
		caps["media_export"] = core.Capability{Available: true}
		caps["media_download"] = core.Capability{Available: true, Reason: "Authorized direct HTTPS video only; no Kick page, HLS or protected URLs."}
		caps["media_hls_download"] = core.Capability{Available: true, Reason: "Authorized finite same-origin unencrypted MPEG-TS HLS only; no protected or live streams."}
		caps["vod_workflows"] = core.Capability{Available: true, Reason: "Explicitly authorized completed source; durable download and optional private upload chain, not automatic Kick VOD discovery."}
		if ce, e := composition.New(composition.Config{FFmpeg: *ffmpeg, FFprobe: *ffprobe}); e == nil {
			if cc, e := ce.Capabilities(rootCtx); e == nil && cc.H264 {
				cj := core.CompositionJobs{Library: library, FFmpeg: *ffmpeg, FFprobe: *ffprobe, Caps: cc}
				handlers["composition_export"] = cj.Render
				validators["composition_export"] = cj.Validate
				caps["composition_export"] = core.Capability{Available: true, Reason: "Timed text/image layers, opening/closing fades, original gain and optional soundtrack; software encoding."}
				caps["composition_multiclip"] = core.Capability{Available: cc.MultiClip, Reason: "Sequential clips; requires supported FFmpeg filters."}
				caps["composition_text"] = core.Capability{Available: cc.Text}
				caps["composition_image"] = core.Capability{Available: cc.Image}
				caps["composition_soundtrack"] = core.Capability{Available: cc.Soundtrack && cc.AAC}
			}
		}
		if engine.HasASS(rootCtx) {
			handlers["chat_overlay"] = mj.Overlay
			validators["chat_overlay"] = mj.Validate
			caps["chat_overlay"] = core.Capability{Available: true}
		} else {
			caps["chat_overlay"] = core.Capability{Reason: "FFmpeg libass filter unavailable."}
		}
	} else {
		caps["media_probe"] = core.Capability{Reason: "FFmpeg or FFprobe not found"}
		caps["media_export"] = caps["media_probe"]
		caps["media_download"] = caps["media_probe"]
		caps["media_hls_download"] = caps["media_probe"]
		caps["chat_overlay"] = caps["media_probe"]
	}
	ytm, ytErr := core.NewYouTubeManagerWithKey(rootCtx, dir, store, library, *credentialKey)
	if ytErr == nil {
		caps["youtube_library"] = core.Capability{Available: true, Reason: "Owned videos and playlists are listed only for an explicitly connected, verified channel."}
		for k, h := range ytm.Handlers() {
			handlers[k] = h
			validators[k] = ytm.Validate
			caps[k] = core.Capability{Available: true, Reason: "Account setup and verified Google channel required; provider access not tested at startup."}
		}
	} else {
		for _, k := range []string{"youtube_upload", "youtube_metadata", "youtube_thumbnail", "youtube_library", "youtube_playlist_add"} {
			caps[k] = core.Capability{Reason: "Protected account storage is not available on this platform."}
		}
	}
	validate := func(ctx context.Context, r jobs.Request) error {
		if v := validators[r.Kind]; v != nil {
			return v(ctx, r)
		}
		return jobs.ErrInvalid
	}
	var coordinator *remote.Coordinator
	var remoteHTTP *http.Server
	var remoteListener net.Listener
	if coordinatorEnabled {
		certPath, e := safeDataDir(*remoteCert)
		if e != nil {
			return e
		}
		keyPath, e := safeDataDir(*remoteKey)
		if e != nil {
			return e
		}
		cert, e := tls.LoadX509KeyPair(certPath, keyPath)
		if e != nil {
			return errors.New("invalid coordinator TLS key pair")
		}
		coordinator, e = remote.Open(rootCtx, filepath.Join(dir, "remote.sqlite"), remote.Config{AllowedKinds: core.RemoteKinds()})
		if e != nil {
			return e
		}
		defer coordinator.Close()
		remoteListener, e = net.Listen("tcp", *remoteListen)
		if e != nil {
			return e
		}
		defer remoteListener.Close()
		remoteHTTP = &http.Server{Handler: coordinator.Handler(), TLSConfig: &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{cert}}, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second, WriteTimeout: 20 * time.Second, IdleTimeout: 30 * time.Second, MaxHeaderBytes: 16 << 10, BaseContext: func(net.Listener) context.Context { return rootCtx }}
		caps["remote_roles"] = core.Capability{Available: true, Reason: "TLS coordinator: scoped enrollment, probe and authorized downloads. Artifacts remain on the agent."}
	}
	var agent *core.Agent
	if agentClient != nil {
		if engine == nil {
			return errors.New("agent requires FFmpeg and FFprobe")
		}
		agent, err = core.OpenAgent(rootCtx, agentClient, dir, *credentialKey, *agentOrigin, handlers, validate)
		if err != nil {
			return err
		}
		agent.Paused = store.Paused
		caps["remote_agent"] = core.Capability{Available: true, Reason: "Enrolled outbound TLS agent; remote job metadata only, local artifacts."}
		caps["remote_roles"] = caps["remote_agent"]
	}
	var reconcileDownload core.DownloadReconciler
	if engine != nil {
		reconcileDownload = core.NewDownloadReconciler(library, engine.Probe)
	}
	server := &core.Server{Store: store, Library: library, Chat: chatStore, YouTube: ytm, Remote: coordinator, Agent: agent, Bus: bus, Mode: *mode, InstanceID: *instanceID, Capabilities: caps, ValidateJob: validate, ReconcileDownload: reconcileDownload, AllowedHosts: map[string]bool{}}
	if st, e := os.Stat(filepath.Join(*webDir, "index.html")); e == nil && st.Mode().IsRegular() {
		server.Web = os.DirFS(*webDir)
	}
	listener, err := net.Listen("tcp", *listen)
	if err != nil {
		return err
	}
	defer listener.Close()
	_, port, err := net.SplitHostPort(listener.Addr().String())
	if err != nil {
		return err
	}
	for _, h := range []string{host, "localhost"} {
		server.AllowedHosts[strings.ToLower(net.JoinHostPort(h, port))] = true
	}
	httpServer := &http.Server{Handler: server.Handler(), ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 32 << 10, BaseContext: func(net.Listener) context.Context { return rootCtx }}
	runner := &jobs.Runner{Store: store, Bus: bus, Handlers: handlers}
	runDone := make(chan struct{})
	go func() { defer close(runDone); runner.Run(rootCtx) }()
	agentDone := make(chan struct{})
	if agent != nil {
		go func() { defer close(agentDone); agent.Run(rootCtx) }()
	} else {
		close(agentDone)
	}
	sweepDone := make(chan struct{})
	if remoteHTTP != nil {
		go func() {
			if e := remoteHTTP.ServeTLS(remoteListener, "", ""); e != nil && !errors.Is(e, http.ErrServerClosed) {
				slog.Error("Coordinator listener failed")
				cancel()
			}
		}()
		go func() {
			defer close(sweepDone)
			t := time.NewTicker(5 * time.Second)
			defer t.Stop()
			for {
				select {
				case <-rootCtx.Done():
					return
				case <-t.C:
					if _, e := coordinator.Sweep(rootCtx); e != nil && rootCtx.Err() == nil {
						slog.Warn("Coordinator sweep failed")
					}
				}
			}
		}()
	} else {
		close(sweepDone)
	}
	monitorDone := make(chan struct{})
	if monitor != nil {
		go func() { defer close(monitorDone); monitor.Run(rootCtx) }()
	} else {
		close(monitorDone)
	}
	if webhookServer != nil {
		go func() {
			if e := webhookServer.Serve(webhookListener); e != nil && !errors.Is(e, http.ErrServerClosed) {
				slog.Error("Kick webhook listener failed", "error", e)
				cancel()
			}
		}()
	}
	serverDone := make(chan error, 1)
	go func() { serverDone <- httpServer.Serve(listener) }()
	slog.Info("VOD Core ready", "address", "http://"+listener.Addr().String(), "mode", *mode, "version", core.Version)
	select {
	case <-rootCtx.Done():
	case e := <-serverDone:
		if !errors.Is(e, http.ErrServerClosed) {
			cancel()
			<-runDone
			return fmt.Errorf("HTTP server: %w", e)
		}
	}
	cancel()
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer shutdownCancel()
	if err = httpServer.Shutdown(shutdownCtx); err != nil {
		_ = httpServer.Close()
	}
	if webhookServer != nil {
		if e := webhookServer.Shutdown(shutdownCtx); e != nil {
			_ = webhookServer.Close()
		}
	}
	if remoteHTTP != nil {
		if e := remoteHTTP.Shutdown(shutdownCtx); e != nil {
			_ = remoteHTTP.Close()
		}
	}
	select {
	case <-agentDone:
	case <-shutdownCtx.Done():
		return errors.New("agent shutdown timed out; remote lease will require reconciliation")
	}
	select {
	case <-sweepDone:
	case <-shutdownCtx.Done():
		return errors.New("coordinator shutdown timed out")
	}
	select {
	case <-runDone:
	case <-shutdownCtx.Done():
		return errors.New("worker shutdown timed out; interrupted tasks require reconciliation")
	}
	select {
	case <-monitorDone:
	case <-shutdownCtx.Done():
		return errors.New("Kick monitor shutdown timed out")
	}
	return nil
}

func loadNewConfig(path string, out any) error {
	abs, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	if strings.Contains(strings.ToLower(filepath.ToSlash(abs)), "/.legacy-local") {
		return errors.New("legacy configuration is not permitted")
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return errors.New("explicit configuration file not found")
	}
	if strings.Contains(strings.ToLower(filepath.ToSlash(resolved)), "/.legacy-local") {
		return errors.New("legacy configuration is not permitted")
	}
	f, err := os.Open(resolved)
	if err != nil {
		return errors.New("configuration file could not be opened")
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, 256<<10+1))
	if err != nil || len(b) > 256<<10 {
		return errors.New("configuration file too large")
	}
	if err = json.Unmarshal(b, out); err != nil {
		return errors.New("invalid configuration JSON")
	}
	return nil
}

// Resolve existing ancestors before creating the data directory, including
// junctions, so an alias cannot silently route new state into legacy storage.
func safeDataDir(p string) (string, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	for _, part := range strings.Split(strings.ToLower(filepath.ToSlash(abs)), "/") {
		if part == ".legacy-local" {
			return "", errors.New("legacy data directory is protected")
		}
	}
	parent := abs
	var tail []string
	for {
		resolved, e := filepath.EvalSymlinks(parent)
		if e == nil {
			for _, part := range strings.Split(strings.ToLower(filepath.ToSlash(resolved)), "/") {
				if part == ".legacy-local" {
					return "", errors.New("legacy data directory is protected")
				}
			}
			for i := len(tail) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, tail[i])
			}
			return resolved, nil
		}
		if !errors.Is(e, os.ErrNotExist) {
			return "", e
		}
		if _, e = os.Lstat(parent); e == nil {
			return "", errors.New("unresolved data directory link")
		}
		next := filepath.Dir(parent)
		if next == parent {
			return "", errors.New("could not resolve data directory")
		}
		tail = append(tail, filepath.Base(parent))
		parent = next
	}
}
