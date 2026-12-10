package instance

import (
	"errors"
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
