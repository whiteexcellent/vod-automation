package composition

import (
	"context"
	"math"
)

const (
	MultitrackLongVersion             = 3
	MaxMultitrackLongDurationMS int64 = MaxDurationMS
	MaxMultitrackLongTracks           = 16
	MaxMultitrackLongLayers           = 256
	MaxMultitrackLongJSONBytes        = 512 << 10
	MaxMultitrackRangeMS        int64 = 600000
	MaxMultitrackPreviewRangeMS int64 = 30000
	MaxMultitrackChunks               = 4096
)

// All intervals are half-open. StartMS and EndMS use document time;
// LocalStartMS and SourceStartMS preserve the original layer/media clocks.
type MultitrackRangeLayer struct {
	TrackID       string `json:"trackId"`
	LayerID       string `json:"layerId"`
	Kind          string `json:"kind"`
	AssetID       string `json:"assetId,omitempty"`
	StartMS       int64  `json:"startMS"`
	EndMS         int64  `json:"endMS"`
	LocalStartMS  int64  `json:"localStartMS"`
	SourceStartMS int64  `json:"sourceStartMS"`
}

type MultitrackRangePlan struct {
	StartMS    int64                  `json:"startMS"`
	EndMS      int64                  `json:"endMS"`
	References []MultitrackReference  `json:"references"`
	Layers     []MultitrackRangeLayer `json:"layers"`
}

type multitrackBudget struct {
	layers, visuals, inputs int
	surfaces                int64
}

func (b *multitrackBudget) add(kind string, l MultitrackLayer) {
	b.layers++
	if kind != "text" {
		b.inputs++
	}
	if multitrackVisual(kind) {
		b.visuals++
		_, _, w, h := multitrackSurface(l)
		b.surfaces += int64(w) * int64(h)
	}
}

func (b multitrackBudget) valid() bool {
	return b.layers <= MaxMultitrackLayers && b.visuals <= MaxMultitrackVisuals &&
		b.inputs <= MaxMultitrackInputs && b.surfaces <= maxMultitrackSurfaces
}

// The active budget can only increase at a layer start. Checking all starts
// exactly (including tied starts and half-open ends) is bounded by 256^2.
func validateMultitrackLongConcurrency(d MultitrackDocument) error {
	for _, t := range d.Tracks {
		for _, l := range t.Layers {
			var b multitrackBudget
			for _, track := range d.Tracks {
				for _, active := range track.Layers {
					if active.StartMS <= l.StartMS && l.StartMS < active.StartMS+active.DurationMS {
						b.add(track.Kind, active)
					}
				}
			}
			if !b.valid() {
				return invalid("multitrack active layer, input or surface budget")
			}
		}
	}
	return nil
}

func multitrackRangeBounds(d MultitrackDocument, startMS, endMS int64) error {
	if startMS < 0 || startMS >= endMS || endMS > d.DurationMS ||
		!multitrackAligned(startMS, d.FPS) || !multitrackAligned(endMS, d.FPS) {
		return invalid("multitrack range must be within timeline on frame boundaries")
	}
	return nil
}

func multitrackRangeBudget(d MultitrackDocument, startMS, endMS int64) multitrackBudget {
	var b multitrackBudget
	for _, t := range d.Tracks {
		for _, l := range t.Layers {
			if l.StartMS < endMS && l.StartMS+l.DurationMS > startMS {
				b.add(t.Kind, l)
			}
		}
	}
	return b
}

func planMultitrackRange(d MultitrackDocument, startMS, endMS int64) (MultitrackRangePlan, error) {
	p := MultitrackRangePlan{StartMS: startMS, EndMS: endMS, References: []MultitrackReference{}, Layers: []MultitrackRangeLayer{}}
	if err := multitrackRangeBounds(d, startMS, endMS); err != nil {
		return p, err
	}
	if endMS-startMS > MaxMultitrackRangeMS {
		return p, invalid("multitrack range duration limit")
	}
	if !multitrackRangeBudget(d, startMS, endMS).valid() {
		return p, invalid("multitrack range graph budget; request smaller windows")
	}
	seen := map[MultitrackReference]bool{}
	for _, t := range d.Tracks {
		for _, l := range t.Layers {
			start, end := max(startMS, l.StartMS), min(endMS, l.StartMS+l.DurationMS)
			if start >= end {
				continue
			}
			r := MultitrackRangeLayer{
				TrackID: t.ID, LayerID: l.ID, Kind: t.Kind, AssetID: l.AssetID,
				StartMS: start, EndMS: end, LocalStartMS: start - l.StartMS,
			}
			if multitrackAudio(t.Kind) {
				r.SourceStartMS = l.SourceStartMS + r.LocalStartMS
			}
			p.Layers = append(p.Layers, r)
			if l.AssetID != "" {
				ref := MultitrackReference{AssetID: l.AssetID, Kind: t.Kind}
				if !seen[ref] {
					seen[ref] = true
					p.References = append(p.References, ref)
				}
			}
		}
	}
	return p, nil
}

// PlanMultitrackRange validates the document but never resolves or reads media.
// The union of intersecting layers must fit a single bounded render graph.
func PlanMultitrackRange(d MultitrackDocument, startMS, endMS int64) (MultitrackRangePlan, error) {
	if err := d.Validate(); err != nil {
		return MultitrackRangePlan{}, err
	}
	return planMultitrackRange(d, startMS, endMS)
}

// The smallest integral millisecond step on the document's frame grid.
func multitrackGridMS(fps int) int64 {
	for ms := int64(1); ms <= 1000; ms++ {
		if multitrackAligned(ms, fps) {
			return ms
		}
	}
	return 1000
}

// PlanMultitrackChunks greedily selects the longest aligned bounded chunk
// from each start. This is a planning contract, not a claim that independently
// AAC/H.264 encoded chunks can be concatenated without boundary artifacts.
func PlanMultitrackChunks(d MultitrackDocument, startMS, endMS, maxChunkMS int64) ([]MultitrackRangePlan, error) {
	if err := d.Validate(); err != nil {
		return nil, err
	}
	if err := multitrackRangeBounds(d, startMS, endMS); err != nil {
		return nil, err
	}
	grid := multitrackGridMS(d.FPS)
	if maxChunkMS < grid || maxChunkMS > MaxMultitrackRangeMS {
		return nil, invalid("multitrack chunk duration limit")
	}
	var plans []MultitrackRangePlan
	for startMS < endMS {
		if len(plans) >= MaxMultitrackChunks {
			return nil, invalid("multitrack chunk count limit")
		}
		// The budget is monotonic in end time; find the longest fitting grid
		// interval without allocating trial plans.
		lo, hi := int64(0), min(endMS-startMS, maxChunkMS)/grid
		for lo < hi {
			mid := lo + (hi-lo+1)/2
			if multitrackRangeBudget(d, startMS, startMS+mid*grid).valid() {
				lo = mid
			} else {
				hi = mid - 1
			}
		}
		if lo == 0 {
			return nil, invalid("multitrack cannot fit one aligned chunk")
		}
		p, err := planMultitrackRange(d, startMS, startMS+lo*grid)
		if err != nil {
			return nil, err
		}
		plans = append(plans, p)
		startMS = p.EndMS
	}
	return plans, nil
}

type multitrackLayerPhase struct {
	localStartMS, originalDurationMS int64
}

// A range seek is supported only when the requested source origin and its
// original layer origin lie on an integer source frame grid. A decoded PTS
// audit subsequently checks every consumed frame; metadata alone is not a
// proof of fixed cadence. The one-second preroll is bounded even hours into
// a source and lets the decoder settle before trimming.
func prepareMultitrackRangeSources(layers []multitrackPreparedLayer, phases map[string]multitrackLayerPhase) error {
	for i := range layers {
		p := &layers[i]
		if !multitrackAudio(p.kind) {
			continue
		}
		l := p.layer
		p.rangePrerollMS = min(l.SourceStartMS, int64(1000))
		if p.kind == "video" {
			rate := p.video.FPS()
			integer := int(math.Round(rate))
			phase := phases[l.ID]
			if integer < 5 || integer > 120 || math.Abs(rate-float64(integer)) > .001 ||
				!multitrackAligned(l.SourceStartMS, integer) ||
				!multitrackAligned(l.SourceStartMS-phase.localStartMS, integer) {
				return invalid("multitrack range source frame grid cannot be proven")
			}
			// Container-relative seek is only unambiguous with a known
			// zero-origin video stream. Unknown/nonzero origins need a
			// dedicated source-time mapping before range rendering.
			if p.video.StartSeconds == nil || math.Abs(*p.video.StartSeconds) > .001 {
				return invalid("multitrack range source video origin is not zero")
			}
			p.rangeSourceRate = integer
		}
		if p.hasAudio && p.audio.SampleRate != 48000 {
			return invalid("multitrack range audio requires a verified 48 kHz source grid")
		}
	}
	return nil
}

// Keep all original transforms and keyframes. Only placement, duration, and
// source offset are clipped; the separate phase restores the original clock.
func multitrackRangeDocument(d MultitrackDocument, p MultitrackRangePlan) (MultitrackDocument, map[string]multitrackLayerPhase) {
	clipped := d
	clipped.DurationMS = p.EndMS - p.StartMS
	clipped.Tracks = nil
	phases := make(map[string]multitrackLayerPhase, len(p.Layers))
	for _, track := range d.Tracks {
		t := MultitrackTrack{ID: track.ID, Kind: track.Kind}
		for _, l := range track.Layers {
			start, end := max(p.StartMS, l.StartMS), min(p.EndMS, l.StartMS+l.DurationMS)
			if start >= end {
				continue
			}
			phase := multitrackLayerPhase{localStartMS: start - l.StartMS, originalDurationMS: l.DurationMS}
			phases[l.ID] = phase
			l.StartMS, l.DurationMS = start-p.StartMS, end-start
			if multitrackAudio(t.Kind) {
				l.SourceStartMS += phase.localStartMS
			}
			t.Layers = append(t.Layers, l)
		}
		if len(t.Layers) > 0 {
			clipped.Tracks = append(clipped.Tracks, t)
		}
	}
	return clipped, phases
}

// RenderMultitrackRangeWithOptions emits an independently verified MP4 with
// zero-based output PTS. A caller-supplied ASS overlay must use the same
// range-relative clock. This API does not publish a whole long timeline.
func (s *Service) RenderMultitrackRangeWithOptions(ctx context.Context, d MultitrackDocument, startMS, endMS int64, resolve Resolver, output string, opts MultitrackRenderOptions) (Report, error) {
	p, err := PlanMultitrackRange(d, startMS, endMS)
	if err != nil {
		return Report{}, err
	}
	clipped, phases := multitrackRangeDocument(d, p)
	return s.renderMultitrack(ctx, clipped, resolve, output, opts, phases, false)
}

// RenderMultitrackSection produces a verified, independently decodable H.264
// and lossless stereo ALAC intermediate. ASS, if supplied, is range-relative.
// It is deliberately separate from the preview API's AAC output.
func (s *Service) RenderMultitrackSection(ctx context.Context, d MultitrackDocument, startMS, endMS int64, resolve Resolver, output string, opts MultitrackRenderOptions) (Report, error) {
	p, err := PlanMultitrackRange(d, startMS, endMS)
	if err != nil {
		return Report{}, err
	}
	if d.Version != MultitrackLongVersion {
		return Report{}, invalid("full render requires V3")
	}
	clipped, phases := multitrackRangeDocument(d, p)
	return s.renderMultitrack(ctx, clipped, resolve, output, opts, phases, true)
}
