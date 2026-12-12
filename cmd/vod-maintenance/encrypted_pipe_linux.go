package main

import (
	"context"
	"os"

	"golang.org/x/sys/unix"
)

// Poll inherited blocking stdin before reading. An exclusive reader can
// consume available pipe bytes without waiting for a full buffer or EOF.
func readReadyKeyPipe(ctx context.Context, f *os.File, p []byte) (int, error) {
	fds := []unix.PollFd{{Fd: int32(f.Fd()), Events: unix.POLLIN}}
	for {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		_, err := unix.Poll(fds, int(keyPipePoll.Milliseconds()))
		if err == unix.EINTR {
			continue
		}
		if err != nil || fds[0].Revents&(unix.POLLERR|unix.POLLNVAL) != 0 {
			return 0, errKeyStdin
		}
		if fds[0].Revents&(unix.POLLIN|unix.POLLHUP) != 0 {
			return f.Read(p)
		}
	}
}
