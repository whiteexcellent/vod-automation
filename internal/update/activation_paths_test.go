package update

import (
	"path/filepath"
	"testing"
)

func TestActivationRejectsProtectedRoots(t *testing.T) {
	base := t.TempDir()
	for _, name := range []string{".legacy-local", "alias.", "alias ", "data:stream", "query?"} {
		if disjointActivationPaths([]string{filepath.Join(base, name, "target")}) {
			t.Errorf("accepted %q", name)
		}
	}
}
