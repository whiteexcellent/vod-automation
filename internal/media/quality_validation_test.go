package media

import (
	"errors"
	"math"
	"testing"
	"time"
)

func validationTime(v float64) *float64 { return &v }

func validationFixture() MediaInfo {
	return MediaInfo{
		DurationSeconds: 2,
		SizeBytes:       1000,
		Streams: []Stream{
			{
				Index: 0, Type: "video", Codec: "h264", Profile: "High",
				Width: 1920, Height: 1080, PixelFormat: "yuv420p",
				SampleAspectRatio: "1:1", DisplayAspectRatio: "16:9",
				AverageFrameRate: "60/1", FrameRate: "60/1", FrameCount: 120,
				ColorSpace: "bt709", ColorPrimaries: "bt709", ColorTransfer: "bt709", ColorRange: "tv",
				StartSeconds: validationTime(0), DurationSeconds: 2,
			},
			{
				Index: 1, Type: "audio", Codec: "aac", Profile: "LC",
				SampleRate: 48000, Channels: 2, ChannelLayout: "stereo",
				StartSeconds: validationTime(0), DurationSeconds: 2,
			},
		},
	}
}

func validationCheck(t *testing.T, r QualityReport, field string, status QualityStatus, blocking bool) {
	t.Helper()
	for _, check := range r.Checks {
		if check.Field == field && check.Status == status && check.Blocking == blocking {
			return
		}
	}
	t.Fatalf("missing %s status=%s blocking=%t: %+v", field, status, blocking, r.Checks)
}

func TestValidateExportQualityPreservedAndTransformed(t *testing.T) {
	source, out := validationFixture(), validationFixture()
	// Stream indices may change across muxers; type/ordinal inventory stays intact.
	out.Streams[0].Index, out.Streams[1].Index = 4, 8
	out.Streams[0].SampleAspectRatio = "2:2"
	out.Streams[0].DisplayAspectRatio = "32:18"
	out.Streams[0].StartSeconds, out.Streams[1].StartSeconds = validationTime(1), validationTime(1)
	r, err := ValidateExportQuality([]MediaInfo{source}, out, []Segment{{}}, ModeCopy, 2, ModeCopy)
	if err != nil || r.Blocking || r.Status != QualityPreserved || !r.MetadataOnly || r.PacketPTSVerified {
		t.Fatalf("metadata copy: %+v %v", r, err)
	}
	validationCheck(t, r, "video[0].frameCount", QualityPreserved, false)
	validationCheck(t, r, "audio[0].av.startOffsetSeconds", QualityPreserved, false)

	out.Streams[0].Codec = "hevc"
	out.Streams[0].Profile = "Main"
	out.Streams[0].PixelFormat = "nv12"
	out.Streams[1].Codec = "opus"
	r, err = ValidateExportQuality([]MediaInfo{source}, out, []Segment{{}}, ModeEncode, 2, ModeEncode)
	if err != nil || r.Blocking || r.Status != QualityTransformed {
		t.Fatalf("expected encode transformations: %+v %v", r, err)
	}
	validationCheck(t, r, "input[0].video[0].codec", QualityTransformed, false)
	validationCheck(t, r, "input[0].video[0].pixelFormat", QualityTransformed, false)
	validationCheck(t, r, "input[0].audio[0].codec", QualityTransformed, false)
	validationCheck(t, r, "video[0].frameCount", QualityPreserved, false)
}

func TestValidateExportQualityRegressions(t *testing.T) {
	tests := []struct {
		name, field string
		change      func(*MediaInfo, *MediaInfo)
		mode, audio Mode
	}{
		{"fps halved", "video[0].averageFrameRate", func(_, o *MediaInfo) {
			o.Streams[0].AverageFrameRate = "30/1"
			o.Streams[0].FrameRate = "30/1"
			o.Streams[0].FrameCount = 60
		}, ModeEncode, ModeEncode},
		{"frame loss hidden by rate", "video[0].frameCount", func(_, o *MediaInfo) { o.Streams[0].FrameCount-- }, ModeCopy, ModeCopy},
		{"missing audio", "streams.audio", func(_, o *MediaInfo) { o.Streams = o.Streams[:1] }, ModeEncode, ModeEncode},
		{"dropped subtitle", "streams.subtitle", func(s, _ *MediaInfo) { s.Streams = append(s.Streams, Stream{Index: 2, Type: "subtitle", Codec: "ass"}) }, ModeEncode, ModeEncode},
		{"dropped attached picture", "streams.video:attached", func(s, _ *MediaInfo) {
			s.Streams = append(s.Streams, Stream{Index: 2, Type: "video", Codec: "mjpeg", AttachedPicture: true})
		}, ModeCopy, ModeCopy},
		{"dropped secondary audio", "streams.audio", func(s, _ *MediaInfo) { a := s.Streams[1]; a.Index = 2; s.Streams = append(s.Streams, a) }, ModeEncode, ModeEncode},
		{"unexpected track", "streams.audio", func(_, o *MediaInfo) { a := o.Streams[1]; a.Index = 2; o.Streams = append(o.Streams, a) }, ModeCopy, ModeCopy},
		{"audio sample rate", "input[0].audio[0].sampleRate", func(_, o *MediaInfo) { o.Streams[1].SampleRate = 44100 }, ModeEncode, ModeEncode},
		{"downmix", "input[0].audio[0].channels", func(_, o *MediaInfo) { o.Streams[1].Channels = 1; o.Streams[1].ChannelLayout = "mono" }, ModeEncode, ModeEncode},
		{"same count different layout", "input[0].audio[0].channelLayout", func(_, o *MediaInfo) { o.Streams[1].ChannelLayout = "downmix" }, ModeEncode, ModeEncode},
		{"copy codec changed", "input[0].video[0].codec", func(_, o *MediaInfo) { o.Streams[0].Codec = "hevc" }, ModeCopy, ModeCopy},
		{"audio copy changed", "input[0].audio[0].codec", func(_, o *MediaInfo) { o.Streams[1].Codec = "opus" }, ModeEncode, ModeCopy},
		{"dimensions", "input[0].video[0].width", func(_, o *MediaInfo) { o.Streams[0].Width = 1280 }, ModeEncode, ModeCopy},
		{"aspect", "input[0].video[0].sampleAspectRatio", func(_, o *MediaInfo) { o.Streams[0].SampleAspectRatio = "4:3" }, ModeEncode, ModeCopy},
		{"rotation", "input[0].video[0].rotation", func(s, _ *MediaInfo) { s.Streams[0].RotationDegrees = 90 }, ModeEncode, ModeCopy},
		{"depth", "input[0].video[0].bitDepth", func(s, _ *MediaInfo) { s.Streams[0].PixelFormat = "yuv420p10le" }, ModeEncode, ModeEncode},
		{"chroma", "input[0].video[0].chroma", func(s, _ *MediaInfo) { s.Streams[0].PixelFormat = "yuv444p" }, ModeEncode, ModeEncode},
		{"alpha", "input[0].video[0].alpha", func(s, _ *MediaInfo) { s.Streams[0].PixelFormat = "yuva420p" }, ModeEncode, ModeEncode},
		{"HDR stripped", "input[0].video[0].hdrWideGamut", func(s, _ *MediaInfo) {
			s.Streams[0].ColorTransfer = "smpte2084"
			s.Streams[0].ColorPrimaries = "bt2020"
		}, ModeEncode, ModeEncode},
		{"range", "input[0].video[0].colorRange", func(_, o *MediaInfo) { o.Streams[0].ColorRange = "pc" }, ModeEncode, ModeEncode},
		{"container truncated", "durationSeconds", func(_, o *MediaInfo) { o.DurationSeconds = 1 }, ModeCopy, ModeCopy},
		{"audio truncated", "audio[0].durationSeconds", func(_, o *MediaInfo) { o.Streams[1].DurationSeconds = 1 }, ModeCopy, ModeCopy},
		{"relative start shifted", "audio[0].av.startOffsetSeconds", func(_, o *MediaInfo) { o.Streams[1].StartSeconds = validationTime(.2) }, ModeEncode, ModeEncode},
		{"relative end shifted", "audio[0].av.endOffsetSeconds", func(_, o *MediaInfo) { o.Streams[1].DurationSeconds = 1.8 }, ModeEncode, ModeEncode},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			source, out := validationFixture(), validationFixture()
			tt.change(&source, &out)
			r, err := ValidateExportQuality([]MediaInfo{source}, out, []Segment{{}}, tt.mode, 2, tt.audio)
			if !errors.Is(err, ErrExportQuality) || !r.Blocking || r.Status != QualityRegression {
				t.Fatalf("expected rejection: %+v %v", r, err)
			}
			validationCheck(t, r, tt.field, QualityRegression, true)
		})
	}
}

func TestValidateExportQualitySelection(t *testing.T) {
	t.Run("mixed full concat", func(t *testing.T) {
		a, b, out := validationFixture(), validationFixture(), validationFixture()
		b.Streams[0].AverageFrameRate, b.Streams[0].FrameRate, b.Streams[0].FrameCount = "42/1", "120/1", 84
		out.DurationSeconds, out.Streams[0].DurationSeconds, out.Streams[1].DurationSeconds = 4, 4, 4
		out.Streams[0].AverageFrameRate, out.Streams[0].FrameRate, out.Streams[0].FrameCount = "51/1", "120/1", 204
		r, err := ValidateExportQuality([]MediaInfo{a, b}, out, []Segment{{}, {}}, ModeEncode, 4, ModeEncode)
		if err != nil || r.Blocking {
			t.Fatalf("valid mixed concat: %+v %v", r, err)
		}
		validationCheck(t, r, "video[0].frameCount", QualityTransformed, false)
		validationCheck(t, r, "video[0].averageFrameRate", QualityTransformed, false)
		validationCheck(t, r, "audio[0].av.internalJoins", QualityUnknown, false)

		b.Streams[1].SampleRate = 44100
		r, err = ValidateExportQuality([]MediaInfo{a, b}, out, []Segment{{}, {}}, ModeEncode, 4, ModeEncode)
		if !errors.Is(err, ErrExportQuality) {
			t.Fatal("second input sample rate not protected")
		}
		validationCheck(t, r, "input[1].audio[0].sampleRate", QualityRegression, true)
	})
	t.Run("trim clips initial relative offset", func(t *testing.T) {
		source, out := validationFixture(), validationFixture()
		source.Streams[1].StartSeconds, source.Streams[1].DurationSeconds = validationTime(.2), 1.8
		out.DurationSeconds, out.Streams[0].DurationSeconds, out.Streams[1].DurationSeconds = 1, 1, 1
		out.Streams[0].FrameCount = 60
		segs := []Segment{{Start: 500 * time.Millisecond, End: 1500 * time.Millisecond}}
		r, err := ValidateExportQuality([]MediaInfo{source}, out, segs, ModeEncode, 1, ModeEncode)
		if err != nil {
			t.Fatalf("valid trim: %+v %v", r, err)
		}
		validationCheck(t, r, "durationSeconds", QualityTransformed, false)
		validationCheck(t, r, "video[0].estimatedFrameCount", QualityUnknown, false)
		validationCheck(t, r, "video[0].frameCount", QualityUnknown, false)
		validationCheck(t, r, "audio[0].av.startOffsetSeconds", QualityTransformed, false)

		out.Streams[0].FrameCount, out.Streams[0].AverageFrameRate = 30, "30/1"
		r, err = ValidateExportQuality([]MediaInfo{source}, out, segs, ModeEncode, 1, ModeEncode)
		if err != nil || r.Blocking || r.Status != QualityUnknown {
			t.Fatalf("aggregate rates cannot prove local trim cadence: %+v %v", r, err)
		}
		validationCheck(t, r, "video[0].estimatedFrameCount", QualityUnknown, false)
	})
	t.Run("VFR trim does not claim exact cadence", func(t *testing.T) {
		source, out := validationFixture(), validationFixture()
		source.Streams[0].FrameRate, source.Streams[0].AverageFrameRate, source.Streams[0].FrameCount = "120/1", "42/1", 84
		out.DurationSeconds, out.Streams[0].DurationSeconds, out.Streams[1].DurationSeconds = 1, 1, 1
		out.Streams[0].FrameCount, out.Streams[0].AverageFrameRate = 24, "24/1"
		r, err := ValidateExportQuality([]MediaInfo{source}, out, []Segment{{Start: time.Second}}, ModeEncode, 1, ModeEncode)
		if err != nil || r.PacketPTSVerified {
			t.Fatalf("VFR selection must be unknown, not assumed incorrect: %+v %v", r, err)
		}
		validationCheck(t, r, "video[0].averageFrameRate", QualityUnknown, false)
		validationCheck(t, r, "video[0].frameCount", QualityUnknown, false)
	})
}

func TestValidateExportQualityUnknownAndInvalid(t *testing.T) {
	source, out := validationFixture(), validationFixture()
	out.Streams[0].FrameCount = 0
	out.Streams[0].DurationSeconds, out.Streams[1].DurationSeconds = 0, 0
	r, err := ValidateExportQuality([]MediaInfo{source}, out, []Segment{{}}, ModeCopy, 2, ModeCopy)
	if err != nil || r.Status != QualityUnknown || r.Blocking || r.PacketPTSVerified {
		t.Fatalf("optional container metadata: %+v %v", r, err)
	}
	validationCheck(t, r, "video[0].frameCount", QualityUnknown, false)
	validationCheck(t, r, "audio[0].av.endOffsetSeconds", QualityUnknown, false)

	out.Streams[0].ColorTransfer = "unknown"
	r, err = ValidateExportQuality([]MediaInfo{source}, out, []Segment{{}}, ModeCopy, 2, ModeCopy)
	if !errors.Is(err, ErrExportQuality) || !r.Blocking {
		t.Fatal("known source color missing in output accepted")
	}
	validationCheck(t, r, "input[0].video[0].colorTransfer", QualityUnknown, true)

	for _, duration := range []float64{1, math.NaN(), math.Inf(1), -1} {
		r, err = ValidateExportQuality([]MediaInfo{source}, validationFixture(), []Segment{{}}, ModeCopy, duration, ModeCopy)
		if !errors.Is(err, ErrExportQuality) {
			t.Fatalf("invalid caller expectation accepted: %v", duration)
		}
		validationCheck(t, r, "expectedDurationSeconds", QualityRegression, true)
	}
	_, err = ValidateExportQuality([]MediaInfo{source}, validationFixture(), nil, ModeCopy, 2, ModeCopy)
	if !errors.Is(err, ErrExportQuality) {
		t.Fatal("missing segment accepted")
	}
	_, err = ValidateExportQuality([]MediaInfo{source}, validationFixture(), []Segment{{}}, ModeAuto, 2, ModeCopy)
	if !errors.Is(err, ErrExportQuality) {
		t.Fatal("unresolved mode accepted")
	}
	_, err = ValidateExportQuality([]MediaInfo{source}, validationFixture(), []Segment{{}}, ModeCopy, 2, ModeEncode)
	if !errors.Is(err, ErrExportQuality) {
		t.Fatal("contradictory copy/encode modes accepted")
	}
}

func TestValidateExportQualityEquivalentRotationAndNoAudio(t *testing.T) {
	source, out := validationFixture(), validationFixture()
	source.Streams, out.Streams = source.Streams[:1], out.Streams[:1]
	source.Streams[0].RotationDegrees, out.Streams[0].RotationDegrees = -90, 270
	r, err := ValidateExportQuality([]MediaInfo{source}, out, []Segment{{}}, ModeCopy, 2, "")
	if err != nil || r.Status != QualityPreserved {
		t.Fatalf("equivalent rotation or video-only rejected: %+v %v", r, err)
	}
	validationCheck(t, r, "input[0].video[0].rotation", QualityPreserved, false)
}

func TestValidateExportQualityNominalOnlyLoss(t *testing.T) {
	source, out := validationFixture(), validationFixture()
	source.Streams[0].FrameCount, source.Streams[0].AverageFrameRate = 0, ""
	out.Streams[0].FrameRate, out.Streams[0].AverageFrameRate, out.Streams[0].FrameCount = "30/1", "30/1", 60
	r, err := ValidateExportQuality([]MediaInfo{source}, out, []Segment{{}}, ModeEncode, 2, ModeEncode)
	if !errors.Is(err, ErrExportQuality) || !r.Blocking {
		t.Fatal("unverified nominal-rate loss accepted")
	}
	validationCheck(t, r, "video[0].nominalFrameRate", QualityUnknown, true)
}

func TestValidateExportQualityVFRHeaderDisagreement(t *testing.T) {
	source, out := validationFixture(), validationFixture()
	source.Streams[0].FrameCount = 84
	source.Streams[0].AverageFrameRate = "42/1"
	out.Streams[0].FrameCount = 84
	out.Streams[0].AverageFrameRate = "60/1"
	r, err := ValidateExportQuality([]MediaInfo{source}, out, []Segment{{}}, ModeCopy, 2, ModeCopy)
	if err != nil || r.Blocking || r.Status != QualityUnknown {
		t.Fatalf("nominal/inferred rate without a count/span regression: %+v %v", r, err)
	}
	validationCheck(t, r, "video[0].averageFrameRate", QualityUnknown, false)
}
