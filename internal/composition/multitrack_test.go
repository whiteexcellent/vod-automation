package composition

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func mtPtr(v float64) *float64 { return &v }

func mtDoc() MultitrackDocument {
	return MultitrackDocument{
		Version: 2, Canvas: Canvas{Width: 320, Height: 180}, FPS: 30, DurationMS: 2000,
		Tracks: []MultitrackTrack{
			{ID: "main", Kind: "video", Layers: []MultitrackLayer{
				{ID: "blue", AssetID: videoID, StartMS: 0, DurationMS: 2000, SourceStartMS: 200, Width: 320, Height: 180, Gain: mtPtr(.5)},
			}},
			{ID: "other", Kind: "video", Layers: []MultitrackLayer{
				{ID: "red", AssetID: otherVideoID, StartMS: 500, DurationMS: 1000, SourceStartMS: 200, Width: 320, Height: 180, Gain: mtPtr(0), FadeInMS: 400, FadeOutMS: 400,
					Keyframes: MultitrackKeyframes{Opacity: []MultitrackKeyframe{{TimeMS: 0, Value: .8}, {TimeMS: 500, Value: 1}}}},
			}},
			{ID: "pictures", Kind: "image", Layers: []MultitrackLayer{
				{ID: "logo", AssetID: imageID, StartMS: 300, DurationMS: 1400, Width: 48, Height: 24, X: mtPtr(50), Y: mtPtr(40), Scale: mtPtr(1),
					Keyframes: MultitrackKeyframes{X: []MultitrackKeyframe{{TimeMS: 0, Value: 50}, {TimeMS: 1000, Value: 150}},
						Rotation: []MultitrackKeyframe{{TimeMS: 0, Value: 0}, {TimeMS: 500, Value: 90}}, Opacity: []MultitrackKeyframe{{TimeMS: 0, Value: 1}, {TimeMS: 1000, Value: .5}}}},
			}},
			{ID: "titles", Kind: "text", Layers: []MultitrackLayer{
				{ID: "title", Text: "TEST %{literal}", Color: "#FFFFFF", FontSize: 18, StartMS: 700, DurationMS: 600, Width: 180, Height: 36, X: mtPtr(160), Y: mtPtr(150), Opacity: mtPtr(1)},
			}},
			{ID: "sound", Kind: "audio", Layers: []MultitrackLayer{
				{ID: "tone", AssetID: audioID, StartMS: 500, DurationMS: 1000, SourceStartMS: 200, Gain: mtPtr(.5), FadeInMS: 200, FadeOutMS: 200,
					Keyframes: MultitrackKeyframes{Gain: []MultitrackKeyframe{{TimeMS: 0, Value: .5}, {TimeMS: 500, Value: 1}}}},
			}},
		},
	}
}

func TestMultitrackValidationAndEvaluation(t *testing.T) {
	d := mtDoc()
	if err := d.Validate(); err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := DecodeMultitrack(bytes.NewReader(b))
	if err != nil || decoded.DurationMS != 2000 || len(decoded.References()) != 4 {
		t.Fatalf("decode %v %+v", err, decoded.References())
	}
	if _, err = Decode(bytes.NewReader(b)); !errors.Is(err, ErrInvalid) {
		t.Fatalf("V1 accepted V2: %v", err)
	}
	for _, tc := range []struct {
		name string
		edit func(*MultitrackDocument)
	}{
		{"wrong version", func(d *MultitrackDocument) { d.Version = 1 }},
		{"bad fps", func(d *MultitrackDocument) { d.FPS = 29 }},
		{"nonaligned duration", func(d *MultitrackDocument) { d.DurationMS = 2001 }},
		{"nonaligned layer", func(d *MultitrackDocument) { d.Tracks[0].Layers[0].DurationMS = 1999 }},
		{"duplicate track", func(d *MultitrackDocument) { d.Tracks[1].ID = d.Tracks[0].ID }},
		{"duplicate layer", func(d *MultitrackDocument) { d.Tracks[1].Layers[0].ID = d.Tracks[0].Layers[0].ID }},
		{"unsafe source", func(d *MultitrackDocument) { d.Tracks[0].Layers[0].AssetID = "https://evil.invalid/movie" }},
		{"unsupported scale keys", func(d *MultitrackDocument) {
			d.Tracks[2].Layers[0].Keyframes.Scale = []MultitrackKeyframe{{TimeMS: 0, Value: 1}}
		}},
		{"unsorted keys", func(d *MultitrackDocument) {
			d.Tracks[2].Layers[0].Keyframes.X = []MultitrackKeyframe{{TimeMS: 500, Value: 20}, {TimeMS: 300, Value: 10}}
		}},
		{"gain on image", func(d *MultitrackDocument) { d.Tracks[2].Layers[0].Gain = mtPtr(0) }},
		{"visual on audio", func(d *MultitrackDocument) { d.Tracks[4].Layers[0].Opacity = mtPtr(0) }},
		{"overlapping fades", func(d *MultitrackDocument) { d.Tracks[1].Layers[0].FadeInMS = 800 }},
		{"NaN", func(d *MultitrackDocument) { d.Tracks[2].Layers[0].X = mtPtr(math.NaN()) }},
		{"excessive rotated surface", func(d *MultitrackDocument) {
			l := &d.Tracks[2].Layers[0]
			l.Width = 1920
			l.Height = 1080
			l.Scale = mtPtr(2)
		}},
		{"text path injection", func(d *MultitrackDocument) { d.Tracks[3].Layers[0].Color = "#000000;movie=x" }},
		{"source offset overflow", func(d *MultitrackDocument) { d.Tracks[0].Layers[0].SourceStartMS = math.MaxInt64 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := mtDoc()
			tc.edit(&d)
			if !errors.Is(d.Validate(), ErrInvalid) {
				t.Fatal("accepted invalid V2")
			}
		})
	}
	for _, raw := range []string{
		strings.Replace(string(b), `"version":2`, `"version":2,"Version":2`, 1),
		strings.Replace(string(b), `"durationMS":2000`, `"durationMs":2000`, 1),
		strings.Replace(string(b), `"startMS":0,`, "", 1),
		strings.Replace(string(b), `"value":0.8`, `"value":null`, 1),
		strings.Replace(string(b), `"timeMS":0,`, "", 1),
		strings.Replace(string(b), `"version":2`, `"version":2,"filter":"movie=x"`, 1),
		string(b) + "{}",
		strings.Repeat(" ", maxJSON+1),
	} {
		if _, err := DecodeMultitrack(strings.NewReader(raw)); !errors.Is(err, ErrInvalid) {
			t.Fatalf("accepted invalid JSON: %v", err)
		}
	}
	early := EvaluateMultitrack(d, 0)
	if len(early) != 1 || early[0].LayerID != "blue" || early[0].SourceTimeMS != 200 || early[0].X != 160 || early[0].Y != 90 || early[0].Gain != .5 {
		t.Fatalf("defaults: %+v", early)
	}
	samples := EvaluateMultitrack(d, 750)
	if len(samples) != 5 || samples[1].LayerID != "red" || samples[2].LayerID != "logo" || samples[4].LayerID != "tone" {
		t.Fatalf("ordering: %+v", samples)
	}
	near := func(a, b float64) bool { return math.Abs(a-b) < 1e-9 }
	if !near(samples[1].Opacity, .9*.625) || !near(samples[2].X, 95) || !near(samples[2].Rotation, 81) ||
		!near(samples[2].Opacity, .775) || !near(samples[4].Gain, .75) || samples[4].SourceTimeMS != 450 {
		t.Fatalf("interpolation: %+v", samples)
	}
	atEnd := EvaluateMultitrack(d, 1500)
	if len(atEnd) != 2 || atEnd[1].LayerID != "logo" || atEnd[1].Rotation != 90 || atEnd[1].Opacity != .5 || atEnd[1].X != 150 {
		t.Fatalf("half-open/last key: %+v", atEnd)
	}
	if len(EvaluateMultitrack(d, 2000)) != 0 || len(EvaluateMultitrack(d, math.NaN())) != 0 {
		t.Fatal("out-of-range samples")
	}
	// Virtual zero key and explicit zero override use the same linear rule.
	if got := multitrackAt(0, []MultitrackKeyframe{{TimeMS: 100, Value: 10}}, 50); got != 5 {
		t.Fatal(got)
	}
	if got := multitrackAt(0, []MultitrackKeyframe{{TimeMS: 0, Value: 2}, {TimeMS: 100, Value: 10}}, 50); got != 6 {
		t.Fatal(got)
	}
}

func TestMultitrackFFmpegPixelsTimingAudio(t *testing.T) {
	if os.Getenv("VOD_COMPOSITION_FFMPEG_TEST") != "1" {
		t.Skip("set VOD_COMPOSITION_FFMPEG_TEST=1")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Fatal(err)
	}
	ffprobe, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	blue, red, logo, sound := filepath.Join(dir, "blue [a].mp4"), filepath.Join(dir, "red ' %.mp4"), filepath.Join(dir, "logo [b].png"), filepath.Join(dir, "tone.wav")
	fixtureCommand(t, ctx, ffmpeg, "-hide_banner", "-loglevel", "error", "-n", "-f", "lavfi", "-i", "color=blue:s=320x180:r=60:d=2.5",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=2.5", "-c:v", "libx264", "-threads:v", "1", "-pix_fmt", "yuv420p", "-c:a", "aac", "-threads:a", "1", "-t", "2.5", "-fs", "2097152", blue)
	fixtureCommand(t, ctx, ffmpeg, "-hide_banner", "-loglevel", "error", "-n", "-f", "lavfi", "-i", "color=red:s=160x90:r=25:d=1.5",
		"-c:v", "libx264", "-threads:v", "1", "-pix_fmt", "yuv420p", "-an", "-fs", "2097152", red)
	fixtureCommand(t, ctx, ffmpeg, "-hide_banner", "-loglevel", "error", "-n", "-f", "lavfi", "-i", "sine=frequency=880:sample_rate=48000:duration=2",
		"-c:a", "pcm_s16le", "-fs", "2097152", sound)
	img := image.NewNRGBA(image.Rect(0, 0, 48, 24))
	for y := 0; y < 24; y++ {
		for x := 0; x < 48; x++ {
			img.SetNRGBA(x, y, color.NRGBA{G: 255, A: 255})
		}
	}
	f, err := os.Create(logo)
	if err != nil {
		t.Fatal(err)
	}
	if err = errors.Join(png.Encode(f, img), f.Close()); err != nil {
		t.Fatal(err)
	}
	paths := map[string]string{videoID: blue, otherVideoID: red, imageID: logo, audioID: sound}
	before := map[string][32]byte{}
	for id, path := range paths {
		before[id] = digest(t, path)
	}
	resolve := func(_ context.Context, id string) (string, error) {
		if p, ok := paths[id]; ok {
			return p, nil
		}
		return "", errors.New("unknown fixture")
	}
	s, err := New(Config{Threads: 1, Timeout: 45 * time.Second, MaxOutputBytes: 4 << 20})
	if err != nil {
		t.Fatal(err)
	}
	ok, err := s.MultitrackCapabilities(ctx)
	if err != nil || !ok {
		t.Fatalf("capabilities: %v %v", ok, err)
	}
	d := mtDoc()
	out := filepath.Join(dir, "output.mp4")
	published := false
	report, err := s.RenderMultitrackWithOptions(ctx, d, resolve, out, MultitrackRenderOptions{BeforePublish: func(c context.Context) error {
		if _, e := os.Stat(out); !errors.Is(e, os.ErrNotExist) {
			t.Fatal("published before verification")
		}
		published = true
		return c.Err()
	}})
	if err != nil {
		t.Fatal(err)
	}
	v, ok := report.Output.Video()
	a, aok := report.Output.Audio()
	if !ok || !aok || !published || report.Version != 2 || v.FrameCount != 60 || v.FPS() != 30 || v.Width != 320 || v.Height != 180 ||
		report.Output.DurationSeconds != 2 || a.SampleRate != 48000 || a.Channels != 2 || report.Output.SizeBytes >= 4<<20 {
		t.Fatalf("invalid report: %+v", report)
	}
	rawFrames := fixtureCommand(t, ctx, ffprobe, "-v", "error", "-select_streams", "v:0", "-show_frames", "-show_entries", "frame=best_effort_timestamp_time", "-of", "json", out)
	var times struct {
		Frames []struct {
			PTS string `json:"best_effort_timestamp_time"`
		} `json:"frames"`
	}
	if err = json.Unmarshal(rawFrames, &times); err != nil || len(times.Frames) != 60 {
		t.Fatalf("timing: %v %d", err, len(times.Frames))
	}
	for i, f := range times.Frames {
		pts, e := strconv.ParseFloat(f.PTS, 64)
		if e != nil || math.Abs(pts-float64(i)/30) > .000002 {
			t.Fatalf("frame %d PTS %f", i, pts)
		}
	}
	// Read every decoded frame once: avoid per-point seek rounding.
	raw := fixtureCommand(t, ctx, ffmpeg, "-hide_banner", "-loglevel", "error", "-i", out, "-map", "0:v:0", "-threads", "1", "-pix_fmt", "rgb24", "-f", "rawvideo", "-")
	const frameBytes = 320 * 180 * 3
	if len(raw) != 60*frameBytes {
		t.Fatalf("decoded bytes %d", len(raw))
	}
	fr := func(n int) []byte { return raw[n*frameBytes : (n+1)*frameBytes] }
	for _, n := range []int{0, 14, 15, 21, 27, 33, 44, 45, 59} {
		ms := float64(n) * 1000 / 30
		opacity := 0.0
		for _, p := range EvaluateMultitrack(d, ms) {
			if p.LayerID == "red" {
				opacity = p.Opacity
			}
		}
		r, g, b := sample(fr(n), 320, 260, 90)
		t.Logf("frame %d opacity %.3f RGB %d %d %d", n, opacity, r, g, b)
		if math.Abs(float64(r)-255*opacity) > 35 || math.Abs(float64(b)-255*(1-opacity)) > 35 || g > 35 {
			t.Fatalf("crossfade mismatch at frame %d", n)
		}
	}
	for _, n := range []int{9, 18, 24, 39, 50} {
		ms := float64(n) * 1000 / 30
		for _, p := range EvaluateMultitrack(d, ms) {
			if p.LayerID != "logo" {
				continue
			}
			_, g, _ := sample(fr(n), 320, int(math.Round(p.X)), int(math.Round(p.Y)))
			if math.Abs(float64(g)-255*p.Opacity) > 45 {
				t.Fatalf("logo position/opacity frame %d green %d expected %.1f", n, g, 255*p.Opacity)
			}
		}
	}
	// At 800ms the logo is a 90°-rotated 48x24 rectangle centered
	// at x=100,y=40. Its long axis must be vertical.
	_, gVertical, _ := sample(fr(24), 320, 100, 58)
	_, gHorizontal, _ := sample(fr(24), 320, 118, 40)
	if gVertical < 130 || gHorizontal > 65 {
		t.Fatalf("rotation: vertical %d horizontal %d", gVertical, gHorizontal)
	}
	countWhite := func(n int) int {
		count := 0
		for y := 132; y < 168; y++ {
			for x := 70; x < 250; x++ {
				r, g, b := sample(fr(n), 320, x, y)
				if r > 190 && g > 190 && b > 190 {
					count++
				}
			}
		}
		return count
	}
	if countWhite(20) > 0 || countWhite(27) < 10 || countWhite(39) > 0 {
		t.Fatalf("text visibility %d %d %d", countWhite(20), countWhite(27), countWhite(39))
	}
	audio := fixtureCommand(t, ctx, ffmpeg, "-hide_banner", "-loglevel", "error", "-i", out, "-map", "0:a:0", "-ac", "1", "-ar", "48000", "-f", "f32le", "-")
	if len(audio) < int(1.95*48000)*4 {
		t.Fatal("short audio")
	}
	base := tone(audio, .2, .4, 440)
	middle := tone(audio, .95, 1.05, 880)
	quiet := tone(audio, .55, .65, 880)
	t.Logf("audio 440Hz %.4f; gain ramp 880Hz %.4f -> %.4f", base, quiet, middle)
	if base < .02 || tone(audio, .2, .4, 880) > .005 || tone(audio, 1.6, 1.8, 880) > .005 || middle < .08 || quiet > middle*.6 ||
		math.Abs(tone(audio, 1.6, 1.8, 440)-base) > .02 {
		t.Fatal("audio timing/gain differs")
	}
	for id, path := range paths {
		if digest(t, path) != before[id] {
			t.Fatalf("source %s modified", id)
		}
	}
	if _, err = s.RenderMultitrack(ctx, d, resolve, out); !errors.Is(err, os.ErrExist) {
		t.Fatalf("overwrite: %v", err)
	}
	t.Logf("V2 %dx%d 30fps 60 frames %.3fs %d B; overlapping video/image/text/audio verified", v.Width, v.Height, report.Output.DurationSeconds, report.Output.SizeBytes)
}

func TestMultitrackFFmpegSourceRangeStaticScaleAndAlpha(t *testing.T) {
	if os.Getenv("VOD_COMPOSITION_FFMPEG_TEST") != "1" {
		t.Skip("set VOD_COMPOSITION_FFMPEG_TEST=1")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	s, err := New(Config{Threads: 1, Timeout: 25 * time.Second, MaxOutputBytes: 2 << 20})
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	src := filepath.Join(dir, "two-ranges.mp4")
	logo := filepath.Join(dir, "alpha.png")
	fixtureCommand(t, ctx, s.ffmpeg, "-hide_banner", "-loglevel", "error", "-n",
		"-f", "lavfi", "-i", "color=red:s=160x90:r=50:d=1",
		"-f", "lavfi", "-i", "color=blue:s=160x90:r=50:d=1",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=1",
		"-f", "lavfi", "-i", "sine=frequency=880:sample_rate=48000:duration=1",
		"-filter_complex_threads", "1",
		"-filter_complex", "[0:v][1:v]concat=n=2:v=1:a=0[v];[2:a][3:a]concat=n=2:v=0:a=1[a]",
		"-map", "[v]", "-map", "[a]", "-c:v", "libx264", "-threads:v", "1", "-pix_fmt", "yuv420p",
		"-c:a", "aac", "-threads:a", "1", "-fs", "2097152", src)
	img := image.NewNRGBA(image.Rect(0, 0, 24, 12))
	for y := 0; y < 12; y++ {
		for x := 0; x < 24; x++ {
			// Left half opaque green; right half transparent. A positive
			// quarter-turn must place the opaque half above the anchor.
			a := uint8(0)
			if x < 12 {
				a = 255
			}
			img.SetNRGBA(x, y, color.NRGBA{G: 255, A: a})
		}
	}
	f, err := os.Create(logo)
	if err != nil {
		t.Fatal(err)
	}
	if err = errors.Join(png.Encode(f, img), f.Close()); err != nil {
		t.Fatal(err)
	}
	d := MultitrackDocument{Version: 2, Canvas: Canvas{Width: 160, Height: 90}, FPS: 25, DurationMS: 800, Background: "#112233",
		Tracks: []MultitrackTrack{
			{ID: "video", Kind: "video", Layers: []MultitrackLayer{{ID: "cut", AssetID: videoID, StartMS: 200, DurationMS: 400, SourceStartMS: 1120, Width: 160, Height: 90}}},
			{ID: "image", Kind: "image", Layers: []MultitrackLayer{{ID: "scaled", AssetID: imageID, StartMS: 200, DurationMS: 400, Width: 48, Height: 24, Scale: mtPtr(.5), Rotation: mtPtr(90), Y: mtPtr(40),
				Keyframes: MultitrackKeyframes{Y: []MultitrackKeyframe{{TimeMS: 400, Value: 60}}}}}},
		}}
	paths := map[string]string{videoID: src, imageID: logo}
	resolve := func(_ context.Context, id string) (string, error) {
		if p, ok := paths[id]; ok {
			return p, nil
		}
		return "", errors.New("unknown source")
	}
	before := digest(t, src)
	out := filepath.Join(dir, "cut.mp4")
	rep, err := s.RenderMultitrack(ctx, d, resolve, out)
	if err != nil {
		t.Fatal(err)
	}
	v, _ := rep.Output.Video()
	if v.FrameCount != 20 || v.FPS() != 25 || rep.Output.DurationSeconds != .8 {
		t.Fatalf("wrong duration/frame count: %+v", rep)
	}
	raw := fixtureCommand(t, ctx, s.ffmpeg, "-hide_banner", "-loglevel", "error", "-i", out, "-map", "0:v:0", "-threads", "1", "-pix_fmt", "rgb24", "-f", "rawvideo", "-")
	const n = 160 * 90 * 3
	if len(raw) != 20*n {
		t.Fatal("wrong decoded frames")
	}
	fr := func(i int) []byte { return raw[i*n : (i+1)*n] }
	for _, i := range []int{0, 4, 15, 19} {
		r, g, b := sample(fr(i), 160, 20, 20)
		if math.Abs(float64(r)-17) > 10 || math.Abs(float64(g)-34) > 10 || math.Abs(float64(b)-51) > 10 {
			t.Fatalf("wrong gap color at %d: %d %d %d", i, r, g, b)
		}
	}
	r, g, b := sample(fr(10), 160, 20, 20)
	if r > 30 || g > 30 || b < 180 {
		t.Fatalf("source seek selected wrong color: %d %d %d", r, g, b)
	}
	// t=400ms -> layer time 200ms -> Y=50; scaled box 24x12,
	// clockwise quarter-turn makes the green half above the anchor.
	r, g, b = sample(fr(10), 160, 80, 43)
	if r > 45 || g < 175 || b > 70 {
		t.Fatalf("scaled/rotated opaque half: %d %d %d", r, g, b)
	}
	r, g, b = sample(fr(10), 160, 80, 57)
	if r > 35 || g > 40 || b < 175 {
		t.Fatalf("transparent half obscures source: %d %d %d", r, g, b)
	}
	r, g, b = sample(fr(10), 160, 80, 33)
	if r > 35 || g > 40 || b < 175 {
		t.Fatalf("static scale ignored: %d %d %d", r, g, b)
	}
	audio := fixtureCommand(t, ctx, s.ffmpeg, "-hide_banner", "-loglevel", "error", "-i", out, "-map", "0:a:0", "-ac", "1", "-ar", "48000", "-f", "f32le", "-")
	if len(audio) < int(.78*48000)*4 || tone(audio, .25, .5, 880) < .08 || tone(audio, .25, .5, 440) > .005 ||
		tone(audio, .05, .15, 880) > .005 || tone(audio, .65, .75, 880) > .005 {
		t.Fatal("selected audio source range or silence placement wrong")
	}
	if digest(t, src) != before {
		t.Fatal("source changed")
	}
	t.Log("non-keyframe seek selects blue/880Hz segment; static scale, clockwise rotation, animated Y, alpha and background gaps verified")
}

func TestMultitrackFFmpegPublicationBounds(t *testing.T) {
	if os.Getenv("VOD_COMPOSITION_FFMPEG_TEST") != "1" {
		t.Skip("set VOD_COMPOSITION_FFMPEG_TEST=1")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	dir := t.TempDir()
	d := MultitrackDocument{Version: 2, Canvas: Canvas{Width: 160, Height: 90}, FPS: 25, DurationMS: 400,
		Tracks: []MultitrackTrack{{ID: "text", Kind: "text", Layers: []MultitrackLayer{{ID: "t", Text: "literal; [%{x}]", Color: "#FFFFFF", FontSize: 16, StartMS: 0, DurationMS: 400, Width: 160, Height: 80}}}}}
	s, err := New(Config{Threads: 1, Timeout: 15 * time.Second, MaxOutputBytes: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	denied := errors.New("lease/source fence denied")
	out := filepath.Join(dir, "denied.mp4")
	if _, err = s.RenderMultitrackWithOptions(ctx, d, nil, out, MultitrackRenderOptions{BeforePublish: func(context.Context) error { return denied }}); !errors.Is(err, denied) {
		t.Fatalf("publication fence: %v", err)
	}
	assertMultitrackAbsent(t, dir, out)
	canceled, stop := context.WithCancel(ctx)
	stop()
	if _, err = s.RenderMultitrack(canceled, d, nil, out); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel: %v", err)
	}
	assertMultitrackAbsent(t, dir, out)
	limited, err := New(Config{Threads: 1, Timeout: 15 * time.Second, MaxOutputBytes: 1024})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = limited.RenderMultitrack(ctx, d, nil, out); err == nil {
		t.Fatal("byte cap accepted output")
	}
	assertMultitrackAbsent(t, dir, out)
	// Real ASS hook is bounded and passed only as a generated local filename.
	ass := `[Script Info]
ScriptType: v4.00+
PlayResX: 160
PlayResY: 90
[V4+ Styles]
Format: Name, Fontname, Fontsize, PrimaryColour, SecondaryColour, OutlineColour, BackColour, Bold, Italic, Underline, StrikeOut, ScaleX, ScaleY, Spacing, Angle, BorderStyle, Outline, Shadow, Alignment, MarginL, MarginR, MarginV, Encoding
Style: Default,Arial,16,&H0000FF00,&H00000000,&H00000000,&H00000000,0,0,0,0,100,100,0,0,1,0,0,2,4,4,4,1
[Events]
Format: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text
Dialogue: 0,0:00:00.00,0:00:00.40,Default,,0,0,0,,CHAT
`
	out = filepath.Join(dir, "ass.mp4")
	report, err := s.RenderMultitrackWithOptions(ctx, d, nil, out, MultitrackRenderOptions{WriteASS: func(_ context.Context, w io.Writer) error { _, err := io.WriteString(w, ass); return err }})
	if err != nil {
		t.Fatal(err)
	}
	raw := frame(t, ctx, s.ffmpeg, out, "0.120", 160, 90)
	green := 0
	for y := 60; y < 90; y++ {
		for x := 0; x < 160; x++ {
			r, g, b := sample(raw, 160, x, y)
			if g > 140 && r < 80 && b < 80 {
				green++
			}
		}
	}
	if green < 10 {
		t.Fatalf("ASS chat pixels not present: %d", green)
	}
	if _, ok := report.Output.Audio(); ok {
		t.Fatal("silent composition unexpectedly has audio")
	}
}

func assertMultitrackAbsent(t *testing.T, dir, out string) {
	t.Helper()
	if _, err := os.Stat(out); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("failed job published output: %v", err)
	}
	matches, err := filepath.Glob(filepath.Join(dir, ".vod-multitrack-*"))
	if err != nil || len(matches) != 0 {
		t.Fatalf("staging leaked: %v %v", matches, err)
	}
}

func TestMultitrackGraphDataIsolation(t *testing.T) {
	d := mtDoc()
	layers := []multitrackPreparedLayer{}
	for _, track := range d.Tracks {
		for _, l := range track.Layers {
			p := multitrackPreparedLayer{kind: track.Kind, layer: l}
			p.asset.path = "path [in] ; % secret"
			p.asset.format = "png"
			layers = append(layers, p)
		}
	}
	args, graph, _, err := multitrackGraph(t.TempDir(), d, layers, false)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(graph, "path [in]") || strings.Contains(graph, "%{literal}") || !strings.Contains(graph, "expansion=none") {
		t.Fatalf("unsafe graph %s", graph)
	}
	if !strings.Contains(strings.Join(args, " "), "path [in] ; % secret") {
		t.Fatal(fmt.Sprint(args))
	}
}
