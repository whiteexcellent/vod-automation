//go:build linux

package backup

import (
	"errors"
	"os"
	"path/filepath"
)

func publishScheduledNoReplace(src, dst string) error {
	if err := publishNoReplace(src, dst); err != nil {
		if errors.Is(err, os.ErrExist) {
			return ErrExists
		}
		return err
	}
	dir, err := os.Open(filepath.Dir(dst))
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}
