//go:build windows

package oauth

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"unsafe"
)

const (
	maxProtectedPlaintext   = 64 << 10
	maxProtectedCiphertext  = 256 << 10
	cryptProtectUIForbidden = 1
	moveFileReplaceExisting = 1
	moveFileWriteThrough    = 8
)

var tokenFileMagic = []byte("VODDPAPI1\n")
var (
	kernel32           = syscall.NewLazyDLL("kernel32.dll")
	getSystemDirectory = kernel32.NewProc("GetSystemDirectoryW")
	localFree          = kernel32.NewProc("LocalFree")
	moveFileEx         = kernel32.NewProc("MoveFileExW")
)

type dataBlob struct {
	size uint32
	data *byte
}

type dpapiStore struct {
	path               string
	entropy            [32]byte
	mu                 sync.Mutex
	protect, unprotect *syscall.LazyProc
}

// NewDPAPIBytesStore protects up to 64 KiB with current-user Windows DPAPI.
// Its encrypted data is bound to the absolute file path to prevent accidental
// cross-job/account swaps. Use stable, distinct app-data paths, and never put
// these files in the repository. Moving one to a different path prevents reading it.
func NewDPAPIBytesStore(path string) (BytesStore, error) {
	if strings.TrimSpace(path) == "" {
		return nil, errors.New("oauth: token file path required")
	}
	path, err := filepath.Abs(path)
	if err != nil {
		return nil, errors.New("oauth: invalid token file path")
	}
	// Load Crypt32 explicitly from System32 to avoid searching the app directory.
	buf := make([]uint16, 32768)
	n, _, _ := getSystemDirectory.Call(uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
	if n == 0 || n >= uintptr(len(buf)) {
		return nil, errors.New("oauth: could not locate Windows system directory")
	}
	dir := syscall.UTF16ToString(buf[:int(n)])
	dll := syscall.NewLazyDLL(filepath.Join(dir, "crypt32.dll"))
	protect := dll.NewProc("CryptProtectData")
	unprotect := dll.NewProc("CryptUnprotectData")
	if protect.Find() != nil || unprotect.Find() != nil {
		return nil, errors.New("oauth: Windows DPAPI unavailable")
	}
	entropy := sha256.Sum256([]byte("vod-automation/dpapi/v1\x00" + strings.ToLower(filepath.Clean(path))))
	return &dpapiStore{path: path, entropy: entropy, protect: protect, unprotect: unprotect}, nil
}

func (s *dpapiStore) transform(proc *syscall.LazyProc, input []byte, maxOutput int) ([]byte, error) {
	if len(input) == 0 {
		return nil, errors.New("oauth: empty DPAPI input")
	}
	in := dataBlob{size: uint32(len(input)), data: &input[0]}
	entropy := dataBlob{size: uint32(len(s.entropy)), data: &s.entropy[0]}
	var out dataBlob
	// Both CryptProtectData and CryptUnprotectData accept seven arguments;
	// the optional second argument (description/output description) is NULL.
	ok, _, _ := proc.Call(uintptr(unsafe.Pointer(&in)), 0, uintptr(unsafe.Pointer(&entropy)), 0, 0, cryptProtectUIForbidden, uintptr(unsafe.Pointer(&out)))
	runtime.KeepAlive(input)
	runtime.KeepAlive(s)
	if out.data != nil {
		defer localFree.Call(uintptr(unsafe.Pointer(out.data)))
	}
	if ok == 0 || out.data == nil || out.size == 0 || uint64(out.size) > uint64(maxOutput) {
		return nil, errors.New("oauth: Windows DPAPI operation failed")
	}
	view := unsafe.Slice(out.data, int(out.size))
	result := append([]byte(nil), view...)
	clear(view)
	return result, nil
}

func (s *dpapiStore) Load(ctx context.Context) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	f, err := os.Open(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrNoProtectedData
	}
	if err != nil {
		return nil, errors.New("oauth: reading protected data failed")
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return nil, errors.New("oauth: invalid protected data file")
	}
	limit := int64(maxProtectedCiphertext + len(tokenFileMagic))
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil || int64(len(b)) > limit || !bytes.HasPrefix(b, tokenFileMagic) {
		return nil, errors.New("oauth: invalid protected data file")
	}
	return s.transform(s.unprotect, b[len(tokenFileMagic):], maxProtectedPlaintext)
}

func (s *dpapiStore) Save(ctx context.Context, plain []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(plain) == 0 || len(plain) > maxProtectedPlaintext {
		return errors.New("oauth: protected data must be between 1 byte and 64 KiB")
	}
	ciphertext, err := s.transform(s.protect, plain, maxProtectedCiphertext)
	if err != nil {
		return err
	}
	dir := filepath.Dir(s.path)
	if err = os.MkdirAll(dir, 0700); err != nil {
		return errors.New("oauth: creating protected token directory failed")
	}
	f, err := os.CreateTemp(dir, ".oauth-encrypted-*")
	if err != nil {
		return errors.New("oauth: creating protected token file failed")
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	defer f.Close()
	if _, err = f.Write(tokenFileMagic); err != nil {
		return errors.New("oauth: writing protected token failed")
	}
	if _, err = f.Write(ciphertext); err != nil {
		return errors.New("oauth: writing protected token failed")
	}
	if err = f.Sync(); err != nil {
		return errors.New("oauth: flushing protected token failed")
	}
	if err = f.Close(); err != nil {
		return errors.New("oauth: closing protected token failed")
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	// Rename a fully written encrypted file on the same volume. No plaintext
	// file is created, and a failed replacement leaves the old token intact.
	from, err := syscall.UTF16PtrFromString(tmp)
	if err != nil {
		return errors.New("oauth: invalid protected token file path")
	}
	to, err := syscall.UTF16PtrFromString(s.path)
	if err != nil {
		return errors.New("oauth: invalid protected token file path")
	}
	ok, _, _ := moveFileEx.Call(uintptr(unsafe.Pointer(from)), uintptr(unsafe.Pointer(to)), moveFileReplaceExisting|moveFileWriteThrough)
	runtime.KeepAlive(from)
	runtime.KeepAlive(to)
	if ok == 0 {
		return errors.New("oauth: replacing protected token failed")
	}
	return nil
}

func (s *dpapiStore) Delete(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := os.Remove(s.path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return errors.New("oauth: deleting protected token failed")
	}
	return nil
}
