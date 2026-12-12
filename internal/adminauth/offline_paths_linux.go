//go:build linux

package adminauth

import (
	"errors"
	"math"
	"os"

	"golang.org/x/sys/unix"
)

type linuxOfflinePaths struct {
	cfg                          StoreConfig
	root, data, db, coreLock     *os.File
	rootID, dataID, dbID, lockID string
}

func openOfflinePaths(c StoreConfig) (OfflinePathGuard, error) {
	p := &linuxOfflinePaths{cfg: c}
	fail := func(err error) (OfflinePathGuard, error) { _ = p.Close(); return nil, err }
	var err error
	if p.root, err = openLinuxDir(c.Root); err != nil {
		return fail(err)
	}
	if p.data, err = openLinuxDir(c.DataDir); err != nil {
		return fail(err)
	}
	if p.rootID, err = linuxIdentity(p.root); err != nil {
		return fail(err)
	}
	if p.dataID, err = linuxIdentity(p.data); err != nil || p.dataID == p.rootID {
		return fail(ErrStoreUnsafe)
	}
	open := func(name string) (*os.File, error) {
		fd, e := unix.Openat(int(p.data.Fd()), name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
		if e != nil {
			return nil, ErrStoreUnsafe
		}
		return os.NewFile(uintptr(fd), "admin-offline-data"), nil
	}
	if p.db, err = open("studio.sqlite"); err != nil {
		return fail(err)
	}
	if p.coreLock, err = open("core.lock"); err != nil {
		return fail(err)
	}
	if p.dbID, err = linuxFileID(p.db, p.data, "studio.sqlite", math.MaxInt64); err != nil {
		return fail(err)
	}
	if p.lockID, err = linuxFileID(p.coreLock, p.data, "core.lock", 0); err != nil {
		return fail(err)
	}
	if err = p.Check(); err != nil {
		return fail(err)
	}
	return p, nil
}

func (p *linuxOfflinePaths) Check() error {
	if p == nil || p.root == nil || p.data == nil || p.db == nil || p.coreLock == nil {
		return ErrStoreUnsafe
	}
	for _, v := range []struct {
		path, id string
		f        *os.File
	}{
		{p.cfg.Root, p.rootID, p.root}, {p.cfg.DataDir, p.dataID, p.data},
	} {
		if !linuxDirOK(v.f, true) {
			return ErrStoreUnsafe
		}
		f, err := openLinuxDir(v.path)
		if err != nil {
			return err
		}
		id, err := linuxIdentity(f)
		_ = f.Close()
		if err != nil || id != v.id {
			return ErrStoreUnsafe
		}
	}
	for _, v := range []struct {
		name, id string
		f        *os.File
		max      int64
	}{
		{"studio.sqlite", p.dbID, p.db, math.MaxInt64}, {"core.lock", p.lockID, p.coreLock, 0},
	} {
		id, err := linuxFileID(v.f, p.data, v.name, v.max)
		if err != nil || id != v.id {
			return ErrStoreUnsafe
		}
	}
	// An immutable SQLite reader must never ignore a WAL or hot journal.
	// Reject even empty sidecars; offline recovery is a separate operation.
	for _, name := range []string{"studio.sqlite-wal", "studio.sqlite-shm", "studio.sqlite-journal"} {
		var st unix.Stat_t
		if !errors.Is(unix.Fstatat(int(p.data.Fd()), name, &st, unix.AT_SYMLINK_NOFOLLOW), unix.ENOENT) {
			return ErrStoreReview
		}
	}
	return nil
}

func (p *linuxOfflinePaths) Close() error {
	var err error
	for _, f := range []*os.File{p.coreLock, p.db, p.data, p.root} {
		if f != nil {
			err = errors.Join(err, f.Close())
		}
	}
	p.coreLock, p.db, p.data, p.root = nil, nil, nil, nil
	if err != nil {
		return ErrStoreIO
	}
	return nil
}
