//go:build !windows

package composition

import "os"

func publish(temp, target string) error { return os.Link(temp, target) }
