package chatrender

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/chat"
)

func TestP1MappedChatFilterMetadataAndClipping(t *testing.T) {
	ctx := context.Background()
	s, err := chat.Open(ctx, filepath.Join(t.TempDir(), "chat.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	m := chat.Message{Channel: "example", ID: "a", Username: "u", Content: "hello {\\an9}", Timestamp: start.Add(50 * time.Millisecond), Source: "imported",
		Badges: json.RawMessage(`[{"type":"moderator","image_url":"https://invalid.test/evil"},{"type":"{\\p1}"}]`),
		Emotes: json.RawMessage(`[{"emote_id":"1234","url":"https://invalid.test/emote"},{"name":"https://invalid.test/not-a-label"}]`)}
	if _, err = s.Append(ctx, m); err != nil {
		t.Fatal(err)
	}
	m.ID = "b"
	m.Username = "other"
	m.Content = "excluded"
	if _, err = s.Append(ctx, m); err != nil {
		t.Fatal(err)
	}
	m.ID = "c"
	m.Username = "u"
	m.Timestamp = start.Add(2 * time.Second)
	m.Content = "hello outside"
	if _, err = s.Append(ctx, m); err != nil {
		t.Fatal(err)
	}
	tt := testTemplate()
	tt.TimestampOffsetMS = -100
	mapping := TimelineMapping{ArchiveStart: start, ArchiveEnd: start.Add(2 * time.Second), TimelineStartMS: 3000, TimelineDurationMS: 8000}
	var out bytes.Buffer
	stats, err := RenderMapped(ctx, &out, s, "example", mapping, tt, chat.Filter{Username: "u", Text: "hello"})
	if err != nil || stats.Seen != 1 || stats.Rendered != 1 || stats.BadgeLabels != 1 || stats.EmoteLabels != 1 {
		t.Fatalf("stats %+v %v", stats, err)
	}
	text := out.String()
	for _, want := range []string{"Dialogue: 0,0:00:03.00,0:00:05.00,Panel", "Dialogue: 1,0:00:03.00,0:00:03.95,Chat", "[badge: moderator] u: hello ｛＼an9｝ [emote: 1234]"} {
		if !strings.Contains(text, want) {
			t.Fatalf("missing %q in %s", want, text)
		}
	}
	for _, bad := range []string{"https://invalid.test", "excluded", "outside", "{\\an9}"} {
		if strings.Contains(text, bad) {
			t.Fatalf("unsafe/unselected text %q", bad)
		}
	}
	tt.HideBadges = true
	tt.HideEmotes = true
	out.Reset()
	stats, err = RenderMapped(ctx, &out, s, "example", mapping, tt, chat.Filter{Username: "u"})
	if err != nil || stats.BadgeLabels != 0 || stats.EmoteLabels != 0 || strings.Contains(out.String(), "[badge:") {
		t.Fatalf("hidden annotations %+v %v", stats, err)
	}
	for _, bad := range []TimelineMapping{
		{ArchiveStart: start.Add(time.Nanosecond), ArchiveEnd: mapping.ArchiveEnd, TimelineStartMS: 3000, TimelineDurationMS: 8000},
		{ArchiveStart: start, ArchiveEnd: mapping.ArchiveEnd, TimelineStartMS: 7000, TimelineDurationMS: 8000},
		{ArchiveStart: start, ArchiveEnd: mapping.ArchiveEnd, TimelineStartMS: -1, TimelineDurationMS: 8000},
	} {
		out.Reset()
		_, e := RenderMapped(ctx, &out, s, "example", bad, tt, chat.Filter{})
		if !errors.Is(e, ErrInvalid) || out.Len() != 0 {
			t.Fatalf("bad mapping %+v %v", bad, e)
		}
	}
}
