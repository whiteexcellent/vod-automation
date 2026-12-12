//go:build !windows && !linux

package main

import (
	"context"
	"errors"
	"os"
	"time"
)

// Use deadlines where supported; fail closed on a handle that cannot honor
// them rather than blocking forever. Windows and Linux use native readiness.
func readReadyKeyPipe(ctx context.Context, f *os.File, p []byte) (int, error) {
	defer f.SetReadDeadline(time.Time{})
	for {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		if err := f.SetReadDeadline(time.Now().Add(keyPipePoll)); err != nil {
			return 0, errKeyStdin
		}
		n, err := f.Read(p)
		if n == 0 && errors.Is(err, os.ErrDeadlineExceeded) {
			continue
		}
		return n, err
	}
}
