//go:build !windows && !linux

package core

import (
	"github.com/whiteexcellent/vod-automation/internal/jobs"
	"os"
)

func gcLocalVolume(string) bool                            { return false }
func gcCheckHandle(*os.File, string, bool) error           { return jobs.ErrConflict }
func gcUnlink(*os.Root, string, string, os.FileInfo) error { return jobs.ErrConflict }
