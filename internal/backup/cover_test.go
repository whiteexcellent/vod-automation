package backup

import (
	"bytes"
	"context"
	"image"
	"image/png"
	"path/filepath"
	"strings"
	"testing"

	"github.com/whiteexcellent/vod-automation/internal/assets"
	"github.com/whiteexcellent/vod-automation/internal/cover"
	"github.com/whiteexcellent/vod-automation/internal/jobs"
)

const coverBackupTemplate = `{"version":1,"source":{"kind":"solid","assetId":"","seconds":0},"background":"#17251f","shade":50,"title":{"text":"","color":"#ffffff","size":86,"bold":true,"x":50,"y":45},"subtitle":{"text":"","color":"#ffffff","size":42,"bold":false,"x":50,"y":60},"logo":{"assetId":"","x":88,"y":12,"width":18},"format":"png","filename":"cover"}`

func TestCoverBackupRestoreAndCorruptReceipt(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	data := filepath.Join(root, "data")
	mustMkdir(t, data)
	store, err := jobs.Open(ctx, filepath.Join(data, "studio.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	lib, err := assets.Open(filepath.Join(data, "media"), store, 0, 4*assets.MiB)
	if err != nil {
		store.Close()
		t.Fatal(err)
	}
	defer lib.Close()
	id, exportID := strings.Repeat("a", 32), strings.Repeat("b", 32)
	d, err := store.WriteCoverDraft(ctx, cover.DraftWrite{ID: id, Name: "cover", Template: coverBackupTemplate, Locks: []bool{}})
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err = png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 1280, 720))); err != nil {
		t.Fatal(err)
	}
	p, err := lib.PublishCover(ctx, id, cover.ExportWrite{ExportID: exportID, Revision: d.Revision, TemplateSHA256: d.TemplateSHA256, Name: "cover.png", Language: "en", Inputs: []cover.Identity{}, Image: buf.Bytes()})
	if err != nil {
		t.Fatal(err)
	}
	if err = store.Close(); err != nil {
		t.Fatal(err)
	}
	archive := filepath.Join(root, "cover.zip")
	if _, err = Backup(ctx, data, archive); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(root, "restored")
	if _, err = Restore(ctx, archive, dest); err != nil {
		t.Fatal(err)
	}
	restored, err := jobs.Open(ctx, filepath.Join(dest, "studio.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer restored.Close()
	if got, e := restored.CoverDraft(ctx, id); e != nil || got.TemplateSHA256 != d.TemplateSHA256 || got.Revision != d.Revision {
		t.Fatalf("restored draft %+v %v", got, e)
	}
	if got, e := restored.CatalogAsset(ctx, exportID); e != nil || got.Role != "cover" || got.SHA256 != p.Asset.SHA256 {
		t.Fatalf("restored catalog %+v %v", got, e)
	}
	if got, e := restored.CoverExport(ctx, exportID); e != nil || got.SHA256 != p.Provenance.SHA256 {
		t.Fatalf("restored receipt %+v %v", got, e)
	}
	db, err := openDB(ctx, filepath.Join(data, "studio.sqlite"), false)
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, "UPDATE settings SET value='{}' WHERE key=?", cover.ExportPrefix+exportID)
	db.Close()
	if _, err = Backup(ctx, data, filepath.Join(root, "bad.zip")); err == nil {
		t.Fatal("corrupt provenance was silently backed up")
	}
}
