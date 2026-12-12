package chatrender

import (
	"bytes"
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/chat"
)

func TestP1GraphicsExactMetadataRailsAndTextFallback(t *testing.T) {
	ctx := context.Background()
	s, err := chat.Open(ctx, filepath.Join(t.TempDir(), "chat.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	msg := chat.Message{
		Channel: "fixture", ID: "one", Username: "viewer", Content: "Kappa",
		Timestamp: start.Add(100 * time.Millisecond), Source: "imported",
		Badges: json.RawMessage(`[{"badge_id":"9007199254740993","type":"moderator"}]`),
		Emotes: json.RawMessage(`[{"emote_id":"9007199254740995","positions":[{"s":0,"e":5}]}]`),
	}
	if _, err = s.Append(ctx, msg); err != nil {
		t.Fatal(err)
	}
	profile := &GraphicsProfile{Version: GraphicsProfileVersion, Mappings: []GraphicMapping{
		{Kind: "badge", MetadataID: "9007199254740993", AssetID: strings.Repeat("a", 32), SHA256: strings.Repeat("b", 64), WidthPx: 16, HeightPx: 16},
		{Kind: "emote", MetadataID: "9007199254740995", AssetID: strings.Repeat("c", 32), SHA256: strings.Repeat("d", 64), WidthPx: 24, HeightPx: 24},
	}}
	template := DefaultTemplate(1280, 720)
	mapping := TimelineMapping{ArchiveStart: start, ArchiveEnd: start.Add(time.Second), TimelineDurationMS: 1000}
	renderer, err := NewWindowRendererWithGraphics(s, "fixture", mapping, template, chat.Filter{}, profile)
	if err != nil {
		t.Fatal(err)
	}
	var ass bytes.Buffer
	stats, placements, err := renderer.RenderWindowWithGraphics(ctx, &ass, Window{StartMS: 0, EndMS: 1000})
	if err != nil {
		t.Fatal(err)
	}
	if stats.BadgeGraphics != 1 || stats.EmoteGraphics != 1 || len(placements) != 2 {
		t.Fatalf("graphics stats %+v placements %+v", stats, placements)
	}
	if placements[0].Kind != "badge" || placements[0].MetadataID != "9007199254740993" ||
		placements[1].Kind != "emote" || placements[1].MetadataID != "9007199254740995" ||
		placements[0].StartMS != 100 || placements[0].EndMS != 1000 ||
		placements[1].StartMS != 100 || placements[1].EndMS != 1000 {
		t.Fatalf("wrong placement order/timing %+v", placements)
	}
	if strings.Contains(ass.String(), "[badge: moderator]") || strings.Contains(ass.String(), "[emote: 9007199254740995]") {
		t.Fatalf("mapped graphic still duplicated as metadata label: %s", ass.String())
	}
	if strings.Contains(ass.String(), "Kappa") {
		t.Fatalf("mapped emote text was not replaced: %s", ass.String())
	}
	// An unsupported position range leaves the original text and label as a
	// fallback, even though the exact metadata ID has a local asset mapping.
	msg.ID = "two"
	msg.Timestamp = start.Add(200 * time.Millisecond)
	msg.Emotes = json.RawMessage(`[{"emote_id":"9007199254740995","positions":[{"s":0,"e":99}]}]`)
	if _, err = s.Append(ctx, msg); err != nil {
		t.Fatal(err)
	}
	renderer, err = NewWindowRendererWithGraphics(s, "fixture", mapping, template, chat.Filter{}, profile)
	if err != nil {
		t.Fatal(err)
	}
	ass.Reset()
	stats, placements, err = renderer.RenderWindowWithGraphics(ctx, &ass, Window{StartMS: 0, EndMS: 1000})
	if err != nil {
		t.Fatal(err)
	}
	if stats.EmoteGraphics != 1 || len(placements) != 3 {
		t.Fatalf("invalid position affected valid first message %+v %+v", stats, placements)
	}
	if !strings.Contains(ass.String(), "Kappa") || !strings.Contains(ass.String(), "[emote: 9007199254740995]") {
		t.Fatalf("unsupported position lost textual fallback: %s", ass.String())
	}
}

func TestP1GraphicsProfileAndRendererRejectAmbiguousOrUnsafeMapping(t *testing.T) {
	base := GraphicMapping{Kind: "emote", MetadataID: "42", AssetID: strings.Repeat("a", 32), SHA256: strings.Repeat("b", 64), WidthPx: 24, HeightPx: 24}
	for _, p := range []GraphicsProfile{
		{Version: 2, Mappings: []GraphicMapping{base}},
		{Version: 1, Mappings: []GraphicMapping{base, base}},
		{Version: 1, Mappings: []GraphicMapping{{Kind: "badge", MetadataID: "42", AssetID: "../asset", SHA256: strings.Repeat("b", 64), WidthPx: 24, HeightPx: 24}}},
		{Version: 1, Mappings: []GraphicMapping{{Kind: "emote", MetadataID: "42", AssetID: strings.Repeat("a", 32), SHA256: strings.Repeat("b", 64), WidthPx: 128, HeightPx: 24}}},
	} {
		if err := p.Validate(); err == nil {
			t.Fatalf("unsafe profile accepted %+v", p)
		}
	}
	p := GraphicsProfile{Version: 1, Mappings: []GraphicMapping{base}}
	a, err := p.Fingerprint()
	if err != nil {
		t.Fatal(err)
	}
	p.Mappings[0].MetadataID = "43"
	b, err := p.Fingerprint()
	if err != nil || a == b {
		t.Fatalf("profile identity did not change %s %s %v", a, b, err)
	}
	template := DefaultTemplate(320, 180)
	p.Mappings = append(p.Mappings, GraphicMapping{Kind: "badge", MetadataID: "7", AssetID: strings.Repeat("e", 32), SHA256: strings.Repeat("f", 64), WidthPx: 48, HeightPx: 48})
	if err = p.ValidateForTemplate(template); err == nil {
		t.Fatal("insufficient chat gutter accepted")
	}
}

func TestP1GraphicsHideAndAmbiguousByteRangesPreserveText(t *testing.T) {
	p := &GraphicsProfile{Version: 1, Mappings: []GraphicMapping{
		{Kind: "badge", MetadataID: "1", AssetID: strings.Repeat("a", 32), SHA256: strings.Repeat("b", 64), WidthPx: 16, HeightPx: 16},
		{Kind: "emote", MetadataID: "2", AssetID: strings.Repeat("c", 32), SHA256: strings.Repeat("d", 64), WidthPx: 16, HeightPx: 16},
		{Kind: "emote", MetadataID: "3", AssetID: strings.Repeat("e", 32), SHA256: strings.Repeat("f", 64), WidthPx: 16, HeightPx: 16},
	}}
	tpl := DefaultTemplate(1280, 720)
	m := chat.Message{Username: "viewer", Content: "\u00e9A\u00e9B",
		Badges: json.RawMessage(`[{"badge_id":1,"type":"moderator"}]`),
		Emotes: json.RawMessage(`[{"emote_id":3,"positions":[{"s":3,"e":5}]},{"emote_id":2,"positions":[{"s":0,"e":2}]}]`)}
	tokens := extractGraphicTokens(m, p, tpl)
	if len(tokens) != 3 || tokens[1].MetadataID != "2" || tokens[2].MetadataID != "3" {
		t.Fatalf("unexpected source ordering %+v", tokens)
	}
	raw, _, _ := textWithoutMappedGraphics(m, tpl, p, tokens)
	if raw != "viewer:  A B" {
		t.Fatalf("incorrect descending UTF-8 replacement %q", raw)
	}
	// Hide controls suppress images and their labels without deleting text.
	hidden := tpl
	hidden.HideBadges, hidden.HideEmotes = true, true
	if tokens = extractGraphicTokens(m, p, hidden); len(tokens) != 0 {
		t.Fatal("hidden graphics emitted")
	}
	raw, _, _ = textWithoutMappedGraphics(m, hidden, p, tokens)
	if raw != "viewer: "+m.Content {
		t.Fatalf("hidden graphic altered content %q", raw)
	}
	if l, r, _, _ := profileRails(p, hidden); l != 0 || r != 0 {
		t.Fatal("hidden graphics consumed gutters")
	}
	for _, bad := range []string{
		`[{"emote_id":2,"positions":[{"s":0,"e":3}]},{"emote_id":3,"positions":[{"s":2,"e":5}]}]`,
		`[{"emote_id":2,"emote_id":3,"positions":[{"s":0,"e":2}]}]`,
		`[{"emote_id":2,"positions":[{"s":1,"e":2}]}]`,
		`[{"emote_id":2,"positions":[{"e":2}]}]`,
		`[{"emote_id":2,"positions":[{"s":0,"e":2},{"s":3,"e":999}]}]`,
	} {
		m.Emotes = json.RawMessage(bad)
		tokens = extractGraphicTokens(m, p, tpl)
		if countGraphicKind(tokens, "emote") != 0 {
			t.Fatalf("ambiguous emote accepted: %s", bad)
		}
		raw, _, _ = textWithoutMappedGraphics(m, tpl, p, tokens)
		if !strings.Contains(raw, m.Content) {
			t.Fatalf("fallback deleted source text %q", raw)
		}
	}
}
