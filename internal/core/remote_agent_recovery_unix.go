//go:build linux || darwin || freebsd

package core

import (
	"os"

	"golang.org/x/sys/unix"
)

func lockAgentRecovery(f *os.File) error {
	return unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
}

func unlockAgentRecovery(f *os.File) {
	_ = unix.Flock(int(f.Fd()), unix.LOCK_UN)
}

func agentRecoverySingleLink(f *os.File) bool {
	var info unix.Stat_t
	return unix.Fstat(int(f.Fd()), &info) == nil && info.Nlink == 1
}

func replaceAgentRecovery(root *os.Root, _, from, to string) error {
	return root.Rename(from, to)
}

func syncAgentRecoveryDir(root *os.Root) error {
	f, err := root.Open(".")
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}
