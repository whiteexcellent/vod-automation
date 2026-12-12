package core

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"math"
	"os"
	"strings"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/jobs"
	"github.com/whiteexcellent/vod-automation/internal/media"
)

// Bump this whenever the encoder policy (geometry, codecs, cadence, range
// semantics or stream selection) changes. Unversioned results stay readable
// but are not cache hits.
const ProxyProfileVersion = "h264-aac-v1"
const DefaultProxyQuotaBytes int64 = 4 << 30
const proxyCatalogRows = 4096
const proxyCatalogJSONBytes = 16 << 20
const proxyCatalogPage = 64
const proxyCandidateHashBudget int64 = 1 << 30

type proxyCatalogRecord struct {
	item         jobs.ProxyCatalogItem
	bytes        int64
	uncertain    bool
	usageUnknown bool
}
type proxyCatalogSnapshot struct {
	records                             []proxyCatalogRecord
	accounted, registered, unregistered int64
	complete                            bool
	unknownWorkspaces                   int
}

func (m ProxyJobs) proxyQuota() int64 {
	if m.QuotaBytes > 0 {
		return m.QuotaBytes
	}
	return DefaultProxyQuotaBytes
}

func validProxySHA(s string) bool {
	if len(s) != 64 || s != strings.ToLower(s) {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

func sameProxyAsset(a, b jobs.Asset) bool {
	return a.ID == b.ID && a.Name == b.Name && a.Filename == b.Filename && a.Bytes == b.Bytes && a.SHA256 == b.SHA256 && a.CreatedAt.Equal(b.CreatedAt)
}

func addProxyBytes(total *int64, n int64) bool {
	if n < 0 || *total < 0 || n > math.MaxInt64-*total {
		return false
	}
	*total += n
	return true
}

// Include a registered row even if its file is absent. Count the maximum of
// registered and actual final size, plus any known staging bytes. Unrecognized
// directory contents, symlinks and scan limits make accounting incomplete;
// the render path then fails closed instead of exceeding its cache quota.
func (m ProxyJobs) proxyRecordUsage(ctx context.Context, item jobs.ProxyCatalogItem) (proxyCatalogRecord, int64, int64, error) {
	r := proxyCatalogRecord{item: item}
	var registered, unregistered int64
	if err := ctx.Err(); err != nil {
		return r, 0, 0, err
	}
	id := item.Job.ID
	if !validProxyID(id) {
		r.uncertain = true
		r.usageUnknown = true
		return r, 0, 0, nil
	}
	if a := item.Asset; a != nil {
		if a.ID != id || a.Filename != id+".mp4" || a.Bytes <= 0 || !validProxySHA(a.SHA256) {
			r.uncertain = true
			r.usageUnknown = true
		}
		registered = max(0, a.Bytes)
	}
	name := id + ".mp4"
	st, err := m.Library.Root.Lstat(name)
	switch {
	case errors.Is(err, os.ErrNotExist):
		if item.Asset != nil {
			r.uncertain = true
		}
	case err != nil:
		return r, 0, 0, err
	case !st.Mode().IsRegular():
		r.uncertain = true
		r.usageUnknown = true
	default:
		if item.Asset == nil {
			unregistered = st.Size()
			r.uncertain = true
		} else if st.Size() != registered {
			r.uncertain = true
			registered = max(registered, st.Size())
		}
	}
	workspace := media.ProxyWorkspaceName(name)
	st, err = m.Library.Root.Lstat(workspace)
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return r, 0, 0, err
	case !st.IsDir():
		r.uncertain = true
		r.usageUnknown = true
	default:
		r.uncertain = true
		dir, e := m.Library.Root.Open(workspace)
		if e != nil {
			return r, 0, 0, e
		}
		entries, e := dir.ReadDir(2)
		_ = dir.Close()
		if e != nil && !errors.Is(e, io.EOF) {
			return r, 0, 0, e
		}
		for _, entry := range entries {
			if entry.Name() != "output.mp4" || !entry.Type().IsRegular() {
				r.usageUnknown = true
				continue
			}
			info, e := entry.Info()
			if e != nil {
				return r, 0, 0, e
			}
			if !info.Mode().IsRegular() || !addProxyBytes(&unregistered, info.Size()) {
				return r, 0, 0, jobs.ErrConflict
			}
		}
	}
	if !addProxyBytes(&r.bytes, registered) || !addProxyBytes(&r.bytes, unregistered) {
		return r, 0, 0, jobs.ErrConflict
	}
	return r, registered, unregistered, nil
}

func (m ProxyJobs) scanProxyCatalog(ctx context.Context) (proxyCatalogSnapshot, error) {
	var c proxyCatalogSnapshot
	if m.Library == nil || m.Library.Root == nil || m.Library.Store == nil {
		return c, jobs.ErrInvalid
	}
	c.complete = true
	cursor := ""
	jsonBytes := 0
	// Bound even a very large unrelated job history or slow SQLite query.
	scanCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	for len(c.records) < proxyCatalogRows {
		batch, next, err := m.Library.Store.ProxyCatalog(scanCtx, cursor, min(proxyCatalogPage, proxyCatalogRows-len(c.records)))
		if err != nil {
			return c, err
		}
		for _, item := range batch {
			jsonBytes += len(item.Job.Payload) + len(item.Job.Result)
			if jsonBytes > proxyCatalogJSONBytes {
				c.complete = false
				return c, nil
			}
			r, reg, unreg, e := m.proxyRecordUsage(scanCtx, item)
			if e != nil {
				return c, e
			}
			if r.usageUnknown {
				c.complete = false
			}
			if !addProxyBytes(&c.accounted, r.bytes) || !addProxyBytes(&c.registered, reg) || !addProxyBytes(&c.unregistered, unreg) {
				return c, jobs.ErrConflict
			}
			c.records = append(c.records, r)
		}
		if next == "" {
			return c, m.checkUnownedProxyWorkspaces(scanCtx, &c)
		}
		cursor = next
	}
	c.complete = false
	return c, nil
}

func (m ProxyJobs) checkUnownedProxyWorkspaces(ctx context.Context, c *proxyCatalogSnapshot) error {
	known := make(map[string]bool, len(c.records))
	for _, r := range c.records {
		known[media.ProxyWorkspaceName(r.item.Job.ID+".mp4")] = true
	}
	dir, err := m.Library.Root.Open(".")
	if err != nil {
		return err
	}
	defer dir.Close()
	const maxEntries = 100000
	scanned := 0
	for scanned < maxEntries {
		if err = ctx.Err(); err != nil {
			return err
		}
		entries, e := dir.ReadDir(min(256, maxEntries-scanned))
		scanned += len(entries)
		for _, entry := range entries {
			if strings.HasPrefix(entry.Name(), ".vod-media-proxy-") && !known[entry.Name()] {
				c.unknownWorkspaces++
				c.complete = false
			}
		}
		if errors.Is(e, io.EOF) {
			return nil
		}
		if e != nil {
			return e
		}
		if len(entries) == 0 {
			return io.ErrNoProgress
		}
	}
	c.complete = false
	return nil
}

func (m ProxyJobs) verifyExactProxyAsset(ctx context.Context, expected jobs.Asset) error {
	if !validProxySHA(expected.SHA256) || expected.Bytes <= 0 || expected.Bytes == math.MaxInt64 {
		return jobs.ErrConflict
	}
	a, f, err := m.Library.OpenAsset(ctx, expected.ID)
	if err != nil {
		return err
	}
	defer f.Close()
	if !sameProxyAsset(expected, a) {
		return jobs.ErrConflict
	}
	before, err := f.Stat()
	if err != nil {
		return err
	}
	h := sha256.New()
	// A concurrently extended file cannot force an unbounded hash pass.
	n, err := io.CopyBuffer(h, &proxyHashReader{ctx, io.LimitReader(f, expected.Bytes+1)}, make([]byte, 64<<10))
	if err != nil {
		return err
	}
	after, err := f.Stat()
	if err != nil {
		return err
	}
	entry, err := m.Library.Root.Lstat(a.Filename)
	if err != nil {
		return err
	}
	if n != a.Bytes || hex.EncodeToString(h.Sum(nil)) != a.SHA256 || !entry.Mode().IsRegular() || !os.SameFile(before, entry) || !os.SameFile(before, after) || after.Size() != before.Size() || entry.Size() != n || !after.ModTime().Equal(before.ModTime()) || !entry.ModTime().Equal(before.ModTime()) {
		return errors.New("asset integrity check failed")
	}
	latest, err := m.Library.Store.Asset(ctx, a.ID)
	if err != nil {
		return err
	}
	if !sameProxyAsset(latest, expected) {
		return jobs.ErrConflict
	}
	return ctx.Err()
}

func proxyResolvedRange(p proxyPayload, input media.MediaInfo) (int64, float64, bool) {
	if input.DurationSeconds <= 0 || input.DurationSeconds > media.MaxProxyOffset.Seconds() || math.IsNaN(input.DurationSeconds) || math.IsInf(input.DurationSeconds, 0) {
		return 0, 0, false
	}
	duration := time.Duration(math.Round(input.DurationSeconds * float64(time.Second)))
	start, end := time.Duration(p.StartMS)*time.Millisecond, time.Duration(p.EndMS)*time.Millisecond
	if end == 0 {
		end = duration
	}
	if end > duration {
		if end-duration > time.Millisecond {
			return 0, 0, false
		}
		end = duration
	}
	if start < 0 || end-start < 100*time.Millisecond || end-start > media.MaxProxyDuration {
		return 0, 0, false
	}
	return int64(math.Round(float64(end) / float64(time.Millisecond))), (end - start).Seconds(), true
}

// A producer must own its asset and have a complete successful result. A
// reused result is an alias, never another producer (no chains of trust).
func validProxyProducer(r proxyCatalogRecord) (proxyPayload, proxyJobResult, bool) {
	var p proxyPayload
	var result proxyJobResult
	j := r.item.Job
	a := r.item.Asset
	if r.uncertain || a == nil || j.Kind != "media_proxy" || j.State != jobs.Succeeded || j.CancelRequested || j.LeaseToken != "" || j.Progress != 100 || j.Attempts < 1 || !validProxyID(j.ID) || !uniqueCleanupJSON(j.Payload) || !uniqueCleanupJSON(j.Result) || strictJSON(j.Payload, &p) != nil || strictJSON(j.Result, &result) != nil {
		return p, result, false
	}
	if !validProxyID(p.AssetID) || p.AssetID == j.ID || (p.Height != 360 && p.Height != 540) || p.StartMS < 0 || p.EndMS < 0 || p.StartMS > media.MaxProxyOffset.Milliseconds() || p.EndMS > media.MaxProxyOffset.Milliseconds() {
		return p, result, false
	}
	resultAsset := result.Asset
	resultAsset.Filename = a.Filename
	if a.ID != j.ID || a.Filename != j.ID+".mp4" || a.Bytes <= 0 || a.Bytes >= media.MaxProxyOutputBytes || !validProxySHA(a.SHA256) || !sameProxyAsset(resultAsset, *a) || result.Reused || result.ReusedFromJobID != "" || result.ProfileVersion != ProxyProfileVersion || result.SourceAssetID != p.AssetID || !validProxySHA(result.SourceSHA256) || result.Height != p.Height || result.RequestedStartMS != p.StartMS || result.RequestedEndMS != p.EndMS || result.StartMS != p.StartMS {
		return p, result, false
	}
	// Require explicit request fields even when zero; a version marker alone
	// cannot promote an older or incomplete result into reuse evidence.
	var fields map[string]json.RawMessage
	if json.Unmarshal(j.Result, &fields) != nil || len(fields["requested_start_ms"]) == 0 || len(fields["requested_end_ms"]) == 0 {
		return p, result, false
	}
	if !validProxyQuality(p, result, *a) {
		return p, result, false
	}
	result.Asset = *a
	return p, result, true
}

// Validate the encoder report independently of the producer's lifecycle.
// Normal cache reuse requires a committed producer, while explicit recovery
// instead requires an exact durable, lease-bound receipt.
func validProxyQuality(p proxyPayload, result proxyJobResult, a jobs.Asset) bool {
	q := result.Quality
	if !validProxySourcePin(p, jobs.Asset{ID: result.SourceAssetID, SHA256: result.SourceSHA256, Bytes: q.Input.SizeBytes}) || (p.RangeVersion != "" && !validPlannedProxyRange(p, q.Input)) {
		return false
	}
	end, duration, ok := proxyResolvedRange(p, q.Input)
	in, hasIn := q.Input.Video()
	out, hasOut := q.Output.Video()
	if !ok || end != result.EndMS || q.StartMS != result.StartMS || q.EndMS != result.EndMS || q.ProfileHeight != p.Height || !q.Reencoded || q.CadenceMode != "passthrough" || q.Threads < 1 || q.Threads > 4 || q.Input.Path != "" || q.Output.Path != "" || q.Input.SizeBytes < 1 || q.Output.SizeBytes != a.Bytes || q.OutputSHA256 != a.SHA256 || !hasIn || !hasOut || out.Codec != "h264" || out.PixelFormat != "yuv420p" || out.Width < 2 || out.Height < 2 || out.Width%2 != 0 || out.Height%2 != 0 || math.Abs(q.ExpectedDurationSeconds-duration) > 1e-6 || q.Output.DurationSeconds <= 0 {
		return false
	}
	maxW, maxH := p.Height*16/9, p.Height
	if in.Width < in.Height {
		maxW, maxH = maxH, maxW
	}
	// Non-square source pixels can change display orientation; the stored
	// engine report is authoritative, but enforce both bounded dimensions.
	if max(out.Width, out.Height) > max(maxW, maxH) || min(out.Width, out.Height) > min(maxW, maxH) {
		return false
	}
	tolerance := .12
	if fps := in.FPS(); fps > 0 {
		tolerance = max(tolerance, min(.25, 2/fps))
	}
	if math.Abs(q.Output.DurationSeconds-duration) > tolerance {
		return false
	}
	if _, hasAudio := q.Input.Audio(); hasAudio {
		a, ok := q.Output.Audio()
		if !ok || a.Codec != "aac" {
			return false
		}
	}
	return true
}

type proxyReuseHit struct {
	producer jobs.Job
	result   proxyJobResult
}

func (m ProxyJobs) findProxy(ctx context.Context, c proxyCatalogSnapshot, p proxyPayload, source jobs.Asset) (*proxyReuseHit, error) {
	remaining := proxyCandidateHashBudget
	for _, r := range c.records {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		request, result, ok := validProxyProducer(r)
		if !ok || !sameProxyRange(request, p) || result.SourceSHA256 != source.SHA256 || result.Quality.Input.SizeBytes != source.Bytes || result.Asset.Bytes > remaining || result.Asset.Bytes > m.Library.MaxBytes || !validProxySourcePin(p, source) || (p.RangeVersion != "" && !validPlannedProxyRange(p, result.Quality.Input)) {
			continue
		}
		remaining -= result.Asset.Bytes
		if err := m.verifyExactProxyAsset(ctx, result.Asset); err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			continue
		}
		result.Reused = true
		result.ReusedFromJobID = r.item.Job.ID
		return &proxyReuseHit{producer: r.item.Job, result: result}, nil
	}
	return nil, nil
}

func (m ProxyJobs) confirmProxyReuse(ctx context.Context, hit proxyReuseHit, source jobs.Asset) error {
	if err := m.verifyExactProxyAsset(ctx, source); err != nil {
		return err
	}
	if err := m.verifyExactProxyAsset(ctx, hit.result.Asset); err != nil {
		return err
	}
	j, err := m.Library.Store.Get(ctx, hit.producer.ID)
	if err != nil {
		return err
	}
	if j.Kind != "media_proxy" || j.State != jobs.Succeeded || j.CancelRequested || j.LeaseToken != "" || j.Attempts != hit.producer.Attempts || j.Progress != 100 || !j.UpdatedAt.Equal(hit.producer.UpdatedAt) || !bytes.Equal(j.Payload, hit.producer.Payload) || !bytes.Equal(j.Result, hit.producer.Result) {
		return jobs.ErrConflict
	}
	if err = m.checkProxySourceRole(ctx, source); err != nil {
		return err
	}
	return ctx.Err()
}

// FindReusableProxy is a read-only exact lookup; a miss is nil,nil. It uses
// the same byte/durable producer proof as the handler, never a filename-only
// cache hit or a covering-but-different time range.
func (m ProxyJobs) FindReusableProxy(ctx context.Context, assetID string, height int, startMS, endMS int64) (json.RawMessage, error) {
	if ctx == nil || m.Library == nil {
		return nil, jobs.ErrInvalid
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	release, err := m.Library.Acquire(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	raw, _ := json.Marshal(proxyPayload{AssetID: assetID, Height: height, StartMS: startMS, EndMS: endMS})
	p, source, err := m.parse(ctx, raw)
	if err != nil {
		return nil, err
	}
	if err = m.verifyExactProxyAsset(ctx, source); err != nil {
		return nil, err
	}
	if err = m.checkProxySourceRole(ctx, source); err != nil {
		return nil, err
	}
	c, err := m.scanProxyCatalog(ctx)
	if err != nil {
		return nil, err
	}
	hit, err := m.findProxy(ctx, c, p, source)
	if err != nil {
		return nil, err
	}
	if hit == nil {
		return nil, m.checkProxySourceRole(ctx, source)
	}
	if err = m.confirmProxyReuse(ctx, *hit, source); err != nil {
		return nil, err
	}
	return json.Marshal(hit.result)
}
