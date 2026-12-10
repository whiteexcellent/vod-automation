package core

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"path/filepath"
	"strings"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/download"
	"github.com/whiteexcellent/vod-automation/internal/jobs"
	"github.com/whiteexcellent/vod-automation/internal/resource"
)

type downloadPayload struct {
	URL            string `json:"url"`
	Name           string `json:"name"`
	BytesPerSecond int64  `json:"bytes_per_second,omitempty"`
}

func validateDownload(p downloadPayload) error {
	if len(p.Name) > 180 || p.Name != filepath.Base(strings.ReplaceAll(p.Name, "\\", "/")) || p.BytesPerSecond < 0 || p.BytesPerSecond > 1<<30 {
		return jobs.ErrInvalid
	}
	switch strings.ToLower(filepath.Ext(p.Name)) {
	case ".mp4", ".mkv", ".mov", ".webm", ".ts":
	default:
		return jobs.ErrInvalid
	}
	if download.ValidateURL(p.URL, false) != nil {
		return jobs.ErrInvalid
	}
	return nil
}
func validateHLSDownload(p downloadPayload) error {
	if len(p.Name) > 180 || p.Name != filepath.Base(strings.ReplaceAll(p.Name, "\\", "/")) || !strings.EqualFold(filepath.Ext(p.Name), ".ts") || p.BytesPerSecond < 0 || p.BytesPerSecond > 1<<30 || download.ValidateHLSURL(p.URL) != nil {
		return jobs.ErrInvalid
	}
	return nil
}
func (m MediaJobs) download(ctx context.Context, j jobs.Job, progress func(int) error) jobs.Outcome {
	var p downloadPayload
	hls := j.Kind == "media_hls_download"
	validate := validateDownload
	if hls {
		validate = validateHLSDownload
	}
	if strictJSON(j.Payload, &p) != nil || validate(p) != nil {
		return fail(jobs.ErrInvalid)
	}
	settings, err := m.Library.Store.Resources(ctx)
	if err != nil {
		return fail(err)
	}
	release, err := m.Library.Acquire(ctx)
	if err != nil {
		return fail(err)
	}
	defer release()
	free, err := m.Library.FreeBytes()
	if err != nil {
		return fail(err)
	}
	reserve := uint64(m.Library.Reserve)
	if free <= reserve {
		return jobs.Outcome{State: jobs.WaitingSpace, Message: "Insufficient disk space for download."}
	}
	maxBytes := min(m.Library.MaxBytes, int64(min(free-reserve, uint64(math.MaxInt64))))
	ext := strings.ToLower(filepath.Ext(p.Name))
	dest := filepath.Join(m.Library.Path, j.ID+ext)
	if err = progress(5); err != nil {
		return fail(err)
	}
	downloadCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := make(chan struct{})
	done := make(chan bool, 1)
	go func() {
		t := time.NewTicker(time.Second)
		defer t.Stop()
		for {
			select {
			case <-stop:
				done <- false
				return
			case <-downloadCtx.Done():
				done <- false
				return
			case <-t.C:
				free, e := m.Library.FreeBytes()
				if e != nil || free < reserve {
					cancel()
					done <- true
					return
				}
			}
		}
	}()
	request := download.Request{URL: p.URL, Destination: dest, MaxBytes: maxBytes, BytesPerSecond: resource.Limit(settings.DownloadBytesPerSecond, p.BytesPerSecond)}
	var got download.Result
	var variant download.HLSResult
	if hls {
		variant, err = download.DownloadHLS(downloadCtx, request)
		got = variant.Result
	} else {
		got, err = download.Download(downloadCtx, request)
	}
	close(stop)
	low := <-done
	if err != nil {
		if low || (errors.Is(err, download.ErrTooLarge) && maxBytes < m.Library.MaxBytes) {
			return jobs.Outcome{State: jobs.WaitingSpace, Message: "Download stopped at the disk reserve."}
		}
		return fail(err)
	}
	// A complete HTTP response is not proof of a playable VOD.
	info, err := m.Engine.Probe(ctx, dest)
	if err != nil || info.DurationSeconds <= 0 || info.SizeBytes != got.Bytes {
		return jobs.Outcome{State: jobs.NeedsReview, Message: "Downloaded file did not pass media verification; not registered."}
	}
	v, ok := info.Video()
	if !ok {
		return jobs.Outcome{State: jobs.NeedsReview, Message: "Downloaded file has no video; not registered."}
	}
	if hls {
		duration := float64(variant.DurationMS) / 1000
		if duration <= 0 || math.Abs(info.DurationSeconds-duration) > max(1.0, duration*0.01) || (variant.Width > 0 && variant.Width != v.Width) || (variant.Height > 0 && variant.Height != v.Height) || (variant.FPS > 0 && (v.FPS() <= 0 || math.Abs(v.FPS()-variant.FPS) > max(0.1, variant.FPS*0.02))) {
			return jobs.Outcome{State: jobs.NeedsReview, Message: "HLS output did not match declared duration or variant quality; not registered."}
		}
	}
	a, err := m.Library.RegisterGenerated(ctx, j.ID, p.Name, ext, got.SHA256)
	if err != nil {
		return jobs.Outcome{State: jobs.NeedsReview, Message: "Downloaded file exists but could not be registered."}
	}
	info.Path = ""
	result := map[string]any{"asset": a, "source": info, "reencoded": false, "content_type": got.ContentType}
	if hls {
		result["hls"] = map[string]any{"segments": variant.Segments, "duration_ms": variant.DurationMS, "advertised_width": variant.Width, "advertised_height": variant.Height, "advertised_fps": variant.FPS, "advertised_bandwidth": variant.Bandwidth}
	}
	data, err := json.Marshal(result)
	if err != nil {
		return fail(errors.New("could not serialize verified media report"))
	}
	return jobs.Outcome{State: jobs.Succeeded, Result: data}
}
