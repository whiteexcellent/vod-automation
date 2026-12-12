package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/whiteexcellent/vod-automation/internal/cover"
)

const coverCASFixture = `{"version":1,"source":{"kind":"solid","assetId":"","seconds":0},"background":"#17251f","shade":50,"title":{"text":"","color":"#ffffff","size":86,"bold":true,"x":50,"y":45},"subtitle":{"text":"","color":"#ffffff","size":42,"bold":false,"x":50,"y":60},"logo":{"assetId":"","x":88,"y":12,"width":18},"format":"png","filename":"cover"}`

func TestCoverConcurrentCASAndCatalogFailClosed(t *testing.T) {
	ctx := context.Background()
	s := testStore(t)
	id := strings.Repeat("d", 32)
	w := cover.DraftWrite{ID: id, Name: "original", Template: coverCASFixture, Locks: []bool{}}
	d, err := s.WriteCoverDraft(ctx, w)
	if err != nil {
		t.Fatal(err)
	}
	w.ExpectedRevision = d.Revision
	var wg sync.WaitGroup
	results := make(chan error, 2)
	for _, name := range []string{"one", "two"} {
		copy := w
		copy.Name = name
		wg.Add(1)
		go func() { defer wg.Done(); _, e := s.WriteCoverDraft(ctx, copy); results <- e }()
	}
	wg.Wait()
	close(results)
	wins, conflicts := 0, 0
	for e := range results {
		if e == nil {
			wins++
		} else if errors.Is(e, ErrConflict) {
			conflicts++
		} else {
			t.Fatal(e)
		}
	}
	if wins != 1 || conflicts != 1 {
		t.Fatalf("wins=%d conflicts=%d", wins, conflicts)
	}
	d, err = s.CoverDraft(ctx, id)
	if err != nil || d.Revision != 2 {
		t.Fatalf("draft %+v %v", d, err)
	}
	a := Asset{ID: strings.Repeat("e", 32), Name: "plain.png", Bytes: 42, SHA256: strings.Repeat("a", 64)}
	a.Filename = a.ID + ".png"
	if _, err = s.AddAsset(ctx, a); err != nil {
		t.Fatal(err)
	}
	if got, e := s.CatalogAsset(ctx, a.ID); e != nil || got.Role != "source" {
		t.Fatalf("plain import %+v %v", got, e)
	}
	if _, err = s.db.ExecContext(ctx, "INSERT INTO settings(key,value) VALUES(?,?)", cover.ExportPrefix+a.ID, "{}"); err != nil {
		t.Fatal(err)
	}
	if got, e := s.CatalogAsset(ctx, a.ID); e != nil || got.Role != "review" {
		t.Fatalf("corrupt marker %+v %v", got, e)
	}
	if complete, e := s.VisitCoverReferences(ctx, func(_ json.RawMessage) error { return nil }); complete || e != nil {
		t.Fatalf("corrupt scan complete=%v err=%v", complete, e)
	}
}
