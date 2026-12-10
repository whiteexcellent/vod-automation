package composition

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const videoID = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
const imageID = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
const audioID = "cccccccccccccccccccccccccccccccc"

func intPointer(n int) *int { return &n }
func sampleDoc() Document {
	return Document{Version: 1, Clip: Clip{AssetID: videoID, StartMS: 250, EndMS: 2250}, Canvas: &Canvas{Width: 400, Height: 240},
		Layers: []Layer{
			{Kind: "image", AssetID: imageID, StartMS: 500, EndMS: 1500, X: 10, Y: 10, Width: 32, Height: 32},
			{Kind: "text", Text: "TEST %{unknown} : ' ; [in] \\\\ {x}", Color: "#FFFFFF", FontSize: 18, StartMS: 500, EndMS: 1500, X: 90, Y: 50},
		},
		OriginalVolumePermille: intPointer(500),
		Soundtrack:             &Soundtrack{AssetID: audioID, SourceStartMS: 250, StartMS: 500, EndMS: 1500, VolumePermille: 500},
		FadeInMS:               200, FadeOutMS: 200}
}

func TestValidateAndDecode(t *testing.T) {
	d := sampleDoc()
	if err := d.Validate(); err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = Decode(bytes.NewReader(b)); err != nil {
		t.Fatal(err)
	}
	for name, mutate := range map[string]func(*Document){
		"version":         func(d *Document) { d.Version = 2 },
		"path":            func(d *Document) { d.Clip.AssetID = "../video.mp4" },
		"url":             func(d *Document) { d.Clip.AssetID = "https://example.test/x" },
		"negative":        func(d *Document) { d.Clip.StartMS = -1 },
		"huge":            func(d *Document) { d.Clip.EndMS = MaxDurationMS + 1 },
		"too short":       func(d *Document) { d.Clip.EndMS = d.Clip.StartMS + 99 },
		"odd canvas":      func(d *Document) { d.Canvas.Width = 401 },
		"too many":        func(d *Document) { d.Layers = make([]Layer, MaxLayers+1) },
		"overlap fades":   func(d *Document) { d.FadeInMS = 1500; d.FadeOutMS = 1000 },
		"gain sum":        func(d *Document) { d.Soundtrack.VolumePermille = 501 },
		"layer end":       func(d *Document) { d.Layers[0].EndMS = 2001 },
		"image bounds":    func(d *Document) { d.Layers[0].X = 390 },
		"image injection": func(d *Document) { d.Layers[0].AssetID = "file:logo.png" },
		"color injection": func(d *Document) { d.Layers[1].Color = "#FFFFFF;movie=x" },
		"control char":    func(d *Document) { d.Layers[1].Text = "hello\x00world" },
		"extra field":     func(d *Document) { d.Layers[1].Width = 10 },
		"invalid UTF8":    func(d *Document) { d.Layers[1].Text = string([]byte{0xff}) },
		"huge text":       func(d *Document) { d.Layers[1].Text = strings.Repeat("x", 513) },
		"unknown kind":    func(d *Document) { d.Layers[0].Kind = "filter" },
	} {
		t.Run(name, func(t *testing.T) {
			d := sampleDoc()
			mutate(&d)
			if !errors.Is(d.Validate(), ErrInvalid) {
				t.Fatalf("accepted invalid doc: %#v", d)
			}
		})
	}
	for _, raw := range []string{
		strings.Replace(string(b), `"version":1`, `"version":1,"filter":"movie=evil"`, 1),
		string(b) + "{}",
		strings.Repeat(" ", maxJSON+1),
	} {
		if _, err := Decode(strings.NewReader(raw)); !errors.Is(err, ErrInvalid) {
			t.Fatalf("accepted malformed JSON: %v", err)
		}
	}
}

func TestGeneratedGraphKeepsTextAndPathsOut(t *testing.T) {
	d := sampleDoc()
	work := t.TempDir()
	p := prepared{doc: d, width: 400, height: 240, images: map[string]resolvedAsset{imageID: {path: "opaque-logo-path", format: "png"}}, clips: []preparedClip{{clip: d.Clip, hasAudio: true}}}
	p.clips[0].video.path = "opaque-video-path"
	p.clips[0].videoStream.Width, p.clips[0].videoStream.Height = 320, 180
	p.soundtrack = &resolvedAsset{path: "opaque-audio-path"}
	p.hasAudio = true
	args, graph, hasAudio, err := p.graph(work, 2)
	if err != nil {
		t.Fatal(err)
	}
	if !hasAudio || !strings.Contains(graph, "expansion=none") || !strings.Contains(graph, "textfile=text01.txt") || !strings.Contains(graph, "normalize=0") || !strings.Contains(graph, "adelay=500:all=1") {
		t.Fatalf("unexpected graph: %s", graph)
	}
	if strings.Contains(graph, d.Layers[1].Text) || strings.Contains(graph, "opaque-") || strings.Contains(graph, "%{") {
		t.Fatalf("user text or resolver path entered graph: %s", graph)
	}
	data, err := os.ReadFile(filepath.Join(work, "text01.txt"))
	if err != nil || string(data) != d.Layers[1].Text {
		t.Fatalf("literal text: %q %v", data, err)
	}
	for _, path := range []string{"opaque-video-path", "opaque-logo-path", "opaque-audio-path"} {
		count := 0
		for _, arg := range args {
			if arg == path {
				count++
			}
		}
		if count != 1 {
			t.Fatalf("path not passed exactly once as argument: %s", path)
		}
	}
}

func TestNoOverwriteAndLocalPaths(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "out.mp4")
	temp := filepath.Join(dir, "staged.mp4")
	if err := os.WriteFile(target, []byte("existing"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(temp, []byte("new"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := targetPath(target); !errors.Is(err, os.ErrExist) {
		t.Fatalf("target: %v", err)
	}
	if err := publish(temp, target); err == nil {
		t.Fatal("overwrote target")
	}
	if b, _ := os.ReadFile(target); string(b) != "existing" {
		t.Fatal("target changed")
	}
	if b, _ := os.ReadFile(temp); string(b) != "new" {
		t.Fatal("staged file changed")
	}
	for _, path := range []string{"https://example.test/x", "relative.mp4", "//server/share/video.mp4"} {
		if _, err := localPath(path); err == nil {
			t.Fatalf("accepted %q", path)
		}
		if _, err := targetPath(path); err == nil {
			t.Fatalf("accepted target %q", path)
		}
	}
}

func fixtureCommand(t *testing.T, ctx context.Context, bin string, args ...string) []byte {
	t.Helper()
	cmd := exec.CommandContext(ctx, bin, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("%s: %v: %s", filepath.Base(bin), err, stderr.String())
	}
	return out
}

func digest(t *testing.T, path string) [32]byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return sha256.Sum256(b)
}

func frame(t *testing.T, ctx context.Context, ffmpeg, path, at string, w, h int) []byte {
	t.Helper()
	raw := fixtureCommand(t, ctx, ffmpeg, "-hide_banner", "-loglevel", "error", "-i", path, "-ss", at, "-frames:v", "1", "-threads", "1", "-pix_fmt", "rgb24", "-f", "rawvideo", "-")
	if len(raw) != w*h*3 {
		t.Fatalf("frame byte size: %d", len(raw))
	}
	return raw
}

func sample(raw []byte, w, x, y int) (byte, byte, byte) {
	i := (y*w + x) * 3
	return raw[i], raw[i+1], raw[i+2]
}

func tone(raw []byte, from, to, freq float64) float64 {
	first, last := int(from*48000), int(to*48000)
	var real, imag float64
	for n := first; n < last; n++ {
		v := float64(math.Float32frombits(binary.LittleEndian.Uint32(raw[n*4 : n*4+4])))
		a := 2 * math.Pi * freq * float64(n) / 48000
		real += v * math.Cos(a)
		imag += v * math.Sin(a)
	}
	return 2 * math.Hypot(real, imag) / float64(last-first)
}

func TestSyntheticFFmpeg(t *testing.T) {
	if os.Getenv("VOD_COMPOSITION_FFMPEG_TEST") != "1" {
		t.Skip("set VOD_COMPOSITION_FFMPEG_TEST=1 for real synthetic FFmpeg validation")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	video := filepath.Join(dir, "source [a] ' %.mp4")
	logo := filepath.Join(dir, "logo [b] ' %.png")
	sound := filepath.Join(dir, "track [c] ' %.wav")
	// 60 FPS synthetic blue video and 440 Hz original audio. No external media.
	fixtureCommand(t, ctx, ffmpeg, "-hide_banner", "-loglevel", "error", "-n", "-f", "lavfi", "-i", "color=c=blue:s=320x180:r=60:d=2.5", "-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=2.5", "-c:v", "libx264", "-threads:v", "1", "-pix_fmt", "yuv420p", "-c:a", "aac", "-threads:a", "1", "-t", "2.5", video)
	fixtureCommand(t, ctx, ffmpeg, "-hide_banner", "-loglevel", "error", "-n", "-f", "lavfi", "-i", "sine=frequency=880:sample_rate=48000:duration=2", "-c:a", "pcm_s16le", sound)
	img := image.NewNRGBA(image.Rect(0, 0, 24, 24))
	for y := 0; y < 24; y++ {
		for x := 0; x < 24; x++ {
			img.SetNRGBA(x, y, color.NRGBA{R: 255, A: 255})
		}
	}
	f, err := os.Create(logo)
	if err != nil {
		t.Fatal(err)
	}
	if err = png.Encode(f, img); err != nil {
		f.Close()
		t.Fatal(err)
	}
	if err = f.Close(); err != nil {
		t.Fatal(err)
	}
	paths := map[string]string{videoID: video, imageID: logo, audioID: sound}
	before := map[string][32]byte{}
	for id, path := range paths {
		before[id] = digest(t, path)
	}
	resolve := func(_ context.Context, id string) (string, error) {
		if p, ok := paths[id]; ok {
			return p, nil
		}
		return "", errors.New("unknown fixture asset")
	}
	progress := make(chan Progress, 32)
	s, err := New(Config{Threads: 1, Timeout: 30 * time.Second, MaxOutputBytes: 8 << 20, Progress: progress})
	if err != nil {
		t.Fatal(err)
	}
	caps, err := s.Capabilities(ctx)
	if err != nil || !caps.H264 || !caps.AAC || !caps.Image || !caps.Text || !caps.Soundtrack {
		t.Fatalf("capabilities %+v %v", caps, err)
	}
	t.Logf("capabilities: %+v", caps)
	out := filepath.Join(dir, "result.mp4")
	rep, err := s.Render(ctx, sampleDoc(), resolve, out)
	if err != nil {
		t.Fatal(err)
	}
	v, ok := rep.Output.Video()
	a, aok := rep.Output.Audio()
	if !ok || !aok || v.Width != 400 || v.Height != 240 || math.Abs(v.FPS()-60) > 0.1 || math.Abs(rep.Output.DurationSeconds-2) > 0.05 || a.SampleRate != 48000 || a.Channels != 2 || !rep.Reencoded {
		t.Fatalf("report: %+v video=%+v audio=%+v", rep, v, a)
	}
	t.Logf("output %dx%d, %.3f fps, %.3fs, %d bytes; audio %s %dHz %dch", v.Width, v.Height, v.FPS(), rep.Output.DurationSeconds, rep.Output.SizeBytes, a.Codec, a.SampleRate, a.Channels)
	early := frame(t, ctx, ffmpeg, out, "0.300", 400, 240)
	middle := frame(t, ctx, ffmpeg, out, "1.000", 400, 240)
	late := frame(t, ctx, ffmpeg, out, "1.700", 400, 240)
	r, g, b := sample(middle, 400, 20, 20)
	if r < 180 || g > 60 || b > 60 {
		t.Fatalf("active logo not red: %d,%d,%d", r, g, b)
	}
	for _, raw := range [][]byte{early, late} {
		r, _, b = sample(raw, 400, 20, 20)
		if r > 60 || b < 170 {
			t.Fatalf("logo outside interval: %d,%d", r, b)
		}
	}
	countWhite := func(raw []byte) int {
		count := 0
		for y := 49; y < 76; y++ {
			for x := 90; x < 400; x++ {
				r, g, b := sample(raw, 400, x, y)
				if r > 190 && g > 190 && b > 190 {
					count++
				}
			}
		}
		return count
	}
	if countWhite(middle) < 20 || countWhite(early) > 0 || countWhite(late) > 0 {
		t.Fatalf("text not timed: %d,%d,%d", countWhite(early), countWhite(middle), countWhite(late))
	}
	_, _, b = sample(middle, 400, 250, 120)
	if b < 180 {
		t.Fatal("source blue field missing")
	}
	_, _, b = sample(middle, 400, 250, 2)
	if b > 40 {
		t.Fatal("canvas padding missing")
	}
	first := frame(t, ctx, ffmpeg, out, "0.000", 400, 240)
	_, _, b = sample(first, 400, 250, 120)
	if b > 50 {
		t.Fatalf("fade-in missing: %d", b)
	}
	last := frame(t, ctx, ffmpeg, out, "1.983", 400, 240)
	_, _, b = sample(last, 400, 250, 120)
	if b > 65 {
		t.Fatalf("fade-out missing: %d", b)
	}
	raw := fixtureCommand(t, ctx, ffmpeg, "-hide_banner", "-loglevel", "error", "-i", out, "-map", "0:a:0", "-ac", "1", "-ar", "48000", "-f", "f32le", "-")
	if len(raw) < int(1.8*48000)*4 {
		t.Fatalf("short audio: %d bytes", len(raw))
	}
	origEarly := tone(raw, .25, .45, 440)
	trackEarly := tone(raw, .25, .45, 880)
	origMid := tone(raw, .8, 1.2, 440)
	trackMid := tone(raw, .8, 1.2, 880)
	trackLate := tone(raw, 1.6, 1.8, 880)
	if origEarly < 0.02 || origMid < 0.02 || trackMid < 0.02 || trackEarly > 0.005 || trackLate > 0.005 {
		t.Fatalf("audio gain/timing: orig early %.5f mid %.5f track early %.5f mid %.5f late %.5f", origEarly, origMid, trackEarly, trackMid, trackLate)
	}
	if math.Abs(origMid-trackMid) > 0.02 {
		t.Fatalf("unexpected gain imbalance: %.5f %.5f", origMid, trackMid)
	}
	if fade := tone(raw, 0, .05, 440); fade >= origEarly/2 {
		t.Fatalf("audio fade-in not applied: %.5f", fade)
	}
	if fade := tone(raw, 1.95, 2.0, 440); fade >= origEarly/2 {
		t.Fatalf("audio fade-out not applied: %.5f", fade)
	}
	t.Logf("tone amplitudes: original early %.5f mid %.5f; soundtrack early %.5f mid %.5f late %.5f; white pixels %d", origEarly, origMid, trackEarly, trackMid, trackLate, countWhite(middle))
	for id, path := range paths {
		if digest(t, path) != before[id] {
			t.Fatalf("source %s modified", id)
		}
	}
	complete := false
	for len(progress) > 0 {
		p := <-progress
		if p.Phase == "complete" {
			complete = true
		}
	}
	if !complete {
		t.Fatal("completion progress missing")
	}
	outHash := digest(t, out)
	if _, err = s.Render(ctx, sampleDoc(), resolve, out); !errors.Is(err, os.ErrExist) || digest(t, out) != outHash {
		t.Fatalf("overwrite gate: %v", err)
	}
	limited, err := New(Config{Threads: 1, Timeout: 30 * time.Second, MaxOutputBytes: 1024})
	if err != nil {
		t.Fatal(err)
	}
	tooSmall := filepath.Join(dir, "capped.mp4")
	if _, err = limited.Render(ctx, sampleDoc(), resolve, tooSmall); !errors.Is(err, ErrOutputLimit) {
		t.Fatalf("cap gate: %v", err)
	}
	if _, err = os.Stat(tooSmall); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("partial output published: %v", err)
	}
	canceled, stop := context.WithCancel(ctx)
	stop()
	if _, err = s.Render(canceled, sampleDoc(), resolve, filepath.Join(dir, "canceled.mp4")); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel: %v", err)
	}
	matches, _ := filepath.Glob(filepath.Join(dir, ".vod-composition-*"))
	if len(matches) > 0 {
		t.Fatalf("staging dirs leaked: %v", matches)
	}
	t.Logf("output SHA256 %x; originals preserved; cap, cancellation, overwrite verified", outHash)
}

func TestInvalidInputStopsBeforeResolver(t *testing.T) {
	if _, err := New(Config{Threads: 5}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("threads: %v", err)
	}
	s := &Service{}
	d := sampleDoc()
	d.Version = 2
	_, err := s.Render(context.Background(), d, func(context.Context, string) (string, error) { return "", fmt.Errorf("resolver must not run") }, "")
	if !errors.Is(err, ErrInvalid) {
		t.Fatal(err)
	}
}

func TestSyntheticAudioDelayAndVideoOnly(t *testing.T) {
	if os.Getenv("VOD_COMPOSITION_FFMPEG_TEST") != "1" {
		t.Skip("set VOD_COMPOSITION_FFMPEG_TEST=1 for real synthetic FFmpeg validation")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	source := filepath.Join(dir, "delayed.mp4")
	videoOnly := filepath.Join(dir, "video-only.mp4")
	track := filepath.Join(dir, "track.wav")
	fixtureCommand(t, ctx, ffmpeg, "-hide_banner", "-loglevel", "error", "-n", "-f", "lavfi", "-i", "color=c=blue:s=320x180:r=60:d=2",
		"-itsoffset", "0.5", "-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=1.5",
		"-c:v", "libx264", "-threads:v", "1", "-pix_fmt", "yuv420p", "-c:a", "aac", "-threads:a", "1", "-t", "2", source)
	fixtureCommand(t, ctx, ffmpeg, "-hide_banner", "-loglevel", "error", "-n", "-i", source, "-map", "0:v:0", "-c:v", "copy", "-an", videoOnly)
	fixtureCommand(t, ctx, ffmpeg, "-hide_banner", "-loglevel", "error", "-n", "-f", "lavfi", "-i", "sine=frequency=880:sample_rate=48000:duration=2", "-c:a", "pcm_s16le", track)
	s, err := New(Config{Threads: 1, Timeout: 30 * time.Second, MaxOutputBytes: 8 << 20})
	if err != nil {
		t.Fatal(err)
	}
	d := Document{Version: 1, Clip: Clip{AssetID: videoID, StartMS: 250, EndMS: 1750}}
	resolve := func(_ context.Context, id string) (string, error) {
		switch id {
		case videoID:
			return source, nil
		case audioID:
			return track, nil
		default:
			return "", errors.New("unknown fixture")
		}
	}
	out := filepath.Join(dir, "delayed-result.mp4")
	r, err := s.Render(ctx, d, resolve, out)
	if err != nil {
		t.Fatal(err)
	}
	v, ok := r.Output.Video()
	if !ok || v.Width != 320 || v.Height != 180 || math.Abs(v.FPS()-60) > 0.1 {
		t.Fatalf("default canvas: %+v", v)
	}
	readAudio := func(path string) []byte {
		b := fixtureCommand(t, ctx, ffmpeg, "-hide_banner", "-loglevel", "error", "-i", path, "-map", "0:a:0", "-ac", "1", "-ar", "48000", "-f", "f32le", "-")
		if len(b) < 48000*4 {
			t.Fatalf("short audio: %d", len(b))
		}
		return b
	}
	raw := readAudio(out)
	before, after := tone(raw, .03, .15, 440), tone(raw, .4, .7, 440)
	if before > 0.005 || after < 0.08 {
		t.Fatalf("leading delay lost: early %.5f, after %.5f", before, after)
	}
	source = videoOnly
	out = filepath.Join(dir, "silent-result.mp4")
	r, err = s.Render(ctx, d, resolve, out)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := r.Output.Audio(); ok {
		t.Fatal("silent video gained an audio stream")
	}
	d.OriginalVolumePermille = intPointer(0)
	d.Soundtrack = &Soundtrack{AssetID: audioID, SourceStartMS: 0, StartMS: 300, EndMS: 1000, VolumePermille: 1000}
	out = filepath.Join(dir, "track-only-result.mp4")
	r, err = s.Render(ctx, d, resolve, out)
	if err != nil {
		t.Fatal(err)
	}
	raw = readAudio(out)
	trackBefore, trackDuring, trackAfter := tone(raw, .03, .2, 880), tone(raw, .5, .8, 880), tone(raw, 1.1, 1.3, 880)
	if trackBefore > 0.005 || trackDuring < 0.08 || trackAfter > 0.005 {
		t.Fatalf("track-only timing: %.5f %.5f %.5f", trackBefore, trackDuring, trackAfter)
	}
	t.Logf("trimmed leading audio delay %.5f before/%.5f after; soundtrack-only %.5f/%.5f/%.5f; video-only preserved", before, after, trackBefore, trackDuring, trackAfter)
}

func TestSyntheticRunningProcessCancellation(t *testing.T) {
	if os.Getenv("VOD_COMPOSITION_FFMPEG_TEST") != "1" {
		t.Skip("set VOD_COMPOSITION_FFMPEG_TEST=1")
	}
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer cancel()
	start := time.Now()
	err = command(ctx, ffmpeg, "", &bytes.Buffer{}, "-hide_banner", "-nostdin", "-loglevel", "error", "-re", "-f", "lavfi", "-i", "color=s=64x64:r=10:d=20", "-f", "null", "-")
	if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > 5*time.Second {
		t.Fatalf("running cancellation %v after %v", err, time.Since(start))
	}
}
