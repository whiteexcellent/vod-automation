package media

import (
	"context"
	"errors"
	"fmt"
	"math"
)

// A complete copy-concat proof is deliberately bounded by the existing
// packet evidence budget. A long or otherwise unprovable selection requires
// an explicit encode decision; a clean FFmpeg exit alone is not proof.
type copyConcatEvidence struct {
	infos     []MediaInfo
	sources   []qualityScanEvidence
	durations []float64
	offsets   []float64
	streaming *copyConcatStreamingProof
}

type copyTrackBounds struct {
	firstDTS, lastDTS, firstPTS, endPTS, tick float64
}

// Only complete, measured AAC seam overlap can authorize a pre-render Auto
// encode plan. Missing evidence and generic copy failures never carry this.
var errCopyConcatAACSeam = errors.New("measured AAC concat seam overlap")

func copyConcatError(detail string) error {
	return fmt.Errorf("%w: %s; choose explicit encode mode or use independently verified compatible inputs", ErrCopyConcatUnsafe, detail)
}

func copyPacketBounds(t *qualityTrackEvidence) (copyTrackBounds, error) {
	var b copyTrackBounds
	if t == nil || len(t.times) == 0 || !t.allHashes || len(t.packetHashes) != len(t.times) {
		return b, errors.New("complete ordered packet hashes unavailable")
	}
	base, ok := qualityRational(t.stream.TimeBase)
	if !ok || base.value() > .005 {
		return b, errors.New("missing or coarse packet time base")
	}
	b.tick, b.firstPTS, b.endPTS = base.value(), math.Inf(1), math.Inf(-1)
	var previousDTS, previousPTS int64
	for i, packet := range t.times {
		if !packet.hasPTS || !packet.hasDTS || !packet.hasDuration || packet.duration <= 0 {
			return b, errors.New("missing packet PTS, DTS or positive duration")
		}
		if i > 0 && (packet.dts <= previousDTS || (t.stream.Type == "audio" && packet.pts <= previousPTS)) {
			return b, errors.New("source packet decode or audio presentation order is not strictly increasing")
		}
		pts, ptsOK := qualityTickDelta(packet.pts, 0, base)
		dts, dtsOK := qualityTickDelta(packet.dts, 0, base)
		duration, durationOK := qualityTickDelta(packet.duration, 0, base)
		if !ptsOK || !dtsOK || !durationOK {
			return b, errors.New("packet timestamp exceeds bounded precision")
		}
		if i == 0 {
			b.firstDTS = dts
		}
		b.lastDTS = dts
		b.firstPTS = math.Min(b.firstPTS, pts)
		b.endPTS = math.Max(b.endPTS, pts+duration)
		previousDTS, previousPTS = packet.dts, packet.pts
	}
	return b, nil
}

func prepareCopyConcatEvidenceShort(parent context.Context, inputs []MediaInfo, segments []Segment, run qualityEvidenceRunner) (*copyConcatEvidence, error) {
	if len(inputs) < 2 || len(inputs) != len(segments) || len(inputs) > maxSegments {
		return nil, copyConcatError("invalid concat selection")
	}
	ctx, cancel := context.WithTimeout(parent, qualityEvidenceTimeout)
	defer cancel()
	p := &copyConcatEvidence{infos: inputs}
	cache := make(map[string]qualityScanEvidence)
	var bytes int64
	var totalDuration float64
	var elapsed float64
	var records int
	var primingDetail, nonAACPriming, aacSeamDetail string
	previous := make([]copyTrackBounds, len(inputs[0].Streams))
	// Validate the whole selection before any scan or Auto decision. An early
	// overlapping AAC seam must never authorize a long or unbounded render.
	for i, info := range inputs {
		if !fullSegment(segments[i]) || !copyCompatible(inputs[0], info) {
			return nil, copyConcatError(fmt.Sprintf("input %d is trimmed or has incompatible stream parameters", i+1))
		}
		if !qualityPacketEligible(info) || info.SizeBytes > qualityPacketMaxBytes-bytes || totalDuration+info.DurationSeconds > qualityPacketMaxSeconds {
			return nil, copyConcatError("complete concat proof exceeds bounded packet budget")
		}
		bytes += info.SizeBytes
		totalDuration += info.DurationSeconds
	}
	for i, info := range inputs {
		if err := parent.Err(); err != nil {
			return nil, err
		}
		origin, ok := qualityTimelineOrigin(info)
		if !ok {
			return nil, copyConcatError(fmt.Sprintf("input %d has no common timed stream origin", i+1))
		}
		// ffconcat's duration directive is measured in AV_TIME_BASE units.
		// Explicitly use the same rounded duration in planning and muxing.
		duration := math.Round(info.DurationSeconds*1e6) / 1e6
		offset := elapsed - origin
		scan, cached := cache[info.Path]
		if !cached {
			var err error
			scan, err = qualityRunScan(ctx, info, false, true, false, run)
			if err != nil {
				return nil, err
			}
			if err := parent.Err(); err != nil {
				return nil, err
			}
			if !scan.complete || scan.partial {
				return nil, copyConcatError(fmt.Sprintf("input %d packet evidence incomplete: %s", i+1, scan.reason))
			}
			cache[info.Path] = scan
		}
		for j, stream := range info.Streams {
			if stream.AttachedPicture || (stream.Type != "video" && stream.Type != "audio") {
				return nil, copyConcatError("copy concat supports only independently timed audio/video tracks")
			}
			track := scan.tracks[stream.Index]
			b, err := copyPacketBounds(track)
			if err != nil {
				return nil, copyConcatError(fmt.Sprintf("input %d stream %d: %v", i+1, stream.Index, err))
			}
			records += len(track.times)
			if records > qualityScanMaxRecords {
				return nil, copyConcatError("combined packet count exceeds evidence budget")
			}
			// First compare the actual DTS seam. In particular, separately
			// encoded AAC often starts at -1024 samples and overlaps the
			// previous file's final packet despite matching stream headers.
			if i > 0 {
				prev := previous[j]
				firstDTS := b.firstDTS + offset
				if firstDTS <= prev.lastDTS+1e-9 {
					detail := fmt.Sprintf("input %d stream %d DTS seam overlaps (previous %.9fs, next %.9fs)", i+1, stream.Index, prev.lastDTS, firstDTS)
					if stream.Type != "audio" || stream.Codec != "aac" {
						return nil, copyConcatError(detail)
					}
					if aacSeamDetail == "" {
						aacSeamDetail = detail
					}
				}
				gap := b.firstPTS + offset - prev.endPTS
				if math.Abs(gap) > math.Max(b.tick, prev.tick)+2e-6 {
					detail := fmt.Sprintf("input %d stream %d presentation seam has %.9fs gap/overlap", i+1, stream.Index, gap)
					if stream.Type != "audio" || stream.Codec != "aac" || gap > 0 {
						return nil, copyConcatError(detail)
					}
					if aacSeamDetail == "" {
						aacSeamDetail = detail
					}
				}
			}
			// Even if shifting compressed packets would make DTS monotone,
			// it would not prove that interior priming/padding is inaudible.
			if stream.Type == "audio" {
				start, startOK := qualityStart(stream)
				if !startOK {
					return nil, copyConcatError(fmt.Sprintf("input %d stream %d has unproven audio presentation start", i+1, stream.Index))
				}
				if track.trimSideData || b.firstPTS < start-b.tick-1e-9 {
					detail := fmt.Sprintf("input %d stream %d has audio priming/padding", i+1, stream.Index)
					if stream.Codec != "aac" && nonAACPriming == "" {
						nonAACPriming = detail
					}
					if primingDetail == "" {
						primingDetail = detail
					}
				}
			}
			b.firstDTS += offset
			b.lastDTS += offset
			b.firstPTS += offset
			b.endPTS += offset
			previous[j] = b
		}
		p.sources = append(p.sources, scan)
		p.durations = append(p.durations, duration)
		p.offsets = append(p.offsets, offset)
		elapsed += duration
	}
	if err := parent.Err(); err != nil {
		return nil, err
	}
	if ctx.Err() != nil {
		return nil, copyConcatError("complete concat proof exceeded time budget")
	}
	if nonAACPriming != "" {
		return nil, copyConcatError(nonAACPriming)
	}
	if aacSeamDetail != "" {
		// All requested sources and tracks were independently inspected.
		// Only now may Auto resolve this measured copy incompatibility.
		return nil, fmt.Errorf("%w: %w: %s; choose explicit encode mode or use independently verified compatible inputs", ErrCopyConcatUnsafe, errCopyConcatAACSeam, aacSeamDetail)
	}
	if primingDetail != "" {
		return nil, copyConcatError(primingDetail)
	}
	return p, nil
}

func (p *copyConcatEvidence) verify(r *QualityReport, output MediaInfo, scan qualityScanEvidence) error {
	reject := func(status QualityStatus, detail string) error {
		r.PacketPTSVerified = false
		r.add("evidence.concat.packetSeams", status, "complete ordered source packets and measured joins", "", detail, true)
		return errors.Join(ErrExportQuality, copyConcatError(detail))
	}
	if !scan.complete || scan.partial {
		return reject(QualityUnknown, "staged concat packet evidence incomplete: "+scan.reason)
	}
	if len(output.Streams) != len(p.infos[0].Streams) {
		return reject(QualityRegression, "staged concat stream inventory changed")
	}
	var commonShift float64
	var commonTick float64
	haveShift := false
	var total int
	for j, stream := range output.Streams {
		if stream.Type != p.infos[0].Streams[j].Type {
			return reject(QualityRegression, "staged concat stream ordering changed")
		}
		target := scan.tracks[stream.Index]
		if _, err := copyPacketBounds(target); err != nil {
			return reject(QualityUnknown, fmt.Sprintf("output stream %d: %v", stream.Index, err))
		}
		if target.trimSideData {
			return reject(QualityUnknown, "staged concat introduced packet trim side data")
		}
		targetBase, _ := qualityRational(target.stream.TimeBase)
		pos := 0
		var trackShift float64
		for i, sourceScan := range p.sources {
			source := sourceScan.tracks[p.infos[i].Streams[j].Index]
			n := len(source.times)
			if n > len(target.times)-pos {
				return reject(QualityRegression, fmt.Sprintf("output stream %d lost packets", stream.Index))
			}
			part := &qualityTrackEvidence{stream: target.stream, times: target.times[pos : pos+n]}
			for k, digest := range source.packetHashes {
				if digest != target.packetHashes[pos+k] {
					return reject(QualityRegression, fmt.Sprintf("output stream %d segment %d ordered packet payload changed", stream.Index, i+1))
				}
			}
			for _, dts := range []bool{false, true} {
				if status, detail := qualityCompareTimes(source, part, dts); status != QualityPreserved {
					return reject(status, fmt.Sprintf("output stream %d segment %d timestamps: %s", stream.Index, i+1, detail))
				}
			}
			if status, detail := qualityComparePacketDurations(source, part); status != QualityPreserved {
				return reject(status, fmt.Sprintf("output stream %d segment %d durations: %s", stream.Index, i+1, detail))
			}
			sourceBase, _ := qualityRational(source.stream.TimeBase)
			a, aOK := qualityTickDelta(source.times[0].pts, 0, sourceBase)
			b, bOK := qualityTickDelta(part.times[0].pts, 0, targetBase)
			if !aOK || !bOK {
				return reject(QualityUnknown, "cannot establish common concat presentation origin")
			}
			expectedOffset := p.offsets[i]
			tolerance := 2e-6
			if sourceBase == targetBase {
				// The concat demuxer rescales the microsecond shift to
				// the stream time base. With an unchanged time base,
				// require that exact rounded shift, not a whole-packet
				// or extra-tick seam tolerance.
				expectedOffset = math.Round(expectedOffset/sourceBase.value()) * sourceBase.value()
			} else {
				tolerance += sourceBase.value() + targetBase.value()
			}
			shift := b - a - expectedOffset
			if !haveShift {
				commonShift, commonTick, haveShift = shift, sourceBase.value()+targetBase.value(), true
			}
			// Each source's complete PTS/DTS sequence was matched above.
			// Require the same planned shift for every segment and track,
			// allowing only the muxer's timestamp quantization.
			if i == 0 {
				trackShift = shift
				if math.Abs(shift-commonShift) > commonTick+sourceBase.value()+targetBase.value()+2e-6 {
					return reject(QualityRegression, fmt.Sprintf("output stream %d relative track origin changed by %.9fs", stream.Index, shift-commonShift))
				}
			} else if math.Abs(shift-trackShift) > tolerance {
				return reject(QualityRegression, fmt.Sprintf("output stream %d segment %d join offset changed by %.9fs", stream.Index, i+1, shift-trackShift))
			}
			pos += n
		}
		if pos != len(target.times) {
			return reject(QualityRegression, fmt.Sprintf("output stream %d added packets", stream.Index))
		}
		total += pos
	}
	if r.Blocking {
		_, err := r.result()
		return err
	}
	r.PacketPTSVerified = true
	r.add("evidence.concat.packetSeams", QualityPreserved, qualityInt(int64(total)), qualityInt(int64(total)),
		"complete ordered compressed payload, packet PTS/DTS, duration and common segment shifts verified", false)
	return nil
}

const fullCopyVFRRateField = "video[0].averageFrameRate"

// Defer only the conflicting VFR rate header in a bounded full single-video
// copy with unchanged reported frame count. Keep every unrelated metadata
// rejection intact. No metadata-only caller can use this adjudication.
func deferFullCopyVFRRateCheck(r *QualityReport, inputs []MediaInfo, output MediaInfo, segments []Segment, mode Mode) bool {
	if mode != ModeCopy || len(inputs) != 1 || len(segments) != 1 || !fullSegment(segments[0]) {
		return false
	}
	a, aOK := qualityDecodeEligible(inputs[0])
	b, bOK := qualityDecodeEligible(output)
	avg, nominal := qualityRatio(a.AverageFrameRate), qualityRatio(a.FrameRate)
	if !aOK || !bOK || a.FrameCount <= 0 || a.FrameCount != b.FrameCount || !qualityPositive(avg) ||
		!qualityPositive(nominal) || math.Abs(avg-nominal) <= avg*.01 {
		return false
	}
	index := -1
	for i, check := range r.Checks {
		if !check.Blocking {
			continue
		}
		if index >= 0 || check.Field != fullCopyVFRRateField || check.Status != QualityRegression {
			return false
		}
		index = i
	}
	if index < 0 {
		return false
	}
	r.Checks[index].Blocking = false
	r.Checks[index].Status = QualityUnknown
	r.Checks[index].Detail = "VFR aggregate header disagreement; complete independent packet and decoded frame proof required"
	rebuildQualityReport(r)
	return true
}

func rebuildQualityReport(r *QualityReport) {
	checks := r.Checks
	*r = QualityReport{Status: QualityPreserved, MetadataOnly: r.MetadataOnly, PacketPTSVerified: r.PacketPTSVerified}
	for _, c := range checks {
		r.add(c.Field, c.Status, c.Expected, c.Actual, c.Detail, c.Blocking)
	}
}

func requireFullCopyVFRRateEvidence(r *QualityReport, output MediaInfo) error {
	preserved := func(field, expected string) bool {
		for _, c := range r.Checks {
			if c.Field == field && c.Status == QualityPreserved && !c.Blocking && (expected == "" || c.Expected == expected) {
				return true
			}
		}
		return false
	}
	verified := r.PacketPTSVerified && !r.MetadataOnly && !r.Blocking &&
		preserved("evidence.video.decodedFrameCount", "") &&
		preserved("evidence.video.decodedFrameOrder", "increasing") &&
		preserved("evidence.video.decodedFramePTS", "") &&
		preserved("evidence.video.decodedCadence", "variable_observed_spacing")
	for _, stream := range output.Streams {
		if (stream.Type == "video" || stream.Type == "audio") && !stream.AttachedPicture {
			verified = verified && preserved(fmt.Sprintf("evidence.output.stream[%d].dtsOrder", stream.Index), "")
		}
	}
	for i, c := range r.Checks {
		if c.Field == fullCopyVFRRateField {
			if verified {
				r.Checks[i].Status = QualityTransformed
				r.Checks[i].Detail = "aggregate VFR header changed; complete ordered packet payload and PTS/DTS plus decoded variable frame spacing match"
			} else {
				r.Checks[i].Blocking = true
				r.Checks[i].Detail = "VFR header disagreement could not be adjudicated by complete packet and decoded frame evidence"
			}
			rebuildQualityReport(r)
			_, err := r.result()
			return err
		}
	}
	return ErrExportQuality
}
