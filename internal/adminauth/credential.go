// Package adminauth contains isolated, local-only admin authentication
// primitives. It neither opens a listener nor persists credentials.
package adminauth

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"unicode/utf8"
)

const (
	RecordSchema   = 1
	TokenBytes     = 32
	TokenLength    = 43
	MaxRecordBytes = 512
)

var (
	ErrInvalid      = errors.New("invalid admin authentication configuration")
	ErrUnauthorized = errors.New("admin authentication required")
	ErrBoundary     = errors.New("admin request boundary rejected")
	ErrCSRF         = errors.New("admin request authorization rejected")
	ErrRateLimited  = errors.New("admin request rate limited")
	ErrCapacity     = errors.New("admin session capacity reached")
	ErrUnavailable  = errors.New("admin authentication unavailable")
)

// Secret contains a generated high-entropy credential or token. Formatting,
// JSON and structured logging redact it. Reveal is exclusively for explicit
// trusted enrollment display or authenticated transport. Do not persist its
// return value in application configuration or log it.
type Secret struct {
	raw   [TokenBytes]byte
	valid bool
}

func (s Secret) Reveal() string {
	if !s.valid {
		return ""
	}
	return base64.RawURLEncoding.EncodeToString(s.raw[:])
}

func (Secret) String() string               { return "[REDACTED]" }
func (Secret) GoString() string             { return "[REDACTED]" }
func (Secret) MarshalJSON() ([]byte, error) { return []byte(`"[REDACTED]"`), nil }
func (Secret) LogValue() slog.Value         { return slog.StringValue("[REDACTED]") }
func (Secret) Format(f fmt.State, _ rune)   { _, _ = f.Write([]byte("[REDACTED]")) }

func newSecret() (Secret, error) {
	var s Secret
	if _, err := rand.Read(s.raw[:]); err != nil {
		return Secret{}, ErrUnavailable
	}
	s.valid = true
	return s, nil
}

func (s Secret) digest() [sha256.Size]byte {
	return sha256.Sum256(s.raw[:])
}

// Only canonical unpadded base64url of exactly 32 random bytes is accepted.
// This is intentionally not a human-password authentication scheme.
func tokenDigest(raw string) ([sha256.Size]byte, bool) {
	var zero [sha256.Size]byte
	if len(raw) != TokenLength {
		return zero, false
	}
	decoded, err := base64.RawURLEncoding.Strict().DecodeString(raw)
	if err != nil || len(decoded) != TokenBytes {
		return zero, false
	}
	if base64.RawURLEncoding.EncodeToString(decoded) != raw {
		return zero, false
	}
	return sha256.Sum256(decoded), true
}

func equalDigest(a, b [sha256.Size]byte) bool {
	return subtle.ConstantTimeCompare(a[:], b[:]) == 1
}

// CredentialRecord is the sole persistable credential verifier. It contains
// no plaintext credential, but must be integrity-protected by the caller.
// Never load a record from an untrusted request or permit client selection.
type CredentialRecord struct {
	Schema         int    `json:"schema"`
	Generation     uint64 `json:"generation"`
	VerifierSHA256 string `json:"verifier_sha256"`
}

func (CredentialRecord) String() string       { return "[ADMIN RECORD REDACTED]" }
func (CredentialRecord) GoString() string     { return "[ADMIN RECORD REDACTED]" }
func (CredentialRecord) LogValue() slog.Value { return slog.StringValue("[ADMIN RECORD REDACTED]") }
func (CredentialRecord) Format(f fmt.State, _ rune) {
	_, _ = f.Write([]byte("[ADMIN RECORD REDACTED]"))
}

// MatchesSecret verifies a just-generated credential against its committed
// record without disclosing plaintext to an offline enrollment adapter.
func (r CredentialRecord) MatchesSecret(s Secret) bool {
	digest, err := verifier(r)
	return err == nil && s.valid && equalDigest(digest, s.digest())
}

// DecodeRecord validates a small, exact schema from trusted storage.
// Duplicate/aliased/unknown/missing fields are rejected before unmarshalling.
// This does not establish filesystem ownership, integrity or CAS semantics.
func DecodeRecord(raw []byte) (CredentialRecord, error) {
	if len(raw) == 0 || len(raw) > MaxRecordBytes || !utf8.Valid(raw) {
		return CredentialRecord{}, ErrInvalid
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	start, err := d.Token()
	if err != nil || start != json.Delim('{') {
		return CredentialRecord{}, ErrInvalid
	}
	seen := map[string]bool{}
	for d.More() {
		t, err := d.Token()
		name, ok := t.(string)
		if err != nil || !ok || seen[name] {
			return CredentialRecord{}, ErrInvalid
		}
		switch name {
		case "schema", "generation", "verifier_sha256":
		default:
			return CredentialRecord{}, ErrInvalid
		}
		seen[name] = true
		var value json.RawMessage
		if err = d.Decode(&value); err != nil || bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
			return CredentialRecord{}, ErrInvalid
		}
	}
	end, err := d.Token()
	if err != nil || end != json.Delim('}') || len(seen) != 3 || d.Decode(new(any)) != io.EOF {
		return CredentialRecord{}, ErrInvalid
	}
	var record CredentialRecord
	if err = json.Unmarshal(raw, &record); err != nil {
		return CredentialRecord{}, ErrInvalid
	}
	if _, err = verifier(record); err != nil {
		return CredentialRecord{}, err
	}
	return record, nil
}

func verifier(record CredentialRecord) ([sha256.Size]byte, error) {
	var digest [sha256.Size]byte
	if record.Schema != RecordSchema || record.Generation == 0 ||
		len(record.VerifierSHA256) != sha256.Size*2 ||
		record.VerifierSHA256 != strings.ToLower(record.VerifierSHA256) {
		return digest, ErrInvalid
	}
	n, err := hex.Decode(digest[:], []byte(record.VerifierSHA256))
	if err != nil || n != sha256.Size || digest == ([sha256.Size]byte{}) {
		return [sha256.Size]byte{}, ErrInvalid
	}
	return digest, nil
}

func generateRecord(generation uint64) (CredentialRecord, Secret, error) {
	s, err := newSecret()
	if err != nil {
		return CredentialRecord{}, Secret{}, err
	}
	digest := s.digest()
	return CredentialRecord{
		Schema: RecordSchema, Generation: generation,
		VerifierSHA256: hex.EncodeToString(digest[:]),
	}, s, nil
}

// Enroll generates the first credential and its verifier. This is a pure
// trusted-local-setup primitive, NOT a proof of local identity or an endpoint.
// Integration MUST serialize enrollment and atomically create a missing
// record under OS-protected storage before exposing the one-time credential.
func Enroll() (CredentialRecord, Secret, error) {
	return generateRecord(1)
}

// RotateCredential creates a replacement verifier and generated credential.
// The trusted local caller must compare-and-swap the current persisted record,
// close the old manager, and initialize a new manager from the committed
// record. Never expose this as unauthenticated HTTP enrollment/recovery.
func RotateCredential(current CredentialRecord) (CredentialRecord, Secret, error) {
	old, err := verifier(current)
	if err != nil || current.Generation == ^uint64(0) {
		return CredentialRecord{}, Secret{}, ErrInvalid
	}
	next, s, err := generateRecord(current.Generation + 1)
	if err != nil {
		return CredentialRecord{}, Secret{}, err
	}
	if equalDigest(old, s.digest()) {
		return CredentialRecord{}, Secret{}, ErrUnavailable
	}
	return next, s, nil
}
