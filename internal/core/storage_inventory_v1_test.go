package core

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/whiteexcellent/vod-automation/internal/assets"
	"github.com/whiteexcellent/vod-automation/internal/jobs"
)

func TestV1StorageInventoryHTTPReadOnlyAndRedacted(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	store, err := jobs.Open(ctx, filepath.Join(dir, "fixture.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	library, err := assets.Open(filepath.Join(dir, "private-root-marker"), store, 0, assets.MiB)
	if err != nil {
		t.Fatal(err)
	}
	defer library.Close()
	a, err := library.Import(ctx, "private-display-marker.mp4", 3, strings.NewReader("abc"))
	if err != nil {
		t.Fatal(err)
	}
	if err := library.Root.WriteFile("private-token-marker.json", []byte("secret-fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	s := &Server{Store: store, Library: library, Bus: jobs.NewBus(), Mode: "pc", AllowedHosts: map[string]bool{"127.0.0.1:8765": true}, Logger: slog.New(slog.NewTextHandler(&logs, nil))}
	h := s.Handler()
	get := func(ctx context.Context, expected int) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8765/api/v1/storage/inventory", nil).WithContext(ctx)
		r.RemoteAddr = "127.0.0.1:1234"
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != expected {
			t.Fatalf("inventory HTTP: %d %s", w.Code, w.Body.String())
		}
		for _, marker := range []string{"private-root-marker", "private-display-marker", "private-token-marker", "secret-fixture"} {
			if strings.Contains(w.Body.String(), marker) || strings.Contains(logs.String(), marker) {
				t.Fatalf("private marker disclosed: %s", marker)
			}
		}
		return w
	}
	w := get(ctx, http.StatusOK)
	var report assets.Inventory
	if err := json.Unmarshal(w.Body.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	if report.CleanupAuthorized || report.Scope != "media_root_direct_entries" || report.Catalog.Files != 1 || report.ObservedLogical.Files != 2 || report.UnknownEntries != 1 {
		t.Fatalf("bad report: %+v", report)
	}
	for _, name := range []string{a.Filename, "private-token-marker.json"} {
		if _, err := library.Root.Lstat(name); err != nil {
			t.Fatal(err)
		}
	}
	release, err := library.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	get(ctx, http.StatusConflict)
	release()
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	get(canceled, http.StatusServiceUnavailable)
	if err := library.Close(); err != nil {
		t.Fatal(err)
	}
	get(ctx, http.StatusInternalServerError)
}
