package media

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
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

type ExportRequest struct {
	Segments []Segment `json:"segments"`
	Output   string    `json:"output"`
	Mode     Mode      `json:"mode"`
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
}

type Report struct {
	Mode                    Mode        `json:"mode"`
	Reencoded               bool        `json:"reencoded"`
	Threads                 int         `json:"threads,omitempty"`
	ExpectedDurationSeconds float64     `json:"expectedDurationSeconds,omitempty"`
	Inputs                  []MediaInfo `json:"inputs"`
	Output                  MediaInfo   `json:"output"`
	Warnings                []string    `json:"warnings,omitempty"`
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

// Concat exports inputs in the specified order. Explicit stream copy requires
// matching stream parameters; Auto selects software encoding.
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
		return "", fmt.Errorf("output already exists: %s", target)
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
		if x.Type != y.Type || x.Codec != y.Codec || x.Profile != y.Profile ||
			x.Width != y.Width || x.Height != y.Height || x.PixelFormat != y.PixelFormat ||
			x.SampleAspectRatio != y.SampleAspectRatio || x.TimeBase != y.TimeBase ||
			x.SampleRate != y.SampleRate || x.Channels != y.Channels || x.ChannelLayout != y.ChannelLayout ||
			x.ExtradataHash != y.ExtradataHash || x.AttachedPicture != y.AttachedPicture {
			return false
		}
	}
	return true
}

// concatFileLine quotes according to FFmpeg's concat file grammar, not shell
// rules. Newlines are rejected before this point.
func concatFileLine(path string) string {
	return "file '" + strings.ReplaceAll(filepath.ToSlash(path), "'", "'\\''") + "'\n"
}

func (s *Service) copyExport(ctx context.Context, req ExportRequest, infos []MediaInfo, temp, work string, report *Report) error {
	segments := req.Segments
	opts := outputOptions{path: temp, limit: req.MaxOutputBytes, progress: req.Progress, expected: report.ExpectedDurationSeconds}
	if len(segments) == 1 {
		seg := segments[0]
		args := inputRestrictions()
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
		// Each nested file has its own restrictions: a source replaced after
		// probing must not become another playlist or network input.
		manifest.WriteString("option format_whitelist " + inputFormats + "\n")
		manifest.WriteString("option protocol_whitelist file\n")
	}
	path := filepath.Join(work, "segments.ffconcat")
	if err := os.WriteFile(path, []byte(manifest.String()), 0600); err != nil {
		return err
	}
	report.Warnings = append(report.Warnings, "Stream-copy concatenation relies on container packet timestamps; source timing and stream metadata should be checked.")
	return s.ffmpegRun(ctx, opts, appendOutput([]string{"-f", "concat", "-safe", "0", "-protocol_whitelist", "file", "-format_whitelist", "concat," + inputFormats, "-i", path, "-map", "0", "-c", "copy"}, temp)...)
}

func encodeArgs(segments []Segment, infos []MediaInfo, temp string, report *Report, threads int) ([]string, error) {
	firstVideo, ok := infos[0].Video()
	if !ok {
		return nil, errors.New("software export requires a video stream")
	}
	firstAudio, hasAudio := infos[0].Audio()
	threadArg := strconv.Itoa(threads)
	args := []string{"-filter_complex_threads", threadArg}
	var filters []string
	var concatInputs strings.Builder
	for i, info := range infos {
		v, ok := info.Video()
		if !ok {
			return nil, fmt.Errorf("input %d has no video", i+1)
		}
		a, aok := info.Audio()
		if aok != hasAudio {
			return nil, errors.New("all concatenated inputs must either have audio or have no audio")
		}
		if v.Width != firstVideo.Width || v.Height != firstVideo.Height || v.SampleAspectRatio != firstVideo.SampleAspectRatio {
			return nil, errors.New("concatenated videos must have matching dimensions and sample aspect ratios; automatic scaling is disabled")
		}
		if hasAudio && (a.Channels != firstAudio.Channels || a.ChannelLayout != firstAudio.ChannelLayout) {
			return nil, errors.New("concatenated audio must have matching channel layout; automatic downmix is disabled")
		}
		if len(info.Streams) > 1+boolInt(hasAudio) {
			report.Warnings = append(report.Warnings, fmt.Sprintf("Input %d contains additional streams; software export selects the primary video and first audio stream.", i+1))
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
		if hasAudio {
			filters = append(filters, fmt.Sprintf("[%d:%d]atrim=%s[a%d]", i, a.Index, rangeArgs, i))
			fmt.Fprintf(&concatInputs, "[a%d]", i)
		}
	}
	videoOut, audioOut := "[v0]", "[a0]"
	if len(segments) > 1 {
		last := fmt.Sprintf("%sconcat=n=%d:v=1:a=%d[vout]", concatInputs.String(), len(segments), boolInt(hasAudio))
		videoOut = "[vout]"
		if hasAudio {
			last += "[aout]"
			audioOut = "[aout]"
		}
		filters = append(filters, last)
	}
	args = append(args, "-filter_complex", strings.Join(filters, ";"), "-map", videoOut,
		"-c:v", "libx264", "-preset", "fast", "-crf", "18", "-threads:v", threadArg, "-fps_mode:v", "vfr")
	if hasAudio {
		bitrate := "192k"
		if firstAudio.Channels > 2 {
			bitrate = "384k"
		}
		args = append(args, "-map", audioOut, "-c:a", "aac", "-b:a", bitrate, "-threads:a", threadArg)
	}
	report.Warnings = append(report.Warnings, "Software export uses H.264 CRF 18 and AAC when audio is present. Video and audio are re-encoded; no fixed frame rate or resolution conversion is requested.")
	return appendOutput(args, temp), nil
}

func boolInt(v bool) int {
	if v {
		return 1
	}
	return 0
}

// Export writes in a private sibling directory, verifies the media, and
// publishes without replacing an existing destination or changing any inputs.
func (s *Service) Export(ctx context.Context, req ExportRequest) (report Report, retErr error) {
	if len(req.Segments) == 0 || len(req.Segments) > maxSegments {
		return report, fmt.Errorf("export requires 1 to %d segments", maxSegments)
	}
	if req.MaxOutputBytes < 0 {
		return report, errors.New("maximum output bytes must be nonnegative")
	}
	if req.Threads < 0 || req.Threads > 8 {
		return report, errors.New("thread limit must be 0 through 8")
	}
	threads := req.Threads
	if threads == 0 {
		threads = 2
	}
	mode := req.Mode
	if mode == "" || mode == ModeAuto {
		mode = ModeEncode
		if len(req.Segments) == 1 && fullSegment(req.Segments[0]) {
			mode = ModeCopy
		}
	}
	if req.Overlay != nil {
		if req.Mode == ModeCopy || len(req.Segments) != 1 || !fullSegment(req.Segments[0]) {
			return report, errors.New("chat overlay requires one full video and encoding")
		}
		mode = ModeEncode
	}
	if mode != ModeCopy && mode != ModeEncode {
		return report, fmt.Errorf("unsupported export mode %q", mode)
	}
	report.Mode = mode
	report.Reencoded = mode == ModeEncode
	if mode == ModeEncode {
		report.Threads = threads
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
			info, err = s.Probe(ctx, abs)
			if err != nil {
				return report, fmt.Errorf("probe input %d: %w", i+1, err)
			}
			seen[abs] = info
		}
		if err := validateSegment(seg, info); err != nil {
			return report, fmt.Errorf("input %d: %w", i+1, err)
		}
		report.Inputs = append(report.Inputs, info)
	}
	report.ExpectedDurationSeconds = expectedDuration(req.Segments, report.Inputs)
	work, err := os.MkdirTemp(filepath.Dir(target), ".vod-media-")
	if err != nil {
		return report, err
	}
	defer func() {
		if err := os.RemoveAll(work); err != nil {
			cleanupErr := fmt.Errorf("remove temporary media directory: %w", err)
			if retErr != nil {
				retErr = errors.Join(retErr, cleanupErr)
			} else {
				report.Warnings = append(report.Warnings, cleanupErr.Error())
			}
		}
	}()
	temp := filepath.Join(work, "output"+filepath.Ext(target))
	switch mode {
	case ModeCopy:
		err = s.copyExport(ctx, req, report.Inputs, temp, work, &report)
	case ModeEncode:
		var args []string
		args, err = encodeArgs(req.Segments, report.Inputs, temp, &report, threads)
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
			err = s.ffmpegRun(ctx, outputOptions{path: temp, limit: req.MaxOutputBytes, progress: req.Progress, expected: report.ExpectedDurationSeconds, dir: work}, args...)
		}
	}
	if err != nil {
		return report, err
	}
	info, err := s.Probe(ctx, temp)
	if err != nil {
		return report, fmt.Errorf("verify temporary output: %w", err)
	}
	if info.SizeBytes <= 0 || info.DurationSeconds <= 0 {
		return report, errors.New("temporary output has no positive duration or size")
	}
	if req.MaxOutputBytes > 0 {
		if info.SizeBytes >= req.MaxOutputBytes {
			return report, ErrOutputLimit
		}
		// FFmpeg's -fs can stop early with status 0. A bounded export must
		// not publish a materially shortened file as a successful edit.
		if report.ExpectedDurationSeconds > 0 && info.DurationSeconds+0.25 < report.ExpectedDurationSeconds {
			return report, fmt.Errorf("bounded output duration %.3fs is shorter than expected %.3fs: %w", info.DurationSeconds, report.ExpectedDurationSeconds, ErrOutputLimit)
		}
	}
	if _, inputVideo := report.Inputs[0].Video(); inputVideo {
		if _, ok := info.Video(); !ok {
			return report, errors.New("temporary output is missing video")
		}
	}
	if _, inputAudio := report.Inputs[0].Audio(); inputAudio {
		if _, ok := info.Audio(); !ok {
			return report, errors.New("temporary output is missing audio")
		}
	}
	if mode == ModeCopy {
		counts := make(map[[2]string]int)
		for _, stream := range report.Inputs[0].Streams {
			counts[[2]string{stream.Type, stream.Codec}]++
		}
		for _, stream := range info.Streams {
			counts[[2]string{stream.Type, stream.Codec}]--
		}
		for _, count := range counts {
			if count != 0 {
				return report, errors.New("temporary stream-copy output changed stream types or codecs")
			}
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
	if err := publishFile(temp, target); err != nil {
		return report, fmt.Errorf("publish output without overwrite: %w", err)
	}
	info.Path = target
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
