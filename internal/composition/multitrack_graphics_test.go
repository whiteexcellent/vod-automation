package composition

import (
	"context"
	"errors"
	"image"
	"image/color"
	"image/png"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestMultitrackGraphicsFFmpeg(t *testing.T) {
	if os.Getenv("VOD_COMPOSITION_FFMPEG_TEST") != "1" {
		t.Skip("set VOD_COMPOSITION_FFMPEG_TEST=1")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	s, err := New(Config{Threads: 1, Timeout: 20 * time.Second, MaxOutputBytes: 2 << 20})
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	img := image.NewNRGBA(image.Rect(0, 0, 64, 64))
	for y := 16; y < 48; y++ {
		for x := 16; x < 48; x++ {
			a := uint8(255)
			if x >= 32 {
				a = 128
			}
			img.SetNRGBA(x, y, color.NRGBA{R: 255, A: a})
		}
	}
	picture := filepath.Join(dir, "transparent.png")
	f, err := os.Create(picture)
	if err != nil {
		t.Fatal(err)
	}
	err = errors.Join(png.Encode(f, img), f.Close())
	if err != nil {
		t.Fatal(err)
	}
	graphics := filepath.Join(dir, "graphics.mov")
	fixtureCommand(t, ctx, s.ffmpeg, "-hide_banner", "-loglevel", "error", "-n", "-loop", "1", "-framerate", "60", "-i", picture,
		"-t", "0.4", "-an", "-c:v", "png", "-pix_fmt", "rgba", "-threads:v", "1", "-video_track_timescale", "90000", "-movie_timescale", "1000", graphics)
	d := MultitrackDocument{Version: MultitrackLongVersion, FPS: 60, Canvas: Canvas{Width: 64, Height: 64}, DurationMS: 400, Background: "#00FF00",
		Tracks: []MultitrackTrack{{ID: "text", Kind: "text", Layers: []MultitrackLayer{{ID: "label", Text: "A", Color: "#FFFFFF", FontSize: 8, Width: 16, Height: 16, DurationMS: 400, X: mtPtr(8), Y: mtPtr(8)}}}}}
	// The ASS polygon paints the full canvas blue. Graphics must be drawn
	// afterwards; the opaque square is red, half-alpha square is purple,
	// and transparent pixels leave the blue ASS polygon untouched.
	ass := "[Script Info]\nScriptType: v4.00+\nPlayResX: 64\nPlayResY: 64\n" +
		"[V4+ Styles]\nFormat: Name, Fontname, Fontsize, PrimaryColour, SecondaryColour, OutlineColour, BackColour, Bold, Italic, Underline, StrikeOut, ScaleX, ScaleY, Spacing, Angle, BorderStyle, Outline, Shadow, Alignment, MarginL, MarginR, MarginV, Encoding\n" +
		"Style: Default,Arial,16,&H00FF0000,&H00000000,&H00000000,&H00000000,0,0,0,0,100,100,0,0,1,0,0,7,0,0,0,1\n" +
		"[Events]\nFormat: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text\n" +
		"Dialogue: 0,0:00:00.00,0:00:00.40,Default,,0,0,0,,{\\an7\\pos(0,0)\\p1}m 0 0 l 64 0 64 64 0 64{\\p0}\n"
	opts := MultitrackRenderOptions{GraphicsPath: graphics, WriteASS: func(_ context.Context, w io.Writer) error {
		_, e := io.WriteString(w, ass)
		return e
	}}
	out := filepath.Join(dir, "section.mp4")
	r, err := s.RenderMultitrackSection(ctx, d, 0, 400, nil, out, opts)
	if err != nil {
		t.Fatal(err)
	}
	v, _ := r.Output.Video()
	if v.FrameCount != 24 {
		t.Fatalf("frame count %d", v.FrameCount)
	}
	raw := frame(t, ctx, s.ffmpeg, out, "0.200", 64, 64)
	rr, rg, rb := sample(raw, 64, 24, 32)
	pr, pg, pb := sample(raw, 64, 40, 32)
	br, bg, bb := sample(raw, 64, 56, 56)
	if rr < 200 || rg > 40 || rb > 40 || pr < 85 || pr > 175 || pg > 50 || pb < 85 || pb > 175 || br > 40 || bg > 40 || bb < 200 {
		t.Fatalf("graphics over ASS incorrect: red=(%d,%d,%d) alpha=(%d,%d,%d) transparent=(%d,%d,%d)", rr, rg, rb, pr, pg, pb, br, bg, bb)
	}
	t.Logf("opaque red=(%d,%d,%d), half alpha=(%d,%d,%d), transparent blue=(%d,%d,%d); exact 24 decoded frames", rr, rg, rb, pr, pg, pb, br, bg, bb)
	short := filepath.Join(dir, "short.mov")
	fixtureCommand(t, ctx, s.ffmpeg, "-hide_banner", "-loglevel", "error", "-n", "-loop", "1", "-framerate", "60", "-i", picture,
		"-t", "0.2", "-an", "-c:v", "png", "-pix_fmt", "rgba", "-threads:v", "1", "-video_track_timescale", "90000", "-movie_timescale", "1000", short)
	denied := filepath.Join(dir, "denied.mp4")
	if _, err = s.RenderMultitrackSection(ctx, d, 0, 400, nil, denied, MultitrackRenderOptions{GraphicsPath: short}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("short graphics: %v", err)
	}
	if _, err = os.Stat(denied); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("published invalid graphics: %v", err)
	}
	opaque := filepath.Join(dir, "opaque.mov")
	fixtureCommand(t, ctx, s.ffmpeg, "-hide_banner", "-loglevel", "error", "-n", "-loop", "1", "-framerate", "60", "-i", picture,
		"-t", "0.4", "-an", "-c:v", "png", "-pix_fmt", "rgb24", "-threads:v", "1", "-video_track_timescale", "90000", "-movie_timescale", "1000", opaque)
	if _, err = s.validateMultitrackGraphics(ctx, d, opaque); !errors.Is(err, ErrInvalid) {
		t.Fatalf("no alpha accepted: %v", err)
	}
	if _, err = s.AssembleMultitrackSections(ctx, d, []MultitrackSectionInput{{Path: out, StartMS: 0, EndMS: 400}}, denied, MultitrackRenderOptions{GraphicsPath: graphics}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("assembly must not apply graphics twice: %v", err)
	}
}
