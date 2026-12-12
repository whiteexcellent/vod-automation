//go:build !windows && !linux

package core

import (
	"os"

	"github.com/whiteexcellent/vod-automation/internal/jobs"
)

func channelArchiveSafeHandle(*os.File, bool) bool { return false }

func publishChannelArchive(*os.Root, string, string) error { return jobs.ErrConflict }
