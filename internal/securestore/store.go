// Package securestore implements opt-in, small encrypted credential files.
// The file backend is Linux-only. It requires an explicitly provisioned
// 32-byte key file and never creates one implicitly.
package securestore

import (
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"
)

const MaxPlaintext = 64 << 10

var (
	ErrNoProtectedData = errors.New("securestore: no protected data")
	ErrUnsupported     = errors.New("securestore: Linux file backend unavailable")
	ErrInvalidConfig   = errors.New("securestore: invalid configuration")
	ErrUnsafePath      = errors.New("securestore: unsafe path or file ownership/permissions")
	ErrKeyUnavailable  = errors.New("securestore: explicit key file unavailable or invalid")
	ErrIntegrity       = errors.New("securestore: encrypted record authentication failed")
	ErrSize            = errors.New("securestore: data must contain 1 to 65536 bytes")
	ErrAlreadyExists   = errors.New("securestore: key file already exists")
	ErrIO              = errors.New("securestore: file operation failed")
	// The rename or unlink has happened, but directory fsync failed.
	// A caller must reconcile by reading the store; do not blindly retry
	// a downstream operation with external side effects.
	ErrDurability = errors.New("securestore: change applied but durability is uncertain")
)

// Config binds the ciphertext to its exact canonical absolute path and an
// application-selected stable account/job identity. KeyFile contains exactly
// 32 raw bytes, not hex or base64. Both parent directories must already exist
// and be private to the current Linux effective user.
type Config struct {
	KeyFile string
	File    string
	Account string
}

// Store serializes operations through this instance. Applications must
// coordinate multiple Store instances/processes using the same file.
type Store struct {
	cfg Config
	mu  sync.Mutex
}

func validText(s string, max int) bool {
	return s != "" && len(s) <= max && utf8.ValidString(s) &&
		strings.IndexFunc(s, unicode.IsControl) < 0
}

func validPath(path string) bool {
	if !validText(path, 4095) || !filepath.IsAbs(path) || filepath.Clean(path) != path ||
		filepath.Dir(path) == path {
		return false
	}
	for _, part := range strings.Split(filepath.ToSlash(path), "/") {
		if strings.EqualFold(part, ".legacy-local") {
			return false
		}
	}
	return true
}

func validConfig(c Config) bool {
	return validPath(c.KeyFile) && validPath(c.File) && c.KeyFile != c.File &&
		validText(c.Account, 256) && strings.TrimSpace(c.Account) == c.Account
}
