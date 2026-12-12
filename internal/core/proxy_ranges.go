package core

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"
	"os"
	"sort"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/jobs"
	"github.com/whiteexcellent/vod-automation/internal/media"
)

const (
	ProxyRangeVersion             = "grid-60s-v1"
	ProxyRangeSegmentMS     int64 = 60000
	ProxyRangeMaxWindowMS   int64 = 600000
	proxyRangeCatalogRows         = 256
	proxyRangeCatalogJSON         = 8 << 20
	proxyRangeSourceTimeout       = 60 * time.Second
	proxyRangeLookupTimeout       = 75 * time.Second
)

// Windows are half-open source intervals, in milliseconds. A window is
// intentionally bounded; asking for one never launches a job or claims the
// whole VOD is covered. Position lookup is a one-millisecond window.
type ProxyRangeRequest struct {
	AssetID string `json:"asset_id"`
	Height  int    `json:"height"`
	StartMS int64  `json:"start_ms"`
	EndMS   int64  `json:"end_ms"`
}

type ProxyRangePlan struct {
	AssetID          string              `json:"asset_id"`
	SourceSHA256     string              `json:"source_sha256"`
	SourceBytes      int64               `json:"source_bytes"`
	SourceDurationMS int64               `json:"source_duration_ms"`
	SourceVerified   bool                `json:"source_verified"`
	Height           int                 `json:"height"`
	ProfileVersion   string              `json:"profile_version"`
	RangeVersion     string              `json:"range_version"`
	SegmentMS        int64               `json:"segment_ms"`
	StartMS          int64               `json:"start_ms"`
	EndMS            int64               `json:"end_ms"`
	CatalogComplete  bool                `json:"catalog_complete"`
	WindowComplete   bool                `json:"window_complete"`
	SourceComplete   bool                `json:"source_complete"`
	CoveredMS        int64               `json:"covered_ms"`
	Segments         []ProxyRangeSegment `json:"segments"`
}

type ProxyRangeSegment struct {
	StartMS         int64           `json:"start_ms"`
	EndMS           int64           `json:"end_ms"`
	State           string          `json:"state"`
	Reason          string          `json:"reason,omitempty"`
	JobID           string          `json:"job_id,omitempty"`
	ProducerJobID   string          `json:"producer_job_id,omitempty"`
	Asset           *jobs.Asset     `json:"asset,omitempty"`
	PlaybackStartMS *int64          `json:"playback_start_ms,omitempty"`
	PlaybackEndMS   *int64          `json:"playback_end_ms,omitempty"`
	JobKey          string          `json:"job_key,omitempty"`
	Payload         json.RawMessage `json:"payload,omitempty"`
}

func sameProxyRange(a, b proxyPayload) bool {
	return a.AssetID == b.AssetID && a.Height == b.Height && a.StartMS == b.StartMS && a.EndMS == b.EndMS
}

func validProxySourcePin(p proxyPayload, a jobs.Asset) bool {
	if p.SourceSHA256 == "" && p.SourceBytes == 0 && p.RangeVersion == "" && p.ProfileVersion == "" {
		return true
	}
	return p.AssetID == a.ID && validProxySHA(p.SourceSHA256) && p.SourceSHA256 == a.SHA256 && p.SourceBytes > 0 && p.SourceBytes == a.Bytes && p.RangeVersion == ProxyRangeVersion && p.ProfileVersion == ProxyProfileVersion && p.StartMS >= 0 && p.StartMS%ProxyRangeSegmentMS == 0 && p.EndMS-p.StartMS >= 100 && p.EndMS-p.StartMS < ProxyRangeSegmentMS+100
}

func proxySourceDurationMS(info media.MediaInfo) (int64, bool) {
	d := info.DurationSeconds
	if math.IsNaN(d) || math.IsInf(d, 0) || d < .1 || d > media.MaxProxyOffset.Seconds() {
		return 0, false
	}
	if _, ok := info.Video(); !ok {
		return 0, false
	}
	// Round down: never invent a final millisecond beyond the probed source.
	return int64(math.Floor(d * 1000)), true
}

func proxyGridBounds(duration, position int64) (int64, int64, bool) {
	if duration < 100 || duration > media.MaxProxyOffset.Milliseconds() || position < 0 || position >= duration {
		return 0, 0, false
	}
	start := position / ProxyRangeSegmentMS * ProxyRangeSegmentMS
	// A <100ms final tail is below the renderer's minimum duration. Merge
	// it into the preceding stable segment, even for a seek inside the tail.
	if start > 0 && duration-start < 100 {
		start -= ProxyRangeSegmentMS
	}
	end := min(duration, start+ProxyRangeSegmentMS)
	if duration-end > 0 && duration-end < 100 {
		end = duration
	}
	return start, end, end-start >= 100
}

func validPlannedProxyRange(p proxyPayload, info media.MediaInfo) bool {
	d, ok := proxySourceDurationMS(info)
	if !ok {
		return false
	}
	start, end, ok := proxyGridBounds(d, p.StartMS)
	return ok && p.StartMS == start && p.EndMS == end
}

func planProxyGrid(r ProxyRangeRequest, duration int64) ([]ProxyRangeSegment, error) {
	if r.StartMS < 0 || r.EndMS <= r.StartMS || r.EndMS > duration || r.EndMS-r.StartMS > ProxyRangeMaxWindowMS {
		return nil, jobs.ErrInvalid
	}
	segments := make([]ProxyRangeSegment, 0, 12)
	for pos := r.StartMS; pos < r.EndMS; {
		start, end, ok := proxyGridBounds(duration, pos)
		if !ok || len(segments) >= 12 {
			return nil, jobs.ErrInvalid
		}
		segments = append(segments, ProxyRangeSegment{StartMS: start, EndMS: end, State: "deferred", Reason: "not_verified"})
		pos = end
	}
	return segments, nil
}

// Playback bounds deliberately intersect the primary video stream and
// container duration. The existing renderer allows small packet/frame timing
// tolerances; a short derivative does not prove the missing tail is playable.
// Missing video timing is not treated as a full-coverage result.
func proxyPlaybackBounds(r proxyJobResult) (int64, int64, bool) {
	v, ok := r.Quality.Output.Video()
	if !ok || v.StartSeconds == nil {
		return 0, 0, false
	}
	start, duration, container := *v.StartSeconds, v.DurationSeconds, r.Quality.Output.DurationSeconds
	if math.IsNaN(start) || math.IsInf(start, 0) || math.IsNaN(duration) || math.IsInf(duration, 0) || math.IsNaN(container) || math.IsInf(container, 0) || duration <= 0 || container <= 0 {
		return 0, 0, false
	}
	length := r.EndMS - r.StartMS
	if length <= 0 || math.Abs(start) > media.MaxProxyDuration.Seconds() || duration > media.MaxProxyDuration.Seconds()+1 || container > media.MaxProxyDuration.Seconds()+1 {
		return 0, 0, false
	}
	lo := max(int64(0), int64(math.Ceil(start*1000)))
	hi := min(length, int64(math.Floor(min(container, start+duration)*1000)))
	return lo, hi, hi > lo
}

func proxySegmentPayload(source jobs.Asset, height int, start, end int64) proxyPayload {
	return proxyPayload{AssetID: source.ID, Height: height, StartMS: start, EndMS: end, SourceSHA256: source.SHA256, SourceBytes: source.Bytes, RangeVersion: ProxyRangeVersion, ProfileVersion: ProxyProfileVersion}
}

func marshalPlannedProxyPayload(p proxyPayload) (json.RawMessage, error) {
	// Unlike legacy jobs, planned segments always serialize explicit bounds,
	// including start_ms=0, for strict frontend validation and stable keys.
	return json.Marshal(map[string]any{"asset_id": p.AssetID, "height": p.Height, "start_ms": p.StartMS, "end_ms": p.EndMS, "source_sha256": p.SourceSHA256, "source_bytes": p.SourceBytes, "range_version": p.RangeVersion, "profile_version": p.ProfileVersion})
}

func proxySegmentKey(payload json.RawMessage, evicted []string) string {
	// Generation changes only after proven completed eviction. Sorting makes
	// the key stable across pagination and repeated calls.
	sort.Strings(evicted)
	raw, _ := json.Marshal(struct {
		Payload json.RawMessage
		Evicted []string
	}{payload, evicted})
	sum := sha256.Sum256(raw)
	return "proxy-range-v1:" + hex.EncodeToString(sum[:])
}

// Range catalog query is scoped to source/profile/window, not the entire
// history or storage directory. A truncated/deadline-limited scan cannot
// authorize missing work; positive verified hits can still be returned.
func (m ProxyJobs) scanProxyRangeCatalog(ctx context.Context, source jobs.Asset, r ProxyRangeRequest, segments []ProxyRangeSegment) ([]proxyCatalogRecord, bool, error) {
	if len(segments) == 0 {
		return nil, false, jobs.ErrInvalid
	}
	c, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	var out []proxyCatalogRecord
	cursor := ""
	rawBytes := 0
	for len(out) < proxyRangeCatalogRows {
		batch, next, err := m.Library.Store.ProxyRangeCatalog(c, source.ID, r.Height, segments[0].StartMS, segments[len(segments)-1].StartMS, cursor, min(8, proxyRangeCatalogRows-len(out)))
		if err != nil {
			if ctx.Err() != nil {
				return out, false, ctx.Err()
			}
			if c.Err() != nil {
				return out, false, nil
			}
			return nil, false, err
		}
		for _, item := range batch {
			rawBytes += len(item.Job.Payload) + len(item.Job.Result)
			if rawBytes > proxyRangeCatalogJSON {
				return out, false, nil
			}
			record, _, _, err := m.proxyRecordUsage(c, item)
			if err != nil {
				if ctx.Err() != nil {
					return out, false, ctx.Err()
				}
				if c.Err() != nil {
					return out, false, nil
				}
				return nil, false, err
			}
			out = append(out, record)
		}
		if next == "" {
			return out, true, nil
		}
		cursor = next
	}
	return out, false, nil
}

func (m ProxyJobs) confirmRangeProducer(ctx context.Context, r proxyCatalogRecord) error {
	current, err := m.Library.Store.ProxyCatalogJob(ctx, r.item.Job.ID)
	if err != nil {
		return err
	}
	a, b := current.Job, r.item.Job
	if a.State != jobs.Succeeded || a.CancelRequested || a.LeaseToken != "" || a.Attempts != b.Attempts || !a.UpdatedAt.Equal(b.UpdatedAt) || !bytes.Equal(a.Payload, b.Payload) || !bytes.Equal(a.Result, b.Result) || current.Asset == nil || r.item.Asset == nil || !sameProxyAsset(*current.Asset, *r.item.Asset) {
		return jobs.ErrConflict
	}
	return ctx.Err()
}

type proxyRangeCandidate struct {
	record          proxyCatalogRecord
	result          proxyJobResult
	lo, hi, covered int64
}

func proxyCoverage(start, end, lo, hi, windowStart, windowEnd int64) int64 {
	return max(int64(0), min(end, start+hi, windowEnd)-max(start, start+lo, windowStart))
}

// A positive hit needs current committed producer proof and actual output
// hash. No source rehash per segment: the outer request verifies the original
// once and rechecks its file identity after the entire plan.
func (m ProxyJobs) resolveProxySegment(ctx context.Context, source jobs.Asset, plan ProxyRangePlan, segment ProxyRangeSegment, records []proxyCatalogRecord, remaining *int64) (ProxyRangeSegment, error) {
	p := proxySegmentPayload(source, plan.Height, segment.StartMS, segment.EndMS)
	var candidates []proxyRangeCandidate
	var pending, review string
	var deferred bool
	var evicted []string
	for _, r := range records {
		if err := ctx.Err(); err != nil {
			return segment, err
		}
		j := r.item.Job
		var request proxyPayload
		if !uniqueCleanupJSON(j.Payload) || strictJSON(j.Payload, &request) != nil {
			// This row matched the source/profile/start lookup, but cannot
			// be interpreted safely; no new request is authorized.
			if review == "" {
				review = j.ID
			}
			continue
		}
		if !sameProxyRange(request, p) {
			continue
		}
		if !validProxySourcePin(request, source) {
			if review == "" {
				review = j.ID
			}
			continue
		}
		_, result, ok := validProxyProducer(r)
		if ok && result.SourceSHA256 == source.SHA256 && result.Quality.Input.SizeBytes == source.Bytes && validPlannedProxyRange(p, result.Quality.Input) {
			duration, known := proxySourceDurationMS(result.Quality.Input)
			lo, hi, playable := proxyPlaybackBounds(result)
			if known && duration == plan.SourceDurationMS && playable && result.Asset.Bytes <= m.Library.MaxBytes {
				candidates = append(candidates, proxyRangeCandidate{r, result, lo, hi, proxyCoverage(segment.StartMS, segment.EndMS, lo, hi, plan.StartMS, plan.EndMS)})
				continue
			}
		}
		if m.completedProxyEviction(ctx, r, source, p) {
			evicted = append(evicted, j.ID)
			continue
		}
		if !j.CancelRequested && (j.State == jobs.Queued || j.State == jobs.Running || j.State == jobs.WaitingSpace) {
			if pending == "" {
				pending = j.ID
			}
			continue
		}
		if review == "" {
			review = j.ID
		}
	}
	// Prefer a producer covering the requested intersection, then widest
	// verified playback span. Deterministic ID order breaks equal ties.
	sort.Slice(candidates, func(i, j int) bool {
		a, b := candidates[i], candidates[j]
		if a.covered != b.covered {
			return a.covered > b.covered
		}
		if a.hi-a.lo != b.hi-b.lo {
			return a.hi-a.lo > b.hi-b.lo
		}
		return a.record.item.Job.ID < b.record.item.Job.ID
	})
	for _, candidate := range candidates {
		if candidate.result.Asset.Bytes > *remaining {
			deferred = true
			continue
		}
		*remaining -= candidate.result.Asset.Bytes
		check, cancel := context.WithTimeout(ctx, 4*time.Second)
		err := m.verifyExactProxyAsset(check, candidate.result.Asset)
		if err == nil {
			err = m.confirmRangeProducer(check, candidate.record)
		}
		timedOut := check.Err() != nil
		cancel()
		if ctx.Err() != nil {
			return segment, ctx.Err()
		}
		if err != nil {
			if timedOut {
				deferred = true
			} else if review == "" {
				review = candidate.record.item.Job.ID
			}
			continue
		}
		segment.State = "ready"
		segment.Reason = ""
		segment.ProducerJobID = candidate.record.item.Job.ID
		segment.Asset = &candidate.result.Asset
		segment.PlaybackStartMS = &candidate.lo
		segment.PlaybackEndMS = &candidate.hi
		if candidate.lo > 0 || candidate.hi < segment.EndMS-segment.StartMS {
			segment.Reason = "partial_playback_bounds"
		}
		return segment, nil
	}
	switch {
	case review != "":
		segment.State = "needs_review"
		segment.Reason = "prior_unverified_or_uncertain_job"
		segment.JobID = review
	case pending != "":
		segment.State = "pending"
		segment.Reason = "existing_job"
		segment.JobID = pending
	case deferred || !plan.CatalogComplete:
		segment.State = "deferred"
		segment.Reason = "catalog_or_hash_budget"
	default:
		segment.State = "missing"
		segment.Reason = ""
		raw, err := marshalPlannedProxyPayload(p)
		if err != nil {
			return segment, err
		}
		segment.Payload = raw
		segment.JobKey = proxySegmentKey(raw, evicted)
	}
	return segment, nil
}

type proxyRangeProbe func(context.Context, string) (media.MediaInfo, error)

// PlanProxyRanges is read-only and uses the actual local source probe and
// hashes. It is safe to ask repeatedly: only missing segments offer an
// explicit, deterministic job request; no queue, file, or catalog mutation.
func (m ProxyJobs) PlanProxyRanges(ctx context.Context, req ProxyRangeRequest) (ProxyRangePlan, error) {
	if m.Engine == nil {
		return ProxyRangePlan{}, errors.New("preview engine unavailable")
	}
	return m.planProxyRanges(ctx, req, m.Engine.Probe)
}

func (m ProxyJobs) LookupProxyRange(ctx context.Context, assetID string, height int, positionMS int64) (ProxyRangePlan, error) {
	if positionMS < 0 || positionMS >= media.MaxProxyOffset.Milliseconds() {
		return ProxyRangePlan{}, jobs.ErrInvalid
	}
	return m.PlanProxyRanges(ctx, ProxyRangeRequest{AssetID: assetID, Height: height, StartMS: positionMS, EndMS: positionMS + 1})
}

func (m ProxyJobs) planProxyRanges(ctx context.Context, req ProxyRangeRequest, probe proxyRangeProbe) (ProxyRangePlan, error) {
	plan := ProxyRangePlan{AssetID: req.AssetID, Height: req.Height, StartMS: req.StartMS, EndMS: req.EndMS, ProfileVersion: ProxyProfileVersion, RangeVersion: ProxyRangeVersion, SegmentMS: ProxyRangeSegmentMS, Segments: []ProxyRangeSegment{}}
	if ctx == nil || m.Library == nil || m.Library.Store == nil || m.Library.Root == nil || probe == nil || !validProxyID(req.AssetID) || (req.Height != 360 && req.Height != 540) || req.StartMS < 0 || req.EndMS <= req.StartMS || req.EndMS > media.MaxProxyOffset.Milliseconds() || req.EndMS-req.StartMS > ProxyRangeMaxWindowMS {
		return plan, jobs.ErrInvalid
	}
	parent := ctx
	ctx, cancel := context.WithTimeout(ctx, proxyRangeLookupTimeout)
	defer cancel()
	release, err := m.Library.Acquire(ctx)
	if err != nil {
		return plan, err
	}
	defer release()
	raw, _ := json.Marshal(proxyPayload{AssetID: req.AssetID, Height: req.Height})
	_, source, err := m.parse(ctx, raw)
	if err != nil {
		return plan, err
	}
	if !validProxySHA(source.SHA256) || source.Bytes <= 0 {
		return plan, jobs.ErrConflict
	}
	plan.SourceSHA256 = source.SHA256
	plan.SourceBytes = source.Bytes
	_, f, err := m.Library.OpenAsset(ctx, source.ID)
	if err != nil {
		return plan, err
	}
	before, err := f.Stat()
	_ = f.Close()
	if err != nil {
		return plan, err
	}
	path, err := m.Library.LocalPath(ctx, source.ID)
	if err != nil {
		return plan, err
	}
	info, err := probe(ctx, path)
	if err != nil {
		return plan, err
	}
	if err = m.checkProxySourceRole(ctx, source); err != nil {
		return ProxyRangePlan{}, err
	}
	duration, ok := proxySourceDurationMS(info)
	if !ok || info.SizeBytes != source.Bytes {
		return plan, jobs.ErrConflict
	}
	plan.SourceDurationMS = duration
	plan.Segments, err = planProxyGrid(req, duration)
	if err != nil {
		return plan, err
	}
	hashCtx, hashCancel := context.WithTimeout(ctx, proxyRangeSourceTimeout)
	err = m.verifyExactProxyAsset(hashCtx, source)
	hashTimedOut := hashCtx.Err() != nil
	hashCancel()
	if err != nil {
		if parent.Err() != nil {
			return plan, parent.Err()
		}
		if hashTimedOut {
			if e := m.checkProxySourceRole(ctx, source); e != nil {
				return ProxyRangePlan{}, e
			}
			for i := range plan.Segments {
				plan.Segments[i].Reason = "source_verification_deferred"
			}
			return plan, nil
		}
		return plan, err
	}
	plan.SourceVerified = true
	// Recheck the same source file after the probe/hash and again after
	// verifying candidates. No metadata-only source attestation is cached.
	checkSource := func() error {
		entry, e := m.Library.Root.Lstat(source.Filename)
		if e != nil {
			return e
		}
		if !entry.Mode().IsRegular() || !os.SameFile(before, entry) || entry.Size() != before.Size() || !entry.ModTime().Equal(before.ModTime()) {
			return jobs.ErrConflict
		}
		if e = m.checkProxySourceRole(ctx, source); e != nil {
			return e
		}
		return ctx.Err()
	}
	if err = checkSource(); err != nil {
		return ProxyRangePlan{}, err
	}
	records, complete, err := m.scanProxyRangeCatalog(ctx, source, req, plan.Segments)
	if err != nil {
		return ProxyRangePlan{}, err
	}
	index, indexComplete := indexProxyRanges(records, req)
	plan.CatalogComplete = complete && indexComplete
	remaining := proxyCandidateHashBudget
	// Reserve a bounded aggregate candidate verification phase; a slow or
	// corrupt derivative cannot consume every other segment's lookup budget.
	candidateCtx, candidateCancel := context.WithTimeout(ctx, 8*time.Second)
	defer candidateCancel()
	for i, s := range plan.Segments {
		if candidateCtx.Err() != nil {
			if ctx.Err() != nil {
				return ProxyRangePlan{}, ctx.Err()
			}
			plan.Segments[i].Reason = "candidate_verification_deferred"
			continue
		}
		segment, e := m.resolveProxySegment(candidateCtx, source, plan, s, index[proxyRangeKey{s.StartMS, s.EndMS}], &remaining)
		if e != nil {
			if candidateCtx.Err() != nil && ctx.Err() == nil {
				plan.Segments[i].Reason = "candidate_verification_deferred"
				continue
			}
			return ProxyRangePlan{}, e
		}
		plan.Segments[i] = segment
		if segment.State == "ready" && segment.PlaybackStartMS != nil && segment.PlaybackEndMS != nil {
			plan.CoveredMS += proxyCoverage(segment.StartMS, segment.EndMS, *segment.PlaybackStartMS, *segment.PlaybackEndMS, req.StartMS, req.EndMS)
		}
	}
	if err = checkSource(); err != nil {
		return ProxyRangePlan{}, err
	}
	plan.WindowComplete = plan.SourceVerified && plan.CoveredMS == req.EndMS-req.StartMS
	plan.SourceComplete = plan.WindowComplete && req.StartMS == 0 && req.EndMS == duration
	return plan, nil
}
