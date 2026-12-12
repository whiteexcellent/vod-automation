package main

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/adminauth"
	"github.com/whiteexcellent/vod-automation/internal/assets"
	"github.com/whiteexcellent/vod-automation/internal/chat"
	"github.com/whiteexcellent/vod-automation/internal/composition"
	"github.com/whiteexcellent/vod-automation/internal/core"
	"github.com/whiteexcellent/vod-automation/internal/diagnostics"
	"github.com/whiteexcellent/vod-automation/internal/instance"
	"github.com/whiteexcellent/vod-automation/internal/jobs"
	"github.com/whiteexcellent/vod-automation/internal/kick"
	"github.com/whiteexcellent/vod-automation/internal/media"
	"github.com/whiteexcellent/vod-automation/internal/remote"
	"github.com/whiteexcellent/vod-automation/internal/securestore"
	_ "modernc.org/sqlite"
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
	adminAuthRequired := flag.Bool("admin-auth-required", false, "require a pre-enrolled verified local admin verifier store before any listener starts")
	adminAuthStore := flag.String("admin-auth-store", "", "existing dedicated private admin verifier directory; requires --admin-auth-required")
	adminAuthLegacyLocal := flag.Bool("admin-auth-legacy-local", false, "explicitly retain unauthenticated PC-only loopback management; never use for an enrolled installation")
	adminAuthStudioSHA256 := flag.String("admin-auth-studio-sha256", "", "independently trusted SHA256 of exact reviewed Studio snapshot manifest; requires verified native --admin-auth-required")
	shutdownStdin := flag.Bool("shutdown-stdin", false, "exit gracefully on EOF from owning launcher")
	instanceID := flag.String("instance-id", "", "launcher-generated instance identifier")
	ffmpeg := flag.String("ffmpeg", "ffmpeg", "FFmpeg executable")
	ffprobe := flag.String("ffprobe", "ffprobe", "FFprobe executable")
	disableMedia := flag.Bool("disable-media", false, "start setup-only Core without media tools or local job execution")
	reserveMiB := flag.Int64("reserve-mib", 2048, "disk reserve in MiB")
	maxImportMiB := flag.Int64("max-import-mib", 65536, "maximum individual media import in MiB")
	kickClientFile := flag.String("kick-client-file", "", "explicit path to new Kick app credentials JSON")
	kickWebhookFile := flag.String("kick-webhook-config", "", "explicit path to verified Kick subscription configuration JSON")
	kickWebhookListen := flag.String("kick-webhook-listen", "", "optional separate loopback webhook address, e.g. 127.0.0.1:8766")
	kickManage := flag.Bool("kick-subscription-management", false, "enable explicitly authorized Kick subscription management; requires app ID and dedicated empty managed webhook configuration")
	credentialKey := flag.String("credential-key-file", "", "explicit private 32-byte Linux credential key file")
	generateKey := flag.String("generate-credential-key", "", "explicitly generate a new Linux credential key file and exit; parent must be private")
	remoteListen := flag.String("remote-tls-listen", "", "explicit separate agent TLS listener (server/hybrid only)")
	remoteCert := flag.String("remote-cert", "", "coordinator TLS certificate PEM")
	remoteKey := flag.String("remote-key", "", "coordinator TLS private key PEM")
	remoteResumableDir := flag.String("remote-resumable-dir", "", "opt-in existing dedicated private artifact directory outside Core data")
	remoteResumableFile := flag.Int64("remote-resumable-max-file-bytes", 4<<30, "maximum resumable artifact bytes")
	remoteResumableTotal := flag.Int64("remote-resumable-max-total-bytes", 16<<30, "total resumable artifact reservation bytes")
	localTransferBudget := flag.Bool("local-transfer-budget", false, "explicitly enable local download and YouTube payload accounting; pause the durable queue before first cutover and stop all external transfers")
	agentOrigin := flag.String("agent-origin", "", "explicit HTTPS coordinator origin (hybrid only)")
	agentCA := flag.String("agent-ca", "", "optional custom coordinator CA PEM")
	agentEnroll := flag.Bool("agent-enroll", false, "enroll once using a code from stdin and exit")
	agentLabel := flag.String("agent-label", "", "device label when enrolling")
	agentResumable := flag.Bool("agent-resumable", false, "opt in to authorized resumable artifact transfers")
	flag.Parse()
	var studioPinned bool
	flag.Visit(func(f *flag.Flag) {
		if f.Name == "admin-auth-studio-sha256" {
			studioPinned = true
		}
	})
	if studioPinned {
		if !*adminAuthRequired || *adminAuthLegacyLocal || *agentEnroll || *generateKey != "" {
			return errors.New("Studio snapshot pin requires authenticated management startup, not legacy mode or a maintenance command")
		}
		if !core.ValidAdminStudioPin(*adminAuthStudioSHA256) {
			return errors.New("invalid --admin-auth-studio-sha256; expected 64 lowercase hexadecimal characters")
		}
	}
	if *instanceID == "" {
		var nonce [16]byte
		if _, err := rand.Read(nonce[:]); err != nil {
			return err
		}
		*instanceID = hex.EncodeToString(nonce[:])
	}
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
	if *localTransferBudget && (coordinatorEnabled || *agentOrigin != "") {
		return errors.New("local transfer accounting cannot run with a coordinator or remote agent; stop all external transfers before cutover")
	}
	if *localTransferBudget && *disableMedia {
		return errors.New("local transfer accounting requires enabled media execution; setup-only mode cannot establish coverage")
	}
	if (*remoteResumableDir != "" && !coordinatorEnabled) || (*agentResumable && *agentOrigin == "") || (*disableMedia && (*remoteResumableDir != "" || *agentResumable)) {
		return errors.New("resumable transfers require explicit TLS coordinator or agent setup with media tools")
	}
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
	// Reject unsupported management policy before mkdir, Core locking,
	// database initialization/migrations or listener setup. Agent enrollment
	// is a separate command which exits without serving management.
	if !*agentEnroll {
		if _, err = preflightAdminRuntime(*mode, *listen, *adminAuthRequired, *adminAuthLegacyLocal, *adminAuthStore); err != nil {
			return err
		}
	}
	// Capture and verify exactly the bytes we can later serve, before creating
	// state, constructing provider clients or starting any listener. Merely
	// supplying a web directory never activates authenticated Studio.
	var studio *adminStudioSnapshot
	if studioPinned {
		studio, err = prepareAdminStudioSnapshot(*webDir, *adminAuthStudioSHA256)
		if err != nil {
			return err
		}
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
	dataID, err := store.DataID(rootCtx)
	if err != nil {
		return errors.New("Core data identity unavailable; startup refused")
	}
	adminRuntime, err := openAdminRuntime(rootCtx, *mode, *listen, dir, dataID, *adminAuthRequired, *adminAuthLegacyLocal, *adminAuthStore, studio)
	if err != nil {
		return err
	}
	defer adminRuntime.Close()
	// The Core instance lock is held and no listeners or runners have been
	// started. Never activate coverage implicitly or permit a remote payload
	// path to escape an explicitly activated local accounting scope.
	budgetStatus, err := prepareLocalTransferBudget(rootCtx, store, dir, *localTransferBudget, coordinatorEnabled || agentClient != nil)
	if err != nil {
		return err
	}
	var diagRuntime *diagnosticsRuntime
	if *adminAuthRequired {
		diagRuntime = openDiagnosticsRuntime(rootCtx, dir)
		if !diagRuntime.Trusted() {
			slog.Warn("Diagnostics history unavailable; health remains unknown and support reports are disabled")
		}
	} else {
		diagRuntime = &diagnosticsRuntime{Health: &diagnostics.HealthStore{}}
	}
	defer func() {
		if e := diagRuntime.Close(); e != nil {
			slog.Warn("Diagnostics history close failed")
		}
	}()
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
		"advanced_render":          {Reason: "Use multitrack_export for bounded overlapping tracks, fades and linear position/rotation/opacity/gain keyframes. Animated scale and unbounded timelines are not supported."},
		"remote_roles":             {Reason: "Dedicated TLS coordinator or enrolled agent is not configured."},
		"remote_artifact_transfer": {Reason: "Bounded transfer protocol is available for isolated tests; agent-to-library integration is not enabled."},
		"support_report":           {Reason: "Trusted authenticated diagnostics history is unavailable."},
	}
	switch {
	case budgetStatus.ContinuityUnverified:
		caps["local_transfer_budget"] = core.Capability{Reason: "Restored ledger continuity is unverified; local payload jobs are blocked pending explicit offline review."}
	case *localTransferBudget:
		caps["local_transfer_budget"] = core.Capability{Available: !*disableMedia, Reason: "Local direct/HLS download and YouTube video/thumbnail payload accounting only; not a global traffic meter. Quota periods require full coverage."}
	default:
		caps["local_transfer_budget"] = core.Capability{Reason: "Local transfer accounting requires explicit startup opt-in."}
	}
	var monitor *core.KickMonitor
	var kickAppID string
	if *kickClientFile != "" {
		var config struct {
			ClientID          string `json:"client_id"`
			ClientSecret      string `json:"client_secret"`
			SubscriptionAppID string `json:"subscription_app_id,omitempty"`
		}
		if err = loadNewConfig(*kickClientFile, &config); err != nil {
			return err
		}
		kickAppID = config.SubscriptionAppID
		client, e := kick.New(kick.Config{ClientID: config.ClientID, ClientSecret: config.ClientSecret, SubscriptionAppID: kickAppID})
		if e != nil {
			return e
		}
		monitor = &core.KickMonitor{Client: client, Channels: store, Chat: chatStore, Bus: bus}
		caps["kick_live_tracking"] = core.Capability{Available: true, Reason: "Configured; live provider access is verified by polling, not startup."}
	}
	var webhookServer *http.Server
	var webhookListener net.Listener
	var kickSubscriptions *core.KickSubscriptionManager
	if *kickManage && (monitor == nil || kickAppID == "" || *kickWebhookFile == "" || *kickWebhookListen == "") {
		return errors.New("managed Kick subscriptions require explicit app ID, app credentials and separate webhook configuration/listener")
	}
	caps["kick_subscription_management"] = core.Capability{Reason: "Explicit managed mode, app credentials and dedicated HTTPS relay required."}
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
		if (!*kickManage && len(config.Subscriptions) < 1) || (*kickManage && len(config.Subscriptions) != 0) || len(config.Subscriptions) > 2000 {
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
		verifier := &kick.Verifier{Subscriptions: config.Subscriptions}
		if *kickManage {
			kickSubscriptions, e = core.NewKickSubscriptionManager(rootCtx, store, monitor.Client, verifier, kickAppID)
			if e != nil {
				return e
			}
			monitor.AfterPoll = kickSubscriptions.RefreshBindings
			caps["kick_subscription_management"] = core.Capability{Available: true, Reason: "Managed mode configured; every provider write requires explicit authorization and durable reconciliation. Delivery is not verified by startup."}
		}
		webhookServer = &http.Server{Handler: core.WebhookHandler(verifier, chatStore, store, bus), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second, WriteTimeout: 20 * time.Second, MaxHeaderBytes: 16 << 10, BaseContext: func(net.Listener) context.Context { return rootCtx }}
		caps["chat_archive"] = core.Capability{Available: true, Reason: "Signed webhook listener configured; subscription delivery and completeness are not yet proven."}
	}
	handlers := map[string]jobs.Handler{}
	validators := map[string]func(context.Context, jobs.Request) error{}
	var proxyPlanner func(context.Context, core.ProxyRangeRequest) (core.ProxyRangePlan, error)
	var proxyJobs *core.ProxyJobs
	var channelArchive *core.ChannelArchiveJobs
	var fullRender *core.MultitrackJobs
	var engine *media.Service
	mediaReady := false
	if *disableMedia {
		err = errors.New("media tools disabled for setup")
	} else {
		engine, err = media.New(media.Config{FFmpeg: *ffmpeg, FFprobe: *ffprobe, MaxConcurrent: 1})
		mediaReady = err == nil && engine != nil
	}
	mj := core.MediaJobs{Library: library, Engine: engine, Chat: chatStore}
	if err == nil {
		handlers = mj.Handlers()
		archive := core.ChannelArchiveJobs{Library: library}
		channelArchive = &archive
		for kind, handler := range archive.Handlers() {
			handlers[kind] = handler
			validators[kind] = archive.Validate
		}
		caps["channel_archive"] = core.Capability{Available: true, Reason: "Explicit verified copy into the managed channel archive folder; original media unchanged."}
		validators["media_probe"] = mj.Validate
		validators["media_verify_import"] = mj.Validate
		validators["media_export"] = mj.Validate
		validators["media_download"] = mj.Validate
		validators["media_hls_download"] = mj.Validate
		caps["media_probe"] = core.Capability{Available: true}
		caps["media_verify_import"] = core.Capability{Available: true, Reason: "Verify already imported video without copying or discovering provider media."}
		caps["media_export"] = core.Capability{Available: true}
		caps["media_download"] = core.Capability{Available: true, Reason: "Authorized direct HTTPS video only; no Kick page, HLS or protected URLs."}
		caps["media_hls_download"] = core.Capability{Available: true, Reason: "Authorized finite same-origin unencrypted MPEG-TS HLS only; no protected or live streams."}
		caps["vod_workflows"] = core.Capability{Available: true, Reason: "Explicitly authorized completed source; durable download or local verification and optional private upload chain, not automatic Kick VOD discovery."}
		if ce, e := composition.New(composition.Config{FFmpeg: *ffmpeg, FFprobe: *ffprobe}); e == nil {
			// Source-only analysis is independent of the H.264/AAC render
			// capability. It is never a remote job or a proxy substitute.
			waveCtx, waveStop := context.WithTimeout(rootCtx, 15*time.Second)
			waveReady, waveErr := ce.AudioWaveformCapabilities(waveCtx)
			waveStop()
			if waveErr == nil && waveReady {
				aw := core.AudioWaveformJobs{Library: library, Engine: ce}
				handlers[core.AudioWaveformKind] = aw.Render
				validators[core.AudioWaveformKind] = aw.Validate
				caps[core.AudioWaveformKind] = core.Capability{Available: true, Reason: "Explicit original-source audio analysis, native 48 kHz mono/stereo and verified contiguous sample clock only; up to 60 seconds. Sample overload is not true peak, loudness or mixed-output clipping."}
			}
			if cc, e := ce.Capabilities(rootCtx); e == nil && cc.H264 {
				if cc.AAC {
					pj := core.ProxyJobs{Library: library, Engine: engine}
					proxyJobs = &pj
					handlers["media_proxy"] = pj.Render
					validators["media_proxy"] = pj.Validate
					caps["media_proxy"] = core.Capability{Available: true, Reason: "Bounded 360p/540p non-destructive preview; maximum ten minutes, not a replacement for original-quality export."}
					proxyPlanner = pj.PlanProxyRanges
					caps["proxy_range_plan"] = core.Capability{Available: true, Reason: "Verified source-anchored range plan; explicit per-range generation and playback. Full-source coverage is not inferred."}
				}
				cj := core.CompositionJobs{Library: library, FFmpeg: *ffmpeg, FFprobe: *ffprobe, Caps: cc}
				handlers["composition_export"] = cj.Render
				validators["composition_export"] = cj.Validate
				caps["composition_export"] = core.Capability{Available: true, Reason: "Timed text/image layers, opening/closing fades, original gain and optional soundtrack; software encoding."}
				caps["composition_multiclip"] = core.Capability{Available: cc.MultiClip, Reason: "Sequential clips; requires supported FFmpeg filters."}
				caps["composition_text"] = core.Capability{Available: cc.Text}
				caps["composition_image"] = core.Capability{Available: cc.Image}
				caps["composition_soundtrack"] = core.Capability{Available: cc.Soundtrack && cc.AAC}
				if ready, e := ce.MultitrackCapabilities(rootCtx); e == nil && ready {
					mt := core.MultitrackJobs{Library: library, Chat: chatStore, FFmpeg: *ffmpeg, FFprobe: *ffprobe, ChatAvailable: engine.HasASS(rootCtx)}
					for _, kind := range []string{"multitrack_export", "multitrack_preview"} {
						handlers[kind] = mt.Render
						validators[kind] = mt.Validate
						caps[kind] = core.Capability{Available: true, Reason: "Bounded multi-track composition; explicit CFR and software H.264/AAC. Preview uses the same render engine."}
					}
					caps["multitrack_v3"] = core.Capability{Available: true, Reason: "Long document editing with bounded explicit range rendering; whole export requires its separate capability."}
					caps["multitrack_chat"] = core.Capability{Available: mt.ChatAvailable, Reason: "Explicitly mapped local archived chat, burned into the composite; historical coverage is unverified."}
					caps["multitrack_chat_graphics"] = core.Capability{Available: mt.ChatAvailable, Reason: "V3 only: explicitly mapped bounded local PNG/JPEG badge and emote images; no provider asset fetching. Historical coverage unverified."}
					if fullReady, fe := ce.FullRenderCapabilities(rootCtx); fe == nil && fullReady {
						fullRender = &mt
						handlers[core.FullRenderKind] = mt.RenderFull
						validators[core.FullRenderKind] = mt.ValidateFullRender
						caps[core.FullRenderKind] = core.Capability{Available: true, Reason: "Saved V3 revision, pinned sources, durable bounded sections and audited whole MP4 assembly; CPU encoding, explicit recovery."}
						caps["multitrack_full_chat"] = core.Capability{Available: mt.ChatAvailable, Reason: "Frozen local archive snapshot; coverage is not proven complete."}
					}
				}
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
		caps["media_verify_import"] = caps["media_probe"]
		caps["media_export"] = caps["media_probe"]
		caps["media_download"] = caps["media_probe"]
		caps["media_hls_download"] = caps["media_probe"]
		caps["chat_overlay"] = caps["media_probe"]
	}
	if !caps["media_proxy"].Available {
		caps["media_proxy"] = core.Capability{Reason: "FFmpeg with H264/AAC required for bounded preview proxy."}
	}
	if !caps[core.AudioWaveformKind].Available {
		caps[core.AudioWaveformKind] = core.Capability{Reason: "Required local FFmpeg audio sample analysis filters or PCM muxer unavailable."}
	}
	for _, kind := range []string{"multitrack_export", "multitrack_preview", "multitrack_chat", "multitrack_v3", core.FullRenderKind, "multitrack_full_chat"} {
		if !caps[kind].Available {
			caps[kind] = core.Capability{Reason: "Required multi-track FFmpeg filters/encoders or local chat renderer unavailable."}
		}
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
	// Hashing a registered asset needs no external decoder.
	handlers[core.VerifyMediaKind] = mj.VerifyMedia
	validators[core.VerifyMediaKind] = mj.ValidateVerification
	caps[core.VerifyMediaKind] = core.Capability{Available: true}
	handlers[core.CleanupKind] = mj.Cleanup
	handlers[jobs.ChatImportKind] = mj.ImportChat
	caps[jobs.ChatImportKind] = core.Capability{Available: chatStore != nil, Reason: "Explicit JSONL staging up to 2 MiB and 2000 messages."}
	validators[core.CleanupKind] = mj.ValidateCleanup
	caps[core.CleanupKind] = core.Capability{Available: true, Reason: "Only completed download checkpoints with matching registered media."}
	if *disableMedia {
		// Preserve queued work during setup. Do not claim tasks or advance a
		// provider workflow merely because one of its tools is unavailable.
		reason := core.Capability{Reason: "Setup-only mode: configure working FFmpeg and FFprobe, then restart Core. Local jobs are retained without execution."}
		for k := range handlers {
			caps[k] = reason
		}
		for _, k := range []string{"media_probe", core.AudioWaveformKind, "media_verify_import", "media_export", "media_download", "media_hls_download", "media_proxy", "proxy_range_plan", "channel_archive", "chat_overlay", "composition_export", "multitrack_export", "multitrack_preview", "multitrack_chat", "multitrack_chat_graphics", "multitrack_v3", core.FullRenderKind, "multitrack_full_chat", "vod_workflows"} {
			caps[k] = reason
		}
		handlers = map[string]jobs.Handler{}
		validators = map[string]func(context.Context, jobs.Request) error{}
	}
	if diagRuntime.Trusted() {
		for kind, handler := range handlers {
			handlers[kind] = wrapDiagnosticsHandler(diagRuntime, kind, handler)
		}
	}
	validate := func(ctx context.Context, r jobs.Request) error {
		if v := validators[r.Kind]; v != nil {
			return v(ctx, r)
		}
		return jobs.ErrInvalid
	}
	var coordinator *remote.Coordinator
	var receiver *remote.ResumableArtifacts
	var resumableProbe func(context.Context, string) (media.MediaInfo, error)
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
		// Attach the local policy before opening any resumable receiver or
		// exposing the TLS data plane. The coordinator invokes this read-only
		// check outside its own database transactions.
		coordinator.SetTransferAdmission(store.CheckUnaccountedTransfer)
		if *remoteResumableDir != "" {
			if engine == nil {
				return errors.New("resumable receiver requires media probe")
			}
			artifactDir, e := safeDataDir(*remoteResumableDir)
			if e != nil {
				return e
			}
			inside := func(parent, child string) bool {
				rel, e := filepath.Rel(parent, child)
				return e == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator))
			}
			if inside(dir, artifactDir) || inside(artifactDir, dir) {
				return errors.New("resumable directory must be separate from Core data")
			}
			receiver, e = remote.OpenResumableArtifacts(rootCtx, coordinator, remote.ResumableArtifactConfig{Directory: artifactDir, MaxFileBytes: *remoteResumableFile, MaxTotalBytes: *remoteResumableTotal, MinFreeBytes: *reserveMiB * assets.MiB})
			if e != nil {
				return e
			}
			defer receiver.Close()
			resumableProbe = engine.Probe
			caps["remote_resumable"] = core.Capability{Available: true, Reason: "Explicit authorized resumable TLS downloads; sealed artifacts require explicit local publication."}
		}
		remoteListener, e = net.Listen("tcp", *remoteListen)
		if e != nil {
			return e
		}
		defer remoteListener.Close()
		remoteHTTP = &http.Server{Handler: core.RemoteResumableHandler(coordinator, receiver, store.CheckUnaccountedTransfer), TLSConfig: &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{cert}}, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second, WriteTimeout: 20 * time.Second, IdleTimeout: 30 * time.Second, MaxHeaderBytes: 16 << 10, BaseContext: func(net.Listener) context.Context { return rootCtx }}
		if receiver != nil {
			remoteHTTP.WriteTimeout = 3 * time.Minute
		}
		caps["remote_roles"] = core.Capability{Available: true, Reason: "TLS coordinator: scoped enrollment, probe and authorized downloads. Artifacts remain on the agent."}
		if receiver != nil {
			caps["remote_roles"] = core.Capability{Available: true, Reason: "TLS coordinator; explicitly opted-in downloads may transfer sealed artifacts for separate local publication."}
		}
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
		// Agent payload admission must check this installation's own policy,
		// independent of the remote coordinator and before Agent.Run.
		agent.SetTransferAdmission(store.CheckUnaccountedTransfer)
		agent.Paused = store.Paused
		if *agentResumable {
			agent.ResumableLibrary = library
			agent.ResumableProbe = engine.Probe
			caps["remote_agent_resumable"] = core.Capability{Available: true, Reason: "Explicit authorized resumable artifact transfer with live lease."}
			caps[core.AgentRecoveryCapability] = core.Capability{Available: true, Reason: "Explicit recovery of a locally verified same-device artifact under a new fenced lease; uncertain source effects are not repeated."}
		}
		caps["remote_agent"] = core.Capability{Available: true, Reason: "Enrolled outbound TLS agent; remote job metadata only, local artifacts."}
		if *agentResumable {
			caps["remote_agent"] = core.Capability{Available: true, Reason: "Enrolled outbound TLS agent with explicitly authorized resumable artifact transfer."}
		}
		caps["remote_roles"] = caps["remote_agent"]
	}
	var reconcileDownload core.DownloadReconciler
	if engine != nil {
		reconcileDownload = core.NewDownloadReconciler(library, engine.Probe)
	}
	server := &core.Server{Store: store, Library: library, Chat: chatStore, YouTube: ytm, KickSubscriptions: kickSubscriptions, Remote: coordinator, RemoteResumable: receiver, RemoteResumableProbe: resumableProbe, Agent: agent, Bus: bus, Mode: *mode, InstanceID: *instanceID, Capabilities: caps, ValidateJob: validate, ReconcileDownload: reconcileDownload, PlanProxyRanges: proxyPlanner, ProxyJobs: proxyJobs, ChannelArchive: channelArchive, FullRender: fullRender, AllowedHosts: map[string]bool{}}
	if *adminAuthRequired {
		server.DiagnosticsHealth = diagRuntime.Health
		server.DiagnosticsEnabled = diagRuntime.Trusted()
		if diagRuntime.Trusted() {
			origin, originErr := adminOriginForListen(*listen)
			if originErr == nil {
				server.SupportReport = diagRuntime.guardHandler(boundSupportReportHandler(adminRuntime.Gate, origin, *instanceID, dataID, store, diagRuntime))
			}
		}
		if server.SupportReport != nil {
			caps["support_report"] = core.Capability{Available: true, Reason: "Authenticated local support report uses bounded private diagnostics history and typed in-process health observations."}
		}
	}
	// Authenticated management may only serve the pinned snapshot (or the
	// placeholder) through AdminGate. Never expose an unverified disk fallback,
	// even to an already authenticated client.
	if *adminAuthLegacyLocal {
		webRoot, webRootErr := safeDataDir(*webDir)
		if webRootErr == nil {
			if st, e := os.Stat(filepath.Join(webRoot, "index.html")); e == nil && st.Mode().IsRegular() {
				server.Web = os.DirFS(webRoot)
			}
		}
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
	// This gate is deliberately outside Server.Handler: unauthenticated
	// requests cannot reach its detailed health or stale-identity middleware.
	// Webhook and coordinator TLS listeners above are separate handlers.
	httpServer := &http.Server{Handler: adminRuntime.Gate.WrapManagement(server.Handler()), ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 16 << 10, BaseContext: func(net.Listener) context.Context { return rootCtx }}
	diagRuntime.Record(rootCtx, diagnostics.Core, diagnostics.Started)
	diagnosticsDone := startDiagnosticsPublisher(rootCtx, store, diagRuntime, mediaReady, dir, uint64(*reserveMiB*assets.MiB))
	runner := &jobs.Runner{Store: store, Bus: bus, Handlers: handlers, LocalTransferBudgetOptIn: *localTransferBudget}
	// Wrap only local workflow effects. Remote agent jobs use a distinct
	// coordinator store and must not be mistaken for a local association.
	localHandlers := make(map[string]jobs.Handler, len(handlers))
	for k, h := range handlers {
		if k == "media_download" || k == "media_hls_download" || k == "media_verify_import" || k == "youtube_upload" || k == jobs.ChannelArchiveKind {
			h = core.GuardWorkflowStream(store, chatStore, h)
		}
		localHandlers[k] = h
	}
	runner.Handlers = localHandlers
	runner.AfterSuccess = func(ctx context.Context, id string) error {
		j, e := store.Get(ctx, id)
		if e != nil {
			return e
		}
		if j.Kind == core.FullRenderKind && fullRender != nil {
			return fullRender.CleanupFullRender(ctx, id)
		}
		return mj.CleanupCompletedDownload(ctx, id)
	}
	runDone := make(chan struct{})
	if *disableMedia {
		slog.Warn("Setup-only Core; local job execution disabled; existing jobs retained")
		close(runDone)
	} else {
		sweepCtx, sweepCancel := context.WithTimeout(rootCtx, 30*time.Second)
		sweepReport, sweepErr := mj.SweepCompletedDownloads(sweepCtx)
		sweepCancel()
		if sweepErr != nil {
			slog.Warn("Download cleanup sweep incomplete; retained evidence")
		}
		slog.Info("Download cleanup sweep", "scanned", sweepReport.Scanned, "cleaned", sweepReport.Cleaned, "deferred", sweepReport.Deferred, "failed", sweepReport.Failed, "truncated", sweepReport.Truncated)
		if fullRender != nil {
			ctx, stop := context.WithTimeout(rootCtx, 15*time.Second)
			e := fullRender.SweepCompletedFullRenders(ctx)
			stop()
			if e != nil {
				slog.Warn("Full render cleanup sweep incomplete; retained evidence")
			}
		}
		go func() { defer close(runDone); runner.Run(rootCtx) }()
	}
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
	select {
	case <-diagnosticsDone:
	case <-shutdownCtx.Done():
		return errors.New("diagnostics sampler shutdown timed out")
	}
	diagCtx, diagCancel := context.WithTimeout(context.Background(), time.Second)
	diagRuntime.Record(diagCtx, diagnostics.Core, diagnostics.Completed)
	diagCancel()
	return nil
}

type adminRuntime struct {
	Gate     *core.AdminGate
	Verifier *adminauth.VerifierStore
	Manager  *adminauth.Manager
}

type diagnosticsRuntime struct {
	mu          sync.RWMutex
	DB          *sql.DB
	History     *diagnostics.History
	Log         *diagnostics.Log
	Health      *diagnostics.HealthStore
	correlation diagnostics.Correlation
	closed      bool
	closeErr    error
}

func (d *diagnosticsRuntime) Trusted() bool {
	if d == nil {
		return false
	}
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.trustedLocked()
}

func (d *diagnosticsRuntime) trustedLocked() bool {
	return d != nil && !d.closed && d.DB != nil && d.History != nil && d.Log != nil && d.Health != nil
}

func (d *diagnosticsRuntime) Close() error {
	if d == nil {
		return nil
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return d.closeErr
	}
	d.closed = true
	if d.DB != nil {
		d.closeErr = d.DB.Close()
	}
	return d.closeErr
}

// Record is deliberately best-effort. A diagnostics write can never fail or
// delay a media job, provider effect, or shutdown operation.
func (d *diagnosticsRuntime) Record(ctx context.Context, op diagnostics.Operation, code diagnostics.Code) {
	if d == nil || ctx == nil {
		return
	}
	d.mu.RLock()
	defer d.mu.RUnlock()
	if !d.trustedLocked() {
		return
	}
	recordCtx, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
	defer cancel()
	if d.History != nil {
		if err := d.History.Record(recordCtx, op, code, d.correlation); err != nil {
			return
		}
	}
	_ = d.Log.Record(op, code, d.correlation)
}

// openDiagnosticsRuntime uses a separate, private, bounded SQLite database.
// Any privacy, identity, storage or restore uncertainty disables diagnostics
// persistence and leaves the shared HealthStore empty; Core continues running.
func openDiagnosticsRuntime(ctx context.Context, dir string) *diagnosticsRuntime {
	out := &diagnosticsRuntime{Health: &diagnostics.HealthStore{}}
	if ctx == nil {
		return out
	}
	openCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	db, err := openPrivateDiagnosticsDB(openCtx, dir)
	if err != nil {
		return out
	}
	history, err := diagnostics.OpenHistory(openCtx, db)
	if err != nil {
		_ = db.Close()
		return out
	}
	log, err := history.Restore(openCtx)
	if err != nil || log == nil {
		_ = db.Close()
		return out
	}
	correlation, err := diagnostics.NewCorrelation()
	if err != nil {
		_ = db.Close()
		return out
	}
	out.DB, out.History, out.Log, out.correlation = db, history, log, correlation
	return out
}

func privateDiagnosticsFile(info os.FileInfo) bool {
	if info == nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
		return false
	}
	// Windows permission bits do not represent its inherited DACL. The
	// diagnostics directory is independently opened and checked as a local,
	// non-reparse application directory before this file is accessed.
	if runtime.GOOS == "windows" {
		return true
	}
	if info.Mode().Perm()&0077 != 0 {
		return false
	}
	raw := reflect.ValueOf(info.Sys())
	if raw.Kind() == reflect.Pointer {
		raw = raw.Elem()
	}
	if !raw.IsValid() || raw.Kind() != reflect.Struct {
		return false
	}
	links, owner := raw.FieldByName("Nlink"), raw.FieldByName("Uid")
	return links.IsValid() && owner.IsValid() && links.CanUint() && owner.CanUint() &&
		links.Uint() == 1 && owner.Uint() == uint64(os.Geteuid())
}

func openPrivateDiagnosticsDB(ctx context.Context, dir string) (*sql.DB, error) {
	if ctx == nil || !filepath.IsAbs(dir) || filepath.Clean(dir) != dir {
		return nil, errors.New("diagnostics path unavailable")
	}
	// Reuse the diagnostics package's platform path/owner checks for the
	// already existing application data directory. No directory is created.
	guard, err := diagnostics.OpenExporter(dir)
	if err != nil {
		return nil, err
	}
	if err = guard.Close(); err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	const name = "diagnostics.sqlite"
	for _, sidecar := range []string{name, name + "-journal", name + "-wal", name + "-shm"} {
		info, e := root.Lstat(sidecar)
		if errors.Is(e, os.ErrNotExist) {
			continue
		}
		if e != nil || !privateDiagnosticsFile(info) {
			return nil, errors.New("diagnostics file identity or privacy check failed")
		}
	}
	info, err := root.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		f, e := root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
		if e != nil {
			return nil, e
		}
		info, err = f.Stat()
		closeErr := f.Close()
		if err != nil || closeErr != nil || !privateDiagnosticsFile(info) {
			return nil, errors.New("diagnostics database creation could not be verified")
		}
	} else if err != nil || !privateDiagnosticsFile(info) {
		return nil, errors.New("diagnostics database is not a private regular file")
	}
	f, err := root.Open(name)
	if err != nil {
		return nil, err
	}
	opened, statErr := f.Stat()
	closeErr := f.Close()
	if statErr != nil || closeErr != nil || !privateDiagnosticsFile(opened) || !os.SameFile(info, opened) {
		return nil, errors.New("diagnostics database identity changed")
	}
	path := filepath.Join(dir, name)
	db, err := sql.Open("sqlite", filepath.ToSlash(path))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	db.SetConnMaxLifetime(0)
	fail := func(err error) (*sql.DB, error) {
		_ = db.Close()
		return nil, err
	}
	for _, statement := range []string{
		"PRAGMA busy_timeout=5000",
		"PRAGMA synchronous=FULL",
		"PRAGMA temp_store=MEMORY",
	} {
		if _, err = db.ExecContext(ctx, statement); err != nil {
			return fail(err)
		}
	}
	if err = db.PingContext(ctx); err != nil {
		return fail(err)
	}
	after, err := root.Lstat(name)
	if err != nil || !privateDiagnosticsFile(after) || !os.SameFile(info, after) {
		return fail(errors.New("diagnostics database path changed while opening"))
	}
	return db, nil
}

func boundSupportReportHandler(gate *core.AdminGate, origin, instanceID, dataID string, store *jobs.Store, d *diagnosticsRuntime) http.Handler {
	if gate == nil || store == nil || d == nil || !d.Trusted() {
		return nil
	}
	expected := core.SupportReportIdentity{InstanceID: instanceID, DataID: dataID}
	current := func(ctx context.Context) (core.SupportReportIdentity, error) {
		actual, err := store.DataID(ctx)
		return core.SupportReportIdentity{InstanceID: instanceID, DataID: actual}, err
	}
	return core.NewSupportReportHandler(core.SupportReportConfig{
		Origin: origin, Authorize: core.BoundSupportReportAuthorizer(gate, expected, current),
		Log: d.Log, History: d.History, Health: d.Health,
	})
}

func startDiagnosticsPublisher(ctx context.Context, store *jobs.Store, d *diagnosticsRuntime, mediaReady bool, dataDir string, reserveBytes uint64) <-chan struct{} {
	done := make(chan struct{})
	if ctx == nil || store == nil || d == nil || !d.Trusted() {
		close(done)
		return done
	}
	platformSampler := newDiagnosticsPlatformSampler()
	if mediaReady {
		now := time.Now()
		_ = d.Health.Observe(diagnostics.FFmpegReady, 1, now, true)
		_ = d.Health.Observe(diagnostics.FFprobeReady, 1, now, true)
	}
	publish := func() {
		now := time.Now()
		sampleCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		pending, err := store.PendingCount(sampleCtx)
		cancel()
		_ = d.Health.Observe(diagnostics.QueuePending, pending, now, err == nil)
		platformSampler.Sample(d.Health, dataDir, reserveBytes)
	}
	publish()
	go func() {
		defer close(done)
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				publish()
			}
		}
	}()
	return done
}

type diagnosticsPlatformSampler interface {
	Sample(*diagnostics.HealthStore, string, uint64)
}

// Close the in-memory sessions before releasing the verifier's lifetime OS
// lock. The caller declares this defer after the Core instance lock.
func (a *adminRuntime) Close() {
	if a == nil {
		return
	}
	if a.Manager != nil {
		a.Manager.Close()
		a.Manager = nil
	}
	if a.Verifier != nil {
		if err := a.Verifier.Close(); err != nil {
			slog.Error("Admin verifier store lock release failed")
		}
		a.Verifier = nil
	}
}

// prepareLocalTransferBudget runs under the exclusive instance lock, before
// starting any listeners or dispatch. Only the explicit opt-in can migrate or
// establish coverage; it never unpauses jobs or resets restored continuity.
func prepareLocalTransferBudget(ctx context.Context, store *jobs.Store, dir string, optedIn, remoteEnabled bool) (jobs.ResourceBudgetStatus, error) {
	if ctx == nil || store == nil {
		return jobs.ResourceBudgetStatus{}, errors.New("transfer budget startup context unavailable")
	}
	if optedIn && remoteEnabled {
		return jobs.ResourceBudgetStatus{}, errors.New("local transfer accounting cannot run with a coordinator or remote agent")
	}
	status, err := store.ResourceBudgetStatus(ctx)
	if err != nil {
		return jobs.ResourceBudgetStatus{}, errors.New("transfer budget ledger could not be verified; startup refused")
	}
	if remoteEnabled {
		if status.CoverageStart != nil || status.ContinuityUnverified {
			return jobs.ResourceBudgetStatus{}, errors.New("remote transfers cannot run with an active or unverified local transfer ledger")
		}
		// An inactive or absent ledger is insufficient to authorize remote
		// payloads: an advanced policy may already prohibit unaccounted I/O.
		if err = store.CheckUnaccountedTransfer(ctx); err != nil {
			return jobs.ResourceBudgetStatus{}, errors.New("remote transfers cannot run under the current transfer policy; startup refused")
		}
	}
	if status.ContinuityUnverified {
		if optedIn {
			return jobs.ResourceBudgetStatus{}, fmt.Errorf("offline transfer ledger continuity review required: %w", jobs.ErrResourceBudgetContinuity)
		}
		return status, nil
	}
	if !optedIn {
		if status.CoverageStart != nil {
			return jobs.ResourceBudgetStatus{}, errors.New("active local transfer ledger requires explicit --local-transfer-budget; startup refused")
		}
		return status, nil
	}
	if status.CoverageStart == nil {
		paused, err := store.Paused(ctx)
		if err != nil || !paused {
			return jobs.ResourceBudgetStatus{}, errors.New("pause the durable queue and stop all transfers before first local accounting cutover")
		}
		if !status.SchemaPresent {
			if _, err = store.MigrateResourceBudgetV1WithBackup(ctx, filepath.Join(dir, "studio.sqlite"), filepath.Join(dir, "studio.resource-budget-before.sqlite"), filepath.Join(dir, "studio.resource-budget-migration.json")); err != nil {
				return jobs.ResourceBudgetStatus{}, errors.New("verified transfer ledger migration failed; retain backup and recovery evidence for offline review")
			}
		}
	}
	if err = store.StartResourceBudgetCoverage(ctx); err != nil {
		return jobs.ResourceBudgetStatus{}, errors.New("transfer ledger coverage could not be established or verified; startup refused")
	}
	status, err = store.ResourceBudgetStatus(ctx)
	if err != nil || !status.SchemaPresent || status.SchemaVersion != jobs.ResourceBudgetSchemaVersion || status.CoverageStart == nil || status.ContinuityUnverified {
		return jobs.ResourceBudgetStatus{}, errors.New("transfer ledger post-cutover verification failed; startup refused")
	}
	return status, nil
}

func adminOriginForListen(address string) (string, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return "", errors.New("admin authentication requires a canonical loopback IP:port listener")
	}
	ip := net.ParseIP(host)
	n, err := strconv.Atoi(port)
	if err != nil || ip == nil || !ip.IsLoopback() || n < 1 || n > 65535 ||
		strconv.Itoa(n) != port || net.JoinHostPort(host, port) != address {
		return "", errors.New("admin authentication requires a canonical loopback IP:port listener")
	}
	origin := "http://" + address
	if adminauth.ValidateLocalOrigin(origin) != nil {
		return "", errors.New("admin authentication origin is invalid")
	}
	return origin, nil
}

// preflightAdminRuntime checks only explicit policy and platform availability.
// No path is resolved or opened and no Core state may be created here.
func preflightAdminRuntime(mode, listen string, required, legacyLocal bool, storePath string) (string, error) {
	origin, err := adminOriginForListen(listen)
	if err != nil {
		return "", err
	}
	switch mode {
	case "pc", "server", "hybrid":
	default:
		return "", errors.New("invalid management mode")
	}
	if required == legacyLocal {
		return "", errors.New("select exactly one explicit management policy: --admin-auth-required or --admin-auth-legacy-local")
	}
	if legacyLocal {
		if mode != "pc" || storePath != "" {
			return "", errors.New("legacy unauthenticated management is PC-only and cannot be combined with an auth store")
		}
		return origin, nil
	}
	if storePath == "" || !filepath.IsAbs(storePath) || filepath.Clean(storePath) != storePath {
		return "", errors.New("--admin-auth-required needs an existing absolute canonical --admin-auth-store directory")
	}
	if err = adminauth.NativeStoreAvailability(); err != nil {
		// NativeStoreAvailability contains only fixed, non-secret diagnostics.
		return "", fmt.Errorf("admin authentication startup refused: %w", err)
	}
	return origin, nil
}

type adminStudioSnapshot struct {
	handler http.Handler
	paths   []string
}

// prepareAdminStudioSnapshot rejects stable symlinks/aliases in the root path
// and uses a pinned directory handle. Core serves only the already captured
// bytes after digest and native verifier validation, not paths on disk.
func prepareAdminStudioSnapshot(webDir, pin string) (*adminStudioSnapshot, error) {
	invalid := errors.New("Studio snapshot could not be verified; authenticated startup refused")
	if !core.ValidAdminStudioPin(pin) {
		return nil, invalid
	}
	abs, err := filepath.Abs(webDir)
	if err != nil {
		return nil, invalid
	}
	resolved, err := safeDataDir(abs)
	if err != nil || resolved != abs {
		return nil, invalid
	}
	before, err := os.Lstat(abs)
	if err != nil || !before.IsDir() {
		return nil, invalid
	}
	root, err := os.OpenRoot(abs)
	if err != nil {
		return nil, invalid
	}
	defer root.Close()
	opened, err := root.Lstat(".")
	if err != nil || !os.SameFile(before, opened) {
		return nil, invalid
	}
	web, ok := root.FS().(fs.ReadLinkFS)
	if !ok {
		return nil, invalid
	}
	handler, paths, err := core.AdminPinnedStudioShell(web, pin)
	if err != nil {
		return nil, invalid
	}
	after, err := os.Lstat(abs)
	if err != nil || !after.IsDir() || !os.SameFile(opened, after) {
		return nil, invalid
	}
	resolved, err = filepath.EvalSymlinks(abs)
	if err != nil || resolved != abs {
		return nil, invalid
	}
	return &adminStudioSnapshot{handler: handler, paths: paths}, nil
}

// openAdminRuntime is a pre-listener startup gate. A required store must be
// pre-existing, OS-verified, bound to the already locked Core data directory,
// and fully ready. It never enrolls or downgrades after a storage error.
func openAdminRuntime(ctx context.Context, mode, listen, dataDir, dataID string, required, legacyLocal bool, storePath string, studio *adminStudioSnapshot) (*adminRuntime, error) {
	origin, err := preflightAdminRuntime(mode, listen, required, legacyLocal, storePath)
	if err != nil {
		return nil, err
	}
	if legacyLocal {
		if studio != nil {
			return nil, errors.New("Studio snapshot cannot be combined with legacy local management")
		}
		gate, err := core.NewAdminStartupGate(core.AdminStartupPolicy{Mode: mode, Origin: origin, LegacyLocal: true})
		if err != nil {
			return nil, errors.New("legacy local management policy is invalid")
		}
		return &adminRuntime{Gate: gate}, nil
	}
	root, err := safeDataDir(storePath)
	if err != nil || root != storePath {
		return nil, errors.New("admin verifier directory path is not canonical")
	}
	verifier, err := adminauth.OpenStore(ctx, adminauth.StoreConfig{Root: root, DataDir: dataDir, DataID: dataID})
	if err != nil {
		return nil, errors.New("admin verifier store could not be verified; startup refused")
	}
	runtime := &adminRuntime{Verifier: verifier}
	fail := func(err error) (*adminRuntime, error) {
		runtime.Close()
		return nil, err
	}
	status, err := verifier.Inspect(ctx)
	if err != nil || status.State != adminauth.StoreReady {
		return fail(errors.New("admin verifier store is not ready; no automatic enrollment or legacy fallback is permitted"))
	}
	record, err := verifier.Load(ctx)
	if err != nil {
		return fail(errors.New("admin verifier record could not be loaded; startup refused"))
	}
	runtime.Manager, err = adminauth.New(record, adminauth.Config{
		Origin: origin, SessionTTL: 8 * time.Hour, IdleTTL: 15 * time.Minute, MaxSessions: 8,
	})
	if err != nil {
		return fail(errors.New("admin session manager could not be initialized; startup refused"))
	}
	// A native Ready verifier alone is not evidence of an auth-aware web build.
	// Keep the truthful placeholder without an independently trusted pin.
	shell, paths := core.AdminAuthUnavailableShell()
	if studio != nil {
		if studio.handler == nil || len(studio.paths) == 0 {
			return fail(errors.New("invalid Studio snapshot; startup refused"))
		}
		shell, paths = studio.handler, studio.paths
	}
	runtime.Gate, err = core.NewAdminStartupGate(core.AdminStartupPolicy{
		Mode: mode, Origin: origin, AuthRequired: true, Manager: runtime.Manager,
		PublicShell: shell, PublicPaths: paths,
	})
	if err != nil {
		return fail(errors.New("authenticated management gate could not be initialized; startup refused"))
	}
	return runtime, nil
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
