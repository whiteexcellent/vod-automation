//go:build linux

package securestore

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"golang.org/x/sys/unix"
)

func fixture(t *testing.T) Config {
	t.Helper()
	base := t.TempDir()
	keyDir := filepath.Join(base, "keys")
	dataDir := filepath.Join(base, "records")
	for _, dir := range []string{keyDir, dataDir} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	return Config{KeyFile: filepath.Join(keyDir, "master.key"), File: filepath.Join(dataDir, "secret.bin"), Account: "synthetic/account-1"}
}

func provision(t *testing.T, cfg Config) *Store {
	t.Helper()
	if err := GenerateKeyFile(cfg.KeyFile); err != nil {
		t.Fatal(err)
	}
	s, err := Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestMissingKeyIsNotImplicitlyCreated(t *testing.T) {
	cfg := fixture(t)
	if _, err := Open(cfg); !errors.Is(err, ErrKeyUnavailable) {
		t.Fatalf("missing key: %v", err)
	}
	if _, err := os.Lstat(cfg.KeyFile); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("key was implicitly created")
	}
	if _, err := os.Lstat(cfg.File); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("record was implicitly created")
	}
}

func TestLinuxStoreRoundTripAndReplacement(t *testing.T) {
	ctx := context.Background()
	cfg := fixture(t)
	s := provision(t, cfg)
	if _, err := s.Load(ctx); !errors.Is(err, ErrNoProtectedData) {
		t.Fatalf("missing data: %v", err)
	}
	key := readFile(t, cfg.KeyFile)
	defer clear(key)
	if len(key) != keySize {
		t.Fatal("invalid key length")
	}
	if info, err := os.Stat(cfg.KeyFile); err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("key mode not 0600")
	}
	if err := GenerateKeyFile(cfg.KeyFile); !errors.Is(err, ErrAlreadyExists) {
		t.Fatalf("existing key: %v", err)
	}
	if got := readFile(t, cfg.KeyFile); !bytes.Equal(key, got) {
		t.Fatal("existing key replaced")
	} else {
		clear(got)
	}
	first := []byte("synthetic-secret-for-storage-test")
	if err := s.Save(ctx, first); err != nil {
		t.Fatal(err)
	}
	raw := readFile(t, cfg.File)
	if !bytes.HasPrefix(raw, []byte(magic)) || bytes.Contains(raw, first) {
		t.Fatal("plaintext persisted")
	}
	if info, err := os.Stat(cfg.File); err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("record mode not 0600")
	}
	reopened, err := Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := reopened.Load(ctx); err != nil || !bytes.Equal(got, first) {
		t.Fatalf("restart: %v", err)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if err := reopened.Save(cancelled, []byte("cancelled")); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled save: %v", err)
	}
	if err := reopened.Delete(cancelled); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled delete: %v", err)
	}
	if err := reopened.Save(ctx, make([]byte, MaxPlaintext+1)); !errors.Is(err, ErrSize) {
		t.Fatalf("oversized save: %v", err)
	}
	if !bytes.Equal(raw, readFile(t, cfg.File)) {
		t.Fatal("failed write replaced original")
	}
	second := bytes.Repeat([]byte("x"), MaxPlaintext)
	if err := reopened.Save(ctx, second); err != nil {
		t.Fatal(err)
	}
	if got, err := s.Load(ctx); err != nil || !bytes.Equal(got, second) {
		t.Fatalf("replacement: %v", err)
	}
	if entries, err := os.ReadDir(filepath.Dir(cfg.File)); err != nil || len(entries) != 1 || entries[0].Name() != filepath.Base(cfg.File) {
		t.Fatal("unexpected temporary files remain")
	}
	if err := s.Delete(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.Delete(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := reopened.Load(ctx); !errors.Is(err, ErrNoProtectedData) {
		t.Fatalf("delete: %v", err)
	}
}

func TestConcurrentExplicitKeyGenerationNeverOverwrites(t *testing.T) {
	cfg := fixture(t)
	const n = 8
	errs := make(chan error, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); errs <- GenerateKeyFile(cfg.KeyFile) }()
	}
	wg.Wait()
	close(errs)
	var success, existing int
	for err := range errs {
		switch {
		case err == nil:
			success++
		case errors.Is(err, ErrAlreadyExists):
			existing++
		default:
			t.Fatalf("generation: %v", err)
		}
	}
	if success != 1 || existing != n-1 {
		t.Fatalf("success=%d existing=%d", success, existing)
	}
	if _, err := Open(cfg); err != nil {
		t.Fatal(err)
	}
	if entries, err := os.ReadDir(filepath.Dir(cfg.KeyFile)); err != nil || len(entries) != 1 {
		t.Fatal("temporary key files remain")
	}
}

func TestUnsafeKeyFilesFailClosed(t *testing.T) {
	for _, tc := range []struct {
		name   string
		create func(*testing.T, Config)
	}{
		{"public mode", func(t *testing.T, c Config) {
			if err := os.WriteFile(c.KeyFile, make([]byte, keySize), 0644); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(c.KeyFile, 0644); err != nil {
				t.Fatal(err)
			}
		}},
		{"read-only mode", func(t *testing.T, c Config) {
			if err := os.WriteFile(c.KeyFile, make([]byte, keySize), 0400); err != nil {
				t.Fatal(err)
			}
		}},
		{"wrong length", func(t *testing.T, c Config) {
			if err := os.WriteFile(c.KeyFile, make([]byte, keySize-1), 0600); err != nil {
				t.Fatal(err)
			}
		}},
		{"oversized", func(t *testing.T, c Config) {
			if err := os.WriteFile(c.KeyFile, make([]byte, keySize+1), 0600); err != nil {
				t.Fatal(err)
			}
		}},
		{"symlink", func(t *testing.T, c Config) {
			other := c.KeyFile + ".real"
			if err := os.WriteFile(other, make([]byte, keySize), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(other, c.KeyFile); err != nil {
				t.Fatal(err)
			}
		}},
		{"hardlink", func(t *testing.T, c Config) {
			other := c.KeyFile + ".real"
			if err := os.WriteFile(other, make([]byte, keySize), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.Link(other, c.KeyFile); err != nil {
				t.Fatal(err)
			}
		}},
		{"fifo", func(t *testing.T, c Config) {
			if err := unix.Mkfifo(c.KeyFile, 0600); err != nil {
				t.Fatal(err)
			}
		}},
		{"directory", func(t *testing.T, c Config) {
			if err := os.Mkdir(c.KeyFile, 0700); err != nil {
				t.Fatal(err)
			}
		}},
		{"loose parent", func(t *testing.T, c Config) {
			if err := os.WriteFile(c.KeyFile, make([]byte, keySize), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(filepath.Dir(c.KeyFile), 0755); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := fixture(t)
			tc.create(t, cfg)
			if _, err := Open(cfg); !errors.Is(err, ErrKeyUnavailable) {
				t.Fatalf("unsafe key accepted: %v", err)
			}
		})
	}
}

func TestWrongKeyOwnerRejected(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("requires root in isolated test environment")
	}
	cfg := fixture(t)
	if err := os.WriteFile(cfg.KeyFile, make([]byte, keySize), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chown(cfg.KeyFile, 65534, 65534); err != nil {
		t.Skipf("chown unavailable: %v", err)
	}
	if _, err := Open(cfg); !errors.Is(err, ErrKeyUnavailable) {
		t.Fatalf("foreign owner: %v", err)
	}
}

func TestPathAndAccountBindingPreventsOverwrite(t *testing.T) {
	ctx := context.Background()
	cfg := fixture(t)
	s := provision(t, cfg)
	if err := s.Save(ctx, []byte("synthetic original")); err != nil {
		t.Fatal(err)
	}
	raw := readFile(t, cfg.File)
	wrongAccount := cfg
	wrongAccount.Account = "synthetic/account-2"
	if _, err := Open(wrongAccount); !errors.Is(err, ErrIntegrity) {
		t.Fatalf("cross-account: %v", err)
	}
	otherCfg := cfg
	otherCfg.File = cfg.File + ".other"
	other, err := Open(otherCfg)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(otherCfg.File, raw, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = other.Load(ctx); !errors.Is(err, ErrIntegrity) {
		t.Fatalf("cross-path: %v", err)
	}
	if err = other.Save(ctx, []byte("new")); !errors.Is(err, ErrIntegrity) {
		t.Fatalf("overwrite: %v", err)
	}
	if err = other.Delete(ctx); !errors.Is(err, ErrIntegrity) {
		t.Fatalf("delete: %v", err)
	}
	if !bytes.Equal(raw, readFile(t, otherCfg.File)) {
		t.Fatal("unreadable record modified")
	}
	// Re-read the key on every operation. A wrong but well-formed key
	// cannot overwrite or delete an old record.
	key := readFile(t, cfg.KeyFile)
	defer clear(key)
	replacement := bytes.Clone(key)
	replacement[0] ^= 1
	if err = os.WriteFile(cfg.KeyFile, replacement, 0600); err != nil {
		t.Fatal(err)
	}
	clear(replacement)
	if _, err = s.Load(ctx); !errors.Is(err, ErrIntegrity) {
		t.Fatalf("rotated key: %v", err)
	}
	if err = s.Save(ctx, []byte("new")); !errors.Is(err, ErrIntegrity) {
		t.Fatalf("wrong-key save: %v", err)
	}
	if err = s.Delete(ctx); !errors.Is(err, ErrIntegrity) {
		t.Fatalf("wrong-key delete: %v", err)
	}
	if !bytes.Equal(raw, readFile(t, cfg.File)) {
		t.Fatal("record modified with wrong key")
	}
	if err = os.WriteFile(cfg.KeyFile, key, 0600); err != nil {
		t.Fatal(err)
	}
	if got, err := s.Load(ctx); err != nil || string(got) != "synthetic original" {
		t.Fatalf("restored key: %v", err)
	}
	if err = os.Chmod(cfg.KeyFile, 0644); err != nil {
		t.Fatal(err)
	}
	if _, err = s.Load(ctx); !errors.Is(err, ErrKeyUnavailable) {
		t.Fatalf("relaxed key mode: %v", err)
	}
	if err = s.Save(ctx, []byte("new")); !errors.Is(err, ErrKeyUnavailable) {
		t.Fatalf("relaxed key write: %v", err)
	}
}

func TestUnsafeDataPathsAndCorruptRecordRemainUntouched(t *testing.T) {
	ctx := context.Background()
	cfg := fixture(t)
	s := provision(t, cfg)
	// A symlink final target must not be read, replaced, or deleted.
	target := filepath.Join(filepath.Dir(cfg.File), "target")
	if err := os.WriteFile(target, []byte("untouched fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, cfg.File); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Load(ctx); !errors.Is(err, ErrUnsafePath) {
		t.Fatalf("symlink load: %v", err)
	}
	if err := s.Save(ctx, []byte("new")); !errors.Is(err, ErrUnsafePath) {
		t.Fatalf("symlink save: %v", err)
	}
	if err := s.Delete(ctx); !errors.Is(err, ErrUnsafePath) {
		t.Fatalf("symlink delete: %v", err)
	}
	if info, err := os.Lstat(cfg.File); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatal("symlink removed")
	}
	if string(readFile(t, target)) != "untouched fixture" {
		t.Fatal("symlink target modified")
	}
	if err := os.Remove(cfg.File); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(target, cfg.File); err != nil {
		t.Fatal(err)
	}
	if err := s.Save(ctx, []byte("new")); !errors.Is(err, ErrUnsafePath) {
		t.Fatalf("hardlink: %v", err)
	}
	if err := os.Remove(cfg.File); err != nil {
		t.Fatal(err)
	}
	if err := s.Save(ctx, []byte("synthetic")); err != nil {
		t.Fatal(err)
	}
	raw := readFile(t, cfg.File)
	raw[len(raw)-1] ^= 0x80
	if err := os.WriteFile(cfg.File, raw, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(cfg); !errors.Is(err, ErrIntegrity) {
		t.Fatalf("corrupt record: %v", err)
	}
	if err := s.Save(ctx, []byte("new")); !errors.Is(err, ErrIntegrity) {
		t.Fatalf("corrupt save: %v", err)
	}
	if err := s.Delete(ctx); !errors.Is(err, ErrIntegrity) {
		t.Fatalf("corrupt delete: %v", err)
	}
	if !bytes.Equal(raw, readFile(t, cfg.File)) {
		t.Fatal("corrupt record modified")
	}
}

func TestParentTraversalAndLegacyPathAreRejected(t *testing.T) {
	cfg := fixture(t)
	s := provision(t, cfg)
	base := filepath.Dir(filepath.Dir(cfg.File))
	alias := filepath.Join(base, "alias")
	if err := os.Symlink(filepath.Dir(cfg.File), alias); err != nil {
		t.Fatal(err)
	}
	bad := cfg
	bad.File = filepath.Join(alias, "secret.bin")
	if _, err := Open(bad); !errors.Is(err, ErrUnsafePath) {
		t.Fatalf("parent symlink: %v", err)
	}
	bad = cfg
	bad.File = filepath.Join(base, "missing", "secret.bin")
	if _, err := Open(bad); !errors.Is(err, ErrUnsafePath) {
		t.Fatalf("missing parent: %v", err)
	}
	if _, err := os.Stat(filepath.Dir(bad.File)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("parent created automatically")
	}
	for _, name := range []string{filepath.Join(base, ".legacy-local", "secret"), filepath.Join(base, ".LEGACY-LOCAL", "secret"), "relative/path", cfg.KeyFile, base + "/../other/key"} {
		bad = cfg
		bad.File = name
		if _, err := Open(bad); !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("unsafe config: %v", err)
		}
	}
	if err := os.Chmod(filepath.Dir(cfg.File), 0750); err != nil {
		t.Fatal(err)
	}
	if err := s.Save(context.Background(), []byte("data")); !errors.Is(err, ErrUnsafePath) {
		t.Fatalf("loose destination parent: %v", err)
	}
}
