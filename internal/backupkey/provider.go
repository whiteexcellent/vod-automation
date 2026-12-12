// Package backupkey protects an explicitly supplied, independently recoverable
// backup key. It is separate from provider OAuth credentials. No automatic
// provisioning, plaintext key file, generation or fallback is supported.
package backupkey

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"strings"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/backupschedule"
)

var (
	ErrUnsupported = errors.New("native protected backup key provider unavailable on this platform")
	ErrBinding     = errors.New("invalid or mismatched independent backup key binding")
	ErrUnavailable = errors.New("protected backup key unavailable; explicit recovery required")
	ErrProvision   = errors.New("protected backup key provisioning failed or uncertain; inspect exact store, do not overwrite")
)

const refPrefix = "bk1-"

func validToken(s string) bool {
	if len(s) == 0 || len(s) > 128 {
		return false
	}
	for _, b := range []byte(s) {
		if !(b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' || b == '-' || b == '_') {
			return false
		}
	}
	return true
}

func validDataID(s string) bool {
	if len(s) != 32 || s == strings.Repeat("0", 32) {
		return false
	}
	b, err := hex.DecodeString(s)
	return err == nil && hex.EncodeToString(b) == s
}

// Reference is a nonsecret, domain-separated commitment to a caller-supplied
// high-entropy 32-byte random key and independent installation/data identity.
// The same reference cannot be silently reprovisioned with a different key.
// Entropy and possession of an independent recovery copy remain the caller's
// responsibility. Never use passwords or low-entropy material.
func Reference(installation, data string, key []byte) (string, error) {
	if !validToken(installation) || !validDataID(data) || len(key) != 32 {
		return "", ErrBinding
	}
	h := sha256.New()
	h.Write([]byte("vod-automation/backup-key-reference/v1\x00" + installation + "\x00" + data + "\x00"))
	h.Write(key)
	return refPrefix + hex.EncodeToString(h.Sum(nil)), nil
}

// IsCommittedReference reserves the entire prefix, including malformed refs.
// Such refs must always be checked even when a raw pipe is used for recovery.
func IsCommittedReference(ref string) bool { return strings.HasPrefix(ref, refPrefix) }

func ValidCommittedReference(ref string) bool {
	if len(ref) != len(refPrefix)+64 || !IsCommittedReference(ref) {
		return false
	}
	digest := ref[len(refPrefix):]
	raw, err := hex.DecodeString(digest)
	return err == nil && hex.EncodeToString(raw) == digest
}

func MatchesReference(installation, data, ref string, key []byte) bool {
	want, err := Reference(installation, data, key)
	return err == nil && subtle.ConstantTimeCompare([]byte(want), []byte(ref)) == 1
}

type Binding struct {
	InstallationID, DataID, KeyRef          string
	Directory, Journal, Source, Destination string
	Mode                                    backupschedule.Mode
}

func (b Binding) Validate() error {
	c := backupschedule.Config{Enabled: true, InstallationID: b.InstallationID, DataID: b.DataID, Revision: 1,
		Interval: time.Minute, NextDueUTC: time.Unix(0, 0).UTC(), Mode: b.Mode, SourceDir: b.Source,
		DestinationDir: b.Destination, KeyRef: b.KeyRef, MaxVerified: 1}
	if c.Validate() != nil || !validDataID(b.DataID) || !ValidCommittedReference(b.KeyRef) {
		return ErrBinding
	}
	if backupschedule.CheckProtectedKeyLocation(b.Directory, b.Journal, b.Source, b.Destination) != nil {
		return ErrBinding
	}
	return nil
}

// Policy-only schedule revisions do not change this binding. Native canonical
// path checks independently reject aliases; case/spelling changes here fail
// closed. The protected blob is not portable and is not a recovery copy.
func (b Binding) entropy() [32]byte {
	return sha256.Sum256([]byte("vod-automation/protected-backup-key/v1\x00" +
		strings.Join([]string{b.InstallationID, b.DataID, b.KeyRef, b.Directory, b.Journal, b.Source, b.Destination, string(b.Mode)}, "\x00")))
}

// Supported is platform capability only, never evidence of provisioning.
func Supported() bool { return nativeSupported() }

// Backend describes only the native capability, not successful key access.
func Backend() string {
	if !Supported() {
		return "unsupported"
	}
	return nativeBackend()
}

// Provision is explicit and no-replace. The key is caller-owned and never
// retained here. Native protection is bound to the same OS account.
func Provision(ctx context.Context, b Binding, key []byte) error {
	if ctx == nil || b.Validate() != nil || !MatchesReference(b.InstallationID, b.DataID, b.KeyRef, key) {
		return ErrBinding
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if !Supported() {
		return ErrUnsupported
	}
	cipher, err := nativeProtect(ctx, key, b.entropy())
	if err != nil {
		return ErrProvision
	}
	// Verify the native account capability and exact key before publication.
	plain, err := nativeUnprotect(ctx, cipher, b.entropy())
	defer clear(plain)
	if err != nil || subtle.ConstantTimeCompare(plain, key) != 1 {
		return ErrProvision
	}
	raw := append([]byte(backupschedule.ProtectedKeyMagic), cipher...)
	if err := backupschedule.CreateProtectedKeyRecord(ctx, b.Directory, b.Journal, b.Source, b.Destination, raw); err != nil {
		return errors.Join(ErrProvision, err)
	}
	loaded, err := Load(ctx, b)
	defer clear(loaded)
	if err != nil || subtle.ConstantTimeCompare(loaded, key) != 1 {
		return ErrProvision
	}
	return nil
}

// Load decrypts the exact bound record once. The caller owns the returned key
// bytes and must clear them promptly. Missing/corrupt/unreadable data never
// generates a new key or falls back to another credential store.
func Load(ctx context.Context, b Binding) ([]byte, error) {
	if ctx == nil || b.Validate() != nil {
		return nil, ErrBinding
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !Supported() {
		return nil, ErrUnsupported
	}
	raw, err := backupschedule.ReadProtectedKeyRecord(ctx, b.Directory, b.Journal, b.Source, b.Destination)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, ErrUnavailable
	}
	key, err := nativeUnprotect(ctx, raw[len(backupschedule.ProtectedKeyMagic):], b.entropy())
	if ctx.Err() != nil {
		clear(key)
		return nil, ctx.Err()
	}
	if err != nil || !MatchesReference(b.InstallationID, b.DataID, b.KeyRef, key) {
		clear(key)
		return nil, ErrUnavailable
	}
	return key, nil
}
