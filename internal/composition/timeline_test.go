package composition

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/png"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

const otherVideoID = "dddddddddddddddddddddddddddddddd"

func TestTimelineValidation(t *testing.T) {
	d := Document{Version: Version, Clips: []Clip{
		{AssetID: videoID, StartMS: 200, EndMS: 1200},
		{AssetID: otherVideoID, StartMS: 500, EndMS: 1800},
	}, Layers: []Layer{{Kind: "text", Text: "Across the cut", Color: "#FFFFFF", FontSize: 20, StartMS: 900, EndMS: 1500}}}
	if d.DurationMS() != 2300 || d.Validate() != nil {
		t.Fatalf("valid timeline rejected: %v", d.Validate())
	}
	raw, err := json.Marshal(d)
	if err != nil || bytes.Contains(raw, []byte(`"clip":`)) {
		t.Fatalf("timeline JSON: %s, %v", raw, err)
	}
	decoded, err := Decode(bytes.NewReader(raw))
	if err != nil || len(decoded.TimelineClips()) != 2 || decoded.DurationMS() != 2300 {
		t.Fatalf("round trip: %+v %v", decoded, err)
	}
	for _, test := range []struct {
		name string
		edit func(*Document)
	}{
		{"both clip forms", func(d *Document) { d.Clip = d.Clips[0] }},
		{"empty timeline", func(d *Document) { d.Clips = []Clip{} }},
		{"too many clips", func(d *Document) { d.Clips = make([]Clip, MaxClips+1) }},
		{"bad second source", func(d *Document) { d.Clips[1].AssetID = "../source" }},
		{"too long", func(d *Document) { d.Clips[0].StartMS = 0; d.Clips[0].EndMS = MaxDurationMS }},
		{"too short", func(d *Document) { d.Clips[1].EndMS = d.Clips[1].StartMS + 99 }},
		{"outside total timeline", func(d *Document) { d.Layers[0].EndMS = 2301 }},
	} {
		t.Run(test.name, func(t *testing.T) {
			copy := d
			copy.Clips = append([]Clip(nil), d.Clips...)
			copy.Layers = append([]Layer(nil), d.Layers...)
			test.edit(&copy)
			if !errors.Is(copy.Validate(), ErrInvalid) {
				t.Fatal("invalid timeline accepted")
			}
		})
	}
	for _, raw := range []string{
		`{"version":1,"clip":{},"clips":[{"assetId":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","startMS":0,"endMS":1000}]}`,
		`{"version":1,"clip":{"assetId":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","startMS":0,"endMS":1000},"clips":null}`,
		`{"version":1,"clips":[]}`,
	} {
		if _, err := Decode(strings.NewReader(raw)); !errors.Is(err, ErrInvalid) {
			t.Fatalf("accepted conflicting or empty clip fields: %s", raw)
		}
	}
}

func TestSyntheticMultiClipTimeline(t *testing.T) {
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
	blue, red, track, logo := filepath.Join(dir, "blue.mp4"), filepath.Join(dir, "red.mp4"), filepath.Join(dir, "track.wav"), filepath.Join(dir, "logo.png")
	fixtureCommand(t, ctx, ffmpeg, "-hide_banner", "-loglevel", "error", "-n", "-f", "lavfi", "-i", "color=blue:s=320x180:r=60:d=2",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=2", "-c:v", "libx264", "-threads:v", "1", "-pix_fmt", "yuv420p", "-c:a", "aac", "-threads:a", "1", "-t", "2", blue)
	fixtureCommand(t, ctx, ffmpeg, "-hide_banner", "-loglevel", "error", "-n", "-f", "lavfi", "-i", "color=red:s=160x120:r=30:d=2",
		"-c:v", "libx264", "-threads:v", "1", "-pix_fmt", "yuv420p", "-an", red)
	fixtureCommand(t, ctx, ffmpeg, "-hide_banner", "-loglevel", "error", "-n", "-f", "lavfi", "-i", "sine=frequency=880:sample_rate=48000:duration=2",
		"-c:a", "pcm_s16le", track)
	img := image.NewNRGBA(image.Rect(0, 0, 24, 24))
	for y := 0; y < 24; y++ {
		for x := 0; x < 24; x++ {
			img.SetNRGBA(x, y, color.NRGBA{G: 255, A: 255})
		}
	}
	f, err := os.Create(logo)
	if err != nil {
		t.Fatal(err)
	}
	encodeErr := png.Encode(f, img)
	closeErr := f.Close()
	if encodeErr != nil || closeErr != nil {
		t.Fatalf("logo fixture: %v, %v", encodeErr, closeErr)
	}
	paths := map[string]string{videoID: blue, otherVideoID: red, audioID: track, imageID: logo}
	before := map[string][32]byte{}
	for id, path := range paths {
		before[id] = digest(t, path)
	}
	resolved := map[string]int{}
	resolve := func(_ context.Context, id string) (string, error) {
		resolved[id]++
		if path, ok := paths[id]; ok {
			return path, nil
		}
		return "", errors.New("unknown fixture")
	}
	s, err := New(Config{Threads: 1, Timeout: 40 * time.Second, MaxOutputBytes: 8 << 20})
	if err != nil {
		t.Fatal(err)
	}
	caps, err := s.Capabilities(ctx)
	if err != nil || !caps.MultiClip {
		t.Fatalf("multi-clip capabilities: %+v %v", caps, err)
	}
	d := Document{Version: Version, Clips: []Clip{
		{AssetID: videoID, StartMS: 250, EndMS: 1250},
		{AssetID: otherVideoID, StartMS: 200, EndMS: 1200},
		{AssetID: videoID, StartMS: 1250, EndMS: 1750},
	}, Layers: []Layer{{Kind: "image", AssetID: imageID, StartMS: 800, EndMS: 1200, X: 50, Y: 10, Width: 24, Height: 24}},
		OriginalVolumePermille: intPointer(500),
		Soundtrack:             &Soundtrack{AssetID: audioID, StartMS: 750, EndMS: 1300, VolumePermille: 500},
	}
	out := filepath.Join(dir, "timeline.mp4")
	report, err := s.Render(ctx, d, resolve, out)
	if err != nil {
		t.Fatal(err)
	}
	v, ok := report.Output.Video()
	if !ok || v.Width != 320 || v.Height != 180 || v.FrameCount != 120 || math.Abs(report.Output.DurationSeconds-2.5) > .075 || !report.Reencoded {
		t.Fatalf("timeline quality report: %+v", report)
	}
	if resolved[videoID] != 1 || len(report.Inputs) != 4 {
		t.Fatalf("reused source must resolve once: %+v, inputs=%+v", resolved, report.Inputs)
	}
	// Verify the 60/30/60 cadence directly; average FPS alone is insufficient.
	rawFrames := fixtureCommand(t, ctx, ffprobe, "-v", "error", "-select_streams", "v:0", "-show_frames", "-show_entries", "frame=best_effort_timestamp_time", "-of", "json", out)
	var timing struct {
		Frames []struct {
			PTS string `json:"best_effort_timestamp_time"`
		} `json:"frames"`
	}
	if err = json.Unmarshal(rawFrames, &timing); err != nil || len(timing.Frames) != 120 {
		t.Fatalf("frame timestamps: %v, count %d", err, len(timing.Frames))
	}
	for i, f := range timing.Frames {
		pts, err := strconv.ParseFloat(f.PTS, 64)
		want := float64(i) / 60
		if i >= 60 && i < 90 {
			want = 1 + float64(i-60)/30
		} else if i >= 90 {
			want = 2 + float64(i-90)/60
		}
		if err != nil || math.Abs(pts-want) > .001 {
			t.Fatalf("frame %d: PTS %f, want %f (%v)", i, pts, want, err)
		}
	}
	for _, point := range []struct {
		at               string
		red, green, blue bool
	}{
		{"0.500", false, false, true},
		{"0.900", false, true, true},
		{"1.100", true, true, false},
		{"1.500", true, false, false},
		{"2.200", false, false, true},
	} {
		raw := frame(t, ctx, ffmpeg, out, point.at, 320, 180)
		r, _, b := sample(raw, 320, 160, 90)
		_, g, _ := sample(raw, 320, 60, 20)
		if (r > 180) != point.red || (b > 180) != point.blue || (g > 180) != point.green {
			t.Fatalf("cut/layer at %s: RGB %d,%d,%d", point.at, r, g, b)
		}
		if point.red {
			r, _, _ := sample(raw, 320, 2, 90)
			if r > 40 {
				t.Fatalf("aspect padding missing on red source: %d", r)
			}
		}
	}
	raw := fixtureCommand(t, ctx, ffmpeg, "-hide_banner", "-loglevel", "error", "-i", out, "-map", "0:a:0", "-ac", "1", "-ar", "48000", "-f", "f32le", "-")
	if len(raw) < int(2.4*48000)*4 {
		t.Fatalf("short audio: %d", len(raw))
	}
	if tone(raw, .2, .6, 440) < .02 || tone(raw, .85, .95, 880) < .02 || tone(raw, 1.1, 1.2, 880) < .02 ||
		tone(raw, 1.1, 1.2, 440) > .005 || tone(raw, 1.4, 1.8, 880) > .005 || tone(raw, 1.4, 1.8, 440) > .005 || tone(raw, 2.1, 2.4, 440) < .02 {
		t.Fatal("source audio, silence or global soundtrack timing incorrect")
	}
	for id, path := range paths {
		if digest(t, path) != before[id] {
			t.Fatalf("source %s modified", id)
		}
	}
	t.Logf("120 frames retained (60/30/30), duration %.3fs, layered cuts and mixed audio verified", report.Output.DurationSeconds)

	t.Run("fractional cuts without audio", func(t *testing.T) {
		silentBlue := filepath.Join(dir, "silent-blue.mp4")
		fixtureCommand(t, ctx, ffmpeg, "-hide_banner", "-loglevel", "error", "-n", "-i", blue, "-map", "0:v:0", "-c:v", "copy", "-an", silentBlue)
		paths[videoID] = silentBlue
		defer func() { paths[videoID] = blue }()
		doc := Document{Version: Version, Clips: []Clip{
			{AssetID: otherVideoID, StartMS: 33, EndMS: 731},
			{AssetID: videoID, StartMS: 17, EndMS: 816},
		}}
		target := filepath.Join(dir, "fractional.mp4")
		rep, err := s.Render(ctx, doc, resolve, target)
		if err != nil {
			t.Fatal(err)
		}
		v, ok := rep.Output.Video()
		if !ok || v.Width != 160 || v.Height != 120 || math.Abs(rep.Output.DurationSeconds-1.497) > .075 {
			t.Fatalf("fractional timeline: %+v", rep)
		}
		if _, ok := rep.Output.Audio(); ok {
			t.Fatal("silent timeline unexpectedly gained audio")
		}
		if v.FrameCount < 67 || v.FrameCount > 70 {
			t.Fatalf("unexpected frame count after fractional cuts: %d", v.FrameCount)
		}
		r, _, b := sample(frame(t, ctx, ffmpeg, target, "0.650", 160, 120), 160, 80, 60)
		if r < 180 || b > 60 {
			t.Fatalf("first fractional cut wrong: %d %d", r, b)
		}
		r, _, b = sample(frame(t, ctx, ffmpeg, target, "0.750", 160, 120), 160, 80, 60)
		if r > 60 || b < 180 {
			t.Fatalf("second fractional cut wrong: %d %d", r, b)
		}
	})

	t.Run("clip selected after its audio stream ends", func(t *testing.T) {
		shortAudioID := "ffffffffffffffffffffffffffffffff"
		shortAudio := filepath.Join(dir, "short-audio.mp4")
		fixtureCommand(t, ctx, ffmpeg, "-hide_banner", "-loglevel", "error", "-n", "-f", "lavfi", "-i", "color=red:s=160x120:r=30:d=2",
			"-f", "lavfi", "-i", "sine=frequency=880:sample_rate=48000:duration=0.3", "-c:v", "libx264", "-threads:v", "1", "-pix_fmt", "yuv420p", "-c:a", "aac", "-threads:a", "1", shortAudio)
		paths[shortAudioID] = shortAudio
		doc := Document{Version: Version, Clips: []Clip{
			{AssetID: shortAudioID, StartMS: 900, EndMS: 1400},
			{AssetID: videoID, StartMS: 250, EndMS: 750},
		}}
		target := filepath.Join(dir, "short-audio-timeline.mp4")
		if _, err := s.Render(ctx, doc, resolve, target); err != nil {
			t.Fatal(err)
		}
		raw := fixtureCommand(t, ctx, ffmpeg, "-hide_banner", "-loglevel", "error", "-i", target, "-map", "0:a:0", "-ac", "1", "-ar", "48000", "-f", "f32le", "-")
		if len(raw) < int(.9*48000)*4 || tone(raw, .1, .4, 440) > .005 || tone(raw, .1, .4, 880) > .005 || tone(raw, .6, .9, 440) < .08 {
			t.Fatal("empty selected source audio shifted later clip audio")
		}
	})

	t.Run("reject empty selected VFR range", func(t *testing.T) {
		sparseID := "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"
		sparse := filepath.Join(dir, "sparse.mp4")
		fixtureCommand(t, ctx, ffmpeg, "-hide_banner", "-loglevel", "error", "-n", "-f", "lavfi", "-i", "color=green:s=160x120:r=60:d=2",
			"-vf", "select='not(between(t,0.5,1.5))'", "-fps_mode", "passthrough", "-c:v", "libx264", "-threads:v", "1", "-pix_fmt", "yuv420p", "-an", sparse)
		paths[sparseID] = sparse
		doc := Document{Version: Version, Clips: []Clip{
			{AssetID: otherVideoID, StartMS: 0, EndMS: 500},
			{AssetID: sparseID, StartMS: 800, EndMS: 1200},
			{AssetID: otherVideoID, StartMS: 500, EndMS: 1000},
		}}
		target := filepath.Join(dir, "missing-frame.mp4")
		if _, err := s.Render(ctx, doc, resolve, target); err == nil {
			t.Fatal("timeline silently omitted a selected range without frames")
		} else {
			t.Logf("empty range rejected: %v", err)
		}
		if _, err := os.Stat(target); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("failed render published an output: %v", err)
		}
		matches, _ := filepath.Glob(filepath.Join(dir, ".vod-composition-*"))
		if len(matches) > 0 {
			t.Fatalf("staging directories leaked: %v", matches)
		}
	})
}
