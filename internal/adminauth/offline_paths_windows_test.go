//go:build windows

package adminauth

import (
	"context"
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/whiteexcellent/vod-automation/internal/instance"
	"golang.org/x/sys/windows"
)

// Opt-in to a new, private NTFS fixture outside the user profile. A
// writable ancestor of TEMP must never be whitelisted for this test.
func TestWindowsProtectedInstallation(t *testing.T) {
	if os.Getenv("VOD_TEST_PRIVATE_NTFS") != "1" {
		t.Skip("opt-in private NTFS integration")
	}
	root := filepath.Join(filepath.VolumeName(os.TempDir())+string(os.PathSeparator), "vod-test-"+rand.Text())
	privateTestDir(t, root)
	t.Cleanup(func() {
		if err := os.RemoveAll(root); err != nil {
			t.Error(err)
		}
	})
	c := StoreConfig{Root: filepath.Join(root, "auth"), DataDir: filepath.Join(root, "data"), DataID: strings.Repeat("a", 32)}
	privateTestDir(t, c.Root)
	privateTestDir(t, c.DataDir)
	if guard, err := OpenOfflinePaths(c); guard != nil || !errors.Is(err, ErrStoreUnsafe) {
		t.Fatalf("missing files: %v", err)
	}
	if entries, err := os.ReadDir(c.DataDir); err != nil || len(entries) != 0 {
		t.Fatal("guard created state")
	}
	sid, err := currentSID()
	if err != nil {
		t.Fatal(err)
	}
	sa, err := privateWindowsSA(sid)
	if err != nil {
		t.Fatal(err)
	}
	db := filepath.Join(c.DataDir, "studio.sqlite")
	for _, name := range []string{db, filepath.Join(c.DataDir, "core.lock")} {
		f, err := winOpen(name, windows.GENERIC_READ|windows.GENERIC_WRITE, 0, windows.CREATE_NEW, windows.FILE_ATTRIBUTE_NORMAL, &sa)
		if err != nil {
			t.Fatal(err)
		}
		if err = f.Close(); err != nil {
			t.Fatal(err)
		}
	}
	guard, err := OpenOfflinePaths(c)
	if err != nil {
		t.Fatal(err)
	}
	defer guard.Close()
	lock, err := instance.Acquire(c.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err = guard.Check(); err != nil {
		t.Fatal(err)
	}
	if f, err := os.OpenFile(db, os.O_WRONLY, 0); err == nil {
		f.Close()
		t.Fatal("guard admitted DB writer")
	}
	if err = os.Rename(db, db+".moved"); err == nil {
		t.Fatal("guard admitted DB rename")
	}
	ctx := context.Background()
	open := func() *VerifierStore {
		b, id, err := openWindowsVerifierCandidate(c)
		if err != nil {
			t.Fatal(err)
		}
		s, err := bindVerifierStore(ctx, c, b, id)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Close() })
		return s
	}
	s := open()
	old, secret, err := s.EnrollExclusive(ctx)
	if err != nil || !old.MatchesSecret(secret) {
		t.Fatalf("enroll: %v", err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s = open()
	if got, err := s.Load(ctx); err != nil || got != old {
		t.Fatalf("load: %v", err)
	}
	next, replacement, err := s.RotateCAS(ctx, old)
	if err != nil || !next.MatchesSecret(replacement) || next.MatchesSecret(secret) {
		t.Fatalf("rotate: %v", err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s = open()
	if got, err := s.Load(ctx); err != nil || got != next {
		t.Fatalf("reload: %v", err)
	}
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		if err = os.WriteFile(db+suffix, nil, 0600); err != nil {
			t.Fatal(err)
		}
		assertErr(t, guard.Check(), ErrStoreReview)
		if err = os.Remove(db + suffix); err != nil {
			t.Fatal(err)
		}
	}
	if err = guard.Close(); err != nil {
		t.Fatal(err)
	}
	assertErr(t, guard.Check(), ErrStoreUnsafe)
}
