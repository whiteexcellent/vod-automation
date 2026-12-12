//go:build !windows && !linux

package update

import "os"

func safeUpdateDirHandle(*os.File, string) bool { return false }
func lockOffline(*os.File) error                { return ErrInvalid }
func unlockOffline(*os.File)                    {}
func syncOfflineDir(*os.Root) error             { return ErrInvalid }
func offlineFreeBytes(*os.Root) (uint64, error) { return 0, ErrInvalid }
