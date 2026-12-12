package core

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/chat"
	"github.com/whiteexcellent/vod-automation/internal/chatrender"
)

func freezeFixture(t *testing.T, root string) (*chat.Store, ChatLayerRequest, []chatrender.Window) {
	t.Helper()
	ctx := context.Background()
	store, err := chat.Open(ctx, filepath.Join(root, "chat.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i, ms := range []int64{100, 450, 850, 1100, 1450, 1850, 2150, 2700} {
		m := chat.Message{Channel: "fixture", ID: fmtFreezeID(i), Username: "viewer", Content: "frozen " + fmtFreezeID(i), Timestamp: start.Add(time.Duration(ms) * time.Millisecond), Source: "imported"}
		if i == 0 {
			m.Source = "official_webhook"
			m.EventID = "signed-delivery"
		}
		m.Badges = json.RawMessage(`[{"type":"moderator"}]`)
		m.Emotes = json.RawMessage(`[{"emote_id":"123"}]`)
		if _, err = store.Append(ctx, m); err != nil {
			t.Fatal(err)
		}
	}
	tt := chatrender.DefaultTemplate(320, 180)
	tt.Width, tt.Height, tt.FontSize, tt.MaxLines = 280, 70, 16, 2
	tt.MessageDurationMS = 1300
	tt.FadeMS = 300
	tt.TimestampOffsetMS = 100
	req := ChatLayerRequest{Channel: "fixture", Mapping: chatrender.TimelineMapping{ArchiveStart: start, ArchiveEnd: start.Add(3 * time.Second), TimelineStartMS: 0, TimelineDurationMS: 3000}, Template: tt, Filter: chat.Filter{Username: "viewer"}}
	windows := []chatrender.Window{{StartMS: 0, EndMS: 1000}, {StartMS: 1000, EndMS: 2000}, {StartMS: 2000, EndMS: 3000}}
	return store, req, windows
}

func fmtFreezeID(i int) string {
	const digits = "0123456789"
	return string([]byte{digits[(i/10)%10], digits[i%10]})
}

func TestP0FrozenChatRenderManifestRestoreAndArchiveDrift(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	dir := filepath.Join(root, "scratch")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	store, req, windows := freezeFixture(t, root)
	defer store.Close()
	prepared, err := PrepareChatRenderWindows(ctx, store, dir, req, windows, 30, 8<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer prepared.Cleanup()
	m := prepared.Manifest
	if m.Version != ChatRenderManifestVersion || m.FPS != 30 || m.Channel != "fixture" || m.TotalBytes != preparedBytes(prepared) ||
		m.Coverage.Complete || m.Coverage.ObservedCount != 8 || m.Coverage.OfficialCount != 1 || m.Coverage.ImportedCount != 7 ||
		len(m.Sections) != 3 || len(prepared.Sections) != 3 || !chatSHA256Pattern.MatchString(m.SnapshotSHA256) || m.ArchiveFingerprint.MessageCount != 8 {
		t.Fatalf("invalid frozen manifest %+v", m)
	}
	for i, section := range prepared.Sections {
		if section.Identity != m.Sections[i] || section.Identity.Index != i || section.Identity.Window != windows[i] {
			t.Fatalf("section identity mismatch %d %+v %+v", i, section.Identity, m.Sections[i])
		}
		if err = VerifyFrozenChatRenderSection(section.Path, section.Identity); err != nil {
			t.Fatalf("verify section %d: %v", i, err)
		}
		raw, e := os.ReadFile(section.Path)
		if e != nil {
			t.Fatal(e)
		}
		sum := sha256.Sum256(raw)
		if int64(len(raw)) != section.Identity.Bytes || hex.EncodeToString(sum[:]) != section.Identity.SHA256 {
			t.Fatalf("section hash mismatch %d", i)
		}
	}
	if err = VerifyChatRenderManifest(ctx, store, req, m); err != nil {
		t.Fatalf("verify source snapshot %v", err)
	}
	persistedRaw, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	var persisted ChatRenderManifest
	if err = json.Unmarshal(persistedRaw, &persisted); err != nil {
		t.Fatal(err)
	}
	restored, err := RestoreChatRenderWindows(ctx, store, dir, req, persisted, 8<<20)
	if err != nil {
		t.Fatalf("restore same snapshot %v", err)
	}
	defer restored.Cleanup()
	if !sameChatRenderManifest(restored.Manifest, m) || restored.Manifest.SnapshotSHA256 != m.SnapshotSHA256 {
		t.Fatalf("restore changed identity %s %s", restored.Manifest.SnapshotSHA256, m.SnapshotSHA256)
	}
	for i, section := range restored.Sections {
		if section.Identity != m.Sections[i] {
			t.Fatalf("restored section %d changed %+v", i, section.Identity)
		}
		if err = VerifyFrozenChatRenderSection(section.Path, section.Identity); err != nil {
			t.Fatal(err)
		}
	}
	// A corrupted staged file is rejected independently of archive revision.
	corrupt := restored.Sections[1].Path
	if err = os.WriteFile(corrupt, []byte("changed ASS"), 0600); err != nil {
		t.Fatal(err)
	}
	if err = VerifyFrozenChatRenderSection(corrupt, restored.Sections[1].Identity); !errors.Is(err, ErrFrozenChatSection) {
		t.Fatalf("corrupted frozen bytes accepted %v", err)
	}
	// New chat arrives after the section set was frozen. A restart cannot
	// render remaining sections from a different archive revision.
	start := req.Mapping.ArchiveStart
	_, err = store.Append(ctx, chat.Message{Channel: "fixture", ID: "new-message", Username: "viewer", Content: "late arrival", Timestamp: start.Add(2800 * time.Millisecond), Source: "imported"})
	if err != nil {
		t.Fatal(err)
	}
	if err = VerifyChatRenderManifest(ctx, store, req, m); !errors.Is(err, ErrChatSnapshotChanged) {
		t.Fatalf("changed archive not detected %v", err)
	}
	if _, err = RestoreChatRenderWindows(ctx, store, dir, req, m, 8<<20); !errors.Is(err, ErrChatSnapshotChanged) {
		t.Fatalf("resume mixed archive revisions %v", err)
	}
	files, err := os.ReadDir(dir)
	if err != nil || len(files) != 6 {
		t.Fatalf("failed restore left partial files: %d %v", len(files), err)
	}
	changedReq := req
	changedReq.Template.FontSize++
	if _, err = RestoreChatRenderWindows(ctx, store, dir, changedReq, m, 8<<20); !errors.Is(err, ErrChatSnapshotChanged) {
		t.Fatalf("changed render spec accepted %v", err)
	}
}

func preparedBytes(p PreparedChatRenderWindows) int64 {
	var n int64
	for _, s := range p.Sections {
		n += s.Identity.Bytes
	}
	return n
}

func TestP0FrozenChatRenderBoundedAggregateAndAtomicCleanup(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	dir := filepath.Join(root, "scratch")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	store, req, windows := freezeFixture(t, root)
	defer store.Close()
	first, err := PrepareChatRenderWindows(ctx, store, dir, req, windows, 30, 8<<20)
	if err != nil {
		t.Fatal(err)
	}
	firstBytes := first.Sections[0].Identity.Bytes
	first.Cleanup()
	if _, err = PrepareChatRenderWindows(ctx, store, dir, req, windows, 30, firstBytes+1); !errors.Is(err, ErrChatLayerLimit) {
		t.Fatalf("aggregate budget not enforced %v", err)
	}
	files, err := os.ReadDir(dir)
	if err != nil || len(files) != 0 {
		t.Fatalf("aggregate failure left files %v %v", files, err)
	}
	bad := append([]chatrender.Window(nil), windows...)
	bad[1].StartMS++
	if _, err = PrepareChatRenderWindows(ctx, store, dir, req, bad, 30, 8<<20); !errors.Is(err, chatrender.ErrInvalid) {
		t.Fatalf("unaligned section accepted %v", err)
	}
	files, err = os.ReadDir(dir)
	if err != nil || len(files) != 0 {
		t.Fatalf("invalid range created files %v %v", files, err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err = PrepareChatRenderWindows(canceled, store, dir, req, windows, 30, 8<<20); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled preparation %v", err)
	}
	files, err = os.ReadDir(dir)
	if err != nil || len(files) != 0 {
		t.Fatalf("canceled preparation left files %v %v", files, err)
	}
}

func TestP0FrozenChatSectionsRenderExactFFmpegTimeline(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("FFmpeg unavailable")
	}
	filters, err := exec.CommandContext(ctx, ffmpeg, "-hide_banner", "-filters").CombinedOutput()
	if err != nil {
		t.Fatalf("FFmpeg probe %v %s", err, filters)
	}
	if !strings.Contains(string(filters), " ass ") {
		t.Skip("libass unavailable")
	}
	root := t.TempDir()
	dir := filepath.Join(root, "scratch")
	if err = os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	store, req, windows := freezeFixture(t, root)
	defer store.Close()
	prepared, err := PrepareChatRenderWindows(ctx, store, dir, req, windows, 30, 8<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer prepared.Cleanup()
	full := new(bytes.Buffer)
	if err = store.WithArchiveSnapshot(ctx, func(reader chat.ArchiveReader) error {
		_, e := chatrender.RenderMapped(ctx, full, reader, req.Channel, req.Mapping, req.Template, req.Filter)
		return e
	}); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(dir, "full.ass"), full.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	render := func(name string, seconds string) []byte {
		t.Helper()
		cmd := exec.CommandContext(ctx, ffmpeg, "-hide_banner", "-loglevel", "error", "-f", "lavfi", "-i", "color=c=black:s=320x180:r=30:d="+seconds, "-vf", "ass="+name, "-threads", "1", "-pix_fmt", "rgb24", "-f", "rawvideo", "-")
		cmd.Dir = dir
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		raw, e := cmd.Output()
		if e != nil {
			t.Fatalf("FFmpeg %v %s", e, stderr.String())
		}
		return raw
	}
	want := render("full.ass", "3")
	const frame = 320 * 180 * 3
	if len(want) != 90*frame {
		t.Fatalf("full frames %d", len(want)/frame)
	}
	for i, section := range prepared.Sections {
		if err = VerifyFrozenChatRenderSection(section.Path, section.Identity); err != nil {
			t.Fatal(err)
		}
		got := render(section.Filename, "1")
		if len(got) != 30*frame {
			t.Fatalf("section %d frames %d", i, len(got)/frame)
		}
		expected := want[i*30*frame : (i+1)*30*frame]
		for j, v := range got {
			d := int(v) - int(expected[j])
			if d < 0 {
				d = -d
			}
			if d > 3 {
				t.Fatalf("frozen section %d differs from full timeline at frame %d by %d", i, j/frame, d)
			}
		}
	}
}
