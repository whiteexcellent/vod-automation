package core

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/whiteexcellent/vod-automation/internal/assets"
	"github.com/whiteexcellent/vod-automation/internal/jobs"
)

func TestRenderStorageReadOnlyRetainedEvidence(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	store, err := jobs.Open(ctx, filepath.Join(dir, "studio.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	lib, err := assets.Open(filepath.Join(dir, "media"), store, 0, 8<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer lib.Close()
	work := filepath.Join(lib.Path, strings.Repeat("a", 32)+fullRenderWorkSuffix)
	if err = os.Mkdir(work, 0700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(work, "uncertain.bin")
	if err = os.WriteFile(file, []byte("retain me"), 0600); err != nil {
		t.Fatal(err)
	}
	s := &Server{Library: lib}
	req := httptest.NewRequest("GET", "/api/v1/storage/render-workspaces", nil)
	w := httptest.NewRecorder()
	s.renderStorage(w, req)
	var result renderStoragePreview
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &result) != nil || !result.ReadOnly || !result.AccountingComplete || result.LogicalBytes != 9 || result.AvailableBytes != fullRenderStagingQuota-9 {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
	release, err := lib.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	w = httptest.NewRecorder()
	s.renderStorage(w, req)
	release()
	if w.Code != 409 {
		t.Fatalf("busy returned %d", w.Code)
	}
	if b, e := os.ReadFile(file); e != nil || string(b) != "retain me" {
		t.Fatalf("retained file changed: %v", e)
	}
}
