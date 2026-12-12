//go:build !windows

package dbscaletest

import (
	"os"
	"strconv"
	"strings"
)

// On Linux read the current test process RSS and high-water mark; other
// platforms still report Go runtime memory, without guessing process RSS.
func memory() (current, peak uint64, ok bool) {
	raw, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return 0, 0, false
	}
	for _, line := range strings.Split(string(raw), "\n") {
		f := strings.Fields(line)
		if len(f) != 3 || f[2] != "kB" {
			continue
		}
		n, err := strconv.ParseUint(f[1], 10, 64)
		if err != nil {
			continue
		}
		switch f[0] {
		case "VmRSS:":
			current = n * 1024
		case "VmHWM:":
			peak = n * 1024
		}
	}
	return current, peak, current > 0
}
