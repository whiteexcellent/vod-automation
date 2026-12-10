//go:build !linux

package securestore

import (
	"context"
	"errors"
	"testing"
)

func TestUnsupportedPlatformFailsClosed(t *testing.T) {
	if _, err := Open(Config{}); !errors.Is(err, ErrUnsupported) {
		t.Fatal(err)
	}
	if err := GenerateKeyFile("unused"); !errors.Is(err, ErrUnsupported) {
		t.Fatal(err)
	}
	var store Store
	if _, err := store.Load(context.Background()); !errors.Is(err, ErrUnsupported) {
		t.Fatal(err)
	}
	if err := store.Save(context.Background(), []byte("synthetic")); !errors.Is(err, ErrUnsupported) {
		t.Fatal(err)
	}
	if err := store.Delete(context.Background()); !errors.Is(err, ErrUnsupported) {
		t.Fatal(err)
	}
}
