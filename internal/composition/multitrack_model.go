package composition

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"regexp"
	"strings"
	"unicode/utf8"
)

// Multitrack is a separate versioned contract; V1 remains unchanged.
const (
	MultitrackVersion             = 2
	MaxMultitrackDurationMS int64 = 600000
	MaxMultitrackTracks           = 8
	MaxMultitrackLayers           = 12
	MaxMultitrackVisuals          = 8
	MaxMultitrackInputs           = 6
	MaxMultitrackKeys             = 8
	maxMultitrackPixels           = 1920 * 1080
	maxMultitrackSurfaces         = 8 * maxMultitrackPixels
)

var multitrackID = regexp.MustCompile("^[A-Za-z0-9_-]{1,64}$")

type MultitrackDocument struct {
	Version    int               `json:"version"`
	Canvas     Canvas            `json:"canvas"`
	FPS        int               `json:"fps"`
	DurationMS int64             `json:"durationMS"`
	Background string            `json:"background,omitempty"`
	Tracks     []MultitrackTrack `json:"tracks"`
}

type MultitrackTrack struct {
	ID     string            `json:"id"`
	Kind   string            `json:"kind"`
	Layers []MultitrackLayer `json:"layers"`
}

// Visual geometry is a center-anchored rectangular box in canvas pixels.
// Optional numeric pointers distinguish an explicitly chosen zero from default.
type MultitrackLayer struct {
	ID            string              `json:"id"`
	AssetID       string              `json:"assetId,omitempty"`
	Text          string              `json:"text,omitempty"`
	Color         string              `json:"color,omitempty"`
	FontSize      int                 `json:"fontSize,omitempty"`
	Width         int                 `json:"width,omitempty"`
	Height        int                 `json:"height,omitempty"`
	StartMS       int64               `json:"startMS"`
	DurationMS    int64               `json:"durationMS"`
	SourceStartMS int64               `json:"sourceStartMS,omitempty"`
	FadeInMS      int64               `json:"fadeInMS,omitempty"`
	FadeOutMS     int64               `json:"fadeOutMS,omitempty"`
	X             *float64            `json:"x,omitempty"`
	Y             *float64            `json:"y,omitempty"`
	Scale         *float64            `json:"scale,omitempty"`
	Rotation      *float64            `json:"rotation,omitempty"`
	Opacity       *float64            `json:"opacity,omitempty"`
	Gain          *float64            `json:"gain,omitempty"`
	Keyframes     MultitrackKeyframes `json:"keyframes,omitzero"`
}

type MultitrackKeyframe struct {
	TimeMS int64   `json:"timeMS"`
	Value  float64 `json:"value"`
}

type MultitrackKeyframes struct {
	X        []MultitrackKeyframe `json:"x,omitempty"`
	Y        []MultitrackKeyframe `json:"y,omitempty"`
	Scale    []MultitrackKeyframe `json:"scale,omitempty"`
	Rotation []MultitrackKeyframe `json:"rotation,omitempty"`
	Opacity  []MultitrackKeyframe `json:"opacity,omitempty"`
	Gain     []MultitrackKeyframe `json:"gain,omitempty"`
}

type MultitrackReference struct {
	AssetID string `json:"assetId"`
	Kind    string `json:"kind"`
}

// References returns each distinct kind/asset in document order.
func (d MultitrackDocument) References() []MultitrackReference {
	var refs []MultitrackReference
	seen := make(map[MultitrackReference]bool)
	for _, t := range d.Tracks {
		for _, l := range t.Layers {
			if l.AssetID == "" {
				continue
			}
			r := MultitrackReference{AssetID: l.AssetID, Kind: t.Kind}
			if !seen[r] {
				seen[r] = true
				refs = append(refs, r)
			}
		}
	}
	return refs
}

func multitrackValue(p *float64, fallback float64) float64 {
	if p == nil {
		return fallback
	}
	return *p
}

func multitrackFinite(v, low, high float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0) && v >= low && v <= high
}

func multitrackProperty(p *float64, keys []MultitrackKeyframe, lo, hi float64, duration int64) bool {
	if p != nil && !multitrackFinite(*p, lo, hi) || len(keys) > MaxMultitrackKeys {
		return false
	}
	prev := int64(-1)
	for _, key := range keys {
		if key.TimeMS <= prev || key.TimeMS > duration || !multitrackFinite(key.Value, lo, hi) {
			return false
		}
		prev = key.TimeMS
	}
	return true
}

func multitrackVisual(kind string) bool {
	return kind == "video" || kind == "image" || kind == "text"
}

func multitrackAudio(kind string) bool { return kind == "video" || kind == "audio" }

func multitrackAligned(ms int64, fps int) bool { return ms*int64(fps)%1000 == 0 }

func multitrackEven(v float64) int { return max(2, 2*int(math.Floor(v/2+.5))) }

func multitrackRotated(l MultitrackLayer) bool {
	if multitrackValue(l.Rotation, 0) != 0 {
		return true
	}
	for _, k := range l.Keyframes.Rotation {
		if k.Value != 0 {
			return true
		}
	}
	return false
}

// Surface is the fixed rectangle sent to overlay, including rotation padding.
func multitrackSurface(l MultitrackLayer) (w, h, surfaceW, surfaceH int) {
	scale := multitrackValue(l.Scale, 1)
	for _, k := range l.Keyframes.Scale {
		scale = max(scale, k.Value)
	}
	w, h = multitrackEven(float64(l.Width)*scale), multitrackEven(float64(l.Height)*scale)
	surfaceW, surfaceH = w, h
	if multitrackRotated(l) {
		n := 2 * int(math.Ceil(math.Hypot(float64(w), float64(h))/2))
		surfaceW, surfaceH = n, n
	}
	return
}

func (d MultitrackDocument) Validate() error {
	long := d.Version == MultitrackLongVersion
	if d.Version != MultitrackVersion && !long {
		return invalid("multitrack version")
	}
	maxDuration, maxTracks, maxLayers := MaxMultitrackDurationMS, MaxMultitrackTracks, MaxMultitrackLayers
	if long {
		maxDuration, maxTracks, maxLayers = MaxMultitrackLongDurationMS, MaxMultitrackLongTracks, MaxMultitrackLongLayers
	}
	switch d.FPS {
	case 24, 25, 30, 50, 60:
	default:
		return invalid("multitrack fps")
	}
	w, h := d.Canvas.Width, d.Canvas.Height
	if w < 64 || h < 64 || w > 1920 || h > 1920 || w%2 != 0 || h%2 != 0 || int64(w)*int64(h) > maxMultitrackPixels {
		return invalid("multitrack canvas")
	}
	if d.DurationMS < 100 || d.DurationMS > maxDuration || !multitrackAligned(d.DurationMS, d.FPS) {
		return invalid("multitrack duration must align to frame boundaries")
	}
	if d.Background != "" && !colorPattern.MatchString(d.Background) {
		return invalid("multitrack background")
	}
	if len(d.Tracks) < 1 || len(d.Tracks) > maxTracks {
		return invalid("multitrack track count")
	}
	trackIDs, layerIDs := map[string]bool{}, map[string]bool{}
	layers, visuals, inputs, surfaces := 0, 0, 0, int64(0)
	for _, t := range d.Tracks {
		if !multitrackID.MatchString(t.ID) || trackIDs[t.ID] || len(t.Layers) < 1 ||
			(!multitrackVisual(t.Kind) && t.Kind != "audio") {
			return invalid("multitrack track identity, kind or layers")
		}
		trackIDs[t.ID] = true
		for _, l := range t.Layers {
			layers++
			if layers > maxLayers || !multitrackID.MatchString(l.ID) || layerIDs[l.ID] {
				return invalid("multitrack layer identity or count")
			}
			layerIDs[l.ID] = true
			if l.StartMS < 0 || l.StartMS >= d.DurationMS || l.DurationMS < 100 || l.DurationMS > d.DurationMS-l.StartMS ||
				l.FadeInMS < 0 || l.FadeOutMS < 0 || l.FadeInMS > l.DurationMS || l.FadeOutMS > l.DurationMS-l.FadeInMS {
				return invalid("multitrack layer interval or fades")
			}
			if t.Kind == "video" || t.Kind == "audio" {
				if l.SourceStartMS < 0 || l.SourceStartMS > MaxDurationMS-l.DurationMS {
					return invalid("multitrack source interval")
				}
			} else if l.SourceStartMS != 0 {
				return invalid("still layer has no source offset")
			}
			if t.Kind == "text" {
				if l.AssetID != "" || !validText(l.Text) || !colorPattern.MatchString(l.Color) ||
					l.FontSize < 8 || l.FontSize > 256 || l.FontSize > l.Height {
					return invalid("multitrack text")
				}
			} else {
				inputs++
				if (!long && inputs > MaxMultitrackInputs) || !assetPattern.MatchString(l.AssetID) || l.Text != "" || l.Color != "" || l.FontSize != 0 {
					return invalid("multitrack asset or input count")
				}
			}
			k := l.Keyframes
			if multitrackVisual(t.Kind) {
				visuals++
				if (!long && visuals > MaxMultitrackVisuals) || !multitrackAligned(l.StartMS, d.FPS) || !multitrackAligned(l.DurationMS, d.FPS) ||
					l.Width < 2 || l.Height < 2 || l.Width > 1920 || l.Height > 1920 ||
					l.Width%2 != 0 || l.Height%2 != 0 || int64(l.Width)*int64(l.Height) > maxMultitrackPixels {
					return invalid("multitrack visual geometry or frame alignment")
				}
				if !multitrackProperty(l.X, k.X, -4096, 4096, l.DurationMS) || !multitrackProperty(l.Y, k.Y, -4096, 4096, l.DurationMS) ||
					!multitrackProperty(l.Scale, k.Scale, .25, 2, l.DurationMS) || !multitrackProperty(l.Rotation, k.Rotation, -3600, 3600, l.DurationMS) ||
					!multitrackProperty(l.Opacity, k.Opacity, 0, 1, l.DurationMS) {
					return invalid("multitrack visual transform or keyframes")
				}
				if !long && len(k.Scale) != 0 {
					return invalid("animated scale is not supported")
				}
				_, _, sw, sh := multitrackSurface(l)
				if sw > 4096 || sh > 4096 {
					return invalid("multitrack transformed geometry")
				}
				surfaces += int64(sw) * int64(sh)
				if !long && surfaces > maxMultitrackSurfaces {
					return invalid("multitrack combined transformed area")
				}
			} else if l.Width != 0 || l.Height != 0 || l.X != nil || l.Y != nil || l.Scale != nil || l.Rotation != nil ||
				l.Opacity != nil || len(k.X)+len(k.Y)+len(k.Scale)+len(k.Rotation)+len(k.Opacity) != 0 {
				return invalid("audio layer has visual properties")
			}
			if multitrackAudio(t.Kind) {
				if !multitrackProperty(l.Gain, k.Gain, 0, 1, l.DurationMS) {
					return invalid("multitrack gain or keyframes")
				}
			} else if l.Gain != nil || len(k.Gain) != 0 {
				return invalid("still layer has audio properties")
			}
		}
	}
	if visuals == 0 {
		return invalid("multitrack needs a visual layer")
	}
	if long {
		return validateMultitrackLongConcurrency(d)
	}
	return nil
}

// DecodeMultitrack strictly decodes bounded V2 and V3 documents. Required fields,
// canonical casing and duplicate keys are checked before Go's permissive
// field matching can disagree with the editor's JSON interpretation.
func DecodeMultitrack(r io.Reader) (MultitrackDocument, error) {
	var d MultitrackDocument
	raw, err := io.ReadAll(io.LimitReader(r, MaxMultitrackLongJSONBytes+1))
	if err != nil {
		return d, err
	}
	if len(raw) > MaxMultitrackLongJSONBytes || !utf8.Valid(raw) {
		return d, invalid("multitrack JSON size or UTF-8")
	}
	tokens := json.NewDecoder(bytes.NewReader(raw))
	if err = multitrackJSONValue(tokens, 0, "document"); err != nil {
		return d, err
	}
	if _, err = tokens.Token(); err != io.EOF {
		return d, invalid("multitrack trailing JSON")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err = dec.Decode(&d); err != nil {
		return d, fmt.Errorf("%w: multitrack JSON: %v", ErrInvalid, err)
	}
	if d.Version != MultitrackLongVersion && len(raw) > maxJSON {
		return d, invalid("multitrack JSON size")
	}
	return d, d.Validate()
}

// Object fields map to their expected structural type. An empty type means
// a scalar, whose Go type is checked by the final strict decoder.
func multitrackJSONFields(kind string) (map[string]string, []string) {
	switch kind {
	case "document":
		return map[string]string{"version": "", "canvas": "canvas", "fps": "", "durationMS": "", "background": "", "tracks": "[]track"}, []string{"version", "canvas", "fps", "durationMS", "tracks"}
	case "canvas":
		return map[string]string{"width": "", "height": ""}, []string{"width", "height"}
	case "track":
		return map[string]string{"id": "", "kind": "", "layers": "[]layer"}, []string{"id", "kind", "layers"}
	case "layer":
		return map[string]string{"id": "", "assetId": "", "text": "", "color": "", "fontSize": "", "width": "", "height": "", "startMS": "", "durationMS": "", "sourceStartMS": "", "fadeInMS": "", "fadeOutMS": "", "x": "", "y": "", "scale": "", "rotation": "", "opacity": "", "gain": "", "keyframes": "keyframes"}, []string{"id", "startMS", "durationMS"}
	case "keyframes":
		return map[string]string{"x": "[]key", "y": "[]key", "scale": "[]key", "rotation": "[]key", "opacity": "[]key", "gain": "[]key"}, nil
	case "key":
		return map[string]string{"timeMS": "", "value": ""}, []string{"timeMS", "value"}
	default:
		return nil, nil
	}
}

func multitrackJSONValue(dec *json.Decoder, depth int, kind string) error {
	if depth > 16 {
		return invalid("multitrack JSON nesting")
	}
	token, err := dec.Token()
	if err != nil {
		return invalid("multitrack JSON")
	}
	if token == nil {
		return invalid("multitrack JSON null")
	}
	switch {
	case strings.HasPrefix(kind, "[]"):
		if token != json.Delim('[') {
			return invalid("multitrack JSON array")
		}
		for dec.More() {
			if err := multitrackJSONValue(dec, depth+1, kind[2:]); err != nil {
				return err
			}
		}
		end, err := dec.Token()
		if err != nil || end != json.Delim(']') {
			return invalid("multitrack JSON array")
		}
	case kind != "":
		if token != json.Delim('{') {
			return invalid("multitrack JSON object")
		}
		fields, required := multitrackJSONFields(kind)
		seen := map[string]bool{}
		for dec.More() {
			raw, err := dec.Token()
			key, ok := raw.(string)
			child, allowed := fields[key]
			if err != nil || !ok || !allowed || seen[key] {
				return invalid("multitrack unknown, noncanonical or duplicate JSON key")
			}
			seen[key] = true
			if err = multitrackJSONValue(dec, depth+1, child); err != nil {
				return err
			}
		}
		end, err := dec.Token()
		if err != nil || end != json.Delim('}') {
			return invalid("multitrack JSON object")
		}
		for _, name := range required {
			if !seen[name] {
				return invalid("missing multitrack JSON field " + name)
			}
		}
	default:
		if _, isDelimiter := token.(json.Delim); isDelimiter {
			return invalid("multitrack JSON scalar")
		}
	}
	return nil
}

// A virtual base key at zero applies until interpolation to the first
// explicit key. An explicit zero key replaces the base. Last key is held.
func multitrackKeys(base float64, keys []MultitrackKeyframe) []MultitrackKeyframe {
	if len(keys) > 0 && keys[0].TimeMS == 0 {
		return keys
	}
	return append([]MultitrackKeyframe{{TimeMS: 0, Value: base}}, keys...)
}

func multitrackAt(base float64, keys []MultitrackKeyframe, ms float64) float64 {
	points := multitrackKeys(base, keys)
	for i := 1; i < len(points); i++ {
		a, b := points[i-1], points[i]
		if ms < float64(b.TimeMS) {
			f := (ms - float64(a.TimeMS)) / float64(b.TimeMS-a.TimeMS)
			return a.Value + (b.Value-a.Value)*max(0, min(1, f))
		}
	}
	return points[len(points)-1].Value
}

func multitrackFade(l MultitrackLayer, ms float64) float64 {
	v := 1.0
	if l.FadeInMS > 0 {
		v = min(v, ms/float64(l.FadeInMS))
	}
	if l.FadeOutMS > 0 {
		v = min(v, (float64(l.DurationMS)-ms)/float64(l.FadeOutMS))
	}
	return max(0, v)
}

type MultitrackSample struct {
	TrackID      string  `json:"trackId"`
	LayerID      string  `json:"layerId"`
	Kind         string  `json:"kind"`
	AssetID      string  `json:"assetId,omitempty"`
	LocalTimeMS  float64 `json:"localTimeMS"`
	SourceTimeMS float64 `json:"sourceTimeMS"`
	X            float64 `json:"x"`
	Y            float64 `json:"y"`
	Scale        float64 `json:"scale"`
	Rotation     float64 `json:"rotation"`
	Opacity      float64 `json:"opacity"`
	Gain         float64 `json:"gain"`
}

// EvaluateMultitrack is a pure evaluator for a validated document. Inactive
// layers are omitted; later returned visual samples are composited on top.
// Visual render samples are evaluated at frame PTS, audio at sample PTS.
func EvaluateMultitrack(d MultitrackDocument, timeMS float64) []MultitrackSample {
	out := []MultitrackSample{}
	if math.IsNaN(timeMS) || timeMS < 0 || timeMS >= float64(d.DurationMS) {
		return out
	}
	for _, t := range d.Tracks {
		for _, l := range t.Layers {
			local := timeMS - float64(l.StartMS)
			if local < 0 || local >= float64(l.DurationMS) {
				continue
			}
			k := l.Keyframes
			fade := multitrackFade(l, local)
			s := MultitrackSample{TrackID: t.ID, LayerID: l.ID, Kind: t.Kind, AssetID: l.AssetID,
				LocalTimeMS: local}
			if t.Kind == "video" || t.Kind == "audio" {
				s.SourceTimeMS = float64(l.SourceStartMS) + local
			}
			if multitrackVisual(t.Kind) {
				s.X = multitrackAt(multitrackValue(l.X, float64(d.Canvas.Width)/2), k.X, local)
				s.Y = multitrackAt(multitrackValue(l.Y, float64(d.Canvas.Height)/2), k.Y, local)
				s.Scale = multitrackAt(multitrackValue(l.Scale, 1), k.Scale, local)
				s.Rotation = multitrackAt(multitrackValue(l.Rotation, 0), k.Rotation, local)
				s.Opacity = multitrackAt(multitrackValue(l.Opacity, 1), k.Opacity, local) * fade
			}
			if multitrackAudio(t.Kind) {
				s.Gain = multitrackAt(multitrackValue(l.Gain, 1), k.Gain, local) * fade
			}
			out = append(out, s)
		}
	}
	return out
}
