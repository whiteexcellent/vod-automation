//go:build linux

package core

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/whiteexcellent/vod-automation/internal/jobs"
)

func gcLocalVolume(p string) bool { return filepath.IsAbs(p) }

func gcCheckHandle(f *os.File, path string, directory bool) error {
	p, err := os.Readlink(fmt.Sprintf("/proc/self/fd/%d", f.Fd()))
	if err != nil || !gcPathPartsOK(p) || strings.HasSuffix(p, " (deleted)") || filepath.Clean(p) != filepath.Clean(path) {
		return jobs.ErrConflict
	}
	st, err := f.Stat()
	if err != nil {
		return err
	}
	info, ok := st.Sys().(*syscall.Stat_t)
	if !ok || !directory && info.Nlink != 1 {
		return jobs.ErrConflict
	}
	return nil
}

func gcUnlink(root *os.Root, dir, name string, expected os.FileInfo) error {
	entry, err := root.Lstat(name)
	if err != nil || !entry.Mode().IsRegular() || !os.SameFile(entry, expected) || entry.Size() != expected.Size() || !entry.ModTime().Equal(expected.ModTime()) {
		return jobs.ErrConflict
	}
	f, err := root.Open(name)
	if err != nil {
		return err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !os.SameFile(st, expected) {
		return jobs.ErrConflict
	}
	if err = gcCheckHandle(f, filepath.Join(dir, name), false); err != nil {
		return err
	}
	if err = root.Remove(name); err != nil {
		return err
	}
	// Make the directory entry removal durable before marking completion.
	d, err := root.Open(".")
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}
