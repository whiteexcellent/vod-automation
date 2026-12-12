//go:build !windows && !linux

package backupkey

import "context"

// No plaintext or OAuth credential-store fallback is supported.
func nativeSupported() bool { return false }

func nativeBackend() string { return "unsupported" }

func nativeProtect(context.Context, []byte, [32]byte) ([]byte, error)   { return nil, ErrUnsupported }
func nativeUnprotect(context.Context, []byte, [32]byte) ([]byte, error) { return nil, ErrUnsupported }
