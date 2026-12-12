// Package cover defines portable local cover records and their validation.
// A browser render is a declared derivation, not a server-side frame proof.
package cover

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"strings"
	"time"
	"unicode/utf16"
	"unicode/utf8"
)

const (
	DraftPrefix       = "cover_draft_v1:"
	ExportPrefix      = "cover_export_v1:"
	TemplateLimit     = 32 << 10
	RecordLimit       = 128 << 10
	ImageLimit        = 2 << 20
	RasterLimit       = 16 << 20
	RasterTotalLimit  = 64 << 20
	MaxRevision       = 1<<53 - 1
	Width             = 1280
	Height            = 720
	Renderer          = "browser_canvas_declared_v1"
	InputVerification = "catalog_and_raster_sha256_v1"
)

var ErrInvalid = errors.New("invalid cover record")
var colorPattern = regexp.MustCompile("^#[0-9a-fA-F]{6}$")
var namePattern = regexp.MustCompile("^[a-zA-Z0-9 _.-]{1,180}$")

func Hex(s string, n int) bool {
	b, err := hex.DecodeString(s)
	return err == nil && len(b) == n && strings.ToLower(s) == s
}

func Digest(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// UniqueJSON rejects duplicate, case-aliased keys and excessive nesting.
// The caller sets a route-specific byte cap before decoding.
func UniqueJSON(raw []byte, limit int) bool {
	if len(raw) == 0 || len(raw) > limit || !utf8.Valid(raw) {
		return false
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	var walk func(int) bool
	walk = func(depth int) bool {
		if depth > 16 {
			return false
		}
		t, err := d.Token()
		if err != nil {
			return false
		}
		switch t {
		case json.Delim('{'):
			seen := map[string]bool{}
			for d.More() {
				k, err := d.Token()
				key, ok := k.(string)
				fold := strings.ToLower(key)
				if err != nil || !ok || seen[fold] {
					return false
				}
				seen[fold] = true
				if !walk(depth + 1) {
					return false
				}
			}
			t, err = d.Token()
			return err == nil && t == json.Delim('}')
		case json.Delim('['):
			for d.More() {
				if !walk(depth + 1) {
					return false
				}
			}
			t, err = d.Token()
			return err == nil && t == json.Delim(']')
		default:
			return true
		}
	}
	if !walk(0) {
		return false
	}
	_, err := d.Token()
	return errors.Is(err, io.EOF)
}

func object(raw []byte, keys ...string) (map[string]json.RawMessage, bool) {
	var m map[string]json.RawMessage
	if json.Unmarshal(raw, &m) != nil || len(m) != len(keys) {
		return nil, false
	}
	for _, k := range keys {
		v, ok := m[k]
		if !ok || bytes.Equal(bytes.TrimSpace(v), []byte("null")) {
			return nil, false
		}
	}
	return m, true
}

func decode(raw []byte, dst any) bool {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	return d.Decode(dst) == nil
}

func line(s string, max int) bool {
	if !utf8.ValidString(s) || len(utf16.Encode([]rune(s))) > max {
		return false
	}
	for _, r := range s {
		if r < 32 || (r >= 0x7f && r <= 0x9f) || (r >= 0x2028 && r <= 0x202e) || (r >= 0x2066 && r <= 0x2069) || r == utf8.RuneError {
			return false
		}
	}
	return true
}

func integer(n, min, max int) bool { return n >= min && n <= max }

type TextStyle struct {
	Text  string `json:"text"`
	Color string `json:"color"`
	Size  int    `json:"size"`
	Bold  bool   `json:"bold"`
	X     int    `json:"x"`
	Y     int    `json:"y"`
}

func validText(raw []byte, max int) bool {
	var s TextStyle
	_, ok := object(raw, "text", "color", "size", "bold", "x", "y")
	return ok && decode(raw, &s) && line(s.Text, max) && colorPattern.MatchString(s.Color) &&
		integer(s.Size, 16, 144) && integer(s.X, 5, 95) && integer(s.Y, 5, 95)
}

type Reference struct {
	Kind string `json:"kind"`
	ID   string `json:"id"`
}
type Design struct {
	Format     string
	LayerCount int
	References []Reference
}

// ParseDesign mirrors the exact public cover-template v1/v2 shape, including
// ordered repeated references and the source timestamp.
func ParseDesign(template string) (Design, error) {
	var out Design
	raw := []byte(template)
	if !UniqueJSON(raw, TemplateLimit) {
		return out, ErrInvalid
	}
	var v struct {
		Version int `json:"version"`
	}
	if json.Unmarshal(raw, &v) != nil || (v.Version != 1 && v.Version != 2) {
		return out, ErrInvalid
	}
	keys := []string{"version", "source", "background", "shade", "title", "subtitle", "logo", "format", "filename"}
	if v.Version == 2 {
		keys = append(keys, "layers")
	}
	m, ok := object(raw, keys...)
	if !ok {
		return out, ErrInvalid
	}
	var common struct {
		Background string `json:"background"`
		Shade      int    `json:"shade"`
		Format     string `json:"format"`
		Filename   string `json:"filename"`
	}
	if json.Unmarshal(raw, &common) != nil || !colorPattern.MatchString(common.Background) || !integer(common.Shade, 0, 100) ||
		!line(common.Filename, 100) || (common.Format != "jpg" && common.Format != "png") ||
		!validText(m["title"], 100) || !validText(m["subtitle"], 140) {
		return out, ErrInvalid
	}
	out.Format = common.Format
	out.References = []Reference{}
	var source struct {
		Kind    string  `json:"kind"`
		ID      string  `json:"assetId"`
		Seconds float64 `json:"seconds"`
	}
	if _, ok := object(m["source"], "kind", "assetId", "seconds"); !ok || !decode(m["source"], &source) ||
		source.Seconds < 0 || source.Seconds > 86400 {
		return out, ErrInvalid
	}
	switch source.Kind {
	case "solid":
		if source.ID != "" || source.Seconds != 0 {
			return out, ErrInvalid
		}
	case "image", "video":
		if !Hex(source.ID, 16) || (source.Kind == "image" && source.Seconds != 0) {
			return out, ErrInvalid
		}
		out.References = append(out.References, Reference{"source_" + source.Kind, source.ID})
	default:
		return out, ErrInvalid
	}
	var logo struct {
		ID    string `json:"assetId"`
		X     int    `json:"x"`
		Y     int    `json:"y"`
		Width int    `json:"width"`
	}
	if _, ok := object(m["logo"], "assetId", "x", "y", "width"); !ok || !decode(m["logo"], &logo) ||
		!integer(logo.X, 0, 100) || !integer(logo.Y, 0, 100) || !integer(logo.Width, 5, 40) {
		return out, ErrInvalid
	}
	if logo.ID != "" {
		if !Hex(logo.ID, 16) {
			return out, ErrInvalid
		}
		out.References = append(out.References, Reference{"logo", logo.ID})
	}
	if v.Version == 1 {
		return out, nil
	}
	var layers []json.RawMessage
	if json.Unmarshal(m["layers"], &layers) != nil || layers == nil || len(layers) > 8 {
		return out, ErrInvalid
	}
	out.LayerCount = len(layers)
	for _, raw := range layers {
		var layer struct {
			Kind     string `json:"kind"`
			ID       string `json:"assetId"`
			X        int    `json:"x"`
			Y        int    `json:"y"`
			Width    int    `json:"width"`
			Opacity  int    `json:"opacity"`
			Rotation int    `json:"rotation"`
		}
		if json.Unmarshal(raw, &layer) != nil || !integer(layer.Opacity, 0, 100) || !integer(layer.Rotation, -180, 180) {
			return out, ErrInvalid
		}
		switch layer.Kind {
		case "text":
			fields, ok := object(raw, "kind", "style", "opacity", "rotation")
			if !ok || !validText(fields["style"], 140) {
				return out, ErrInvalid
			}
		case "image", "logo":
			maxWidth := 100
			if layer.Kind == "logo" {
				maxWidth = 40
			}
			if _, ok := object(raw, "kind", "assetId", "x", "y", "width", "opacity", "rotation"); !ok ||
				!Hex(layer.ID, 16) || !integer(layer.X, 0, 100) || !integer(layer.Y, 0, 100) || !integer(layer.Width, 5, maxWidth) {
				return out, ErrInvalid
			}
			out.References = append(out.References, Reference{"layer_" + layer.Kind, layer.ID})
		default:
			return out, ErrInvalid
		}
	}
	return out, nil
}

type DraftWrite struct {
	ID               string `json:"id"`
	ExpectedRevision int64  `json:"expected_revision"`
	Name             string `json:"name"`
	Template         string `json:"template"`
	Locks            []bool `json:"locks"`
}
type Draft struct {
	ID             string      `json:"id"`
	Revision       int64       `json:"revision"`
	Name           string      `json:"name"`
	Template       string      `json:"template"`
	TemplateSHA256 string      `json:"template_sha256"`
	Locks          []bool      `json:"locks"`
	References     []Reference `json:"references"`
	CreatedAt      time.Time   `json:"created_at"`
	UpdatedAt      time.Time   `json:"updated_at"`
}

func NewDraft(w DraftWrite, now time.Time) (Draft, error) {
	design, err := ParseDesign(w.Template)
	if err != nil || !Hex(w.ID, 16) || w.ExpectedRevision < 0 || w.ExpectedRevision >= MaxRevision ||
		strings.TrimSpace(w.Name) != w.Name || len(w.Name) == 0 || len(w.Name) > 200 || !line(w.Name, 100) ||
		w.Locks == nil || len(w.Locks) != design.LayerCount || now.IsZero() {
		return Draft{}, ErrInvalid
	}
	return Draft{ID: w.ID, Revision: w.ExpectedRevision + 1, Name: w.Name, Template: w.Template,
		TemplateSHA256: Digest([]byte(w.Template)), Locks: w.Locks, References: design.References,
		CreatedAt: now.UTC(), UpdatedAt: now.UTC()}, nil
}

func DecodeDraftWrite(raw []byte) (DraftWrite, error) {
	var w DraftWrite
	m, ok := object(raw, "id", "expected_revision", "name", "template", "locks")
	if !UniqueJSON(raw, RecordLimit) || !ok || !decode(raw, &w) || !boolArray(m["locks"]) {
		return w, ErrInvalid
	}
	if _, err := NewDraft(w, time.Now()); err != nil {
		return w, err
	}
	return w, nil
}
func boolArray(raw []byte) bool {
	var values []json.RawMessage
	if json.Unmarshal(raw, &values) != nil || values == nil {
		return false
	}
	for _, v := range values {
		if string(v) != "true" && string(v) != "false" {
			return false
		}
	}
	return true
}

func equalRefs(a, b []Reference) bool {
	if a == nil || b == nil || len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
func ValidDraft(d Draft) bool {
	if d.Revision < 1 || d.Revision > MaxRevision || d.CreatedAt.IsZero() || d.UpdatedAt.Before(d.CreatedAt) {
		return false
	}
	expected, err := NewDraft(DraftWrite{d.ID, d.Revision - 1, d.Name, d.Template, d.Locks}, d.UpdatedAt)
	return err == nil && expected.TemplateSHA256 == d.TemplateSHA256 && equalRefs(expected.References, d.References)
}
func DecodeDraft(raw []byte) (Draft, error) {
	var d Draft
	m, ok := object(raw, "id", "revision", "name", "template", "template_sha256", "locks", "references", "created_at", "updated_at")
	if !UniqueJSON(raw, RecordLimit) || !ok || !decode(raw, &d) || !boolArray(m["locks"]) || !ValidDraft(d) {
		return d, ErrInvalid
	}
	var refs []json.RawMessage
	if json.Unmarshal(m["references"], &refs) != nil || len(refs) != len(d.References) {
		return d, ErrInvalid
	}
	for _, raw := range refs {
		if _, ok := object(raw, "kind", "id"); !ok {
			return d, ErrInvalid
		}
	}
	return d, nil
}

type Identity struct {
	Reference
	SHA256 string `json:"sha256"`
	Bytes  int64  `json:"bytes"`
}

func ValidInputs(d Draft, inputs []Identity) bool {
	if inputs == nil || len(inputs) != len(d.References) {
		return false
	}
	var total int64
	for i, v := range inputs {
		if v.Reference != d.References[i] || !Hex(v.SHA256, 32) || v.Bytes <= 0 || v.Bytes > MaxRevision {
			return false
		}
		if v.Kind != "source_video" {
			if v.Bytes > RasterLimit {
				return false
			}
			total += v.Bytes
			if total > RasterTotalLimit {
				return false
			}
		}
	}
	return true
}

type Export struct {
	Version           int        `json:"version"`
	AssetID           string     `json:"asset_id"`
	Name              string     `json:"name"`
	SHA256            string     `json:"sha256"`
	Bytes             int64      `json:"bytes"`
	Width             int        `json:"width"`
	Height            int        `json:"height"`
	MIME              string     `json:"mime"`
	Renderer          string     `json:"renderer"`
	InputVerification string     `json:"input_verification"`
	Language          string     `json:"language"`
	Draft             Draft      `json:"draft"`
	Inputs            []Identity `json:"inputs"`
	CreatedAt         time.Time  `json:"created_at"`
}
type ExportWrite struct {
	ExportID       string     `json:"export_id"`
	Revision       int64      `json:"revision"`
	TemplateSHA256 string     `json:"template_sha256"`
	Name           string     `json:"name"`
	Language       string     `json:"language"`
	Inputs         []Identity `json:"inputs"`
	Image          []byte     `json:"image_base64"`
}

const ExportRequestLimit = 3 << 20

func DecodeExportWrite(raw []byte) (ExportWrite, error) {
	var w ExportWrite
	m, ok := object(raw, "export_id", "revision", "template_sha256", "name", "language", "inputs", "image_base64")
	if !UniqueJSON(raw, ExportRequestLimit) || !ok || !decode(raw, &w) ||
		!Hex(w.ExportID, 16) || !Hex(w.TemplateSHA256, 32) || w.Revision < 1 || w.Revision > MaxRevision ||
		!namePattern.MatchString(w.Name) || (w.Language != "tr" && w.Language != "en") ||
		w.Inputs == nil || len(w.Inputs) > 10 || len(w.Image) < 1 || len(w.Image) > ImageLimit {
		return w, ErrInvalid
	}
	var identities []json.RawMessage
	if json.Unmarshal(m["inputs"], &identities) != nil || len(identities) != len(w.Inputs) {
		return w, ErrInvalid
	}
	for _, raw := range identities {
		if _, ok := object(raw, "kind", "id", "sha256", "bytes"); !ok {
			return w, ErrInvalid
		}
	}
	// encoding/json also accepts arrays of numbers for []byte. Only a
	// base64 JSON string is part of this bounded wire contract.
	if v := bytes.TrimSpace(m["image_base64"]); len(v) < 2 || v[0] != '"' {
		return w, ErrInvalid
	}
	return w, nil
}

func ValidExport(e Export) bool {
	if e.Version != 1 || !Hex(e.AssetID, 16) || !Hex(e.SHA256, 32) || e.Bytes < 1 || e.Bytes > ImageLimit ||
		e.Width != Width || e.Height != Height || e.Renderer != Renderer || e.InputVerification != InputVerification ||
		(e.Language != "tr" && e.Language != "en") || !ValidDraft(e.Draft) || !ValidInputs(e.Draft, e.Inputs) ||
		e.CreatedAt.Before(e.Draft.UpdatedAt) || !namePattern.MatchString(e.Name) {
		return false
	}
	design, err := ParseDesign(e.Draft.Template)
	return err == nil && ((design.Format == "jpg" && strings.HasSuffix(e.Name, ".jpg") && e.MIME == "image/jpeg") ||
		(design.Format == "png" && strings.HasSuffix(e.Name, ".png") && e.MIME == "image/png"))
}

// MatchesAsset ties a validated receipt to the immutable catalog row.
func (e Export) MatchesAsset(id, name, filename, sha string, size int64) bool {
	ext := ".png"
	if e.MIME == "image/jpeg" {
		ext = ".jpg"
	}
	return e.AssetID == id && e.Name == name && filename == id+ext && e.SHA256 == sha && e.Bytes == size
}
func DecodeExport(raw []byte) (Export, error) {
	var e Export
	m, ok := object(raw, "version", "asset_id", "name", "sha256", "bytes", "width", "height", "mime", "renderer", "input_verification", "language", "draft", "inputs", "created_at")
	if !UniqueJSON(raw, RecordLimit) || !ok || !decode(raw, &e) || !ValidExport(e) {
		return e, ErrInvalid
	}
	if _, err := DecodeDraft(m["draft"]); err != nil {
		return e, err
	}
	var identities []json.RawMessage
	if json.Unmarshal(m["inputs"], &identities) != nil || len(identities) != len(e.Inputs) {
		return e, ErrInvalid
	}
	for _, raw := range identities {
		if _, ok := object(raw, "kind", "id", "sha256", "bytes"); !ok {
			return e, ErrInvalid
		}
	}
	return e, nil
}

// ValidateSetting is the allowlist hook for portable backup and offline GC.
// The caller must still verify export/catalog associations before restore.
func ValidateSetting(key, value string) error {
	switch {
	case strings.HasPrefix(key, DraftPrefix):
		d, err := DecodeDraft([]byte(value))
		if err != nil || key != DraftPrefix+d.ID {
			return ErrInvalid
		}
	case strings.HasPrefix(key, ExportPrefix):
		e, err := DecodeExport([]byte(value))
		if err != nil || key != ExportPrefix+e.AssetID {
			return ErrInvalid
		}
	default:
		return ErrInvalid
	}
	return nil
}
