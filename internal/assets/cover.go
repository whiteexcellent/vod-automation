package assets

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"image"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/cover"
	"github.com/whiteexcellent/vod-automation/internal/jobs"
)

type CoverPublication struct {
	Asset      jobs.Asset   `json:"asset"`
	Provenance cover.Export `json:"provenance"`
}

// completeCoverJPEG walks length-delimited marker segments and the
// entropy-coded scans. An EOI byte pair inside APP/COM metadata is not
// the end of an image; a stuffed FF or restart marker within a scan is
// not an image boundary either. Only the first actual EOI may end the
// file. The image decoder independently verifies the pixel data.
func completeCoverJPEG(raw []byte) bool {
	if len(raw) < 4 || raw[0] != 0xff || raw[1] != 0xd8 {
		return false
	}
	p, scanning, sawScan := 2, false, false
	for p < len(raw) {
		if scanning {
			for p < len(raw) && raw[p] != 0xff {
				p++
			}
		}
		if p == len(raw) || raw[p] != 0xff {
			return false
		}
		// Marker prefixes may be preceded by FF fill bytes.
		for p < len(raw) && raw[p] == 0xff {
			p++
		}
		if p == len(raw) {
			return false
		}
		marker := raw[p]
		p++
		if scanning && (marker == 0x00 || (marker >= 0xd0 && marker <= 0xd7)) {
			continue
		}
		scanning = false
		switch marker {
		case 0xd9:
			return sawScan && p == len(raw)
		case 0xd8, 0x00, 0xd0, 0xd1, 0xd2, 0xd3, 0xd4, 0xd5, 0xd6, 0xd7:
			return false
		case 0x01: // TEM is a standalone marker.
			continue
		default:
			// All supported non-standalone markers have a length field.
			if marker < 0xc0 || len(raw)-p < 2 {
				return false
			}
			n := int(binary.BigEndian.Uint16(raw[p : p+2]))
			if n < 2 || n > len(raw)-p {
				return false
			}
			p += n
			if marker == 0xda {
				scanning, sawScan = true, true
			}
		}
	}
	return false
}

// Reject non-cover sizes before invoking a native raster decoder. In addition
// to the full pixel decode, require a single complete PNG or JPEG stream.
func coverImage(raw []byte, format string) (string, error) {
	if len(raw) < 12 || len(raw) > cover.ImageLimit {
		return "", jobs.ErrInvalid
	}
	config, kind, err := image.DecodeConfig(bytes.NewReader(raw))
	if err != nil || config.Width != cover.Width || config.Height != cover.Height {
		return "", jobs.ErrInvalid
	}
	switch {
	case format == "png" && kind == "png":
		p := 8
		ended := false
		for p+12 <= len(raw) {
			n := int64(binary.BigEndian.Uint32(raw[p : p+4]))
			end := int64(p) + 12 + n
			if end > int64(len(raw)) {
				return "", jobs.ErrInvalid
			}
			switch string(raw[p+4 : p+8]) {
			case "acTL", "fcTL", "fdAT":
				return "", jobs.ErrInvalid
			case "IEND":
				if n != 0 || end != int64(len(raw)) {
					return "", jobs.ErrInvalid
				}
				ended = true
			}
			p = int(end)
			if ended {
				break
			}
		}
		if !ended {
			return "", jobs.ErrInvalid
		}
	case format == "jpg" && kind == "jpeg":
		if !completeCoverJPEG(raw) {
			return "", jobs.ErrInvalid
		}
	default:
		return "", jobs.ErrInvalid
	}
	reader := bytes.NewReader(raw)
	decoded, decodedKind, err := image.Decode(reader)
	if err != nil || decodedKind != kind || decoded.Bounds().Dx() != cover.Width || decoded.Bounds().Dy() != cover.Height {
		return "", jobs.ErrInvalid
	}
	if kind == "jpeg" {
		return "image/jpeg", nil
	}
	return "image/png", nil
}

func (l *Library) verifyCoverInputs(ctx context.Context, d cover.Draft, inputs []cover.Identity) error {
	if !cover.ValidInputs(d, inputs) {
		return jobs.ErrInvalid
	}
	seen := map[string]bool{}
	for _, v := range inputs {
		a, err := l.Store.CatalogAsset(ctx, v.ID)
		if err != nil {
			return err
		}
		mediaType := MediaType(a.Filename)
		video := v.Kind == "source_video"
		if a.Role == "review" || a.SHA256 != v.SHA256 || a.Bytes != v.Bytes ||
			(video && !strings.HasPrefix(mediaType, "video/")) ||
			(!video && !strings.HasPrefix(mediaType, "image/")) {
			return jobs.ErrConflict
		}
		opened, f, err := l.OpenAsset(ctx, v.ID)
		if err != nil {
			return err
		}
		_ = f.Close()
		if opened.ID != a.ID || opened.Bytes != a.Bytes || opened.SHA256 != a.SHA256 || opened.Filename != a.Filename {
			return jobs.ErrConflict
		}
		// A VOD may be many GiB; only catalog+regular-file identity is
		// checked for video. Raster bytes are independently hashed here.
		if !video && !seen[v.ID] {
			if err = l.VerifyIntegrity(ctx, v.ID); err != nil {
				return jobs.ErrConflict
			}
			seen[v.ID] = true
		}
	}
	return nil
}

// ReadCoverPublication verifies the catalog association and current file
// digest, rather than trusting a stale provenance marker alone.
func (l *Library) ReadCoverPublication(ctx context.Context, id string) (CoverPublication, error) {
	e, err := l.Store.CoverExport(ctx, id)
	if err != nil {
		return CoverPublication{}, err
	}
	catalog, err := l.Store.CatalogAsset(ctx, id)
	if err != nil {
		return CoverPublication{}, err
	}
	a := catalog.Asset
	if catalog.Role != "cover" || !e.MatchesAsset(a.ID, a.Name, a.Filename, a.SHA256, a.Bytes) {
		return CoverPublication{}, jobs.ErrConflict
	}
	if err = l.VerifyIntegrity(ctx, id); err != nil {
		return CoverPublication{}, jobs.ErrConflict
	}
	return CoverPublication{a, e}, nil
}

// PublishCover uses a stable client operation ID. Exact acknowledgment
// retries can return historical provenance even after the draft changes.
// A different request with the same ID never overwrites the existing file.
func (l *Library) PublishCover(ctx context.Context, draftID string, w cover.ExportWrite) (CoverPublication, error) {
	if l == nil || l.Store == nil || l.Root == nil || !cover.Hex(draftID, 16) || !cover.Hex(w.ExportID, 16) ||
		!cover.Hex(w.TemplateSHA256, 32) || w.Revision < 1 || len(w.Image) == 0 || len(w.Image) > cover.ImageLimit {
		return CoverPublication{}, jobs.ErrInvalid
	}
	release, err := l.Acquire(ctx)
	if err != nil {
		return CoverPublication{}, err
	}
	defer release()
	digest := cover.Digest(w.Image)
	prior, err := l.Store.CoverExport(ctx, w.ExportID)
	if err == nil {
		if prior.Draft.ID != draftID || prior.Draft.Revision != w.Revision || prior.Draft.TemplateSHA256 != w.TemplateSHA256 ||
			prior.SHA256 != digest || prior.Bytes != int64(len(w.Image)) || prior.Name != w.Name ||
			prior.Language != w.Language || !reflect.DeepEqual(prior.Inputs, w.Inputs) {
			return CoverPublication{}, jobs.ErrConflict
		}
		return l.ReadCoverPublication(ctx, w.ExportID)
	}
	if !errors.Is(err, jobs.ErrNotFound) {
		return CoverPublication{}, err
	}
	d, err := l.Store.CoverDraft(ctx, draftID)
	if err != nil {
		return CoverPublication{}, err
	}
	if d.Revision != w.Revision || d.TemplateSHA256 != w.TemplateSHA256 {
		return CoverPublication{}, jobs.ErrConflict
	}
	design, err := cover.ParseDesign(d.Template)
	if err != nil {
		return CoverPublication{}, jobs.ErrConflict
	}
	kind, err := coverImage(w.Image, design.Format)
	if err != nil {
		return CoverPublication{}, err
	}
	now := time.Now().UTC()
	if now.Before(d.UpdatedAt) {
		now = d.UpdatedAt
	}
	e := cover.Export{Version: 1, AssetID: w.ExportID, Name: w.Name, SHA256: digest, Bytes: int64(len(w.Image)),
		Width: cover.Width, Height: cover.Height, MIME: kind, Renderer: cover.Renderer, InputVerification: cover.InputVerification,
		Language: w.Language, Draft: d, Inputs: w.Inputs, CreatedAt: now}
	if !cover.ValidExport(e) || e.Bytes > l.MaxBytes {
		return CoverPublication{}, jobs.ErrInvalid
	}
	if err = l.verifyCoverInputs(ctx, d, w.Inputs); err != nil {
		return CoverPublication{}, err
	}
	if err = ctx.Err(); err != nil {
		return CoverPublication{}, err
	}
	// A pre-existing row or file is never reused as a new publication.
	if _, err = l.Store.Asset(ctx, w.ExportID); !errors.Is(err, jobs.ErrNotFound) {
		if err == nil {
			err = jobs.ErrConflict
		}
		return CoverPublication{}, err
	}
	ext := "." + design.Format
	final := w.ExportID + ext
	for _, name := range []string{w.ExportID + ".png", w.ExportID + ".jpg", w.ExportID + ".partial"} {
		if _, err = l.Root.Lstat(name); !errors.Is(err, os.ErrNotExist) {
			if err == nil {
				err = jobs.ErrConflict
			}
			return CoverPublication{}, err
		}
	}
	free, err := l.FreeBytes()
	if err != nil {
		return CoverPublication{}, err
	}
	if free < uint64(l.Reserve) || uint64(e.Bytes) > free-uint64(l.Reserve) {
		return CoverPublication{}, ErrSpace
	}
	partial := w.ExportID + ".partial"
	f, err := l.Root.OpenFile(partial, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return CoverPublication{}, err
	}
	defer f.Close()
	defer l.Root.Remove(partial)
	n, err := io.Copy(f, &contextReader{ctx: ctx, r: bytes.NewReader(w.Image)})
	if err != nil {
		return CoverPublication{}, err
	}
	if n != e.Bytes {
		return CoverPublication{}, jobs.ErrConflict
	}
	if err = f.Sync(); err != nil {
		return CoverPublication{}, err
	}
	if err = f.Close(); err != nil {
		return CoverPublication{}, err
	}
	if err = ctx.Err(); err != nil {
		return CoverPublication{}, err
	}
	// Hard link publishes without replacing existing media. Retain final
	// output on any ambiguous commit, as the ordinary import path does.
	if err = l.Root.Link(partial, final); err != nil {
		return CoverPublication{}, err
	}
	a, err := l.verifyGenerated(ctx, w.ExportID, w.Name, filepath.Ext(final), digest)
	if err != nil {
		return CoverPublication{}, err
	}
	if a.Bytes != e.Bytes {
		return CoverPublication{}, jobs.ErrConflict
	}
	a, err = l.Store.CommitCoverExport(ctx, e, a)
	if err != nil {
		return CoverPublication{}, err
	}
	return CoverPublication{a, e}, nil
}
