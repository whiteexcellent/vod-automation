package chatrender

import (
	"bytes"
	"encoding/json"
	"errors"

	"github.com/whiteexcellent/vod-automation/internal/chat"
)

var ErrGraphicUnsupported = errors.New("visible chat graphic metadata is unsupported or lacks an approved local mapping")

// The semantic full-render mode cannot silently substitute text for graphics.
// Leave the historical renderer and its explicitly documented fallback intact.
func extractStrictGraphicTokens(m chat.Message, p *GraphicsProfile, t Template) ([]GraphicToken, error) {
	var out []GraphicToken
	for _, kind := range []struct {
		name, field string
		raw         json.RawMessage
		hidden      bool
		limit       int
	}{
		{"badge", "badge_id", m.Badges, t.HideBadges, MaxGraphicBadgesPerMessage},
		{"emote", "emote_id", m.Emotes, t.HideEmotes, MaxGraphicEmotesPerMessage},
	} {
		if kind.hidden {
			continue
		}
		raw := bytes.TrimSpace(kind.raw)
		if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
			continue
		}
		items := graphicItems(raw)
		if items == nil {
			return nil, ErrGraphicUnsupported
		}
		count := 0
		seen := make(map[string]bool, len(items))
		for _, item := range items {
			obj, ok := graphicObject(item)
			if !ok {
				return nil, ErrGraphicUnsupported
			}
			id, ok := exactMetadataID(obj[kind.field])
			if !ok || seen[id] {
				return nil, ErrGraphicUnsupported
			}
			if _, ok = p.Mapping(kind.name, id); !ok {
				return nil, ErrGraphicUnsupported
			}
			seen[id] = true
			n := 1
			if kind.name == "emote" {
				var positions []json.RawMessage
				if json.Unmarshal(obj["positions"], &positions) != nil || len(positions) == 0 {
					return nil, ErrGraphicUnsupported
				}
				n = len(positions)
			}
			if n > kind.limit-count {
				return nil, ErrGraphicUnsupported
			}
			count += n
		}
		tokens := extractGraphicKind(m, p, kind.name, items)
		if len(tokens) != count {
			return nil, ErrGraphicUnsupported
		}
		out = append(out, tokens...)
	}
	return out, nil
}
