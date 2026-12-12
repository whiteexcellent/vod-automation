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
	// Catalog entries must be direct, application-generated regular files.
	// os.Root confines traversal, but alone does not prevent substitutions
	// with another regular file via an in-root symlink.
	if !isMediaFilename(a.Filename) || strings.TrimSuffix(a.Filename, filepath.Ext(a.Filename)) != a.ID {
		return jobs.Asset{}, nil, jobs.ErrConflict
	}
	entry, err := l.Root.Lstat(a.Filename)
	if err != nil {
		return jobs.Asset{}, nil, err
	}
	if !entry.Mode().IsRegular() || entry.Size() != a.Bytes {
		return jobs.Asset{}, nil, jobs.ErrConflict
	}
	file, err := l.Root.Open(a.Filename)
	if err != nil {
		return jobs.Asset{}, nil, err
	}
	st, err := file.Stat()
	if err != nil || !st.Mode().IsRegular() || st.Size() != a.Bytes || !os.SameFile(entry, st) {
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
	a, err := l.verifyGenerated(ctx, id, name, ext, expectedSHA)
	if err != nil {
		return jobs.Asset{}, err
	}
	return l.Store.AddAsset(ctx, a)
}

// RegisterGeneratedForJob verifies an exact download digest and then records
// the asset only while the original claimed payload and unexpired lease match.
func (l *Library) RegisterGeneratedForJob(ctx context.Context, j jobs.Job, name, ext, expectedSHA string, beforeCommit ...func(context.Context) error) (jobs.Asset, error) {
	if expectedSHA == "" || len(expectedSHA) != 64 || (j.Kind != "media_download" && j.Kind != "media_hls_download") {
		return jobs.Asset{}, jobs.ErrInvalid
	}
	if err := l.Store.CheckLeaseChecked(ctx, j); err != nil {
		return jobs.Asset{}, err
	}
	a, err := l.verifyGenerated(ctx, j.ID, name, ext, expectedSHA)
	if err != nil {
		return jobs.Asset{}, err
	}
	if a.Bytes > l.MaxBytes {
		return jobs.Asset{}, jobs.ErrInvalid
	}
	if err := checkGeneratedCommit(ctx, beforeCommit); err != nil {
		return jobs.Asset{}, err
	}
	return l.Store.AddAssetForJobChecked(ctx, j, a)
}

// RegisterGeneratedForRemoteJob registers a file produced by a remote-agent
// job. The remote coordinator owns the lease, so this path intentionally does
// not consult a local jobs row or lease token. A non-nil coordinator-backed
// check is required immediately before the local asset metadata commit.
func (l *Library) RegisterGeneratedForRemoteJob(ctx context.Context, id, name, ext, expectedSHA string, beforeCommit func(context.Context) error) (jobs.Asset, error) {
	if l == nil || l.Store == nil || ctx == nil || beforeCommit == nil || expectedSHA == "" || len(expectedSHA) != 64 {
		return jobs.Asset{}, jobs.ErrInvalid
	}
	a, err := l.verifyGenerated(ctx, id, name, ext, expectedSHA)
	if err != nil {
		return jobs.Asset{}, err
	}
	if a.Bytes > l.MaxBytes {
		return jobs.Asset{}, jobs.ErrInvalid
	}
	if err = checkGeneratedCommit(ctx, []func(context.Context) error{beforeCommit}); err != nil {
		return jobs.Asset{}, err
	}
	return l.Store.AddAsset(ctx, a)
}

// RegisterRenderedForJob binds a generated local MP4 to the original claim.
// A changed payload, late cancellation or expired lease leaves an unregistered artifact
// for review, not make an old worker's output available to dependent jobs.
func (l *Library) RegisterRenderedForJob(ctx context.Context, j jobs.Job, name, expectedSHA string) (jobs.Asset, error) {
	switch j.Kind {
	case "media_export", "chat_overlay", "composition_export", "multitrack_export", "multitrack_preview":
	default:
		return jobs.Asset{}, jobs.ErrInvalid
	}
	if expectedSHA != "" && len(expectedSHA) != 64 {
		return jobs.Asset{}, jobs.ErrInvalid
	}
	if err := l.Store.CheckLeaseChecked(ctx, j); err != nil {
		return jobs.Asset{}, err
	}
	a, err := l.verifyGenerated(ctx, j.ID, name, ".mp4", expectedSHA)
	if err != nil {
		return jobs.Asset{}, err
	}
	if a.Bytes > l.MaxBytes {
		return jobs.Asset{}, jobs.ErrInvalid
	}
	return l.Store.AddAssetForJobChecked(ctx, j, a)
}

// RegisterGeneratedForReview binds a verified publication to an unchanged,
// uncanceled download review snapshot, with the same digest and size checks.
func (l *Library) RegisterGeneratedForReview(ctx context.Context, j jobs.Job, name, ext, expectedSHA string, beforeCommit ...func(context.Context) error) (jobs.Asset, error) {
	if len(expectedSHA) != 64 || j.State != jobs.NeedsReview || j.CancelRequested || j.LeaseToken != "" || (j.Kind != "media_download" && j.Kind != "media_hls_download") {
		return jobs.Asset{}, jobs.ErrInvalid
	}
	a, err := l.verifyGenerated(ctx, j.ID, name, ext, expectedSHA)
	if err != nil {
		return jobs.Asset{}, err
	}
	if a.Bytes > l.MaxBytes {
		return jobs.Asset{}, jobs.ErrInvalid
	}
	if err := checkGeneratedCommit(ctx, beforeCommit); err != nil {
		return jobs.Asset{}, err
	}
	return l.Store.AddAssetForDownloadReview(ctx, j, a)
}

// Caller-provided policy checks run after the full digest verification and
// outside the store write transaction; the store still fences job identity.
func checkGeneratedCommit(ctx context.Context, checks []func(context.Context) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	for _, check := range checks {
		if check == nil {
			return jobs.ErrInvalid
		}
		if err := check(ctx); err != nil {
			return err
		}
	}
	return nil
}

func (l *Library) verifyGenerated(ctx context.Context, id, name, ext, expectedSHA string) (jobs.Asset, error) {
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
	entry, err := l.Root.Lstat(final)
	if err != nil || !entry.Mode().IsRegular() || !os.SameFile(st, entry) {
		return jobs.Asset{}, jobs.ErrConflict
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
	entry, err = l.Root.Lstat(final)
	if err != nil || !entry.Mode().IsRegular() || !os.SameFile(st, entry) || entry.Size() != n {
		return jobs.Asset{}, jobs.ErrConflict
	}
	return jobs.Asset{ID: id, Name: name, Filename: final, Bytes: n, SHA256: digest}, nil
}
