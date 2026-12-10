//go:build !windows && !linux

package backup

import (
	"os"
	"path/filepath"
)

func canonicalHandle(f *os.File) (string, error) { return "", ErrPath }
func singleLink(f *os.File) error                { return ErrPath }
func samePath(a, b string) bool                  { return filepath.Clean(a) == filepath.Clean(b) }
func localVolume(p string) bool                  { return false }
func publishNoReplace(src, dst string) error     { return ErrPath }
