//go:build !windows && !linux

package diagnostics

import "os"

// In-memory diagnostics are portable; disk export requires verified platform
// path and file identity support.
func samePath(a, b string) bool            { return a == b }
func localVolume(string) bool              { return false }
func plainDirectory(os.FileInfo) bool      { return false }
func checkDirectory(*os.File, string) bool { return false }
func singleLink(*os.File) bool             { return false }
func syncDirectory(*os.Root) bool          { return false }
