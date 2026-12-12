// Remote-Hybrid-Smoke runs a local-only, two-Core-process hybrid smoke test.
// It builds only into .cache, uses synthetic media and a loopback TLS CA, and
// retains logs and fixtures for inspection. It never contacts a media provider.
package main

import (
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

type child struct {
	cmd     *exec.Cmd
	stdin   io.WriteCloser
	logPath string
	done    chan error
	waited  bool
	waitErr error
}

type remoteJob struct {
	ID      string          `json:"id"`
	Scope   string          `json:"scope"`
	Kind    string          `json:"kind"`
	State   string          `json:"state"`
	OwnerID string          `json:"owner_id"`
	Reason  string          `json:"reason"`
	Result  json.RawMessage `json:"result"`
}

type remoteDevice struct {
	ID        string `json:"id"`
	Scope     string `json:"scope"`
	Role      string `json:"role"`
	RevokedMS int64  `json:"revoked_ms"`
}

type agentStatus struct {
	DeviceID      string `json:"device_id"`
	Scope         string `json:"scope"`
	State         string `json:"state"`
	JobID         string `json:"job_id"`
	LastContactMS int64  `json:"last_contact_ms"`
}

type enrollment struct {
	Code string `json:"code"`
}

type importedAsset struct {
	ID string `json:"id"`
}

func main() {
	if os.Getenv("VOD_REMOTE_SMOKE_FFPROBE_MODE") == "1" {
		os.Exit(runFFprobeShim())
	}
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "REMOTE HYBRID SMOKE FAILED:", err)
		os.Exit(1)
	}
}

func run() error {
	return errors.New("BLOCKED: this historical server/hybrid smoke has no pre-enrolled admin verifier fixtures or authenticated management client; no Core process or TLS listener was started")
}

// runLegacyRemoteHybridSmoke is retained as historical source evidence only.
// It must not be invoked until each Core process has a separately provisioned
// verifier store and the harness authenticates every management API request.
func runLegacyRemoteHybridSmoke() error {
	root, err := repoRoot()
	if err != nil {
		return err
	}
	cache := filepath.Join(root, ".cache", "remote-hybrid-smoke")
	if err = os.MkdirAll(cache, 0700); err != nil {
		return err
	}
	runDir, err := os.MkdirTemp(cache, "run-")
	if err != nil {
		return err
	}
	if err = os.Chmod(runDir, 0700); err != nil && runtime.GOOS != "windows" {
		return err
	}
	fmt.Println("RUN_DIR=" + runDir)

	goTool, err := findGo(root)
	if err != nil {
		return err
	}
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		return errors.New("ffmpeg is required on PATH to create the synthetic local fixture")
	}
	ffprobe, err := exec.LookPath("ffprobe")
	if err != nil {
		return errors.New("ffprobe is required on PATH for the local media probe")
	}
	coreExe := filepath.Join(runDir, executableName("vod-core"))
	shimExe := filepath.Join(runDir, executableName("remote-hybrid-smoke-ffprobe"))
	if err = runCaptured(root, goTool, []string{"build", "-o", coreExe, "./cmd/vod-core"}, map[string]string{"GOPROXY": "off", "GOSUMDB": "off", "GOTOOLCHAIN": "local"}); err != nil {
		return fmt.Errorf("build Core into .cache: %w", err)
	}
	if err = runCaptured(root, goTool, []string{"build", "-o", shimExe, "./scripts/Remote-Hybrid-Smoke.go"}, map[string]string{"GOPROXY": "off", "GOSUMDB": "off", "GOTOOLCHAIN": "local"}); err != nil {
		return fmt.Errorf("build local ffprobe cancellation shim into .cache: %w", err)
	}
	fmt.Println("PASS: Core and local ffprobe shim built under .cache; GOPROXY=off")

	certPath := filepath.Join(runDir, "coordinator-cert.pem")
	keyPath := filepath.Join(runDir, "coordinator-key.pem")
	if err = writeLoopbackCertificate(certPath, keyPath); err != nil {
		return err
	}
	webDir := filepath.Join(runDir, "empty-web")
	if err = os.MkdirAll(webDir, 0700); err != nil {
		return err
	}
	mediaPath := filepath.Join(runDir, "synthetic.mp4")
	if err = runCaptured(root, ffmpeg, []string{"-hide_banner", "-loglevel", "error", "-f", "lavfi", "-i", "testsrc2=size=320x180:rate=24", "-t", "2", "-an", "-c:v", "libx264", "-pix_fmt", "yuv420p", "-movflags", "+faststart", "-y", mediaPath}, nil); err != nil {
		return fmt.Errorf("create synthetic MP4: %w", err)
	}
	mediaBytes, err := os.ReadFile(mediaPath)
	if err != nil || len(mediaBytes) < 1024 {
		return errors.New("synthetic MP4 fixture is missing or unexpectedly small")
	}
	fmt.Printf("PASS: synthetic local MP4 created (%d bytes)\n", len(mediaBytes))

	coAdminPort, err := loopbackPort()
	if err != nil {
		return err
	}
	coTLSport, err := loopbackPort()
	if err != nil {
		return err
	}
	agentAdminPort, err := loopbackPort()
	if err != nil {
		return err
	}
	if coAdminPort == coTLSport || coAdminPort == agentAdminPort || coTLSport == agentAdminPort {
		return errors.New("ephemeral port collision; rerun the smoke")
	}
	coAdmin := loopbackAddress(coAdminPort)
	coTLS := loopbackAddress(coTLSport)
	agentAdmin := loopbackAddress(agentAdminPort)
	fmt.Printf("LOOPBACK_PORTS coordinator_admin=%s coordinator_tls=%s agent_admin=%s\n", coAdmin, coTLS, agentAdmin)
	coDir := filepath.Join(runDir, "coordinator-data")
	agentDir := filepath.Join(runDir, "agent-data")
	replayDir := filepath.Join(runDir, "replay-agent-data")
	for _, dir := range []string{coDir, agentDir, replayDir} {
		if err = os.MkdirAll(dir, 0700); err != nil {
			return err
		}
	}

	httpClient := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{Proxy: nil}}
	coArgs := []string{
		"--mode", "hybrid", "--data-dir", coDir, "--listen", coAdmin, "--web-dir", webDir,
		"--ffmpeg", ffmpeg, "--ffprobe", ffprobe, "--reserve-mib", "0", "--max-import-mib", "64",
		"--remote-tls-listen", coTLS, "--remote-cert", certPath, "--remote-key", keyPath, "--shutdown-stdin",
	}
	coordinator, err := startChild(coreExe, coArgs, filepath.Join(runDir, "coordinator.log"), nil)
	if err != nil {
		return err
	}
	defer func() { _ = stopChild(coordinator, 5*time.Second) }()
	coBase := "http://" + coAdmin
	if err = waitHealth(httpClient, coBase, coordinator, 20*time.Second); err != nil {
		return fmt.Errorf("coordinator readiness: %w", err)
	}
	if err = waitTLS(coTLS, certPath, coordinator, 10*time.Second); err != nil {
		return fmt.Errorf("coordinator TLS listener: %w", err)
	}
	fmt.Println("PASS: coordinator Core process and dedicated loopback TLS listener ready")

	var issued enrollment
	status, err := api(httpClient, http.MethodPost, coBase+"/api/v1/remote/enrollments", map[string]string{"scope": "smoke-scope"}, &issued)
	if err != nil || status != http.StatusCreated || len(issued.Code) != 43 {
		return fmt.Errorf("protected enrollment code issuance failed (status=%d): %v", status, err)
	}
	origin := "https://127.0.0.1:" + strconv.Itoa(coTLSport)
	var credentialKey string
	if runtime.GOOS == "linux" {
		credentialKey = filepath.Join(runDir, "agent-credential-key.bin")
		key := make([]byte, 32)
		if _, err = rand.Read(key); err != nil {
			return err
		}
		if err = os.WriteFile(credentialKey, key, 0600); err != nil {
			return err
		}
		clear(key)
	}

	enrollArgs := []string{"--mode", "hybrid", "--data-dir", agentDir, "--listen", agentAdmin, "--agent-origin", origin, "--agent-ca", certPath, "--agent-enroll", "--agent-label", "Local smoke agent"}
	if credentialKey != "" {
		enrollArgs = append(enrollArgs, "--credential-key-file", credentialKey)
	}
	enroller, err := startChild(coreExe, enrollArgs, filepath.Join(runDir, "agent-enrollment.log"), nil)
	if err != nil {
		return err
	}
	if _, err = io.WriteString(enroller.stdin, issued.Code+"\n"); err != nil {
		_ = stopChild(enroller, 5*time.Second)
		return fmt.Errorf("write enrollment code through stdin: %w", err)
	}
	_ = enroller.stdin.Close()
	enroller.stdin = nil
	if err = waitSuccess(enroller, 20*time.Second); err != nil {
		return fmt.Errorf("one-shot protected enrollment: %w", err)
	}
	protectedPath, err := protectedCredentialPath(agentDir, origin)
	if err != nil {
		return err
	}
	ciphertext, err := os.ReadFile(protectedPath)
	if err != nil || len(ciphertext) < 32 || bytes.Contains(ciphertext, []byte(issued.Code)) || bytes.Contains(bytes.ToLower(ciphertext), []byte(`"bearer"`)) {
		return fmt.Errorf("protected credential file missing or appears to contain plaintext: %s", protectedPath)
	}
	if runtime.GOOS == "windows" && !bytes.HasPrefix(ciphertext, []byte("VODDPAPI1\n")) {
		return errors.New("Windows agent credential file is missing the DPAPI format marker")
	}
	enrollmentLog, _ := os.ReadFile(enroller.logPath)
	if bytes.Contains(enrollmentLog, []byte(issued.Code)) {
		return errors.New("enrollment code appeared in process log")
	}
	fmt.Println("PASS: one-shot enrollment over stdin; per-origin protected credential persisted without plaintext code")

	// The coordinator consumes enrollment codes exactly once. A second isolated
	// data directory must not be able to enroll with the same code.
	replayArgs := []string{"--mode", "hybrid", "--data-dir", replayDir, "--listen", agentAdmin, "--agent-origin", origin, "--agent-ca", certPath, "--agent-enroll", "--agent-label", "Replay must fail"}
	if credentialKey != "" {
		replayArgs = append(replayArgs, "--credential-key-file", credentialKey)
	}
	replayer, err := startChild(coreExe, replayArgs, filepath.Join(runDir, "enrollment-replay.log"), nil)
	if err != nil {
		return err
	}
	_, _ = io.WriteString(replayer.stdin, issued.Code+"\n")
	_ = replayer.stdin.Close()
	replayer.stdin = nil
	if err = waitFailure(replayer, 15*time.Second); err != nil {
		return fmt.Errorf("single-use enrollment check: %w", err)
	}
	if _, err = os.Stat(filepath.Join(replayDir, filepath.Base(protectedPath))); !errors.Is(err, os.ErrNotExist) {
		return errors.New("replayed enrollment unexpectedly wrote protected credentials")
	}
	fmt.Println("PASS: consumed enrollment code rejected on a second isolated agent")

	delayFile := filepath.Join(runDir, "delay-ffprobe")
	agentEnv := map[string]string{
		"VOD_REMOTE_SMOKE_FFPROBE_MODE": "1",
		"VOD_REMOTE_SMOKE_REAL_FFPROBE": ffprobe,
		"VOD_REMOTE_SMOKE_DELAY_FILE":   delayFile,
	}
	agentArgs := []string{
		"--mode", "hybrid", "--data-dir", agentDir, "--listen", agentAdmin, "--web-dir", webDir,
		"--ffmpeg", ffmpeg, "--ffprobe", shimExe, "--reserve-mib", "0", "--max-import-mib", "64",
		"--agent-origin", origin, "--agent-ca", certPath, "--shutdown-stdin",
	}
	if credentialKey != "" {
		agentArgs = append(agentArgs, "--credential-key-file", credentialKey)
	}
	agent, err := startChild(coreExe, agentArgs, filepath.Join(runDir, "agent.log"), agentEnv)
	if err != nil {
		return err
	}
	defer func() { _ = stopChild(agent, 5*time.Second) }()
	agentBase := "http://" + agentAdmin
	if err = waitHealth(httpClient, agentBase, agent, 25*time.Second); err != nil {
		return fmt.Errorf("agent Core readiness: %w", err)
	}
	if err = waitAgentConnected(httpClient, agentBase, agent, 10*time.Second); err != nil {
		return fmt.Errorf("agent idle readiness: %w", err)
	}
	fmt.Printf("PROCESS_IDS coordinator=%d agent=%d\n", coordinator.cmd.Process.Pid, agent.cmd.Process.Pid)
	fmt.Println("PASS: separate hybrid agent Core process completed an authenticated claim over verified loopback TLS")

	asset, err := importSynthetic(httpClient, agentBase, mediaBytes)
	if err != nil {
		return fmt.Errorf("import synthetic media into agent-local library: %w", err)
	}
	if len(asset.ID) != 32 {
		return fmt.Errorf("unexpected local asset identity %q", asset.ID)
	}

	probe, status, err := enqueue(httpClient, coBase, "smoke-scope", "probe-success", asset.ID)
	if err != nil || status != http.StatusCreated {
		return fmt.Errorf("enqueue local media probe (status=%d): %v", status, err)
	}
	duplicate, status, err := enqueue(httpClient, coBase, "smoke-scope", "probe-success", asset.ID)
	if err != nil || status != http.StatusCreated || duplicate.ID != probe.ID {
		return fmt.Errorf("same-key enqueue was not idempotent (status=%d, first=%s, second=%s): %v", status, probe.ID, duplicate.ID, err)
	}
	conflict, _ := api(httpClient, http.MethodPost, coBase+"/api/v1/remote/jobs", map[string]any{
		"scope": "smoke-scope", "kind": "media_probe", "key": "probe-success",
		"payload": map[string]string{"asset_id": strings.Repeat("f", 32)},
	}, nil)
	if conflict != http.StatusConflict {
		return fmt.Errorf("same idempotency key with different payload returned HTTP %d, want 409", conflict)
	}
	probe, err = waitJob(httpClient, coBase, "smoke-scope", probe.ID, "succeeded", 25*time.Second)
	if err != nil {
		return fmt.Errorf("remote probe did not succeed: %w", err)
	}
	var result struct {
		DeviceID         string `json:"device_id"`
		ArtifactLocation string `json:"artifact_location"`
		LocalState       string `json:"local_state"`
		LocalResult      struct {
			Path            string  `json:"path"`
			DurationSeconds float64 `json:"durationSeconds"`
			Streams         []any   `json:"streams"`
		} `json:"local_result"`
	}
	if err = json.Unmarshal(probe.Result, &result); err != nil || result.DeviceID != probe.OwnerID || result.ArtifactLocation != "agent_only" || result.LocalState != "succeeded" || result.LocalResult.Path != "" || result.LocalResult.DurationSeconds < 1 || len(result.LocalResult.Streams) == 0 || bytes.Contains(probe.Result, []byte(agentDir)) {
		return fmt.Errorf("remote probe result leaked local paths or lacks verified media metadata: %s (%v)", string(probe.Result), err)
	}
	var devices []remoteDevice
	status, err = api(httpClient, http.MethodGet, coBase+"/api/v1/remote/devices?scope=smoke-scope", nil, &devices)
	if err != nil || status != http.StatusOK || len(devices) != 1 || devices[0].ID != probe.OwnerID || devices[0].Scope != "smoke-scope" || devices[0].Role != "agent" || devices[0].RevokedMS != 0 {
		return fmt.Errorf("unexpected enrolled device list: %+v (%v, HTTP %d)", devices, err, status)
	}
	var scopedJobs []remoteJob
	status, err = api(httpClient, http.MethodGet, coBase+"/api/v1/remote/jobs?scope=smoke-scope", nil, &scopedJobs)
	if err != nil || status != http.StatusOK || len(scopedJobs) != 1 || scopedJobs[0].ID != probe.ID {
		return fmt.Errorf("duplicate idempotency key created an extra job: %+v (%v)", scopedJobs, err)
	}
	fmt.Println("PASS: separate-process media probe succeeded; result contains metadata only and no agent path")
	fmt.Println("PASS: same key/payload reused one job; conflicting payload rejected; device remains scoped")

	wrongScope, status, err := enqueue(httpClient, coBase, "other-scope", "wrong-scope-probe", asset.ID)
	if err != nil || status != http.StatusCreated {
		return fmt.Errorf("enqueue wrong-scope fixture (status=%d): %v", status, err)
	}
	deadline := time.Now().Add(7 * time.Second)
	for time.Now().Before(deadline) {
		got, e := getJob(httpClient, coBase, "other-scope", wrongScope.ID)
		if e != nil {
			return e
		}
		if got.State != "queued" || got.OwnerID != "" {
			return fmt.Errorf("agent claimed job outside its scope: %+v", got)
		}
		time.Sleep(150 * time.Millisecond)
	}
	fmt.Println("PASS: smoke-scope agent did not claim a queued other-scope job")

	if err = os.WriteFile(delayFile, []byte("delay ffprobe for cancellation test"), 0600); err != nil {
		return err
	}
	cancelJob, status, err := enqueue(httpClient, coBase, "smoke-scope", "probe-cancel", asset.ID)
	if err != nil || status != http.StatusCreated {
		return fmt.Errorf("enqueue cancel fixture (status=%d): %v", status, err)
	}
	if err = waitActiveProbe(httpClient, coBase, agentBase, agent, cancelJob.ID, delayFile, 15*time.Second); err != nil {
		return fmt.Errorf("wait for active cancel fixture: %w", err)
	}
	var canceled remoteJob
	status, err = api(httpClient, http.MethodPost, coBase+"/api/v1/remote/jobs/"+cancelJob.ID+"/cancel", nil, &canceled)
	if err != nil || status != http.StatusOK || canceled.State != "needs_review" || canceled.Reason != "cancel_requested" {
		return fmt.Errorf("active remote cancel was not quarantined (status=%d, job=%+v): %v", status, canceled, err)
	}
	if err = waitAgentIdle(httpClient, agentBase, agent, 12*time.Second); err != nil {
		return fmt.Errorf("agent did not stop canceled probe: %w", err)
	}
	if _, err = os.Stat(delayFile + ".finished"); !errors.Is(err, os.ErrNotExist) {
		return errors.New("ffprobe delay helper finished after the coordinator canceled the active job")
	}
	fmt.Println("PASS: coordinator cancel interrupted the active local probe; job remained needs_review")

	_ = os.Remove(delayFile + ".started")
	_ = os.Remove(delayFile + ".finished")
	revokedJob, status, err := enqueue(httpClient, coBase, "smoke-scope", "probe-revoke", asset.ID)
	if err != nil || status != http.StatusCreated {
		return fmt.Errorf("enqueue revoke fixture (status=%d): %v", status, err)
	}
	if err = waitActiveProbe(httpClient, coBase, agentBase, agent, revokedJob.ID, delayFile, 15*time.Second); err != nil {
		return fmt.Errorf("wait for active revoke fixture: %w", err)
	}
	status, err = api(httpClient, http.MethodPost, coBase+"/api/v1/remote/devices/"+probe.OwnerID+"/revoke", nil, nil)
	if err != nil || status != http.StatusOK {
		return fmt.Errorf("device revocation failed (status=%d): %v", status, err)
	}
	if err = waitJobReason(httpClient, coBase, "smoke-scope", revokedJob.ID, "needs_review", "device_revoked", 12*time.Second); err != nil {
		return fmt.Errorf("revoked job was not quarantined: %w", err)
	}
	if err = waitAgentState(httpClient, agentBase, agent, "revoked", 12*time.Second); err != nil {
		return fmt.Errorf("agent did not observe credential revocation: %w", err)
	}
	if _, err = os.Stat(delayFile + ".finished"); !errors.Is(err, os.ErrNotExist) {
		return errors.New("ffprobe delay helper finished after the coordinator revoked the active agent")
	}
	fmt.Println("PASS: revocation stopped the active probe, invalidated the bearer and quarantined the job")

	if err = stopChild(agent, 15*time.Second); err != nil {
		return fmt.Errorf("graceful agent Core shutdown: %w", err)
	}
	if err = assertClosed(agentAdmin); err != nil {
		return fmt.Errorf("agent listener remained after shutdown: %w", err)
	}
	fmt.Println("PASS: revoked agent Core shut down cleanly and released its loopback listener")

	if err = stopChild(coordinator, 15*time.Second); err != nil {
		return fmt.Errorf("graceful coordinator Core shutdown: %w", err)
	}
	if err = assertClosed(coAdmin); err != nil {
		return fmt.Errorf("coordinator admin listener remained after shutdown: %w", err)
	}
	if err = assertClosed(coTLS); err != nil {
		return fmt.Errorf("coordinator TLS listener remained after shutdown: %w", err)
	}
	fmt.Println("PASS: coordinator Core shut down cleanly and released both loopback listeners")

	if err = assertCleanLog(coordinator.logPath, issued.Code); err != nil {
		return err
	}
	if err = assertCleanLog(agent.logPath, issued.Code); err != nil {
		return err
	}
	fmt.Println("PASS: no enrollment code in Core logs; all listeners were explicit 127.0.0.1 ephemeral ports")
	fmt.Println("RESULT=PASS")
	return nil
}

func runFFprobeShim() int {
	real := os.Getenv("VOD_REMOTE_SMOKE_REAL_FFPROBE")
	if real == "" {
		fmt.Fprintln(os.Stderr, "missing local ffprobe path")
		return 127
	}
	marker := os.Getenv("VOD_REMOTE_SMOKE_DELAY_FILE")
	if marker != "" && containsArg(os.Args[1:], "-show_streams") {
		if _, err := os.Stat(marker); err == nil {
			_ = os.WriteFile(marker+".started", []byte(strconv.Itoa(os.Getpid())), 0600)
			time.Sleep(30 * time.Second)
			_ = os.WriteFile(marker+".finished", []byte("finished"), 0600)
		}
	}
	cmd := exec.Command(real, os.Args[1:]...)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			return exit.ExitCode()
		}
		fmt.Fprintln(os.Stderr, "local ffprobe invocation failed")
		return 1
	}
	return 0
}

func containsArg(args []string, want string) bool {
	for _, arg := range args {
		if arg == want {
			return true
		}
	}
	return false
}

func repoRoot() (string, error) {
	wd, err := os.Getwd()
	if err != nil {
		return "", err
	}
	for dir := wd; ; dir = filepath.Dir(dir) {
		if fileExists(filepath.Join(dir, "go.mod")) && fileExists(filepath.Join(dir, "cmd", "vod-core", "main.go")) {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", errors.New("run this smoke from inside the vod-automation repository")
		}
	}
}

func findGo(root string) (string, error) {
	if p, err := exec.LookPath("go"); err == nil {
		return p, nil
	}
	for _, candidate := range []string{filepath.Join(root, ".tools", "go", "bin", "go.exe"), filepath.Join(root, ".tools", "go", "bin", "go")} {
		if fileExists(candidate) {
			return candidate, nil
		}
	}
	return "", errors.New("Go toolchain not found on PATH or under .tools/go/bin")
}

func executableName(name string) string {
	if runtime.GOOS == "windows" {
		return name + ".exe"
	}
	return name
}

func runCaptured(dir, exe string, args []string, extraEnv map[string]string) error {
	cmd := exec.Command(exe, args...)
	cmd.Dir = dir
	cmd.Env = environment(extraEnv)
	var output bytes.Buffer
	cmd.Stdout, cmd.Stderr = &output, &output
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s %s: %w: %s", filepath.Base(exe), strings.Join(args, " "), err, tail(output.String(), 1800))
	}
	return nil
}

func environment(extra map[string]string) []string {
	env := os.Environ()
	for key, value := range extra {
		env = append(env, key+"="+value)
	}
	return env
}

func writeLoopbackCertificate(certPath, keyPath string) error {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 120))
	if err != nil {
		return err
	}
	now := time.Now()
	template := x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: "VOD local remote smoke"},
		NotBefore:             now.Add(-time.Minute),
		NotAfter:              now.Add(2 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
		DNSNames:              []string{"localhost"},
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, &template, &template, &key.PublicKey, key)
	if err != nil {
		return err
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return err
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
	if err = os.WriteFile(certPath, certPEM, 0600); err != nil {
		return err
	}
	if err = os.WriteFile(keyPath, keyPEM, 0600); err != nil {
		return err
	}
	return nil
}

func loopbackPort() (int, error) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer listener.Close()
	return listener.Addr().(*net.TCPAddr).Port, nil
}

func loopbackAddress(port int) string { return net.JoinHostPort("127.0.0.1", strconv.Itoa(port)) }

func startChild(exe string, args []string, logPath string, extraEnv map[string]string) (*child, error) {
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600)
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(exe, args...)
	cmd.Env = environment(extraEnv)
	cmd.Stdout, cmd.Stderr = logFile, logFile
	stdin, err := cmd.StdinPipe()
	if err != nil {
		_ = logFile.Close()
		return nil, err
	}
	if err = cmd.Start(); err != nil {
		_ = stdin.Close()
		_ = logFile.Close()
		return nil, fmt.Errorf("start %s: %w", filepath.Base(exe), err)
	}
	_ = logFile.Close()
	p := &child{cmd: cmd, stdin: stdin, logPath: logPath, done: make(chan error, 1)}
	go func() { p.done <- cmd.Wait() }()
	return p, nil
}

func (p *child) poll() (bool, error) {
	if p.waited {
		return true, p.waitErr
	}
	select {
	case err := <-p.done:
		p.waited, p.waitErr = true, err
		return true, err
	default:
		return false, nil
	}
}

func (p *child) wait(timeout time.Duration) (bool, error) {
	if done, err := p.poll(); done {
		return true, err
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case err := <-p.done:
		p.waited, p.waitErr = true, err
		return true, err
	case <-timer.C:
		return false, nil
	}
}

func stopChild(p *child, timeout time.Duration) error {
	if p == nil {
		return nil
	}
	if p.stdin != nil {
		_ = p.stdin.Close()
		p.stdin = nil
	}
	done, err := p.wait(timeout)
	if !done {
		_ = p.cmd.Process.Kill()
		_, _ = p.wait(5 * time.Second)
		return fmt.Errorf("process %d did not stop gracefully; owned process was terminated for cleanup", p.cmd.Process.Pid)
	}
	if err != nil {
		return fmt.Errorf("process %d exited with %v; log=%s: %s", p.cmd.Process.Pid, err, p.logPath, readTail(p.logPath, 1600))
	}
	return nil
}

func waitSuccess(p *child, timeout time.Duration) error {
	done, err := p.wait(timeout)
	if !done {
		return fmt.Errorf("process did not exit within %s; log=%s", timeout, p.logPath)
	}
	if err != nil {
		return fmt.Errorf("process exited with %v; log=%s: %s", err, p.logPath, readTail(p.logPath, 1600))
	}
	return nil
}

func waitFailure(p *child, timeout time.Duration) error {
	done, err := p.wait(timeout)
	if !done {
		return fmt.Errorf("replayed enrollment process did not exit within %s", timeout)
	}
	if err == nil {
		return errors.New("replayed enrollment unexpectedly succeeded")
	}
	if !strings.Contains(readTail(p.logPath, 2000), "invalid or revoked credential") {
		return fmt.Errorf("replayed enrollment failed for an unexpected reason: %s", readTail(p.logPath, 1600))
	}
	return nil
}

func waitHealth(client *http.Client, base string, p *child, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if done, err := p.poll(); done {
			return fmt.Errorf("Core exited before readiness (%v): %s", err, readTail(p.logPath, 1600))
		}
		var body struct {
			Status string `json:"status"`
		}
		status, err := api(client, http.MethodGet, base+"/api/v1/health", nil, &body)
		if err == nil && status == http.StatusOK && body.Status == "ok" {
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return fmt.Errorf("health endpoint did not become ready; log=%s: %s", p.logPath, readTail(p.logPath, 1600))
}

func waitTLS(address, certPath string, p *child, timeout time.Duration) error {
	certPEM, err := os.ReadFile(certPath)
	if err != nil {
		return err
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(certPEM) {
		return errors.New("could not load the smoke CA certificate")
	}
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if done, err := p.poll(); done {
			return fmt.Errorf("Core exited before TLS port opened (%v)", err)
		}
		dialer := &net.Dialer{Timeout: 500 * time.Millisecond}
		conn, err := tls.DialWithDialer(dialer, "tcp", address, &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots})
		if err == nil {
			_ = conn.Close()
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return errors.New("loopback listener did not open")
}

func api(client *http.Client, method, target string, input, output any) (int, error) {
	var body io.Reader
	if input != nil {
		b, err := json.Marshal(input)
		if err != nil {
			return 0, err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, target, body)
	if err != nil {
		return 0, err
	}
	if input != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20+1))
	if err != nil || len(b) > 2<<20 {
		return resp.StatusCode, errors.New("invalid local Core response size")
	}
	if output != nil && len(b) > 0 && resp.StatusCode >= 200 && resp.StatusCode < 300 {
		if err = json.Unmarshal(b, output); err != nil {
			return resp.StatusCode, fmt.Errorf("decode local Core response: %w", err)
		}
	}
	return resp.StatusCode, nil
}

func importSynthetic(client *http.Client, base string, media []byte) (importedAsset, error) {
	var out importedAsset
	req, err := http.NewRequest(http.MethodPost, base+"/api/v1/assets", bytes.NewReader(media))
	if err != nil {
		return out, err
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("X-Filename", "synthetic.mp4")
	resp, err := client.Do(req)
	if err != nil {
		return out, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil || resp.StatusCode != http.StatusCreated {
		return out, fmt.Errorf("asset import HTTP %d: %s", resp.StatusCode, tail(string(b), 800))
	}
	if err = json.Unmarshal(b, &out); err != nil {
		return out, err
	}
	return out, nil
}

func enqueue(client *http.Client, base, scope, key, assetID string) (remoteJob, int, error) {
	var out remoteJob
	status, err := api(client, http.MethodPost, base+"/api/v1/remote/jobs", map[string]any{
		"scope": scope, "kind": "media_probe", "key": key, "payload": map[string]string{"asset_id": assetID},
	}, &out)
	return out, status, err
}

func getJob(client *http.Client, base, scope, id string) (remoteJob, error) {
	var items []remoteJob
	status, err := api(client, http.MethodGet, base+"/api/v1/remote/jobs?scope="+scope, nil, &items)
	if err != nil || status != http.StatusOK {
		return remoteJob{}, fmt.Errorf("list remote jobs HTTP %d: %w", status, err)
	}
	for _, item := range items {
		if item.ID == id {
			return item, nil
		}
	}
	return remoteJob{}, errors.New("remote job not found in scoped list")
}

func getAgent(client *http.Client, base string) (agentStatus, error) {
	var statusBody agentStatus
	status, err := api(client, http.MethodGet, base+"/api/v1/remote/agent", nil, &statusBody)
	if err != nil || status != http.StatusOK {
		return agentStatus{}, fmt.Errorf("agent status HTTP %d: %w", status, err)
	}
	return statusBody, nil
}

func waitJob(client *http.Client, base, scope, id, state string, timeout time.Duration) (remoteJob, error) {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		job, err := getJob(client, base, scope, id)
		if err != nil {
			return job, err
		}
		if job.State == state {
			return job, nil
		}
		if job.State == "failed" || job.State == "succeeded" || job.State == "needs_review" {
			return job, fmt.Errorf("job reached %s (reason=%s), expected %s", job.State, job.Reason, state)
		}
		time.Sleep(100 * time.Millisecond)
	}
	return remoteJob{}, fmt.Errorf("job did not reach %s within %s", state, timeout)
}

func waitJobReason(client *http.Client, base, scope, id, state, reason string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		job, err := getJob(client, base, scope, id)
		if err != nil {
			return err
		}
		if job.State == state && job.Reason == reason {
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	job, _ := getJob(client, base, scope, id)
	return fmt.Errorf("job state/reason did not become %s/%s: %+v", state, reason, job)
}

func waitAgentState(client *http.Client, base string, p *child, state string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if done, err := p.poll(); done {
			return fmt.Errorf("agent Core exited while waiting for state %s (%v)", state, err)
		}
		got, err := getAgent(client, base)
		if err == nil && got.State == state {
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	got, _ := getAgent(client, base)
	return fmt.Errorf("agent state did not become %s; current=%+v", state, got)
}

func waitAgentConnected(client *http.Client, base string, p *child, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if done, err := p.poll(); done {
			return fmt.Errorf("agent Core exited before its first authenticated claim (%v)", err)
		}
		got, err := getAgent(client, base)
		if err == nil && got.State == "idle" && got.LastContactMS > 0 {
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	got, _ := getAgent(client, base)
	return fmt.Errorf("agent did not complete an authenticated idle claim: %+v", got)
}

func waitAgentIdle(client *http.Client, base string, p *child, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if done, err := p.poll(); done {
			return fmt.Errorf("agent Core exited after cancellation (%v)", err)
		}
		got, err := getAgent(client, base)
		if err == nil && got.State == "idle" && got.JobID == "" {
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	got, _ := getAgent(client, base)
	return fmt.Errorf("agent did not return idle after cancellation: %+v", got)
}

func waitActiveProbe(client *http.Client, coBase, agentBase string, p *child, jobID, delayFile string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if done, err := p.poll(); done {
			return fmt.Errorf("agent Core exited before probe became active (%v)", err)
		}
		job, err := getJob(client, coBase, "smoke-scope", jobID)
		if err != nil {
			return err
		}
		status, err := getAgent(client, agentBase)
		if err == nil && job.State == "leased" && status.State == "working" && status.JobID == jobID && fileExists(delayFile+".started") {
			return nil
		}
		if job.State == "needs_review" || job.State == "failed" {
			return fmt.Errorf("probe became terminal before cancellation/revocation: %+v", job)
		}
		time.Sleep(100 * time.Millisecond)
	}
	job, _ := getJob(client, coBase, "smoke-scope", jobID)
	status, _ := getAgent(client, agentBase)
	return fmt.Errorf("probe did not become actively leased in time; job=%+v agent=%+v started=%v", job, status, fileExists(delayFile+".started"))
}

func protectedCredentialPath(root, origin string) (string, error) {
	hash := sha256.Sum256([]byte(origin))
	ext := ".dpapi"
	if runtime.GOOS == "linux" {
		ext = ".aesgcm"
	} else if runtime.GOOS != "windows" {
		return "", fmt.Errorf("protected credential backend is unsupported on %s", runtime.GOOS)
	}
	return filepath.Join(root, "agent-"+hex.EncodeToString(hash[:16])+ext), nil
}

func assertClosed(address string) error {
	conn, err := net.DialTimeout("tcp", address, 250*time.Millisecond)
	if err == nil {
		_ = conn.Close()
		return errors.New("TCP connection still succeeds")
	}
	return nil
}

func assertCleanLog(path, secret string) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if bytes.Contains(b, []byte(secret)) {
		return fmt.Errorf("enrollment code appeared in %s", path)
	}
	return nil
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func readTail(path string, limit int) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return "<log unavailable>"
	}
	return tail(string(b), limit)
}

func tail(value string, limit int) string {
	if len(value) > limit {
		return value[len(value)-limit:]
	}
	return value
}
