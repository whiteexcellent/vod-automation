//go:build !windows

package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
)

func main() {
	fmt.Fprintln(os.Stderr, "VOD Tray is Windows-only. Run vod-core for Linux server operation.")
	os.Exit(1)
}
func focusStudioWindow(*managedChild) bool    { return false }
func webviewRuntimeAvailable() bool           { return false }
func localMediaPath(path string) bool         { return filepath.IsAbs(path) }
func configureMediaVersionProcess(*exec.Cmd)  {}
func platformDiskFree(string) (uint64, error) { return 0, errors.New("Windows-only disk diagnostics") }
func platformOSVersion() string               { return "Windows version unavailable" }
