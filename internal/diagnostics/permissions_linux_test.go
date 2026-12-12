//go:build linux

package diagnostics

import (
	"errors"
	"os"
	"testing"
)

func TestExporterDirectoryMustBePrivate(t *testing.T) {
	dir := privateDiagnosticsDir(t)
	for _, mode := range []os.FileMode{0755, 0710, 0704} {
		if err := os.Chmod(dir, mode); err != nil {
			t.Fatal(err)
		}
		e, err := OpenExporter(dir)
		if e != nil {
			_ = e.Close()
			t.Fatalf("accepted %o", mode)
		}
		if !errors.Is(err, ErrUnavailable) {
			t.Fatalf("mode %o: %v", mode, err)
		}
	}
}
