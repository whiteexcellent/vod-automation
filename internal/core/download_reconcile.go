package core

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/whiteexcellent/vod-automation/internal/assets"
	"github.com/whiteexcellent/vod-automation/internal/jobs"
	"github.com/whiteexcellent/vod-automation/internal/media"
)

var ErrNoCompletedDownload = errors.New("no completed local download exists to reconcile")

// DownloadReconciler verifies a completed local download after a crash without
// issuing another provider request. Only a verified result can be committed.
type DownloadReconciler func(context.Context, jobs.Job) (json.RawMessage, error)

type hashContextReader struct {
	ctx context.Context
	r   io.Reader
}

func (r hashContextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(p)
}

func hashOpenAsset(ctx context.Context, file *os.File) (string, int64, error) {
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return "", 0, err
	}
	h := sha256.New()
	n, err := io.CopyBuffer(h, hashContextReader{ctx: ctx, r: file}, make([]byte, 64*1024))
	if err != nil {
		return "", n, err
	}
	if _, err = file.Seek(0, io.SeekStart); err != nil {
		return "", n, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

// NewDownloadReconciler accepts a narrow probe function so the Core can use
// its configured FFprobe service while tests can inject a deterministic probe.
func NewDownloadReconciler(library *assets.Library, probe func(context.Context, string) (media.MediaInfo, error)) DownloadReconciler {
	if library == nil || probe == nil {
		return nil
	}
	return func(ctx context.Context, j jobs.Job) (json.RawMessage, error) {
		if j.State != jobs.NeedsReview || (j.Kind != "media_download" && j.Kind != "media_hls_download") {
			return nil, jobs.ErrConflict
		}
		var p downloadPayload
		hls := j.Kind == "media_hls_download"
		validate := validateDownload
		if hls {
			validate = validateHLSDownload
		}
		if strictJSON(j.Payload, &p) != nil || validate(p) != nil || len(j.ID) != 32 {
			return nil, jobs.ErrInvalid
		}
		if _, err := hex.DecodeString(j.ID); err != nil {
			return nil, jobs.ErrInvalid
		}
		release, err := library.Acquire(ctx)
		if err != nil {
			return nil, err
		}
		defer release()

		ext := strings.ToLower(filepath.Ext(p.Name))
		filename := j.ID + ext
		path := filepath.Join(library.Path, filename)
		asset, assetErr := library.Store.Asset(ctx, j.ID)
		if assetErr != nil && !errors.Is(assetErr, jobs.ErrNotFound) {
			return nil, assetErr
		}
		if errors.Is(assetErr, jobs.ErrNotFound) {
			if hls {
				// HLS quality is compared with the advertised variant before the
				// original handler registers an asset. An absent final file is
				// not reconciliation evidence; an existing unregistered file
				// lacks the original variant proof. Never redownload here.
				f, openErr := library.Root.Open(filename)
				if openErr != nil && os.IsNotExist(openErr) {
					return nil, ErrNoCompletedDownload
				}
				if openErr != nil {
					return nil, jobs.ErrConflict
				}
				_ = f.Close()
				return nil, jobs.ErrConflict
			}
		} else if asset.Filename != filename || asset.Name != p.Name || asset.Bytes < 1 || len(asset.SHA256) != 64 {
			return nil, jobs.ErrConflict
		}

		var file *os.File
		if errors.Is(assetErr, jobs.ErrNotFound) {
			file, err = library.Root.Open(filename)
		} else {
			asset, file, err = library.OpenAsset(ctx, j.ID)
		}
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if errors.Is(assetErr, jobs.ErrNotFound) && os.IsNotExist(err) {
				return nil, ErrNoCompletedDownload
			}
			return nil, jobs.ErrConflict
		}
		defer file.Close()
		openedInfo, err := file.Stat()
		if err != nil || !openedInfo.Mode().IsRegular() || openedInfo.Size() < 1 {
			return nil, jobs.ErrConflict
		}
		pathInfo, err := os.Lstat(path)
		if err != nil || !pathInfo.Mode().IsRegular() || !os.SameFile(openedInfo, pathInfo) {
			return nil, jobs.ErrConflict
		}

		digest, size, err := hashOpenAsset(ctx, file)
		if err != nil || size != openedInfo.Size() {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, jobs.ErrConflict
		}
		if !errors.Is(assetErr, jobs.ErrNotFound) && (size != asset.Bytes || digest != asset.SHA256) {
			return nil, jobs.ErrConflict
		}

		info, err := probe(ctx, path)
		if err != nil || info.SizeBytes != size || info.DurationSeconds <= 0 {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, jobs.ErrConflict
		}
		if _, ok := info.Video(); !ok {
			return nil, jobs.ErrConflict
		}
		pathInfo, err = os.Lstat(path)
		if err != nil || !pathInfo.Mode().IsRegular() || !os.SameFile(openedInfo, pathInfo) {
			return nil, jobs.ErrConflict
		}
		afterDigest, afterSize, err := hashOpenAsset(ctx, file)
		if err != nil || afterSize != size || afterDigest != digest {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, jobs.ErrConflict
		}

		if errors.Is(assetErr, jobs.ErrNotFound) {
			asset, err = library.RegisterGenerated(ctx, j.ID, p.Name, ext, digest)
			if err != nil {
				return nil, err
			}
		}
		info.Path = ""
		result, err := json.Marshal(map[string]any{
			"asset":        asset,
			"source":       info,
			"reencoded":    false,
			"content_type": assets.MediaType(p.Name),
			"reconciled":   true,
		})
		if err != nil {
			return nil, jobs.ErrInvalid
		}
		return result, nil
	}
}
