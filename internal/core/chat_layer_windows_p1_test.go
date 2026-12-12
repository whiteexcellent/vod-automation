package core

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/chat"
	"github.com/whiteexcellent/vod-automation/internal/chatrender"
)

func TestP1PreparedChatWindowsBudgetPreviewAndCleanup(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	root := t.TempDir()
	s, err := chat.Open(ctx, filepath.Join(root, "chat.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	dir := filepath.Join(root, "scratch")
	if err = os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, m := range []chat.Message{
		{Channel: "fixture", ID: "a", Username: "viewer", Content: "carry across cut", Timestamp: start.Add(500 * time.Millisecond), Source: "official_webhook", EventID: "event-a"},
		{Channel: "fixture", ID: "b", Username: "viewer", Content: "next", Timestamp: start.Add(1400 * time.Millisecond), Source: "imported"},
		{Channel: "fixture", ID: "c", Username: "other", Content: "excluded", Timestamp: start.Add(1800 * time.Millisecond), Source: "imported"},
	} {
		if _, err = s.Append(ctx, m); err != nil {
			t.Fatal(err)
		}
	}
	tt := chatrender.DefaultTemplate(320, 180)
	tt.MessageDurationMS = 1500
	tt.FadeMS = 300
	req := ChatLayerRequest{Channel: "fixture", Mapping: chatrender.TimelineMapping{ArchiveStart: start, ArchiveEnd: start.Add(3 * time.Second), TimelineStartMS: 0, TimelineDurationMS: 3000}, Template: tt, Filter: chat.Filter{Username: "viewer"}}
	windows := []chatrender.Window{{StartMS: 0, EndMS: 1000}, {StartMS: 1000, EndMS: 2000}, {StartMS: 2000, EndMS: 3000}}
	out, err := PrepareChatWindows(ctx, s, dir, req, windows, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Windows) != 3 || out.Coverage.Complete || out.Coverage.ObservedCount != 3 || out.Coverage.OfficialCount != 1 || out.Coverage.ImportedCount != 2 || out.Windows[1].Stats.CarriedFragments != 1 {
		t.Fatalf("prepared %+v", out)
	}
	var size int64
	for i, w := range out.Windows {
		if w.Window != windows[i] || filepath.Dir(w.Path) != dir || filepath.Base(w.Path) != w.Filename {
			t.Fatalf("wrong window %d %+v", i, w)
		}
		b, e := os.ReadFile(w.Path)
		if e != nil || int64(len(b)) != w.Bytes || bytes.Contains(b, []byte("excluded")) {
			t.Fatalf("window content %v %s", e, b)
		}
		size += w.Bytes
	}
	if size != out.Bytes {
		t.Fatalf("byte budget mismatch %d %d", size, out.Bytes)
	}
	preview, err := PrepareChatWindowPreview(ctx, s, dir, req, windows[1], 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if len(preview.Windows) != 1 || preview.Windows[0].Window != windows[1] || preview.Coverage.Complete {
		t.Fatalf("bad preview %+v", preview)
	}
	a, err := os.ReadFile(out.Windows[1].Path)
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(preview.Windows[0].Path)
	if err != nil || !bytes.Equal(a, b) {
		t.Fatalf("independent preview did not replay exact prefix %v\n%s\n%s", err, a, b)
	}
	preview.Cleanup()
	firstBytes := out.Windows[0].Bytes
	out.Cleanup()
	// Let the first file finish and force the second file over budget.
	if _, err = PrepareChatWindows(ctx, s, dir, req, windows, firstBytes+1); !errors.Is(err, ErrChatLayerLimit) {
		t.Fatalf("expected total limit %v", err)
	}
	files, err := os.ReadDir(dir)
	if err != nil || len(files) != 0 {
		t.Fatalf("partial staged files survived %v %v", files, err)
	}
	if _, err = PrepareChatWindows(ctx, s, dir, req, windows[1:], 1<<20); !errors.Is(err, chatrender.ErrInvalid) {
		t.Fatalf("noncontiguous full render accepted %v", err)
	}
	canceled, stop := context.WithCancel(ctx)
	stop()
	if _, err = PrepareChatWindowPreview(canceled, s, dir, req, windows[1], 1<<20); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled preview %v", err)
	}
	files, err = os.ReadDir(dir)
	if err != nil || len(files) != 0 {
		t.Fatalf("canceled staging left files %v %v", files, err)
	}
}
