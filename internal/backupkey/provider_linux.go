//go:build linux

package backupkey

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/hex"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// systemd 256 introduced user-scoped encrypted credentials. Use the
// root-owned host implementation, not PATH, a user script or OAuth keys.
// Only host-key/user-scoped ciphertext is accepted, including on load.
const credsBinary = "/usr/bin/systemd-creds"

func nativeBackend() string { return "linux_systemd_creds_user_host" }

func trustedCredsBinary() bool {
	for p := credsBinary; ; p = filepath.Dir(p) {
		st, err := os.Lstat(p)
		if err != nil || st.Mode()&os.ModeSymlink != 0 || st.Mode().Perm()&0022 != 0 {
			return false
		}
		s, ok := st.Sys().(*syscall.Stat_t)
		if !ok || s.Uid != 0 || (p == credsBinary && (!st.Mode().IsRegular() || st.Mode().Perm()&0111 == 0)) ||
			(p != credsBinary && !st.IsDir()) {
			return false
		}
		if filepath.Dir(p) == p {
			return true
		}
	}
}

func runCreds(ctx context.Context, input []byte, limit int, args ...string) ([]byte, error) {
	if ctx == nil || !trustedCredsBinary() {
		return nil, ErrUnsupported
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, credsBinary, args...)
	// No inherited environment overrides, interactive authentication, log
	// output or command-line key bytes. The native service may still deny.
	cmd.Env = []string{"PATH=/usr/bin:/bin", "LANG=C", "LC_ALL=C"}
	cmd.Stdin = bytes.NewReader(input)
	cmd.Stderr = io.Discard
	out := &limitedCredsOutput{limit: limit}
	defer func() { clear(out.buf.Bytes()) }()
	cmd.Stdout = out
	cmd.WaitDelay = time.Second
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, ErrUnavailable
	}
	return append([]byte(nil), out.buf.Bytes()...), nil
}

func nativeSupported() bool {
	raw, err := runCreds(context.Background(), nil, 4096, "--version")
	if err != nil {
		return false
	}
	f := strings.Fields(string(raw))
	if len(f) < 2 || f[0] != "systemd" {
		return false
	}
	version := strings.TrimLeft(f[1], "v")
	end := strings.IndexFunc(version, func(r rune) bool { return r < '0' || r > '9' })
	if end >= 0 {
		version = version[:end]
	}
	n, err := strconv.Atoi(version)
	return err == nil && n >= 256
}

func nativeProtect(ctx context.Context, key []byte, entropy [32]byte) ([]byte, error) {
	if len(key) != 32 {
		return nil, ErrBinding
	}
	// Bind the encrypted payload itself as well as the native credential
	// name. A credential created without name binding cannot substitute.
	var payload [64]byte
	defer clear(payload[:])
	copy(payload[:32], key)
	copy(payload[32:], entropy[:])
	cipher, err := runCreds(ctx, payload[:], linuxMaxCipher, "--user", "--no-ask-password",
		"--with-key=host", "--name=vod-backup-"+hex.EncodeToString(entropy[:]), "encrypt", "-", "-")
	if err != nil {
		return nil, err
	}
	if !hostScopedCiphertext(cipher) {
		clear(cipher)
		return nil, ErrUnavailable
	}
	return cipher, nil
}

func nativeUnprotect(ctx context.Context, cipher []byte, entropy [32]byte) ([]byte, error) {
	if !hostScopedCiphertext(cipher) {
		return nil, ErrUnavailable
	}
	payload, err := runCreds(ctx, cipher, 64, "--user", "--no-ask-password", "--newline=no",
		"--name=vod-backup-"+hex.EncodeToString(entropy[:]), "decrypt", "-", "-")
	defer clear(payload)
	if err != nil {
		return nil, err
	}
	if len(payload) != 64 || subtle.ConstantTimeCompare(payload[32:], entropy[:]) != 1 {
		return nil, ErrUnavailable
	}
	return append([]byte(nil), payload[:32]...), nil
}
