// Package chatrender writes a bounded, path-independent ASS chat overlay.
// The caller owns the output writer, its lifecycle, and FFmpeg invocation.
package chatrender

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/whiteexcellent/vod-automation/internal/chat"
)

const (
	pageSize          = 64
	padding           = 4
	maxTextRunes      = 512
	maxRangeMS        = int64(99 * time.Hour / time.Millisecond)
	maxOffsetMS       = int64(24 * time.Hour / time.Millisecond)
	maxRenderMessages = 500_000
)

var ErrInvalid = errors.New("invalid chat overlay")
var channelPattern = regexp.MustCompile("^[a-z0-9_][a-z0-9_-]{0,24}$")

// RangeSource is implemented by *chat.Store. Pages must be ordered by
// (UTC timestamp in milliseconds, message ID) and use an exclusive cursor.
type RangeSource interface {
	Range(context.Context, string, time.Time, time.Time, chat.Cursor, int) ([]chat.Positioned, *chat.Cursor, error)
}

type FilteredRangeSource interface {
	RangeFiltered(context.Context, string, time.Time, time.Time, chat.Cursor, int, chat.Filter) ([]chat.Positioned, *chat.Cursor, error)
}

var _ RangeSource = (*chat.Store)(nil)

// Template describes a panel in video pixels. X and Y are distances from the
// edges selected by Position. Text is always left-aligned inside the panel;
// each message occupies one clipped row. Positive TimestampOffsetMS delays
// the chat relative to the selected source range.
type Template struct {
	CanvasWidth       int    `json:"canvas_width"`
	CanvasHeight      int    `json:"canvas_height"`
	X                 int    `json:"x"`
	Y                 int    `json:"y"`
	Width             int    `json:"width"`
	Height            int    `json:"height"`
	Position          string `json:"position"`
	FontSize          int    `json:"font_size"`
	FontColor         string `json:"font_color"`
	BackgroundColor   string `json:"background_color"`
	MaxLines          int    `json:"max_lines"`
	MessageDurationMS int64  `json:"message_duration_ms"`
	TimestampOffsetMS int64  `json:"timestamp_offset_ms"`
	FontFamily        string `json:"font_family,omitempty"`
	RowSpacing        int    `json:"row_spacing,omitempty"`
	FadeMS            int64  `json:"fade_ms,omitempty"`
	HideBadges        bool   `json:"hide_badges,omitempty"`
	HideEmotes        bool   `json:"hide_emotes,omitempty"`
}

// Stats counts archived messages, not inferred coverage. On a successful
// render, Seen == Rendered + Skipped. Replaced counts early slot evictions;
// TextTruncated counts queued messages exceeding the text limit. Pixel
// clipping is not included because glyph metrics depend on the renderer.
type Stats struct {
	Seen          int64 `json:"seen"`
	Rendered      int64 `json:"rendered"`
	Skipped       int64 `json:"skipped"`
	Replaced      int64 `json:"replaced"`
	TextTruncated int64 `json:"text_truncated"`
	// Text annotations queued, not graphical assets or proof that every
	// label is visible (a later burst can evict or clip its row).
	BadgeLabels int64 `json:"badge_labels"`
	EmoteLabels int64 `json:"emote_labels"`
}

func validCanvas(w, h int) bool {
	return w >= 64 && w <= 8192 && h >= 64 && h <= 8192
}

func rowHeight(font int) int { return (3*font+1)/2 + 4 }

// DefaultTemplate creates a usable top-right panel for the supplied canvas.
func DefaultTemplate(canvasWidth, canvasHeight int) Template {
	t := Template{
		CanvasWidth: canvasWidth, CanvasHeight: canvasHeight,
		Position: "top_right", FontColor: "#FFFFFF", FontFamily: "Arial",
		BackgroundColor: "#101018C0", MessageDurationMS: 6000,
	}
	if !validCanvas(canvasWidth, canvasHeight) {
		return t
	}
	margin := min(24, min(canvasWidth, canvasHeight)/32)
	t.X, t.Y = margin, margin
	t.FontSize = max(8, min(36, canvasHeight/40))
	t.Width = min(canvasWidth-2*margin, max(64, canvasWidth*32/100))
	t.Height = min(canvasHeight-2*margin, max(rowHeight(t.FontSize)+2*padding, canvasHeight*45/100))
	t.MaxLines = min(10, (t.Height-2*padding)/rowHeight(t.FontSize))
	return t
}

// parseColor accepts CSS-style RGB or RGBA hex only. RGBA alpha is opacity;
// ASS uses inverted alpha and BGR byte order.
func parseColor(s string) (string, bool, error) {
	if (len(s) != 7 && len(s) != 9) || s[0] != '#' {
		return "", false, ErrInvalid
	}
	for _, c := range s[1:] {
		if !strings.ContainsRune("0123456789abcdefABCDEF", c) {
			return "", false, ErrInvalid
		}
	}
	r, _ := strconv.ParseUint(s[1:3], 16, 8)
	g, _ := strconv.ParseUint(s[3:5], 16, 8)
	b, _ := strconv.ParseUint(s[5:7], 16, 8)
	a := uint64(255)
	if len(s) == 9 {
		a, _ = strconv.ParseUint(s[7:9], 16, 8)
	}
	return fmt.Sprintf("&H%02X%02X%02X%02X", 255-a, b, g, r), a == 0, nil
}

type layout struct {
	left, top, right, bottom int
	row                      int
	bottomAligned            bool
	font, background         string
	transparent              bool
	fontFamily               string
}

func (t Template) validate() (layout, error) {
	var l layout
	if !validCanvas(t.CanvasWidth, t.CanvasHeight) ||
		t.Width < 1 || t.Width > t.CanvasWidth || t.Height < 1 || t.Height > t.CanvasHeight ||
		t.X < 0 || t.X > t.CanvasWidth-t.Width || t.Y < 0 || t.Y > t.CanvasHeight-t.Height ||
		t.FontSize < 8 || t.FontSize > 256 || t.MaxLines < 1 || t.MaxLines > 32 ||
		t.MessageDurationMS < 100 || t.MessageDurationMS > 60000 ||
		t.TimestampOffsetMS < -maxOffsetMS || t.TimestampOffsetMS > maxOffsetMS ||
		t.RowSpacing < 0 || t.RowSpacing > 64 || t.FadeMS < 0 || t.FadeMS > 1000 ||
		t.FadeMS*2 > t.MessageDurationMS {
		return l, ErrInvalid
	}
	switch t.FontFamily {
	case "", "Arial":
		l.fontFamily = "Arial"
	case "Segoe UI", "Tahoma", "Verdana", "DejaVu Sans", "Noto Sans":
		l.fontFamily = t.FontFamily
	default:
		return l, ErrInvalid
	}
	l.row = rowHeight(t.FontSize) + t.RowSpacing
	if t.Width < 2*padding+t.FontSize || t.Height < 2*padding+l.row*t.MaxLines {
		return l, ErrInvalid
	}
	l.left, l.top = t.X, t.Y
	switch t.Position {
	case "top_left":
	case "top_right":
		l.left = t.CanvasWidth - t.X - t.Width
	case "bottom_left":
		l.top = t.CanvasHeight - t.Y - t.Height
		l.bottomAligned = true
	case "bottom_right":
		l.left = t.CanvasWidth - t.X - t.Width
		l.top = t.CanvasHeight - t.Y - t.Height
		l.bottomAligned = true
	default:
		return l, ErrInvalid
	}
	l.right, l.bottom = l.left+t.Width, l.top+t.Height
	var err error
	l.font, _, err = parseColor(t.FontColor)
	if err != nil {
		return l, err
	}
	l.background, l.transparent, err = parseColor(t.BackgroundColor)
	return l, err
}

// Validate checks the entire template before the caller creates an output file.
func (t Template) Validate() error {
	_, err := t.validate()
	return err
}

// literalText neutralizes every ASS escape/control introducer rather than
// relying on backslash escaping, which is not portable across ASS parsers.
// Fullwidth punctuation is intentionally substituted for braces/backslashes.
func literalText(s string) (string, bool) {
	var b strings.Builder
	n := 0
	for i, r := range s {
		if n == maxTextRunes-1 {
			_, size := utf8.DecodeRuneInString(s[i:])
			if i+size < len(s) {
				b.WriteRune('…')
				return b.String(), true
			}
		}
		n++
		switch r {
		case '\\':
			r = '＼'
		case '{':
			r = '｛'
		case '}':
			r = '｝'
		default:
			if unicode.IsControl(r) || r == '\u2028' || r == '\u2029' ||
				(r >= '\u202a' && r <= '\u202e') || (r >= '\u2066' && r <= '\u2069') {
				r = ' '
			}
		}
		b.WriteRune(r)
	}
	return b.String(), false
}

// ASS time is centiseconds. Starts round up, ends round down so subtitles
// never appear before their source timestamp or after the selected range.
func assTime(cs int64) string {
	return fmt.Sprintf("%d:%02d:%02d.%02d", cs/360000, cs/6000%60, cs/100%60, cs%100)
}

func writeHeader(w io.Writer, t Template, l layout) error {
	// The outline must use the same opacity as the glyph. Otherwise a fully
	// transparent RGBA font still renders a black outline in libass.
	outline := l.font[:4] + "000000"
	_, err := fmt.Fprintf(w, "[Script Info]\nScriptType: v4.00+\nPlayResX: %d\nPlayResY: %d\nWrapStyle: 2\nScaledBorderAndShadow: yes\n\n[V4+ Styles]\nFormat: Name, Fontname, Fontsize, PrimaryColour, SecondaryColour, OutlineColour, BackColour, Bold, Italic, Underline, StrikeOut, ScaleX, ScaleY, Spacing, Angle, BorderStyle, Outline, Shadow, Alignment, MarginL, MarginR, MarginV, Encoding\nStyle: Chat,%s,%d,%s,%s,%s,&H00000000,0,0,0,0,100,100,0,0,1,1,0,7,0,0,0,1\nStyle: Panel,Arial,8,%s,%s,&H00000000,&H00000000,0,0,0,0,100,100,0,0,1,0,0,7,0,0,0,1\n\n[Events]\nFormat: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text\n", t.CanvasWidth, t.CanvasHeight, l.fontFamily, t.FontSize, l.font, l.font, outline, l.background, l.background)
	return err
}

func dialogue(w io.Writer, layer int, start, end int64, style, text string) error {
	_, err := fmt.Fprintf(w, "Dialogue: %d,%s,%s,%s,,0,0,0,,%s\n", layer, assTime(start), assTime(end), style, text)
	return err
}

type slot struct {
	active     bool
	start, end int64
	sequence   int64
	text       string
	messageID  string
	graphics   []GraphicToken
}

func (l layout) rowTop(i int) int {
	if l.bottomAligned {
		return l.bottom - padding - (i+1)*l.row
	}
	return l.top + padding + i*l.row
}

func cursorGreater(a, b chat.Cursor) bool {
	return a.TimestampMS > b.TimestampMS || (a.TimestampMS == b.TimestampMS && a.ID > b.ID)
}

// Render writes a self-contained UTF-8 ASS script for messages in [start,end).
// Both bounds refer to the source video UTC interval, with millisecond
// precision. The display offset shifts those messages only; no messages from
// outside the selected archive range are included. Events are cropped to the
// video interval. The panel (if nontransparent) remains visible throughout.
// A full panel evicts the oldest still-visible row. Memory is bounded by one
// archive page, MaxLines slots and the writer buffer. No paths are accepted.
// A writer/source error or cancellation leaves partial output; discard it.
func Render(ctx context.Context, w io.Writer, store RangeSource, channel string, start, end time.Time, template Template) (Stats, error) {
	// Preserve the original API's millisecond normalization.
	if start.IsZero() || end.IsZero() {
		return Stats{}, ErrInvalid
	}
	start, end = time.UnixMilli(start.UnixMilli()).UTC(), time.UnixMilli(end.UnixMilli()).UTC()
	return RenderMapped(ctx, w, store, channel, TimelineMapping{ArchiveStart: start, ArchiveEnd: end, TimelineDurationMS: end.UnixMilli() - start.UnixMilli()}, template, chat.Filter{})
}

// RenderMapped writes local ASS for an explicitly mapped, unit-speed
// archive interval. Panel and text are clipped to the selected clip; no
// implicit history, gap filling, source stretching or adjacent-clip bleed.
func RenderMapped(ctx context.Context, w io.Writer, store RangeSource, channel string, mapping TimelineMapping, template Template, filter chat.Filter) (Stats, error) {
	var stats Stats
	l, err := template.validate()
	channel = strings.ToLower(channel)
	start, end := mapping.ArchiveStart, mapping.ArchiveEnd
	if err != nil || w == nil || store == nil || !channelPattern.MatchString(channel) ||
		mapping.Validate() != nil || mapping.TimelineDurationMS > maxRangeMS || filter.Validate() != nil {
		return stats, ErrInvalid
	}
	var filtered FilteredRangeSource
	if filter != (chat.Filter{}) {
		var ok bool
		filtered, ok = store.(FilteredRangeSource)
		if !ok {
			return stats, ErrInvalid
		}
	}
	startMS, endMS := start.UnixMilli(), end.UnixMilli()
	duration := endMS - startMS
	clipStart, clipEnd := mapping.TimelineStartMS, mapping.TimelineStartMS+duration
	if err := ctx.Err(); err != nil {
		return stats, err
	}
	// Match the archive's millisecond representation exactly.
	start, end = time.UnixMilli(startMS).UTC(), time.UnixMilli(endMS).UTC()
	bw := bufio.NewWriterSize(w, 16<<10)
	if err = writeHeader(bw, template, l); err != nil {
		return stats, err
	}
	if !l.transparent {
		panel := fmt.Sprintf("{\\an7\\pos(%d,%d)\\p1}m 0 0 l %d 0 %d %d 0 %d 0 0{\\p0}", l.left, l.top, template.Width, template.Width, template.Height, template.Height)
		if err = dialogue(bw, 0, (clipStart+9)/10, clipEnd/10, "Panel", panel); err != nil {
			return stats, err
		}
	}
	slots := make([]slot, template.MaxLines)
	flush := func(i int) error {
		s := slots[i]
		slots[i] = slot{}
		if !s.active {
			return nil
		}
		if s.end <= s.start {
			stats.Skipped++
			return nil
		}
		y := l.rowTop(i)
		fade := ""
		if ms := min(template.FadeMS, (s.end-s.start)*5); ms > 0 {
			fade = fmt.Sprintf("\\fad(%d,%d)", ms, ms)
		}
		text := fmt.Sprintf("{\\an7\\q2\\pos(%d,%d)\\clip(%d,%d,%d,%d)%s}%s",
			l.left+padding, y, l.left+padding, y, l.right-padding, y+l.row, fade, s.text)
		if err := dialogue(bw, 1, s.start, s.end, "Chat", text); err != nil {
			return err
		}
		stats.Rendered++
		return nil
	}
	var cursor chat.Cursor
	for {
		if err := ctx.Err(); err != nil {
			return stats, err
		}
		var items []chat.Positioned
		var next *chat.Cursor
		var err error
		if filtered != nil {
			items, next, err = filtered.RangeFiltered(ctx, channel, start, end, cursor, pageSize, filter)
		} else {
			items, next, err = store.Range(ctx, channel, start, end, cursor, pageSize)
		}
		if err != nil {
			return stats, err
		}
		if len(items) > pageSize {
			return stats, fmt.Errorf("%w: oversized archive page", ErrInvalid)
		}
		last := cursor
		for _, m := range items {
			if err := ctx.Err(); err != nil {
				return stats, err
			}
			ms := m.Timestamp.UnixMilli()
			key := chat.Cursor{TimestampMS: ms, ID: m.ID}
			if m.Channel != channel || m.ID == "" || ms < startMS || ms >= endMS || !cursorGreater(key, last) || !filter.Matches(m.Message) {
				return stats, fmt.Errorf("%w: unordered or out-of-range archive page", ErrInvalid)
			}
			last = key
			stats.Seen++
			if stats.Seen > maxRenderMessages {
				return stats, fmt.Errorf("%w: chat message limit exceeded; select a shorter range", ErrInvalid)
			}
			rawStart := clipStart + ms - startMS + template.TimestampOffsetMS
			rawEnd := rawStart + template.MessageDurationMS
			// Ceil nonnegative start, floor end. Cropping prevents overflow
			// into the preceding or following clip.
			from := (max(clipStart, rawStart) + 9) / 10
			to := min(clipEnd, rawEnd) / 10
			if to <= from {
				stats.Skipped++
				continue
			}
			for i := range slots {
				if slots[i].active && slots[i].end <= from {
					if err := flush(i); err != nil {
						return stats, err
					}
				}
			}
			free, oldest := -1, -1
			for i, s := range slots {
				if !s.active {
					if free < 0 {
						free = i
					}
				} else if oldest < 0 || s.sequence < slots[oldest].sequence {
					oldest = i
				}
			}
			if free < 0 {
				free = oldest
				slots[free].end = from
				stats.Replaced++
				if err := flush(free); err != nil {
					return stats, err
				}
			}
			raw, badges, emotes := messageText(m.Message, template)
			stats.BadgeLabels += int64(badges)
			stats.EmoteLabels += int64(emotes)
			plain, truncated := literalText(raw)
			if truncated {
				stats.TextTruncated++
			}
			slots[free] = slot{active: true, start: from, end: to, sequence: stats.Seen, text: plain}
		}
		if next == nil {
			break
		}
		if len(items) == 0 || *next != last || !cursorGreater(*next, cursor) {
			return stats, fmt.Errorf("%w: invalid archive cursor", ErrInvalid)
		}
		cursor = *next
	}
	for i := range slots {
		if err := ctx.Err(); err != nil {
			return stats, err
		}
		if err := flush(i); err != nil {
			return stats, err
		}
	}
	if err := bw.Flush(); err != nil {
		return stats, err
	}
	return stats, nil
}
