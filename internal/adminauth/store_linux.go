//go:build linux

package adminauth

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"golang.org/x/sys/unix"
)

type linuxVerifier struct {
	root, data, lock       *os.File
	rootPath, dataPath     string
	rootID, dataID, lockID string
}

func linuxIdentity(f *os.File) (string, error) {
	var st unix.Stat_t
	if unix.Fstat(int(f.Fd()), &st) != nil {
		return "", ErrStoreUnsafe
	}
	return fmt.Sprintf("%d:%d:%d", st.Dev, st.Ino, st.Uid), nil
}
func linuxLocal(f *os.File) bool {
	var st unix.Statfs_t
	if unix.Fstatfs(int(f.Fd()), &st) != nil {
		return false
	}
	// Conservative local disk filesystems only. No tmpfs, FUSE, overlay,
	// NFS, CIFS or unknown filesystem. Physical backing remains trusted.
	switch uint32(st.Type) {
	case 0xef53, 0x58465342, 0x9123683e, 0xf2f52010, 0x2fc12fc1:
		return true
	}
	return false
}
func linuxDirOK(f *os.File, private bool) bool {
	var st unix.Stat_t
	if unix.Fstat(int(f.Fd()), &st) != nil || st.Mode&unix.S_IFMT != unix.S_IFDIR {
		return false
	}
	uid := uint32(os.Geteuid())
	mode := st.Mode & 07777
	if private {
		return st.Uid == uid && mode == 0700 && linuxLocal(f)
	}
	// Writable sticky ancestors such as /tmp protect other owners' names.
	return (st.Uid == 0 || st.Uid == uid) && (mode&0022 == 0 || mode&unix.S_ISVTX != 0)
}
func openLinuxDir(path string) (*os.File, error) {
	flags := unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC
	fd, err := unix.Open("/", flags, 0)
	if err != nil {
		return nil, ErrStoreUnsafe
	}
	f := os.NewFile(uintptr(fd), "admin-directory")
	if !linuxDirOK(f, false) {
		f.Close()
		return nil, ErrStoreUnsafe
	}
	parts := strings.Split(strings.TrimPrefix(path, "/"), "/")
	for i, part := range parts {
		next, e := unix.Openat(int(f.Fd()), part, flags, 0)
		f.Close()
		if e != nil {
			return nil, ErrStoreUnsafe
		}
		f = os.NewFile(uintptr(next), "admin-directory")
		if !linuxDirOK(f, i == len(parts)-1) {
			f.Close()
			return nil, ErrStoreUnsafe
		}
	}
	actual, e := os.Readlink(fmt.Sprintf("/proc/self/fd/%d", f.Fd()))
	if e != nil || actual != path {
		f.Close()
		return nil, ErrStoreUnsafe
	}
	return f, nil
}
func linuxRegular(f *os.File, size int64) bool {
	var st unix.Stat_t
	return unix.Fstat(int(f.Fd()), &st) == nil && st.Mode&unix.S_IFMT == unix.S_IFREG &&
		st.Mode&07777 == 0600 && st.Uid == uint32(os.Geteuid()) && st.Nlink == 1 &&
		st.Size >= 0 && st.Size <= size && linuxLocal(f)
}
func linuxFileID(f *os.File, dir *os.File, name string, limit int64) (string, error) {
	if !linuxRegular(f, limit) {
		return "", ErrStoreUnsafe
	}
	var st, at unix.Stat_t
	if unix.Fstat(int(f.Fd()), &st) != nil || unix.Fstatat(int(dir.Fd()), name, &at, unix.AT_SYMLINK_NOFOLLOW) != nil ||
		st.Dev != at.Dev || st.Ino != at.Ino || st.Uid != at.Uid || at.Nlink != 1 || at.Mode != st.Mode || at.Size != st.Size {
		return "", ErrStoreUnsafe
	}
	return linuxIdentity(f)
}
func nativeStoreAvailability() error { return nil }

func openVerifierBackend(c StoreConfig) (verifierBackend, string, error) {
	b := &linuxVerifier{rootPath: c.Root, dataPath: c.DataDir}
	fail := func(err error) (verifierBackend, string, error) { _ = b.close(); return nil, "", err }
	var err error
	b.root, err = openLinuxDir(c.Root)
	if err != nil {
		return fail(err)
	}
	b.data, err = openLinuxDir(c.DataDir)
	if err != nil {
		return fail(err)
	}
	b.rootID, err = linuxIdentity(b.root)
	if err != nil {
		return fail(err)
	}
	b.dataID, err = linuxIdentity(b.data)
	if err != nil || b.dataID == b.rootID {
		return fail(ErrStoreUnsafe)
	}
	var lockStat unix.Stat_t
	if e := unix.Fstatat(int(b.root.Fd()), lockName, &lockStat, unix.AT_SYMLINK_NOFOLLOW); errors.Is(e, unix.ENOENT) {
		names, e := b.rootNames()
		if e != nil {
			return fail(e)
		}
		for _, name := range names {
			if name != lockName {
				return fail(ErrStoreReview)
			}
		}
	} else if e != nil {
		return fail(ErrStoreUnsafe)
	}
	fd, err := unix.Openat(int(b.root.Fd()), lockName, unix.O_RDWR|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC|unix.O_NONBLOCK, 0600)
	created := err == nil
	if errors.Is(err, unix.EEXIST) {
		fd, err = unix.Openat(int(b.root.Fd()), lockName, unix.O_RDWR|unix.O_NOFOLLOW|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
	}
	if err != nil {
		return fail(ErrStoreUnsafe)
	}
	b.lock = os.NewFile(uintptr(fd), "admin-lock")
	if created && unix.Fchmod(fd, 0600) != nil {
		return fail(ErrStoreIO)
	}
	b.lockID, err = linuxFileID(b.lock, b.root, lockName, 0)
	if err != nil {
		return fail(err)
	}
	if err = unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB); err != nil {
		if errors.Is(err, unix.EWOULDBLOCK) {
			return fail(ErrStoreBusy)
		}
		return fail(ErrStoreIO)
	}
	if b.check() != nil {
		return fail(ErrStoreUnsafe)
	}
	if b.lock.Sync() != nil || b.root.Sync() != nil {
		return fail(ErrStoreDurability)
	}
	return b, fmt.Sprintf("linux\x00%s\x00%s\x00%s\x00%s", c.Root, b.rootID, c.DataDir, b.dataID), nil
}
func (b *linuxVerifier) check() error {
	for _, v := range []struct {
		f        *os.File
		path, id string
	}{{b.root, b.rootPath, b.rootID}, {b.data, b.dataPath, b.dataID}} {
		if !linuxDirOK(v.f, true) {
			return ErrStoreUnsafe
		}
		current, err := openLinuxDir(v.path)
		if err != nil {
			return err
		}
		id, e := linuxIdentity(current)
		current.Close()
		if e != nil || id != v.id {
			return ErrStoreUnsafe
		}
		actual, e := os.Readlink(fmt.Sprintf("/proc/self/fd/%d", v.f.Fd()))
		if e != nil || actual != v.path {
			return ErrStoreUnsafe
		}
	}
	id, err := linuxFileID(b.lock, b.root, lockName, 0)
	if err != nil || id != b.lockID {
		return ErrStoreUnsafe
	}
	return nil
}
func (b *linuxVerifier) names() ([]string, error) {
	if err := b.check(); err != nil {
		return nil, err
	}
	return b.rootNames()
}

func (b *linuxVerifier) rootNames() ([]string, error) {
	fd, err := unix.Openat(int(b.root.Fd()), ".", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, ErrStoreIO
	}
	f := os.NewFile(uintptr(fd), "admin-directory")
	defer f.Close()
	names, err := f.Readdirnames(7)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, ErrStoreIO
	}
	if len(names) > 6 {
		return nil, ErrStoreReview
	}
	return names, nil
}
func (b *linuxVerifier) read(name string) ([]byte, error) {
	if err := b.check(); err != nil {
		return nil, err
	}
	fd, err := unix.Openat(int(b.root.Fd()), name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, ErrStoreUnsafe
	}
	f := os.NewFile(uintptr(fd), "admin-record")
	defer f.Close()
	id, err := linuxFileID(f, b.root, name, maxStoreFile)
	if err != nil {
		return nil, err
	}
	var before, after unix.Stat_t
	if unix.Fstat(fd, &before) != nil {
		return nil, ErrStoreUnsafe
	}
	raw, e := io.ReadAll(io.LimitReader(f, maxStoreFile+1))
	if e != nil || unix.Fstat(fd, &after) != nil || int64(len(raw)) != before.Size || len(raw) > maxStoreFile ||
		before.Size != after.Size || before.Mtim != after.Mtim || before.Ctim != after.Ctim {
		return nil, ErrStoreUnsafe
	}
	afterID, e := linuxFileID(f, b.root, name, maxStoreFile)
	if e != nil || id != afterID {
		return nil, ErrStoreUnsafe
	}
	return raw, b.check()
}
func (b *linuxVerifier) publish(name string, raw []byte, replace bool) error {
	if err := b.check(); err != nil {
		return err
	}
	if replace {
		if _, err := b.read(name); err != nil {
			return err
		}
	}
	fd, err := unix.Openat(int(b.root.Fd()), tempName, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0600)
	if err != nil {
		return ErrStoreReview
	}
	f := os.NewFile(uintptr(fd), "admin-record")
	if unix.Fchmod(fd, 0600) != nil {
		f.Close()
		return ErrStoreIO
	}
	n, e := f.Write(raw)
	if e != nil || n != len(raw) || f.Sync() != nil {
		f.Close()
		return ErrStoreIO
	}
	id, e := linuxFileID(f, b.root, tempName, maxStoreFile)
	if e != nil {
		f.Close()
		return e
	}
	if e = f.Close(); e != nil {
		return ErrStoreIO
	}
	if e = b.check(); e != nil {
		return e
	}
	flags := uint(0)
	if !replace {
		flags = unix.RENAME_NOREPLACE
	}
	if e = unix.Renameat2(int(b.root.Fd()), tempName, int(b.root.Fd()), name, flags); e != nil {
		return ErrStoreIO
	}
	if b.root.Sync() != nil {
		return ErrStoreDurability
	}
	fd, e = unix.Openat(int(b.root.Fd()), name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
	if e != nil {
		return ErrStoreDurability
	}
	out := os.NewFile(uintptr(fd), "admin-record")
	defer out.Close()
	next, e := linuxFileID(out, b.root, name, maxStoreFile)
	if e != nil || next != id {
		return ErrStoreDurability
	}
	return b.check()
}
func (b *linuxVerifier) close() error {
	var err error
	for _, f := range []*os.File{b.lock, b.data, b.root} {
		if f != nil {
			err = errors.Join(err, f.Close())
		}
	}
	if err != nil {
		return ErrStoreIO
	}
	return nil
}
