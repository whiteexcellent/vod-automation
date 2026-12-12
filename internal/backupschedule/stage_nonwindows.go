//go:build !windows

package backupschedule

import "os"

// The instance lock is created by instance.Acquire on Unix.
func prepareJournalLock(string) error { return nil }

func createJournalStage(dir, prefix string) (*os.File, error) {
	return os.CreateTemp(dir, prefix)
}
