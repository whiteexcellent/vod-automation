package chatrender

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/chat"
)

const MaxWindowMS = int64(10 * time.Minute / time.Millisecond)

// Window is a half-open interval in global timeline milliseconds. The ASS
// produced for it is local to StartMS, not to the selected source archive.
type Window struct {
	StartMS int64 `json:"start_ms"`
	EndMS   int64 `json:"end_ms"`
}

func (w Window) Validate(duration int64) error {
	if w.StartMS < 0 || w.EndMS <= w.StartMS || w.EndMS > duration ||
		w.EndMS-w.StartMS > MaxWindowMS || w.StartMS%10 != 0 ||
		(w.EndMS != duration && w.EndMS%10 != 0) {
		return ErrInvalid
	}
	return nil
}

// ValidateFrameWindow requires the exact intersection of the engine's
// integer-millisecond frame grid and ASS's centisecond grid. Never round
// either requested endpoint, even at the end of the document. The full
// document may be frame-aligned without being centisecond-aligned; only
// the actual chat range must use both grids.
func ValidateFrameWindow(w Window, durationMS int64, fps int) error {
	switch fps {
	case 24, 25, 30, 50, 60:
	default:
		return ErrInvalid
	}
	if durationMS <= 0 || durationMS > MaxTimelineMS || w.Validate(durationMS) != nil ||
		durationMS*int64(fps)%1000 != 0 || w.EndMS%10 != 0 ||
		w.StartMS*int64(fps)%1000 != 0 || w.EndMS*int64(fps)%1000 != 0 {
		return ErrInvalid
	}
	return nil
}

// WindowStats are not full-archive counts. Scanned counts newly processed
// candidate messages; LookaheadScanned counts read-only repeated observations
// used to determine event endings. Fragments counts ASS text dialogues, not
// distinct messages (one message can cross a cut). Coverage is independent.
type WindowStats struct {
	Scanned          int64 `json:"scanned"`
	LookaheadScanned int64 `json:"lookahead_scanned"`
	Fragments        int64 `json:"fragments"`
	CarriedFragments int64 `json:"carried_fragments"`
	Replaced         int64 `json:"replaced"`
	Skipped          int64 `json:"skipped"`
	TextTruncated    int64 `json:"text_truncated"`
	BadgeLabels      int64 `json:"badge_labels"`
	EmoteLabels      int64 `json:"emote_labels"`
	BadgeGraphics    int64 `json:"badge_graphics,omitempty"`
	EmoteGraphics    int64 `json:"emote_graphics,omitempty"`
	GraphicFallbacks int64 `json:"graphic_fallbacks,omitempty"`
}

type windowState struct {
	nextArchiveMS int64
	sequence      int64
	slots         []slot
}

// WindowRenderer is a sequential state machine. Supply a consistent
// ArchiveReader from WithArchiveSnapshot for the entire preparation; do
// not reuse it across independent archive snapshots. No FFmpeg process
// or file path belongs to this state machine. Not concurrency-safe.
type WindowRenderer struct {
	source         RangeSource
	filtered       FilteredRangeSource
	channel        string
	mapping        TimelineMapping
	template       Template
	layout         layout
	filter         chat.Filter
	graphics       *GraphicsProfile
	strictGraphics bool
	badgeRailWidth int
	emoteRailWidth int
	badgeStep      int
	emoteStep      int
	state          windowState
	nextWindowMS   int64
	failed         bool
}

func NewWindowRenderer(source RangeSource, channel string, mapping TimelineMapping, template Template, filter chat.Filter) (*WindowRenderer, error) {
	return NewWindowRendererWithGraphics(source, channel, mapping, template, filter, nil)
}

// NewStrictWindowRendererWithGraphics is reserved for the versioned semantic
// plan. Every visible metadata item must have a valid authorized mapping.
func NewStrictWindowRendererWithGraphics(source RangeSource, channel string, mapping TimelineMapping, template Template, filter chat.Filter, graphics *GraphicsProfile) (*WindowRenderer, error) {
	if graphics == nil {
		return nil, ErrInvalid
	}
	r, err := NewWindowRendererWithGraphics(source, channel, mapping, template, filter, graphics)
	if err != nil {
		return nil, err
	}
	r.strictGraphics = true
	return r, nil
}

func NewWindowRendererWithGraphics(source RangeSource, channel string, mapping TimelineMapping, template Template, filter chat.Filter, graphics *GraphicsProfile) (*WindowRenderer, error) {
	l, err := template.validate()
	channel = strings.ToLower(channel)
	if source == nil || err != nil || mapping.Validate() != nil || filter.Validate() != nil || !channelPattern.MatchString(channel) {
		return nil, ErrInvalid
	}
	if err = graphics.ValidateForTemplate(template); err != nil {
		return nil, err
	}
	r := &WindowRenderer{source: source, channel: channel, mapping: mapping, template: template, layout: l, filter: filter, graphics: graphics}
	if graphics != nil {
		copyProfile := *graphics
		copyProfile.Mappings = append([]GraphicMapping(nil), graphics.Mappings...)
		r.graphics = &copyProfile
	}
	r.badgeRailWidth, r.emoteRailWidth, r.badgeStep, r.emoteStep = profileRails(r.graphics, template)
	if filter != (chat.Filter{}) {
		var ok bool
		r.filtered, ok = source.(FilteredRangeSource)
		if !ok {
			return nil, ErrInvalid
		}
	}
	// Messages ending before the first possible visible centisecond need
	// not be read, even with a very large negative display offset.
	a := mapping.ArchiveStart.UnixMilli()
	clipStartCS := (mapping.TimelineStartMS + 9) / 10
	earliest := a + (clipStartCS+1)*10 - mapping.TimelineStartMS - template.TimestampOffsetMS - template.MessageDurationMS
	r.state = windowState{nextArchiveMS: min(mapping.ArchiveEnd.UnixMilli(), max(a, earliest)), slots: make([]slot, template.MaxLines)}
	return r, nil
}

func (r *WindowRenderer) clipBounds() (int64, int64) {
	a := r.mapping.TimelineStartMS
	return a, a + r.mapping.ArchiveEnd.UnixMilli() - r.mapping.ArchiveStart.UnixMilli()
}

// archiveUpper returns an exclusive archive-millisecond bound for
// messages whose rounded display start precedes boundaryCS.
func (r *WindowRenderer) archiveUpper(boundaryCS int64) int64 {
	clipStart, clipEnd := r.clipBounds()
	boundaryCS = min(boundaryCS, clipEnd/10)
	if (clipStart+9)/10 >= boundaryCS {
		return r.mapping.ArchiveStart.UnixMilli()
	}
	lastRawStart := (boundaryCS - 1) * 10
	return min(r.mapping.ArchiveEnd.UnixMilli(), max(r.mapping.ArchiveStart.UnixMilli(),
		r.mapping.ArchiveStart.UnixMilli()+lastRawStart-clipStart-r.template.TimestampOffsetMS+1))
}

// advance reads only an indexed archive range. The lookahead simulation
// skips metadata/text for future-only slots, retaining bounded state.
func (r *WindowRenderer) advance(ctx context.Context, s *windowState, boundaryCS int64, lookahead bool, stats *WindowStats, emit func(int, slot) error) error {
	upper := r.archiveUpper(boundaryCS)
	lower := s.nextArchiveMS
	if upper <= lower {
		return nil
	}
	start, end := time.UnixMilli(lower).UTC(), time.UnixMilli(upper).UTC()
	clipStart, clipEnd := r.clipBounds()
	var cursor chat.Cursor
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		var page []chat.Positioned
		var next *chat.Cursor
		var err error
		if r.filtered != nil {
			page, next, err = r.filtered.RangeFiltered(ctx, r.channel, start, end, cursor, pageSize, r.filter)
		} else {
			page, next, err = r.source.Range(ctx, r.channel, start, end, cursor, pageSize)
		}
		if err != nil {
			return err
		}
		if len(page) > pageSize {
			return ErrInvalid
		}
		last := cursor
		for _, m := range page {
			if err = ctx.Err(); err != nil {
				return err
			}
			ms := m.Timestamp.UnixMilli()
			key := chat.Cursor{TimestampMS: ms, ID: m.ID}
			if m.Channel != r.channel || m.ID == "" || ms < lower || ms >= upper || !cursorGreater(key, last) || !r.filter.Matches(m.Message) {
				return ErrInvalid
			}
			last = key
			if lookahead {
				stats.LookaheadScanned++
			} else {
				stats.Scanned++
			}
			if stats.Scanned+stats.LookaheadScanned > maxRenderMessages {
				return fmt.Errorf("%w: chat window message limit exceeded", ErrInvalid)
			}
			rawStart := clipStart + ms - r.mapping.ArchiveStart.UnixMilli() + r.template.TimestampOffsetMS
			from := (max(clipStart, rawStart) + 9) / 10
			to := min(clipEnd, rawStart+r.template.MessageDurationMS) / 10
			if from >= boundaryCS {
				return ErrInvalid
			}
			if to <= from {
				if !lookahead {
					stats.Skipped++
				}
				continue
			}
			for i := range s.slots {
				if s.slots[i].active && s.slots[i].end <= from {
					if err = emit(i, s.slots[i]); err != nil {
						return err
					}
					s.slots[i] = slot{}
				}
			}
			free, oldest := -1, -1
			for i, v := range s.slots {
				if !v.active {
					if free < 0 {
						free = i
					}
				} else if oldest < 0 || v.sequence < s.slots[oldest].sequence {
					oldest = i
				}
			}
			if free < 0 {
				free = oldest
				evicted := s.slots[free]
				evicted.end = from
				if !lookahead {
					stats.Replaced++
				}
				if err = emit(free, evicted); err != nil {
					return err
				}
			}
			text := ""
			var tokens []GraphicToken
			if r.graphics != nil && !lookahead {
				if r.strictGraphics {
					tokens, err = extractStrictGraphicTokens(m.Message, r.graphics, r.template)
					if err != nil {
						return err
					}
				} else {
					tokens = extractGraphicTokens(m.Message, r.graphics, r.template)
				}
			}
			if !lookahead {
				var raw string
				var badges, emotes int
				if r.graphics != nil {
					raw, badges, emotes = textWithoutMappedGraphics(m.Message, r.template, r.graphics, tokens)
				} else {
					raw, badges, emotes = messageText(m.Message, r.template)
				}
				stats.BadgeLabels += int64(badges)
				stats.EmoteLabels += int64(emotes)
				stats.BadgeGraphics += int64(countGraphicKind(tokens, "badge"))
				stats.EmoteGraphics += int64(countGraphicKind(tokens, "emote"))
				var truncated bool
				text, truncated = literalText(raw)
				if truncated {
					stats.TextTruncated++
				}
			}
			s.sequence++
			s.slots[free] = slot{active: true, start: from, end: to, sequence: s.sequence, text: text, messageID: m.ID, graphics: tokens}
		}
		if next == nil {
			break
		}
		if len(page) == 0 || *next != last || !cursorGreater(*next, cursor) {
			return ErrInvalid
		}
		cursor = *next
	}
	s.nextArchiveMS = upper
	return nil
}

// fragmentFade expresses the original event's fade relative to the clipped
// fragment's local start. Negative fade phase timestamps are intentional:
// clipping an active event must not restart its fade-in at a segment cut.
func fragmentFade(s slot, from, to int64, fadeMS int64) string {
	ms := min(fadeMS, (s.end-s.start)*5)
	if ms <= 0 {
		return ""
	}
	if from == s.start && to == s.end {
		return fmt.Sprintf("\\fad(%d,%d)", ms, ms)
	}
	a, b := (s.start-from)*10, (s.end-from)*10
	return fmt.Sprintf("\\fade(255,0,255,%d,%d,%d,%d)", a, a+ms, b-ms, b)
}

// RenderWindow prepares the next contiguous segment. The first starts at
// zero. If an output or read fails, discard that output and this session.
// A bounded lookahead determines true eviction/end for rows crossing the
// boundary without committing future state or keeping future messages.
func (r *WindowRenderer) RenderWindow(ctx context.Context, w io.Writer, window Window) (stats WindowStats, err error) {
	if r != nil && r.graphics != nil {
		return stats, ErrInvalid
	}
	stats, _, err = r.RenderWindowWithGraphics(ctx, w, window)
	return stats, err
}

// AdvanceWindow replays exactly the same row allocation/eviction state for
// a discarded prefix, without writing ASS or allocating graphic fragments.
// The regular renderer's lookahead never commits future state, so it is
// unnecessary here. A later range retains the original event fade phase.
func (r *WindowRenderer) AdvanceWindow(ctx context.Context, window Window) (stats WindowStats, err error) {
	if r == nil || r.failed || window.StartMS != r.nextWindowMS || window.Validate(r.mapping.TimelineDurationMS) != nil {
		return stats, ErrInvalid
	}
	defer func() {
		if err != nil {
			r.failed = true
		}
	}()
	if err = ctx.Err(); err != nil {
		return stats, err
	}
	toCS := window.EndMS / 10
	if err = r.advance(ctx, &r.state, toCS, false, &stats, func(int, slot) error { return nil }); err != nil {
		return stats, err
	}
	for i, s := range r.state.slots {
		if s.active && s.end <= toCS {
			r.state.slots[i] = slot{}
		}
	}
	if err = ctx.Err(); err != nil {
		return stats, err
	}
	r.nextWindowMS = window.EndMS
	return stats, nil
}

// RenderWindowWithGraphics returns deterministic image placements for the
// same row/eviction/fade state used by ASS. Callers must freeze the returned
// placements and compose them as one transparent video overlay. The text
// renderer reserves left badge and right emote gutters; unmatched metadata
// remains in the original textual fallback.
func (r *WindowRenderer) RenderWindowWithGraphics(ctx context.Context, w io.Writer, window Window) (stats WindowStats, placements []GraphicPlacement, err error) {
	if r == nil || r.failed || w == nil || window.StartMS != r.nextWindowMS || window.Validate(r.mapping.TimelineDurationMS) != nil {
		return stats, nil, ErrInvalid
	}
	defer func() {
		if err != nil {
			r.failed = true
		}
	}()
	if err = ctx.Err(); err != nil {
		return stats, nil, err
	}
	fromCS, toCS := window.StartMS/10, window.EndMS/10
	bw := bufio.NewWriterSize(w, 16<<10)
	if err = writeHeader(bw, r.template, r.layout); err != nil {
		return stats, nil, err
	}
	clipStart, clipEnd := r.clipBounds()
	panelStart, panelEnd := max(fromCS, (clipStart+9)/10), min(toCS, clipEnd/10)
	if !r.layout.transparent && panelEnd > panelStart {
		l, t := r.layout, r.template
		panel := fmt.Sprintf("{\\an7\\pos(%d,%d)\\p1}m 0 0 l %d 0 %d %d 0 %d 0 0{\\p0}", l.left, l.top, t.Width, t.Width, t.Height, t.Height)
		if err = dialogue(bw, 0, panelStart-fromCS, panelEnd-fromCS, "Panel", panel); err != nil {
			return stats, nil, err
		}
	}
	emit := func(i int, s slot) error {
		a, b := max(fromCS, s.start), min(toCS, s.end)
		if !s.active || b <= a {
			return nil
		}
		l := r.layout
		y := l.rowTop(i)
		textLeft := l.left + padding + r.badgeRailWidth
		textRight := l.right - padding - r.emoteRailWidth
		text := fmt.Sprintf("{\\an7\\q2\\pos(%d,%d)\\clip(%d,%d,%d,%d)%s}%s", textLeft, y, textLeft, y, textRight, y+l.row, fragmentFade(s, a, b, r.template.FadeMS), s.text)
		if e := dialogue(bw, 1, a-fromCS, b-fromCS, "Chat", text); e != nil {
			return e
		}
		badgeIndex, emoteIndex := 0, 0
		for _, token := range s.graphics {
			x := 0
			switch token.Kind {
			case "badge":
				x = l.left + padding + badgeIndex*r.badgeStep
				badgeIndex++
			case "emote":
				x = l.right - padding - r.emoteRailWidth + emoteIndex*r.emoteStep
				emoteIndex++
			default:
				continue
			}
			if x < l.left || x+token.Mapping.WidthPx > l.right || token.Mapping.HeightPx > l.row {
				return ErrInvalid
			}
			placements = append(placements, GraphicPlacement{
				Kind: token.Kind, MetadataID: token.MetadataID, AssetID: token.Mapping.AssetID,
				SHA256: token.Mapping.SHA256, WidthPx: token.Mapping.WidthPx, HeightPx: token.Mapping.HeightPx,
				X: x, Y: y + (l.row-token.Mapping.HeightPx)/2,
				StartMS: (a - fromCS) * 10, EndMS: (b - fromCS) * 10, MessageID: s.messageID,
				EventStartMS: (s.start - fromCS) * 10, EventEndMS: (s.end - fromCS) * 10,
				FadeMS: min(r.template.FadeMS, (s.end-s.start)*5),
			})
			if len(placements) > MaxGraphicPlacementsPerWindow {
				return ErrGraphicLimit
			}
		}
		stats.Fragments++
		if s.start < fromCS {
			stats.CarriedFragments++
		}
		return nil
	}
	if err = r.advance(ctx, &r.state, toCS, false, &stats, emit); err != nil {
		return stats, nil, err
	}
	var horizon int64
	for i, s := range r.state.slots {
		if !s.active {
			continue
		}
		if s.end <= toCS {
			if err = emit(i, s); err != nil {
				return stats, nil, err
			}
			r.state.slots[i] = slot{}
		} else {
			horizon = max(horizon, s.end)
		}
	}
	if horizon > toCS {
		probe := r.state
		probe.slots = append([]slot(nil), r.state.slots...)
		if err = r.advance(ctx, &probe, horizon, true, &stats, emit); err != nil {
			return stats, nil, err
		}
		for i, s := range probe.slots {
			if err = emit(i, s); err != nil {
				return stats, nil, err
			}
		}
	}
	if err = bw.Flush(); err != nil {
		return stats, nil, err
	}
	if err = ctx.Err(); err != nil {
		return stats, nil, err
	}
	r.nextWindowMS = window.EndMS
	return stats, placements, nil
}
