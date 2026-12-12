package media

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// A preview is a disposable derivative. It is never an export replacement.
const (
	MaxProxyDuration          = 10 * time.Minute
	MaxProxyOutputBytes int64 = 256 << 20
	MaxProxyOffset            = 7 * 24 * time.Hour
)

var ErrProxyEvidence = errors.New("existing or uncertain preview artifact requires review")

type ProxyRequest struct {
	Input, Output  string
	Height         int
	Start, End     time.Duration // End=0 means EOF, subject to MaxProxyDuration.
	Threads        int
	MaxOutputBytes int64
	Progress       chan<- Progress
	// Called after verification and fsync, immediately before no-overwrite publication.
	BeforePublish func(context.Context) error
}

type ProxyReport struct {
	ProfileHeight           int       `json:"profileHeight"`
	StartMS                 int64     `json:"startMS"`
	EndMS                   int64     `json:"endMS"`
	ExpectedDurationSeconds float64   `json:"expectedDurationSeconds"`
	Input                   MediaInfo `json:"input"`
	Output                  MediaInfo `json:"output"`
	OutputSHA256            string    `json:"outputSha256"`
	AudioVideoTiming        *AVTiming `json:"audioVideoTiming,omitempty"`
	Reencoded               bool      `json:"reencoded"`
	CadenceMode             string    `json:"cadenceMode"`
	Threads                 int       `json:"threads"`
	Warnings                []string  `json:"warnings,omitempty"`
}

// ProxyWorkspaceName is stable for a given output identity. A stale workspace
// is evidence of an interrupted operation, never an invitation to overwrite.
func ProxyWorkspaceName(output string) string {
	return ".vod-media-proxy-" + filepath.Base(output)
}

func proxyGeometry(v Stream, height int) (int, int, error) {
	if v.Width < 2 || v.Height < 2 || v.Width > 8192 || v.Height > 8192 ||
		v.HDRorWideGamut() || v.RotationDegrees != 0 {
		return 0, 0, errors.New("preview requires an unrotated SDR video up to 8192x8192")
	}
	sar := 1.0
	if v.SampleAspectRatio != "" && v.SampleAspectRatio != "N/A" && v.SampleAspectRatio != "0:1" {
		sar = rationalRate(strings.ReplaceAll(v.SampleAspectRatio, ":", "/"))
		if sar <= 0 || sar > 16 {
			return 0, 0, errors.New("unsupported source sample aspect ratio")
		}
	}
	w, h := float64(v.Width)*sar, float64(v.Height)
	// Bound both axes, preserve display aspect ratio, and never increase
	// either display dimension. Portrait media uses the transposed box.
	maxW, maxH := float64(height*16/9), float64(height)
	if w < h {
		maxW, maxH = maxH, maxW
	}
	ratio := min(1.0, maxW/w, maxH/h)
	width, outHeight := int(math.Floor(w*ratio/2))*2, int(math.Floor(h*ratio/2))*2
	if width < 2 || outHeight < 2 {
		return 0, 0, errors.New("unsupported preview aspect ratio")
	}
	return width, outHeight, nil
}

func proxyRange(req ProxyRequest, input MediaInfo) (time.Duration, error) {
	if input.DurationSeconds <= 0 || input.DurationSeconds > MaxProxyOffset.Seconds() ||
		req.Start < 0 || req.Start > MaxProxyOffset || req.End < 0 || req.End > MaxProxyOffset {
		return 0, errors.New("preview needs a known source duration and a valid local range")
	}
	duration := time.Duration(math.Round(input.DurationSeconds * float64(time.Second)))
	end := req.End
	if end == 0 {
		end = duration
	}
	if end > duration {
		// The API uses milliseconds; permit only its rounding error.
		if end-duration > time.Millisecond {
			return 0, errors.New("preview ends beyond source duration")
		}
		end = duration
	}
	if end <= req.Start || end-req.Start < 100*time.Millisecond || end-req.Start > MaxProxyDuration {
		return 0, errors.New("preview interval must be 100ms to 10 minutes")
	}
	return end, nil
}

func (s *Service) Proxy(ctx context.Context, req ProxyRequest) (report ProxyReport, retErr error) {
	if (req.Height != 360 && req.Height != 540) || req.Threads < 0 || req.Threads > 4 ||
		req.MaxOutputBytes <= 0 || req.MaxOutputBytes > MaxProxyOutputBytes ||
		strings.ToLower(filepath.Ext(req.Output)) != ".mp4" {
		return report, errors.New("invalid preview profile, resource limit, or output format")
	}
	ctx, cancel := context.WithTimeout(ctx, min(s.processTimeout, MaxProxyDuration))
	defer cancel()
	if err := ctx.Err(); err != nil {
		return report, err
	}
	// Inspect destination before creating any workspace, and classify existing
	// files, directories and symlinks as ambiguous evidence.
	if _, err := os.Lstat(req.Output); err == nil {
		return report, ErrProxyEvidence
	} else if !os.IsNotExist(err) {
		return report, err
	}
	target, err := outputPath(req.Output)
	if err != nil {
		return report, err
	}
	work := filepath.Join(filepath.Dir(target), ProxyWorkspaceName(target))
	if _, err := os.Lstat(work); err == nil {
		return report, ErrProxyEvidence
	} else if !os.IsNotExist(err) {
		return report, err
	}
	input, err := s.Probe(ctx, req.Input)
	if err != nil {
		return report, err
	}
	end, err := proxyRange(req, input)
	if err != nil {
		return report, err
	}
	video, ok := input.Video()
	if !ok {
		return report, errors.New("preview requires a video stream")
	}
	width, height, err := proxyGeometry(video, req.Height)
	if err != nil {
		return report, err
	}
	threads := req.Threads
	if threads == 0 {
		threads = 2
	}
	report = ProxyReport{
		ProfileHeight: req.Height, StartMS: req.Start.Milliseconds(),
		EndMS:                   int64(math.Round(float64(end) / float64(time.Millisecond))),
		ExpectedDurationSeconds: (end - req.Start).Seconds(), Input: input,
		Reencoded: true, CadenceMode: "passthrough", Threads: threads,
		Warnings: []string{"Preview is a low-resolution derivative and is not a replacement for the original."},
	}
	if err := os.Mkdir(work, 0700); err != nil {
		if os.IsExist(err) {
			return report, ErrProxyEvidence
		}
		return report, err
	}
	temp := filepath.Join(work, "output.mp4")
	defer func() {
		// Remove only the known file and our own now-empty directory.
		// Never delete an unexpected directory tree or a prior attempt.
		e := os.Remove(temp)
		if os.IsNotExist(e) {
			e = nil
		}
		if dirErr := os.Remove(work); dirErr != nil {
			e = errors.Join(e, dirErr)
		}
		if e != nil {
			retErr = errors.Join(retErr, ErrProxyEvidence, e)
		}
	}()

	threadArg := strconv.Itoa(threads)
	args := []string{"-threads", threadArg, "-filter_threads", threadArg}
	args = append(args, inputRestrictions()...)
	if req.Start > 0 {
		args = append(args, "-ss", seconds(req.Start))
	}
	args = append(args, "-i", input.Path, "-t", seconds(end-req.Start), "-map", fmt.Sprintf("0:%d", video.Index),
		"-vf", fmt.Sprintf("scale=%d:%d:flags=lanczos,setsar=1", width, height),
		"-c:v", "libx264", "-preset", "veryfast", "-crf", "24", "-pix_fmt", "yuv420p",
		"-threads:v", threadArg, "-fps_mode:v", "passthrough", "-enc_time_base:v", "filter")
	rate, buffer := "1200k", "2400k"
	if req.Height == 540 {
		rate, buffer = "2000k", "4000k"
	}
	args = append(args, "-maxrate", rate, "-bufsize", buffer)
	if audio, hasAudio := input.Audio(); hasAudio {
		args = append(args, "-map", fmt.Sprintf("0:%d", audio.Index), "-c:a", "aac", "-b:a", "128k", "-threads:a", threadArg)
		if audio.Channels > 2 {
			args = append(args, "-ac", "2")
			report.Warnings = append(report.Warnings, "Preview downmixes the first audio stream to stereo.")
		}
	}
	if len(input.Streams) > 2 {
		report.Warnings = append(report.Warnings, "Preview includes only the primary video and first audio stream.")
	}
	args = append(args, "-map_metadata", "-1", "-map_chapters", "-1", "-sn", "-dn", "-movflags", "+faststart")
	if err := s.ffmpegRun(ctx, outputOptions{path: temp, limit: req.MaxOutputBytes, progress: req.Progress, expected: report.ExpectedDurationSeconds}, appendOutput(args, temp)...); err != nil {
		return report, err
	}
	output, err := s.Probe(ctx, temp)
	if err != nil {
		return report, fmt.Errorf("verify preview: %w", err)
	}
	v, ok := output.Video()
	if !ok || v.Codec != "h264" || v.Width != width || v.Height != height || v.PixelFormat != "yuv420p" || output.SizeBytes <= 0 || output.DurationSeconds <= 0 {
		return report, errors.New("preview output does not match its requested profile")
	}
	if output.SizeBytes >= req.MaxOutputBytes {
		return report, ErrOutputLimit
	}
	// FFmpeg can exit successfully after -fs stops it. A materially shortened
	// derivative is never published; account for frame/audio packet boundaries.
	tolerance := .12
	if fps := video.FPS(); fps > 0 {
		tolerance = max(tolerance, min(.25, 2/fps))
	}
	if delta := output.DurationSeconds - report.ExpectedDurationSeconds; delta < -tolerance {
		return report, fmt.Errorf("preview duration %.3fs is shorter than expected %.3fs: %w", output.DurationSeconds, report.ExpectedDurationSeconds, ErrOutputLimit)
	} else if delta > tolerance {
		return report, errors.New("preview duration exceeds requested interval")
	}
	if req.Start == 0 && end == time.Duration(math.Round(input.DurationSeconds*float64(time.Second))) && video.FrameCount > 0 &&
		v.FrameCount > 0 && video.FrameCount != v.FrameCount {
		return report, errors.New("preview changed the full source frame count")
	}
	if _, hasAudio := input.Audio(); hasAudio {
		if a, ok := output.Audio(); !ok || a.Codec != "aac" {
			return report, errors.New("preview is missing AAC audio")
		}
	}
	report.AudioVideoTiming = output.AudioVideoTiming()
	// Hash and sync the verified temporary bytes before publishing.
	f, err := os.OpenFile(temp, os.O_RDWR, 0)
	if err != nil {
		return report, err
	}
	h := sha256.New()
	n, hashErr := io.CopyBuffer(h, &proxyContextReader{ctx, f}, make([]byte, 64<<10))
	syncErr := f.Sync()
	closeErr := f.Close()
	if err = errors.Join(hashErr, syncErr, closeErr); err != nil {
		return report, err
	}
	if n != output.SizeBytes {
		return report, errors.New("preview changed while hashing")
	}
	report.OutputSHA256 = hex.EncodeToString(h.Sum(nil))
	if req.BeforePublish != nil {
		if err = req.BeforePublish(ctx); err != nil {
			return report, err
		}
	}
	if err = ctx.Err(); err != nil {
		return report, err
	}
	if err = publishFile(temp, target); err != nil {
		return report, errors.Join(ErrProxyEvidence, err)
	}
	output.Path = target
	report.Output = output
	return report, nil
}

type proxyContextReader struct {
	ctx context.Context
	r   io.Reader
}

func (r *proxyContextReader) Read(b []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(b)
}
