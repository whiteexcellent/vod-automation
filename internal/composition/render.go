package composition

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/childproc"
	"github.com/whiteexcellent/vod-automation/internal/media"
)

const defaultOutputLimit int64 = 16 << 30
const maxOutputLimit int64 = 128 << 30
const diagnosticLimit = 32 << 10

// Config is trusted application configuration, not part of a user document.
// Defaults: one job at a time, two codec threads, one filter thread,
// 16 GiB published-file ceiling, six-hour job timeout.
type Config struct {
	FFmpeg         string
	FFprobe        string
	Timeout        time.Duration
	Threads        int
	MaxOutputBytes int64
	Progress       chan<- Progress
}

type Progress struct {
	Phase            string  `json:"phase"`
	ProcessedSeconds float64 `json:"processedSeconds"`
	ExpectedSeconds  float64 `json:"expectedSeconds"`
	Bytes            int64   `json:"bytes"`
}

type Service struct {
	cfg             Config
	ffmpeg, ffprobe string
	media           *media.Service
	slot            chan struct{}
}

// Capabilities reports local compiled-in features; it is not a successful
// render or a claim that every input codec or system font is available.
type Capabilities struct {
	FFmpegVersion string `json:"ffmpegVersion"`
	Text          bool   `json:"text"`
	Image         bool   `json:"image"`
	Soundtrack    bool   `json:"soundtrack"`
	MultiClip     bool   `json:"multiClip"`
	H264          bool   `json:"h264"`
	AAC           bool   `json:"aac"`
}

func New(cfg Config) (*Service, error) {
	if cfg.Threads == 0 {
		cfg.Threads = 2
	}
	if cfg.Timeout == 0 {
		cfg.Timeout = 6 * time.Hour
	}
	if cfg.MaxOutputBytes == 0 {
		cfg.MaxOutputBytes = defaultOutputLimit
	}
	if cfg.Threads < 1 || cfg.Threads > 4 || cfg.Timeout < time.Second || cfg.Timeout > 24*time.Hour ||
		cfg.MaxOutputBytes < 1024 || cfg.MaxOutputBytes > maxOutputLimit {
		return nil, invalid("service limits")
	}
	if cfg.FFmpeg == "" {
		cfg.FFmpeg = "ffmpeg"
	}
	if cfg.FFprobe == "" {
		cfg.FFprobe = "ffprobe"
	}
	f, err := exec.LookPath(cfg.FFmpeg)
	if err != nil {
		return nil, fmt.Errorf("ffmpeg unavailable: %w", err)
	}
	p, err := exec.LookPath(cfg.FFprobe)
	if err != nil {
		return nil, fmt.Errorf("ffprobe unavailable: %w", err)
	}
	f, err = filepath.Abs(f)
	if err != nil {
		return nil, err
	}
	p, err = filepath.Abs(p)
	if err != nil {
		return nil, err
	}
	m, err := media.New(media.Config{FFmpeg: f, FFprobe: p, MaxConcurrent: 1, ProbeTimeout: 30 * time.Second, ProcessTimeout: cfg.Timeout})
	if err != nil {
		return nil, err
	}
	return &Service{cfg: cfg, ffmpeg: f, ffprobe: p, media: m, slot: make(chan struct{}, 1)}, nil
}

func (s *Service) progress(p Progress) {
	select {
	case s.cfg.Progress <- p:
	default:
	}
}

type boundedBuffer struct {
	bytes.Buffer
	limit     int
	truncated bool
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	n := len(p)
	left := b.limit - b.Len()
	if n > left {
		b.truncated = true
		p = p[:left]
	}
	_, _ = b.Buffer.Write(p)
	return n, nil
}

func command(ctx context.Context, bin, dir string, stdout io.Writer, args ...string) error {
	stderr := &boundedBuffer{limit: diagnosticLimit}
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir = dir
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	cmd.WaitDelay = 5 * time.Second
	err := childproc.Run(cmd)
	if ctx.Err() != nil {
		return context.Cause(ctx)
	}
	if err != nil {
		msg := strings.TrimSpace(stderr.String())
		if stderr.truncated {
			msg += " [truncated]"
		}
		return fmt.Errorf("FFmpeg command failed: %w: %s", err, msg)
	}
	return nil
}

func capture(ctx context.Context, bin string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	out := &boundedBuffer{limit: 2 << 20}
	if err := command(ctx, bin, "", out, args...); err != nil {
		return nil, err
	}
	if out.truncated {
		return nil, errors.New("FFmpeg query output exceeds limit")
	}
	return out.Bytes(), nil
}

func (s *Service) probe(ctx context.Context, args ...string) ([]byte, error) {
	return capture(ctx, s.ffprobe, args...)
}

func listed(output []byte, name string) bool {
	for _, line := range strings.Split(string(output), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && len(fields[0]) <= 8 {
			for _, n := range strings.Split(fields[1], ",") {
				if n == name {
					return true
				}
			}
		}
	}
	return false
}

func (s *Service) Capabilities(ctx context.Context) (Capabilities, error) {
	var c Capabilities
	version, err := capture(ctx, s.ffmpeg, "-hide_banner", "-version")
	if err != nil {
		return c, err
	}
	c.FFmpegVersion = strings.TrimSpace(strings.SplitN(string(version), "\n", 2)[0])
	filters, err := capture(ctx, s.ffmpeg, "-hide_banner", "-filters")
	if err != nil {
		return c, err
	}
	demux, err := capture(ctx, s.ffmpeg, "-hide_banner", "-demuxers")
	if err != nil {
		return c, err
	}
	decoders, err := capture(ctx, s.ffmpeg, "-hide_banner", "-decoders")
	if err != nil {
		return c, err
	}
	encoders, err := capture(ctx, s.ffmpeg, "-hide_banner", "-encoders")
	if err != nil {
		return c, err
	}
	_, fontErr := systemFont()
	c.Text = listed(filters, "drawtext") && fontErr == nil
	c.Image = listed(filters, "overlay") && listed(filters, "scale") && listed(demux, "image2") && listed(decoders, "png") && listed(decoders, "mjpeg")
	c.Soundtrack = listed(filters, "amix") && listed(filters, "adelay") && listed(filters, "aresample") && listed(demux, "wav") && listed(demux, "mp3") && listed(demux, "mov")
	c.MultiClip = listed(filters, "interleave") && listed(filters, "concat") && listed(filters, "anullsrc") && listed(filters, "amix") && listed(filters, "settb") && listed(filters, "setpts") && listed(filters, "metadata")
	c.H264 = listed(encoders, "libx264")
	c.AAC = listed(encoders, "aac")
	return c, nil
}

func targetPath(path string) (string, error) {
	if !filepath.IsAbs(path) || strings.ContainsAny(path, "\x00\r\n") ||
		strings.HasPrefix(path, "\\\\") || strings.HasPrefix(path, "//") || strings.ToLower(filepath.Ext(path)) != ".mp4" {
		return "", invalid("trusted output path must be local absolute MP4")
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(path))
	if err != nil {
		return "", err
	}
	if strings.HasPrefix(parent, "\\\\") || strings.HasPrefix(parent, "//") {
		return "", invalid("network output path")
	}
	st, err := os.Stat(parent)
	if err != nil {
		return "", err
	}
	if !st.IsDir() {
		return "", invalid("output directory")
	}
	target := filepath.Join(parent, filepath.Base(path))
	if _, err = os.Lstat(target); err == nil {
		return "", os.ErrExist
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	return target, nil
}

type progressWriter struct {
	line     []byte
	discard  bool
	current  Progress
	onRecord func(Progress)
}

func (w *progressWriter) Write(data []byte) (int, error) {
	for _, c := range data {
		if c == '\n' {
			if !w.discard {
				k, v, ok := strings.Cut(strings.TrimSpace(string(w.line)), "=")
				if ok {
					n, _ := strconv.ParseInt(v, 10, 64)
					switch k {
					case "out_time_us":
						if n >= 0 {
							w.current.ProcessedSeconds = float64(n) / 1e6
						}
					case "total_size":
						if n >= 0 {
							w.current.Bytes = n
						}
					case "progress":
						w.onRecord(w.current)
					}
				}
			}
			w.line = w.line[:0]
			w.discard = false
		} else if !w.discard {
			if len(w.line) >= 4096 {
				w.discard = true
			} else {
				w.line = append(w.line, c)
			}
		}
	}
	return len(data), nil
}

// encode monitors the temporary output, not the final destination. FFmpeg's
// -fs is a backstop; an encoder may briefly write past it in the work dir.
// The published result is strictly capped and checked for early termination.
func (s *Service) encode(ctx context.Context, work, temp string, duration int64, args ...string) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	expected := float64(duration) / 1000
	w := &progressWriter{current: Progress{Phase: "encoding", ExpectedSeconds: expected}, onRecord: func(p Progress) {
		if p.Bytes >= s.cfg.MaxOutputBytes {
			cancel(ErrOutputLimit)
		}
		s.progress(p)
	}}
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(200 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if st, err := os.Stat(temp); err == nil && st.Size() >= s.cfg.MaxOutputBytes {
					cancel(ErrOutputLimit)
					return
				}
			}
		}
	}()
	flags := []string{"-hide_banner", "-nostdin", "-loglevel", "error", "-xerror", "-n", "-nostats", "-stats_period", "0.5", "-progress", "pipe:1", "-max_alloc", "134217728", "-filter_complex_threads", "1"}
	err := command(ctx, s.ffmpeg, work, w, append(flags, args...)...)
	if cause := context.Cause(ctx); cause != nil {
		err = cause
	}
	cancel(nil)
	<-done
	if st, statErr := os.Stat(temp); statErr == nil && st.Size() >= s.cfg.MaxOutputBytes {
		return ErrOutputLimit
	}
	return err
}

func verify(p prepared, out media.MediaInfo, hasAudio bool, limit int64) error {
	if out.SizeBytes <= 0 || out.SizeBytes >= limit {
		return ErrOutputLimit
	}
	expected := float64(p.doc.DurationMS()) / 1000
	minFPS := p.clips[0].videoStream.FPS()
	for _, c := range p.clips {
		minFPS = min(minFPS, c.videoStream.FPS())
	}
	tolerance := max(0.075, 1.5/minFPS)
	v, ok := out.Video()
	if !ok || v.Width != p.width || v.Height != p.height || v.Codec != "h264" || v.PixelFormat != "yuv420p" || v.FPS() <= 0 {
		return errors.New("output video metadata does not match composition")
	}
	// Container duration can be extended by padded audio, so verify video
	// stream duration independently; a shortened video is never published.
	if v.DurationSeconds <= 0 || math.Abs(v.DurationSeconds-expected) > tolerance ||
		out.DurationSeconds <= 0 || math.Abs(out.DurationSeconds-expected) > tolerance {
		return errors.New("output duration does not match composition; possible early termination")
	}
	a, ok := out.Audio()
	if ok != hasAudio {
		return errors.New("output audio presence does not match composition")
	}
	if ok && (a.Codec != "aac" || a.Channels != 2 || a.SampleRate != 48000 || a.DurationSeconds <= 0 || math.Abs(a.DurationSeconds-expected) > tolerance) {
		return errors.New("output audio metadata does not match composition")
	}
	return nil
}

// Render validates and probes registered assets before encoding. It creates a
// private sibling staging directory, verifies the output, and atomically
// publishes without replacing any existing path. Inputs are never modified.
// For this V1 all compositions explicitly re-encode to H.264/AAC MP4.
func (s *Service) Render(ctx context.Context, d Document, resolve Resolver, trustedOutput string) (report Report, retErr error) {
	if err := d.Validate(); err != nil {
		return report, err
	}
	if resolve == nil {
		return report, invalid("nil asset resolver")
	}
	ctx, cancel := context.WithTimeout(ctx, s.cfg.Timeout)
	defer cancel()
	select {
	case s.slot <- struct{}{}:
		defer func() { <-s.slot }()
	case <-ctx.Done():
		return report, ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return report, err
	}
	target, err := targetPath(trustedOutput)
	if err != nil {
		return report, err
	}
	report.Version = Version
	report.Reencoded = true
	report.ExpectedDurationMS = d.DurationMS()
	report.Warnings = append(report.Warnings, "V1 re-encodes video to software H.264 CRF 18 (veryfast), 8-bit yuv420p; no fixed output frame rate is requested. Audio, if present, is re-encoded to stereo 48 kHz AAC 192 kbps. Additional source streams and container metadata are omitted.")
	expected := float64(d.DurationMS()) / 1000
	s.progress(Progress{Phase: "validating", ExpectedSeconds: expected})
	p, err := s.prepare(ctx, d, resolve, &report)
	if err != nil {
		return report, err
	}
	caps, err := s.Capabilities(ctx)
	if err != nil {
		return report, err
	}
	if !caps.H264 || ((p.hasAudio || d.Soundtrack != nil) && !caps.AAC) {
		return report, errors.New("required software H.264/AAC encoder unavailable")
	}
	if len(p.clips) > 1 && !caps.MultiClip {
		return report, errors.New("required multi-clip FFmpeg filters unavailable")
	}
	for _, l := range d.Layers {
		if l.Kind == "text" && !caps.Text {
			return report, errors.New("FFmpeg drawtext or supported local system font unavailable")
		}
		if l.Kind == "image" && !caps.Image {
			return report, errors.New("FFmpeg PNG/JPEG image overlay unavailable")
		}
	}
	if d.Soundtrack != nil && !caps.Soundtrack {
		return report, errors.New("FFmpeg soundtrack filters/demuxers unavailable")
	}
	work, err := os.MkdirTemp(filepath.Dir(target), ".vod-composition-")
	if err != nil {
		return report, err
	}
	defer func() {
		if e := os.RemoveAll(work); e != nil {
			if retErr != nil {
				retErr = errors.Join(retErr, e)
			} else {
				report.Warnings = append(report.Warnings, "temporary directory cleanup failed")
			}
		}
	}()
	temp := filepath.Join(work, "output.mp4")
	for _, l := range d.Layers {
		if l.Kind == "text" {
			if err = stageFont(work); err != nil {
				return report, err
			}
			break
		}
	}
	args, graph, hasAudio, err := p.graph(work, s.cfg.Threads)
	if err != nil {
		return report, err
	}
	if err = os.WriteFile(filepath.Join(work, "graph.txt"), []byte(graph), 0600); err != nil {
		return report, err
	}
	// FFmpeg 7+ supports reading an option value from a file. The option
	// and filename are fixed; no user text or path enters the filter graph.
	args = append(args, "-/filter_complex", "graph.txt", "-map", "[vout]", "-c:v", "libx264", "-preset", "veryfast", "-crf", "18",
		"-threads:v", strconv.Itoa(s.cfg.Threads), "-fps_mode:v", "passthrough", "-enc_time_base:v", "filter", "-pix_fmt", "yuv420p")
	if hasAudio {
		args = append(args, "-map", "[aout]", "-c:a", "aac", "-b:a", "192k", "-threads:a", "1")
	}
	args = append(args, "-map_metadata", "-1", "-map_chapters", "-1", "-t", seconds(d.DurationMS()), "-fs", strconv.FormatInt(s.cfg.MaxOutputBytes, 10), "-f", "mp4", temp)
	s.progress(Progress{Phase: "encoding", ExpectedSeconds: expected})
	if err = s.encode(ctx, work, temp, d.DurationMS(), args...); err != nil {
		return report, err
	}
	if len(p.clips) > 1 {
		for i := range p.clips {
			marker, readErr := os.ReadFile(filepath.Join(work, fmt.Sprintf("clip%02d.audit", i)))
			if readErr != nil || len(marker) > 4096 || !bytes.Contains(marker, []byte("vod.timeline.present=1")) {
				return report, invalid(fmt.Sprintf("clip %d decoded no video frames", i+1))
			}
		}
	}
	s.progress(Progress{Phase: "verifying", ExpectedSeconds: expected})
	out, err := s.media.Probe(ctx, temp)
	if err != nil {
		return report, fmt.Errorf("verify composition output: %w", err)
	}
	if err = verify(p, out, hasAudio, s.cfg.MaxOutputBytes); err != nil {
		return report, err
	}
	v, _ := out.Video()
	var resized, pixelChanged, colorChanged, mixedFPS bool
	firstFPS := p.clips[0].videoStream.FPS()
	var weightedFPS float64
	for _, c := range p.clips {
		src := c.videoStream
		resized = resized || p.width != src.Width || p.height != src.Height
		pixelChanged = pixelChanged || v.PixelFormat != src.PixelFormat
		colorChanged = colorChanged || v.ColorSpace != src.ColorSpace || v.ColorTransfer != src.ColorTransfer || v.ColorPrimaries != src.ColorPrimaries || v.ColorRange != src.ColorRange
		mixedFPS = mixedFPS || math.Abs(firstFPS-src.FPS()) > firstFPS*0.001
		weightedFPS += src.FPS() * float64(c.clip.EndMS-c.clip.StartMS) / float64(d.DurationMS())
	}
	if resized {
		report.Warnings = append(report.Warnings, "Canvas dimensions differ from at least one source; aspect-preserving resize and black padding were applied.")
	}
	if pixelChanged {
		report.Warnings = append(report.Warnings, "Output pixel format differs from at least one source.")
	}
	if mixedFPS {
		report.Warnings = append(report.Warnings, "Source frame rates differ; the timeline uses variable frame timestamps rather than converting all clips to a fixed frame rate.")
	}
	if a, b := weightedFPS, v.FPS(); math.Abs(a-b) > a*0.01 {
		report.Warnings = append(report.Warnings, fmt.Sprintf("Reported average FPS differs from duration-weighted source average: %.3f to %.3f; inspect timing.", a, b))
	}
	if colorChanged {
		report.Warnings = append(report.Warnings, "Color metadata differs from at least one source.")
	}
	if err = ctx.Err(); err != nil {
		return report, err
	}
	s.progress(Progress{Phase: "publishing", ExpectedSeconds: expected, Bytes: out.SizeBytes})
	if err = publish(temp, target); err != nil {
		return report, fmt.Errorf("publish without overwrite: %w", err)
	}
	out.Path = target
	report.Output = out
	s.progress(Progress{Phase: "complete", ExpectedSeconds: expected, ProcessedSeconds: out.DurationSeconds, Bytes: out.SizeBytes})
	return report, nil
}
