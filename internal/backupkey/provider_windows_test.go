//go:build windows

package backupkey

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/whiteexcellent/vod-automation/internal/backupschedule"
)

func TestBackupKeyWindowsNativeNoReplaceBindingLoss(t *testing.T) {
	ctx := context.Background()
	b := fixtureBinding(t)
	key := fixtureKey()
	defer clear(key)
	if !Supported() {
		t.Fatal("Windows DPAPI capability unavailable")
	}
	if err := Provision(ctx, b, key); err != nil {
		t.Fatal(err)
	}
	loaded, err := Load(ctx, b)
	defer clear(loaded)
	if err != nil || !bytes.Equal(loaded, key) {
		t.Fatal("native round trip failed", err)
	}
	path := filepath.Join(b.Directory, "backup-key.dpapi")
	raw, err := os.ReadFile(path)
	if err != nil || bytes.Contains(raw, key) {
		t.Fatal("protected record invalid or key leaked", err)
	}
	if err = Provision(ctx, b, key); !errors.Is(err, backupschedule.ErrJournalExists) {
		t.Fatal("existing store was adopted", err)
	}
	if after, err := os.ReadFile(path); err != nil || !bytes.Equal(raw, after) {
		t.Fatal("existing record changed", err)
	}
	wrong := b
	wrong.InstallationID = "other-installation"
	if got, err := Load(ctx, wrong); got != nil || !errors.Is(err, ErrUnavailable) {
		t.Fatal("foreign installation read succeeded", err)
	}
	wrong = b
	wrong.Mode = backupschedule.Full
	if got, err := Load(ctx, wrong); got != nil || !errors.Is(err, ErrUnavailable) {
		t.Fatal("foreign mode read succeeded", err)
	}
	copyBinding := b
	copyBinding.Directory = filepath.Join(filepath.Dir(b.Directory), "copied")
	// Copy only the synthetic ciphertext into a separately private scratch
	// record. Native entropy must prevent a different location adopting it.
	if err = backupschedule.CreateProtectedKeyRecord(ctx, copyBinding.Directory, b.Journal, b.Source, b.Destination, raw); err != nil {
		t.Fatal(err)
	}
	if got, err := Load(ctx, copyBinding); got != nil || !errors.Is(err, ErrUnavailable) {
		t.Fatal("copied protected record was accepted", err)
	}
	if err = os.Remove(path); err != nil { // isolated synthetic record only
		t.Fatal(err)
	}
	if got, err := Load(ctx, b); got != nil || !errors.Is(err, ErrUnavailable) {
		t.Fatal("lost key record produced a key", err)
	}
	if err = Provision(ctx, b, key); !errors.Is(err, backupschedule.ErrJournalExists) {
		t.Fatal("missing record silently reinitialized existing directory", err)
	}
	recovery := b
	recovery.Directory = filepath.Join(filepath.Dir(b.Directory), "explicit-recovery")
	if err = Provision(ctx, recovery, bytes.Repeat([]byte{0x42}, 32)); !errors.Is(err, ErrBinding) {
		t.Fatal("different key accepted for same committed reference", err)
	}
	if _, err = os.Stat(recovery.Directory); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("mismatched provisioning created a directory", err)
	}
	if err = Provision(ctx, recovery, key); err != nil {
		t.Fatal("explicit recovery of same key failed", err)
	}
	recovered, err := Load(ctx, recovery)
	defer clear(recovered)
	if err != nil || !bytes.Equal(recovered, key) {
		t.Fatal("wrong recovered key", err)
	}
}
