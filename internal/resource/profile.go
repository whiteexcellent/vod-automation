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
	Profile                string `json:"profile"`
	DownloadBytesPerSecond int64  `json:"download_bytes_per_second"`
	UploadBytesPerSecond   int64  `json:"upload_bytes_per_second"`
}

type Plan struct {
	Settings
	Threads int `json:"threads"`
}

func Default() Settings { return Settings{Profile: "balanced"} }

func ValidRate(rate int64) bool {
	return rate == 0 || (rate >= MinRate && rate <= MaxRate)
}

func (s Settings) Validate() error {
	switch s.Profile {
	case "eco", "balanced", "performance":
	default:
		return ErrInvalid
	}
	if !ValidRate(s.DownloadBytesPerSecond) || !ValidRate(s.UploadBytesPerSecond) {
		return ErrInvalid
	}
	return nil
}

func (s Settings) Plan() Plan {
	threads := 2
	switch s.Profile {
	case "eco":
		threads = 1
	case "performance":
		threads = 8
	}
	return Plan{Settings: s, Threads: max(1, min(threads, runtime.NumCPU()))}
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
