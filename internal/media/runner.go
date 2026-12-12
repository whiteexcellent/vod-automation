package media

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/childproc"
)

const (
	defaultProbeTimeout   = 30 * time.Second
	defaultProcessTimeout = 6 * time.Hour
	probeOutputLimit      = 2 << 20
	diagnosticLimit       = 64 << 10
)

// Config selects local FFmpeg binaries and sets resource limits. Zero values
// choose PATH binaries, one concurrent process, and conservative timeouts.
type Config struct {
	FFmpeg         string
	FFprobe        string
	ProbeTimeout   time.Duration
	ProcessTimeout time.Duration
	MaxConcurrent  int
}

type Service struct {
	ffmpeg, ffprobe              string
	probeTimeout, processTimeout time.Duration
	slots                        chan struct{}
}

// New checks binary availability without running an encoder or requiring hardware.
func New(cfg Config) (*Service, error) {
	if cfg.FFmpeg == "" {
		cfg.FFmpeg = "ffmpeg"
	}
	if cfg.FFprobe == "" {
		cfg.FFprobe = "ffprobe"
	}
	if cfg.ProbeTimeout < 0 || cfg.ProcessTimeout < 0 || cfg.MaxConcurrent < 0 || cfg.MaxConcurrent > 16 {
		return nil, errors.New("invalid media process limits")
	}
	if cfg.ProbeTimeout == 0 {
		cfg.ProbeTimeout = defaultProbeTimeout
	}
	if cfg.ProcessTimeout == 0 {
		cfg.ProcessTimeout = defaultProcessTimeout
	}
	if cfg.MaxConcurrent == 0 {
		cfg.MaxConcurrent = 1
	}
	ffmpeg, err := exec.LookPath(cfg.FFmpeg)
	if err != nil {
		return nil, fmt.Errorf("ffmpeg unavailable: %w", err)
	}
	ffprobe, err := exec.LookPath(cfg.FFprobe)
	if err != nil {
		return nil, fmt.Errorf("ffprobe unavailable: %w", err)
	}
	ffmpeg, err = filepath.Abs(ffmpeg)
	if err != nil {
		return nil, err
	}
	ffprobe, err = filepath.Abs(ffprobe)
	if err != nil {
		return nil, err
	}
	return &Service{
		ffmpeg: ffmpeg, ffprobe: ffprobe,
		probeTimeout: cfg.ProbeTimeout, processTimeout: cfg.ProcessTimeout,
		slots: make(chan struct{}, cfg.MaxConcurrent),
	}, nil
}

// boundedBuffer keeps at most limit bytes but keeps draining the child's pipe.
type boundedBuffer struct {
	data      []byte
	limit     int
	truncated bool
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	n := len(p)
	remaining := b.limit - len(b.data)
	if remaining < n {
		b.truncated = true
		p = p[:remaining]
	}
	b.data = append(b.data, p...)
	return n, nil
}

func (s *Service) run(ctx context.Context, timeout time.Duration, binary string, capture bool, args ...string) ([]byte, error) {
	stdout := boundedBuffer{limit: probeOutputLimit}
	var writer io.Writer = io.Discard
	if capture {
		writer = &stdout
	}
	if err := s.runOutput(ctx, timeout, binary, writer, args...); err != nil {
		return nil, err
	}
	if stdout.truncated {
		return nil, errors.New("media command output exceeds limit")
	}
	return stdout.data, nil
}

func (s *Service) runOutput(ctx context.Context, timeout time.Duration, binary string, stdout io.Writer, args ...string) error {
	return s.runOutputDir(ctx, timeout, binary, stdout, "", args...)
}
func (s *Service) runOutputDir(ctx context.Context, timeout time.Duration, binary string, stdout io.Writer, dir string, args ...string) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	select {
	case s.slots <- struct{}{}:
		defer func() { <-s.slots }()
	case <-ctx.Done():
		return context.Cause(ctx)
	}
	if err := ctx.Err(); err != nil {
		return context.Cause(ctx)
	}
	stderr := boundedBuffer{limit: diagnosticLimit}
	cmd := exec.CommandContext(ctx, binary, args...)
	cmd.Dir = dir
	cmd.WaitDelay = 5 * time.Second
	cmd.Stderr = &stderr
	cmd.Stdout = stdout
	err := childproc.Run(cmd)
	if ctx.Err() != nil {
		return context.Cause(ctx)
	}
	if err != nil {
		msg := strings.TrimSpace(string(stderr.data))
		if stderr.truncated {
			msg += " [diagnostics truncated]"
		}
		if msg == "" {
			return fmt.Errorf("media command failed: %w", err)
		}
		return fmt.Errorf("media command failed: %w: %s", err, msg)
	}
	return nil
}

// ErrOutputLimit is returned when the configured export ceiling is reached.
var ErrOutputLimit = errors.New("media output byte limit reached")

type outputOptions struct {
	path     string
	limit    int64
	progress chan<- Progress
	expected float64
	dir      string
}

// Progress describes an FFmpeg progress record, not successful publication.
type Progress struct {
	ProcessedSeconds float64 `json:"processedSeconds"`
	ExpectedSeconds  float64 `json:"expectedSeconds"`
	Fraction         float64 `json:"fraction"`
	Frame            int64   `json:"frame"`
	Bytes            int64   `json:"bytes"`
	Speed            string  `json:"speed"`
	EncodingFinished bool    `json:"encodingFinished"`
}

// progressWriter receives chunked machine-readable FFmpeg records. It keeps
// only one bounded line and one record, and never blocks on a slow consumer.
type progressWriter struct {
	line    []byte
	discard bool
	record  Progress
	update  func(Progress)
}

func (p *progressWriter) Write(data []byte) (int, error) {
	for _, c := range data {
		if c == '\n' {
			if !p.discard {
				p.parse(strings.TrimSpace(string(p.line)))
			}
			p.line = p.line[:0]
			p.discard = false
		} else if !p.discard {
			if len(p.line) == 4096 {
				p.discard = true
			} else {
				p.line = append(p.line, c)
			}
		}
	}
	return len(data), nil
}

func (p *progressWriter) parse(line string) {
	key, value, ok := strings.Cut(line, "=")
	if !ok {
		return
	}
	n, _ := strconv.ParseInt(value, 10, 64)
	switch key {
	case "out_time_us":
		if n >= 0 {
			p.record.ProcessedSeconds = float64(n) / 1e6
		}
	case "frame":
		p.record.Frame = n
	case "total_size":
		p.record.Bytes = n
	case "speed":
		p.record.Speed = value
	case "progress":
		p.record.EncodingFinished = value == "end"
		if p.record.ExpectedSeconds > 0 {
			p.record.Fraction = min(1, max(0, p.record.ProcessedSeconds/p.record.ExpectedSeconds))
		}
		p.update(p.record)
		p.record = Progress{ExpectedSeconds: p.record.ExpectedSeconds}
	}
}

func (s *Service) ffmpegRun(ctx context.Context, opts outputOptions, args ...string) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	flags := []string{"-hide_banner", "-nostdin", "-loglevel", "error", "-n", "-nostats", "-stats_period", "0.5", "-progress", "pipe:1"}
	progress := &progressWriter{record: Progress{ExpectedSeconds: opts.expected}, update: func(p Progress) {
		if opts.limit > 0 && p.Bytes >= opts.limit {
			cancel(ErrOutputLimit)
		}
		if opts.progress != nil {
			select {
			case opts.progress <- p:
			default:
			}
		}
	}}
	if opts.limit > 0 {
		// -fs is a backstop; buffered writes may exceed the requested size.
		// Unknown duration cannot be checked for successful early termination.
		if opts.expected > 0 {
			args = append(append(append([]string{}, args[:len(args)-1]...), "-fs", strconv.FormatInt(opts.limit, 10)), args[len(args)-1])
		}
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
					if st, err := os.Stat(opts.path); err == nil && st.Size() >= opts.limit {
						cancel(ErrOutputLimit)
						return
					}
				}
			}
		}()
		defer func() { cancel(nil); <-done }()
	}
	err := s.runOutputDir(ctx, s.processTimeout, s.ffmpeg, progress, opts.dir, append(flags, args...)...)
	if cause := context.Cause(ctx); cause != nil {
		return cause
	}
	if opts.limit > 0 {
		if st, statErr := os.Stat(opts.path); statErr == nil && st.Size() >= opts.limit {
			return ErrOutputLimit
		}
	}
	return err
}

// HasASS checks for the compiled-in subtitle renderer without starting a render.
func (s *Service) HasASS(ctx context.Context) bool {
	b, err := s.run(ctx, s.probeTimeout, s.ffmpeg, true, "-hide_banner", "-filters")
	if err != nil {
		return false
	}
	for _, line := range strings.Split(string(b), "\n") {
		f := strings.Fields(line)
		if len(f) >= 3 && f[1] == "ass" && f[2] == "V->V" {
			return true
		}
	}
	return false
}

// Capabilities reports compiled-in features, not a successful GPU encode test.
type Capabilities struct {
	FFmpegVersion        string   `json:"ffmpegVersion"`
	FFprobeVersion       string   `json:"ffprobeVersion"`
	VideoEncoders        []string `json:"videoEncoders"`
	AudioEncoders        []string `json:"audioEncoders"`
	HardwareAccelerators []string `json:"hardwareAccelerators"`
	SoftwareH264         bool     `json:"softwareH264"`
	SoftwareAAC          bool     `json:"softwareAAC"`
}

func (s *Service) Capabilities(ctx context.Context) (Capabilities, error) {
	var c Capabilities
	for _, v := range []struct {
		binary string
		target *string
	}{{s.ffmpeg, &c.FFmpegVersion}, {s.ffprobe, &c.FFprobeVersion}} {
		out, err := s.run(ctx, s.probeTimeout, v.binary, true, "-version")
		if err != nil {
			return c, err
		}
		*v.target = strings.TrimSpace(strings.SplitN(string(out), "\n", 2)[0])
	}
	out, err := s.run(ctx, s.probeTimeout, s.ffmpeg, true, "-hide_banner", "-encoders")
	if err != nil {
		return c, err
	}
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) < 2 || len(f[0]) != 6 || f[1] == "=" {
			continue
		}
		switch f[0][0] {
		case 'V':
			c.VideoEncoders = append(c.VideoEncoders, f[1])
			c.SoftwareH264 = c.SoftwareH264 || f[1] == "libx264"
		case 'A':
			c.AudioEncoders = append(c.AudioEncoders, f[1])
			c.SoftwareAAC = c.SoftwareAAC || f[1] == "aac"
		}
	}
	out, err = s.run(ctx, s.probeTimeout, s.ffmpeg, true, "-hide_banner", "-hwaccels")
	if err != nil {
		return c, err
	}
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		if line != "" && !strings.HasSuffix(line, ":") {
			c.HardwareAccelerators = append(c.HardwareAccelerators, line)
		}
	}
	return c, nil
}
