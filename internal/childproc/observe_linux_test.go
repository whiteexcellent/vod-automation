//go:build linux

package childproc

import (
	"fmt"
	"os"
	"strings"
	"syscall"
	"time"
)

func observeChildExit(pid int) (func() error, error) {
	return func() error {
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
			raw, e := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
			if os.IsNotExist(e) {
				return nil
			}
			if e != nil {
				return e
			}
			i := strings.LastIndexByte(string(raw), ')')
			if i >= 0 && strings.HasPrefix(string(raw[i+1:]), " Z ") {
				return nil
			}
			time.Sleep(20 * time.Millisecond)
		}
		_ = syscall.Kill(pid, syscall.SIGKILL)
		return fmt.Errorf("child remained alive")
	}, nil
}
