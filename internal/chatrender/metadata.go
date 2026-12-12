package chatrender

import (
	"encoding/json"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/whiteexcellent/vod-automation/internal/chat"
)

// Only display text from known metadata fields. All URL/image/position
// fields are ignored. No graphical badge/emote or external request is
// supported. Label counts and lengths are intentionally bounded.
func metadataLabels(raw json.RawMessage, badge bool) []string {
	if len(raw) == 0 || len(raw) > 96<<10 || !utf8.Valid(raw) {
		return nil
	}
	var items []json.RawMessage
	if json.Unmarshal(raw, &items) != nil {
		return nil
	}
	limit := 8
	if badge {
		limit = 4
	}
	out := make([]string, 0, limit)
	for _, item := range items {
		if len(out) >= limit {
			break
		}
		var obj struct {
			Type string          `json:"type"`
			Text string          `json:"text"`
			Name string          `json:"name"`
			ID   json.RawMessage `json:"emote_id"`
		}
		if json.Unmarshal(item, &obj) != nil {
			continue
		}
		label := obj.Name
		if badge {
			label = obj.Type
			if label == "" {
				label = obj.Text
			}
		} else if label == "" && len(obj.ID) > 0 {
			if json.Unmarshal(obj.ID, &label) != nil {
				var n json.Number
				if json.Unmarshal(obj.ID, &n) == nil {
					label = n.String()
				}
			}
		}
		label = strings.TrimSpace(label)
		if label == "" || !utf8.ValidString(label) || utf8.RuneCountInString(label) > 32 {
			continue
		}
		// Do not present arbitrary URLs, markup or control sequences as
		// metadata labels. Message content remains independently literal.
		if strings.IndexFunc(label, func(r rune) bool {
			return !(unicode.IsLetter(r) || unicode.IsDigit(r) || r == ' ' || r == '_' || r == '-' || r == '.')
		}) >= 0 {
			continue
		}
		kind := "emote"
		if badge {
			kind = "badge"
		}
		out = append(out, "["+kind+": "+label+"]")
	}
	return out
}

func messageText(m chat.Message, t Template) (string, int, int) {
	var badges, emotes []string
	if !t.HideBadges {
		badges = metadataLabels(m.Badges, true)
	}
	if !t.HideEmotes {
		emotes = metadataLabels(m.Emotes, false)
	}
	var raw strings.Builder
	for _, b := range badges {
		raw.WriteString(b)
		raw.WriteByte(' ')
	}
	if m.Username != "" {
		raw.WriteString(m.Username)
		raw.WriteString(": ")
	}
	raw.WriteString(m.Content)
	for _, e := range emotes {
		raw.WriteByte(' ')
		raw.WriteString(e)
	}
	return raw.String(), len(badges), len(emotes)
}
