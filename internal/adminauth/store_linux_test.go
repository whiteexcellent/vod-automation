//go:build linux

package adminauth

import (
	"context"
	"os"
	"testing"
)

func openNativeTestStore(ctx context.Context, c StoreConfig) (*VerifierStore, error) {
	return OpenStore(ctx, c)
}

func privateTestDir(t *testing.T, path string) {
	t.Helper()
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
}
