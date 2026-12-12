package backupkey

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/whiteexcellent/vod-automation/internal/backupschedule"
)

// Deterministic synthetic material; not a production key or provisioning.
func fixtureKey() []byte {
	return []byte("synthetic-key-not-for-prod-00000")
}

func fixtureBinding(t *testing.T) Binding {
	t.Helper()
	root := t.TempDir()
	b := Binding{InstallationID: "fixture-installation", DataID: strings.Repeat("a", 32),
		Directory: filepath.Join(root, "key"), Journal: filepath.Join(root, "journal"),
		Source: filepath.Join(root, "source"), Destination: filepath.Join(root, "archives"), Mode: backupschedule.Catalog}
	var err error
	b.KeyRef, err = Reference(b.InstallationID, b.DataID, fixtureKey())
	if err != nil || b.Validate() != nil {
		t.Fatal("invalid synthetic binding", err)
	}
	return b
}

func TestBackupKeyCommitmentAndIndependentPaths(t *testing.T) {
	b := fixtureBinding(t)
	if !MatchesReference(b.InstallationID, b.DataID, b.KeyRef, fixtureKey()) ||
		strings.Contains(b.KeyRef, string(fixtureKey())) {
		t.Fatal("invalid key reference")
	}
	if _, err := Reference(b.InstallationID, strings.Repeat("0", 32), fixtureKey()); !errors.Is(err, ErrBinding) {
		t.Fatal("zero data identity accepted")
	}
	wrong := bytes.Repeat([]byte{0x42}, 32)
	if MatchesReference(b.InstallationID, b.DataID, b.KeyRef, wrong) ||
		MatchesReference("other-installation", b.DataID, b.KeyRef, fixtureKey()) ||
		MatchesReference(b.InstallationID, strings.Repeat("b", 32), b.KeyRef, fixtureKey()) ||
		MatchesReference(b.InstallationID, b.DataID, "bk1-invalid", fixtureKey()) {
		t.Fatal("commitment accepted different key or identity")
	}
	for _, dir := range []string{b.Source, filepath.Join(b.Source, "key"), b.Journal, b.Destination, filepath.Dir(b.Directory)} {
		bad := b
		bad.Directory = dir
		if bad.Validate() == nil {
			t.Fatal("overlapping store accepted")
		}
	}
}

func TestBackupKeyUnsupportedFailsClosed(t *testing.T) {
	if Supported() {
		return // Windows native lifecycle is exercised separately.
	}
	b := fixtureBinding(t)
	if err := Provision(context.Background(), b, fixtureKey()); !errors.Is(err, ErrUnsupported) {
		t.Fatal(err)
	}
	if key, err := Load(context.Background(), b); key != nil || !errors.Is(err, ErrUnsupported) {
		t.Fatal("unsupported provider returned a key", err)
	}
	if _, err := os.Lstat(b.Directory); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("unsupported provider created a store", err)
	}
}
