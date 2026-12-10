//go:build !windows

package main

import (
	"fmt"
	"os"
)

func main() {
	fmt.Fprintln(os.Stderr, "VOD Tray is Windows-only. Run vod-core for Linux server operation.")
	os.Exit(1)
}
func focusStudioWindow(*managedChild) bool { return false }
func webviewRuntimeAvailable() bool        { return false }
