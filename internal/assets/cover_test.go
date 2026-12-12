package assets

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/whiteexcellent/vod-automation/internal/cover"
	"github.com/whiteexcellent/vod-automation/internal/jobs"
)

func coverRaster(t *testing.T, width, height int, format string) []byte {
	t.Helper()
	im := image.NewRGBA(image.Rect(0, 0, width, height))
	for y := 0; y < height; y++ {
		for x := 0; x < width; x++ {
			im.SetRGBA(x, y, color.RGBA{R: uint8(x), G: uint8(y), B: 81, A: 255})
		}
	}
	var buf bytes.Buffer
	var err error
	if format == "jpg" {
		err = jpeg.Encode(&buf, im, &jpeg.Options{Quality: 85})
	} else {
		err = png.Encode(&buf, im)
	}
	if err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestCoverJPEGRejectsTrailingStreams(t *testing.T) {
	valid := coverRaster(t, cover.Width, cover.Height, "jpg")
	// A metadata segment may contain marker-like bytes (including SOI and
	// EOI). Such bytes are not image boundaries.
	app := []byte{0xff, 0xe1, 0, 8, 'a', 0xff, 0xd9, 0xff, 0xd8, 'b'}
	withMetadata := append(append(bytes.Clone(valid[:2]), app...), valid[2:]...)
	for _, raw := range [][]byte{valid, withMetadata} {
		if mime, err := coverImage(raw, "jpg"); err != nil || mime != "image/jpeg" {
			t.Fatalf("legitimate JPEG rejected: %q %v", mime, err)
		}
	}
	for name, raw := range map[string][]byte{
		"concatenated JPEG":             append(bytes.Clone(valid), valid...),
		"trailing bytes with final EOI": append(bytes.Clone(valid), 'x', 'y', 0xff, 0xd9),
		"duplicate EOI":                 append(bytes.Clone(valid), 0xff, 0xd9),
		"truncated EOI":                 valid[:len(valid)-1],
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := coverImage(raw, "jpg"); !errors.Is(err, jobs.ErrInvalid) {
				t.Fatalf("malformed JPEG accepted: %v", err)
			}
		})
	}
}

func TestCoverRasterPublicationAndReopen(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	dbPath, mediaPath := filepath.Join(root, "studio.sqlite"), filepath.Join(root, "media")
	store, err := jobs.Open(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if store != nil {
			_ = store.Close()
		}
	}()
	lib, err := Open(mediaPath, store, 0, 4*MiB)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if lib != nil {
			_ = lib.Close()
		}
	}()

	sourceBytes := coverRaster(t, 8, 8, "png")
	source, err := lib.Import(ctx, "source.png", int64(len(sourceBytes)), bytes.NewReader(sourceBytes))
	if err != nil {
		t.Fatal(err)
	}
	draftID := strings.Repeat("1", 32)
	template := fmt.Sprintf(`{"version":2,"source":{"kind":"image","assetId":%q,"seconds":0},"background":"#17251f","shade":50,"title":{"text":"Fixture","color":"#ffffff","size":86,"bold":true,"x":50,"y":45},"subtitle":{"text":"","color":"#ffffff","size":42,"bold":false,"x":50,"y":60},"logo":{"assetId":%q,"x":88,"y":12,"width":18},"format":"png","filename":"cover","layers":[{"kind":"image","assetId":%q,"x":20,"y":20,"width":40,"opacity":100,"rotation":0}]}`, source.ID, source.ID, source.ID)
	write := cover.DraftWrite{ID: draftID, Name: "persisted", Template: template, Locks: []bool{true}}
	draft, err := store.WriteCoverDraft(ctx, write)
	if err != nil {
		t.Fatal(err)
	}
	inputs := make([]cover.Identity, 0, len(draft.References))
	for _, ref := range draft.References {
		inputs = append(inputs, cover.Identity{Reference: ref, SHA256: source.SHA256, Bytes: source.Bytes})
	}
	if len(inputs) != 3 || inputs[0].Kind != "source_image" || inputs[1].Kind != "logo" || inputs[2].Kind != "layer_image" {
		t.Fatalf("unexpected ordered references: %+v", inputs)
	}
	pngBytes := coverRaster(t, cover.Width, cover.Height, "png")
	pngWrite := cover.ExportWrite{ExportID: strings.Repeat("2", 32), Revision: draft.Revision, TemplateSHA256: draft.TemplateSHA256,
		Name: "cover.png", Language: "tr", Inputs: inputs, Image: pngBytes}
	reject := func(w cover.ExportWrite, want error) {
		t.Helper()
		if _, e := lib.PublishCover(ctx, draftID, w); !errors.Is(e, want) {
			t.Fatalf("invalid publication accepted or wrong error: %v want %v", e, want)
		}
		if _, e := store.Asset(ctx, w.ExportID); !errors.Is(e, jobs.ErrNotFound) {
			t.Fatalf("rejected publication registered an asset: %v", e)
		}
		if _, e := store.CoverExport(ctx, w.ExportID); !errors.Is(e, jobs.ErrNotFound) {
			t.Fatalf("rejected publication registered a receipt: %v", e)
		}
		for _, suffix := range []string{".png", ".jpg", ".partial"} {
			if _, e := lib.Root.Lstat(w.ExportID + suffix); !errors.Is(e, os.ErrNotExist) {
				t.Fatalf("rejected publication left a file: %v", e)
			}
		}
	}
	bad := pngWrite
	bad.Image = coverRaster(t, 32, 32, "png")
	reject(bad, jobs.ErrInvalid)
	bad = pngWrite
	bad.Image = bytes.Clone(pngBytes)
	bad.Image[len(bad.Image)-1] ^= 1 // break the IEND CRC without changing dimensions/length
	reject(bad, jobs.ErrInvalid)
	bad = pngWrite
	bad.Inputs = append([]cover.Identity(nil), inputs...)
	bad.Inputs[0], bad.Inputs[1] = bad.Inputs[1], bad.Inputs[0]
	reject(bad, jobs.ErrInvalid)
	bad = pngWrite
	bad.Inputs = append([]cover.Identity(nil), inputs...)
	bad.Inputs[0].SHA256 = strings.Repeat("a", 64)
	reject(bad, jobs.ErrConflict)
	changedSource := bytes.Clone(sourceBytes)
	changedSource[len(changedSource)/2] ^= 1
	if err = lib.Root.WriteFile(source.Filename, changedSource, 0600); err != nil {
		t.Fatal(err)
	}
	reject(pngWrite, jobs.ErrConflict)
	if err = lib.Root.WriteFile(source.Filename, sourceBytes, 0600); err != nil {
		t.Fatal(err)
	}
	pngPub, err := lib.PublishCover(ctx, draftID, pngWrite)
	if err != nil {
		t.Fatal(err)
	}
	if pngPub.Asset.SHA256 != cover.Digest(pngBytes) || pngPub.Provenance.InputVerification != cover.InputVerification ||
		pngPub.Provenance.Renderer != cover.Renderer || pngPub.Provenance.Draft.Revision != 1 ||
		len(pngPub.Provenance.Inputs) != 3 || !pngPub.Provenance.Draft.Locks[0] {
		t.Fatalf("incorrect PNG provenance: %+v", pngPub)
	}

	write.ExpectedRevision, write.Template = 1, strings.Replace(template, `"format":"png"`, `"format":"jpg"`, 1)
	jpgDraft, err := store.WriteCoverDraft(ctx, write)
	if err != nil {
		t.Fatal(err)
	}
	jpgBytes := coverRaster(t, cover.Width, cover.Height, "jpg")
	jpgWrite := cover.ExportWrite{ExportID: strings.Repeat("3", 32), Revision: jpgDraft.Revision,
		TemplateSHA256: jpgDraft.TemplateSHA256, Name: "cover.jpg", Language: "en", Inputs: inputs, Image: jpgBytes}
	bad = jpgWrite
	bad.Image = jpgBytes[:len(jpgBytes)-2]
	reject(bad, jobs.ErrInvalid)
	bad = jpgWrite
	bad.Image = pngBytes
	reject(bad, jobs.ErrInvalid)
	bad = jpgWrite
	bad.Image = append(bytes.Clone(jpgBytes), jpgBytes...)
	reject(bad, jobs.ErrInvalid)
	jpgPub, err := lib.PublishCover(ctx, draftID, jpgWrite)
	if err != nil {
		t.Fatal(err)
	}
	if jpgPub.Provenance.MIME != "image/jpeg" || jpgPub.Provenance.Draft.Revision != 2 || jpgPub.Asset.SHA256 != cover.Digest(jpgBytes) {
		t.Fatalf("incorrect JPEG provenance: %+v", jpgPub)
	}

	// A new library and database connection must retain both historical
	// receipts and the latest editable draft.
	if err = lib.Close(); err != nil {
		t.Fatal(err)
	}
	if err = store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = jobs.Open(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	lib, err = Open(mediaPath, store, 0, 4*MiB)
	if err != nil {
		t.Fatal(err)
	}
	reopened, err := store.CoverDraft(ctx, draftID)
	if err != nil || reopened.Revision != 2 || reopened.TemplateSHA256 != jpgDraft.TemplateSHA256 || !reopened.Locks[0] {
		t.Fatalf("draft did not survive reopen: %+v %v", reopened, err)
	}
	for _, want := range []CoverPublication{pngPub, jpgPub} {
		got, e := lib.ReadCoverPublication(ctx, want.Asset.ID)
		if e != nil || got.Provenance.Draft.Revision != want.Provenance.Draft.Revision || got.Asset.SHA256 != want.Asset.SHA256 {
			t.Fatalf("publication did not survive reopen: %+v %v", got, e)
		}
		if a, e := store.CatalogAsset(ctx, got.Asset.ID); e != nil || a.Role != "cover" {
			t.Fatalf("invalid catalog role: %+v %v", a, e)
		}
	}
	mutated := bytes.Clone(jpgBytes)
	mutated[len(mutated)/2] ^= 1
	if err = lib.Root.WriteFile(jpgPub.Asset.ID+".jpg", mutated, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = lib.ReadCoverPublication(ctx, jpgPub.Asset.ID); !errors.Is(err, jobs.ErrConflict) {
		t.Fatalf("same-size corrupt publication read accepted: %v", err)
	}
	if _, err = lib.PublishCover(ctx, draftID, jpgWrite); !errors.Is(err, jobs.ErrConflict) {
		t.Fatalf("same-size corrupt publication retry accepted: %v", err)
	}
	if err = lib.Root.WriteFile(jpgPub.Asset.ID+".jpg", jpgBytes, 0600); err != nil {
		t.Fatal(err)
	}

	// A structurally valid but false receipt must not retain the cover role.
	if err = lib.Close(); err != nil {
		t.Fatal(err)
	}
	if err = store.Close(); err != nil {
		t.Fatal(err)
	}
	tampered := pngPub.Provenance
	tampered.SHA256 = strings.Repeat("b", 64)
	raw, err := json.Marshal(tampered)
	if err != nil || cover.ValidateSetting(cover.ExportPrefix+tampered.AssetID, string(raw)) != nil {
		t.Fatal("fixture must be structurally valid")
	}
	db, err := sql.Open("sqlite", filepath.ToSlash(dbPath))
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.ExecContext(ctx, "UPDATE settings SET value=? WHERE key=?", string(raw), cover.ExportPrefix+tampered.AssetID)
	_ = db.Close()
	if err != nil {
		t.Fatal(err)
	}
	store, err = jobs.Open(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	lib, err = Open(mediaPath, store, 0, 4*MiB)
	if err != nil {
		t.Fatal(err)
	}
	if got, e := store.CatalogAsset(ctx, tampered.AssetID); e != nil || got.Role != "review" {
		t.Fatalf("false receipt promoted: %+v %v", got, e)
	}
	if _, err = lib.ReadCoverPublication(ctx, tampered.AssetID); !errors.Is(err, jobs.ErrConflict) {
		t.Fatalf("false receipt read accepted: %v", err)
	}
	if err = lib.VerifyIntegrity(ctx, source.ID); err != nil {
		t.Fatal("source changed:", err)
	}
}
