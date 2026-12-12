package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/assets"
	"github.com/whiteexcellent/vod-automation/internal/composition"
	"github.com/whiteexcellent/vod-automation/internal/jobs"
)

const AudioWaveformKind = "media_waveform"
const maxAudioWaveformResultBytes = 256 << 10

// Only immutable catalog source assets are supported. Analysis never
// registers an asset, changes a project, or substitutes a proxy.
type AudioWaveformPayload struct {
	Version      int    `json:"version"`
	AssetID      string `json:"asset_id"`
	SourceSHA256 string `json:"source_sha256"`
	SourceBytes  int64  `json:"source_bytes"`
	StartMS      int64  `json:"start_ms"`
	EndMS        int64  `json:"end_ms"`
	Bins         int    `json:"bins"`
}

func (p AudioWaveformPayload) request() composition.AudioWaveformRequest {
	return composition.AudioWaveformRequest{StartMS: p.StartMS, EndMS: p.EndMS, Bins: p.Bins}
}

type AudioWaveformResult struct {
	Version       int                               `json:"version"`
	Profile       string                            `json:"profile"`
	DecoderSHA256 string                            `json:"decoder_sha256"`
	AssetID       string                            `json:"asset_id"`
	SourceSHA256  string                            `json:"source_sha256"`
	SourceBytes   int64                             `json:"source_bytes"`
	StartMS       int64                             `json:"start_ms"`
	EndMS         int64                             `json:"end_ms"`
	RequestedBins int                               `json:"requested_bins"`
	Analysis      composition.AudioWaveformAnalysis `json:"analysis"`
}

type AudioWaveformEngine interface {
	AnalyzeAudioWaveform(context.Context, string, composition.AudioWaveformRequest) (composition.AudioWaveformAnalysis, error)
}

type AudioWaveformJobs struct {
	Library *assets.Library
	Engine  AudioWaveformEngine
}

func decodeAudioWaveformPayload(raw json.RawMessage) (AudioWaveformPayload, error) {
	var p AudioWaveformPayload
	if len(raw) > 2048 || !uniqueCleanupJSON(raw) || strictJSON(raw, &p) != nil {
		return p, jobs.ErrInvalid
	}
	// Disallow null, absent, noncanonical-case and duplicate fields before
	// encoding/json can collapse a zero-valued start or case alias.
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil || len(fields) != 7 {
		return p, jobs.ErrInvalid
	}
	for _, key := range []string{"version", "asset_id", "source_sha256", "source_bytes", "start_ms", "end_ms", "bins"} {
		v, ok := fields[key]
		if !ok || bytes.Equal(bytes.TrimSpace(v), []byte("null")) {
			return p, jobs.ErrInvalid
		}
	}
	if p.Version != 1 || !localID.MatchString(p.AssetID) || !validProxySHA(p.SourceSHA256) || p.SourceBytes <= 0 ||
		p.SourceBytes > 1<<53-1 || p.request().Validate() != nil {
		return p, jobs.ErrInvalid
	}
	return p, nil
}

func (m AudioWaveformJobs) catalog(ctx context.Context, p AudioWaveformPayload) (jobs.CatalogAsset, error) {
	if m.Library == nil || m.Library.Store == nil {
		return jobs.CatalogAsset{}, jobs.ErrInvalid
	}
	a, err := m.Library.Store.CatalogAsset(ctx, p.AssetID)
	if err != nil {
		return a, err
	}
	kind := assets.MediaType(a.Name)
	if a.Role != "source" || (!strings.HasPrefix(kind, "audio/") && !strings.HasPrefix(kind, "video/")) {
		return a, jobs.ErrInvalid
	}
	if a.ID != p.AssetID || a.Bytes != p.SourceBytes || a.SHA256 != p.SourceSHA256 {
		return a, jobs.ErrConflict
	}
	return a, nil
}

func (m AudioWaveformJobs) Validate(ctx context.Context, r jobs.Request) error {
	if r.Kind != AudioWaveformKind || m.Engine == nil {
		return jobs.ErrInvalid
	}
	p, err := decodeAudioWaveformPayload(r.Payload)
	if err != nil {
		return err
	}
	_, err = m.catalog(ctx, p)
	return err
}

func waveformFailure(ctx context.Context, err error) jobs.Outcome {
	if errors.Is(err, context.Canceled) || errors.Is(err, jobs.ErrCancelRequested) || errors.Is(ctx.Err(), context.Canceled) {
		return jobs.Outcome{State: jobs.Canceled, Message: "Audio waveform analysis canceled; no result published."}
	}
	if errors.Is(err, jobs.ErrConflict) || errors.Is(err, jobs.ErrLeaseLost) {
		return jobs.Outcome{State: jobs.NeedsReview, Message: "Audio waveform source identity or job lease changed; no result published."}
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return jobs.Outcome{State: jobs.Failed, Message: "Audio waveform exceeded its bounded analysis deadline."}
	}
	if errors.Is(err, composition.ErrAudioWaveformTiming) || errors.Is(err, composition.ErrAudioWaveformSamples) {
		return jobs.Outcome{State: jobs.Failed, Message: "Decoded samples did not prove the exact contiguous requested interval; no waveform published."}
	}
	if errors.Is(err, composition.ErrAudioWaveformUnsupported) {
		return jobs.Outcome{State: jobs.Failed, Message: "Unsupported audio source or decoder: native 48 kHz mono/stereo and verified zero-origin sample clock required."}
	}
	// Do not expose a decoder's stderr or native filesystem paths.
	return jobs.Outcome{State: jobs.Failed, Message: "Audio waveform analysis unavailable for this source."}
}

func validWaveformStats(s composition.AudioWaveformChannelStats, count int64) bool {
	for _, v := range []float64{s.Min, s.Max, s.Peak, s.RMS} {
		if math.IsNaN(v) || math.IsInf(v, 0) || math.Abs(v) > math.MaxFloat32 {
			return false
		}
	}
	return count > 0 && s.Min <= s.Max && s.Peak == max(math.Abs(s.Min), math.Abs(s.Max)) && s.RMS >= 0 &&
		s.RMS <= s.Peak*(1+1e-12) && s.FullScaleSamples >= 0 && s.FullScaleSamples <= count && s.OverloadSamples >= 0 && s.OverloadSamples <= s.FullScaleSamples &&
		(s.Peak >= 1) == (s.FullScaleSamples > 0) && (s.Peak > 1) == (s.OverloadSamples > 0)
}

func validAudioWaveformAnalysis(a composition.AudioWaveformAnalysis, p AudioWaveformPayload) bool {
	if !validProxySHA(a.DecoderSHA256) {
		return false
	}
	if a.Status == "no_audio" {
		return a.SampleRate == 0 && a.Channels == 0 && a.StreamIndex == nil && a.StartSample == nil && a.EndSample == nil && a.SampleCount == 0 && len(a.ChannelStats) == 0 && len(a.Bins) == 0
	}
	start, end := p.StartMS*48, p.EndMS*48
	if a.Status != "ok" || a.SampleRate != 48000 || a.Channels < 1 || a.Channels > 2 || a.StreamIndex == nil || *a.StreamIndex < 0 || *a.StreamIndex > 1023 ||
		a.StartSample == nil || *a.StartSample != start || a.EndSample == nil || *a.EndSample != end || a.SampleCount != end-start ||
		len(a.ChannelStats) != a.Channels || len(a.Bins) != p.Bins {
		return false
	}
	for c, s := range a.ChannelStats {
		if !validWaveformStats(s, end-start) {
			return false
		}
		var full, overload int64
		lo, hi, energy := math.Inf(1), math.Inf(-1), float64(0)
		for i, b := range a.Bins {
			loSample := start + int64(i)*(end-start)/int64(p.Bins)
			hiSample := start + int64(i+1)*(end-start)/int64(p.Bins)
			if b.StartSample != loSample || b.EndSample != hiSample || len(b.ChannelStats) != a.Channels {
				return false
			}
			x := b.ChannelStats[c]
			if !validWaveformStats(x, hiSample-loSample) {
				return false
			}
			full += x.FullScaleSamples
			overload += x.OverloadSamples
			lo = min(lo, x.Min)
			hi = max(hi, x.Max)
			energy += x.RMS * x.RMS * float64(hiSample-loSample)
		}
		rms := math.Sqrt(energy / float64(end-start))
		if full != s.FullScaleSamples || overload != s.OverloadSamples || lo != s.Min || hi != s.Max ||
			math.Abs(rms-s.RMS) > max(1e-15, 1e-9*s.RMS) {
			return false
		}
	}
	return true
}

// The same read handle is held through both digest passes. Guard the path
// given to the local decoder against catalog, size, identity and mtime
// changes. This is not a claim of adversarial filesystem atomicity.
func (m AudioWaveformJobs) checkSource(ctx context.Context, p AudioWaveformPayload, want jobs.CatalogAsset, st os.FileInfo, path string) error {
	a, err := m.catalog(ctx, p)
	if err != nil || a.Role != want.Role || !sameCommittedAsset(a.Asset, want.Asset) {
		return jobs.ErrConflict
	}
	rooted, err := m.Library.Root.Lstat(a.Filename)
	if err != nil || !rooted.Mode().IsRegular() || !os.SameFile(st, rooted) || rooted.Size() != a.Bytes || !rooted.ModTime().Equal(st.ModTime()) {
		return jobs.ErrConflict
	}
	current, err := os.Lstat(path)
	if err != nil || !current.Mode().IsRegular() || !os.SameFile(st, current) || current.Size() != a.Bytes || !current.ModTime().Equal(st.ModTime()) {
		return jobs.ErrConflict
	}
	return ctx.Err()
}

func (m AudioWaveformJobs) Render(ctx context.Context, j jobs.Job, progress func(int) error) jobs.Outcome {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	if m.Engine == nil || m.Library == nil || m.Library.Store == nil || j.Kind != AudioWaveformKind {
		return waveformFailure(ctx, jobs.ErrInvalid)
	}
	p, err := decodeAudioWaveformPayload(j.Payload)
	if err != nil {
		return waveformFailure(ctx, err)
	}
	release, err := m.Library.Acquire(ctx)
	if err != nil {
		return waveformFailure(ctx, err)
	}
	defer release()
	lease := func() error { return m.Library.Store.CheckLeaseChecked(ctx, j) }
	if err = lease(); err != nil {
		return waveformFailure(ctx, err)
	}
	current, err := m.Library.Store.Get(ctx, j.ID)
	if err != nil || current.Kind != j.Kind || !bytes.Equal(current.Payload, j.Payload) || len(current.Result) != 0 {
		return waveformFailure(ctx, jobs.ErrConflict)
	}
	want, err := m.catalog(ctx, p)
	if err != nil {
		return waveformFailure(ctx, err)
	}
	a, file, err := m.Library.OpenAsset(ctx, p.AssetID)
	if err != nil {
		return waveformFailure(ctx, err)
	}
	defer file.Close()
	if !sameCommittedAsset(a, want.Asset) {
		return waveformFailure(ctx, jobs.ErrConflict)
	}
	st, err := file.Stat()
	if err != nil {
		return waveformFailure(ctx, err)
	}
	path := filepath.Join(m.Library.Path, a.Filename)
	check := func() error {
		if err := lease(); err != nil {
			return err
		}
		return m.checkSource(ctx, p, want, st, path)
	}
	verify := func() error {
		if err := check(); err != nil {
			return err
		}
		sum, n, err := hashOpenAsset(ctx, file)
		if err != nil {
			return err
		}
		if sum != p.SourceSHA256 || n != p.SourceBytes {
			return jobs.ErrConflict
		}
		return check()
	}
	if err = verify(); err != nil {
		return waveformFailure(ctx, err)
	}
	if progress != nil {
		if err = progress(10); err != nil {
			return waveformFailure(ctx, err)
		}
	}
	if err = check(); err != nil {
		return waveformFailure(ctx, err)
	}
	analysis, err := m.Engine.AnalyzeAudioWaveform(ctx, path, p.request())
	if err != nil {
		return waveformFailure(ctx, err)
	}
	if err = verify(); err != nil {
		return waveformFailure(ctx, err)
	}
	if !validAudioWaveformAnalysis(analysis, p) {
		return waveformFailure(ctx, composition.ErrAudioWaveformSamples)
	}
	result := AudioWaveformResult{Version: 1, Profile: composition.AudioWaveformProfile, DecoderSHA256: analysis.DecoderSHA256,
		AssetID: p.AssetID, SourceSHA256: p.SourceSHA256, SourceBytes: p.SourceBytes, StartMS: p.StartMS, EndMS: p.EndMS, RequestedBins: p.Bins, Analysis: analysis}
	raw, err := json.Marshal(result)
	if err != nil || len(raw) > maxAudioWaveformResultBytes {
		return waveformFailure(ctx, composition.ErrAudioWaveformSamples)
	}
	if progress != nil {
		if err = progress(95); err != nil {
			return waveformFailure(ctx, err)
		}
	}
	if err = check(); err != nil {
		return waveformFailure(ctx, err)
	}
	// The terminal Store transaction must independently fence the lease
	// and explicit cancellation after this last handler-side check.
	return jobs.Outcome{State: jobs.Succeeded, Result: raw}
}
