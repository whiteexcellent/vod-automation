package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/png"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/whiteexcellent/vod-automation/internal/assets"
	"github.com/whiteexcellent/vod-automation/internal/cover"
	"github.com/whiteexcellent/vod-automation/internal/jobs"
)

const coverFixtureTemplate = `{"version":1,"source":{"kind":"solid","assetId":"","seconds":0},"background":"#17251f","shade":50,"title":{"text":"","color":"#ffffff","size":86,"bold":true,"x":50,"y":45},"subtitle":{"text":"","color":"#ffffff","size":42,"bold":false,"x":50,"y":60},"logo":{"assetId":"","x":88,"y":12,"width":18},"format":"png","filename":"cover"}`

func TestCoverHTTPPersistenceAndPublication(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, "studio.sqlite")
	store, err := jobs.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	lib, err := assets.Open(filepath.Join(dir, "media"), store, 0, 4*assets.MiB)
	if err != nil {
		t.Fatal(err)
	}
	defer lib.Close()
	dataID, err := store.DataID(ctx)
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{Store: store, Library: lib, InstanceID: "cover-test", AllowedHosts: map[string]bool{"127.0.0.1:8765": true}, Bus: jobs.NewBus()}
	handler := s.Handler()
	call := func(method, path string, body any, scoped bool, status int) *httptest.ResponseRecorder {
		t.Helper()
		var raw []byte
		if body != nil {
			var e error
			raw, e = json.Marshal(body)
			if e != nil {
				t.Fatal(e)
			}
		}
		r := httptest.NewRequest(method, "http://127.0.0.1:8765"+path, bytes.NewReader(raw))
		r.RemoteAddr = "127.0.0.1:1234"
		r.Header.Set("Content-Type", "application/json")
		if scoped {
			r.Header.Set("X-VOD-Data-ID", dataID)
			r.Header.Set("X-VOD-Instance-ID", s.InstanceID)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != status {
			t.Fatalf("%s %s: %d want %d: %s", method, path, w.Code, status, w.Body.String())
		}
		return w
	}
	if !s.Capabilities[CoverPersistenceCapability].Available {
		t.Fatal("cover capability absent")
	}
	draftID := strings.Repeat("a", 32)
	base := "/api/v1/covers"
	draftPath := base + "/" + draftID
	write := cover.DraftWrite{ID: draftID, Name: "fixture", Template: coverFixtureTemplate, Locks: []bool{}}
	call(http.MethodPost, base, write, false, 400)
	var d cover.Draft
	w := call(http.MethodPost, base, write, true, 200)
	if json.Unmarshal(w.Body.Bytes(), &d) != nil || d.Revision != 1 || d.TemplateSHA256 != cover.Digest([]byte(write.Template)) {
		t.Fatal("incorrect draft")
	}
	retry := call(http.MethodPost, base, write, true, 200)
	if retry.Body.String() != w.Body.String() {
		t.Fatal("create retry changed record")
	}
	write.ExpectedRevision = 1
	write.Name = "revision two"
	w = call(http.MethodPut, draftPath, write, true, 200)
	if json.Unmarshal(w.Body.Bytes(), &d) != nil || d.Revision != 2 {
		t.Fatal("incorrect revision")
	}
	stale := write
	stale.Name = "stale competitor"
	call(http.MethodPut, draftPath, stale, true, 409)
	call(http.MethodGet, base+"?limit=1", nil, true, 200)
	call(http.MethodGet, draftPath, nil, true, 200)

	var imageBytes bytes.Buffer
	if err = png.Encode(&imageBytes, image.NewRGBA(image.Rect(0, 0, 1280, 720))); err != nil {
		t.Fatal(err)
	}
	raw := imageBytes.Bytes()
	exportID := strings.Repeat("b", 32)
	export := cover.ExportWrite{ExportID: exportID, Revision: 2, TemplateSHA256: d.TemplateSHA256, Name: "cover.png", Language: "en", Inputs: []cover.Identity{}, Image: raw}
	bad := export
	bad.Revision = 1
	call(http.MethodPost, draftPath+"/export", bad, true, 409)
	bad = export
	bad.Image = []byte("not an image")
	call(http.MethodPost, draftPath+"/export", bad, true, 400)
	if _, err = lib.Root.Stat(exportID + ".png"); !os.IsNotExist(err) {
		t.Fatalf("failed export created file: %v", err)
	}
	w = call(http.MethodPost, draftPath+"/export", export, true, 200)
	var pub assets.CoverPublication
	if json.Unmarshal(w.Body.Bytes(), &pub) != nil || pub.Provenance.Draft.Revision != 2 || pub.Asset.SHA256 != cover.Digest(raw) {
		t.Fatal("wrong publication")
	}
	if a, e := store.CatalogAsset(ctx, exportID); e != nil || a.Role != "cover" {
		t.Fatalf("catalog role: %+v %v", a, e)
	}
	if inv, e := lib.Inventory(ctx); e != nil || inv.ByRole["cover"] != (assets.Usage{Files: 1, Bytes: pub.Asset.Bytes}) || inv.ObservedByClass["registered_cover"] != (assets.Usage{Files: 1, Bytes: pub.Asset.Bytes}) {
		t.Fatalf("cover inventory classification: %+v %v", inv, e)
	}
	if !bytes.Equal(w.Body.Bytes(), call(http.MethodGet, base+"/exports/"+exportID, nil, true, 200).Body.Bytes()) {
		t.Fatal("receipt read mismatch")
	}
	write.ExpectedRevision = 2
	write.Name = "revision three"
	call(http.MethodPut, draftPath, write, true, 200)
	if !bytes.Equal(w.Body.Bytes(), call(http.MethodPost, draftPath+"/export", export, true, 200).Body.Bytes()) {
		t.Fatal("historical retry changed receipt")
	}
	bad = export
	bad.Language = "tr"
	call(http.MethodPost, draftPath+"/export", bad, true, 409)
	query := url.Values{"data_id": {dataID}, "instance_id": {s.InstanceID}, "sha256": {pub.Asset.SHA256}, "bytes": {strconv.FormatInt(pub.Asset.Bytes, 10)}}
	mediaPath := base + "/media/" + exportID + "/content?" + query.Encode()
	if !bytes.Equal(call(http.MethodGet, mediaPath, nil, false, 200).Body.Bytes(), raw) {
		t.Fatal("fenced media mismatch")
	}
	query.Set("sha256", strings.Repeat("0", 64))
	call(http.MethodGet, base+"/media/"+exportID+"/content?"+query.Encode(), nil, false, 409)
	if err = os.WriteFile(filepath.Join(dir, "media", exportID+".png"), []byte("changed"), 0600); err != nil {
		t.Fatal(err)
	}
	call(http.MethodGet, base+"/exports/"+exportID, nil, true, 409)
}

func TestCoverProxyReferencePreventsEviction(t *testing.T) {
	ctx := context.Background()
	f := newGCFixture(t)
	template := strings.Replace(coverFixtureTemplate, `"kind":"solid","assetId":""`, `"kind":"video","assetId":"`+f.producer.ID+`"`, 1)
	d, err := f.store.WriteCoverDraft(ctx, cover.DraftWrite{ID: strings.Repeat("f", 32), Name: "uses proxy", Template: template, Locks: []bool{}})
	if err != nil {
		t.Fatal(err)
	}
	preview, err := (ProxyJobs{Library: f.lib}).StoragePreview(ctx)
	if err != nil || !preview.ReferencesComplete || preview.CandidateCount != 0 || len(preview.Entries) != 1 ||
		!strings.Contains(strings.Join(preview.Entries[0].Reasons, ","), "cover_reference") {
		t.Fatalf("cover reference missing from advisory scan: %+v %v", preview, err)
	}
	raw, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	visit := gcReferenceVisitor(ctx, f.producer, f.proof.Asset, f.source)
	if err = visit(jobs.ProxyGCReference{Kind: "setting", Owner: cover.DraftPrefix + d.ID, Value: string(raw)}); !errors.Is(err, jobs.ErrConflict) {
		t.Fatalf("expected cover fence, got %v", err)
	}
	if err = visit(jobs.ProxyGCReference{Kind: "setting", Owner: cover.DraftPrefix + d.ID, Value: "{}"}); !errors.Is(err, jobs.ErrConflict) {
		t.Fatalf("expected malformed cover fence, got %v", err)
	}
	f.close(t)
	out, err := OfflineProxyGC(ctx, f.request(true))
	if err == nil || out.Status != "blocked" || out.Receipt != nil {
		t.Fatalf("GC ignored cover: %+v %v", out, err)
	}
	if _, err = os.Stat(f.file()); err != nil {
		t.Fatal("protected proxy removed", err)
	}
}
