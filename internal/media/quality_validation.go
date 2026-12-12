package media

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"math"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/childproc"
)

// QualityStatus describes an observation, not a visual fidelity score.
type QualityStatus string

const (
	QualityPreserved   QualityStatus = "preserved"
	QualityTransformed QualityStatus = "transformed"
	QualityRegression  QualityStatus = "regression"
	QualityUnknown     QualityStatus = "unknown"
)

var ErrExportQuality = errors.New("export quality validation failed")

type QualityCheck struct {
	Field    string        `json:"field"`
	Status   QualityStatus `json:"status"`
	Expected string        `json:"expected,omitempty"`
	Actual   string        `json:"actual,omitempty"`
	Detail   string        `json:"detail,omitempty"`
	Blocking bool          `json:"blocking,omitempty"`
}

// QualityReport distinguishes metadata from independent bounded observations.
// Unknown optional observations do not assert preservation or block publication.
type QualityReport struct {
	Status            QualityStatus  `json:"status"`
	Blocking          bool           `json:"blocking"`
	MetadataOnly      bool           `json:"metadataOnly"`
	PacketPTSVerified bool           `json:"packetPtsVerified"`
	Checks            []QualityCheck `json:"checks"`
}

func (r *QualityReport) add(field string, status QualityStatus, expected, actual, detail string, blocking bool) {
	r.Checks = append(r.Checks, QualityCheck{Field: field, Status: status, Expected: expected, Actual: actual, Detail: detail, Blocking: blocking})
	r.Blocking = r.Blocking || blocking
	// A measured regression takes precedence over incomplete or transformed evidence.
	switch {
	case status == QualityRegression:
		r.Status = QualityRegression
	case status == QualityUnknown && r.Status != QualityRegression:
		r.Status = QualityUnknown
	case status == QualityTransformed && r.Status == QualityPreserved:
		r.Status = QualityTransformed
	}
}

func (r *QualityReport) result() (QualityReport, error) {
	if !r.Blocking {
		return *r, nil
	}
	var fields []string
	count := 0
	for _, check := range r.Checks {
		if check.Blocking {
			count++
			if len(fields) < 5 {
				fields = append(fields, check.Field+": "+check.Detail)
			}
		}
	}
	return *r, fmt.Errorf("%w: %d blocking checks (%s)", ErrExportQuality, count, strings.Join(fields, "; "))
}

func qualityFinite(v float64) bool   { return !math.IsNaN(v) && !math.IsInf(v, 0) }
func qualityPositive(v float64) bool { return qualityFinite(v) && v > 0 }
func qualityNumber(v float64) string { return strconv.FormatFloat(v, 'f', 6, 64) }
func qualityInt(v int64) string      { return strconv.FormatInt(v, 10) }

func qualityText(v string) string {
	v = strings.ToLower(strings.TrimSpace(v))
	switch v {
	case "", "unknown", "unspecified", "n/a", "none", "reserved", "0:1", "0/1":
		return ""
	default:
		return v
	}
}

func (r *QualityReport) text(field, want, got string, critical bool) {
	want, got = qualityText(want), qualityText(got)
	switch {
	case want == "":
		r.add(field, QualityUnknown, want, got, "source metadata unavailable", false)
	case got == "":
		r.add(field, QualityUnknown, want, got, "output metadata unavailable", critical)
	case want != got:
		r.add(field, QualityRegression, want, got, "metadata changed", true)
	default:
		r.add(field, QualityPreserved, want, got, "reported metadata matches", false)
	}
}

func (r *QualityReport) positiveInt(field string, want, got int) {
	switch {
	case got <= 0:
		r.add(field, QualityUnknown, qualityInt(int64(want)), "", "output metadata unavailable", true)
	case want <= 0:
		r.add(field, QualityUnknown, "", qualityInt(int64(got)), "source metadata unavailable", false)
	default:
		r.text(field, qualityInt(int64(want)), qualityInt(int64(got)), true)
	}
}

func (r *QualityReport) measured(field string, want, got, tolerance float64, status QualityStatus, detail string) {
	if !qualityFinite(want) || !qualityFinite(got) {
		r.add(field, QualityUnknown, "", "", "non-finite measurement", true)
	} else if math.Abs(want-got) > tolerance+1e-9 {
		r.add(field, QualityRegression, qualityNumber(want), qualityNumber(got), fmt.Sprintf("difference exceeds %.6g tolerance", tolerance), true)
	} else {
		r.add(field, status, qualityNumber(want), qualityNumber(got), detail, false)
	}
}

type qualityFraction struct{ num, den int64 }

// FFprobe's AVRational fields are integer pairs. Reduce them exactly rather
// than accepting arbitrary floating-point or exponent strings as frame rates.
func qualityRational(v string) (qualityFraction, bool) {
	v = strings.ReplaceAll(qualityText(v), ":", "/")
	num, den, ok := strings.Cut(v, "/")
	if !ok {
		return qualityFraction{}, false
	}
	n, e1 := strconv.ParseInt(num, 10, 32)
	d, e2 := strconv.ParseInt(den, 10, 32)
	if e1 != nil || e2 != nil || n <= 0 || d <= 0 {
		return qualityFraction{}, false
	}
	a, b := n, d
	for b != 0 {
		a, b = b, a%b
	}
	return qualityFraction{n / a, d / a}, true
}

func (f qualityFraction) value() float64 {
	if f.den <= 0 {
		return 0
	}
	return float64(f.num) / float64(f.den)
}

func qualityRatio(v string) float64 {
	f, _ := qualityRational(v)
	return f.value()
}

func (r *QualityReport) ratio(field, want, got string, fallbackWant, fallbackGot float64) {
	a, b := qualityRatio(want), qualityRatio(got)
	if !qualityPositive(a) {
		a = fallbackWant
	}
	if !qualityPositive(b) {
		b = fallbackGot
	}
	switch {
	case !qualityPositive(a):
		r.add(field, QualityUnknown, want, got, "source ratio unavailable", false)
	case !qualityPositive(b):
		r.add(field, QualityUnknown, want, got, "output ratio unavailable", true)
	default:
		r.measured(field, a, b, a*0.001, QualityPreserved, "reported or derivable ratio matches")
	}
}

func qualityDAR(s Stream) float64 {
	sar := qualityRatio(s.SampleAspectRatio)
	if !qualityPositive(sar) || s.Width <= 0 || s.Height <= 0 {
		return 0
	}
	return float64(s.Width) / float64(s.Height) * sar
}

func qualityRotation(s float64) float64 {
	return math.Mod(math.Mod(s, 360)+360, 360)
}

type qualityPixel struct {
	chroma string
	depth  int
	alpha  bool
	full   bool // yuvj formats imply full range
}

// Only interpret well-known software pixel formats. Equality of an opaque
// format name is still observable; its depth or sampling must remain unknown.
func qualityPixelFormat(name string) qualityPixel {
	switch name {
	case "nv12", "nv21":
		return qualityPixel{chroma: "420", depth: 8}
	case "p010le", "p010be":
		return qualityPixel{chroma: "420", depth: 10}
	case "p012le", "p012be":
		return qualityPixel{chroma: "420", depth: 12}
	case "p016le", "p016be":
		return qualityPixel{chroma: "420", depth: 16}
	case "nv16", "yuyv422", "uyvy422":
		return qualityPixel{chroma: "422", depth: 8}
	case "p210le", "p210be":
		return qualityPixel{chroma: "422", depth: 10}
	case "p216le", "p216be":
		return qualityPixel{chroma: "422", depth: 16}
	case "rgb24", "bgr24", "gbrp":
		return qualityPixel{chroma: "rgb", depth: 8}
	case "rgba", "bgra", "argb", "abgr", "gbrap":
		return qualityPixel{chroma: "rgb", depth: 8, alpha: true}
	case "gray", "gray8":
		return qualityPixel{chroma: "gray", depth: 8}
	}
	// Planar formats use a component depth suffix, not bits per pixel.
	for _, family := range []struct {
		prefix string
		chroma string
		alpha  bool
		full   bool
	}{
		{"yuvj", "", false, true},
		{"yuva", "", true, false},
		{"yuv", "", false, false},
		{"gbrap", "rgb", true, false},
		{"gbrp", "rgb", false, false},
		{"gray", "gray", false, false},
	} {
		rest, ok := strings.CutPrefix(name, family.prefix)
		if !ok {
			continue
		}
		chroma := family.chroma
		if chroma == "" {
			if len(rest) < 4 || rest[3] != 'p' {
				continue
			}
			chroma, rest = rest[:3], rest[4:]
			switch chroma {
			case "420", "422", "444", "440", "411", "410":
			default:
				continue
			}
		}
		depth := 8
		if rest != "" {
			if !strings.HasSuffix(rest, "le") && !strings.HasSuffix(rest, "be") {
				continue
			}
			var err error
			depth, err = strconv.Atoi(rest[:len(rest)-2])
			if err != nil || depth < 9 || depth > 16 {
				continue
			}
		}
		return qualityPixel{chroma: chroma, depth: depth, alpha: family.alpha, full: family.full}
	}
	return qualityPixel{}
}

func (r *QualityReport) videoMetadata(prefix string, before, after Stream, mode Mode) {
	r.positiveInt(prefix+"width", before.Width, after.Width)
	r.positiveInt(prefix+"height", before.Height, after.Height)
	r.ratio(prefix+"sampleAspectRatio", before.SampleAspectRatio, after.SampleAspectRatio, 0, 0)
	r.ratio(prefix+"displayAspectRatio", before.DisplayAspectRatio, after.DisplayAspectRatio, qualityDAR(before), qualityDAR(after))

	a, b := qualityRotation(before.RotationDegrees), qualityRotation(after.RotationDegrees)
	if !qualityFinite(a) || !qualityFinite(b) {
		r.add(prefix+"rotation", QualityUnknown, "", "", "invalid rotation", true)
	} else {
		// -90 and 270 degrees describe the same orientation.
		delta := math.Abs(a - b)
		if math.Min(delta, 360-delta) > .01 {
			r.add(prefix+"rotation", QualityRegression, qualityNumber(a), qualityNumber(b), "rotation changed", true)
		} else {
			r.add(prefix+"rotation", QualityPreserved, qualityNumber(a), qualityNumber(b), "reported rotation matches", false)
		}
	}

	p, q := qualityText(before.PixelFormat), qualityText(after.PixelFormat)
	x, y := qualityPixelFormat(p), qualityPixelFormat(q)
	switch {
	case q == "":
		r.add(prefix+"pixelFormat", QualityUnknown, p, q, "output pixel format unavailable", true)
	case p == "" || q == "" || p == q:
		r.text(prefix+"pixelFormat", p, q, true)
	case mode == ModeEncode && x.depth != 0 && x == y &&
		(x.chroma == "420" || x.chroma == "422"):
		r.add(prefix+"pixelFormat", QualityTransformed, p, q, "layout changed with matching declared depth, sampling, alpha and range", false)
	default:
		r.add(prefix+"pixelFormat", QualityRegression, p, q, "pixel format changed without a supported equivalent layout", true)
	}
	if x.depth > 0 && y.depth > 0 {
		r.positiveInt(prefix+"bitDepth", x.depth, y.depth)
		r.text(prefix+"chroma", x.chroma, y.chroma, true)
		if x.alpha != y.alpha {
			r.add(prefix+"alpha", QualityRegression, strconv.FormatBool(x.alpha), strconv.FormatBool(y.alpha), "alpha representation changed", true)
		}
	} else {
		r.add(prefix+"bitDepth", QualityUnknown, qualityInt(int64(x.depth)), qualityInt(int64(y.depth)), "pixel format depth not established", false)
		r.add(prefix+"chroma", QualityUnknown, x.chroma, y.chroma, "pixel format sampling not established", false)
	}

	r.text(prefix+"colorSpace", before.ColorSpace, after.ColorSpace, true)
	r.text(prefix+"colorTransfer", before.ColorTransfer, after.ColorTransfer, true)
	r.text(prefix+"colorPrimaries", before.ColorPrimaries, after.ColorPrimaries, true)
	r.text(prefix+"colorRange", before.ColorRange, after.ColorRange, true)
	if before.HDRorWideGamut() != after.HDRorWideGamut() {
		r.add(prefix+"hdrWideGamut", QualityRegression, strconv.FormatBool(before.HDRorWideGamut()), strconv.FormatBool(after.HDRorWideGamut()), "HDR/wide-gamut indicator changed", true)
	} else if before.HDRorWideGamut() {
		r.add(prefix+"hdrWideGamut", QualityPreserved, "true", "true", "reported HDR/wide-gamut indicator matches; dynamic metadata not measured", false)
	} else if qualityText(before.ColorTransfer) != "" && qualityText(before.ColorPrimaries) != "" &&
		qualityText(after.ColorTransfer) != "" && qualityText(after.ColorPrimaries) != "" {
		r.add(prefix+"hdrWideGamut", QualityPreserved, "false", "false", "reported transfer/primaries have no HDR/wide-gamut indicator; side data not measured", false)
	} else {
		r.add(prefix+"hdrWideGamut", QualityUnknown, "", "", "absence of HDR indicators does not establish SDR or absence of HDR side data", false)
	}
}

func qualityCodec(r *QualityReport, prefix string, before, after Stream, mode Mode) {
	a, b := qualityText(before.Codec), qualityText(after.Codec)
	if b == "" {
		r.add(prefix+"codec", QualityUnknown, a, b, "output codec unavailable", true)
	} else if a != "" && a != b && mode == ModeEncode {
		r.add(prefix+"codec", QualityTransformed, a, b, "codec changed under explicit encode mode", false)
	} else {
		r.text(prefix+"codec", a, b, true)
	}
	a, b = qualityText(before.Profile), qualityText(after.Profile)
	if a != "" && b != "" && a != b && mode == ModeEncode {
		r.add(prefix+"profile", QualityTransformed, a, b, "profile changed under encode mode; decoded quality not measured", false)
	} else {
		// Some muxers do not expose codec profiles.
		r.text(prefix+"profile", a, b, false)
	}
}

func qualityGroups(info MediaInfo) map[string][]Stream {
	groups := make(map[string][]Stream)
	for _, stream := range info.Streams {
		key := stream.Type
		if stream.AttachedPicture {
			key += ":attached"
		}
		groups[key] = append(groups[key], stream)
	}
	return groups
}

func qualityDurationTolerance(n int) float64 {
	// Container rounding, frame boundaries and audio priming: 100 ms for
	// one segment, up to 250 ms for many joins; no percentage of VOD length.
	return math.Min(.25, .10+.025*float64(n-1))
}

func qualitySegmentLength(seg Segment, info MediaInfo) float64 {
	if seg.End != 0 {
		return (seg.End - seg.Start).Seconds()
	}
	if qualityPositive(info.DurationSeconds) {
		return info.DurationSeconds - seg.Start.Seconds()
	}
	return 0
}

func qualityStreamMode(key string, mode, audioMode Mode) Mode {
	if key == "audio" {
		return audioMode
	}
	if key == "video" {
		return mode
	}
	return ModeCopy
}

// A rate comparison is an aggregate observation. Even equal nominal and
// average rates do not prove CFR; trim counts inferred from them are estimates.
func qualityCadenceMetadata(r *QualityReport, prefix string, inputs []MediaInfo, streams []Stream, output Stream, segments []Segment, mode Mode) {
	var count int64
	var totalFrames, totalTime float64
	exactCount, estimatedCount, rateKnown := true, true, true
	allFull := true
	for i, stream := range streams {
		seg := segments[i]
		full := fullSegment(seg)
		length := qualitySegmentLength(seg, inputs[i])
		if full && qualityPositive(stream.DurationSeconds) {
			length = stream.DurationSeconds
		}
		if !full {
			allFull = false
			// A global average (even identical to the nominal rate) cannot
			// establish the cadence of a selected interval.
			rateKnown = false
		}
		avg := qualityRatio(stream.AverageFrameRate)
		nominal := qualityRatio(stream.FrameRate)
		nearCFR := qualityPositive(avg) && qualityPositive(nominal) && math.Abs(avg-nominal) <= avg*.001
		if full && !qualityPositive(stream.DurationSeconds) && stream.FrameCount > 0 && qualityPositive(avg) {
			// Container duration may include a longer audio track or priming.
			length = float64(stream.FrameCount) / avg
		}
		if full && stream.FrameCount > 0 {
			if count > math.MaxInt64-stream.FrameCount {
				exactCount = false
			} else {
				count += stream.FrameCount
			}
			totalFrames += float64(stream.FrameCount)
		} else {
			exactCount = false
			if !full && !nearCFR {
				estimatedCount, rateKnown = false, false
			}
			if !full && mode == ModeCopy {
				estimatedCount = false
			}
			if !qualityPositive(avg) || !qualityPositive(length) {
				estimatedCount, rateKnown = false, false
			} else {
				totalFrames += avg * length
			}
		}
		if !qualityPositive(length) {
			rateKnown = false
		} else {
			totalTime += length
		}
	}
	status := QualityPreserved
	if !allFull || len(streams) > 1 {
		status = QualityTransformed
	}
	switch {
	case exactCount && output.FrameCount > 0:
		if count == output.FrameCount {
			r.add(prefix+"frameCount", status, qualityInt(count), qualityInt(output.FrameCount), "reported count equals sum of full input frame counts", false)
		} else {
			r.add(prefix+"frameCount", QualityRegression, qualityInt(count), qualityInt(output.FrameCount), "reported full-input frame count changed", true)
		}
	case exactCount:
		r.add(prefix+"frameCount", QualityUnknown, qualityInt(count), "", "output container does not report frame count", false)
	case estimatedCount && !allFull && output.FrameCount > 0 && qualityPositive(totalFrames):
		// Even matching aggregate rates do not establish local CFR. A
		// divergent estimate is a diagnostic, not a measured regression.
		r.add(prefix+"estimatedFrameCount", QualityUnknown, qualityNumber(totalFrames), qualityInt(output.FrameCount), "estimate from aggregate rates; selected frames not measured", false)
		r.add(prefix+"frameCount", QualityUnknown, "", qualityInt(output.FrameCount), "exact selected frame count requires decoded frame timestamps", false)
	default:
		r.add(prefix+"frameCount", QualityUnknown, "", "", "exact count unavailable for source, trim or output container", false)
	}

	outRate := qualityRatio(output.AverageFrameRate)
	switch {
	case !rateKnown || !qualityPositive(totalTime) || !qualityPositive(totalFrames):
		r.add(prefix+"averageFrameRate", QualityUnknown, "", output.AverageFrameRate, "aggregate source rate unavailable or trimmed VFR/keyframe selection; cadence requires measurement", false)
	case !qualityPositive(outRate):
		r.add(prefix+"averageFrameRate", QualityUnknown, qualityNumber(totalFrames/totalTime), output.AverageFrameRate, "output average rate unavailable", true)
	default:
		expectedRate := totalFrames / totalTime
		tolerance := expectedRate * .01
		if math.Abs(outRate-expectedRate) > tolerance &&
			(!exactCount || output.FrameCount <= 0 || !qualityPositive(output.DurationSeconds) ||
				math.Abs(float64(output.FrameCount)/output.DurationSeconds-expectedRate) <= tolerance) {
			// Some muxers report a nominal/inferred average for VFR. A
			// differing header alone is not proof of dropped presentation
			// timestamps, especially if the observed count/span agree.
			r.add(prefix+"averageFrameRate", QualityUnknown, qualityNumber(expectedRate), output.AverageFrameRate, "aggregate rate differs without corroborating frame-count/track-span evidence", false)
		} else {
			r.measured(prefix+"averageFrameRate", expectedRate, outRate, tolerance, status, "aggregate reported rate consistent with full input metadata")
		}
	}

	// Nominal rates can change legitimately in a VFR container or concat.
	// Do not mistake them for measured presentation cadence.
	if len(streams) == 1 {
		aRate, aOK := qualityRational(streams[0].FrameRate)
		bRate, bOK := qualityRational(output.FrameRate)
		a, b := aRate.value(), bRate.value()
		if aOK && bOK && aRate == bRate {
			r.add(prefix+"nominalFrameRate", QualityPreserved, qualityNumber(a), qualityNumber(b), "reported nominal rate matches; not proof of cadence", false)
		} else {
			block := allFull && qualityPositive(a) && qualityPositive(b) && b < a*.99 &&
				(!qualityPositive(outRate) || !qualityPositive(qualityRatio(streams[0].AverageFrameRate)))
			r.add(prefix+"nominalFrameRate", QualityUnknown, streams[0].FrameRate, output.FrameRate, "nominal rate differs or is absent; cadence not established", block)
		}
	} else {
		r.add(prefix+"nominalFrameRate", QualityUnknown, "", output.FrameRate, "multiple input nominal rates do not define a single output cadence", false)
	}
}

func qualityStart(s Stream) (float64, bool) {
	if s.StartSeconds == nil || !qualityFinite(*s.StartSeconds) {
		return 0, false
	}
	return *s.StartSeconds, true
}

func qualityTimelineOrigin(info MediaInfo) (float64, bool) {
	origin := math.Inf(1)
	for _, stream := range info.Streams {
		if (stream.Type == "video" && !stream.AttachedPicture) || stream.Type == "audio" {
			s, ok := qualityStart(stream)
			if !ok {
				return 0, false
			}
			origin = math.Min(origin, s)
		}
	}
	return origin, qualityFinite(origin)
}

func qualityStreamBounds(info MediaInfo, stream Stream, seg Segment) (float64, float64, bool) {
	origin, originOK := qualityTimelineOrigin(info)
	start, startOK := qualityStart(stream)
	if !originOK || !startOK || !qualityPositive(stream.DurationSeconds) {
		return 0, 0, false
	}
	end := start + stream.DurationSeconds
	clipStart := origin + seg.Start.Seconds()
	start = math.Max(start, clipStart)
	if seg.End != 0 {
		end = math.Min(end, origin+seg.End.Seconds())
	}
	return start - clipStart, end - clipStart, qualityFinite(end) && end > start
}

// Track span includes interior joins, not just summed packet durations. It
// cannot establish what content is present inside that span.
func qualityTrackDuration(r *QualityReport, prefix string, inputs []MediaInfo, streams []Stream, after Stream, segments []Segment) {
	var expected float64
	known := true
	status := QualityPreserved
	if len(inputs) == 1 && fullSegment(segments[0]) {
		expected = streams[0].DurationSeconds
		known = qualityPositive(expected)
	} else {
		status = QualityTransformed
		var elapsed, firstStart, lastEnd float64
		for i, stream := range streams {
			start, end, ok := qualityStreamBounds(inputs[i], stream, segments[i])
			length := qualitySegmentLength(segments[i], inputs[i])
			if !ok || !qualityPositive(length) {
				known = false
				break
			}
			if i == 0 {
				firstStart = start
			}
			lastEnd = elapsed + end
			elapsed += length
		}
		expected = lastEnd - firstStart
	}
	if known && qualityPositive(expected) && qualityPositive(after.DurationSeconds) {
		r.measured(prefix+"durationSeconds", expected, after.DurationSeconds, qualityDurationTolerance(len(inputs)), status, "reported track span matches selected timeline")
	} else {
		r.add(prefix+"durationSeconds", QualityUnknown, "", "", "track span unavailable in source or output container", false)
	}
}

// Compare relative offsets rather than absolute container start times.
// Trim origins are estimated from the earliest timed A/V stream because
// MediaInfo does not expose format start_time. No internal join is measured.
func qualityOffsets(info MediaInfo, video, audio Stream, seg Segment) (start, end float64, startOK, endOK bool) {
	v, vok := qualityStart(video)
	a, aok := qualityStart(audio)
	if !vok || !aok {
		return 0, 0, false, false
	}
	vEnd, aEnd := v+video.DurationSeconds, a+audio.DurationSeconds
	endOK = qualityPositive(video.DurationSeconds) && qualityPositive(audio.DurationSeconds)
	if !fullSegment(seg) {
		origin, ok := qualityTimelineOrigin(info)
		if !ok {
			return 0, 0, false, false
		}
		clipStart := origin + seg.Start.Seconds()
		v, a = math.Max(v, clipStart), math.Max(a, clipStart)
		if seg.End != 0 {
			clipEnd := origin + seg.End.Seconds()
			if v >= clipEnd || a >= clipEnd {
				return 0, 0, false, false
			}
			vEnd, aEnd = math.Min(vEnd, clipEnd), math.Min(aEnd, clipEnd)
		}
		if endOK && (vEnd <= v || aEnd <= a) {
			return 0, 0, false, false
		}
	}
	return a - v, aEnd - vEnd, true, endOK
}

func qualityCompareAV(r *QualityReport, inputs []MediaInfo, output MediaInfo, segments []Segment, mode Mode, groups []map[string][]Stream, outGroups map[string][]Stream) {
	if len(outGroups["video"]) == 0 || len(outGroups["audio"]) == 0 {
		return
	}
	last := len(inputs) - 1
	if len(groups[0]["video"]) == 0 || len(groups[last]["video"]) == 0 {
		return
	}
	for i, audio := range outGroups["audio"] {
		if i >= len(groups[0]["audio"]) || i >= len(groups[last]["audio"]) {
			continue // stream inventory already reports the discrepancy
		}
		prefix := fmt.Sprintf("audio[%d].av.", i)
		start, _, startOK, _ := qualityOffsets(inputs[0], groups[0]["video"][0], groups[0]["audio"][i], segments[0])
		_, end, _, endOK := qualityOffsets(inputs[last], groups[last]["video"][0], groups[last]["audio"][i], segments[last])
		gotStart, gotEnd, gotStartOK, gotEndOK := qualityOffsets(output, outGroups["video"][0], audio, Segment{})
		status := QualityPreserved
		if !fullSegment(segments[0]) || !fullSegment(segments[last]) || last > 0 {
			status = QualityTransformed
		}
		if mode == ModeCopy && (!fullSegment(segments[0]) || !fullSegment(segments[last])) {
			startOK, endOK = false, false
		}
		if startOK && gotStartOK {
			r.measured(prefix+"startOffsetSeconds", start, gotStart, .06, status, "relative container start offset matches expected boundary")
		} else {
			r.add(prefix+"startOffsetSeconds", QualityUnknown, "", "", "relative start offset unavailable or keyframe trim boundary unmeasured", false)
		}
		if endOK && gotEndOK {
			r.measured(prefix+"endOffsetSeconds", end, gotEnd, .06, status, "relative container end offset matches expected boundary")
		} else {
			r.add(prefix+"endOffsetSeconds", QualityUnknown, "", "", "relative end offset unavailable or keyframe trim boundary unmeasured", false)
		}
		if last > 0 {
			r.add(prefix+"internalJoins", QualityUnknown, "", "", "metadata cannot establish A/V offsets at internal joins", false)
		}
	}
}

// ValidateExportQuality compares the staged output with one probe per requested
// segment, in segment order. Call after probing the staged file and before
// publication. mode and audioMode must be the resolved modes (not auto).
// The report accompanies errors so a rejected export remains diagnosable.
// No decoding, packet inspection, hashing, I/O or provider operation occurs.
func ValidateExportQuality(inputs []MediaInfo, output MediaInfo, segments []Segment, mode Mode, expectedDurationSeconds float64, audioMode Mode) (QualityReport, error) {
	r := QualityReport{Status: QualityPreserved, MetadataOnly: true}
	if len(inputs) == 0 || len(inputs) != len(segments) || len(inputs) > maxSegments {
		r.add("inputs", QualityRegression, "one probe per segment", "", "invalid input/segment count", true)
		return r.result()
	}
	if mode != ModeCopy && mode != ModeEncode {
		r.add("mode", QualityRegression, "copy or encode", string(mode), "unresolved export mode", true)
		return r.result()
	}
	hasAudio := false
	for i, info := range inputs {
		if _, ok := info.Audio(); ok {
			hasAudio = true
		}
		if len(info.Streams) == 0 || validateSegment(segments[i], info) != nil ||
			!qualityFinite(info.DurationSeconds) || info.DurationSeconds < 0 {
			r.add(fmt.Sprintf("input[%d]", i), QualityRegression, "valid probe and interval", "", "invalid source metadata or selected interval", true)
		}
	}
	if hasAudio {
		if audioMode != ModeCopy && audioMode != ModeEncode {
			r.add("audioMode", QualityRegression, "copy or encode", string(audioMode), "unresolved audio mode", true)
		} else if mode == ModeCopy && audioMode != ModeCopy {
			r.add("audioMode", QualityRegression, "copy", string(audioMode), "audio mode contradicts stream-copy mode", true)
		}
	}
	if r.Blocking {
		return r.result()
	}
	if mode == ModeEncode {
		r.add("video.encoding", QualityTransformed, "source encoding", "encode", "video is reencoded; decoded quality not measured", false)
	}
	if hasAudio && audioMode == ModeEncode {
		r.add("audio.encoding", QualityTransformed, "source encoding", "encode", "audio is reencoded; decoded quality not measured", false)
	}

	var derived float64
	derivedKnown, trimmed := true, false
	for i, seg := range segments {
		length := qualitySegmentLength(seg, inputs[i])
		if !qualityPositive(length) {
			derivedKnown = false
		} else {
			derived += length
		}
		trimmed = trimmed || !fullSegment(seg)
	}
	if !qualityFinite(expectedDurationSeconds) || expectedDurationSeconds < 0 {
		r.add("expectedDurationSeconds", QualityRegression, "finite nonnegative", qualityNumber(expectedDurationSeconds), "invalid expected duration", true)
	} else if derivedKnown && qualityPositive(expectedDurationSeconds) && math.Abs(derived-expectedDurationSeconds) > .001 {
		r.add("expectedDurationSeconds", QualityRegression, qualityNumber(derived), qualityNumber(expectedDurationSeconds), "caller expectation contradicts selected intervals", true)
	}
	if derivedKnown {
		expectedDurationSeconds = derived
	}
	if !qualityPositive(output.DurationSeconds) {
		r.add("durationSeconds", QualityUnknown, qualityNumber(expectedDurationSeconds), "", "output duration unavailable", true)
	} else if qualityPositive(expectedDurationSeconds) {
		status := QualityPreserved
		if trimmed || len(inputs) > 1 {
			status = QualityTransformed
		}
		r.measured("durationSeconds", expectedDurationSeconds, output.DurationSeconds, qualityDurationTolerance(len(inputs)), status, "reported duration matches selected timeline within bounded mux/cut tolerance")
	} else {
		r.add("durationSeconds", QualityUnknown, "", qualityNumber(output.DurationSeconds), "source selection duration unavailable", false)
	}
	if trimmed && mode == ModeCopy {
		r.add("keyframeTrimBoundary", QualityUnknown, "", "", "exact copy cut boundaries require packet/frame measurement", false)
	}

	groups := make([]map[string][]Stream, len(inputs))
	keys := make(map[string]bool)
	outGroups := qualityGroups(output)
	for key := range outGroups {
		keys[key] = true
	}
	for i, info := range inputs {
		groups[i] = qualityGroups(info)
		for key := range groups[i] {
			keys[key] = true
		}
	}
	ordered := make([]string, 0, len(keys))
	for key := range keys {
		ordered = append(ordered, key)
	}
	sort.Strings(ordered)
	for _, key := range ordered {
		field := "streams." + key
		got := outGroups[key]
		// The request does not authorize track selection. Compare every
		// segment's inventory, even if a current encoder maps only primary A/V.
		complete := true
		for i, g := range groups {
			want := len(g[key])
			if want != len(got) {
				r.add(field, QualityRegression, qualityInt(int64(want)), qualityInt(int64(len(got))), fmt.Sprintf("stream count changed for input %d", i+1), true)
				complete = false
			}
		}
		if !complete {
			continue
		}
		r.add(field, QualityPreserved, qualityInt(int64(len(got))), qualityInt(int64(len(got))), "stream counts match for every input", false)
		for j, after := range got {
			prefix := fmt.Sprintf("%s[%d].", key, j)
			streamMode := qualityStreamMode(key, mode, audioMode)
			streams := make([]Stream, len(inputs))
			for i, g := range groups {
				before := g[key][j]
				streams[i] = before
				p := fmt.Sprintf("input[%d].%s", i, prefix)
				qualityCodec(&r, p, before, after, streamMode)
				switch before.Type {
				case "video":
					r.videoMetadata(p, before, after, streamMode)
				case "audio":
					r.positiveInt(p+"sampleRate", before.SampleRate, after.SampleRate)
					r.positiveInt(p+"channels", before.Channels, after.Channels)
					r.text(p+"channelLayout", before.ChannelLayout, after.ChannelLayout, true)
				}
			}
			if key == "video" {
				qualityCadenceMetadata(&r, prefix, inputs, streams, after, segments, mode)
			}
			if key == "video" || key == "audio" {
				qualityTrackDuration(&r, prefix, inputs, streams, after, segments)
			}
		}
	}
	qualityCompareAV(&r, inputs, output, segments, mode, groups, outGroups)
	return r.result()
}

// The automatic evidence pass is deliberately small. It never decodes a long
// VOD or reads a large source solely to establish cadence. All invocations
// share a single deadline; each flat-text record and the entire scan are
// bounded before any parsed evidence is retained.
const (
	qualityPacketMaxBytes   = 32 << 20
	qualityPacketMaxSeconds = 30
	qualityDecodeMaxSeconds = 12
	qualityDecodeMaxPixels  = 160_000_000
	qualityScanMaxBytes     = 8 << 20
	qualityScanMaxLine      = 4096
	qualityScanMaxRecords   = 16384
	qualityScanMaxStreams   = 64
	qualityEvidenceTimeout  = 15 * time.Second

	// The long concat path remains deliberately small enough for a local
	// reviewable proof. Records are folded into SHA-256 as FFprobe streams them;
	// no per-packet array or scratch file is retained.
	qualityLongPacketMaxBytes      = 128 << 20
	qualityLongPacketMaxTotalBytes = 256 << 20
	qualityLongPacketMaxSeconds    = 180
	qualityLongScanMaxBytes        = 32 << 20
	qualityLongScanMaxRecords      = 200000
	qualityLongEvidenceTimeout     = 60 * time.Second
	qualityLongDecodeMaxPixels     = 160_000_000
	qualityLongDecodeMaxSeconds    = 180
	qualityLongDecodeMaxDimension  = 640
	qualityLongFrameTimeout        = 30 * time.Second
)

type qualityEvidenceRunner func(context.Context, []string, io.Writer, io.Writer) error

type qualityScanConfig struct {
	maxBytes      int
	maxRecords    int
	retainRecords bool
	longFrames    bool
	longPackets   bool
	recordSink    func(qualityEvidenceRecord) error
}

// Independent observations are optional on a clean budget expiry. They
// cannot treat an uncertain process/containment failure as a mere timeout,
// even when the parser's own cancellation raced that failure.
func (s *Service) runExportEvidence(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	if s.ffprobe == "" || s.slots == nil {
		return errors.New("independent media evidence runner unavailable")
	}
	select {
	case s.slots <- struct{}{}:
		defer func() { <-s.slots }()
	case <-ctx.Done():
		return ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, s.ffprobe, args...)
	cmd.Stdout, cmd.Stderr = stdout, stderr
	cmd.WaitDelay = time.Second
	err := childproc.Run(cmd)
	_, ordinaryExit := err.(*exec.ExitError)
	if err != nil && !ordinaryExit {
		if cmd.Process == nil && ctx.Err() != nil && errors.Is(err, ctx.Err()) {
			return ctx.Err()
		}
		return ErrExportCleanup
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if ordinaryExit {
		return ErrHardwareProbeProcessExit
	}
	return nil
}

type qualityTimestamp struct {
	pts, dts, duration          int64
	hasPTS, hasDTS, hasDuration bool
}

type qualityPacketTrim struct {
	skipSamples, discardPadding int64
}

type qualityEvidenceRecord struct {
	streamIndex                 int
	pts, dts, duration          int64
	hasPTS, hasDTS, hasDuration bool
	payload                     [sha256.Size]byte
	hasPayload                  bool
	trim                        qualityPacketTrim
}

type qualityTrackEvidence struct {
	stream    Stream
	times     []qualityTimestamp
	hash      hash.Hash
	allHashes bool
	// Retain bounded per-packet digests as well as the aggregate so concat can
	// compare each ordered source segment without treating hash-of-hashes as
	// a concatenable digest. Only packet scans requesting hashes populate this.
	packetHashes  [][sha256.Size]byte
	packetTrim    []qualityPacketTrim
	trimSideData  bool
	recordCount   int
	firstPTS      int64
	firstDTS      int64
	lastDTS       int64
	hasFirstPTS   bool
	hasFirstDTS   bool
	hasLastDTS    bool
	dtsDecreasing bool
	allDTS        bool
}

type qualityScanEvidence struct {
	tracks   map[int]*qualityTrackEvidence
	complete bool
	partial  bool
	reason   string
}

// FFprobe's flat writer gives a bounded line for each scalar value, even when
// a packet/frame contains nested side-data sections. Do not parse its general
// JSON into a potentially unbounded packet/frame array. Short proofs retain
// their bounded evidence arrays; long proofs fold each ordered record into a
// caller-owned sequence digest while retaining only per-stream summaries.
type qualityFlatWriter struct {
	prefix                string
	frame, hashes         bool
	cancel                context.CancelFunc
	evidence              qualityScanEvidence
	line                  []byte
	bytes, records        int
	maxBytes, maxRecords  int
	retainRecords         bool
	recordSink            func(qualityEvidenceRecord) error
	current               int
	fields                map[string]string
	trim                  qualityPacketTrim
	skipSeen, discardSeen bool
}

func newQualityFlatWriter(streams []Stream, frame, hashes bool, cancel context.CancelFunc) *qualityFlatWriter {
	return newQualityFlatWriterWithConfig(streams, frame, hashes, cancel, qualityScanConfig{})
}

func newQualityFlatWriterWithConfig(streams []Stream, frame, hashes bool, cancel context.CancelFunc, cfg qualityScanConfig) *qualityFlatWriter {
	if cfg.maxBytes <= 0 {
		cfg.maxBytes = qualityScanMaxBytes
	}
	if cfg.maxRecords <= 0 {
		cfg.maxRecords = qualityScanMaxRecords
	}
	w := &qualityFlatWriter{prefix: "packets.packet.", frame: frame, hashes: hashes, cancel: cancel,
		current: -1, maxBytes: cfg.maxBytes, maxRecords: cfg.maxRecords,
		retainRecords: cfg.retainRecords || cfg.recordSink == nil, recordSink: cfg.recordSink,
		evidence: qualityScanEvidence{tracks: make(map[int]*qualityTrackEvidence)}}
	if frame {
		w.prefix = "frames.frame."
	}
	for _, stream := range streams {
		if stream.Index < 0 || w.evidence.tracks[stream.Index] != nil || len(w.evidence.tracks) >= qualityScanMaxStreams {
			w.reject("invalid_stream_inventory")
			break
		}
		w.evidence.tracks[stream.Index] = &qualityTrackEvidence{stream: stream, hash: sha256.New(), allHashes: hashes, allDTS: true}
	}
	return w
}

func (w *qualityFlatWriter) reject(reason string) {
	if w.evidence.reason == "" {
		w.evidence.reason = reason
		if w.cancel != nil {
			w.cancel()
		}
	}
}

func (w *qualityFlatWriter) Write(p []byte) (int, error) {
	if w.evidence.reason != "" {
		return len(p), nil // drain until the synchronous contained child exits
	}
	if len(p) > w.maxBytes-w.bytes {
		w.reject("byte_budget")
		return len(p), nil
	}
	w.bytes += len(p)
	for _, c := range p {
		if c == '\n' {
			w.parse(strings.TrimSuffix(string(w.line), "\r"))
			w.line = w.line[:0]
		} else {
			if len(w.line) >= qualityScanMaxLine {
				w.reject("line_budget")
				break
			}
			w.line = append(w.line, c)
		}
		if w.evidence.reason != "" {
			break
		}
	}
	return len(p), nil
}

func (w *qualityFlatWriter) parse(line string) {
	if line == "" {
		return
	}
	key, val, ok := strings.Cut(line, "=")
	key, prefixed := strings.CutPrefix(key, w.prefix)
	index, field, dotted := strings.Cut(key, ".")
	row, err := strconv.Atoi(index)
	if !ok || !prefixed || !dotted || err != nil || row < 0 || row >= w.maxRecords {
		w.reject("invalid_or_over_budget_record")
		return
	}
	if row != w.current {
		if row != w.current+1 {
			w.reject("record_order")
			return
		}
		w.finishRecord()
		if w.evidence.reason != "" {
			return
		}
		w.current, w.fields = row, make(map[string]string, 5)
		w.trim = qualityPacketTrim{}
		w.skipSeen, w.discardSeen = false, false
	}
	// Trim side data changes audible samples without changing packet payload.
	// Interior copy concatenation cannot assume a muxer preserves this edit.
	// Other side-data scalars never certify decoder quality.
	if strings.HasPrefix(field, "side_data_list.") || strings.HasPrefix(field, "side_data.") {
		if strings.HasSuffix(field, ".skip_samples") || strings.HasSuffix(field, ".discard_padding") {
			n, present, valid := qualityFlatInteger(val)
			if !valid || !present || n < 0 {
				w.reject("malformed_packet_trim_side_data")
				return
			}
			if strings.HasSuffix(field, ".skip_samples") {
				if w.skipSeen {
					w.reject("duplicate_packet_trim_side_data")
					return
				}
				w.trim.skipSamples, w.skipSeen = n, true
			} else {
				if w.discardSeen {
					w.reject("duplicate_packet_trim_side_data")
					return
				}
				w.trim.discardPadding, w.discardSeen = n, true
			}
		}
		return
	}
	switch field {
	case "stream_index", "pts", "dts", "duration", "data_hash", "best_effort_timestamp":
	default:
		w.reject("unexpected_record_field")
		return
	}
	if _, duplicate := w.fields[field]; duplicate {
		w.reject("duplicate_record_field")
		return
	}
	if len(val) > 128 {
		w.reject("record_value_budget")
		return
	}
	w.fields[field] = val
}

func qualityFlatValue(v string) (string, bool) {
	if strings.HasPrefix(v, "\"") {
		decoded, err := strconv.Unquote(v)
		return decoded, err == nil
	}
	return v, true
}

func qualityFlatInteger(v string) (int64, bool, bool) {
	v, valid := qualityFlatValue(v)
	if !valid {
		return 0, false, false
	}
	if v == "" || v == "N/A" {
		return 0, false, true
	}
	n, err := strconv.ParseInt(v, 10, 64)
	return n, err == nil, err == nil
}

func (w *qualityFlatWriter) finishRecord() {
	if w.current < 0 || w.evidence.reason != "" {
		return
	}
	index, present, valid := qualityFlatInteger(w.fields["stream_index"])
	track := w.evidence.tracks[int(index)]
	if !valid || !present || index < 0 || index > math.MaxInt32 || track == nil {
		w.reject("unknown_record_stream")
		return
	}
	ptsField := "pts"
	if w.frame {
		ptsField = "best_effort_timestamp"
	}
	pts, hasPTS, ptsValid := qualityFlatInteger(w.fields[ptsField])
	dts, hasDTS, dtsValid := qualityFlatInteger(w.fields["dts"])
	duration, hasDuration, durationValid := qualityFlatInteger(w.fields["duration"])
	if !ptsValid || !dtsValid || !durationValid || (hasDuration && duration < 0) {
		w.reject("malformed_timestamp")
		return
	}
	record := qualityEvidenceRecord{streamIndex: int(index), pts: pts, dts: dts, duration: duration,
		hasPTS: hasPTS, hasDTS: hasDTS, hasDuration: hasDuration, trim: w.trim}
	if w.hashes {
		raw, ok := qualityFlatValue(w.fields["data_hash"])
		digest, e := hex.DecodeString(strings.TrimPrefix(raw, "SHA256:"))
		if !ok || e != nil || !strings.HasPrefix(raw, "SHA256:") || len(digest) != sha256.Size {
			track.allHashes = false
		} else {
			copy(record.payload[:], digest)
			record.hasPayload = true
			if w.retainRecords {
				_, _ = track.hash.Write(digest)
				track.packetHashes = append(track.packetHashes, record.payload)
			}
		}
	}
	if w.recordSink != nil {
		if err := w.recordSink(record); err != nil {
			w.reject("evidence_sink_rejected")
			return
		}
	}
	if w.retainRecords {
		track.times = append(track.times, qualityTimestamp{pts, dts, duration, hasPTS, hasDTS, hasDuration})
	}
	track.trimSideData = track.trimSideData || w.trim.skipSamples != 0 || w.trim.discardPadding != 0
	if w.hashes && w.retainRecords {
		track.packetTrim = append(track.packetTrim, w.trim)
	}
	if hasPTS && !track.hasFirstPTS {
		track.firstPTS, track.hasFirstPTS = pts, true
	}
	if hasDTS {
		if !track.hasFirstDTS {
			track.firstDTS, track.hasFirstDTS = dts, true
		}
		if track.hasLastDTS && dts < track.lastDTS {
			track.dtsDecreasing = true
		}
		track.lastDTS, track.hasLastDTS = dts, true
	} else {
		track.allDTS = false
	}
	track.recordCount++
	w.records++
}

func (w *qualityFlatWriter) finish() qualityScanEvidence {
	// A nonterminated last line is not a complete record from the flat writer.
	if len(w.line) != 0 {
		w.reject("incomplete_record")
	}
	w.finishRecord()
	if w.records == 0 && w.evidence.reason == "" {
		w.reject("no_records")
	}
	w.evidence.complete = w.evidence.reason == ""
	return w.evidence
}

func qualityPacketEligible(info MediaInfo) bool {
	return info.SizeBytes > 0 && info.SizeBytes <= qualityPacketMaxBytes &&
		qualityPositive(info.DurationSeconds) && info.DurationSeconds <= qualityPacketMaxSeconds &&
		len(info.Streams) > 0 && len(info.Streams) <= qualityScanMaxStreams
}

func qualityLongPacketEligible(info MediaInfo) bool {
	return info.SizeBytes > 0 && info.SizeBytes <= qualityLongPacketMaxBytes &&
		qualityPositive(info.DurationSeconds) && info.DurationSeconds <= qualityLongPacketMaxSeconds &&
		len(info.Streams) > 0 && len(info.Streams) <= qualityScanMaxStreams
}

func qualityDecodeEligible(info MediaInfo) (Stream, bool) {
	if !qualityPacketEligible(info) || info.DurationSeconds > qualityDecodeMaxSeconds {
		return Stream{}, false
	}
	videos := qualityGroups(info)["video"]
	if len(videos) != 1 {
		return Stream{}, false
	}
	v := videos[0]
	fps := qualityRatio(v.AverageFrameRate)
	if !qualityPositive(fps) || fps > 240 || v.Width <= 0 || v.Height <= 0 || v.Width > 1920 || v.Height > 1080 ||
		float64(v.Width)*float64(v.Height)*math.Max(float64(v.FrameCount), info.DurationSeconds*fps) > qualityDecodeMaxPixels {
		return Stream{}, false
	}
	return v, true
}

// Long decoded-frame checks are reserved for low-resolution synthetic and
// representative local media. Both the wall-clock window and estimated pixel
// work are capped independently of reported frame count.
func qualityLongDecodeEligible(info MediaInfo) (Stream, bool) {
	if info.SizeBytes <= 0 || info.SizeBytes > qualityLongPacketMaxBytes ||
		!qualityPositive(info.DurationSeconds) || info.DurationSeconds > qualityLongDecodeMaxSeconds ||
		len(info.Streams) == 0 || len(info.Streams) > qualityScanMaxStreams {
		return Stream{}, false
	}
	videos := qualityGroups(info)["video"]
	if len(videos) != 1 {
		return Stream{}, false
	}
	v := videos[0]
	fps := math.Max(qualityRatio(v.AverageFrameRate), qualityRatio(v.FrameRate))
	if !qualityPositive(fps) || fps > 60 || v.Width <= 0 || v.Height <= 0 ||
		v.Width > qualityLongDecodeMaxDimension || v.Height > qualityLongDecodeMaxDimension {
		return Stream{}, false
	}
	frames := math.Max(float64(v.FrameCount), info.DurationSeconds*fps)
	if frames <= 0 || frames > qualityLongDecodeMaxPixels || float64(v.Width)*float64(v.Height)*frames > qualityLongDecodeMaxPixels {
		return Stream{}, false
	}
	return v, true
}

func qualityRunScan(ctx context.Context, info MediaInfo, frame, hashes, prefix bool, run qualityEvidenceRunner) (qualityScanEvidence, error) {
	return qualityRunScanWithConfig(ctx, info, frame, hashes, prefix, run, qualityScanConfig{})
}

func qualityRunScanWithConfig(parent context.Context, info MediaInfo, frame, hashes, prefix bool, run qualityEvidenceRunner, cfg qualityScanConfig) (qualityScanEvidence, error) {
	if cfg.maxBytes <= 0 {
		cfg.maxBytes = qualityScanMaxBytes
	}
	if cfg.maxRecords <= 0 {
		cfg.maxRecords = qualityScanMaxRecords
	}
	if parent.Err() != nil {
		return qualityScanEvidence{reason: "time_budget"}, nil
	}
	streams := info.Streams
	args := append([]string{"-v", "error"}, inputRestrictions()...)
	args = append(args, "-threads", "1", "-err_detect", "explode")
	if frame {
		v, ok := qualityDecodeEligible(info)
		if cfg.longFrames {
			v, ok = qualityLongDecodeEligible(info)
		}
		if !ok {
			return qualityScanEvidence{reason: "decode_budget_or_stream_inventory"}, nil
		}
		streams = []Stream{v}
		args = append(args, "-select_streams", strconv.Itoa(v.Index), "-show_frames", "-show_entries", "frame=stream_index,best_effort_timestamp")
	} else {
		if prefix && (info.SizeBytes <= 0 || len(info.Streams) == 0 || len(info.Streams) > qualityScanMaxStreams) {
			return qualityScanEvidence{reason: "packet_prefix_inventory"}, nil
		}
		if !prefix && !qualityPacketEligible(info) && !(cfg.longPackets && qualityLongPacketEligible(info)) {
			return qualityScanEvidence{reason: "packet_budget_or_stream_inventory"}, nil
		}
		if prefix {
			// Count-limited demux only; no decoding, no packet hashing and
			// no whole-file completeness claim for a long output.
			args = append(args, "-read_intervals", "%+#4096")
			hashes = false
		}
		entries := "packet=stream_index,pts,dts,duration"
		if hashes {
			entries += ",data_hash:packet_side_data=skip_samples,discard_padding"
			args = append(args, "-show_data_hash", "sha256")
		}
		args = append(args, "-show_packets", "-show_entries", entries)
	}
	args = append(args, "-of", "flat", "-i", info.Path)
	scanCtx, cancel := context.WithCancel(parent)
	defer cancel()
	writer := newQualityFlatWriterWithConfig(streams, frame, hashes, cancel, cfg)
	if writer.evidence.reason != "" {
		return writer.evidence, nil
	}
	stderr := boundedBuffer{limit: 8 << 10}
	err := run(scanCtx, args, writer, &stderr)
	if err != nil && !errors.Is(err, ErrHardwareProbeProcessExit) && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
		return qualityScanEvidence{reason: "runner_failure"}, ErrExportCleanup
	}
	if writer.evidence.reason != "" {
		return writer.evidence, nil
	}
	if parent.Err() != nil {
		return qualityScanEvidence{reason: "time_budget"}, nil
	}
	if errors.Is(err, ErrHardwareProbeProcessExit) {
		return qualityScanEvidence{reason: "probe_process_exit"}, nil
	}
	if err != nil {
		// An uncertain local runner/containment failure is not authorization
		// to publish while process cleanup or file ownership may be unclear.
		return qualityScanEvidence{reason: "runner_failure"}, ErrExportCleanup
	}
	if stderr.truncated || len(stderr.data) != 0 {
		return qualityScanEvidence{reason: "probe_reported_errors"}, nil
	}
	got := writer.finish()
	got.partial = prefix
	return got, nil
}

func qualityTickDelta(value, origin int64, base qualityFraction) (float64, bool) {
	if (origin > 0 && value < math.MinInt64+origin) || (origin < 0 && value > math.MaxInt64+origin) {
		return 0, false
	}
	delta := value - origin
	// Exact integer representation in float64, followed by a bounded
	// rational conversion. Huge or malformed timelines stay unknown.
	if delta < -(1<<53) || delta > 1<<53 {
		return 0, false
	}
	v := float64(delta) * base.value()
	return v, qualityFinite(v) && math.Abs(v) <= 3600
}

// Compare presentation timestamps in the order they were observed, after
// normalizing each stream to its first PTS. Packet PTS in decode order need
// not be monotonic (B frames); decoded presentation order is checked below.
func qualityCompareTimes(before, after *qualityTrackEvidence, dts bool) (QualityStatus, string) {
	return qualityCompareTimeSequence(before, after, dts, false)
}

func qualityCompareDecodedTimes(before, after *qualityTrackEvidence) (QualityStatus, string) {
	return qualityCompareTimeSequence(before, after, false, true)
}

func qualityCompareTimeSequence(before, after *qualityTrackEvidence, dts, decoded bool) (QualityStatus, string) {
	if before == nil || after == nil || len(before.times) == 0 || len(before.times) != len(after.times) {
		return QualityUnknown, "record count differs or timestamps unavailable"
	}
	aBase, aOK := qualityRational(before.stream.TimeBase)
	bBase, bOK := qualityRational(after.stream.TimeBase)
	if !aOK || !bOK || !before.times[0].hasPTS || !after.times[0].hasPTS {
		return QualityUnknown, "missing time base or presentation origin"
	}
	tolerance := 1e-9
	if aBase != bBase || decoded {
		tolerance += aBase.value() + bBase.value()
	}
	if tolerance > .005 {
		return QualityUnknown, "time-base quantization too coarse for cadence comparison"
	}
	for i, a := range before.times {
		b := after.times[i]
		x, y, xOK, yOK := a.pts, b.pts, a.hasPTS, b.hasPTS
		if dts {
			x, y, xOK, yOK = a.dts, b.dts, a.hasDTS, b.hasDTS
		}
		if !xOK || !yOK {
			return QualityUnknown, "one or more timestamps absent"
		}
		xs, xOK := qualityTickDelta(x, before.times[0].pts, aBase)
		ys, yOK := qualityTickDelta(y, after.times[0].pts, bBase)
		if !xOK || !yOK {
			return QualityUnknown, "timestamp conversion outside bounded precision"
		}
		if math.Abs(xs-ys) > tolerance {
			return QualityRegression, fmt.Sprintf("normalized timestamp differs at record %d (%.6fs versus %.6fs)", i+1, xs, ys)
		}
	}
	return QualityPreserved, "complete normalized timestamp sequence matches within time-base precision"
}

func qualityOrderedDTS(r *QualityReport, output MediaInfo, scan qualityScanEvidence) {
	for _, s := range output.Streams {
		if s.AttachedPicture || (s.Type != "audio" && s.Type != "video" && s.Type != "subtitle") {
			continue
		}
		field := fmt.Sprintf("evidence.output.stream[%d].dtsOrder", s.Index)
		track := scan.tracks[s.Index]
		if track == nil || track.recordCount == 0 {
			r.add(field, QualityUnknown, "", "", "no packet timestamps for stream", false)
			continue
		}
		if len(track.times) == 0 {
			switch {
			case !track.allDTS || !track.hasLastDTS:
				r.add(field, QualityUnknown, "", "", "one or more packet DTS values absent", false)
			case track.dtsDecreasing && (muxerForOutput(output.Path) == "mp4" || muxerForOutput(output.Path) == "mov"):
				r.add(field, QualityRegression, "nondecreasing DTS", "decrease observed", "decode timestamps move backward in staged MP4/MOV stream", true)
			case track.dtsDecreasing:
				r.add(field, QualityUnknown, "nondecreasing DTS", "decrease observed", "container discontinuity or inferred DTS requires review", false)
			case scan.partial:
				r.add(field, QualityUnknown, "nondecreasing DTS", qualityInt(int64(track.recordCount)), "bounded packet prefix only; full DTS order not established", false)
			default:
				r.add(field, QualityPreserved, "nondecreasing DTS", qualityInt(int64(track.recordCount)), "complete streamed packet scan; packet PTS may be reordered", false)
			}
			continue
		}
		complete, decreasing := true, false
		var prev int64
		have := false
		for _, record := range track.times {
			if !record.hasDTS {
				complete = false
				continue
			}
			if have && record.dts < prev {
				decreasing = true
			}
			prev, have = record.dts, true
		}
		switch {
		case decreasing && (muxerForOutput(output.Path) == "mp4" || muxerForOutput(output.Path) == "mov"):
			r.add(field, QualityRegression, "nondecreasing DTS", "decrease observed", "decode timestamps move backward in staged MP4/MOV stream", true)
		case decreasing:
			r.add(field, QualityUnknown, "nondecreasing DTS", "decrease observed", "container discontinuity or inferred DTS requires review", false)
		case !complete:
			r.add(field, QualityUnknown, "", "", "one or more packet DTS values absent", false)
		case scan.partial:
			r.add(field, QualityUnknown, "nondecreasing DTS", qualityInt(int64(len(track.times))), "bounded packet prefix only; full DTS order not established", false)
		default:
			r.add(field, QualityPreserved, "nondecreasing DTS", qualityInt(int64(len(track.times))), "complete output packet scan; packet PTS may be reordered", false)
		}
	}
}

func qualityComparePacketScans(r *QualityReport, input, output MediaInfo, before, after qualityScanEvidence) {
	in, out := qualityGroups(input), qualityGroups(output)
	keys := make([]string, 0, len(in))
	for key := range in {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	all := len(keys) > 0 && len(in) == len(out)
	var anchorIn, anchorOut *qualityTrackEvidence
	for _, key := range keys {
		if len(in[key]) != len(out[key]) {
			all = false
			continue
		}
		for i, source := range in[key] {
			target := out[key][i]
			a, b := before.tracks[source.Index], after.tracks[target.Index]
			prefix := fmt.Sprintf("evidence.%s[%d].packet.", key, i)
			if a == nil || b == nil || len(a.times) == 0 || len(a.times) != len(b.times) ||
				!a.allHashes || !b.allHashes || !strings.EqualFold(hex.EncodeToString(a.hash.Sum(nil)), hex.EncodeToString(b.hash.Sum(nil))) {
				// Muxers may legitimately repacketize or apply bitstream
				// filters. A changed hash sequence alone is not decoded loss.
				r.add(prefix+"payload", QualityUnknown, "matching complete packet payload sequence", "", "packet identity unavailable or differs; repacketization possible", false)
				all = false
				continue
			}
			r.add(prefix+"payload", QualityPreserved, qualityInt(int64(len(a.times))), qualityInt(int64(len(b.times))), "ordered compressed packet SHA-256 sequence matches", false)
			pts, detail := qualityCompareTimes(a, b, false)
			r.add(prefix+"pts", pts, "matching normalized packet PTS", "", detail, pts == QualityRegression)
			dts, detail := qualityCompareTimes(a, b, true)
			if dts == QualityRegression {
				// A different decode schedule can be a legitimate muxer
				// representation; presentation PTS is the blocking proof.
				dts = QualityUnknown
			}
			r.add(prefix+"dts", dts, "matching normalized packet DTS", "", detail, false)
			all = all && pts == QualityPreserved && dts == QualityPreserved
			if key == "audio" {
				trimMatches := len(a.packetTrim) == len(a.times) && len(b.packetTrim) == len(b.times)
				if trimMatches {
					for j, trim := range a.packetTrim {
						if trim != b.packetTrim[j] {
							trimMatches = false
							break
						}
					}
				}
				if trimMatches {
					r.add(prefix+"trimSideData", QualityPreserved, "matching per-packet audio skip/padding", "", "complete skip-sample and discard-padding sequence matches", false)
				} else {
					r.add(prefix+"trimSideData", QualityUnknown, "matching per-packet audio skip/padding", "", "audio priming or discard-padding metadata differs or is unavailable", false)
				}
				all = all && trimMatches
			}
			duration, detail := qualityComparePacketDurations(a, b)
			r.add(prefix+"duration", duration, "matching reported packet durations", "", detail, false)
			if anchorIn == nil {
				anchorIn, anchorOut = a, b
			} else {
				status, detail := qualityComparePacketOrigin(anchorIn, anchorOut, a, b)
				r.add(prefix+"relativeOrigin", status, "matching relative first packet PTS", "", detail, false)
				all = all && status == QualityPreserved
			}
		}
	}
	r.PacketPTSVerified = all
}

func qualityComparePacketDurations(a, b *qualityTrackEvidence) (QualityStatus, string) {
	aBase, aOK := qualityRational(a.stream.TimeBase)
	bBase, bOK := qualityRational(b.stream.TimeBase)
	if !aOK || !bOK || len(a.times) != len(b.times) {
		return QualityUnknown, "packet duration time base unavailable"
	}
	tolerance := 1e-9
	if aBase != bBase {
		tolerance += aBase.value() + bBase.value()
	}
	if tolerance > .005 {
		return QualityUnknown, "packet duration quantization too coarse"
	}
	for i, p := range a.times {
		q := b.times[i]
		if !p.hasDuration || !q.hasDuration || p.duration <= 0 || q.duration <= 0 {
			return QualityUnknown, "one or more packet durations absent or unspecified"
		}
		x, xOK := qualityTickDelta(p.duration, 0, aBase)
		y, yOK := qualityTickDelta(q.duration, 0, bBase)
		if !xOK || !yOK || math.Abs(x-y) > tolerance {
			return QualityUnknown, "packet duration differs or is not measurable; muxers can infer durations differently"
		}
	}
	return QualityPreserved, "all reported packet durations match within time-base precision"
}

// Per-track normalization alone could hide a changed offset between audio and
// video tracks. Require a common observed timeline origin before certifying
// packet timing for the complete copy. Container edit lists can alter these
// first-packet offsets, so a difference here is uncertainty rather than proof
// of decoded lip-sync damage.
func qualityComparePacketOrigin(anchorIn, anchorOut, in, out *qualityTrackEvidence) (QualityStatus, string) {
	absolute := func(t *qualityTrackEvidence) (float64, qualityFraction, bool) {
		if t == nil || len(t.times) == 0 || !t.times[0].hasPTS {
			return 0, qualityFraction{}, false
		}
		base, ok := qualityRational(t.stream.TimeBase)
		if !ok {
			return 0, base, false
		}
		pts, ok := qualityTickDelta(t.times[0].pts, 0, base)
		return pts, base, ok
	}
	a, ab, aOK := absolute(anchorIn)
	b, bb, bOK := absolute(anchorOut)
	x, xb, xOK := absolute(in)
	y, yb, yOK := absolute(out)
	if !aOK || !bOK || !xOK || !yOK {
		return QualityUnknown, "relative packet origin not available"
	}
	tolerance := 1e-9
	if ab != bb || xb != yb {
		tolerance += ab.value() + bb.value() + xb.value() + yb.value()
	}
	if tolerance > .005 || math.Abs((x-a)-(y-b)) > tolerance {
		return QualityUnknown, "relative first-packet offsets differ or time bases are too coarse"
	}
	return QualityPreserved, "relative first-packet PTS matches common timeline shift"
}

func qualityCompareFrameScans(r *QualityReport, before, after *qualityTrackEvidence) {
	if before == nil || after == nil || len(before.times) == 0 || len(after.times) == 0 {
		r.add("evidence.video.decodedFramePTS", QualityUnknown, "", "", "complete decoded frame sequence unavailable", false)
		return
	}
	if len(before.times) != len(after.times) {
		r.add("evidence.video.decodedFrameCount", QualityRegression, qualityInt(int64(len(before.times))), qualityInt(int64(len(after.times))), "independently decoded selected and output frame counts differ", true)
		return
	}
	r.add("evidence.video.decodedFrameCount", QualityPreserved, qualityInt(int64(len(before.times))), qualityInt(int64(len(after.times))), "independently decoded selected and output frame counts match", false)
	sourceOrder, outputOrder := qualityPresentationOrder(before), qualityPresentationOrder(after)
	if sourceOrder == "increasing" && outputOrder == "non_increasing" {
		r.add("evidence.video.decodedFrameOrder", QualityRegression, sourceOrder, outputOrder, "output introduced non-increasing decoded presentation timestamps", true)
	} else if sourceOrder == "increasing" && outputOrder == "increasing" {
		r.add("evidence.video.decodedFrameOrder", QualityPreserved, sourceOrder, outputOrder, "all decoded presentation timestamps increase", false)
	} else {
		r.add("evidence.video.decodedFrameOrder", QualityUnknown, sourceOrder, outputOrder, "strict presentation order could not be established for both streams", false)
	}
	status, detail := qualityCompareDecodedTimes(before, after)
	r.add("evidence.video.decodedFramePTS", status, "matching normalized decoded presentation timestamps", "", detail, status == QualityRegression)
	sourceCadence, outputCadence := qualityObservedCadence(before), qualityObservedCadence(after)
	if status == QualityPreserved && sourceCadence != "unknown" && sourceCadence == outputCadence {
		r.add("evidence.video.decodedCadence", QualityPreserved, sourceCadence, outputCadence, "observed decoded spacing agrees within time-base precision", false)
	} else {
		r.add("evidence.video.decodedCadence", QualityUnknown, sourceCadence, outputCadence, "cadence classification differs or cannot be resolved at available precision", false)
	}
}

func qualityPresentationOrder(track *qualityTrackEvidence) string {
	if track == nil || len(track.times) < 2 {
		return "unknown"
	}
	for i, t := range track.times {
		if !t.hasPTS {
			return "unknown"
		}
		if i > 0 && t.pts <= track.times[i-1].pts {
			return "non_increasing"
		}
	}
	return "increasing"
}

func qualityObservedCadence(track *qualityTrackEvidence) string {
	if track == nil || len(track.times) < 3 || qualityPresentationOrder(track) != "increasing" {
		return "unknown"
	}
	base, ok := qualityRational(track.stream.TimeBase)
	if !ok || base.value() > .005 {
		return "unknown"
	}
	minimum, maximum := math.Inf(1), 0.0
	for i := 1; i < len(track.times); i++ {
		delta, ok := qualityTickDelta(track.times[i].pts, track.times[i-1].pts, base)
		if !ok || delta <= 0 {
			return "unknown"
		}
		minimum, maximum = math.Min(minimum, delta), math.Max(maximum, delta)
	}
	if maximum-minimum <= 2*base.value()+1e-9 {
		return "uniform_observed_spacing"
	}
	return "variable_observed_spacing"
}

// A bounded, zero-origin single-input encode trim can be compared against
// the actual selected presentation timestamps. A boundary near a frame
// timestamp, missing origin, or non-increasing source timeline is ambiguous
// because seeking and muxing may round differently; leave it unknown.
func qualitySelectDecodedFrames(info MediaInfo, track *qualityTrackEvidence, seg Segment) (*qualityTrackEvidence, bool) {
	if track == nil || len(track.times) == 0 {
		return nil, false
	}
	if fullSegment(seg) {
		return track, true
	}
	base, ok := qualityRational(track.stream.TimeBase)
	if !ok || base.value() > .005 || qualityPresentationOrder(track) != "increasing" {
		return nil, false
	}
	for _, stream := range info.Streams {
		if stream.Type != "video" && stream.Type != "audio" {
			continue
		}
		if stream.StartSeconds == nil || !qualityFinite(*stream.StartSeconds) || math.Abs(*stream.StartSeconds) > base.value() {
			return nil, false
		}
	}
	first, ok := qualityTickDelta(track.times[0].pts, 0, base)
	if !ok || math.Abs(first) > base.value() {
		return nil, false
	}
	selected := &qualityTrackEvidence{stream: track.stream}
	for _, frame := range track.times {
		stamp, ok := qualityTickDelta(frame.pts, 0, base)
		if !ok {
			return nil, false
		}
		if (seg.Start > 0 && math.Abs(stamp-seg.Start.Seconds()) <= 2*base.value()) ||
			(seg.End > 0 && math.Abs(stamp-seg.End.Seconds()) <= 2*base.value()) {
			return nil, false
		}
		if stamp >= seg.Start.Seconds() && (seg.End == 0 || stamp < seg.End.Seconds()) {
			selected.times = append(selected.times, frame)
		}
	}
	return selected, len(selected.times) > 0
}

// Whole-input concat can verify a bounded total frame count and each
// segment's spacing independently. This does not establish the join gap or
// frame content identity, and it never decodes many large inputs.
func qualityConcatDecodeEligible(inputs []MediaInfo, segments []Segment, output MediaInfo) bool {
	if len(inputs) < 2 || len(inputs) > 4 || len(inputs) != len(segments) {
		return false
	}
	if _, ok := qualityDecodeEligible(output); !ok {
		return false
	}
	var pixels float64
	var bytes int64
	seen := make(map[string]bool)
	for i, info := range inputs {
		v, ok := qualityDecodeEligible(info)
		if !fullSegment(segments[i]) || !ok {
			return false
		}
		if !seen[info.Path] {
			seen[info.Path] = true
			pixels += float64(v.Width) * float64(v.Height) * math.Max(float64(v.FrameCount), info.DurationSeconds*qualityRatio(v.AverageFrameRate))
			bytes += info.SizeBytes
		}
	}
	return pixels <= qualityDecodeMaxPixels && bytes <= 2*qualityPacketMaxBytes
}

func qualityCompareConcatFrames(r *QualityReport, inputs []*qualityTrackEvidence, output *qualityTrackEvidence) {
	if output == nil || len(output.times) == 0 {
		r.add("evidence.video.decodedFrameCount", QualityUnknown, "", "", "concat output decoded frames unavailable", false)
		return
	}
	total := 0
	for _, t := range inputs {
		if t == nil || len(t.times) == 0 {
			r.add("evidence.video.decodedFrameCount", QualityUnknown, "", "", "one or more concat source frame sequences unavailable", false)
			return
		}
		total += len(t.times)
	}
	if total != len(output.times) {
		r.add("evidence.video.decodedFrameCount", QualityRegression, qualityInt(int64(total)), qualityInt(int64(len(output.times))), "decoded full-input frame-count sum differs from concat output", true)
		return
	}
	r.add("evidence.video.decodedFrameCount", QualityPreserved, qualityInt(int64(total)), qualityInt(int64(total)), "decoded full-input frame-count sum matches concat output", false)
	offset := 0
	for i, source := range inputs {
		part := &qualityTrackEvidence{stream: output.stream, times: output.times[offset : offset+len(source.times)]}
		status, detail := qualityCompareDecodedTimes(source, part)
		r.add(fmt.Sprintf("evidence.video.segment[%d].decodedFramePTS", i), status, "matching normalized segment frame timestamps", "", detail, status == QualityRegression)
		offset += len(source.times)
	}
	r.add("evidence.video.internalJoins", QualityUnknown, "", "", "segment spacing does not establish join gaps or decoded content identity", false)
}

func qualityCollectConcatFrames(ctx context.Context, r *QualityReport, inputs []MediaInfo, output MediaInfo, run qualityEvidenceRunner) error {
	tracks := make([]*qualityTrackEvidence, 0, len(inputs))
	cache := make(map[string]*qualityTrackEvidence)
	for _, info := range inputs {
		if track, ok := cache[info.Path]; ok {
			tracks = append(tracks, track)
			continue
		}
		v, _ := qualityDecodeEligible(info)
		scan, err := qualityRunScan(ctx, info, true, false, false, run)
		if err != nil {
			r.add("evidence.video.decodedFramePTS", QualityUnknown, "", "", scan.reason, true)
			return err
		}
		if !scan.complete {
			r.add("evidence.video.decodedFramePTS", QualityUnknown, "", "", "concat source decode incomplete: "+scan.reason, false)
			return nil
		}
		r.MetadataOnly = false
		cache[info.Path] = scan.tracks[v.Index]
		tracks = append(tracks, cache[info.Path])
	}
	v, _ := qualityDecodeEligible(output)
	scan, err := qualityRunScan(ctx, output, true, false, false, run)
	if err != nil {
		r.add("evidence.video.decodedFramePTS", QualityUnknown, "", "", scan.reason, true)
		return err
	}
	if !scan.complete {
		r.add("evidence.video.decodedFramePTS", QualityUnknown, "", "", "concat output decode incomplete: "+scan.reason, false)
		return nil
	}
	r.MetadataOnly = false
	qualityCompareConcatFrames(r, tracks, scan.tracks[v.Index])
	return nil
}

// Run after the metadata gate and before hashing/publication. Large sources,
// trimmed selections and concatenated joins are never represented as fully
// verified merely because their container metadata looks plausible.
func collectExportEvidence(parent context.Context, r *QualityReport, inputs []MediaInfo, output MediaInfo, segments []Segment, mode Mode, run qualityEvidenceRunner) error {
	return collectExportEvidenceWithConcat(parent, r, inputs, output, segments, mode, nil, run)
}

func collectExportEvidenceWithConcat(parent context.Context, r *QualityReport, inputs []MediaInfo, output MediaInfo, segments []Segment, mode Mode, concatProof *copyConcatEvidence, run qualityEvidenceRunner) error {
	timeout := qualityEvidenceTimeout
	if concatProof != nil && concatProof.streaming != nil {
		timeout = qualityLongEvidenceTimeout
	}
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	whole := len(inputs) == 1 && len(segments) == 1 && fullSegment(segments[0])
	copyCompare := whole && mode == ModeCopy && qualityPacketEligible(inputs[0]) && qualityPacketEligible(output)
	longStreamingCopy := concatProof != nil && concatProof.streaming != nil && mode == ModeCopy
	var out qualityScanEvidence
	var err error
	if longStreamingCopy {
		out, err = qualityRunCopyConcatStreamingOutput(ctx, output, concatProof.streaming, run)
	} else {
		packetHashes := copyCompare || (concatProof != nil && mode == ModeCopy)
		prefix := !qualityPacketEligible(output) && (concatProof == nil || mode == ModeEncode)
		out, err = qualityRunScan(ctx, output, false, packetHashes, prefix, run)
	}
	if err != nil {
		r.add("evidence.packetTiming", QualityUnknown, "", "", out.reason, true)
		return err
	}
	if longStreamingCopy && !out.complete {
		r.add("evidence.concat.packetSeams", QualityUnknown, "complete streamed packet sequence", "", out.reason, true)
		return ErrExportQuality
	}
	if out.complete {
		r.MetadataOnly = false
		qualityOrderedDTS(r, output, out)
		if out.partial {
			r.add("evidence.packetTiming", QualityUnknown, "", "", "bounded initial packet prefix only; remainder not inspected", false)
		}
	} else {
		r.add("evidence.packetTiming", QualityUnknown, "", "", out.reason, false)
	}
	if longStreamingCopy {
		if r.Blocking {
			return ErrExportQuality
		}
		if err := verifyCopyConcatStreamingReport(r, concatProof.streaming); err != nil {
			return err
		}
	} else if concatProof != nil && mode == ModeCopy {
		if err := concatProof.verify(r, output, out); err != nil {
			return err
		}
	} else if copyCompare && out.complete && !r.Blocking {
		in, err := qualityRunScan(ctx, inputs[0], false, true, false, run)
		if err != nil {
			r.add("evidence.packetCopy", QualityUnknown, "", "", in.reason, true)
			return err
		}
		if in.complete {
			qualityComparePacketScans(r, inputs[0], output, in, out)
		} else {
			r.add("evidence.packetCopy", QualityUnknown, "", "", in.reason, false)
		}
	} else if mode == ModeCopy {
		r.add("evidence.packetCopy", QualityUnknown, "", "", "full single-input packet comparison unavailable or outside budget", false)
	}
	singleEncode := len(inputs) == 1 && len(segments) == 1 && mode == ModeEncode
	if (whole || singleEncode) && !r.Blocking {
		aVideo, aOK := qualityDecodeEligible(inputs[0])
		bVideo, bOK := qualityDecodeEligible(output)
		if aOK && bOK {
			a, err := qualityRunScan(ctx, inputs[0], true, false, false, run)
			if err != nil {
				r.add("evidence.video.decodedFramePTS", QualityUnknown, "", "", a.reason, true)
				return err
			}
			b, err := qualityRunScan(ctx, output, true, false, false, run)
			if err != nil {
				r.add("evidence.video.decodedFramePTS", QualityUnknown, "", "", b.reason, true)
				return err
			}
			if a.complete || b.complete {
				r.MetadataOnly = false
			}
			if a.complete && b.complete {
				selected, ok := qualitySelectDecodedFrames(inputs[0], a.tracks[aVideo.Index], segments[0])
				if ok {
					qualityCompareFrameScans(r, selected, b.tracks[bVideo.Index])
				} else {
					r.add("evidence.video.decodedFramePTS", QualityUnknown, "", "", "selected source boundary or presentation origin is ambiguous", false)
				}
			} else {
				r.add("evidence.video.decodedFramePTS", QualityUnknown, "", "", "source or output decode evidence incomplete: "+a.reason+"/"+b.reason, false)
			}
		} else {
			r.add("evidence.video.decodedFramePTS", QualityUnknown, "", "", "full decoded frame comparison outside small-fixture budget", false)
		}
	} else if !r.Blocking && concatProof != nil && concatProof.streaming != nil {
		if qualityConcatLongDecodeEligible(inputs, segments, output) {
			frameCtx, frameCancel := context.WithTimeout(ctx, qualityLongFrameTimeout)
			err := qualityCollectConcatFramesStreaming(frameCtx, r, inputs, segments, output, concatProof.streaming, run)
			frameCancel()
			if err != nil {
				return err
			}
		} else {
			r.add("evidence.video.decodedFramePTS", QualityUnknown, "", "", "long concat decoded frame evidence outside the low-resolution pixel/time budget", true)
			return ErrExportQuality
		}
	} else if !r.Blocking && qualityConcatDecodeEligible(inputs, segments, output) {
		if err := qualityCollectConcatFrames(ctx, r, inputs, output, run); err != nil {
			return err
		}
	} else if !r.Blocking {
		r.add("evidence.video.decodedFramePTS", QualityUnknown, "", "", "trim boundaries and concat joins require independently aligned source frame evidence", false)
	}
	if err := parent.Err(); err != nil {
		return err
	}
	_, err = r.result()
	return err
}
