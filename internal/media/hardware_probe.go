package media

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/childproc"
)

// HardwareEncoder is a candidate, not an encoder selected for an export.
type HardwareEncoder string

const (
	EncoderNVENC HardwareEncoder = "h264_nvenc"
	EncoderQSV   HardwareEncoder = "h264_qsv"
	EncoderAMF   HardwareEncoder = "h264_amf"
	EncoderVAAPI HardwareEncoder = "h264_vaapi"
)

const (
	hardwareProbeTimeout = 10 * time.Second
	hardwareProbeBytes   = 1 << 20
	hardwareProbeJSON    = 16 << 10
	hardwareProbeLogs    = 8 << 10
	hardwareProbeWidth   = 320
	hardwareProbeHeight  = 192
	hardwareProbeFPS     = 60
	hardwareProbeFrames  = 12
)

type HardwareProbeState string

const (
	HardwareProbeUnknown        HardwareProbeState = "unknown"
	HardwareProbeUnavailable    HardwareProbeState = "unavailable"
	HardwareProbeSampleVerified HardwareProbeState = "sample_verified"
)

// HardwareProbeResult contains only fixed, non-sensitive reason codes. A
// sample_verified result applies to this tiny H.264 fixture and current
// runtime only; it is not a quality, driver, or export capability guarantee.
type HardwareProbeResult struct {
	Encoder HardwareEncoder    `json:"encoder,omitempty"`
	State   HardwareProbeState `json:"state"`
	Reason  string             `json:"reason"`
}

type HardwareProbeTool string

const (
	HardwareProbeFFmpeg  HardwareProbeTool = "ffmpeg"
	HardwareProbeFFprobe HardwareProbeTool = "ffprobe"
)

// ErrHardwareProbeProcessExit denotes an observed nonzero child exit, not
// a missing executable, containment error, or transport failure.
var ErrHardwareProbeProcessExit = errors.New("hardware probe child exited unsuccessfully")

// HardwareProbeRunner must run synchronously, honor context cancellation,
// terminate/reap the child before returning, and write to the provided
// bounded streams. The tool is a symbolic identifier for trusted local tools;
// the function must not run a shell or interpret args as a command string.
type HardwareProbeRunner func(ctx context.Context, tool HardwareProbeTool, args []string, stdin io.Reader, stdout, stderr io.Writer) error

// ProbeHardwareEncoder is an explicit, opt-in probe for one fixed candidate.
// It performs no listing-based inference, automatic selection, or fallback
// render. It has no file, URL, device, or arbitrary argument inputs.
func ProbeHardwareEncoder(ctx context.Context, candidate HardwareEncoder, run HardwareProbeRunner) HardwareProbeResult {
	return probeHardwareEncoder(ctx, candidate, runtime.GOOS, hardwareProbeTimeout, run)
}

// ProbeHardwareEncoder invokes the same probe using Service's resolved local
// tools and process slots. No caller invokes this during startup or export.
func (s *Service) ProbeHardwareEncoder(ctx context.Context, candidate HardwareEncoder) HardwareProbeResult {
	return ProbeHardwareEncoder(ctx, candidate, s.runHardwareProbe)
}

func probeHardwareEncoder(parent context.Context, candidate HardwareEncoder, goos string, timeout time.Duration, run HardwareProbeRunner) HardwareProbeResult {
	result := HardwareProbeResult{State: HardwareProbeUnknown, Reason: "invalid_candidate"}
	if !knownHardwareEncoder(candidate) {
		// Never echo a caller-controlled string into diagnostics or API output.
		return result
	}
	result.Encoder = candidate
	finish := func(state HardwareProbeState, reason string) HardwareProbeResult {
		result.State, result.Reason = state, reason
		return result
	}
	if parent.Err() != nil {
		return finish(HardwareProbeUnknown, hardwareProbeContextReason(parent))
	}
	if !hardwareProbePlatform(candidate, goos) {
		return finish(HardwareProbeUnknown, "platform_not_probed")
	}
	if run == nil {
		return finish(HardwareProbeUnknown, "runner_unavailable")
	}
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()

	encoded := boundedBuffer{limit: hardwareProbeBytes}
	encodeLog := boundedBuffer{limit: hardwareProbeLogs}
	err := run(ctx, HardwareProbeFFmpeg, hardwareEncodeArgs(candidate), nil, &encoded, &encodeLog)
	if ctx.Err() != nil {
		return finish(HardwareProbeUnknown, hardwareProbeContextReason(ctx))
	}
	if encoded.truncated || encodeLog.truncated {
		return finish(HardwareProbeUnknown, "encode_output_limit")
	}
	if errors.Is(err, ErrHardwareProbeProcessExit) {
		return finish(HardwareProbeUnavailable, "encode_failed")
	}
	if err != nil {
		return finish(HardwareProbeUnknown, "encode_runner_failed")
	}
	if len(encodeLog.data) != 0 {
		return finish(HardwareProbeUnavailable, "encode_reported_error")
	}
	if len(encoded.data) == 0 {
		return finish(HardwareProbeUnavailable, "empty_sample")
	}

	verified := boundedBuffer{limit: hardwareProbeJSON}
	probeLog := boundedBuffer{limit: hardwareProbeLogs}
	err = run(ctx, HardwareProbeFFprobe, hardwareVerifyArgs(), bytes.NewReader(encoded.data), &verified, &probeLog)
	if ctx.Err() != nil {
		return finish(HardwareProbeUnknown, hardwareProbeContextReason(ctx))
	}
	if verified.truncated || probeLog.truncated {
		return finish(HardwareProbeUnknown, "probe_output_limit")
	}
	if err != nil {
		// A broken decoder or probe tool cannot prove an encoder unavailable.
		return finish(HardwareProbeUnknown, "probe_failed")
	}
	if len(probeLog.data) != 0 {
		return finish(HardwareProbeUnavailable, "decode_reported_error")
	}
	valid, parsed := hardwareSampleMatches(verified.data)
	if !parsed {
		return finish(HardwareProbeUnknown, "invalid_probe_response")
	}
	if !valid {
		return finish(HardwareProbeUnavailable, "sample_mismatch")
	}
	if ctx.Err() != nil {
		return finish(HardwareProbeUnknown, hardwareProbeContextReason(ctx))
	}
	return finish(HardwareProbeSampleVerified, "decoded_sample_matches")
}

func hardwareProbeContextReason(ctx context.Context) string {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return "timeout"
	}
	return "cancelled"
}

func knownHardwareEncoder(candidate HardwareEncoder) bool {
	switch candidate {
	case EncoderNVENC, EncoderQSV, EncoderAMF, EncoderVAAPI:
		return true
	default:
		return false
	}
}

func hardwareProbePlatform(candidate HardwareEncoder, goos string) bool {
	switch candidate {
	case EncoderNVENC, EncoderQSV:
		return goos == "windows" || goos == "linux"
	case EncoderAMF:
		return goos == "windows"
	case EncoderVAAPI:
		return goos == "linux"
	default:
		return false
	}
}

func hardwareEncodeArgs(candidate HardwareEncoder) []string {
	// No configurable flags, source files, destination paths, or device IDs.
	// Use an in-memory fragmented MP4 so ffprobe can read a finite pipe.
	args := []string{"-hide_banner", "-nostdin", "-loglevel", "error", "-xerror", "-filter_threads", "1"}
	if candidate == EncoderVAAPI {
		// One fixed conventional Linux render node, not a device scan.
		args = append(args, "-vaapi_device", "/dev/dri/renderD128")
	}
	args = append(args, "-protocol_whitelist", "pipe", "-f", "lavfi", "-i", "testsrc2=size=320x192:rate=60:duration=0.2",
		"-map", "0:v:0", "-an", "-sn", "-dn", "-frames:v", strconv.Itoa(hardwareProbeFrames))
	if candidate == EncoderVAAPI {
		args = append(args, "-vf", "format=nv12,hwupload")
	} else {
		args = append(args, "-pix_fmt", "nv12")
	}
	return append(args, "-c:v", string(candidate), "-threads:v", "1", "-bf", "0", "-g", "12", "-b:v", "1M",
		"-fs", strconv.Itoa(hardwareProbeBytes), "-movflags", "+frag_keyframe+empty_moov+default_base_moof",
		"-f", "mp4", "pipe:1")
}

func hardwareVerifyArgs() []string {
	return []string{"-v", "error", "-protocol_whitelist", "pipe", "-format_whitelist", "mov", "-f", "mov",
		"-err_detect", "explode", "-threads", "1", "-count_frames", "-show_error",
		"-show_entries", "stream=codec_name,codec_type,width,height,pix_fmt,r_frame_rate,avg_frame_rate,nb_read_frames",
		"-of", "json", "-i", "pipe:0"}
}

// Both nominal and average reported rates must be exactly 60/1 (equivalent
// rational forms accepted). A decoded frame count is required; container
// header frame counts alone are insufficient.
func hardwareSampleMatches(data []byte) (matches, parsed bool) {
	var raw struct {
		Error   json.RawMessage `json:"error"`
		Streams []struct {
			Codec   string `json:"codec_name"`
			Type    string `json:"codec_type"`
			Width   int    `json:"width"`
			Height  int    `json:"height"`
			Pixel   string `json:"pix_fmt"`
			Rate    string `json:"r_frame_rate"`
			Average string `json:"avg_frame_rate"`
			Frames  string `json:"nb_read_frames"`
		} `json:"streams"`
	}
	if json.Unmarshal(data, &raw) != nil || raw.Streams == nil {
		return false, false
	}
	if len(raw.Error) != 0 || len(raw.Streams) != 1 {
		return false, true
	}
	s := raw.Streams[0]
	return s.Codec == "h264" && s.Type == "video" &&
		s.Width == hardwareProbeWidth && s.Height == hardwareProbeHeight &&
		s.Pixel == "yuv420p" && hardwareRateMatches(s.Rate) && hardwareRateMatches(s.Average) &&
		s.Frames == strconv.Itoa(hardwareProbeFrames), true
}

func hardwareRateMatches(rate string) bool {
	n, d, ok := strings.Cut(rate, "/")
	if !ok {
		return false
	}
	num, errN := strconv.ParseUint(n, 10, 64)
	den, errD := strconv.ParseUint(d, 10, 64)
	return errN == nil && errD == nil && den != 0 && num/den == hardwareProbeFPS && num%den == 0
}

func (s *Service) runHardwareProbe(ctx context.Context, tool HardwareProbeTool, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	var binary string
	switch tool {
	case HardwareProbeFFmpeg:
		binary = s.ffmpeg
	case HardwareProbeFFprobe:
		binary = s.ffprobe
	default:
		return errors.New("invalid hardware probe tool")
	}
	if binary == "" || s.slots == nil {
		return errors.New("hardware probe service unavailable")
	}
	select {
	case s.slots <- struct{}{}:
		defer func() { <-s.slots }()
	case <-ctx.Done():
		return ctx.Err()
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	cmd := exec.CommandContext(ctx, binary, args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, stderr
	cmd.WaitDelay = time.Second
	err := childproc.Run(cmd)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	// Only an ordinary child exit qualifies. A joined Windows containment
	// error can contain an ExitError too and must remain unknown.
	if _, ok := err.(*exec.ExitError); ok {
		return ErrHardwareProbeProcessExit
	}
	return err
}
