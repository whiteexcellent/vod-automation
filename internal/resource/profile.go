// Package resource defines conservative per-job resource settings. Profiles
// change concurrency limits, not source resolution, FPS or quality.
package resource

import (
	"context"
	"errors"
	"io"
	"runtime"
	"time"
)

const MinRate int64 = 64 << 10
const MaxRate int64 = 1 << 30

var ErrInvalid = errors.New("invalid resource profile or transfer limit")

type Settings struct {
	Profile                string           `json:"profile"`
	DownloadBytesPerSecond int64            `json:"download_bytes_per_second"`
	UploadBytesPerSecond   int64            `json:"upload_bytes_per_second"`
	Custom                 CustomSettings   `json:"custom,omitzero"`
	Transfer               TransferSettings `json:"transfer,omitzero"`
}

const MaxThreads = 8
const MaxConcurrentJobs = 8

// CustomSettings is kept when switching presets. Zero values select the
// conservative defaults. ProxyHeight is an explicit proxy-only preference;
// it must never change the resolution or FPS of source media or final exports.
type CustomSettings struct {
	Threads         int    `json:"threads,omitempty"`
	ConcurrentJobs  int    `json:"concurrent_jobs,omitempty"`
	ProcessPriority string `json:"process_priority,omitempty"`
	ProxyHeight     int    `json:"proxy_height,omitempty"`
}

type Plan struct {
	Settings
	Threads         int    `json:"threads"`
	ConcurrentJobs  int    `json:"concurrent_jobs"`
	ProcessPriority string `json:"process_priority"`
	ProxyHeight     int    `json:"proxy_height"`
}

func Default() Settings { return Settings{Profile: "balanced"} }

func ValidRate(rate int64) bool {
	return rate == 0 || (rate >= MinRate && rate <= MaxRate)
}

func (s Settings) Validate() error {
	if err := s.validateBase(); err != nil {
		return err
	}
	_, err := s.Transfer.location()
	return err
}

func (s Settings) validateBase() error {
	switch s.Profile {
	case "eco", "balanced", "performance", "custom":
	default:
		return ErrInvalid
	}
	if !ValidRate(s.DownloadBytesPerSecond) || !ValidRate(s.UploadBytesPerSecond) {
		return ErrInvalid
	}
	c := s.Custom
	if c.Threads < 0 || c.Threads > MaxThreads || c.ConcurrentJobs < 0 || c.ConcurrentJobs > MaxConcurrentJobs {
		return ErrInvalid
	}
	switch c.ProcessPriority {
	case "", "normal", "below_normal", "idle":
	default:
		return ErrInvalid
	}
	switch c.ProxyHeight {
	case 0, 360, 480, 720, 1080:
	default:
		return ErrInvalid
	}
	return nil
}

// Plan derives requested resource limits, not an assertion that a scheduler
// or operating system implements every preference. Existing presets retain
// their thread limits and the single-job default. Validate before persisting.
func (s Settings) Plan() Plan {
	threads := 2
	p := Plan{Settings: s, ConcurrentJobs: 1, ProcessPriority: "normal"}
	switch s.Profile {
	case "eco":
		threads = 1
	case "performance":
		threads = MaxThreads
	case "custom":
		if s.validateBase() == nil {
			if s.Custom.Threads != 0 {
				threads = s.Custom.Threads
			}
			if s.Custom.ConcurrentJobs != 0 {
				p.ConcurrentJobs = s.Custom.ConcurrentJobs
			}
			if s.Custom.ProcessPriority != "" {
				p.ProcessPriority = s.Custom.ProcessPriority
			}
			p.ProxyHeight = s.Custom.ProxyHeight
		}
	}
	p.Threads = max(1, min(threads, runtime.NumCPU()))
	return p
}

// Limit combines a global cap and an optional per-job cap, taking the tighter
// positive rate. Zero means unlimited, never an override of a positive cap.
func Limit(global, job int64) int64 {
	if global == 0 {
		return job
	}
	if job == 0 {
		return global
	}
	return min(global, job)
}

type pacedReader struct {
	ctx  context.Context
	r    io.Reader
	rate int64
}

// Reader paces a request body without buffering the media. The caller must
// preserve Content-Length. Cancellation interrupts a pending pace delay.
func Reader(ctx context.Context, r io.Reader, rate int64) io.Reader {
	if rate <= 0 {
		return r
	}
	return &pacedReader{ctx: ctx, r: r, rate: rate}
}
func (r *pacedReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	p = p[:min(len(p), 64<<10)]
	n, err := r.r.Read(p)
	if n == 0 {
		return n, err
	}
	delay := time.Duration(int64(n) * int64(time.Second) / r.rate)
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-r.ctx.Done():
		return 0, r.ctx.Err()
	case <-timer.C:
		return n, err
	}
}
