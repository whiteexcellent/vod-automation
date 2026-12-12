//go:build !windows && !linux

package backupschedule

import "os"

func nativeJournalMkdir(string) error                      { return ErrJournalPath }
func nativeJournalCheck(*os.File, string, bool, bool) bool { return false }
func nativeJournalPublish(string, string) error            { return ErrJournalPath }
