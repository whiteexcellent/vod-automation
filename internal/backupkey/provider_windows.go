//go:build windows

package backupkey

import (
	"context"
	"runtime"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	crypt32      = windows.NewLazySystemDLL("crypt32.dll")
	protectKey   = crypt32.NewProc("CryptProtectData")
	unprotectKey = crypt32.NewProc("CryptUnprotectData")
	freeKeyBlob  = windows.NewLazySystemDLL("kernel32.dll").NewProc("LocalFree")
)

type dataBlob struct {
	size uint32
	data *byte
}

func nativeSupported() bool {
	return protectKey.Find() == nil && unprotectKey.Find() == nil && freeKeyBlob.Find() == nil
}

func nativeBackend() string { return "windows_dpapi_current_user" }

func nativeTransform(proc *windows.LazyProc, input []byte, entropy [32]byte, maxOutput int) ([]byte, error) {
	if !nativeSupported() || len(input) == 0 || len(input) > 64<<10 {
		return nil, ErrUnavailable
	}
	in := dataBlob{size: uint32(len(input)), data: &input[0]}
	extra := dataBlob{size: uint32(len(entropy)), data: &entropy[0]}
	var out dataBlob
	// CRYPTPROTECT_UI_FORBIDDEN; never set LOCAL_MACHINE. Both APIs accept
	// the same seven argument shape when description pointers are NULL.
	ok, _, _ := proc.Call(uintptr(unsafe.Pointer(&in)), 0, uintptr(unsafe.Pointer(&extra)), 0, 0, 1, uintptr(unsafe.Pointer(&out)))
	runtime.KeepAlive(input)
	runtime.KeepAlive(entropy)
	if out.data != nil {
		defer freeKeyBlob.Call(uintptr(unsafe.Pointer(out.data)))
	}
	if ok == 0 || out.data == nil || out.size == 0 || uint64(out.size) > uint64(maxOutput) {
		return nil, ErrUnavailable
	}
	raw := unsafe.Slice(out.data, int(out.size))
	copyOfOutput := append([]byte(nil), raw...)
	clear(raw)
	return copyOfOutput, nil
}

func nativeProtect(ctx context.Context, key []byte, entropy [32]byte) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return nativeTransform(protectKey, key, entropy, 32<<10)
}

func nativeUnprotect(ctx context.Context, cipher []byte, entropy [32]byte) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return nativeTransform(unprotectKey, cipher, entropy, 32)
}
