//go:build linux

package securestore

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

// Open verifies the explicit key, the destination directory and any existing
// ciphertext. A missing ciphertext is allowed; a missing key is not.
// The key is re-read and validated for every operation, never cached.
func Open(cfg Config) (*Store, error) {
	if !validConfig(cfg) {
		return nil, ErrInvalidConfig
	}
	s := &Store{cfg: cfg}
	data, err := s.Load(context.Background())
	if err != nil && !errors.Is(err, ErrNoProtectedData) {
		return nil, err
	}
	clear(data)
	return s, nil
}

func (s *Store) Load(ctx context.Context) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !validConfig(s.cfg) {
		return nil, ErrInvalidConfig
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	key, err := readKey(s.cfg.KeyFile)
	if err != nil {
		return nil, err
	}
	defer clear(key)
	dir, name, err := privateParent(s.cfg.File)
	if err != nil {
		return nil, err
	}
	defer unix.Close(dir)
	data, err := s.readRecord(dir, name, key)
	if err != nil {
		return nil, err
	}
	if err = ctx.Err(); err != nil {
		clear(data)
		return nil, err
	}
	return data, nil
}

func (s *Store) Save(ctx context.Context, data []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !validConfig(s.cfg) {
		return ErrInvalidConfig
	}
	if len(data) == 0 || len(data) > MaxPlaintext {
		return ErrSize
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	key, err := readKey(s.cfg.KeyFile)
	if err != nil {
		return err
	}
	defer clear(key)
	dir, name, err := privateParent(s.cfg.File)
	if err != nil {
		return err
	}
	defer unix.Close(dir)
	// Do not destroy data belonging to another account, another key, or an
	// unknown format. Reconciliation is an explicit caller/operator action.
	prior, err := s.readRecord(dir, name, key)
	clear(prior)
	if err != nil && !errors.Is(err, ErrNoProtectedData) {
		return err
	}
	record, err := seal(key, s.cfg.File, s.cfg.Account, data)
	if err != nil {
		return err
	}
	tmp, err := writeTemp(dir, record)
	if err != nil {
		return err
	}
	defer unix.Unlinkat(dir, tmp, 0)
	if err = ctx.Err(); err != nil {
		return err
	}
	if err = unix.Renameat(dir, tmp, dir, name); err != nil {
		return ErrIO
	}
	if unix.Fsync(dir) != nil {
		return ErrDurability
	}
	return nil
}

func (s *Store) Delete(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !validConfig(s.cfg) {
		return ErrInvalidConfig
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	key, err := readKey(s.cfg.KeyFile)
	if err != nil {
		return err
	}
	defer clear(key)
	dir, name, err := privateParent(s.cfg.File)
	if err != nil {
		return err
	}
	defer unix.Close(dir)
	prior, err := s.readRecord(dir, name, key)
	clear(prior)
	if errors.Is(err, ErrNoProtectedData) {
		return nil
	}
	if err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	if err = unix.Unlinkat(dir, name, 0); err != nil {
		return ErrIO
	}
	if unix.Fsync(dir) != nil {
		return ErrDurability
	}
	return nil
}

func (s *Store) readRecord(dir int, name string, key []byte) ([]byte, error) {
	record, err := readPrivate(dir, name, maxCiphertext)
	if err != nil {
		return nil, err
	}
	return unseal(key, s.cfg.File, s.cfg.Account, record)
}

// GenerateKeyFile is explicit opt-in provisioning. It never overwrites or
// rotates an existing key. The caller must have created a private parent
// directory. The generated raw key is written only to a mode-0600 temporary
// file, synced, then published using Linux RENAME_NOREPLACE.
func GenerateKeyFile(path string) error {
	if !validPath(path) {
		return ErrInvalidConfig
	}
	dir, name, err := privateParent(path)
	if err != nil {
		return err
	}
	defer unix.Close(dir)
	key := make([]byte, keySize)
	defer clear(key)
	if _, err := io.ReadFull(rand.Reader, key); err != nil {
		return ErrIO
	}
	tmp, err := writeTemp(dir, key)
	if err != nil {
		return err
	}
	defer unix.Unlinkat(dir, tmp, 0)
	if err = unix.Renameat2(dir, tmp, dir, name, unix.RENAME_NOREPLACE); err != nil {
		if errors.Is(err, unix.EEXIST) {
			return ErrAlreadyExists
		}
		// No insecure or non-atomic fallback for unsupported filesystems.
		return ErrIO
	}
	if unix.Fsync(dir) != nil {
		return ErrDurability
	}
	return nil
}

func readKey(path string) ([]byte, error) {
	dir, name, err := privateParent(path)
	if err != nil {
		return nil, ErrKeyUnavailable
	}
	defer unix.Close(dir)
	data, err := readPrivate(dir, name, keySize)
	if err != nil || len(data) != keySize {
		clear(data)
		return nil, ErrKeyUnavailable
	}
	return data, nil
}

const dirFlags = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC

// Traverse from / using directory file descriptors instead of validating then
// reopening strings. O_NOFOLLOW applies at every component. Trusted
// ancestors must belong to root or this user and not be writable by others,
// except sticky directories (e.g. /tmp) that protect each owner's entries.
// The final parent must be owned by the effective user and mode 0700.
func privateParent(path string) (int, string, error) {
	if !validPath(path) {
		return -1, "", ErrInvalidConfig
	}
	parts := strings.Split(strings.TrimPrefix(path, "/"), "/")
	if len(parts) < 2 {
		return -1, "", ErrUnsafePath
	}
	uid := uint32(os.Geteuid())
	dir, err := unix.Open("/", dirFlags, 0)
	if err != nil {
		return -1, "", ErrUnsafePath
	}
	if !trustedDir(dir, uid, false) {
		unix.Close(dir)
		return -1, "", ErrUnsafePath
	}
	for i, part := range parts[:len(parts)-1] {
		next, err := unix.Openat(dir, part, dirFlags, 0)
		unix.Close(dir)
		if err != nil {
			return -1, "", ErrUnsafePath
		}
		dir = next
		if !trustedDir(dir, uid, i == len(parts)-2) {
			unix.Close(dir)
			return -1, "", ErrUnsafePath
		}
	}
	return dir, filepath.Base(path), nil
}

func trustedDir(fd int, uid uint32, final bool) bool {
	var stat unix.Stat_t
	if unix.Fstat(fd, &stat) != nil || stat.Mode&unix.S_IFMT != unix.S_IFDIR {
		return false
	}
	mode := stat.Mode & 07777
	if final {
		return stat.Uid == uid && mode == 0700
	}
	return (stat.Uid == 0 || stat.Uid == uid) &&
		(mode&0022 == 0 || mode&unix.S_ISVTX != 0)
}

func privateRegular(stat *unix.Stat_t, limit int) bool {
	return stat.Mode&unix.S_IFMT == unix.S_IFREG &&
		stat.Mode&07777 == 0600 && stat.Uid == uint32(os.Geteuid()) &&
		stat.Nlink == 1 && stat.Size >= 0 && stat.Size <= int64(limit)
}

func readPrivate(dir int, name string, limit int) ([]byte, error) {
	fd, err := unix.Openat(dir, name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ENOENT) {
		return nil, ErrNoProtectedData
	}
	if err != nil {
		return nil, ErrUnsafePath
	}
	f := os.NewFile(uintptr(fd), "securestore")
	defer f.Close()
	var before, after unix.Stat_t
	if unix.Fstat(fd, &before) != nil || !privateRegular(&before, limit) {
		return nil, ErrUnsafePath
	}
	data, err := io.ReadAll(io.LimitReader(f, int64(limit)+1))
	if err != nil {
		clear(data)
		return nil, ErrIO
	}
	if unix.Fstat(fd, &after) != nil || !privateRegular(&after, limit) ||
		int64(len(data)) != before.Size || after.Size != before.Size ||
		before.Mtim != after.Mtim || before.Ctim != after.Ctim {
		clear(data)
		return nil, ErrUnsafePath
	}
	return data, nil
}

func writeTemp(dir int, data []byte) (string, error) {
	for attempt := 0; attempt < 8; attempt++ {
		random := make([]byte, 16)
		if _, err := io.ReadFull(rand.Reader, random); err != nil {
			return "", ErrIO
		}
		name := ".vod-securestore-" + hex.EncodeToString(random)
		fd, err := unix.Openat(dir, name, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0600)
		if errors.Is(err, unix.EEXIST) {
			continue
		}
		if err != nil {
			return "", ErrIO
		}
		f := os.NewFile(uintptr(fd), "securestore")
		ok := false
		// Enforce exact permissions even under a more restrictive umask.
		if unix.Fchmod(fd, 0600) == nil {
			n, err := f.Write(data)
			ok = err == nil && n == len(data) && f.Sync() == nil
		}
		if f.Close() != nil {
			ok = false
		}
		if !ok {
			_ = unix.Unlinkat(dir, name, 0)
			return "", ErrIO
		}
		return name, nil
	}
	return "", ErrIO
}
