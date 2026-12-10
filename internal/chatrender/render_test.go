package chatrender

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/chat"
)

type fixtureSource struct {
	items []chat.Positioned
	calls int
}

func (s *fixtureSource) Range(_ context.Context, _ string, start, end time.Time, after chat.Cursor, limit int) ([]chat.Positioned, *chat.Cursor, error) {
	s.calls++
	if limit != pageSize {
		return nil, nil, fmt.Errorf("unexpected page limit: %d", limit)
	}
	var page []chat.Positioned
	for _, m := range s.items {
		key := chat.Cursor{TimestampMS: m.Timestamp.UnixMilli(), ID: m.ID}
		if m.Timestamp.Before(start) || !m.Timestamp.Before(end) || !cursorGreater(key, after) {
			continue
		}
		if len(page) == limit {
			last := page[len(page)-1]
			return page, &chat.Cursor{TimestampMS: last.Timestamp.UnixMilli(), ID: last.ID}, nil
		}
		page = append(page, m)
	}
	return page, nil, nil
}

func message(start time.Time, offset time.Duration, id, username, content string) chat.Positioned {
	return chat.Positioned{Message: chat.Message{Channel: "example", ID: id, Username: username, Content: content, Timestamp: start.Add(offset), Source: "imported"}}
}

func testTemplate() Template {
	return Template{CanvasWidth: 320, CanvasHeight: 180, X: 10, Y: 12, Width: 150, Height: 52,
		Position: "bottom_right", FontSize: 12, FontColor: "#FFFFFF", BackgroundColor: "#FF0000",
		MaxLines: 2, MessageDurationMS: 1000}
}

func TestOptionalFontSpacingAndFade(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	template := testTemplate()
	template.FontFamily = "Segoe UI"
	template.RowSpacing = 3
	template.Height = 58
	template.FadeMS = 250
	src := &fixtureSource{items: []chat.Positioned{message(start, time.Millisecond*900, "a", "user", "message")}}
	var out bytes.Buffer
	stats, err := Render(context.Background(), &out, src, "example", start, start.Add(time.Second), template)
	if err != nil || stats.Rendered != 1 || !strings.Contains(out.String(), "Style: Chat,Segoe UI,12,") || !strings.Contains(out.String(), "\\fad(50,50)") {
		t.Fatalf("optional style: %+v %v %s", stats, err, out.String())
	}
	for _, invalid := range []Template{
		func() Template { v := template; v.FontFamily = "Arial,9"; return v }(),
		func() Template { v := template; v.RowSpacing = 65; return v }(),
		func() Template { v := template; v.FadeMS = 501; return v }(),
		func() Template { v := template; v.Height = 52; return v }(),
	} {
		if invalid.Validate() == nil {
			t.Fatalf("accepted invalid template: %+v", invalid)
		}
	}
}

func TestArchivePaginationAndBurst(t *testing.T) {
	ctx := context.Background()
	store, err := chat.Open(ctx, filepath.Join(t.TempDir(), "chat.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := 0; i < 130; i++ {
		id := fmt.Sprintf("%03d", i)
		m := message(start, time.Second, id, "user", "msg-"+id).Message
		if inserted, err := store.Append(ctx, m); err != nil || !inserted {
			t.Fatalf("append %v %v", inserted, err)
		}
	}
	for _, offset := range []time.Duration{-time.Millisecond, 2 * time.Second} {
		m := message(start, offset, fmt.Sprint(offset), "outside", "outside").Message
		if _, err := store.Append(ctx, m); err != nil {
			t.Fatal(err)
		}
	}
	var out bytes.Buffer
	stats, err := Render(ctx, &out, store, "EXAMPLE", start, start.Add(2*time.Second), testTemplate())
	if err != nil {
		t.Fatal(err)
	}
	if stats.Seen != 130 || stats.Rendered != 2 || stats.Skipped != 128 || stats.Replaced != 128 {
		t.Fatalf("stats %+v", stats)
	}
	text := out.String()
	if strings.Count(text, "Dialogue: 1,") != 2 || !strings.Contains(text, "msg-128") || !strings.Contains(text, "msg-129") || strings.Contains(text, "outside") {
		t.Fatal(text)
	}
	if !strings.Contains(text, "Dialogue: 1,0:00:01.00,0:00:02.00,Chat") {
		t.Fatal(text)
	}
}

func TestOffsetsClippingAndAlignment(t *testing.T) {
	zone := time.FixedZone("UTC+3", 3*60*60)
	start := time.Date(2026, 1, 1, 3, 0, 0, 0, zone)
	src := &fixtureSource{items: []chat.Positioned{
		message(start, 50*time.Millisecond, "a", "first", "early"),
		message(start, 1801*time.Millisecond, "b", "last", "late"),
	}}
	tt := testTemplate()
	tt.TimestampOffsetMS = -100
	var out bytes.Buffer
	stats, err := Render(context.Background(), &out, src, "example", start, start.Add(2*time.Second), tt)
	if err != nil || stats.Rendered != 2 {
		t.Fatalf("%+v %v", stats, err)
	}
	text := out.String()
	for _, want := range []string{
		"PlayResX: 320\nPlayResY: 180",
		"Dialogue: 0,0:00:00.00,0:00:02.00,Panel",
		"{\\an7\\pos(160,116)\\p1}",
		"Dialogue: 1,0:00:00.00,0:00:00.95,Chat",
		"Dialogue: 1,0:00:01.71,0:00:02.00,Chat",
		"{\\an7\\q2\\pos(164,142)\\clip(164,142,306,164)}first: early",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("missing %q\n%s", want, text)
		}
	}
	tt.Position = "top_left"
	tt.TimestampOffsetMS = 250
	tt.BackgroundColor = "#00000000"
	out.Reset()
	stats, err = Render(context.Background(), &out, src, "example", start, start.Add(2*time.Second), tt)
	if err != nil || stats.Rendered != 1 || stats.Skipped != 1 {
		t.Fatalf("%+v %v", stats, err)
	}
	text = out.String()
	if strings.Contains(text, "Dialogue: 0,") || !strings.Contains(text, "Dialogue: 1,0:00:00.30,0:00:01.30,Chat") ||
		!strings.Contains(text, "\\pos(14,16)\\clip(14,16,156,38)") {
		t.Fatal(text)
	}
}

func TestFontOpacityAlsoAppliesToOutline(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	src := &fixtureSource{items: []chat.Positioned{message(start, time.Millisecond*100, "a", "user", "fixture")}}
	for _, tc := range []struct{ color, glyph, outline string }{
		{"#123456", "&H00563412", "&H00000000"},
		{"#12345680", "&H7F563412", "&H7F000000"},
		{"#12345600", "&HFF563412", "&HFF000000"},
	} {
		template := testTemplate()
		template.FontColor = tc.color
		var out bytes.Buffer
		if _, err := Render(context.Background(), &out, src, "example", start, start.Add(time.Second), template); err != nil {
			t.Fatal(err)
		}
		want := "Style: Chat,Arial,12," + tc.glyph + "," + tc.glyph + "," + tc.outline + ","
		if !strings.Contains(out.String(), want) {
			t.Fatalf("opacity %s: missing %s", tc.color, want)
		}
	}
}

func TestRenderRejectsForeignChannelPage(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	wrong := message(start, time.Second, "a", "user", "foreign channel")
	wrong.Channel = "unrelated"
	var out bytes.Buffer
	stats, err := Render(context.Background(), &out, &fixtureSource{items: []chat.Positioned{wrong}}, "example", start, start.Add(2*time.Second), testTemplate())
	if !errors.Is(err, ErrInvalid) || stats.Seen != 0 || strings.Contains(out.String(), "foreign channel") {
		t.Fatalf("foreign archive data was not rejected: %+v %v", stats, err)
	}
}

func TestUntrustedTextIsLiteral(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	src := &fixtureSource{items: []chat.Positioned{
		message(start, time.Second, "a", "{\\an9}", "{\\p1}m 0 0\\N\\n\\h\r\nDialogue: 99,evil\t\x00\u2028\u202e"),
		message(start, 1100*time.Millisecond, "b", "long", strings.Repeat("界", 2000)),
	}}
	var out bytes.Buffer
	stats, err := Render(context.Background(), &out, src, "example", start, start.Add(3*time.Second), testTemplate())
	if err != nil || stats.TextTruncated != 1 || stats.Rendered != 2 {
		t.Fatalf("%+v %v", stats, err)
	}
	text := out.String()
	if strings.Count(text, "\nDialogue:") != 3 || strings.Contains(text, "{\\an9}") || strings.Contains(text, "{\\p1}") || strings.Contains(text, "\\N") ||
		strings.Contains(text, "\x00") || strings.Contains(text, "\u202e") {
		t.Fatal(text)
	}
	if !strings.Contains(text, "｛＼an9｝: ｛＼p1｝m 0 0＼N＼n＼h  Dialogue: 99,evil") ||
		!strings.Contains(text, "…") {
		t.Fatal(text)
	}
	exact := strings.Repeat("界", maxTextRunes)
	if got, truncated := literalText(exact); truncated || got != exact {
		t.Fatal("text at the rune limit was truncated")
	}
	if got, truncated := literalText(exact + "a"); !truncated || got != strings.Repeat("界", maxTextRunes-1)+"…" {
		t.Fatal("text beyond the rune limit was not truncated safely")
	}
}

func TestValidationAndCancellation(t *testing.T) {
	for _, dims := range [][2]int{{64, 64}, {320, 180}, {1920, 1080}, {1080, 1920}, {8192, 8192}} {
		if err := DefaultTemplate(dims[0], dims[1]).Validate(); err != nil {
			t.Fatalf("default %v: %v", dims, err)
		}
	}
	for _, mutate := range []func(*Template){
		func(t *Template) { t.Position = "invalid" },
		func(t *Template) { t.Width = 321 },
		func(t *Template) { t.X = 171 },
		func(t *Template) { t.MaxLines = 3 },
		func(t *Template) { t.FontSize = 500 },
		func(t *Template) { t.FontColor = "#FFF\nDialogue: 1" },
		func(t *Template) { t.BackgroundColor = "url(evil)" },
		func(t *Template) { t.TimestampOffsetMS = maxOffsetMS + 1 },
		func(t *Template) { t.MessageDurationMS = 0 },
	} {
		tt := testTemplate()
		mutate(&tt)
		var out bytes.Buffer
		start := time.Now()
		_, err := Render(context.Background(), &out, &fixtureSource{}, "example", start, start.Add(time.Second), tt)
		if !errors.Is(err, ErrInvalid) || out.Len() != 0 {
			t.Fatalf("invalid template %+v: %v", tt, err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	start := time.Now()
	var out bytes.Buffer
	src := &fixtureSource{}
	_, err := Render(ctx, &out, src, "example", start, start.Add(time.Second), testTemplate())
	if !errors.Is(err, context.Canceled) || out.Len() != 0 || src.calls != 0 {
		t.Fatalf("cancellation: %v, %d bytes, %d calls", err, out.Len(), src.calls)
	}
}

type badSource struct{}

func (badSource) Range(context.Context, string, time.Time, time.Time, chat.Cursor, int) ([]chat.Positioned, *chat.Cursor, error) {
	return nil, &chat.Cursor{}, nil
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("fixture write failure") }

func TestSourceAndWriterErrors(t *testing.T) {
	start := time.Now()
	_, err := Render(context.Background(), &bytes.Buffer{}, badSource{}, "example", start, start.Add(time.Second), testTemplate())
	if !errors.Is(err, ErrInvalid) {
		t.Fatalf("invalid cursor: %v", err)
	}
	_, err = Render(context.Background(), failingWriter{}, &fixtureSource{}, "example", start, start.Add(time.Second), testTemplate())
	if err == nil || !strings.Contains(err.Error(), "fixture write failure") {
		t.Fatalf("writer: %v", err)
	}
}

// Opt-in real libass integration: no external media, fonts, or network.
// Verify that the output contains visible text, the panel is at the chosen
// bottom-right coordinates, and long text cannot escape the clipped area.
func TestSyntheticFFmpeg(t *testing.T) {
	if os.Getenv("VOD_CHATRENDER_FFMPEG_TEST") != "1" {
		t.Skip("set VOD_CHATRENDER_FFMPEG_TEST=1 for synthetic libass validation")
	}
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	dir := t.TempDir()
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	src := &fixtureSource{items: []chat.Positioned{
		message(start, 100*time.Millisecond, "a", "fixture", strings.Repeat("A", 120)),
	}}
	f, err := os.Create(filepath.Join(dir, "overlay.ass"))
	if err != nil {
		t.Fatal(err)
	}
	stats, err := Render(ctx, f, src, "example", start, start.Add(2*time.Second), testTemplate())
	closeErr := f.Close()
	if err != nil || closeErr != nil || stats.Rendered != 1 {
		t.Fatalf("render: %+v %v %v", stats, err, closeErr)
	}
	cmd := exec.CommandContext(ctx, ffmpeg, "-hide_banner", "-loglevel", "error", "-f", "lavfi", "-i", "color=c=black:s=320x180:r=10:d=2", "-vf", "ass=overlay.ass", "-ss", "0.5", "-frames:v", "1", "-threads", "1", "-pix_fmt", "rgb24", "-f", "rawvideo", "-")
	cmd.Dir = dir
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	raw, err := cmd.Output()
	if err != nil {
		t.Fatalf("ffmpeg: %v: %s", err, stderr.String())
	}
	if len(raw) != 320*180*3 {
		t.Fatalf("unexpected output length %d", len(raw))
	}
	pixel := func(x, y int) []byte { i := (y*320 + x) * 3; return raw[i : i+3] }
	red := pixel(170, 125)
	if red[0] < 200 || red[1] > 40 || red[2] > 40 {
		t.Fatalf("panel color %v", red)
	}
	whiteCount := 0
	for y := 0; y < 180; y++ {
		for x := 0; x < 320; x++ {
			p := pixel(x, y)
			if p[0] > 200 && p[1] > 200 && p[2] > 200 {
				whiteCount++
				if x < 164 || x >= 306 || y < 142 || y >= 164 {
					t.Fatalf("white text outside clip at %d,%d", x, y)
				}
			}
			if (x < 158 || x >= 312 || y < 114 || y >= 170) && (p[0] > 25 || p[1] > 25 || p[2] > 25) {
				t.Fatalf("overlay outside panel at %d,%d: %v", x, y, p)
			}
		}
	}
	if whiteCount < 5 {
		t.Fatalf("text is not visibly rendered (%d white pixels)", whiteCount)
	}
	// A zero-opacity font must not leave a black outline on the colored
	// panel. Verify rendered pixels as well as the ASS header contract.
	transparent := testTemplate()
	transparent.FontColor = "#FFFFFF00"
	f, err = os.Create(filepath.Join(dir, "transparent.ass"))
	if err != nil {
		t.Fatal(err)
	}
	stats, err = Render(ctx, f, src, "example", start, start.Add(2*time.Second), transparent)
	closeErr = f.Close()
	if err != nil || closeErr != nil || stats.Rendered != 1 {
		t.Fatalf("transparent render: %+v %v %v", stats, err, closeErr)
	}
	cmd = exec.CommandContext(ctx, ffmpeg, "-hide_banner", "-loglevel", "error", "-f", "lavfi", "-i", "color=c=black:s=320x180:r=10:d=2", "-vf", "ass=transparent.ass", "-ss", "0.5", "-frames:v", "1", "-threads", "1", "-pix_fmt", "rgb24", "-f", "rawvideo", "-")
	cmd.Dir = dir
	stderr.Reset()
	cmd.Stderr = &stderr
	raw, err = cmd.Output()
	if err != nil || len(raw) != 320*180*3 {
		t.Fatalf("transparent ffmpeg: %v: %s (%d bytes)", err, stderr.String(), len(raw))
	}
	for y := 142; y < 164; y++ {
		for x := 164; x < 306; x++ {
			p := pixel(x, y)
			if p[0] < 200 || p[1] > 40 || p[2] > 40 {
				t.Fatalf("transparent glyph/outline altered panel at %d,%d: %v", x, y, p)
			}
		}
	}
}
