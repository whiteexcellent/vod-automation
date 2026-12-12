package composition

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestMultitrackLongRangePlanning(t *testing.T) {
	d := MultitrackDocument{Version: MultitrackLongVersion, FPS: 30,
		Canvas: Canvas{Width: 160, Height: 90}, DurationMS: MaxMultitrackLongDurationMS}
	track := MultitrackTrack{ID: "video", Kind: "video"}
	for i := 0; i < 24; i++ {
		track.Layers = append(track.Layers, MultitrackLayer{
			ID: fmt.Sprintf("clip-%d", i), AssetID: fmt.Sprintf("%032x", i+1),
			Width: 160, Height: 90, StartMS: int64(i) * 1800000, DurationMS: 1800000,
			SourceStartMS: 1000, FadeInMS: 2000,
		})
	}
	d.Tracks = []MultitrackTrack{track}
	if err := d.Validate(); err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	if decoded, err := DecodeMultitrack(bytes.NewReader(b)); err != nil || len(decoded.References()) != 24 {
		t.Fatalf("V3 decode: %v", err)
	}
	start := int64(6)*1800000 - 1000
	p, err := PlanMultitrackRange(d, start, start+3000)
	if err != nil || len(p.Layers) != 2 || len(p.References) != 2 {
		t.Fatalf("plan %+v %v", p, err)
	}
	if p.Layers[0].LocalStartMS != 1799000 || p.Layers[0].SourceStartMS != 1800000 || p.Layers[0].EndMS != start+1000 ||
		p.Layers[1].StartMS != start+1000 || p.Layers[1].LocalStartMS != 0 || p.Layers[1].SourceStartMS != 1000 {
		t.Fatalf("source mapping %+v", p.Layers)
	}
	chunks, err := PlanMultitrackChunks(d, 0, d.DurationMS, MaxMultitrackRangeMS)
	if err != nil || len(chunks) != 72 {
		t.Fatalf("chunks %d %v", len(chunks), err)
	}
	for i, c := range chunks {
		if c.StartMS != int64(i)*600000 || c.EndMS-c.StartMS != 600000 || len(c.Layers) != 1 {
			t.Fatal(c)
		}
	}
	for _, bounds := range [][2]int64{{-1, 100}, {100, 100}, {0, 101}, {0, 600100}, {d.DurationMS - 100, d.DurationMS + 100}} {
		if _, err := PlanMultitrackRange(d, bounds[0], bounds[1]); !errors.Is(err, ErrInvalid) {
			t.Fatalf("accepted %+v: %v", bounds, err)
		}
	}
	// Nonconcurrent layers may still exceed a single window's decoder
	// union. The chunk planner splits at the real layer boundary.
	for i := range d.Tracks[0].Layers {
		d.Tracks[0].Layers[i].StartMS = int64(i) * 1000
		d.Tracks[0].Layers[i].DurationMS = 1000
		d.Tracks[0].Layers[i].FadeInMS = 0
	}
	if err := d.Validate(); err != nil {
		t.Fatal(err)
	}
	if _, err := PlanMultitrackRange(d, 0, 24000); !errors.Is(err, ErrInvalid) {
		t.Fatal("accepted unbounded decoder union", err)
	}
	chunks, err = PlanMultitrackChunks(d, 0, 24000, 30000)
	if err != nil || len(chunks) != 4 {
		t.Fatalf("budget split %d %v", len(chunks), err)
	}
	for i, c := range chunks {
		if c.StartMS != int64(i)*6000 || c.EndMS-c.StartMS != 6000 || len(c.Layers) != 6 {
			t.Fatal(c)
		}
	}
	p, err = PlanMultitrackRange(d, 24000, 25000)
	if err != nil || len(p.Layers) != 0 || len(p.References) != 0 {
		t.Fatalf("gap: %+v %v", p, err)
	}
	for i := range d.Tracks[0].Layers[:7] {
		d.Tracks[0].Layers[i].StartMS = 0
	}
	if !errors.Is(d.Validate(), ErrInvalid) {
		t.Fatal("accepted excessive simultaneous decoders")
	}
	d.Version = MultitrackVersion
	if !errors.Is(d.Validate(), ErrInvalid) {
		t.Fatal("changed V2 limits")
	}
}

func TestMultitrackRangeFFmpegPhase(t *testing.T) {
	if os.Getenv("VOD_COMPOSITION_FFMPEG_TEST") != "1" {
		t.Skip("set VOD_COMPOSITION_FFMPEG_TEST=1")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	s, err := New(Config{Threads: 1, Timeout: 40 * time.Second, MaxOutputBytes: 4 << 20})
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	src := filepath.Join(dir, "moving.mp4")
	fixtureCommand(t, ctx, s.ffmpeg, "-hide_banner", "-loglevel", "error", "-n",
		"-f", "lavfi", "-i", "testsrc2=s=160x90:r=60:d=6",
		"-f", "lavfi", "-i", "sine=frequency=431:sample_rate=48000:duration=6",
		"-c:v", "libx264", "-threads:v", "1", "-pix_fmt", "yuv420p", "-g", "120",
		"-c:a", "aac", "-threads:a", "1", "-fs", "2097152", src)
	original := MultitrackDocument{Version: MultitrackLongVersion, FPS: 30, Canvas: Canvas{Width: 160, Height: 90}, DurationMS: 2400,
		Tracks: []MultitrackTrack{{ID: "video", Kind: "video", Layers: []MultitrackLayer{{
			ID: "moving", AssetID: videoID, StartMS: 0, DurationMS: 2400, SourceStartMS: 1700, Width: 120, Height: 64,
			FadeInMS: 1000, FadeOutMS: 800,
			Keyframes: MultitrackKeyframes{
				X:        []MultitrackKeyframe{{TimeMS: 2400, Value: 120}},
				Scale:    []MultitrackKeyframe{{TimeMS: 0, Value: .8}, {TimeMS: 1200, Value: 1.25}, {TimeMS: 2400, Value: .6}},
				Rotation: []MultitrackKeyframe{{TimeMS: 2400, Value: 40}},
				Opacity:  []MultitrackKeyframe{{TimeMS: 2400, Value: .7}},
				Gain:     []MultitrackKeyframe{{TimeMS: 2400, Value: .5}},
			},
		}}}}}
	resolved := 0
	resolve := func(_ context.Context, id string) (string, error) {
		resolved++
		if id != videoID {
			return "", errors.New("inactive asset resolved")
		}
		return src, nil
	}
	full := filepath.Join(dir, "full.mp4")
	if _, err = s.RenderMultitrackRangeWithOptions(ctx, original, 0, 2400, resolve, full, MultitrackRenderOptions{}); err != nil {
		t.Fatal("reference full range", err)
	}
	late := int64(4 * 60 * 60 * 1000)
	d := original
	d.DurationMS = MaxMultitrackLongDurationMS
	d.Tracks[0].Layers[0].StartMS = late
	d.Tracks[0].Layers = append(d.Tracks[0].Layers, MultitrackLayer{ID: "inactive", AssetID: otherVideoID,
		StartMS: 100, DurationMS: 1000, Width: 160, Height: 90})
	part := filepath.Join(dir, "part.mp4")
	report, err := s.RenderMultitrackRangeWithOptions(ctx, d, late+800, late+1800, resolve, part, MultitrackRenderOptions{})
	if err != nil {
		t.Fatal("late preview", err)
	}
	v, ok := report.Output.Video()
	if !ok || report.Version != MultitrackLongVersion || v.FrameCount != 30 || report.ExpectedDurationMS != 1000 || resolved != 2 || len(report.Inputs) != 1 {
		t.Fatalf("range report %+v, resolves %d", report, resolved)
	}
	readVideo := func(path string) []byte {
		return fixtureCommand(t, ctx, s.ffmpeg, "-hide_banner", "-loglevel", "error", "-i", path,
			"-map", "0:v:0", "-threads", "1", "-pix_fmt", "rgb24", "-f", "rawvideo", "-")
	}
	a, b := readVideo(full), readVideo(part)
	frameSize := 160 * 90 * 3
	if len(a) != 72*frameSize || len(b) != 30*frameSize {
		t.Fatalf("decoded size %d %d", len(a), len(b))
	}
	maxMAE := 0.
	for i := 0; i < 30; i++ {
		sum := 0.
		for j := 0; j < frameSize; j++ {
			sum += math.Abs(float64(a[(i+24)*frameSize+j]) - float64(b[i*frameSize+j]))
		}
		mae := sum / float64(frameSize)
		maxMAE = max(maxMAE, mae)
		if mae > 7 {
			t.Fatalf("source/effect phase differs frame %d: MAE %.2f", i, mae)
		}
	}
	readAudio := func(path string) []byte {
		return fixtureCommand(t, ctx, s.ffmpeg, "-hide_banner", "-loglevel", "error", "-i", path,
			"-map", "0:a:0", "-ac", "1", "-ar", "48000", "-f", "f32le", "-")
	}
	aa, bb := readAudio(full), readAudio(part)
	if len(aa) < 86400*4 || len(bb) < 48000*4 {
		t.Fatalf("decoded audio sizes %d %d", len(aa), len(bb))
	}
	var dot, energyA, energyB float64
	for i := 4800; i < 43200; i++ {
		x := float64(math.Float32frombits(binary.LittleEndian.Uint32(aa[(38400+i)*4:])))
		y := float64(math.Float32frombits(binary.LittleEndian.Uint32(bb[i*4:])))
		dot += x * y
		energyA += x * x
		energyB += y * y
	}
	corr := dot / math.Sqrt(energyA*energyB)
	if math.IsNaN(corr) || corr < .98 || energyB/energyA < .9 || energyB/energyA > 1.1 {
		t.Fatalf("audio clock/gain mismatch: corr %.5f, ratio %.5f", corr, energyB/energyA)
	}
	t.Logf("late timeline 4h+800ms: 30 decoded frames, max MAE %.3f; audio correlation %.5f, energy ratio %.5f", maxMAE, corr, energyB/energyA)
	gap := filepath.Join(dir, "gap.mp4")
	report, err = s.RenderMultitrackRangeWithOptions(ctx, d, late+3000, late+4000, nil, gap, MultitrackRenderOptions{})
	if err != nil || len(report.Inputs) != 0 {
		t.Fatalf("gap render %v %+v", err, report)
	}
	if _, ok := report.Output.Audio(); ok {
		t.Fatal("unexpected gap audio")
	}
}

func TestMultitrackRangeFFmpegLateSource(t *testing.T) {
	if os.Getenv("VOD_COMPOSITION_FFMPEG_TEST") != "1" {
		t.Skip("set VOD_COMPOSITION_FFMPEG_TEST=1")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	s, err := New(Config{Threads: 1, Timeout: 30 * time.Second, MaxOutputBytes: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	src := filepath.Join(dir, "620s.mp4")
	created := time.Now()
	fixtureCommand(t, ctx, s.ffmpeg, "-hide_banner", "-loglevel", "error", "-n", "-f", "lavfi", "-i", "color=red:s=64x64:r=30:d=620",
		"-vf", "drawbox=x=0:y=0:w=iw:h=ih:color=blue:t=fill:enable='gte(t,612)'",
		"-c:v", "libx264", "-preset", "ultrafast", "-threads:v", "1", "-g", "60", "-keyint_min", "60", "-sc_threshold", "0",
		"-pix_fmt", "yuv420p", "-an", "-fs", "4194304", src)
	info, err := s.media.Probe(ctx, src)
	if err != nil || math.Abs(info.DurationSeconds-620) > .002 {
		t.Fatalf("source: %+v %v", info, err)
	}
	before := digest(t, src)
	t.Logf("source %.3fs, %d bytes, SHA256 %x; generation/probe %.3fs", info.DurationSeconds, info.SizeBytes, before, time.Since(created).Seconds())
	const late = int64(5 * 60 * 60 * 1000)
	d := MultitrackDocument{Version: MultitrackLongVersion, FPS: 30, Canvas: Canvas{Width: 64, Height: 64}, DurationMS: MaxMultitrackLongDurationMS,
		Tracks: []MultitrackTrack{{ID: "video", Kind: "video", Layers: []MultitrackLayer{{ID: "long", AssetID: videoID,
			StartMS: late, DurationMS: 20000, SourceStartMS: 600000, Width: 64, Height: 64}}}}}
	out := filepath.Join(dir, "late.mp4")
	renderStart := time.Now()
	report, err := s.RenderMultitrackRangeWithOptions(ctx, d, late+11500, late+13500,
		func(_ context.Context, id string) (string, error) {
			if id != videoID {
				return "", errors.New("unexpected source")
			}
			return src, nil
		},
		out, MultitrackRenderOptions{})
	if err != nil {
		t.Fatal(err)
	}
	renderElapsed := time.Since(renderStart)
	raw := fixtureCommand(t, ctx, s.ffmpeg, "-hide_banner", "-loglevel", "error", "-i", out, "-map", "0:v:0", "-threads", "1", "-pix_fmt", "rgb24", "-f", "rawvideo", "-")
	const frameSize = 64 * 64 * 3
	if len(raw) != 60*frameSize {
		t.Fatalf("decoded frame count %d", len(raw)/frameSize)
	}
	for i := 0; i < 60; i++ {
		r, g, b := sample(raw[i*frameSize:(i+1)*frameSize], 64, 32, 32)
		if i < 15 && (r < 220 || g > 30 || b > 30) || i >= 15 && (b < 220 || g > 30 || r > 30) {
			t.Fatalf("source phase frame %d RGB %d,%d,%d", i, r, g, b)
		}
	}
	if digest(t, src) != before {
		t.Fatal("source modified")
	}
	t.Logf("source 611.500-613.500s at timeline 5h+11.5s: 60 decoded frames, exact color transition at frame 15; output %d bytes, render %.3fs", report.Output.SizeBytes, renderElapsed.Seconds())
}

func TestMultitrackRangeFFmpegRejectsVariableTimestamp(t *testing.T) {
	if os.Getenv("VOD_COMPOSITION_FFMPEG_TEST") != "1" {
		t.Skip("set VOD_COMPOSITION_FFMPEG_TEST=1")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	s, err := New(Config{Threads: 1, Timeout: 25 * time.Second, MaxOutputBytes: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	src := filepath.Join(dir, "irregular.mp4")
	// One decoded frame is late by 10ms while total frame count and duration
	// remain identical to CFR. Average FPS metadata is insufficient proof.
	fixtureCommand(t, ctx, s.ffmpeg, "-hide_banner", "-loglevel", "error", "-n", "-f", "lavfi", "-i", "testsrc2=s=64x64:r=30:d=2",
		"-vf", "settb=expr=1/30000,setpts='N*1000+if(eq(N,15),300,0)'", "-fps_mode", "passthrough",
		"-enc_time_base", "1/30000", "-video_track_timescale", "30000", "-c:v", "libx264", "-threads:v", "1", "-bf", "0", "-pix_fmt", "yuv420p", "-an", src)
	info, err := s.media.Probe(ctx, src)
	if err != nil {
		t.Fatal(err)
	}
	v, ok := info.Video()
	if !ok || math.Abs(v.FPS()-30) > .001 {
		t.Fatalf("fixture does not hide irregularity in CFR average: %+v", v)
	}
	d := MultitrackDocument{Version: MultitrackLongVersion, FPS: 30, Canvas: Canvas{Width: 64, Height: 64}, DurationMS: 2000,
		Tracks: []MultitrackTrack{{ID: "video", Kind: "video", Layers: []MultitrackLayer{{ID: "bad", AssetID: videoID,
			DurationMS: 2000, Width: 64, Height: 64}}}}}
	out := filepath.Join(dir, "rejected.mp4")
	_, err = s.RenderMultitrackRangeWithOptions(ctx, d, 0, 1000, func(context.Context, string) (string, error) { return src, nil }, out, MultitrackRenderOptions{})
	if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "seek phase") {
		t.Fatalf("variable timestamp not rejected by decoded audit: %v", err)
	}
	if _, err = os.Stat(out); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unverified output was published: %v", err)
	}
	t.Logf("30fps average with actual delayed source frame failed decoded phase audit; no published output")
}

func TestMultitrackRangeFFmpegAnimatedScale(t *testing.T) {
	if os.Getenv("VOD_COMPOSITION_FFMPEG_TEST") != "1" {
		t.Skip("set VOD_COMPOSITION_FFMPEG_TEST=1")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	s, err := New(Config{Threads: 1, Timeout: 25 * time.Second, MaxOutputBytes: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	src := filepath.Join(dir, "green.png")
	img := image.NewNRGBA(image.Rect(0, 0, 20, 16))
	for y := 0; y < 16; y++ {
		for x := 0; x < 20; x++ {
			img.SetNRGBA(x, y, color.NRGBA{G: 255, A: 255})
		}
	}
	f, err := os.Create(src)
	if err != nil {
		t.Fatal(err)
	}
	if err = errors.Join(png.Encode(f, img), f.Close()); err != nil {
		t.Fatal(err)
	}
	d := MultitrackDocument{Version: MultitrackLongVersion, FPS: 30, Canvas: Canvas{Width: 64, Height: 64}, DurationMS: 2000,
		Tracks: []MultitrackTrack{{ID: "image", Kind: "image", Layers: []MultitrackLayer{{ID: "scaled", AssetID: imageID,
			DurationMS: 2000, Width: 20, Height: 16, Keyframes: MultitrackKeyframes{Scale: []MultitrackKeyframe{
				{TimeMS: 0, Value: .5}, {TimeMS: 1000, Value: 2}, {TimeMS: 2000, Value: .5},
			}}}}}}}
	if err = d.Validate(); err != nil {
		t.Fatal(err)
	}
	legacy := d
	legacy.Version = MultitrackVersion
	if !errors.Is(legacy.Validate(), ErrInvalid) {
		t.Fatal("V2 accepted animated scale")
	}
	out := filepath.Join(dir, "scale.mp4")
	_, err = s.RenderMultitrackRangeWithOptions(ctx, d, 400, 1600, func(context.Context, string) (string, error) { return src, nil }, out, MultitrackRenderOptions{})
	if err != nil {
		t.Fatal(err)
	}
	raw := fixtureCommand(t, ctx, s.ffmpeg, "-hide_banner", "-loglevel", "error", "-i", out, "-map", "0:v:0", "-threads", "1", "-pix_fmt", "rgb24", "-f", "rawvideo", "-")
	const frameSize = 64 * 64 * 3
	if len(raw) != 36*frameSize {
		t.Fatalf("decoded frame count %d", len(raw)/frameSize)
	}
	for _, i := range []int{0, 6, 12, 18, 24, 30, 35} {
		frame := raw[i*frameSize : (i+1)*frameSize]
		expected := EvaluateMultitrack(d, 400+float64(i)*1000/30)[0]
		w, h := multitrackEven(20*expected.Scale), multitrackEven(16*expected.Scale)
		var left, right, top, bottom = 64, -1, 64, -1
		for y := 0; y < 64; y++ {
			for x := 0; x < 64; x++ {
				_, g, _ := sample(frame, 64, x, y)
				if g > 150 {
					left = min(left, x)
					right = max(right, x)
					top = min(top, y)
					bottom = max(bottom, y)
				}
			}
		}
		if absInt(right-left+1-w) > 2 || absInt(bottom-top+1-h) > 2 || absInt(left+right-63) > 2 || absInt(top+bottom-63) > 2 {
			t.Fatalf("frame %d scale %.3f expected %dx%d centered, got [%d,%d] x [%d,%d]", i, expected.Scale, w, h, left, right, top, bottom)
		}
		t.Logf("frame %d scale %.3f expected %dx%d got %dx%d", i, expected.Scale, w, h, right-left+1, bottom-top+1)
	}
}

func TestMultitrackRangeFFmpegAudioWindowPlacement(t *testing.T) {
	if os.Getenv("VOD_COMPOSITION_FFMPEG_TEST") != "1" {
		t.Skip("set VOD_COMPOSITION_FFMPEG_TEST=1")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	s, err := New(Config{Threads: 1, Timeout: 25 * time.Second, MaxOutputBytes: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	src := filepath.Join(dir, "tone.wav")
	fixtureCommand(t, ctx, s.ffmpeg, "-hide_banner", "-loglevel", "error", "-n",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=2",
		"-f", "lavfi", "-i", "sine=frequency=880:sample_rate=48000:duration=2",
		"-filter_complex", "[0:a][1:a]concat=n=2:v=0:a=1[a]", "-map", "[a]", "-c:a", "pcm_s16le", src)
	const late = int64(8 * 60 * 60 * 1000)
	d := MultitrackDocument{Version: MultitrackLongVersion, FPS: 30, Canvas: Canvas{Width: 64, Height: 64}, DurationMS: MaxMultitrackLongDurationMS,
		Tracks: []MultitrackTrack{
			{ID: "outside", Kind: "text", Layers: []MultitrackLayer{{ID: "title", Text: "Outside", Color: "#FFFFFF", FontSize: 10, Width: 64, Height: 20, DurationMS: 1000}}},
			{ID: "audio", Kind: "audio", Layers: []MultitrackLayer{{ID: "tone", AssetID: audioID, StartMS: late + 200, DurationMS: 800, SourceStartMS: 1700}}},
		}}
	out := filepath.Join(dir, "audio.mp4")
	report, err := s.RenderMultitrackRangeWithOptions(ctx, d, late, late+1200, func(_ context.Context, id string) (string, error) {
		if id != audioID {
			return "", errors.New("inactive source resolved")
		}
		return src, nil
	}, out, MultitrackRenderOptions{})
	if err != nil {
		t.Fatal(err)
	}
	a, ok := report.Output.Audio()
	if !ok || a.SampleRate != 48000 || len(report.Inputs) != 1 {
		t.Fatalf("audio range report %+v", report)
	}
	pcm := fixtureCommand(t, ctx, s.ffmpeg, "-hide_banner", "-loglevel", "error", "-i", out, "-map", "0:a:0", "-ac", "1", "-ar", "48000", "-f", "f32le", "-")
	early, first, wrongFirst, second, wrongSecond, lateQuiet := tone(pcm, .04, .14, 440), tone(pcm, .30, .42, 440), tone(pcm, .30, .42, 880), tone(pcm, .60, .80, 880), tone(pcm, .60, .80, 440), tone(pcm, 1.06, 1.16, 880)
	if early > .005 || lateQuiet > .005 || first < .06 || second < .06 || wrongFirst > .01 || wrongSecond > .01 {
		t.Fatalf("source clock/audio placement: silence %.5f, first %.5f/%.5f, second %.5f/%.5f, silence %.5f", early, first, wrongFirst, second, wrongSecond, lateQuiet)
	}
	t.Logf("8h range audio-only source: leading/trailing silence %.5f/%.5f, selected source transitions from 440Hz %.5f to 880Hz %.5f at expected window position", early, lateQuiet, first, second)
}

func absInt(n int) int {
	if n < 0 {
		return -n
	}
	return n
}
