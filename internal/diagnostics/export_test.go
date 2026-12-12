//go:build windows || linux

package diagnostics

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"syscall"
	"testing"
)

func mustExporter(t *testing.T, dir string) *Exporter {
	t.Helper()
	e, err := OpenExporter(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := e.Close(); err != nil {
			t.Error(err)
		}
	})
	return e
}
func mustBytes(t *testing.T, p string) []byte {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
func put(t *testing.T, p string, b []byte) {
	t.Helper()
	if err := os.WriteFile(p, b, 0600); err != nil {
		t.Fatal(err)
	}
}
func names(t *testing.T, p string) []string {
	t.Helper()
	entries, err := os.ReadDir(p)
	if err != nil {
		t.Fatal(err)
	}
	out := make([]string, 0, len(entries))
	for _, entry := range entries {
		out = append(out, entry.Name())
	}
	return out
}
func selected() Selection        { return Selection{Mask(Archive), MaxEvents, false} }
func nonce(n byte) [16]byte      { return [16]byte{n} }
func target(id [16]byte) string  { return "support-" + hex.EncodeToString(id[:]) + ".json" }
func partial(id [16]byte) string { return ".support-" + hex.EncodeToString(id[:]) + ".partial" }

func TestExportExplicitSelectionAndReopen(t *testing.T) {
	dir := privateDiagnosticsDir(t)
	e := mustExporter(t, dir)
	l := mustLog(t, Config{})
	c, err := NewCorrelation()
	if err != nil {
		t.Fatal(err)
	}
	record(t, l, Archive, Completed, c)
	record(t, l, Provider, Failed, c)
	if out, err := e.Export(context.Background(), l, Selection{}); err != ErrInvalid || out.Published {
		t.Fatal("implicit export accepted")
	}
	if len(names(t, dir)) != 0 {
		t.Fatal("invalid selection wrote files")
	}
	out, err := e.Export(context.Background(), l, selected())
	if err != nil || !out.Published || !regexp.MustCompile("^support-[a-f0-9]{32}\\.json$").MatchString(out.Name) {
		t.Fatalf("export=%+v err=%v", out, err)
	}
	raw := mustBytes(t, filepath.Join(dir, out.Name))
	if len(raw) != out.Bytes || len(raw) > MaxSnapshotBytes || !json.Valid(raw) {
		t.Fatal("invalid exported data")
	}
	if bytes.Contains(raw, []byte(dir)) || bytes.Contains(raw, []byte("provider")) {
		t.Fatal("unexpected unselected/path data")
	}
	var snapshot Snapshot
	if err = json.Unmarshal(raw, &snapshot); err != nil || len(snapshot.Events) != 1 || snapshot.Events[0].Operation != "archive" || snapshot.Events[0].Correlation != "" {
		t.Fatalf("snapshot=%+v err=%v", snapshot, err)
	}
	if len(names(t, dir)) != 1 {
		t.Fatal("stage not removed")
	}
	if err = e.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err = e.Export(context.Background(), l, selected()); err != ErrClosed {
		t.Fatal("closed exporter accepted write")
	}
	// Simulated prior-process partial and unrelated file. Reopen cannot
	// establish ownership, so neither may be removed, parsed, or exported.
	unknown := []byte("TEST-SECRET C:/PRIVATE/chat.txt https://private.invalid")
	put(t, filepath.Join(dir, partial(nonce(7))), unknown)
	put(t, filepath.Join(dir, "unrelated.txt"), unknown)
	e2 := mustExporter(t, dir)
	next, err := e2.Export(context.Background(), l, Selection{Mask(Archive), 1, true})
	if err != nil || !next.Published || next.Name == out.Name {
		t.Fatalf("reopen export=%+v err=%v", next, err)
	}
	if !bytes.Equal(mustBytes(t, filepath.Join(dir, out.Name)), raw) {
		t.Fatal("old output modified")
	}
	for _, n := range []string{partial(nonce(7)), "unrelated.txt"} {
		if !bytes.Equal(mustBytes(t, filepath.Join(dir, n)), unknown) {
			t.Fatal("unknown file modified")
		}
	}
	nextRaw := mustBytes(t, filepath.Join(dir, next.Name))
	if bytes.Contains(nextRaw, unknown) || bytes.Contains(nextRaw, []byte("TEST-SECRET")) {
		t.Fatal("unknown data exported")
	}
	if len(names(t, dir)) != 4 {
		t.Fatal("unexpected directory state")
	}
}

func TestExportCollisionPreservesFiles(t *testing.T) {
	dir := privateDiagnosticsDir(t)
	e := mustExporter(t, dir)
	l := mustLog(t, Config{})
	record(t, l, Archive, Completed, Correlation{})
	id := nonce(1)
	prior := []byte("unrelated existing output")
	put(t, filepath.Join(dir, target(id)), prior)
	if out, err := e.export(context.Background(), l, selected(), id); err != ErrCollision || out.Published {
		t.Fatalf("final collision: %+v %v", out, err)
	}
	id2 := nonce(2)
	put(t, filepath.Join(dir, partial(id2)), prior)
	if out, err := e.export(context.Background(), l, selected(), id2); err != ErrCollision || out.Published {
		t.Fatalf("stage collision: %+v %v", out, err)
	}
	for _, n := range []string{target(id), partial(id2)} {
		if !bytes.Equal(mustBytes(t, filepath.Join(dir, n)), prior) {
			t.Fatal("existing file modified")
		}
	}
	if len(names(t, dir)) != 2 {
		t.Fatal("collision wrote unexpected file")
	}
}

// Hooked context makes a cancellation or competing creation deterministic
// exactly at an internal boundary without sleeps or production test hooks.
type checkpointContext struct {
	context.Context
	check func() error
}

func (c checkpointContext) Err() error { return c.check() }

func TestPartialCancellationAndPublicationRace(t *testing.T) {
	dir := privateDiagnosticsDir(t)
	e := mustExporter(t, dir)
	l := mustLog(t, Config{})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if out, err := e.Export(ctx, l, selected()); !errors.Is(err, context.Canceled) || out.Published || len(names(t, dir)) != 0 {
		t.Fatalf("pre-cancel %+v %v", out, err)
	}
	// Cancel after exactly one bounded chunk has been written. The stage
	// must have existed with partial bytes and no final name.
	id := nonce(3)
	calls := 0
	seenPartial := false
	hook := checkpointContext{context.Background(), func() error {
		calls++
		if calls == 3 {
			st, err := os.Stat(filepath.Join(dir, partial(id)))
			seenPartial = err == nil && st.Size() == 32<<10
			return context.Canceled
		}
		return nil
	}}
	out, err := publishSnapshot(hook, e.root, bytes.Repeat([]byte("x"), 70<<10), id)
	if !errors.Is(err, context.Canceled) || out.Published || !seenPartial || len(names(t, dir)) != 0 {
		t.Fatalf("partial cancel %+v %v seen=%t", out, err, seenPartial)
	}
	// Cancellation after full write/sync, immediately before publish.
	id = nonce(4)
	calls = 0
	hook.check = func() error {
		calls++
		if calls == 3 {
			return context.DeadlineExceeded
		}
		return nil
	}
	out, err = publishSnapshot(hook, e.root, []byte("{}\n"), id)
	if !errors.Is(err, context.DeadlineExceeded) || out.Published || len(names(t, dir)) != 0 {
		t.Fatalf("pre-publication cancel %+v %v", out, err)
	}
	// Simulate a name collision after preflight and stage sync. The actual
	// atomic link must still refuse replacement.
	id = nonce(5)
	calls = 0
	prior := []byte("competing output")
	hook.check = func() error {
		calls++
		if calls == 3 {
			put(t, filepath.Join(dir, target(id)), prior)
		}
		return nil
	}
	out, err = publishSnapshot(hook, e.root, []byte("{}\n"), id)
	if !errors.Is(err, ErrCollision) || out.Published || !bytes.Equal(mustBytes(t, filepath.Join(dir, target(id))), prior) || len(names(t, dir)) != 1 {
		t.Fatalf("publication collision %+v %v", out, err)
	}
}

func TestAmbiguousCleanupPreservesReplacement(t *testing.T) {
	dir := privateDiagnosticsDir(t)
	e := mustExporter(t, dir)
	n := partial(nonce(6))
	put(t, filepath.Join(dir, n), []byte("owned"))
	st, err := e.root.Lstat(n)
	if err != nil {
		t.Fatal(err)
	}
	if err = e.root.Rename(n, "moved-owned"); err != nil {
		t.Fatal(err)
	}
	put(t, filepath.Join(dir, n), []byte("unknown replacement"))
	if err = removeOwned(e.root, n, st); err != ErrCleanup {
		t.Fatalf("unsafe cleanup: %v", err)
	}
	if string(mustBytes(t, filepath.Join(dir, n))) != "unknown replacement" || string(mustBytes(t, filepath.Join(dir, "moved-owned"))) != "owned" {
		t.Fatal("ambiguous files modified")
	}
}

func TestDiskQuotaAndUnknownEntries(t *testing.T) {
	l := mustLog(t, Config{})
	record(t, l, Archive, Started, Correlation{})
	t.Run("count", func(t *testing.T) {
		dir := privateDiagnosticsDir(t)
		e := mustExporter(t, dir)
		for i := 0; i < MaxDirectoryFiles-1; i++ {
			put(t, filepath.Join(dir, fmt.Sprintf("unknown-%02d", i)), nil)
		}
		if out, err := e.Export(context.Background(), l, selected()); err != ErrQuota || out.Published {
			t.Fatalf("count quota %+v %v", out, err)
		}
		if len(names(t, dir)) != MaxDirectoryFiles-1 {
			t.Fatal("unknown entries deleted")
		}
	})
	t.Run("bytes", func(t *testing.T) {
		dir := privateDiagnosticsDir(t)
		e := mustExporter(t, dir)
		p := filepath.Join(dir, "unknown-large")
		put(t, p, nil)
		if err := os.Truncate(p, MaxDirectoryBytes-1); err != nil {
			t.Fatal(err)
		}
		if out, err := e.Export(context.Background(), l, selected()); err != ErrQuota || out.Published {
			t.Fatalf("byte quota %+v %v", out, err)
		}
		st, err := os.Stat(p)
		if err != nil || st.Size() != MaxDirectoryBytes-1 {
			t.Fatal("unknown file altered")
		}
	})
	t.Run("directory", func(t *testing.T) {
		dir := privateDiagnosticsDir(t)
		e := mustExporter(t, dir)
		p := filepath.Join(dir, "unknown-folder")
		if err := os.Mkdir(p, 0700); err != nil {
			t.Fatal(err)
		}
		put(t, filepath.Join(p, "preserve"), []byte("secret"))
		if out, err := e.Export(context.Background(), l, selected()); err != ErrQuota || out.Published {
			t.Fatalf("unknown directory %+v %v", out, err)
		}
		if string(mustBytes(t, filepath.Join(p, "preserve"))) != "secret" {
			t.Fatal("unknown folder modified")
		}
	})
}

func TestPathAndErrorsNeverExposeInputs(t *testing.T) {
	dir := privateDiagnosticsDir(t)
	for _, p := range []string{
		"", "relative-secret", dir + string(os.PathSeparator) + "bad\x00private", dir + string(os.PathSeparator) + "bad\nprivate",
		dir + string(os.PathSeparator) + "bad\u202eprivate", dir + string(os.PathSeparator) + string([]byte{0xff}), dir + string(os.PathSeparator) + strings.Repeat("x", 4097),
		filepath.Join(dir, ".legacy-local", "private"),
		dir + string(os.PathSeparator) + ".." + string(os.PathSeparator) + "private",
	} {
		if e, err := OpenExporter(p); e != nil || err != ErrInvalid {
			t.Fatalf("invalid path accepted: %v", err)
		}
	}
	missing := filepath.Join(dir, "PRIVATE-SECRET")
	if e, err := OpenExporter(missing); e != nil || err != ErrUnavailable || strings.Contains(err.Error(), "PRIVATE-SECRET") {
		t.Fatalf("path error: %v", err)
	}
	// Cancellation error from an unusual caller context must not leak text.
	e := mustExporter(t, dir)
	ctx := checkpointContext{context.Background(), func() error { return errors.New("PRIVATE-SECRET https://private.invalid") }}
	if _, err := e.Export(ctx, mustLog(t, Config{}), selected()); err != context.Canceled {
		t.Fatalf("unsanitized cancellation: %v", err)
	}
}

func TestSymlinkAncestorRefused(t *testing.T) {
	dir := privateDiagnosticsDir(t)
	dest := filepath.Join(dir, "real")
	if err := os.MkdirAll(filepath.Join(dest, "child"), 0700); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(dir, "alias")
	if err := os.Symlink(dest, alias); err != nil {
		if runtime.GOOS == "windows" && errors.Is(err, syscall.Errno(1314)) {
			t.Skip("Windows synthetic symlink privilege unavailable (1314)")
		}
		t.Fatal("unexpected synthetic symlink creation failure")
	}
	if e, err := OpenExporter(filepath.Join(alias, "child")); e != nil || err != ErrUnavailable {
		t.Fatalf("symlink accepted: %v", err)
	}
	if len(names(t, filepath.Join(dest, "child"))) != 0 {
		t.Fatal("symlink target modified")
	}
}
