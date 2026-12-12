package adminauth

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"
)

const (
	storeSchema  = 1
	maxStoreFile = 1024
	lockName     = "auth.lock"
	latchName    = "enrolled.json"
	recordName   = "record.json"
	anchorName   = "anchor.json"
	intentName   = "intent.json"
	tempName     = "write.tmp"
)

var (
	ErrStoreUnsupported = errors.New("admin verifier storage unsupported")
	ErrStoreUnsafe      = errors.New("unsafe admin verifier storage")
	ErrStoreBusy        = errors.New("admin verifier storage in use")
	ErrStoreReview      = errors.New("admin verifier storage requires offline review")
	ErrStoreConflict    = errors.New("admin verifier compare-and-swap conflict")
	ErrNotEnrolled      = errors.New("admin verifier is not enrolled")
	ErrStoreIO          = errors.New("admin verifier storage operation failed")
	ErrStoreDurability  = errors.New("admin verifier durability uncertain")
)

// StoreConfig binds one explicitly provisioned, pre-existing private auth
// directory to one exact pre-existing data directory and stable database ID.
// Both paths must be canonical, disjoint, local and installation-owned.
// The caller supplies the trusted DataID, never a request parameter.
type StoreConfig struct {
	Root    string
	DataDir string
	DataID  string
}

type StoreState string

const (
	StoreEmpty       StoreState = "empty"
	StoreReady       StoreState = "ready"
	StorePending     StoreState = "pending"
	StoreNeedsReview StoreState = "needs_review"
)

type StoreStatus struct {
	State       StoreState
	Generation  uint64
	Recoverable bool
	Reason      string
}

type storedRecord struct {
	Schema     int              `json:"schema"`
	Binding    string           `json:"binding"`
	Credential CredentialRecord `json:"credential"`
}
type storedAnchor struct {
	Schema       int    `json:"schema"`
	Binding      string `json:"binding"`
	Generation   uint64 `json:"generation"`
	RecordSHA256 string `json:"record_sha256"`
}
type storedIntent struct {
	Schema  int           `json:"schema"`
	Binding string        `json:"binding"`
	Prior   *storedAnchor `json:"prior"`
	Next    storedAnchor  `json:"next"`
}
type storedLatch struct {
	Schema  int    `json:"schema"`
	Binding string `json:"binding"`
}

// Internal native contract: exclusive cross-process lock held for lifetime;
// all filesystem operations verify the pinned directory and native file
// identity/ownership before use. Publication never follows aliases.
type verifierBackend interface {
	check() error
	names() ([]string, error)
	read(string) ([]byte, error)
	publish(string, []byte, bool) error
	close() error
}

type VerifierStore struct {
	mu        sync.Mutex
	self      *VerifierStore
	backend   verifierBackend
	binding   string
	uncertain bool
}

func (*VerifierStore) Format(f fmt.State, _ rune) {
	_, _ = f.Write([]byte("[ADMIN VERIFIER STORE REDACTED]"))
}

func digestHex(b []byte) string {
	d := sha256.Sum256(b)
	return hex.EncodeToString(d[:])
}
func validHex(s string, n int) bool {
	if len(s) != 2*n || s != strings.ToLower(s) {
		return false
	}
	b, err := hex.DecodeString(s)
	return err == nil && len(b) == n
}
func safeStorePath(p string) bool {
	if len(p) == 0 || len(p) > 4095 || !utf8.ValidString(p) || !filepath.IsAbs(p) ||
		filepath.Clean(p) != p || filepath.Dir(p) == p || strings.ContainsAny(p, "?#") ||
		strings.Contains(strings.TrimPrefix(p, filepath.VolumeName(p)), ":") ||
		strings.IndexFunc(p, unicode.IsControl) >= 0 {
		return false
	}
	parts := strings.Split(filepath.ToSlash(p), "/")
	if len(parts) > 64 {
		return false
	}
	for _, part := range parts {
		if strings.EqualFold(part, ".legacy-local") || strings.HasSuffix(part, ".") ||
			strings.HasSuffix(part, " ") {
			return false
		}
	}
	return true
}
func containsPath(parent, child string) bool {
	rel, err := filepath.Rel(parent, child)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}
func validStoreConfig(c StoreConfig) bool {
	return safeStorePath(c.Root) && safeStorePath(c.DataDir) && validHex(c.DataID, 16) &&
		c.DataID != strings.Repeat("0", 32) && !containsPath(c.Root, c.DataDir) && !containsPath(c.DataDir, c.Root)
}

// ValidateStoreConfig checks syntax only; it confers no filesystem or OS
// authority. Offline callers must still verify native identity and lock Core.
func ValidateStoreConfig(c StoreConfig) error {
	if !validStoreConfig(c) {
		return ErrInvalid
	}
	return nil
}

// NativeStoreAvailability is a side-effect-free platform gate for startup.
// A nil result means only that a native backend is implemented; it is not
// proof that any particular installation path, record or enrollment is safe.
// OpenStore must still perform all native checks before granting authority.
func NativeStoreAvailability() error { return nativeStoreAvailability() }

// OpenStore never creates a directory or credential. It holds the native
// store lock until Close; first open may exclusively create the empty lock.
// The caller must ALSO hold the Core instance lock on DataDir (including
// during offline enrollment/rotation). No cross-store runtime activation.
func OpenStore(ctx context.Context, cfg StoreConfig) (*VerifierStore, error) {
	if ctx == nil || !validStoreConfig(cfg) {
		return nil, ErrInvalid
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	b, identity, err := openVerifierBackend(cfg)
	if err != nil {
		return nil, err
	}
	return bindVerifierStore(ctx, cfg, b, identity)
}

func bindVerifierStore(ctx context.Context, cfg StoreConfig, b verifierBackend, identity string) (*VerifierStore, error) {
	if err := ctx.Err(); err != nil {
		_ = b.close()
		return nil, err
	}
	raw, _ := json.Marshal(struct {
		Schema   int
		Identity string
		DataID   string
	}{storeSchema, identity, cfg.DataID})
	s := &VerifierStore{backend: b, binding: digestHex(raw)}
	s.self = s
	return s, nil
}

func (s *VerifierStore) lock(ctx context.Context) error {
	if s == nil || s.self != s || ctx == nil {
		return ErrInvalid
	}
	s.mu.Lock()
	if s.backend == nil || s.uncertain {
		s.mu.Unlock()
		return ErrStoreReview
	}
	if err := ctx.Err(); err != nil {
		s.mu.Unlock()
		return err
	}
	if err := s.backend.check(); err != nil {
		s.mu.Unlock()
		return err
	}
	return nil
}
func (s *VerifierStore) Close() error {
	if s == nil || s.self != s {
		return ErrInvalid
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.backend == nil {
		return nil
	}
	b := s.backend
	s.backend = nil
	return b.close()
}

// Exact canonical JSON bytes are the storage format; no unknown, duplicate,
// alias, whitespace, trailing, null-substitution or ambiguous fields can
// survive the re-encode comparison. These are app-owned files, not input
// JSON interchange.
func canonical(v any) []byte { b, _ := json.Marshal(v); return b }
func decodeCanonical(raw []byte, v any) bool {
	if len(raw) == 0 || len(raw) > maxStoreFile || json.Unmarshal(raw, v) != nil {
		return false
	}
	return string(raw) == string(canonical(v))
}
func (s *VerifierStore) goodAnchor(a storedAnchor) bool {
	return a.Schema == storeSchema && a.Binding == s.binding && a.Generation > 0 && validHex(a.RecordSHA256, 32)
}
func (s *VerifierStore) anchorFor(r storedRecord) storedAnchor {
	return storedAnchor{storeSchema, s.binding, r.Credential.Generation, digestHex(canonical(r))}
}

type storeEvidence struct {
	status    StoreStatus
	record    storedRecord
	intent    storedIntent
	hasAnchor bool
	anchor    storedAnchor
}

func badEvidence(reason string) (storeEvidence, error) {
	return storeEvidence{status: StoreStatus{State: StoreNeedsReview, Reason: reason}}, ErrStoreReview
}

// inspectLocked never manufactures an old valid state from pending evidence.
func (s *VerifierStore) inspectLocked(ctx context.Context) (storeEvidence, error) {
	if err := ctx.Err(); err != nil {
		return storeEvidence{}, err
	}
	names, err := s.backend.names()
	if err != nil {
		if errors.Is(err, ErrStoreReview) {
			return badEvidence("layout")
		}
		return storeEvidence{}, err
	}
	seen := map[string]bool{}
	for _, name := range names {
		switch name {
		case lockName, latchName, recordName, anchorName, intentName:
			if seen[name] {
				return badEvidence("layout")
			}
			seen[name] = true
		default:
			return badEvidence("unexpected_entry")
		}
	}
	if !seen[lockName] {
		return badEvidence("missing_lock")
	}
	if len(seen) == 1 {
		return storeEvidence{status: StoreStatus{State: StoreEmpty}}, nil
	}
	if !seen[latchName] || !seen[intentName] || !seen[recordName] {
		return badEvidence("incomplete_enrollment_or_rotation")
	}
	var latch storedLatch
	var out storeEvidence
	load := func(name string, v any) bool {
		raw, e := s.backend.read(name)
		return e == nil && decodeCanonical(raw, v)
	}
	if !load(latchName, &latch) || latch != (storedLatch{storeSchema, s.binding}) ||
		!load(intentName, &out.intent) || out.intent.Schema != storeSchema || out.intent.Binding != s.binding ||
		!s.goodAnchor(out.intent.Next) || !load(recordName, &out.record) ||
		out.record.Schema != storeSchema || out.record.Binding != s.binding {
		return badEvidence("invalid_record_binding")
	}
	if _, err = verifier(out.record.Credential); err != nil {
		return badEvidence("invalid_credential")
	}
	p := out.intent.Prior
	if p == nil {
		if out.intent.Next.Generation != 1 {
			return badEvidence("intent_order")
		}
	} else if !s.goodAnchor(*p) || p.Generation == ^uint64(0) || out.intent.Next.Generation != p.Generation+1 ||
		p.RecordSHA256 == out.intent.Next.RecordSHA256 {
		return badEvidence("intent_order")
	}
	if s.anchorFor(out.record) != out.intent.Next {
		return badEvidence("record_not_exact_new_intent")
	}
	out.hasAnchor = seen[anchorName]
	if out.hasAnchor {
		if !load(anchorName, &out.anchor) || !s.goodAnchor(out.anchor) {
			return badEvidence("invalid_anchor")
		}
		if out.anchor == out.intent.Next {
			out.status = StoreStatus{State: StoreReady, Generation: out.anchor.Generation}
		} else if p != nil && out.anchor == *p {
			out.status = StoreStatus{State: StorePending, Generation: out.intent.Next.Generation, Recoverable: true, Reason: "anchor_not_advanced"}
		} else {
			return badEvidence("anchor_mismatch")
		}
	} else if p == nil {
		out.status = StoreStatus{State: StorePending, Generation: 1, Recoverable: true, Reason: "initial_anchor_missing"}
	} else {
		return badEvidence("anchor_missing")
	}
	if err = ctx.Err(); err != nil {
		return storeEvidence{}, err
	}
	if err = s.backend.check(); err != nil {
		return storeEvidence{}, err
	}
	return out, nil
}

func (s *VerifierStore) Inspect(ctx context.Context) (StoreStatus, error) {
	if err := s.lock(ctx); err != nil {
		return StoreStatus{}, err
	}
	defer s.mu.Unlock()
	e, err := s.inspectLocked(ctx)
	return e.status, err
}
func (s *VerifierStore) Load(ctx context.Context) (CredentialRecord, error) {
	if err := s.lock(ctx); err != nil {
		return CredentialRecord{}, err
	}
	defer s.mu.Unlock()
	e, err := s.inspectLocked(ctx)
	if err != nil {
		return CredentialRecord{}, err
	}
	if e.status.State == StoreEmpty {
		return CredentialRecord{}, ErrNotEnrolled
	}
	if e.status.State != StoreReady {
		return CredentialRecord{}, ErrStoreReview
	}
	return e.record.Credential, nil
}

func (s *VerifierStore) write(ctx context.Context, name string, v any, replace bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	raw := canonical(v)
	if len(raw) > maxStoreFile {
		return ErrInvalid
	}
	// After any attempted publication with an error, the instance cannot
	// continue or reveal credentials. Close/reopen under the same lock
	// protocol and explicitly inspect/reconcile preserved evidence.
	if err := s.backend.publish(name, raw, replace); err != nil {
		s.uncertain = true
		return err
	}
	got, err := s.backend.read(name)
	if err != nil || string(got) != string(raw) {
		s.uncertain = true
		return ErrStoreReview
	}
	if err = ctx.Err(); err != nil {
		s.uncertain = true
		return err
	}
	return nil
}
func (s *VerifierStore) commit(ctx context.Context, record CredentialRecord, prior *storedAnchor) (CredentialRecord, error) {
	r := storedRecord{storeSchema, s.binding, record}
	a := s.anchorFor(r)
	intent := storedIntent{storeSchema, s.binding, prior, a}
	replace := prior != nil
	if !replace {
		if err := s.write(ctx, latchName, storedLatch{storeSchema, s.binding}, false); err != nil {
			return CredentialRecord{}, err
		}
	}
	for _, step := range []struct {
		name  string
		value any
	}{
		{intentName, intent}, {recordName, r}, {anchorName, a},
	} {
		if err := s.write(ctx, step.name, step.value, replace); err != nil {
			s.uncertain = true
			return CredentialRecord{}, err
		}
	}
	e, err := s.inspectLocked(ctx)
	if err != nil || e.status.State != StoreReady || e.record.Credential != record {
		s.uncertain = true
		if err != nil {
			return CredentialRecord{}, err
		}
		return CredentialRecord{}, ErrStoreReview
	}
	return record, nil
}

// EnrollExclusive is only for an explicitly authorized offline setup. It
// never overwrites prior enrollment evidence. Return the secret only after
// all durable publications and exact readback succeed.
func (s *VerifierStore) EnrollExclusive(ctx context.Context) (CredentialRecord, Secret, error) {
	if err := s.lock(ctx); err != nil {
		return CredentialRecord{}, Secret{}, err
	}
	defer s.mu.Unlock()
	e, err := s.inspectLocked(ctx)
	if err != nil {
		return CredentialRecord{}, Secret{}, err
	}
	if e.status.State != StoreEmpty {
		return CredentialRecord{}, Secret{}, ErrStoreConflict
	}
	r, secret, err := Enroll()
	if err != nil {
		return CredentialRecord{}, Secret{}, err
	}
	r, err = s.commit(ctx, r, nil)
	if err != nil {
		return CredentialRecord{}, Secret{}, err
	}
	return r, secret, nil
}

// RotateCAS requires the complete exact previously loaded record, not just
// its generation. No old verifier is restored after an uncertain operation.
func (s *VerifierStore) RotateCAS(ctx context.Context, expected CredentialRecord) (CredentialRecord, Secret, error) {
	if _, err := verifier(expected); err != nil {
		return CredentialRecord{}, Secret{}, err
	}
	if err := s.lock(ctx); err != nil {
		return CredentialRecord{}, Secret{}, err
	}
	defer s.mu.Unlock()
	e, err := s.inspectLocked(ctx)
	if err != nil {
		return CredentialRecord{}, Secret{}, err
	}
	if e.status.State != StoreReady {
		return CredentialRecord{}, Secret{}, ErrStoreReview
	}
	if e.record.Credential != expected {
		return CredentialRecord{}, Secret{}, ErrStoreConflict
	}
	r, secret, err := RotateCredential(expected)
	if err != nil {
		return CredentialRecord{}, Secret{}, err
	}
	r, err = s.commit(ctx, r, &e.anchor)
	if err != nil {
		return CredentialRecord{}, Secret{}, err
	}
	return r, secret, nil
}

// Reconcile never generates/reveals credentials or falls back to old state.
// Only an exact already published new record can advance its old/missing
// anchor. The new credential may be lost; authorized offline rotation is
// required after successful reconciliation before relying on it.
func (s *VerifierStore) Reconcile(ctx context.Context) (StoreStatus, error) {
	if err := s.lock(ctx); err != nil {
		return StoreStatus{}, err
	}
	defer s.mu.Unlock()
	e, err := s.inspectLocked(ctx)
	if err != nil {
		return e.status, err
	}
	if e.status.State == StoreReady {
		return e.status, nil
	}
	if e.status.State != StorePending || !e.status.Recoverable {
		return e.status, ErrStoreReview
	}
	if err = s.write(ctx, anchorName, e.intent.Next, e.hasAnchor); err != nil {
		return StoreStatus{}, err
	}
	e, err = s.inspectLocked(ctx)
	if err != nil || e.status.State != StoreReady {
		s.uncertain = true
		if err != nil {
			return e.status, err
		}
		return e.status, ErrStoreReview
	}
	return e.status, nil
}
