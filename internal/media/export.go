package media

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

type Mode string

const (
	ModeAuto    Mode = "auto"
	ModeCopy    Mode = "copy"
	ModeEncode  Mode = "encode"
	maxSegments      = 32
)

// Segment uses the input's media timeline. End=0 means until EOF.
type Segment struct {
	Input string        `json:"input"`
	Start time.Duration `json:"startNs"`
	End   time.Duration `json:"endNs"`
}

// ExportSourcePin is an internal receipt from a trusted caller that has
// already read and verified the exact source bytes. The Service always
// independently checks the digest again before publication.
type ExportSourcePin struct {
	SHA256 string
	Bytes  int64
}

var (
	ErrExportSourceChanged     = errors.New("export source identity or digest changed")
	ErrExportCleanup           = errors.New("export staging cleanup uncertain")
	ErrExportDestinationExists = errors.New("export destination already exists")
	ErrCopyConcatUnsafe        = errors.New("stream-copy concatenation cannot be verified safely")
)

type ExportRequest struct {
	Segments []Segment `json:"segments"`
	Output   string    `json:"output"`
	Mode     Mode      `json:"mode"`
	// HardwareEncoder is an optional fixed candidate for explicit encode mode.
	// An empty value retains the existing software path; no cached or caller
	// supplied probe result authorizes hardware.
	HardwareEncoder HardwareEncoder `json:"hardwareEncoder,omitempty"`
	// MaxOutputBytes is an optional per-export ceiling. FFmpeg has buffered
	// writes, so this is not a filesystem quota; over-limit output is rejected.
	MaxOutputBytes int64 `json:"maxOutputBytes,omitempty"`
	// Progress receives best-effort, nonblocking updates. The receiver owns
	// the channel and must not close it until Export returns.
	Progress chan<- Progress `json:"-"`
	// Overlay writes trusted, generated ASS. The callback is internal only;
	// no user-controlled filter graph or filesystem path is accepted.
	Overlay func(context.Context, io.Writer) error `json:"-"`
	// Threads is a per-codec/filter concurrency limit; zero uses the conservative default.
	Threads int `json:"-"`
	// VerifiedSources, if supplied, is aligned with Segments and contains
	// actual pre-render SHA-256 receipts. It is never accepted over JSON.
	VerifiedSources []ExportSourcePin `json:"-"`
	// CheckEffect is an optional trusted caller fence for resources/lease.
	// It is called before the render, before a CPU retry, and immediately
	// before no-replace publication; it cannot authorize unsafe fallback.
	CheckEffect func(context.Context) error `json:"-"`
}

type Report struct {
	Mode                    Mode                 `json:"mode"`
	Reason                  string               `json:"reason"`
	AudioMode               Mode                 `json:"audioMode,omitempty"`
	AudioVideoTiming        *AVTiming            `json:"audioVideoTiming,omitempty"`
	OutputSHA256            string               `json:"outputSha256,omitempty"`
	Reencoded               bool                 `json:"reencoded"`
	Threads                 int                  `json:"threads,omitempty"`
	ExpectedDurationSeconds float64              `json:"expectedDurationSeconds,omitempty"`
	Inputs                  []MediaInfo          `json:"inputs"`
	Output                  MediaInfo            `json:"output"`
	Warnings                []string             `json:"warnings,omitempty"`
	RequestedEncoder        string               `json:"requestedEncoder,omitempty"`
	UsedEncoder             string               `json:"usedEncoder,omitempty"`
	EncoderParameters       []string             `json:"encoderParameters,omitempty"`
	HardwareProbe           *HardwareProbeResult `json:"hardwareProbe,omitempty"`
	FallbackReason          string               `json:"fallbackReason,omitempty"`
	FallbackDetail          string               `json:"-"`
	Quality                 *QualityReport       `json:"quality,omitempty"`
}

// ValidateExportEncoder is shared with the job boundary. Hardware selection
// must not silently turn a stream-copy request into a lossy encode.
func ValidateExportEncoder(mode Mode, candidate HardwareEncoder) error {
	if candidate == "" {
		return nil
	}
	if mode != ModeEncode || !knownHardwareEncoder(candidate) {
		return errors.New("hardware encoder requires explicit encode mode and an allowlisted candidate")
	}
	return nil
}

// Remux copies every input stream without re-encoding.
func (s *Service) Remux(ctx context.Context, input, output string) (Report, error) {
	return s.Export(ctx, ExportRequest{Segments: []Segment{{Input: input}}, Output: output, Mode: ModeCopy})
}

// Trim exports a selected interval. Auto selects software encoding for
// frame-accurate cuts; explicit copy can only seek to codec keyframes.
func (s *Service) Trim(ctx context.Context, input, output string, start, end time.Duration, mode Mode) (Report, error) {
	return s.Export(ctx, ExportRequest{Segments: []Segment{{Input: input, Start: start, End: end}}, Output: output, Mode: mode})
}

// Concat exports inputs in the specified order. Stream copy requires matching
// stream parameters and independently verified packet joins. Auto may choose
// a reported encode plan before rendering for a measured AAC seam overlap.
func (s *Service) Concat(ctx context.Context, inputs []string, output string, mode Mode) (Report, error) {
	segments := make([]Segment, len(inputs))
	for i, p := range inputs {
		segments[i] = Segment{Input: p}
	}
	return s.Export(ctx, ExportRequest{Segments: segments, Output: output, Mode: mode})
}

func outputPath(path string) (string, error) {
	if strings.TrimSpace(path) == "" || strings.ContainsAny(path, "\x00\r\n") {
		return "", errors.New("invalid output path")
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	if muxerForOutput(abs) == "" {
		return "", errors.New("unsupported output extension; choose a supported single-file video container")
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(abs))
	if err != nil {
		return "", fmt.Errorf("resolve output directory: %w", err)
	}
	st, err := os.Stat(parent)
	if err != nil {
		return "", err
	}
	if !st.IsDir() {
		return "", errors.New("output parent is not a directory")
	}
	target := filepath.Join(parent, filepath.Base(abs))
	_, err = os.Lstat(target)
	if err == nil {
		return "", ErrExportDestinationExists
	}
	if !os.IsNotExist(err) {
		return "", err
	}
	return target, nil
}

// Do not permit playlist, image-sequence or multi-file output muxers: only a
// single verified file is published from the temporary directory.
func muxerForOutput(path string) string {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".mp4", ".m4v":
		return "mp4"
	case ".mkv":
		return "matroska"
	case ".mov":
		return "mov"
	case ".webm":
		return "webm"
	case ".avi":
		return "avi"
	case ".ts", ".m2ts":
		return "mpegts"
	case ".flv":
		return "flv"
	default:
		return ""
	}
}

func appendOutput(args []string, path string) []string {
	return append(args, "-f", muxerForOutput(path), path)
}

func fullSegment(seg Segment) bool { return seg.Start == 0 && seg.End == 0 }

func validateSegment(seg Segment, info MediaInfo) error {
	if seg.Start < 0 || seg.End < 0 || (seg.End != 0 && seg.End <= seg.Start) {
		return errors.New("segment start/end must define a positive interval")
	}
	if info.DurationSeconds > 0 {
		if seg.Start.Seconds() >= info.DurationSeconds {
			return errors.New("segment starts at or beyond input duration")
		}
		// Container durations can be rounded; tolerate at most 50 ms.
		if seg.End != 0 && seg.End.Seconds() > info.DurationSeconds+0.05 {
			return errors.New("segment end exceeds input duration")
		}
	}
	return nil
}

func seconds(d time.Duration) string { return strconv.FormatFloat(d.Seconds(), 'f', 9, 64) }

func expectedDuration(segments []Segment, infos []MediaInfo) float64 {
	var total float64
	for i, seg := range segments {
		if seg.End != 0 {
			total += (seg.End - seg.Start).Seconds()
			continue
		}
		if infos[i].DurationSeconds == 0 {
			return 0
		}
		total += infos[i].DurationSeconds - seg.Start.Seconds()
	}
	return total
}

func copyCompatible(a, b MediaInfo) bool {
	if len(a.Streams) != len(b.Streams) {
		return false
	}
	for i, x := range a.Streams {
		y := b.Streams[i]
		if x.Index != y.Index || x.Type != y.Type || x.Codec != y.Codec || x.Profile != y.Profile ||
			x.Width != y.Width || x.Height != y.Height || x.PixelFormat != y.PixelFormat ||
			!exportEqualRatio(x.SampleAspectRatio, y.SampleAspectRatio) || !exportEqualRatio(x.TimeBase, y.TimeBase) ||
			x.RotationDegrees != y.RotationDegrees || x.ColorTransfer != y.ColorTransfer ||
			x.ColorRange != y.ColorRange || x.ColorSpace != y.ColorSpace || x.ColorPrimaries != y.ColorPrimaries ||
			x.SampleRate != y.SampleRate || x.Channels != y.Channels || x.ChannelLayout != y.ChannelLayout ||
			x.ExtradataHash != y.ExtradataHash || x.AttachedPicture != y.AttachedPicture {
			return false
		}
	}
	return true
}

func exportMode(req ExportRequest, infos []MediaInfo) (Mode, string) {
	if req.Overlay != nil {
		return ModeEncode, "chat_overlay"
	}
	if req.Mode == ModeEncode {
		return ModeEncode, "explicit_encode"
	}
	for _, segment := range req.Segments {
		if !fullSegment(segment) {
			if req.Mode == ModeCopy {
				return ModeCopy, "keyframe_copy"
			}
			return ModeEncode, "frame_accurate_trim"
		}
	}
	if len(infos) == 1 {
		return ModeCopy, "stream_copy"
	}
	if req.Mode != ModeCopy {
		for _, info := range infos[1:] {
			if !copyCompatible(infos[0], info) {
				return ModeEncode, "incompatible_streams"
			}
		}
	}
	return ModeCopy, "compatible_concat"
}

// A full-video overlay leaves the original audio timeline intact. Only
// select passthrough when every audio codec is supported by the target.
func overlayCopyAudio(info MediaInfo, target string) bool {
	muxer := muxerForOutput(target)
	hasAudio := false
	for _, stream := range info.Streams {
		if stream.Type != "audio" {
			continue
		}
		hasAudio = true
		if muxer == "matroska" {
			continue
		}
		if muxer != "mp4" && muxer != "mov" || stream.Codec != "aac" && stream.Codec != "mp3" &&
			stream.Codec != "ac3" && stream.Codec != "eac3" && stream.Codec != "alac" {
			return false
		}
	}
	return hasAudio
}

// concatFileLine quotes according to FFmpeg's concat file grammar, not shell
// rules. Newlines are rejected before this point.
func concatFileLine(path string) string {
	return "file '" + strings.ReplaceAll(filepath.ToSlash(path), "'", "'\\''") + "'\n"
}

func (s *Service) copyExport(ctx context.Context, req ExportRequest, infos []MediaInfo, temp, work string, report *Report, proof *copyConcatEvidence) error {
	segments := req.Segments
	opts := outputOptions{path: temp, limit: req.MaxOutputBytes, progress: req.Progress, expected: report.ExpectedDurationSeconds}
	if len(segments) == 1 {
		seg := segments[0]
		args := append([]string{"-xerror"}, inputRestrictions()...)
		if seg.Start > 0 {
			args = append(args, "-ss", seconds(seg.Start))
		}
		args = append(args, "-i", infos[0].Path)
		if seg.End != 0 {
			args = append(args, "-t", seconds(seg.End-seg.Start))
		}
		args = append(args, "-map", "0", "-c", "copy")
		if !fullSegment(seg) {
			args = append(args, "-avoid_negative_ts", "make_zero")
			report.Warnings = append(report.Warnings, "Stream-copy cuts depend on keyframes and packet timestamps; exact trim boundaries are not guaranteed.")
		}
		return s.ffmpegRun(ctx, opts, appendOutput(args, temp)...)
	}
	if proof == nil || len(proof.durations) != len(segments) {
		return ErrCopyConcatUnsafe
	}
	var manifest strings.Builder
	manifest.WriteString("ffconcat version 1.0\n")
	for i, seg := range segments {
		if !fullSegment(seg) {
			return errors.New("copy concatenation only supports full inputs; use encode mode for trimmed segments")
		}
		if !copyCompatible(infos[0], infos[i]) {
			return fmt.Errorf("input %d has incompatible streams for copy concatenation; use encode mode", i+1)
		}
		manifest.WriteString(concatFileLine(infos[i].Path))
		// Pin the exact microsecond duration used to verify every seam; never
		// extend a segment to conceal overlapping compressed audio packets.
		manifest.WriteString("duration " + strconv.FormatFloat(proof.durations[i], 'f', 6, 64) + "\n")
		// Each nested file has its own restrictions: a source replaced after
		// probing must not become another playlist or network input.
		manifest.WriteString("option format_whitelist " + inputFormats + "\n")
		manifest.WriteString("option protocol_whitelist file\n")
	}
	path := filepath.Join(work, "segments.ffconcat")
	if err := os.WriteFile(path, []byte(manifest.String()), 0600); err != nil {
		return err
	}
	// Identical codec headers are required above. Disable automatic H.264
	// bitstream conversion so the ordered source payloads remain comparable.
	return s.ffmpegRun(ctx, opts, appendOutput([]string{"-xerror", "-f", "concat", "-safe", "0", "-auto_convert", "0", "-protocol_whitelist", "file", "-format_whitelist", "concat," + inputFormats, "-i", path, "-map", "0", "-c", "copy"}, temp)...)
}

// Some decoders expose the last AAC block including its trailing padding.
// The concat filter starts the next segment at the longest decoded track.
// Bound the tail only for a complete, zero-origin track whose declared end
// is corroborated by both the video and the container. Preserve real offsets.
func concatAudioRange(base string, seg Segment, info MediaInfo, video, audio Stream) string {
	if !fullSegment(seg) || audio.Codec != "aac" || audio.SampleRate <= 0 ||
		audio.StartSeconds == nil || video.StartSeconds == nil || *audio.StartSeconds != 0 || *video.StartSeconds != 0 ||
		!qualityFinite(audio.DurationSeconds) || audio.DurationSeconds <= 0 ||
		audio.DurationSeconds != video.DurationSeconds || audio.DurationSeconds != info.DurationSeconds {
		return base
	}
	return base + ":end=" + strconv.FormatFloat(audio.DurationSeconds, 'f', 9, 64)
}

func encodeArgs(segments []Segment, infos []MediaInfo, temp string, report *Report, threads int, copyAudio bool) ([]string, error) {
	if len(segments) == 0 || len(segments) != len(infos) || (copyAudio && (len(segments) != 1 || !fullSegment(segments[0]))) {
		return nil, errors.New("invalid encode segment or audio-copy selection")
	}
	firstVideo, firstAudio, err := exportEncodeTracks(infos[0])
	if err != nil {
		return nil, err
	}
	threadArg := strconv.Itoa(threads)
	args := []string{"-xerror", "-filter_complex_threads", threadArg}
	var filters []string
	var concatInputs strings.Builder
	for i, info := range infos {
		v, audio, err := exportEncodeTracks(info)
		if err != nil {
			return nil, fmt.Errorf("input %d: %w", i+1, err)
		}
		if v.HDRorWideGamut() {
			return nil, fmt.Errorf("input %d is HDR or wide gamut; this software encode profile cannot preserve its color. Use stream copy", i+1)
		}
		if !qualityFinite(v.RotationDegrees) || qualityRotation(v.RotationDegrees) != 0 {
			return nil, errors.New("rotated source encoding is unsupported; use stream copy")
		}
		if len(audio) != len(firstAudio) {
			return nil, errors.New("all concatenated inputs must have the same number of ordered audio tracks")
		}
		if v.Width != firstVideo.Width || v.Height != firstVideo.Height || !exportEqualRatio(v.SampleAspectRatio, firstVideo.SampleAspectRatio) {
			return nil, errors.New("concatenated videos must have matching dimensions and sample aspect ratios; automatic scaling is disabled")
		}
		if len(infos) > 1 {
			for j, a := range audio {
				b := firstAudio[j]
				if a.SampleRate <= 0 || b.SampleRate <= 0 || a.SampleRate != b.SampleRate || a.Channels <= 0 || b.Channels <= 0 || a.Channels != b.Channels ||
					qualityText(a.ChannelLayout) == "" || qualityText(a.ChannelLayout) != qualityText(b.ChannelLayout) {
					return nil, fmt.Errorf("audio track %d has missing or incompatible sample rate/channel layout across inputs; automatic resampling or downmix is disabled", j+1)
				}
			}
		}
		seg := segments[i]
		args = append(args, "-threads", threadArg)
		args = append(args, inputRestrictions()...)
		// Accurate input seeking skips decoding the entire preceding VOD.
		// FFmpeg discards preroll for re-encoded streams and shifts timestamps
		// relative to the seek point. The same origin is used for audio/video.
		if seg.Start > 0 {
			args = append(args, "-ss", seconds(seg.Start))
		}
		rangeArgs := "start=0"
		if seg.End != 0 {
			length := seconds(seg.End - seg.Start)
			args = append(args, "-t", length)
			rangeArgs += ":end=" + length
		}
		args = append(args, "-i", info.Path)
		// Do not independently reset first audio/video PTS: the relative
		// delay is part of the selected media timeline.
		filters = append(filters, fmt.Sprintf("[%d:%d]trim=%s[v%d]", i, v.Index, rangeArgs, i))
		fmt.Fprintf(&concatInputs, "[v%d]", i)
		if !copyAudio {
			for j, a := range audio {
				audioRange := rangeArgs
				if len(segments) > 1 {
					audioRange = concatAudioRange(rangeArgs, seg, info, v, a)
				}
				filters = append(filters, fmt.Sprintf("[%d:%d]atrim=%s[a%d_%d]", i, a.Index, audioRange, i, j))
				fmt.Fprintf(&concatInputs, "[a%d_%d]", i, j)
			}
		}
	}
	videoOut := "[v0]"
	audioOut := make([]string, len(firstAudio))
	for j := range audioOut {
		audioOut[j] = fmt.Sprintf("[a0_%d]", j)
	}
	if len(segments) > 1 {
		last := fmt.Sprintf("%sconcat=n=%d:v=1:a=%d[vout]", concatInputs.String(), len(segments), len(firstAudio))
		videoOut = "[vout]"
		for j := range audioOut {
			audioOut[j] = fmt.Sprintf("[aout%d]", j)
			last += audioOut[j]
		}
		filters = append(filters, last)
	}
	args = append(args, "-filter_complex", strings.Join(filters, ";"), "-map", videoOut,
		"-c:v", "libx264", "-preset", "fast", "-crf", "18", "-threads:v", threadArg, "-fps_mode:v", "passthrough", "-enc_time_base:v", "filter")
	if copyAudio {
		args = append(args, "-map", "0:a", "-c:a", "copy")
		report.AudioMode = ModeCopy
	} else if len(firstAudio) > 0 {
		for _, label := range audioOut {
			args = append(args, "-map", label)
		}
		args = append(args, "-c:a", "aac", "-threads:a", threadArg)
		for j, a := range firstAudio {
			bitrate := "192k"
			if a.Channels > 2 {
				bitrate = "384k"
			}
			suffix := ""
			if len(firstAudio) > 1 {
				suffix = ":" + strconv.Itoa(j)
			}
			args = append(args, "-b:a"+suffix, bitrate)
			if a.SampleRate > 0 {
				args = append(args, "-ar:a"+suffix, strconv.Itoa(a.SampleRate))
			}
		}
		report.AudioMode = ModeEncode
	}
	return appendOutput(args, temp), nil
}

// Encode supports one ordinary video plus at most eight audio tracks. Reject
// unsupported stream inventory before FFmpeg rather than dropping tracks and
// discovering the loss only after a potentially multi-hour render.
func exportEncodeTracks(info MediaInfo) (Stream, []Stream, error) {
	var video Stream
	var audio []Stream
	videos := 0
	seen := make(map[int]bool)
	for _, stream := range info.Streams {
		if stream.Index < 0 || seen[stream.Index] {
			return Stream{}, nil, errors.New("invalid or duplicate stream index")
		}
		seen[stream.Index] = true
		switch {
		case stream.Type == "video" && !stream.AttachedPicture:
			video = stream
			videos++
		case stream.Type == "audio" && !stream.AttachedPicture:
			audio = append(audio, stream)
		default:
			return Stream{}, nil, errors.New("encode cannot preserve this additional stream; use compatible stream copy")
		}
	}
	if videos != 1 || len(audio) > 8 {
		return Stream{}, nil, errors.New("encode requires exactly one ordinary video and at most eight audio tracks")
	}
	return video, audio, nil
}

func exportEqualRatio(a, b string) bool {
	if a == b {
		return true
	}
	x, xok := qualityRational(a)
	y, yok := qualityRational(b)
	return xok && yok && x == y
}

// Only the generated video encoder options are replaced. Audio mapping,
// trim/concat/ASS filters, timestamps and container options stay intact.
// These quality controls are encoder-specific, not equivalent to x264 CRF.
func hardwareExportArgs(cpu []string, candidate HardwareEncoder) ([]string, []string, error) {
	var params []string
	switch candidate {
	case EncoderNVENC:
		params = []string{"-c:v", string(candidate), "-preset", "p5", "-tune", "hq", "-rc", "constqp", "-qp", "18", "-pix_fmt", "nv12"}
	case EncoderQSV:
		params = []string{"-c:v", string(candidate), "-preset", "medium", "-global_quality", "18", "-pix_fmt", "nv12"}
	case EncoderAMF:
		params = []string{"-c:v", string(candidate), "-quality", "quality", "-rc", "cqp", "-qp_i", "18", "-qp_p", "18", "-qp_b", "18", "-pix_fmt", "nv12"}
	case EncoderVAAPI:
		params = []string{"-c:v", string(candidate), "-rc_mode", "CQP", "-qp", "18"}
	default:
		return nil, nil, errors.New("invalid hardware encoder")
	}
	args := append([]string(nil), cpu...)
	if candidate == EncoderVAAPI {
		// Upload the final filtered frame (including any ASS overlay), not the
		// input frames. Use the same fixed device as the sample probe.
		filter, mapped := -1, -1
		for i := 0; i+1 < len(args); i++ {
			if args[i] == "-filter_complex" {
				filter = i + 1
			}
			if args[i] == "-map" && mapped < 0 {
				mapped = i + 1
			}
		}
		if filter < 0 || mapped < 0 || !strings.HasPrefix(args[mapped], "[") {
			return nil, nil, errors.New("missing generated video filter mapping")
		}
		args[filter] += ";" + args[mapped] + "format=nv12,hwupload[vhardware]"
		args[mapped] = "[vhardware]"
		args = append([]string{"-vaapi_device", "/dev/dri/renderD128"}, args...)
	}
	for i := 0; i+5 < len(args); i++ {
		if args[i] == "-c:v" && args[i+1] == "libx264" && args[i+2] == "-preset" && args[i+3] == "fast" && args[i+4] == "-crf" && args[i+5] == "18" {
			out := append(append(append([]string(nil), args[:i]...), params...), args[i+6:]...)
			if candidate == EncoderVAAPI {
				params = append(append([]string(nil), params...), "-vaapi_device", "/dev/dri/renderD128", "filter=format=nv12,hwupload")
			}
			return out, params, nil
		}
	}
	return nil, nil, errors.New("missing generated software encoder options")
}

func hardwareSourceEligible(infos []MediaInfo) bool {
	for _, info := range infos {
		v, ok := info.Video()
		// The probe verifies only 8-bit 4:2:0. Do not silently convert higher
		// bit depth, chroma, full-range JPEG formats, or unknown pixel formats.
		if !ok || v.HDRorWideGamut() || (v.PixelFormat != "yuv420p" && v.PixelFormat != "nv12") || v.Width <= 0 || v.Height <= 0 || v.Width%2 != 0 || v.Height%2 != 0 {
			return false
		}
	}
	return true
}

// runOutputDir wraps exactly one childproc error. Only a direct positive
// exit code qualifies. Joined containment errors, start errors, signals,
// truncated diagnostics, context cancellation and limits are not retryable.
func hardwareExitRetryable(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrOutputLimit) || strings.Contains(err.Error(), "[diagnostics truncated]") {
		return false
	}
	message := strings.ToLower(err.Error())
	if strings.Contains(message, "no space left on device") || strings.Contains(message, "not enough space on the disk") || strings.Contains(message, "disk full") {
		return false
	}
	exit, ok := errors.Unwrap(err).(*exec.ExitError)
	return ok && exit.ProcessState != nil && exit.ExitCode() > 0
}

func removeFailedHardwareOutput(path string, limit int64) error {
	st, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if !st.Mode().IsRegular() {
		return errors.New("hardware attempt left an unexpected output entry")
	}
	if limit > 0 && st.Size() >= limit {
		return ErrOutputLimit
	}
	if err := os.Remove(path); err != nil {
		return err
	}
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		return errors.New("failed hardware output removal could not be confirmed")
	}
	return nil
}

type exportEncodeRunner func(context.Context, outputOptions, ...string) error
type exportHardwareProbe func(context.Context, HardwareEncoder) HardwareProbeResult

// All retries share the caller's single process timeout and byte budget.
// Only the hardware attempt can trigger the one software attempt.
func runExportEncode(ctx context.Context, req ExportRequest, opts outputOptions, cpuArgs []string, report *Report, probe exportHardwareProbe, run exportEncodeRunner, retryable func(error) bool) error {
	setCPU := func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if req.CheckEffect != nil {
			if err := req.CheckEffect(ctx); err != nil {
				return err
			}
		}
		if err := run(ctx, opts, cpuArgs...); err != nil {
			return err
		}
		report.UsedEncoder = "libx264"
		report.EncoderParameters = []string{"-c:v", "libx264", "-preset", "fast", "-crf", "18"}
		report.Warnings = append(report.Warnings, "Software export uses H.264 CRF 18 and preserves frame timestamps.")
		return nil
	}
	if req.HardwareEncoder == "" {
		report.RequestedEncoder = "libx264"
		return setCPU()
	}
	report.RequestedEncoder = string(req.HardwareEncoder)
	if !hardwareSourceEligible(report.Inputs) {
		report.FallbackReason = "unsupported_source_format"
		return setCPU()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	result := probe(ctx, req.HardwareEncoder)
	report.HardwareProbe = &result
	if err := ctx.Err(); err != nil {
		return err
	}
	if result.Encoder != req.HardwareEncoder {
		return errors.New("hardware probe did not identify the requested encoder")
	}
	if result.State != HardwareProbeSampleVerified || result.Reason != "decoded_sample_matches" {
		// An observed, clean unsuccessful sample or an unsupported platform
		// can use software. Unknown runner/containment/timeout/limit states
		// may not initiate another render.
		if result.State == HardwareProbeUnavailable || (result.State == HardwareProbeUnknown && result.Reason == "platform_not_probed") {
			report.FallbackReason = "probe_" + result.Reason
			return setCPU()
		}
		return errors.New("hardware probe did not produce a trusted result: " + result.Reason)
	}
	args, params, err := hardwareExportArgs(cpuArgs, req.HardwareEncoder)
	if err != nil {
		return err
	}
	if req.CheckEffect != nil {
		if err := req.CheckEffect(ctx); err != nil {
			return err
		}
	}
	if err := run(ctx, opts, args...); err != nil {
		if ctx.Err() != nil || errors.Is(err, ErrOutputLimit) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || !retryable(err) {
			return err
		}
		if cleanupErr := removeFailedHardwareOutput(opts.path, opts.limit); cleanupErr != nil {
			if !errors.Is(cleanupErr, ErrOutputLimit) {
				cleanupErr = errors.Join(ErrExportCleanup, cleanupErr)
			}
			return errors.Join(err, fmt.Errorf("hardware retry cleanup: %w", cleanupErr))
		}
		report.FallbackReason = "hardware_encode_failed"
		report.FallbackDetail = err.Error()
		if len(report.FallbackDetail) > 1024 {
			report.FallbackDetail = report.FallbackDetail[:1024]
		}
		return setCPU()
	}
	report.UsedEncoder = string(req.HardwareEncoder)
	report.EncoderParameters = params
	report.Warnings = append(report.Warnings, "Hardware H.264 uses encoder-specific quality controls; equivalence to software CRF 18 is unverified.")
	return nil
}

// Hash the verified staging file before publication so Core can bind the
// exact same bytes to the live job lease. Reads are bounded and cancellable.
func hashExportFile(ctx context.Context, path string, expectedBytes int64) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	before, err := f.Stat()
	if err != nil || !before.Mode().IsRegular() || before.Size() != expectedBytes {
		return "", errors.New("export changed before digest verification")
	}
	entry, err := os.Lstat(path)
	if err != nil || !entry.Mode().IsRegular() || !os.SameFile(before, entry) {
		return "", errors.New("export staging identity changed")
	}
	h := sha256.New()
	buf := make([]byte, 64<<10)
	var total int64
	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		n, readErr := f.Read(buf)
		total += int64(n)
		if total > expectedBytes {
			return "", errors.New("export grew during digest verification")
		}
		_, _ = h.Write(buf[:n])
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return "", readErr
		}
	}
	after, err := os.Lstat(path)
	if err != nil || total != expectedBytes || !after.Mode().IsRegular() || !os.SameFile(before, after) || after.Size() != before.Size() || !after.ModTime().Equal(before.ModTime()) {
		return "", errors.New("export changed during digest verification")
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

type pinnedExportSource struct {
	path  string
	proof ExportSourcePin
}

func validExportSourcePin(pin ExportSourcePin) bool {
	digest, err := hex.DecodeString(pin.SHA256)
	return err == nil && len(digest) == sha256.Size && pin.SHA256 == strings.ToLower(pin.SHA256) && pin.Bytes > 0
}

func pinExportSource(ctx context.Context, path string, trusted *ExportSourcePin) (pinnedExportSource, error) {
	st, err := os.Lstat(path)
	if err != nil || !st.Mode().IsRegular() || st.Size() <= 0 {
		return pinnedExportSource{}, errors.New("cannot pin regular export source")
	}
	pin := ExportSourcePin{Bytes: st.Size()}
	if trusted != nil {
		if !validExportSourcePin(*trusted) || trusted.Bytes != st.Size() {
			return pinnedExportSource{}, ErrExportSourceChanged
		}
		pin = *trusted
	} else {
		pin.SHA256, err = hashExportFile(ctx, path, st.Size())
		if err != nil {
			return pinnedExportSource{}, err
		}
	}
	return pinnedExportSource{path: path, proof: pin}, nil
}

func verifyPinnedExportSources(ctx context.Context, pins []pinnedExportSource) error {
	for _, source := range pins {
		st, err := os.Lstat(source.path)
		if err != nil {
			return err
		}
		if !st.Mode().IsRegular() || st.Size() != source.proof.Bytes {
			return ErrExportSourceChanged
		}
		digest, err := hashExportFile(ctx, source.path, source.proof.Bytes)
		if err != nil {
			return err
		}
		if digest != source.proof.SHA256 {
			return ErrExportSourceChanged
		}
	}
	return nil
}

func exportQualityFailure(report *Report, field string, status QualityStatus, detail string) {
	if report.Quality == nil {
		report.Quality = &QualityReport{Status: QualityPreserved, MetadataOnly: true}
	}
	report.Quality.add(field, status, "", "", detail, true)
}

// Export writes in a private sibling directory, verifies the media, and
// publishes without replacing an existing destination or changing any inputs.
func (s *Service) Export(ctx context.Context, req ExportRequest) (report Report, retErr error) {
	defer func() {
		if retErr != nil && (report.Quality == nil || !report.Quality.Blocking) {
			status := QualityUnknown
			if errors.Is(retErr, ErrExportSourceChanged) {
				status = QualityRegression
			}
			exportQualityFailure(&report, "evidence.exportVerification", status, "export did not complete verification or publication")
		}
	}()
	if len(req.Segments) == 0 || len(req.Segments) > maxSegments {
		return report, fmt.Errorf("export requires 1 to %d segments", maxSegments)
	}
	if req.MaxOutputBytes < 0 {
		return report, errors.New("maximum output bytes must be nonnegative")
	}
	if req.Threads < 0 || req.Threads > 8 {
		return report, errors.New("thread limit must be 0 through 8")
	}
	if len(req.VerifiedSources) != 0 && len(req.VerifiedSources) != len(req.Segments) {
		return report, errors.New("invalid trusted source receipt count")
	}
	threads := req.Threads
	if threads == 0 {
		threads = 2
	}
	if req.Mode != "" && req.Mode != ModeAuto && req.Mode != ModeCopy && req.Mode != ModeEncode {
		return report, fmt.Errorf("unsupported export mode %q", req.Mode)
	}
	if err := ValidateExportEncoder(req.Mode, req.HardwareEncoder); err != nil {
		return report, err
	}
	if req.Overlay != nil && (req.Mode == ModeCopy || len(req.Segments) != 1 || !fullSegment(req.Segments[0])) {
		return report, errors.New("chat overlay requires one full video and encoding")
	}

	ctx, cancel := context.WithTimeout(ctx, s.processTimeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return report, err
	}
	target, err := outputPath(req.Output)
	if err != nil {
		return report, err
	}
	seen := make(map[string]MediaInfo)
	pinByPath := make(map[string]ExportSourcePin)
	pins := make([]pinnedExportSource, 0, len(req.Segments))
	for i, seg := range req.Segments {
		if err := ctx.Err(); err != nil {
			return report, err
		}
		abs, err := localInput(seg.Input)
		if err != nil {
			return report, fmt.Errorf("input %d: %w", i+1, err)
		}
		info, ok := seen[abs]
		if !ok {
			var trusted *ExportSourcePin
			if len(req.VerifiedSources) != 0 {
				trusted = &req.VerifiedSources[i]
			}
			pin, err := pinExportSource(ctx, abs, trusted)
			if err != nil {
				return report, fmt.Errorf("pin export input %d: %w", i+1, err)
			}
			pins = append(pins, pin)
			pinByPath[abs] = pin.proof
			info, err = s.Probe(ctx, abs)
			if err != nil {
				return report, fmt.Errorf("probe input %d: %w", i+1, err)
			}
			if info.SizeBytes != pin.proof.Bytes || len(info.Streams) > qualityScanMaxStreams {
				return report, errors.New("input size changed or stream inventory exceeds export limit")
			}
			seen[abs] = info
		} else if len(req.VerifiedSources) != 0 && req.VerifiedSources[i] != pinByPath[abs] {
			return report, ErrExportSourceChanged
		}
		if err := validateSegment(seg, info); err != nil {
			return report, fmt.Errorf("input %d: %w", i+1, err)
		}
		report.Inputs = append(report.Inputs, info)
	}
	report.ExpectedDurationSeconds = expectedDuration(req.Segments, report.Inputs)
	mode, reason := exportMode(req, report.Inputs)
	report.Mode, report.Reason, report.Reencoded = mode, reason, mode == ModeEncode
	if mode == ModeEncode {
		report.Threads = threads
	} else if _, ok := report.Inputs[0].Audio(); ok {
		report.AudioMode = ModeCopy
	}
	if req.CheckEffect != nil {
		if err := req.CheckEffect(ctx); err != nil {
			return report, err
		}
	}
	var concatProof *copyConcatEvidence
	var autoAACSeamDetail string
	if mode == ModeCopy && len(req.Segments) > 1 {
		report.RequestedEncoder = "copy"
		concatProof, err = prepareCopyConcatEvidence(ctx, report.Inputs, req.Segments, s.runExportEvidence)
		if err != nil {
			if (req.Mode == ModeAuto || req.Mode == "") && errors.Is(err, errCopyConcatAACSeam) && ctx.Err() == nil {
				// Auto already permits encoding incompatible sources. A fully
				// measured AAC join is a copy incompatibility, not a failed
				// render retry. Never apply this to explicit copy or unknown
				// evidence, long inputs, timeouts or ordinary FFmpeg errors.
				autoAACSeamDetail = err.Error()
				mode = ModeEncode
				report.Mode, report.Reason, report.Reencoded = ModeEncode, "aac_concat_packet_seam", true
				report.Threads, report.AudioMode, report.RequestedEncoder = threads, ModeEncode, ""
				report.Warnings = append(report.Warnings, "Automatic mode selected encoding before rendering because complete packet evidence found an overlapping AAC seam.")
				err = nil
			} else {
				report.Reason = "copy_concat_requires_encode_or_review"
				exportQualityFailure(&report, "evidence.concat.packetSeams", QualityUnknown, err.Error())
				return report, err
			}
		}
		if req.CheckEffect != nil {
			if err := req.CheckEffect(ctx); err != nil {
				return report, err
			}
		}
	}
	work, err := os.MkdirTemp(filepath.Dir(target), ".vod-media-")
	if err != nil {
		return report, err
	}
	defer func() {
		if err := os.RemoveAll(work); err != nil {
			retErr = errors.Join(retErr, ErrExportCleanup, err)
			exportQualityFailure(&report, "evidence.stagingCleanup", QualityUnknown, "private staging removal could not be confirmed")
		}
	}()
	temp := filepath.Join(work, "output"+filepath.Ext(target))
	switch mode {
	case ModeCopy:
		report.RequestedEncoder = "copy"
		err = s.copyExport(ctx, req, report.Inputs, temp, work, &report, concatProof)
		if err == nil {
			report.UsedEncoder = "copy"
			report.EncoderParameters = []string{"-c", "copy"}
		}
	case ModeEncode:
		var args []string
		if v, ok := report.Inputs[0].Video(); ok && req.Overlay != nil && v.RotationDegrees != 0 {
			return report, errors.New("chat overlay on a rotated source is unsupported")
		}
		args, err = encodeArgs(req.Segments, report.Inputs, temp, &report, threads, req.Overlay != nil && overlayCopyAudio(report.Inputs[0], temp))
		if err == nil && req.Overlay != nil {
			if !s.HasASS(ctx) {
				return report, errors.New("FFmpeg ASS/libass filter unavailable")
			}
			f, e := os.OpenFile(filepath.Join(work, "chat.ass"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
			if e != nil {
				return report, e
			}
			limit := int64(256 << 20)
			if req.MaxOutputBytes > 0 {
				limit = min(limit, req.MaxOutputBytes/8)
			}
			e = req.Overlay(ctx, &limitedWriter{w: f, left: limit})
			closeErr := f.Close()
			if e != nil {
				return report, e
			}
			if closeErr != nil {
				return report, closeErr
			}
			// The filter name and relative file are fixed. All other args were
			// generated by the media module using verified absolute input paths.
			for i := 0; i+1 < len(args); i++ {
				if args[i] == "-filter_complex" {
					args[i+1] += ";[v0]ass=filename=chat.ass[vchat]"
					break
				}
			}
			for i := 0; i+1 < len(args); i++ {
				if args[i] == "-map" && args[i+1] == "[v0]" {
					args[i+1] = "[vchat]"
					break
				}
			}
			report.Warnings = append(report.Warnings, "Chat overlay is burned into the video; original media remains unchanged.")
		}
		if err == nil {
			err = runExportEncode(ctx, req, outputOptions{path: temp, limit: req.MaxOutputBytes, progress: req.Progress, expected: report.ExpectedDurationSeconds, dir: work}, args, &report, s.ProbeHardwareEncoder, s.ffmpegRun, hardwareExitRetryable)
		}
	}
	if err != nil {
		return report, err
	}
	info, err := s.Probe(ctx, temp)
	if err != nil {
		exportQualityFailure(&report, "evidence.outputProbe", QualityUnknown, "staged output metadata could not be verified")
		return report, fmt.Errorf("verify temporary output: %w", err)
	}
	if info.SizeBytes <= 0 || len(info.Streams) > qualityScanMaxStreams {
		exportQualityFailure(&report, "evidence.outputProbe", QualityUnknown, "staged output size or stream inventory is outside export bounds")
		return report, ErrExportQuality
	}
	if req.MaxOutputBytes > 0 {
		if info.SizeBytes >= req.MaxOutputBytes {
			return report, ErrOutputLimit
		}
		// A short file below the observed byte ceiling is a duration/quality
		// failure, not evidence of an exhausted disk. The gate below rejects
		// a materially shortened output with structured evidence.
	}
	report.AudioVideoTiming = info.AudioVideoTiming()
	if a, ok := report.Inputs[0].Audio(); ok {
		b, _ := info.Audio()
		if a.SampleRate != b.SampleRate || a.Channels != b.Channels || a.ChannelLayout != b.ChannelLayout {
			report.Warnings = append(report.Warnings, "Output audio sample rate or channel layout differs from the first input.")
		}
	}
	if report.ExpectedDurationSeconds > 0 {
		delta := info.DurationSeconds - report.ExpectedDurationSeconds
		if delta > 0.1 || delta < -0.1 {
			report.Warnings = append(report.Warnings, fmt.Sprintf("Output duration differs from requested/source duration by %.3f seconds; inspect media timing.", delta))
		}
	}
	if before, ok := report.Inputs[0].Video(); ok {
		after, _ := info.Video()
		if after.Width != before.Width || after.Height != before.Height {
			report.Warnings = append(report.Warnings, "Output video dimensions differ from the first input.")
		}
		if after.PixelFormat != before.PixelFormat {
			report.Warnings = append(report.Warnings, "Output pixel format differs from the first input.")
		}
		if before.RotationDegrees != after.RotationDegrees || before.SampleAspectRatio != after.SampleAspectRatio {
			report.Warnings = append(report.Warnings, "Output rotation or sample aspect ratio differs from the first input.")
		}
		if a, b := before.FPS(), after.FPS(); a > 0 && b > 0 && (b < a*0.99 || b > a*1.01) {
			report.Warnings = append(report.Warnings, fmt.Sprintf("Reported average or nominal frame rate changed from %.3f to %.3f FPS.", a, b))
		}
		if before.ColorSpace != after.ColorSpace || before.ColorTransfer != after.ColorTransfer ||
			before.ColorPrimaries != after.ColorPrimaries || before.ColorRange != after.ColorRange {
			report.Warnings = append(report.Warnings, "Output color metadata differs from the first input; inspect color/HDR rendering.")
		}
	}
	if err := ctx.Err(); err != nil {
		return report, err
	}
	quality, err := ValidateExportQuality(report.Inputs, info, req.Segments, mode, report.ExpectedDurationSeconds, report.AudioMode)
	report.Quality = &quality
	if autoAACSeamDetail != "" {
		report.Quality.add("evidence.concat.copyDecision", QualityTransformed, "copy", "encode", autoAACSeamDetail, false)
	}
	// VFR muxers can infer a different aggregate duration/rate from the same
	// presentation sequence. Only this narrow header disagreement can be
	// adjudicated by the subsequent mandatory independent packet/frame proof.
	deferredRate := err != nil && deferFullCopyVFRRateCheck(report.Quality, report.Inputs, info, req.Segments, mode)
	if err != nil && !deferredRate {
		return report, fmt.Errorf("export quality verification: %w", err)
	}
	err = collectExportEvidenceWithConcat(ctx, report.Quality, report.Inputs, info, req.Segments, mode, concatProof, s.runExportEvidence)
	if err != nil {
		return report, err
	}
	if deferredRate {
		if err := requireFullCopyVFRRateEvidence(report.Quality, info); err != nil {
			return report, err
		}
	}
	if err := verifyPinnedExportSources(ctx, pins); err != nil {
		status := QualityUnknown
		if errors.Is(err, ErrExportSourceChanged) {
			status = QualityRegression
		}
		exportQualityFailure(&report, "evidence.sourceIntegrity", status, "pre-publication source bytes could not be matched to pre-render SHA-256")
		return report, err
	}
	report.Quality.add("evidence.sourceIntegrity", QualityPreserved, qualityInt(int64(len(pins))), qualityInt(int64(len(pins))), "each unique source SHA-256 matched its pre-render receipt", false)
	digest, err := hashExportFile(ctx, temp, info.SizeBytes)
	if err != nil {
		return report, fmt.Errorf("verify output digest: %w", err)
	}
	if req.CheckEffect != nil {
		if err := req.CheckEffect(ctx); err != nil {
			return report, err
		}
	}
	if err := ctx.Err(); err != nil {
		return report, err
	}
	if err := publishFile(temp, target); err != nil {
		if _, statErr := os.Lstat(target); statErr == nil {
			return report, ErrExportDestinationExists
		}
		return report, fmt.Errorf("publish output without overwrite: %w", err)
	}
	info.Path = target
	report.OutputSHA256 = digest
	report.Output = info
	return report, nil
}

type limitedWriter struct {
	w    io.Writer
	left int64
}

func (w *limitedWriter) Write(p []byte) (int, error) {
	if int64(len(p)) > w.left {
		return 0, ErrOutputLimit
	}
	n, err := w.w.Write(p)
	w.left -= int64(n)
	return n, err
}
