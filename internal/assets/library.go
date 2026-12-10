// Package assets stores media in an application-owned directory. The original
// bytes are copied with a bounded buffer and become visible only after fsync.
package assets

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/whiteexcellent/vod-automation/internal/jobs"
)

var ErrSpace = errors.New("insufficient free disk space")
var ErrBusy = errors.New("another import is in progress")

const MiB int64 = 1024 * 1024

type Library struct {
	Root     *os.Root
	Path     string
	Store    *jobs.Store
	Reserve  int64
	MaxBytes int64
	slot     chan struct{}
}

func Open(path string, store *jobs.Store, reserve, maxBytes int64) (*Library, error) {
	if reserve < 0 || maxBytes < 1 || !filepath.IsAbs(path) {
		return nil, jobs.ErrInvalid
	}
	if err := os.MkdirAll(path, 0700); err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(path)
	if err != nil {
		return nil, err
	}
	return &Library{Root: root, Path: path, Store: store, Reserve: reserve, MaxBytes: maxBytes, slot: make(chan struct{}, 1)}, nil
}
func (l *Library) Close() error               { return l.Root.Close() }
func (l *Library) FreeBytes() (uint64, error) { return freeBytes(l.Path) }

// Acquire serializes disk-intensive imports and exports in one core.
func (l *Library) Acquire(ctx context.Context) (func(), error) {
	select {
	case l.slot <- struct{}{}:
		return func() { <-l.slot }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

var allowed = map[string]string{
	".mp4": "video/mp4", ".mkv": "video/x-matroska", ".mov": "video/quicktime", ".webm": "video/webm",
	".ts": "video/mp2t", ".mp3": "audio/mpeg", ".m4a": "audio/mp4", ".wav": "audio/wav",
	".png": "image/png", ".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".webp": "image/webp",
}

func MediaType(name string) string {
	if t, ok := allowed[strings.ToLower(filepath.Ext(name))]; ok {
		return t
	}
	return "application/octet-stream"
}

func (l *Library) Import(ctx context.Context, name string, size int64, reader io.Reader) (jobs.Asset, error) {
	// Browser names may use either separator. Keep the display name only.
	name = filepath.Base(strings.ReplaceAll(name, "\\", "/"))
	ext := strings.ToLower(filepath.Ext(name))
	if _, ok := allowed[ext]; !ok || len(name) > 200 || size < 1 || size > l.MaxBytes {
		return jobs.Asset{}, jobs.ErrInvalid
	}
	select {
	case l.slot <- struct{}{}:
		defer func() { <-l.slot }()
	default:
		return jobs.Asset{}, ErrBusy
	}
	free, err := l.FreeBytes()
	if err != nil {
		return jobs.Asset{}, err
	}
	if free < uint64(l.Reserve) || uint64(size) > free-uint64(l.Reserve) {
		return jobs.Asset{}, ErrSpace
	}
	var random [16]byte
	if _, err = rand.Read(random[:]); err != nil {
		return jobs.Asset{}, err
	}
	id := hex.EncodeToString(random[:])
	final := id + ext
	partial := id + ".partial"
	file, err := l.Root.OpenFile(partial, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return jobs.Asset{}, err
	}
	defer file.Close()
	defer l.Root.Remove(partial)
	hash := sha256.New()
	// Read exactly the announced length plus one byte, detecting an oversized
	// body without allocating based on the requested content length.
	n, err := io.CopyBuffer(io.MultiWriter(file, hash), io.LimitReader(&contextReader{ctx: ctx, r: reader}, size+1), make([]byte, 64*1024))
	if err != nil {
		return jobs.Asset{}, err
	}
	if n != size {
		return jobs.Asset{}, fmt.Errorf("%w: body length does not match declaration", jobs.ErrInvalid)
	}
	if err = ctx.Err(); err != nil {
		return jobs.Asset{}, err
	}
	if err = file.Sync(); err != nil {
		return jobs.Asset{}, err
	}
	if err = file.Close(); err != nil {
		return jobs.Asset{}, err
	}
	// A hard link publishes without overwriting a pre-existing file.
	if err = l.Root.Link(partial, final); err != nil {
		return jobs.Asset{}, err
	}
	// If the metadata commit fails, leave the new unreferenced file in place.
	// An explicit recovery tool may inspect it; never delete on ambiguous commit.
	return l.Store.AddAsset(ctx, jobs.Asset{ID: id, Name: name, Filename: final, Bytes: n, SHA256: hex.EncodeToString(hash.Sum(nil))})
}

type contextReader struct {
	ctx context.Context
	r   io.Reader
}

func (r *contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(p)
}

func (l *Library) OpenAsset(ctx context.Context, id string) (jobs.Asset, *os.File, error) {
	a, err := l.Store.Asset(ctx, id)
	if err != nil {
		return jobs.Asset{}, nil, err
	}
	file, err := l.Root.Open(a.Filename)
	if err != nil {
		return jobs.Asset{}, nil, err
	}
	st, err := file.Stat()
	if err != nil || !st.Mode().IsRegular() || st.Size() != a.Bytes {
		file.Close()
		if err == nil {
			err = errors.New("asset size or type changed")
		}
		return jobs.Asset{}, nil, err
	}
	return a, file, nil
}

// LocalPath is for approved adapters such as FFmpeg, never an arbitrary API
// filesystem path. Validate the asset record and reject symlink substitutions.
func (l *Library) LocalPath(ctx context.Context, id string) (string, error) {
	a, f, err := l.OpenAsset(ctx, id)
	if err != nil {
		return "", err
	}
	defer f.Close()
	p := filepath.Join(l.Path, a.Filename)
	st, err := os.Lstat(p)
	if err != nil {
		return "", err
	}
	if !st.Mode().IsRegular() {
		return "", errors.New("asset is not a regular local file")
	}
	return p, nil
}

// VerifyIntegrity checks the recorded digest using bounded memory.
func (l *Library) VerifyIntegrity(ctx context.Context, id string) error {
	a, f, err := l.OpenAsset(ctx, id)
	if err != nil {
		return err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.CopyBuffer(h, &contextReader{ctx: ctx, r: f}, make([]byte, 64*1024))
	if err != nil {
		return err
	}
	if n != a.Bytes || hex.EncodeToString(h.Sum(nil)) != a.SHA256 {
		return errors.New("asset integrity check failed")
	}
	return nil
}

// RegisterExport registers the already-published, immutable output of a job.
func (l *Library) RegisterExport(ctx context.Context, id, name string) (jobs.Asset, error) {
	return l.RegisterGenerated(ctx, id, name, ".mp4", "")
}

// RegisterGenerated publishes metadata only after validating the generated
// file and (if provided) matching its independently computed download digest.
func (l *Library) RegisterGenerated(ctx context.Context, id, name, ext, expectedSHA string) (jobs.Asset, error) {
	if len(id) != 32 {
		return jobs.Asset{}, jobs.ErrInvalid
	}
	if _, err := hex.DecodeString(id); err != nil {
		return jobs.Asset{}, jobs.ErrInvalid
	}
	if _, ok := allowed[ext]; !ok || len(name) > 200 {
		return jobs.Asset{}, jobs.ErrInvalid
	}
	final := id + ext
	f, err := l.Root.Open(final)
	if err != nil {
		return jobs.Asset{}, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return jobs.Asset{}, err
	}
	if !st.Mode().IsRegular() || st.Size() < 1 {
		return jobs.Asset{}, jobs.ErrInvalid
	}
	h := sha256.New()
	n, err := io.CopyBuffer(h, &contextReader{ctx: ctx, r: f}, make([]byte, 64*1024))
	if err != nil {
		return jobs.Asset{}, err
	}
	if n != st.Size() {
		return jobs.Asset{}, errors.New("export size changed during verification")
	}
	digest := hex.EncodeToString(h.Sum(nil))
	if expectedSHA != "" && digest != expectedSHA {
		return jobs.Asset{}, errors.New("generated file digest mismatch")
	}
	return l.Store.AddAsset(ctx, jobs.Asset{ID: id, Name: name, Filename: final, Bytes: n, SHA256: digest})
}
