//go:build !windows && !linux

package backup

func publishScheduledNoReplace(string, string) error { return ErrPath }
