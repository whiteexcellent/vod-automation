//go:build !windows && !linux

package childproc

import "os/exec"

// Other operating systems retain context cancellation, without a
// supported parent-death containment claim.
func Run(cmd *exec.Cmd) error { return cmd.Run() }
