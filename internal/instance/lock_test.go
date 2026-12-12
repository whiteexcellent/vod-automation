package instance

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestExclusiveAndRelease(t *testing.T) {
	dir := t.TempDir()
	a, e := Acquire(dir)
	if e != nil {
		t.Fatal(e)
	}
	b, e := Acquire(dir)
	if b != nil {
		b.Close()
		t.Fatal("second core acquired same directory")
	}
	if !errors.Is(e, ErrLocked) {
		t.Fatalf("second lock: %v", e)
	}
	if e = a.Close(); e != nil {
		t.Fatal(e)
	}
	b, e = Acquire(dir)
	if e != nil {
		t.Fatal(e)
	}
	b.Close()
}

func TestRejectHardlinkWithoutTouchingTarget(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "unrelated")
	if err := os.WriteFile(target, []byte("retain me"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(target, filepath.Join(dir, "core.lock")); err != nil {
		t.Skipf("hardlinks not supported: %v", err)
	}
	if l, err := Acquire(dir); err == nil {
		l.Close()
		t.Fatal("accepted a hardlink as the lock")
	}
	if content, err := os.ReadFile(target); err != nil || string(content) != "retain me" {
		t.Fatalf("unrelated file changed: %q %v", content, err)
	}
}

func TestRejectNonRegularLock(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "core.lock"), 0700); err != nil {
		t.Fatal(err)
	}
	if l, err := Acquire(dir); err == nil {
		l.Close()
		t.Fatal("accepted directory as lock")
	}
}

func TestRetainExistingLockBytes(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "core.lock")
	if err := os.WriteFile(p, []byte("sentinel"), 0600); err != nil {
		t.Fatal(err)
	}
	l, err := Acquire(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(p); err != nil || string(data) != "sentinel" {
		t.Fatalf("lock unexpectedly changed: %q %v", data, err)
	}
}
