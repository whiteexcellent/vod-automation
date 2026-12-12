package core

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/assets"
	"github.com/whiteexcellent/vod-automation/internal/cover"
	"github.com/whiteexcellent/vod-automation/internal/instance"
	"github.com/whiteexcellent/vod-automation/internal/jobs"
	"github.com/whiteexcellent/vod-automation/internal/media"
	"github.com/whiteexcellent/vod-automation/internal/resource"
)

type ProxyGCRequest struct {
	DataDir        string
	DataID         string
	AssetID        string
	ExpectedSHA256 string
	Confirm        bool
}

type ProxyGCReport struct {
	DataID    string                     `json:"data_id"`
	AssetID   string                     `json:"asset_id"`
	SHA256    string                     `json:"sha256"`
	Bytes     int64                      `json:"bytes,omitempty"`
	Status    string                     `json:"status"`
	Confirmed bool                       `json:"confirmed"`
	Receipt   *jobs.ProxyEvictionReceipt `json:"receipt,omitempty"`
}

var errProxyGCReview = errors.New("proxy eviction requires manual review; no automatic retry")

// The only public mutation entry point opens the existing database while
// holding the same OS lock as Core. This function is intentionally not an
// operation on a running ProxyJobs/HTTP instance.
func OfflineProxyGC(ctx context.Context, req ProxyGCRequest) (ProxyGCReport, error) {
	return offlineProxyGC(ctx, req, proxyGCHooks{})
}

type proxyGCHooks struct {
	// Tests interrupt the two durable phases. Never used by the CLI.
	afterPrepare func() error
	afterUnlink  func() error
}

type proxyGCPaths struct {
	data, media, db             string
	dataInfo, mediaInfo, dbInfo os.FileInfo
}

func gcPathPartsOK(raw string) bool {
	if !filepath.IsAbs(raw) || strings.ContainsAny(raw, "\x00\r\n?#") || !gcLocalVolume(raw) || strings.Contains(strings.TrimPrefix(raw, filepath.VolumeName(raw)), ":") {
		return false
	}
	for _, p := range strings.Split(strings.ReplaceAll(raw, "\\", "/"), "/") {
		if p == ".." || strings.EqualFold(strings.TrimRight(p, " ."), ".legacy-local") || (p != "" && p != "." && p != strings.TrimRight(p, " .")) {
			return false
		}
	}
	return true
}

// Verify both the lexical path and actual handle identity. No symlink,
// junction, network/device path, short-name alias or hard-linked file is
// eligible. Like Core and offline backup, the instance lock protects against
// cooperative app writers; a hostile administrator changing files concurrently
// is outside the trust model.
func gcExistingPath(path string, directory bool) (os.FileInfo, error) {
	if !gcPathPartsOK(path) {
		return nil, jobs.ErrInvalid
	}
	path = filepath.Clean(path)
	for p := filepath.Dir(path); ; p = filepath.Dir(p) {
		st, err := os.Lstat(p)
		if err != nil || !st.IsDir() || st.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("%w: unsafe path ancestor", jobs.ErrConflict)
		}
		if filepath.Dir(p) == p {
			break
		}
	}
	st, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if directory && !st.IsDir() || !directory && !st.Mode().IsRegular() {
		return nil, fmt.Errorf("%w: unsafe path type", jobs.ErrConflict)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	actual, err := f.Stat()
	if err != nil || !os.SameFile(st, actual) {
		return nil, jobs.ErrConflict
	}
	if err = gcCheckHandle(f, path, directory); err != nil {
		return nil, err
	}
	return actual, nil
}

func newProxyGCPaths(raw string) (proxyGCPaths, error) {
	var p proxyGCPaths
	if !gcPathPartsOK(raw) {
		return p, jobs.ErrInvalid
	}
	p.data = filepath.Clean(raw)
	p.media = filepath.Join(p.data, "media")
	p.db = filepath.Join(p.data, "studio.sqlite")
	var err error
	if p.dataInfo, err = gcExistingPath(p.data, true); err != nil {
		return p, err
	}
	if p.mediaInfo, err = gcExistingPath(p.media, true); err != nil {
		return p, err
	}
	if p.dbInfo, err = gcExistingPath(p.db, false); err != nil {
		return p, err
	}
	return p, p.check()
}

func (p proxyGCPaths) check() error {
	for _, entry := range []struct {
		path      string
		info      os.FileInfo
		directory bool
	}{{p.data, p.dataInfo, true}, {p.media, p.mediaInfo, true}, {p.db, p.dbInfo, false}} {
		st, err := gcExistingPath(entry.path, entry.directory)
		if err != nil {
			return err
		}
		if !os.SameFile(st, entry.info) {
			return fmt.Errorf("%w: data root substituted", jobs.ErrConflict)
		}
	}
	for _, name := range []string{"studio.sqlite-wal", "studio.sqlite-shm", "studio.sqlite-journal", "core.lock"} {
		path := filepath.Join(p.data, name)
		_, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if _, err = gcExistingPath(path, false); err != nil {
			return err
		}
	}
	// A coordinator has another durable job namespace, potentially retaining
	// local media IDs. Until that independent database can be proven complete,
	// no local eviction is safe there, even when its Core is stopped.
	for _, name := range []string{"remote.sqlite", "remote.sqlite-wal", "remote.sqlite-shm", "remote.sqlite-journal"} {
		_, err := os.Lstat(filepath.Join(p.data, name))
		if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("%w: remote coordinator reference scan unavailable", jobs.ErrConflict)
		}
	}
	return nil
}

func gcReferenceVisitor(ctx context.Context, producer jobs.Job, asset, source jobs.Asset) func(jobs.ProxyGCReference) error {
	id := asset.ID
	return func(v jobs.ProxyGCReference) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		// The already-proven producer's own result is provenance, not
		// a consumer. No other job result (including reuse aliases) is ignored.
		if v.Kind == "job_result" && v.Owner == id {
			return nil
		}
		if v.Kind == "project" && !knownProxyProject(json.RawMessage(v.Value)) {
			return fmt.Errorf("%w: unknown project document", jobs.ErrConflict)
		}
		if v.Kind == "asset_filename" {
			ext := filepath.Ext(v.Value)
			if !validProxyID(v.Owner) || v.Value != v.Owner+ext || ext != strings.ToLower(ext) || assets.MediaType(v.Value) == "application/octet-stream" {
				return fmt.Errorf("%w: unknown asset filename", jobs.ErrConflict)
			}
		}
		isJSON := v.Kind == "job_payload" || v.Kind == "job_result" || v.Kind == "project" || v.Kind == "workflow"
		if v.Kind == "setting" {
			if v.Owner == "resource_revision_v1" {
				// This local scalar cannot reference an asset. Fail closed
				// on malformed or out-of-range metadata, including zero
				// (revision zero is represented by an absent row).
				revision, err := strconv.ParseInt(v.Value, 10, 64)
				if err != nil || revision < 1 || revision > resource.MaxRevision || strconv.FormatInt(revision, 10) != v.Value {
					return fmt.Errorf("%w: invalid resource revision", jobs.ErrConflict)
				}
				return nil
			}
			if strings.HasPrefix(v.Owner, jobs.ProxyStagePrefix) {
				own, err := jobs.ValidateProxyStageGCSetting(v.Owner, v.Value, producer, asset, source)
				if err != nil {
					return err
				}
				if own {
					return nil
				}
			}
			if strings.HasPrefix(v.Owner, cover.DraftPrefix) || strings.HasPrefix(v.Owner, cover.ExportPrefix) {
				if cover.ValidateSetting(v.Owner, v.Value) != nil {
					return fmt.Errorf("%w: invalid cover reference", jobs.ErrConflict)
				}
			}
			known := v.Owner == "paused" || v.Owner == "data_id_v1" || v.Owner == "resource_profile_v1"
			for _, prefix := range []string{"workflow_profile_v1:", "kick_subscription_v1:", "channel_queue_pause_v1:", "download_resume_v1:", "upload_retry_v1:", "upload_identity_v1:", "render_checkpoint_v1:", jobs.ProxyStagePrefix, cover.DraftPrefix, cover.ExportPrefix} {
				if strings.HasPrefix(v.Owner, prefix) {
					known = true
				}
			}
			if !known {
				return fmt.Errorf("%w: unknown settings namespace", jobs.ErrConflict)
			}
			isJSON = strings.HasPrefix(v.Owner, "workflow_profile_v1:") || strings.HasPrefix(v.Owner, "kick_subscription_v1:") || v.Owner == "resource_profile_v1" || json.Valid([]byte(v.Value))
			if strings.Contains(strings.ToLower(v.Owner), id) {
				return fmt.Errorf("%w: settings reference", jobs.ErrConflict)
			}
		}
		if isJSON {
			raw := []byte(v.Value)
			if !uniqueCleanupJSON(raw) {
				return fmt.Errorf("%w: ambiguous reference JSON", jobs.ErrConflict)
			}
			refs := proxyReferences{ids: map[string]map[string]bool{id: {}}, complete: true}
			if err := refs.scanJSON(ctx, raw, v.Kind, ""); err != nil {
				return err
			}
			if !refs.complete {
				return fmt.Errorf("%w: incomplete reference JSON", jobs.ErrConflict)
			}
			if len(refs.ids[id]) != 0 {
				return fmt.Errorf("%w: %s references proxy", jobs.ErrConflict, v.Kind)
			}
		} else if strings.Contains(strings.ToLower(v.Value), id) {
			return fmt.Errorf("%w: %s references proxy", jobs.ErrConflict, v.Kind)
		}
		return nil
	}
}

// Hash an exact regular file using bounded memory and a size+1 limit. Hold the
// opened descriptor throughout verification and check the rooted directory
// entry again. A second pass after DB commit rejects stale/substituted bytes.
func gcVerifyProxyFile(ctx context.Context, lib *assets.Library, a jobs.Asset) (os.FileInfo, error) {
	if !validProxyID(a.ID) || a.Filename != a.ID+".mp4" || !validProxySHA(a.SHA256) || a.Bytes < 1 || a.Bytes >= media.MaxProxyOutputBytes {
		return nil, jobs.ErrConflict
	}
	entry, err := lib.Root.Lstat(a.Filename)
	if err != nil {
		return nil, err
	}
	if !entry.Mode().IsRegular() || entry.Size() != a.Bytes {
		return nil, jobs.ErrConflict
	}
	f, err := lib.Root.Open(a.Filename)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	before, err := f.Stat()
	if err != nil || !os.SameFile(entry, before) {
		return nil, jobs.ErrConflict
	}
	if err = gcCheckHandle(f, filepath.Join(lib.Path, a.Filename), false); err != nil {
		return nil, err
	}
	h := sha256.New()
	n, err := io.CopyBuffer(h, &proxyHashReader{ctx, io.LimitReader(f, a.Bytes+1)}, make([]byte, 64<<10))
	if err != nil {
		return nil, err
	}
	after, err := f.Stat()
	if err != nil {
		return nil, err
	}
	entry, err = lib.Root.Lstat(a.Filename)
	if err != nil || n != a.Bytes || hex.EncodeToString(h.Sum(nil)) != a.SHA256 || !entry.Mode().IsRegular() || !os.SameFile(before, entry) || !os.SameFile(before, after) || entry.Size() != a.Bytes || after.Size() != a.Bytes || !entry.ModTime().Equal(before.ModTime()) || !after.ModTime().Equal(before.ModTime()) {
		return nil, fmt.Errorf("%w: proxy file integrity changed", jobs.ErrConflict)
	}
	if err = gcCheckHandle(f, filepath.Join(lib.Path, a.Filename), false); err != nil {
		return nil, err
	}
	return before, ctx.Err()
}

func gcVerifySource(ctx context.Context, lib *assets.Library, proof proxyJobResult, target os.FileInfo) (os.FileInfo, error) {
	// Source provenance is a catalog identity, never a deletion target.
	// Large VOD sources need not be read in full for eviction, but a missing,
	// differently sized or aliased original protects its derivative.
	a, f, err := lib.OpenAsset(ctx, proof.SourceAssetID)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if a.SHA256 != proof.SourceSHA256 || a.Bytes != proof.Quality.Input.SizeBytes {
		return nil, jobs.ErrConflict
	}
	st, err := f.Stat()
	if err != nil || os.SameFile(st, target) {
		return nil, jobs.ErrConflict
	}
	if err := gcCheckHandle(f, filepath.Join(lib.Path, a.Filename), false); err != nil {
		return nil, err
	}
	return st, nil
}

func offlineProxyGC(ctx context.Context, req ProxyGCRequest, hooks proxyGCHooks) (out ProxyGCReport, retErr error) {
	out = ProxyGCReport{DataID: req.DataID, AssetID: req.AssetID, SHA256: req.ExpectedSHA256, Confirmed: req.Confirm, Status: "blocked"}
	if ctx == nil || !validProxyID(req.DataID) || !validProxyID(req.AssetID) || !validProxySHA(req.ExpectedSHA256) {
		return out, jobs.ErrInvalid
	}
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	p, err := newProxyGCPaths(req.DataDir)
	if err != nil {
		return out, err
	}
	lock, err := instance.Acquire(p.data)
	if err != nil {
		return out, err
	}
	defer lock.Close()
	if err = p.check(); err != nil {
		return out, err
	}
	store, err := jobs.OpenProxyMaintenance(ctx, p.db, req.DataID, !req.Confirm)
	if err != nil {
		return out, err
	}
	defer store.Close()
	if err = p.check(); err != nil {
		return out, err
	}
	root, err := os.OpenRoot(p.media)
	if err != nil {
		return out, err
	}
	defer root.Close()
	info, err := root.Stat(".")
	if err != nil || !os.SameFile(info, p.mediaInfo) {
		return out, jobs.ErrConflict
	}
	lib := &assets.Library{Root: root, Path: p.media, Store: store, MaxBytes: media.MaxProxyOutputBytes}
	m := ProxyJobs{Library: lib}
	j, err := store.Get(ctx, req.AssetID)
	if err != nil {
		return out, err
	}
	if j.Kind != "media_proxy" || j.State != jobs.Succeeded || !uniqueCleanupJSON(j.Result) {
		return out, jobs.ErrConflict
	}
	previous, err := jobs.ReadProxyEviction(j.Result)
	if err != nil {
		return out, err
	}
	if previous != nil {
		if previous.DataID != req.DataID || previous.AssetID != req.AssetID || previous.SHA256 != req.ExpectedSHA256 {
			return out, jobs.ErrConflict
		}
		out.Receipt = previous
		out.Bytes = previous.Bytes
		// Never continue an interrupted mutation. Even a completed receipt
		// accompanied by an unexpected file or registration is review evidence.
		_, dbErr := store.Asset(ctx, req.AssetID)
		_, fileErr := root.Lstat(req.AssetID + ".mp4")
		_, workspaceErr := root.Lstat(media.ProxyWorkspaceName(req.AssetID + ".mp4"))
		if previous.Status == jobs.ProxyEvictionComplete && errors.Is(dbErr, jobs.ErrNotFound) && errors.Is(fileErr, os.ErrNotExist) && errors.Is(workspaceErr, os.ErrNotExist) {
			out.Status = "unlinked"
			return out, nil
		}
		out.Status = "needs_review"
		return out, errProxyGCReview
	}
	c, err := m.scanProxyCatalog(ctx)
	if err != nil {
		return out, err
	}
	if !c.complete {
		return out, fmt.Errorf("%w: incomplete proxy accounting", jobs.ErrConflict)
	}
	var record *proxyCatalogRecord
	for i := range c.records {
		if c.records[i].item.Job.ID == req.AssetID {
			record = &c.records[i]
			break
		}
	}
	if record == nil {
		return out, jobs.ErrNotFound
	}
	_, proof, ok := validProxyProducer(*record)
	if !ok || proof.Asset.SHA256 != req.ExpectedSHA256 {
		return out, fmt.Errorf("%w: unverified producer or digest mismatch", jobs.ErrConflict)
	}
	a := *record.item.Asset
	out.Bytes = a.Bytes
	before, err := gcVerifyProxyFile(ctx, lib, a)
	if err != nil {
		return out, err
	}
	sourceBefore, err := gcVerifySource(ctx, lib, proof, before)
	if err != nil {
		return out, err
	}
	if err = p.check(); err != nil {
		return out, err
	}
	source, err := store.Asset(ctx, proof.SourceAssetID)
	if err != nil {
		return out, err
	}
	receipt, err := store.PrepareProxyEviction(ctx, req.DataID, j, a, gcReferenceVisitor(ctx, j, a, source), req.Confirm)
	if err != nil {
		// A commit error can be ambiguous; do not touch the filesystem.
		// Subsequent inspection will show any durable pending receipt.
		return out, err
	}
	if !req.Confirm {
		out.Status = "candidate"
		return out, nil
	}
	out.Status = "needs_review"
	out.Receipt = &receipt
	if hooks.afterPrepare != nil {
		if err = hooks.afterPrepare(); err != nil {
			return out, errors.Join(errProxyGCReview, err)
		}
	}
	if err = p.check(); err != nil {
		return out, errors.Join(errProxyGCReview, err)
	}
	after, err := gcVerifyProxyFile(ctx, lib, a)
	if err != nil || !os.SameFile(before, after) || !before.ModTime().Equal(after.ModTime()) {
		return out, errors.Join(errProxyGCReview, err, jobs.ErrConflict)
	}
	sourceAfter, err := gcVerifySource(ctx, lib, proof, after)
	if err != nil || !os.SameFile(sourceBefore, sourceAfter) || !sourceBefore.ModTime().Equal(sourceAfter.ModTime()) {
		return out, errors.Join(errProxyGCReview, err, jobs.ErrConflict)
	}
	if err = ctx.Err(); err != nil {
		return out, errors.Join(errProxyGCReview, err)
	}
	// Remove only the exact verified, direct child. This cannot recursively
	// delete anything, follow a symlink or remove any source by name.
	if err = gcUnlink(lib.Root, lib.Path, a.Filename, after); err != nil {
		return out, errors.Join(errProxyGCReview, err)
	}
	if _, err = root.Lstat(a.Filename); !errors.Is(err, os.ErrNotExist) {
		return out, errors.Join(errProxyGCReview, jobs.ErrConflict)
	}
	if hooks.afterUnlink != nil {
		if err = hooks.afterUnlink(); err != nil {
			return out, errors.Join(errProxyGCReview, err)
		}
	}
	if err = p.check(); err != nil {
		return out, errors.Join(errProxyGCReview, err)
	}
	if _, err = root.Lstat(a.Filename); !errors.Is(err, os.ErrNotExist) {
		return out, errors.Join(errProxyGCReview, jobs.ErrConflict)
	}
	done, err := store.CompleteProxyEviction(ctx, receipt)
	if err != nil {
		return out, errors.Join(errProxyGCReview, err)
	}
	out.Receipt = &done
	out.Status = "unlinked"
	return out, nil
}
