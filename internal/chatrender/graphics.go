package chatrender

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/whiteexcellent/vod-automation/internal/chat"
)

const (
	GraphicsProfileVersion        = 1
	MaxGraphicMappings            = 64
	MaxGraphicBadgesPerMessage    = 4
	MaxGraphicEmotesPerMessage    = 8
	MaxGraphicPlacementsPerWindow = 256
	GraphicGapPixels              = 3
)

var (
	graphicIDPattern      = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
	graphicAssetIDPattern = regexp.MustCompile(`^[a-f0-9]{32}$`)
	graphicSHA256Pattern  = regexp.MustCompile(`^[a-f0-9]{64}$`)
	ErrGraphicLimit       = errors.New("chat graphic placement limit exceeded")
)

// GraphicMapping authorizes one exact provider metadata ID to one immutable
// local Media Library asset. AssetID and SHA256 are both required; no URL,
// path, provider alias, fuzzy name or implicit lookup is accepted.
type GraphicMapping struct {
	Kind       string `json:"kind"`
	MetadataID string `json:"metadata_id"`
	AssetID    string `json:"asset_id"`
	SHA256     string `json:"sha256"`
	WidthPx    int    `json:"width_px"`
	HeightPx   int    `json:"height_px"`
}

type GraphicsProfile struct {
	Version  int              `json:"version"`
	Mappings []GraphicMapping `json:"mappings"`
}

type GraphicKey struct {
	Kind       string
	MetadataID string
}

type GraphicToken struct {
	Kind        string
	MetadataID  string
	SourceStart int
	SourceEnd   int
	Mapping     GraphicMapping
}

// GraphicPlacement is an immutable local overlay instruction. Times are
// relative to the requested section; positions are canvas pixels. Metadata
// positions are interpreted as zero-based UTF-8 byte ranges, end-exclusive.
type GraphicPlacement struct {
	Kind         string `json:"kind"`
	MetadataID   string `json:"metadata_id"`
	AssetID      string `json:"asset_id"`
	SHA256       string `json:"sha256"`
	WidthPx      int    `json:"width_px"`
	HeightPx     int    `json:"height_px"`
	X            int    `json:"x"`
	Y            int    `json:"y"`
	StartMS      int64  `json:"start_ms"`
	EndMS        int64  `json:"end_ms"`
	EventStartMS int64  `json:"event_start_ms"`
	EventEndMS   int64  `json:"event_end_ms"`
	FadeMS       int64  `json:"fade_ms"`
	MessageID    string `json:"message_id"`
}

func (p GraphicsProfile) Validate() error {
	if p.Version != GraphicsProfileVersion || len(p.Mappings) == 0 || len(p.Mappings) > MaxGraphicMappings {
		return ErrInvalid
	}
	seen := make(map[GraphicKey]bool, len(p.Mappings))
	for _, m := range p.Mappings {
		if (m.Kind != "badge" && m.Kind != "emote") || !graphicIDPattern.MatchString(m.MetadataID) ||
			!graphicAssetIDPattern.MatchString(m.AssetID) || !graphicSHA256Pattern.MatchString(m.SHA256) ||
			m.WidthPx < 8 || m.WidthPx > 48 || m.HeightPx < 8 || m.HeightPx > 48 {
			return ErrInvalid
		}
		key := GraphicKey{m.Kind, m.MetadataID}
		if seen[key] {
			return ErrInvalid
		}
		seen[key] = true
	}
	return nil
}

func (p GraphicsProfile) Mapping(kind, id string) (GraphicMapping, bool) {
	for _, m := range p.Mappings {
		if m.Kind == kind && m.MetadataID == id {
			return m, true
		}
	}
	return GraphicMapping{}, false
}

// Fingerprint sorts mappings by exact kind/ID so harmless UI ordering does
// not change renderer semantics. Asset identity and target size do.
func (p GraphicsProfile) Fingerprint() (string, error) {
	if err := p.Validate(); err != nil {
		return "", err
	}
	mappings := append([]GraphicMapping(nil), p.Mappings...)
	sort.Slice(mappings, func(i, j int) bool {
		if mappings[i].Kind != mappings[j].Kind {
			return mappings[i].Kind < mappings[j].Kind
		}
		return mappings[i].MetadataID < mappings[j].MetadataID
	})
	raw, err := json.Marshal(struct {
		Version  int              `json:"version"`
		Mappings []GraphicMapping `json:"mappings"`
	}{p.Version, mappings})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

func exactMetadataID(raw json.RawMessage) (string, bool) {
	raw = bytes.TrimSpace(raw)
	var s string
	if len(raw) > 0 && raw[0] == '"' && json.Unmarshal(raw, &s) == nil && graphicIDPattern.MatchString(s) {
		return s, true
	}
	// Only a JSON decimal integer (not a float, exponent, bool or null).
	if len(raw) > 0 && len(raw) <= 64 {
		for _, c := range raw {
			if c < '0' || c > '9' {
				return "", false
			}
		}
		return string(raw), true
	}
	return "", false
}

// Reject duplicate object keys rather than allowing a later JSON value to
// silently choose an asset ID or byte interval.
func graphicObject(raw json.RawMessage) (map[string]json.RawMessage, bool) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	start, err := dec.Token()
	if err != nil || start != json.Delim('{') {
		return nil, false
	}
	out := make(map[string]json.RawMessage)
	for dec.More() {
		key, e := dec.Token()
		name, ok := key.(string)
		if e != nil || !ok || len(out) >= 64 {
			return nil, false
		}
		if _, duplicate := out[name]; duplicate {
			return nil, false
		}
		var value json.RawMessage
		if dec.Decode(&value) != nil {
			return nil, false
		}
		out[name] = value
	}
	end, err := dec.Token()
	if err != nil || end != json.Delim('}') {
		return nil, false
	}
	return out, true
}

func graphicItems(raw json.RawMessage) []json.RawMessage {
	if len(raw) == 0 || len(raw) > 96<<10 || !utf8.Valid(raw) {
		return nil
	}
	var items []json.RawMessage
	if json.Unmarshal(raw, &items) != nil || len(items) > 256 {
		return nil
	}
	return items
}

func extractGraphicTokens(m chat.Message, p *GraphicsProfile, t Template) []GraphicToken {
	if p == nil {
		return nil
	}
	out := make([]GraphicToken, 0, MaxGraphicBadgesPerMessage+MaxGraphicEmotesPerMessage)
	if !t.HideBadges {
		out = append(out, extractGraphicKind(m, p, "badge", graphicItems(m.Badges))...)
	}
	if !t.HideEmotes {
		out = append(out, extractGraphicKind(m, p, "emote", graphicItems(m.Emotes))...)
	}
	return out
}

// A duplicate mapped ID, malformed mapped position, excessive occurrence
// count or overlapping ranges makes this metadata kind ambiguous. Keep the
// original text instead of silently deleting or partially replacing it.
func extractGraphicKind(m chat.Message, p *GraphicsProfile, kind string, items []json.RawMessage) []GraphicToken {
	limit := MaxGraphicEmotesPerMessage
	field := "emote_id"
	if kind == "badge" {
		limit = MaxGraphicBadgesPerMessage
		field = "badge_id"
	}
	out := make([]GraphicToken, 0, limit)
	seen := make(map[string]bool)
	for _, item := range items {
		obj, ok := graphicObject(item)
		if !ok {
			return nil
		}
		id, ok := exactMetadataID(obj[field])
		if !ok {
			continue
		}
		mapping, ok := p.Mapping(kind, id)
		if !ok {
			continue
		}
		if seen[id] {
			return nil
		}
		seen[id] = true
		if kind == "badge" {
			if len(out) >= limit {
				return nil
			}
			out = append(out, GraphicToken{Kind: kind, MetadataID: id, Mapping: mapping})
			continue
		}
		var positions []json.RawMessage
		if json.Unmarshal(obj["positions"], &positions) != nil || len(positions) == 0 || len(positions) > limit-len(out) {
			return nil
		}
		for _, raw := range positions {
			pos, ok := graphicObject(raw)
			if !ok {
				return nil
			}
			var s, e *int
			if json.Unmarshal(pos["s"], &s) != nil || json.Unmarshal(pos["e"], &e) != nil || s == nil || e == nil ||
				*s < 0 || *e <= *s || *e > len(m.Content) ||
				!utf8.RuneStart(m.Content[*s]) || (*e < len(m.Content) && !utf8.RuneStart(m.Content[*e])) ||
				!utf8.ValidString(m.Content[*s:*e]) {
				return nil
			}
			out = append(out, GraphicToken{Kind: kind, MetadataID: id, SourceStart: *s, SourceEnd: *e, Mapping: mapping})
		}
	}
	if kind == "emote" {
		sort.SliceStable(out, func(i, j int) bool { return out[i].SourceStart < out[j].SourceStart })
		for i := 1; i < len(out); i++ {
			if out[i].SourceStart < out[i-1].SourceEnd {
				return nil
			}
		}
	}
	return out
}

func countGraphicKind(tokens []GraphicToken, kind string) int {
	n := 0
	for _, token := range tokens {
		if token.Kind == kind {
			n++
		}
	}
	return n
}

func textWithoutMappedGraphics(m chat.Message, t Template, p *GraphicsProfile, tokens []GraphicToken) (string, int, int) {
	mapped := make(map[GraphicKey]bool, len(tokens))
	for _, token := range tokens {
		mapped[GraphicKey{Kind: token.Kind, MetadataID: token.MetadataID}] = true
	}
	var badges, emotes []string
	if !t.HideBadges {
		badges = metadataLabelsFiltered(m.Badges, true, p, mapped)
	}
	if !t.HideEmotes {
		emotes = metadataLabelsFiltered(m.Emotes, false, p, mapped)
	}
	content := m.Content
	// Remove only validated mapped byte ranges. The replacement keeps the
	// original rune count so the text layout does not collapse the emote gap.
	for i := len(tokens) - 1; i >= 0; i-- {
		token := tokens[i]
		if token.Kind != "emote" {
			continue
		}
		content = content[:token.SourceStart] + strings.Repeat(" ", utf8.RuneCountInString(content[token.SourceStart:token.SourceEnd])) + content[token.SourceEnd:]
	}
	var raw strings.Builder
	for _, badge := range badges {
		raw.WriteString(badge)
		raw.WriteByte(' ')
	}
	if m.Username != "" {
		raw.WriteString(m.Username)
		raw.WriteString(": ")
	}
	raw.WriteString(content)
	for _, emote := range emotes {
		raw.WriteByte(' ')
		raw.WriteString(emote)
	}
	return raw.String(), len(badges), len(emotes)
}

func metadataLabelsFiltered(raw json.RawMessage, badge bool, p *GraphicsProfile, mapped map[GraphicKey]bool) []string {
	if len(mapped) == 0 {
		return metadataLabels(raw, badge)
	}
	items := graphicItems(raw)
	if items == nil {
		return metadataLabels(raw, badge)
	}
	limit, field, kind := 8, "emote_id", "emote"
	if badge {
		limit, field, kind = 4, "badge_id", "badge"
	}
	out := make([]string, 0, limit)
	for _, item := range items {
		if len(out) >= limit {
			break
		}
		ids, _ := graphicObject(item)
		id, ok := exactMetadataID(ids[field])
		if ok && p != nil && mapped[GraphicKey{Kind: kind, MetadataID: id}] {
			continue
		}
		// Use the legacy annotation validator for every unmapped item.
		single := append([]byte{'['}, item...)
		single = append(single, ']')
		out = append(out, metadataLabels(single, badge)...)
	}
	return out
}

func profileRails(p *GraphicsProfile, t Template) (badgeWidth, emoteWidth, badgeStep, emoteStep int) {
	if p == nil {
		return
	}
	var maxBadge, maxEmote int
	for _, m := range p.Mappings {
		if m.Kind == "badge" && !t.HideBadges {
			maxBadge = max(maxBadge, m.WidthPx)
		} else if m.Kind == "emote" && !t.HideEmotes {
			maxEmote = max(maxEmote, m.WidthPx)
		}
	}
	if maxBadge > 0 {
		badgeStep = maxBadge + GraphicGapPixels
		badgeWidth = MaxGraphicBadgesPerMessage*maxBadge + (MaxGraphicBadgesPerMessage-1)*GraphicGapPixels
	}
	if maxEmote > 0 {
		emoteStep = maxEmote + GraphicGapPixels
		emoteWidth = MaxGraphicEmotesPerMessage*maxEmote + (MaxGraphicEmotesPerMessage-1)*GraphicGapPixels
	}
	return
}

func (p *GraphicsProfile) ValidateForTemplate(t Template) error {
	if p == nil {
		return nil
	}
	if err := p.Validate(); err != nil {
		return err
	}
	l, err := t.validate()
	if err != nil {
		return err
	}
	for _, m := range p.Mappings {
		if (m.Kind == "badge" && !t.HideBadges || m.Kind == "emote" && !t.HideEmotes) && m.HeightPx > l.row {
			return ErrInvalid
		}
	}
	badgeWidth, emoteWidth, _, _ := profileRails(p, t)
	if t.Width < 2*padding+t.FontSize+badgeWidth+emoteWidth {
		return ErrInvalid
	}
	return nil
}
