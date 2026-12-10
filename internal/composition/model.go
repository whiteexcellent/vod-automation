// Package composition implements the V1 non-destructive timeline editor.
// A document contains asset IDs and bounded numeric parameters only. The
// trusted caller resolves immutable, verified assets and chooses output paths.
package composition

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	Version       = 1
	MaxClips      = 8
	MaxLayers     = 8
	MaxDurationMS = int64(12 * 60 * 60 * 1000)
	maxJSON       = 64 << 10
)

var ErrInvalid = errors.New("invalid composition")
var ErrOutputLimit = errors.New("composition output byte limit reached")
var assetPattern = regexp.MustCompile("^[a-f0-9]{32}$")
var colorPattern = regexp.MustCompile("^#[a-fA-F0-9]{6}$")

type Document struct {
	Version                int         `json:"version"`
	Clip                   Clip        `json:"clip,omitzero"`
	Clips                  []Clip      `json:"clips,omitempty"`
	Canvas                 *Canvas     `json:"canvas,omitempty"`
	Layers                 []Layer     `json:"layers,omitempty"`
	OriginalVolumePermille *int        `json:"originalVolumePermille,omitempty"`
	Soundtrack             *Soundtrack `json:"soundtrack,omitempty"`
	FadeInMS               int64       `json:"fadeInMS,omitempty"`
	FadeOutMS              int64       `json:"fadeOutMS,omitempty"`
}

type Clip struct {
	AssetID string `json:"assetId"`
	StartMS int64  `json:"startMS"`
	EndMS   int64  `json:"endMS"`
}

type Canvas struct {
	Width  int `json:"width"`
	Height int `json:"height"`
}

// Layer times are relative to the assembled timeline and half-open [start,end).
// Layers composite in document order, later on top. Image layers fit within
// their rectangular bounding box with aspect ratio retained. Text is drawn
// at X,Y and clips at the canvas edges; it has no width or height parameter.
type Layer struct {
	Kind     string `json:"kind"`
	StartMS  int64  `json:"startMS"`
	EndMS    int64  `json:"endMS"`
	X        int    `json:"x"`
	Y        int    `json:"y"`
	Width    int    `json:"width,omitempty"`
	Height   int    `json:"height,omitempty"`
	Text     string `json:"text,omitempty"`
	Color    string `json:"color,omitempty"`
	FontSize int    `json:"fontSize,omitempty"`
	AssetID  string `json:"assetId,omitempty"`
}

// Soundtrack selects a finite source range and places it at StartMS.
// Audio ends earlier if the source ends and is padded with silence.
// Gains are 0..1000; the sum of the original and soundtrack gains may not
// exceed 1000, even when the source video has no audio.
type Soundtrack struct {
	AssetID        string `json:"assetId"`
	SourceStartMS  int64  `json:"sourceStartMS"`
	StartMS        int64  `json:"startMS"`
	EndMS          int64  `json:"endMS"`
	VolumePermille int    `json:"volumePermille"`
}

func invalid(field string) error { return fmt.Errorf("%w: %s", ErrInvalid, field) }

// TimelineClips returns the selected source ranges in playback order. The
// legacy clip field and the new clips array are mutually exclusive.
func (d Document) TimelineClips() []Clip {
	if d.Clips != nil {
		return d.Clips
	}
	return []Clip{d.Clip}
}

func (d Document) DurationMS() int64 {
	var duration int64
	for _, clip := range d.TimelineClips() {
		duration += clip.EndMS - clip.StartMS
	}
	return duration
}
func (d Document) OriginalGain() int {
	if d.OriginalVolumePermille == nil {
		return 1000
	}
	return *d.OriginalVolumePermille
}

func validCanvas(w, h int) bool {
	return w >= 64 && h >= 64 && w <= 3840 && h <= 3840 &&
		w%2 == 0 && h%2 == 0 && int64(w)*int64(h) <= 3840*2160
}

func validText(s string) bool {
	if len(s) == 0 || len(s) > 2048 || !utf8.ValidString(s) || utf8.RuneCountInString(s) > 512 ||
		strings.Count(s, "\n") > 2 || strings.TrimSpace(s) == "" {
		return false
	}
	for _, r := range s {
		if r != '\n' && (unicode.IsControl(r) || r == '\u2028' || r == '\u2029' || (r >= 0x202a && r <= 0x202e) || (r >= 0x2066 && r <= 0x2069)) {
			return false
		}
	}
	return true
}

func interval(start, end, duration int64) bool {
	return start >= 0 && end > start && end <= duration
}

// Validate checks the version and all document fields independent of assets.
// Geometry is checked again against the probed source canvas during Render.
func (d Document) Validate() error {
	if d.Version != Version {
		return invalid("version")
	}
	clips := d.TimelineClips()
	if len(clips) < 1 || len(clips) > MaxClips || (d.Clips != nil && d.Clip != (Clip{})) {
		return invalid("clip")
	}
	for i, clip := range clips {
		if !assetPattern.MatchString(clip.AssetID) || clip.StartMS < 0 ||
			clip.EndMS <= clip.StartMS || clip.EndMS > MaxDurationMS ||
			clip.EndMS-clip.StartMS < 100 {
			return invalid(fmt.Sprintf("clip %d", i+1))
		}
	}
	duration := d.DurationMS()
	if duration > MaxDurationMS {
		return invalid("combined clip duration")
	}
	if d.Canvas != nil && !validCanvas(d.Canvas.Width, d.Canvas.Height) {
		return invalid("canvas")
	}
	if len(d.Layers) > MaxLayers {
		return invalid("too many layers")
	}
	if d.FadeInMS < 0 || d.FadeInMS > duration || d.FadeOutMS < 0 || d.FadeOutMS > duration ||
		d.FadeInMS+d.FadeOutMS > duration {
		return invalid("fade")
	}
	if g := d.OriginalGain(); g < 0 || g > 1000 {
		return invalid("original volume")
	}
	if s := d.Soundtrack; s != nil {
		if !assetPattern.MatchString(s.AssetID) || !interval(s.StartMS, s.EndMS, duration) ||
			s.SourceStartMS < 0 || s.SourceStartMS > MaxDurationMS ||
			s.SourceStartMS+s.EndMS-s.StartMS > MaxDurationMS ||
			s.VolumePermille < 0 || s.VolumePermille > 1000 || s.VolumePermille+d.OriginalGain() > 1000 {
			return invalid("soundtrack")
		}
	}
	w, h := 3840, 3840
	if d.Canvas != nil {
		w, h = d.Canvas.Width, d.Canvas.Height
	}
	return d.validateLayers(w, h)
}

func (d Document) validateLayers(w, h int) error {
	var totalImagePixels int64
	for i, l := range d.Layers {
		field := fmt.Sprintf("layer %d", i+1)
		if !interval(l.StartMS, l.EndMS, d.DurationMS()) || l.X < 0 || l.Y < 0 || l.X >= w || l.Y >= h {
			return invalid(field + " bounds")
		}
		switch l.Kind {
		case "text":
			if l.Width != 0 || l.Height != 0 || l.AssetID != "" || !validText(l.Text) ||
				!colorPattern.MatchString(l.Color) || l.FontSize < 8 || l.FontSize > 256 || l.FontSize > h-l.Y {
				return invalid(field + " text")
			}
		case "image":
			if !assetPattern.MatchString(l.AssetID) || l.Text != "" || l.Color != "" || l.FontSize != 0 ||
				l.Width < 2 || l.Height < 2 || l.Width > w-l.X || l.Height > h-l.Y {
				return invalid(field + " image")
			}
			totalImagePixels += int64(l.Width) * int64(l.Height)
			if totalImagePixels > 2*maxPixels {
				return invalid("combined image layer area")
			}
		default:
			return invalid(field + " kind")
		}
	}
	return nil
}

// Decode rejects unknown fields, trailing JSON and oversized documents.
// Callers storing raw documents should use this instead of permissive decode.
func Decode(r io.Reader) (Document, error) {
	var d Document
	raw, err := io.ReadAll(io.LimitReader(r, maxJSON+1))
	if err != nil {
		return d, err
	}
	if len(raw) > maxJSON {
		return d, invalid("JSON size")
	}
	if !utf8.Valid(raw) {
		return d, invalid("JSON UTF-8")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err = dec.Decode(&d); err != nil {
		return d, fmt.Errorf("%w: JSON: %v", ErrInvalid, err)
	}
	var trailing any
	if err = dec.Decode(&trailing); err != io.EOF {
		return d, invalid("trailing JSON")
	}
	var fields map[string]json.RawMessage
	if err = json.Unmarshal(raw, &fields); err != nil {
		return d, invalid("JSON object")
	}
	var legacy, timeline bool
	for name := range fields {
		legacy = legacy || strings.EqualFold(name, "clip")
		timeline = timeline || strings.EqualFold(name, "clips")
	}
	if legacy && timeline || timeline && d.Clips == nil {
		return d, invalid("use exactly one of clip or clips")
	}
	return d, d.Validate()
}
