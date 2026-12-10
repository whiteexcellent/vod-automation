//go:build !windows && !linux

package update

import "os"

func localVolume(string) bool                 { return false }
func checkLocalHandle(*os.File, string) error { return ErrInvalid }
