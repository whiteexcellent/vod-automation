//go:build !windows

package media

import "os"

// Linking creates the destination atomically and refuses an existing target.
// The caller removes the temporary link after successful publication.
func publishFile(temp, target string) error { return os.Link(temp, target) }
