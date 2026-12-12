package media

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"hash"
	"math"
)

// Long copy concatenations use one SHA-256 sequence accumulator per stream
// and segment. Each fixed-width item includes the FFprobe packet SHA-256,
// normalized PTS/DTS, duration and AAC skip/discard side data. Memory remains
// O(streams * segments), regardless of packet count.
type copyPacketSegmentSummary struct {
	count                       int
	digest                      [sha256.Size]byte
	firstPTS, firstDTS, lastDTS int64
	minPTS, endPTS              int64
	offsetTicks                 int64
	trimSideData                bool
}

type copyConcatStreamingTrack struct {
	stream   Stream
	base     qualityFraction
	segments []copyPacketSegmentSummary
}

type copyConcatStreamingProof struct {
	streams      map[int]*copyConcatStreamingTrack
	streamOrder  []int
	durations    []float64
	offsets      []float64
	totalRecords int
}

type copyPacketSequence struct {
	hash                        hash.Hash
	count                       int
	firstPTS, firstDTS, lastDTS int64
	lastAudioPTS                int64
	minPTS, endPTS              int64
	hasLastAudioPTS             bool
	trimSideData                bool
}

func newCopyPacketSequence() *copyPacketSequence {
	return &copyPacketSequence{hash: sha256.New()}
}

func copyWriteInt64(h hash.Hash, value int64) {
	var raw [8]byte
	binary.BigEndian.PutUint64(raw[:], uint64(value))
	_, _ = h.Write(raw[:])
}

func copySafeDelta(value, origin int64) (int64, bool) {
	if (origin > 0 && value < math.MinInt64+origin) || (origin < 0 && value > math.MaxInt64+origin) {
		return 0, false
	}
	return value - origin, true
}

func copySafeAdd(value, offset int64) (int64, bool) {
	if (offset > 0 && value > math.MaxInt64-offset) || (offset < 0 && value < math.MinInt64-offset) {
		return 0, false
	}
	return value + offset, true
}

func copyOffsetTicks(seconds float64, base qualityFraction) (int64, bool) {
	if !qualityFinite(seconds) || base.den <= 0 || base.value() <= 0 {
		return 0, false
	}
	v := math.Round(seconds / base.value())
	if !qualityFinite(v) || math.Abs(v) > 1<<53 {
		return 0, false
	}
	return int64(v), true
}

func (s *copyPacketSequence) add(record qualityEvidenceRecord, stream Stream, base qualityFraction) error {
	if !record.hasPayload || !record.hasPTS || !record.hasDTS || !record.hasDuration || record.duration <= 0 {
		return errors.New("packet payload, PTS, DTS or positive duration unavailable")
	}
	if _, ok := qualityTickDelta(record.pts, 0, base); !ok {
		return errors.New("packet PTS outside bounded precision")
	}
	if _, ok := qualityTickDelta(record.dts, 0, base); !ok {
		return errors.New("packet DTS outside bounded precision")
	}
	if _, ok := qualityTickDelta(record.duration, 0, base); !ok {
		return errors.New("packet duration outside bounded precision")
	}
	if s.count > 0 && record.dts <= s.lastDTS {
		return errors.New("packet DTS is not strictly increasing in decode order")
	}
	if stream.Type == "audio" && s.hasLastAudioPTS && record.pts <= s.lastAudioPTS {
		return errors.New("audio packet PTS is not strictly increasing")
	}
	if s.count == 0 {
		s.firstPTS, s.firstDTS = record.pts, record.dts
		s.minPTS, s.endPTS = record.pts, record.pts
	}
	ptsDelta, ptsOK := copySafeDelta(record.pts, s.firstPTS)
	dtsDelta, dtsOK := copySafeDelta(record.dts, s.firstDTS)
	end, endOK := copySafeAdd(record.pts, record.duration)
	if !ptsOK || !dtsOK || !endOK {
		return errors.New("packet timeline overflow")
	}
	_, _ = s.hash.Write(record.payload[:])
	copyWriteInt64(s.hash, ptsDelta)
	copyWriteInt64(s.hash, dtsDelta)
	copyWriteInt64(s.hash, record.duration)
	copyWriteInt64(s.hash, record.trim.skipSamples)
	copyWriteInt64(s.hash, record.trim.discardPadding)
	s.minPTS = min(s.minPTS, record.pts)
	s.endPTS = max(s.endPTS, end)
	s.lastDTS = record.dts
	if stream.Type == "audio" {
		s.lastAudioPTS, s.hasLastAudioPTS = record.pts, true
	}
	s.trimSideData = s.trimSideData || record.trim.skipSamples != 0 || record.trim.discardPadding != 0
	s.count++
	return nil
}

func (s *copyPacketSequence) summary(offsetTicks int64) (copyPacketSegmentSummary, error) {
	if s == nil || s.count == 0 {
		return copyPacketSegmentSummary{}, errors.New("stream has no complete packets")
	}
	var digest [sha256.Size]byte
	copy(digest[:], s.hash.Sum(nil))
	return copyPacketSegmentSummary{
		count: s.count, digest: digest, firstPTS: s.firstPTS, firstDTS: s.firstDTS,
		lastDTS: s.lastDTS, minPTS: s.minPTS, endPTS: s.endPTS,
		offsetTicks: offsetTicks, trimSideData: s.trimSideData,
	}, nil
}

func prepareCopyConcatEvidence(parent context.Context, inputs []MediaInfo, segments []Segment, run qualityEvidenceRunner) (*copyConcatEvidence, error) {
	if len(inputs) >= 2 && len(inputs) == len(segments) && len(inputs) <= maxSegments {
		short := true
		var bytes int64
		var duration float64
		for _, info := range inputs {
			if !qualityPacketEligible(info) || info.SizeBytes > qualityPacketMaxBytes-bytes {
				short = false
			}
			bytes += info.SizeBytes
			duration += info.DurationSeconds
		}
		if duration > qualityPacketMaxSeconds || bytes > qualityPacketMaxBytes {
			short = false
		}
		if short {
			return prepareCopyConcatEvidenceShort(parent, inputs, segments, run)
		}
	}
	return prepareCopyConcatEvidenceStreaming(parent, inputs, segments, run)
}

func prepareCopyConcatEvidenceStreaming(parent context.Context, inputs []MediaInfo, segments []Segment, run qualityEvidenceRunner) (_ *copyConcatEvidence, retErr error) {
	if len(inputs) < 2 || len(inputs) != len(segments) || len(inputs) > 4 {
		return nil, copyConcatError("invalid long concat selection")
	}
	var totalBytes int64
	var totalDuration float64
	for i, info := range inputs {
		if !fullSegment(segments[i]) || !copyCompatible(inputs[0], info) {
			return nil, copyConcatError(fmt.Sprintf("input %d is trimmed or has incompatible streams", i+1))
		}
		if !qualityLongPacketEligible(info) || info.SizeBytes > qualityLongPacketMaxTotalBytes-totalBytes ||
			totalDuration+info.DurationSeconds > qualityLongPacketMaxSeconds {
			return nil, copyConcatError("long concat exceeds the 180-second/256-MiB evidence budget")
		}
		for _, stream := range info.Streams {
			if stream.AttachedPicture || (stream.Type != "video" && stream.Type != "audio" && stream.Type != "subtitle") {
				return nil, copyConcatError("long copy proof supports timed video, audio and subtitle streams only")
			}
			base, ok := qualityRational(stream.TimeBase)
			if !ok || base.value() > .005 {
				return nil, copyConcatError(fmt.Sprintf("input %d stream %d has a missing or coarse time base", i+1, stream.Index))
			}
		}
		if _, hasVideo := info.Video(); hasVideo {
			if _, ok := qualityLongDecodeEligible(info); !ok {
				return nil, copyConcatError(fmt.Sprintf("input %d exceeds the bounded independent decoded-frame cadence budget", i+1))
			}
		}
		totalBytes += info.SizeBytes
		totalDuration += info.DurationSeconds
	}
	ctx, cancel := context.WithTimeout(parent, qualityLongEvidenceTimeout)
	defer cancel()
	proof := &copyConcatStreamingProof{streams: make(map[int]*copyConcatStreamingTrack), durations: make([]float64, 0, len(inputs)), offsets: make([]float64, 0, len(inputs))}
	for _, stream := range inputs[0].Streams {
		base, _ := qualityRational(stream.TimeBase)
		proof.streamOrder = append(proof.streamOrder, stream.Index)
		proof.streams[stream.Index] = &copyConcatStreamingTrack{stream: stream, base: base}
	}
	var elapsed float64
	var primingDetail, nonAACPriming, aacSeamDetail string
	for i, info := range inputs {
		if err := ctx.Err(); err != nil {
			return nil, copyConcatError("long concat packet scan exceeded its shared 60-second budget")
		}
		origin, ok := qualityTimelineOrigin(info)
		if !ok {
			return nil, copyConcatError(fmt.Sprintf("input %d has no common timed A/V origin", i+1))
		}
		duration := math.Round(info.DurationSeconds*1e6) / 1e6
		offset := elapsed - origin
		offsetTicks := make(map[int]int64, len(info.Streams))
		current := make(map[int]*copyPacketSequence, len(info.Streams))
		for _, stream := range info.Streams {
			track := proof.streams[stream.Index]
			ticks, valid := copyOffsetTicks(offset, track.base)
			if !valid {
				return nil, copyConcatError(fmt.Sprintf("input %d stream %d concat offset is outside timestamp precision", i+1, stream.Index))
			}
			offsetTicks[stream.Index] = ticks
			current[stream.Index] = newCopyPacketSequence()
		}
		sink := func(record qualityEvidenceRecord) error {
			proof.totalRecords++
			if proof.totalRecords > qualityLongScanMaxRecords {
				return errors.New("combined long concat packet count exceeds the 200,000 record budget")
			}
			track := proof.streams[record.streamIndex]
			sequence := current[record.streamIndex]
			if track == nil || sequence == nil {
				return errors.New("packet refers to an unknown source stream")
			}
			return sequence.add(record, track.stream, track.base)
		}
		scan, err := qualityRunScanWithConfig(ctx, info, false, true, false, run, qualityScanConfig{
			maxBytes: qualityLongScanMaxBytes, maxRecords: qualityLongScanMaxRecords,
			longPackets: true, recordSink: sink,
		})
		if err != nil {
			return nil, err
		}
		if !scan.complete || scan.partial {
			return nil, copyConcatError(fmt.Sprintf("input %d packet evidence incomplete: %s", i+1, scan.reason))
		}
		for _, stream := range info.Streams {
			track := proof.streams[stream.Index]
			sequence := current[stream.Index]
			summary, err := sequence.summary(offsetTicks[stream.Index])
			if err != nil {
				return nil, copyConcatError(fmt.Sprintf("input %d stream %d: %v", i+1, stream.Index, err))
			}
			if len(track.segments) > 0 {
				previous := track.segments[len(track.segments)-1]
				base := track.base.value()
				previousLastDTS, prevOK := copySafeAdd(previous.lastDTS, previous.offsetTicks)
				nextFirstDTS, nextOK := copySafeAdd(summary.firstDTS, summary.offsetTicks)
				if !prevOK || !nextOK {
					return nil, copyConcatError(fmt.Sprintf("input %d stream %d DTS seam overflows timestamp precision", i+1, stream.Index))
				}
				if nextFirstDTS <= previousLastDTS {
					detail := fmt.Sprintf("input %d stream %d DTS seam overlaps (previous %.9fs, next %.9fs)", i+1, stream.Index, float64(previousLastDTS)*base, float64(nextFirstDTS)*base)
					if stream.Type != "audio" || stream.Codec != "aac" {
						return nil, copyConcatError(detail)
					}
					if aacSeamDetail == "" {
						aacSeamDetail = detail
					}
				}
				if stream.Type == "audio" || stream.Type == "video" {
					previousEnd, prevOK := copySafeAdd(previous.endPTS, previous.offsetTicks)
					nextMin, nextOK := copySafeAdd(summary.minPTS, summary.offsetTicks)
					if !prevOK || !nextOK {
						return nil, copyConcatError(fmt.Sprintf("input %d stream %d presentation seam overflows timestamp precision", i+1, stream.Index))
					}
					gapTicks, ok := copySafeDelta(nextMin, previousEnd)
					if !ok {
						return nil, copyConcatError(fmt.Sprintf("input %d stream %d presentation seam delta overflows", i+1, stream.Index))
					}
					gap := float64(gapTicks) * base
					if math.Abs(float64(gapTicks)) > 1 {
						detail := fmt.Sprintf("input %d stream %d presentation seam has %.9fs gap/overlap", i+1, stream.Index, gap)
						if stream.Type != "audio" || stream.Codec != "aac" || gap > 0 {
							return nil, copyConcatError(detail)
						}
						if aacSeamDetail == "" {
							aacSeamDetail = detail
						}
					}
				}
			}
			if stream.Type == "audio" {
				start, startOK := qualityStart(stream)
				firstPTS := float64(summary.minPTS) * track.base.value()
				if !startOK {
					return nil, copyConcatError(fmt.Sprintf("input %d stream %d has unproven audio start", i+1, stream.Index))
				}
				if summary.trimSideData || firstPTS < start-track.base.value()-1e-9 {
					detail := fmt.Sprintf("input %d stream %d has audio priming/padding", i+1, stream.Index)
					if stream.Codec != "aac" && nonAACPriming == "" {
						nonAACPriming = detail
					}
					if primingDetail == "" {
						primingDetail = detail
					}
				}
			}
			track.segments = append(track.segments, summary)
		}
		proof.durations = append(proof.durations, duration)
		proof.offsets = append(proof.offsets, offset)
		elapsed += duration
	}
	if err := ctx.Err(); err != nil {
		return nil, copyConcatError("long concat packet scan exceeded its shared 60-second budget")
	}
	if nonAACPriming != "" {
		return nil, copyConcatError(nonAACPriming)
	}
	if aacSeamDetail != "" {
		proof := &copyConcatEvidence{infos: inputs, durations: proof.durations, offsets: proof.offsets, streaming: proof}
		return proof, fmt.Errorf("%w: %w: %s; choose explicit encode mode or use independently verified compatible inputs", ErrCopyConcatUnsafe, errCopyConcatAACSeam, aacSeamDetail)
	}
	if primingDetail != "" {
		return nil, copyConcatError(primingDetail)
	}
	return &copyConcatEvidence{infos: inputs, durations: proof.durations, offsets: proof.offsets, streaming: proof}, nil
}

type copyConcatOutputTrack struct {
	expected   *copyConcatStreamingTrack
	segment    int
	sequence   *copyPacketSequence
	lastDTS    int64
	hasLastDTS bool
}

type copyConcatStreamingVerifier struct {
	tracks map[int]*copyConcatOutputTrack
}

func newCopyConcatStreamingVerifier(output MediaInfo, proof *copyConcatStreamingProof) (*copyConcatStreamingVerifier, error) {
	if proof == nil || len(output.Streams) != len(proof.streamOrder) {
		return nil, errors.New("output stream inventory differs from long concat source")
	}
	v := &copyConcatStreamingVerifier{tracks: make(map[int]*copyConcatOutputTrack, len(output.Streams))}
	for i, stream := range output.Streams {
		expected := proof.streams[proof.streamOrder[i]]
		base, ok := qualityRational(stream.TimeBase)
		if expected == nil || !ok || base != expected.base || stream.Type != expected.stream.Type || stream.Codec != expected.stream.Codec {
			return nil, fmt.Errorf("output stream %d type, codec or time base differs from long concat source", stream.Index)
		}
		v.tracks[stream.Index] = &copyConcatOutputTrack{expected: expected}
	}
	return v, nil
}

func (v *copyConcatStreamingVerifier) accept(record qualityEvidenceRecord) error {
	track := v.tracks[record.streamIndex]
	if track == nil {
		return errors.New("output packet refers to an unknown stream")
	}
	if track.segment >= len(track.expected.segments) {
		return errors.New("output contains additional packets beyond the source sequence")
	}
	expected := track.expected.segments[track.segment]
	if track.sequence == nil {
		firstPTS, ptsOK := copySafeAdd(expected.firstPTS, expected.offsetTicks)
		firstDTS, dtsOK := copySafeAdd(expected.firstDTS, expected.offsetTicks)
		if !ptsOK || !dtsOK || !record.hasPTS || !record.hasDTS || record.pts != firstPTS || record.dts != firstDTS {
			return fmt.Errorf("segment %d first packet PTS/DTS does not match measured concat offset", track.segment+1)
		}
		track.sequence = newCopyPacketSequence()
	}
	if track.hasLastDTS && record.dts <= track.lastDTS {
		return fmt.Errorf("segment %d output DTS seam is not strictly increasing", track.segment+1)
	}
	if err := track.sequence.add(record, track.expected.stream, track.expected.base); err != nil {
		return fmt.Errorf("segment %d output packet: %w", track.segment+1, err)
	}
	track.lastDTS, track.hasLastDTS = record.dts, true
	if track.sequence.count == expected.count {
		actual, err := track.sequence.summary(0)
		if err != nil {
			return err
		}
		if actual.digest != expected.digest || actual.count != expected.count {
			return fmt.Errorf("segment %d ordered packet payload/PTS/DTS/duration/trim SHA-256 sequence differs", track.segment+1)
		}
		track.segment++
		track.sequence = nil
	}
	return nil
}

func (v *copyConcatStreamingVerifier) finish() error {
	for index, track := range v.tracks {
		if track.segment != len(track.expected.segments) || track.sequence != nil {
			return fmt.Errorf("output stream %d ended before all source packet sequences were verified", index)
		}
	}
	return nil
}

func qualityRunCopyConcatStreamingOutput(ctx context.Context, output MediaInfo, proof *copyConcatStreamingProof, run qualityEvidenceRunner) (qualityScanEvidence, error) {
	verifier, err := newCopyConcatStreamingVerifier(output, proof)
	if err != nil {
		return qualityScanEvidence{reason: "output_stream_inventory"}, err
	}
	scan, err := qualityRunScanWithConfig(ctx, output, false, true, false, run, qualityScanConfig{
		maxBytes: qualityLongScanMaxBytes, maxRecords: qualityLongScanMaxRecords,
		longPackets: true, recordSink: verifier.accept,
	})
	if err != nil || !scan.complete {
		return scan, err
	}
	if err := verifier.finish(); err != nil {
		return qualityScanEvidence{reason: "output_packet_sequence_incomplete"}, nil
	}
	return scan, nil
}

func verifyCopyConcatStreamingReport(r *QualityReport, proof *copyConcatStreamingProof) error {
	if proof == nil || proof.totalRecords <= 0 {
		return ErrExportQuality
	}
	for i, index := range proof.streamOrder {
		track := proof.streams[index]
		var total int
		for _, segment := range track.segments {
			total += segment.count
		}
		r.add(fmt.Sprintf("evidence.concat.stream[%d].packetSequence", i), QualityPreserved,
			qualityInt(int64(total)), qualityInt(int64(total)),
			"streamed SHA-256 over ordered packet payload hashes, normalized PTS/DTS, durations and audio trim metadata", false)
	}
	r.PacketPTSVerified = true
	r.add("evidence.concat.packetSeams", QualityPreserved,
		qualityInt(int64(proof.totalRecords)), qualityInt(int64(proof.totalRecords)),
		"all source/output packet sequences and measured segment timestamp offsets match under the bounded streaming proof", false)
	return nil
}

type qualityFrameSegmentSummary struct {
	count              int
	digest             [sha256.Size]byte
	firstPTS, lastPTS  int64
	minDelta, maxDelta int64
}

type qualityFrameSequence struct {
	hash               hash.Hash
	count              int
	firstPTS, lastPTS  int64
	minDelta, maxDelta int64
}

func newQualityFrameSequence() *qualityFrameSequence {
	return &qualityFrameSequence{hash: sha256.New(), minDelta: math.MaxInt64}
}

func (s *qualityFrameSequence) add(record qualityEvidenceRecord) error {
	if !record.hasPTS {
		return errors.New("decoded frame PTS is unavailable")
	}
	if s.count == 0 {
		s.firstPTS, s.lastPTS = record.pts, record.pts
		copyWriteInt64(s.hash, 0)
		s.count++
		return nil
	}
	delta, ok := copySafeDelta(record.pts, s.lastPTS)
	if !ok || delta <= 0 {
		return errors.New("decoded frame presentation timestamps are not strictly increasing")
	}
	normalized, ok := copySafeDelta(record.pts, s.firstPTS)
	if !ok {
		return errors.New("decoded frame timestamp exceeds bounded precision")
	}
	copyWriteInt64(s.hash, normalized)
	s.minDelta, s.maxDelta = min(s.minDelta, delta), max(s.maxDelta, delta)
	s.lastPTS = record.pts
	s.count++
	return nil
}

func (s *qualityFrameSequence) summary() (qualityFrameSegmentSummary, error) {
	if s == nil || s.count < 2 {
		return qualityFrameSegmentSummary{}, errors.New("at least two decoded frames are required to prove cadence")
	}
	var digest [sha256.Size]byte
	copy(digest[:], s.hash.Sum(nil))
	return qualityFrameSegmentSummary{count: s.count, digest: digest, firstPTS: s.firstPTS,
		lastPTS: s.lastPTS, minDelta: s.minDelta, maxDelta: s.maxDelta}, nil
}

type qualityFrameConcatVerifier struct {
	expected []qualityFrameSegmentSummary
	offsets  []int64
	segment  int
	sequence *qualityFrameSequence
	total    int
	lastPTS  int64
	hasLast  bool
}

func (v *qualityFrameConcatVerifier) accept(record qualityEvidenceRecord) error {
	if v.segment >= len(v.expected) {
		return errors.New("output contains additional decoded frames")
	}
	expected := v.expected[v.segment]
	if v.sequence == nil {
		first, ok := copySafeAdd(expected.firstPTS, v.offsets[v.segment])
		if !ok || record.pts != first {
			return fmt.Errorf("segment %d first decoded frame PTS differs from planned offset", v.segment+1)
		}
		if v.hasLast && record.pts <= v.lastPTS {
			return fmt.Errorf("segment %d decoded frame PTS overlaps the preceding segment", v.segment+1)
		}
		v.sequence = newQualityFrameSequence()
	}
	if err := v.sequence.add(record); err != nil {
		return err
	}
	if v.sequence.count == expected.count {
		actual, err := v.sequence.summary()
		if err != nil {
			return err
		}
		if actual.digest != expected.digest || actual.count != expected.count ||
			actual.minDelta != expected.minDelta || actual.maxDelta != expected.maxDelta {
			return fmt.Errorf("segment %d decoded frame PTS/cadence sequence differs", v.segment+1)
		}
		v.total += actual.count
		v.lastPTS, v.hasLast = actual.lastPTS, true
		v.segment++
		v.sequence = nil
	}
	return nil
}

func (v *qualityFrameConcatVerifier) finish() error {
	if v.segment != len(v.expected) || v.sequence != nil {
		return errors.New("output decoded frame sequence ended before all segments were verified")
	}
	return nil
}

func qualityConcatLongDecodeEligible(inputs []MediaInfo, segments []Segment, output MediaInfo) bool {
	if len(inputs) < 2 || len(inputs) > 4 || len(inputs) != len(segments) {
		return false
	}
	if _, ok := qualityLongDecodeEligible(output); !ok {
		return false
	}
	var pixels float64
	var bytes int64
	seen := make(map[string]bool)
	for i, info := range inputs {
		v, ok := qualityLongDecodeEligible(info)
		if !fullSegment(segments[i]) || !ok {
			return false
		}
		if !seen[info.Path] {
			seen[info.Path] = true
			fps := math.Max(qualityRatio(v.AverageFrameRate), qualityRatio(v.FrameRate))
			pixels += float64(v.Width) * float64(v.Height) * math.Max(float64(v.FrameCount), info.DurationSeconds*fps)
			bytes += info.SizeBytes
		}
	}
	return pixels <= qualityLongDecodeMaxPixels && bytes <= qualityLongPacketMaxTotalBytes
}

func qualityCollectConcatFramesStreaming(ctx context.Context, r *QualityReport, inputs []MediaInfo, segments []Segment, output MediaInfo, proof *copyConcatStreamingProof, run qualityEvidenceRunner) error {
	if !qualityConcatLongDecodeEligible(inputs, segments, output) {
		r.add("evidence.video.decodedFramePTS", QualityUnknown, "", "", "long decoded frame evidence outside the low-resolution pixel/time budget", true)
		return ErrExportQuality
	}
	var base qualityFraction
	for _, stream := range inputs[0].Streams {
		if stream.Type == "video" && !stream.AttachedPicture {
			base, _ = qualityRational(stream.TimeBase)
			break
		}
	}
	if base.den <= 0 {
		r.add("evidence.video.decodedFramePTS", QualityUnknown, "", "", "source video time base unavailable", true)
		return ErrExportQuality
	}
	frames := make([]qualityFrameSegmentSummary, 0, len(inputs))
	offsets := make([]int64, 0, len(inputs))
	var total int
	for i, info := range inputs {
		v, ok := qualityLongDecodeEligible(info)
		if !ok {
			r.add("evidence.video.decodedFramePTS", QualityUnknown, "", "", "source frame decode budget unavailable", true)
			return ErrExportQuality
		}
		vb, ok := qualityRational(v.TimeBase)
		if !ok || vb != base {
			r.add("evidence.video.decodedFramePTS", QualityUnknown, "", "", "source video time bases differ", true)
			return ErrExportQuality
		}
		sequence := newQualityFrameSequence()
		scan, err := qualityRunScanWithConfig(ctx, info, true, false, false, run, qualityScanConfig{
			maxBytes: qualityLongScanMaxBytes, maxRecords: qualityLongScanMaxRecords,
			longFrames: true, recordSink: sequence.add,
		})
		if err != nil {
			r.add("evidence.video.decodedFramePTS", QualityUnknown, "", "", scan.reason, true)
			return err
		}
		if !scan.complete {
			r.add("evidence.video.decodedFramePTS", QualityUnknown, "", "", "source decoded frame scan incomplete: "+scan.reason, true)
			return ErrExportQuality
		}
		summary, err := sequence.summary()
		if err != nil {
			r.add("evidence.video.decodedFramePTS", QualityUnknown, "", "", err.Error(), true)
			return ErrExportQuality
		}
		ticks, ok := copyOffsetTicks(proof.offsets[i], base)
		if !ok {
			r.add("evidence.video.decodedFramePTS", QualityUnknown, "", "", "frame concat offset outside bounded precision", true)
			return ErrExportQuality
		}
		frames, offsets = append(frames, summary), append(offsets, ticks)
		total += summary.count
	}
	outputVideo, ok := output.Video()
	if !ok {
		r.add("evidence.video.decodedFramePTS", QualityUnknown, "", "", "output video stream unavailable", true)
		return ErrExportQuality
	}
	outputBase, ok := qualityRational(outputVideo.TimeBase)
	if !ok || outputBase != base {
		r.add("evidence.video.decodedFramePTS", QualityUnknown, "", "", "output video time base differs from sources", true)
		return ErrExportQuality
	}
	verifier := &qualityFrameConcatVerifier{expected: frames, offsets: offsets}
	scan, err := qualityRunScanWithConfig(ctx, output, true, false, false, run, qualityScanConfig{
		maxBytes: qualityLongScanMaxBytes, maxRecords: qualityLongScanMaxRecords,
		longFrames: true, recordSink: verifier.accept,
	})
	if err != nil {
		r.add("evidence.video.decodedFramePTS", QualityUnknown, "", "", scan.reason, true)
		return err
	}
	if !scan.complete {
		r.add("evidence.video.decodedFramePTS", QualityUnknown, "", "", "output decoded frame scan incomplete: "+scan.reason, true)
		return ErrExportQuality
	}
	if err := verifier.finish(); err != nil {
		r.add("evidence.video.decodedFramePTS", QualityRegression, "complete source frame sequence", "incomplete or changed output sequence", err.Error(), true)
		return ErrExportQuality
	}
	variable := false
	for _, frame := range frames {
		if float64(frame.maxDelta-frame.minDelta)*base.value() > 2*base.value()+1e-9 {
			variable = true
		}
	}
	cadence := "uniform_observed_spacing"
	if variable {
		cadence = "variable_observed_spacing"
	}
	r.MetadataOnly = false
	r.add("evidence.video.decodedFrameCount", QualityPreserved, qualityInt(int64(total)), qualityInt(int64(verifier.total)), "streamed decoded frame counts match every source segment", false)
	r.add("evidence.video.decodedFrameOrder", QualityPreserved, "increasing", "increasing", "all decoded output frame PTS values are strictly increasing", false)
	r.add("evidence.video.decodedFramePTS", QualityPreserved, "exact normalized per-segment frame PTS sequences", "exact normalized per-segment frame PTS sequences", "streamed SHA-256 cadence evidence and first-frame concat offsets match each source", false)
	r.add("evidence.video.decodedCadence", QualityPreserved, cadence, cadence, "observed CFR/VFR frame spacing is preserved per segment", false)
	r.add("evidence.video.internalJoins", QualityPreserved, "planned segment offsets", "measured decoded frame offsets", "each segment first decoded PTS matches its measured concat offset", false)
	return nil
}
