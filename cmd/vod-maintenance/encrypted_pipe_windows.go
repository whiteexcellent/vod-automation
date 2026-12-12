package main

import (
	"context"
	"io"
	"os"
	"runtime"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

var peekKeyPipe = windows.NewLazySystemDLL("kernel32.dll").NewProc("PeekNamedPipe")

// Inherited Windows stdin can be a synchronous anonymous pipe, for which
// Go's SetReadDeadline is not supported. Peek without consuming, then read at
// most the bytes ready. This assumes an exclusive reader, as required by the
// private binary stdin contract. No blocked read goroutine is left behind.
func readReadyKeyPipe(ctx context.Context, f *os.File, p []byte) (int, error) {
	for {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		var available uint32
		ok, _, err := peekKeyPipe.Call(f.Fd(), 0, 0, 0, uintptr(unsafe.Pointer(&available)), 0)
		runtime.KeepAlive(f)
		if ok == 0 {
			if err == windows.ERROR_BROKEN_PIPE {
				return 0, io.EOF
			}
			return 0, errKeyStdin
		}
		if available > 0 {
			return f.Read(p[:int(min(available, uint32(len(p))))])
		}
		timer := time.NewTimer(keyPipePoll)
		select {
		case <-ctx.Done():
			timer.Stop()
			return 0, ctx.Err()
		case <-timer.C:
		}
	}
}
