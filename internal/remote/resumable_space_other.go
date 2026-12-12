//go:build !windows && !linux && !darwin && !freebsd

package remote

func resumableFreeBytes(string) (uint64, error) {
	return 0, ErrUnavailable
}
