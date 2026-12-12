// Package update's offline engine stages one signed candidate into an isolated
// caller-owned workspace. It never executes, extracts, installs or activates it.
package update

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

const (
	OfflineSchema             = 1
	OfflineRootName           = "update-staging"
	OfflineReserveBytes int64 = 64 << 20
	offlineLock               = "update.lock"
	intentFile                = "intent.json"
	manifestRecord            = "manifest.json"
	signatureRecord           = "manifest.sig"
	stagedRecord              = "staged.json"
	rollbackIntent            = "rollback-intent.json"
	rollbackRecord            = "rolled-back.json"
)

var (
	ErrReview = errors.New("offline update evidence requires review")
	ErrReplay = errors.New("offline update transaction already exists")
	ErrBusy   = errors.New("offline update workspace is busy")
	ErrSpace  = errors.New("insufficient free space for offline update")
)

type OfflineInput struct {
	ManifestFile   string
	SignatureFile  string
	TrustedKeyFile string
	PackageFile    string
	CurrentVersion string
}

// Plan contains no local paths or signing credentials. The caller must retain
// this exact reviewed value outside the workspace and supply trusted key data
// again for every inspection/recovery; the journal is never a trust anchor.
type Plan struct {
	Schema         int      `json:"schema"`
	ID             string   `json:"id"`
	CurrentVersion string   `json:"current_version"`
	Manifest       Manifest `json:"manifest"`
	ManifestSHA256 string   `json:"manifest_sha256"`
	SignerSHA256   string   `json:"signer_sha256"`
}

type OfflineState string

const (
	StateAbsent          OfflineState = "absent"
	StateNeedsReview     OfflineState = "needs_review"
	StateStaged          OfflineState = "staged"
	StateRollbackPending OfflineState = "rollback_pending"
	StateRolledBack      OfflineState = "rolled_back"
)

type Transaction struct {
	Plan                      Plan         `json:"plan"`
	State                     OfflineState `json:"state"`
	Recoverable               bool         `json:"recoverable"`
	Reason                    string       `json:"reason,omitempty"`
	ActivationEvidencePresent bool         `json:"activation_evidence_present"`
}

type signedOffline struct {
	plan     Plan
	raw, sig []byte
}

func shaHex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}
func isSHA(s string) bool {
	b, err := hex.DecodeString(s)
	return err == nil && len(b) == sha256.Size && s == strings.ToLower(s)
}
func planID(p Plan) string {
	// The candidate identity is independent of JSON whitespace. A different
	// signed representation of the same candidate cannot bypass replay fencing.
	b, _ := json.Marshal(struct {
		Schema   int
		Current  string
		Manifest Manifest
		Signer   string
	}{p.Schema, p.CurrentVersion, p.Manifest, p.SignerSHA256})
	return shaHex(b)
}
func validPlan(p Plan) bool {
	return p.Schema == OfflineSchema && p.ID == planID(p) &&
		isSHA(p.ManifestSHA256) && isSHA(p.SignerSHA256) &&
		p.Manifest.Schema == 1 && p.Manifest.OS == runtime.GOOS &&
		runtime.GOARCH == "amd64" && p.Manifest.Arch == runtime.GOARCH &&
		newer(p.Manifest.Version, p.CurrentVersion) && isSHA(p.Manifest.SHA256) &&
		p.Manifest.Bytes > 0 && p.Manifest.Bytes <= maxPackage &&
		validCandidateName(p.Manifest)
}
func validCandidateName(m Manifest) bool {
	prefix := "vod-automation-studio-" + m.Version + "-" + m.OS + "-" + m.Arch
	switch m.OS {
	case "windows":
		return m.File == prefix+"-setup.exe" || m.File == prefix+".zip"
	case "linux":
		return m.File == prefix+".tar.gz"
	default:
		return false
	}
}
func readOfflineInput(ctx context.Context, in OfflineInput) (signedOffline, error) {
	var out signedOffline
	if ctx == nil {
		return out, ErrInvalid
	}
	if err := ctx.Err(); err != nil {
		return out, err
	}
	raw, err := small(in.ManifestFile, 16<<10)
	if err != nil {
		return out, err
	}
	sig, err := small(in.SignatureFile, ed25519.SignatureSize)
	if err != nil {
		return out, err
	}
	key, err := small(in.TrustedKeyFile, ed25519.PublicKeySize)
	if err != nil {
		return out, err
	}
	m, err := verifyManifestBytes(raw, sig, key, filepath.Base(in.PackageFile),
		in.CurrentVersion, runtime.GOOS, runtime.GOARCH)
	if err != nil {
		return out, err
	}
	if err = verifyPackage(ctx, in.PackageFile, m, nil); err != nil {
		return out, err
	}
	p := Plan{Schema: OfflineSchema, CurrentVersion: in.CurrentVersion, Manifest: m,
		ManifestSHA256: shaHex(raw), SignerSHA256: shaHex(key)}
	p.ID = planID(p)
	return signedOffline{plan: p, raw: raw, sig: sig}, nil
}

// PlanOffline is a read-only, complete verification of the candidate for the
// actual running platform and explicitly supplied installed version.
func PlanOffline(ctx context.Context, in OfflineInput) (Plan, error) {
	out, err := readOfflineInput(ctx, in)
	return out.plan, err
}

func trustedPlanKey(ctx context.Context, p Plan, path string) ([]byte, error) {
	if ctx == nil || !validPlan(p) {
		return nil, ErrInvalid
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	key, err := small(path, ed25519.PublicKeySize)
	if err != nil || len(key) != ed25519.PublicKeySize {
		return nil, ErrInvalid
	}
	if shaHex(key) != p.SignerSHA256 {
		return nil, ErrSignature
	}
	return key, nil
}

func transactionName(p Plan) string { return "txn-" + p.ID }

func planRecord(p Plan) []byte {
	b, _ := json.Marshal(p)
	return b
}
func checkpoint(p Plan, state OfflineState) []byte {
	b, _ := json.Marshal(struct {
		Schema int          `json:"schema"`
		ID     string       `json:"id"`
		Plan   string       `json:"plan_sha256"`
		State  OfflineState `json:"state"`
	}{OfflineSchema, p.ID, shaHex(planRecord(p)), state})
	return b
}

func review(p Plan, reason string) (Transaction, error) {
	return Transaction{Plan: p, State: StateNeedsReview, Reason: reason}, ErrReview
}

// safeDir opens the exact local directory, rejecting links/reparse points and
// protected paths. It never creates anything; a workspace must be pre-created.
func safeDir(path string) (*os.Root, error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || protectedPath(path) ||
		strings.ContainsAny(path, "\x00\r\n?#") ||
		strings.Contains(strings.TrimPrefix(path, filepath.VolumeName(path)), ":") || !localVolume(path) {
		return nil, ErrInvalid
	}
	for p := path; ; p = filepath.Dir(p) {
		info, err := os.Lstat(p)
		if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return nil, ErrInvalid
		}
		if filepath.Dir(p) == p {
			break
		}
	}
	r, err := os.OpenRoot(path)
	if err != nil {
		return nil, ErrInvalid
	}
	if err = checkDir(r); err != nil {
		r.Close()
		return nil, err
	}
	return r, nil
}

func checkDir(root *os.Root) error {
	f, err := root.Open(".")
	if err != nil {
		return ErrReview
	}
	defer f.Close()
	before, err := os.Lstat(root.Name())
	opened, statErr := f.Stat()
	if err != nil || statErr != nil || !before.IsDir() || before.Mode()&os.ModeSymlink != 0 ||
		!opened.IsDir() || !os.SameFile(before, opened) || !safeUpdateDirHandle(f, root.Name()) {
		return ErrReview
	}
	return nil
}
func checkFile(root *os.Root, name string, f *os.File) error {
	st, err := root.Lstat(name)
	opened, statErr := f.Stat()
	if err != nil || statErr != nil || !st.Mode().IsRegular() || !opened.Mode().IsRegular() ||
		!os.SameFile(st, opened) || checkLocalHandle(f, filepath.Join(root.Name(), name)) != nil {
		return ErrReview
	}
	return nil
}

func rootEntries(root *os.Root, max int) ([]os.DirEntry, error) {
	f, err := root.Open(".")
	if err != nil {
		return nil, err
	}
	defer f.Close()
	entries, err := f.ReadDir(max + 1)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	if len(entries) > max {
		return nil, ErrReview
	}
	return entries, nil
}

// One transaction per pre-existing dedicated root bounds retained storage and
// prevents replay or parallel candidates. An existing unknown entry fails closed.
func rootLayout(root *os.Root, p Plan) (exists, lock bool, err error) {
	entries, err := rootEntries(root, 2)
	if err != nil {
		return false, false, err
	}
	for _, entry := range entries {
		switch entry.Name() {
		case offlineLock:
			lock = true
			if !entry.Type().IsRegular() {
				return false, false, ErrReview
			}
		case transactionName(p):
			exists = true
			if !entry.IsDir() {
				return false, false, ErrReview
			}
		default:
			return false, false, ErrReview
		}
	}
	return exists, lock, nil
}

func withOfflineRoot(ctx context.Context, path string, p Plan, create bool,
	fn func(*os.Root, bool) (Transaction, error)) (Transaction, error) {
	if ctx == nil || !validPlan(p) || filepath.Base(path) != OfflineRootName {
		return Transaction{}, ErrInvalid
	}
	if err := ctx.Err(); err != nil {
		return Transaction{}, err
	}
	root, err := safeDir(path)
	if err != nil {
		return Transaction{}, err
	}
	defer root.Close()
	exists, lockExists, err := rootLayout(root, p)
	if err != nil {
		return review(p, "workspace_layout")
	}
	if !lockExists && !create {
		if exists {
			return review(p, "missing_workspace_lock")
		}
		return fn(root, false)
	}
	if !lockExists && exists {
		return review(p, "missing_workspace_lock")
	}
	// Open existing lock without truncation or create it exclusively. A
	// competing creator may win; reopen only after checking its identity.
	var lock *os.File
	if create && !lockExists {
		lock, err = root.OpenFile(offlineLock, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
		if errors.Is(err, os.ErrExist) {
			lock, err = root.OpenFile(offlineLock, os.O_RDWR, 0)
		}
	} else {
		lock, err = root.OpenFile(offlineLock, os.O_RDWR, 0)
	}
	if err != nil {
		return review(p, "workspace_lock")
	}
	defer lock.Close()
	if checkFile(root, offlineLock, lock) != nil {
		return review(p, "workspace_lock_identity")
	}
	st, err := lock.Stat()
	if err != nil || st.Size() != 0 {
		return review(p, "workspace_lock_size")
	}
	if err = lockOffline(lock); err != nil {
		return Transaction{}, ErrBusy
	}
	defer unlockOffline(lock)
	if checkDir(root) != nil || checkFile(root, offlineLock, lock) != nil {
		return review(p, "workspace_identity")
	}
	exists, lockExists, err = rootLayout(root, p)
	if err != nil || !lockExists {
		return review(p, "workspace_layout")
	}
	if err = ctx.Err(); err != nil {
		return Transaction{}, err
	}
	if create {
		if err = lock.Sync(); err != nil {
			return review(p, "workspace_lock_sync")
		}
		if err = syncOfflineDir(root); err != nil {
			return review(p, "workspace_lock_sync")
		}
	}
	return fn(root, exists)
}

func openTransaction(root *os.Root, p Plan) (*os.Root, error) {
	if err := checkDir(root); err != nil {
		return nil, err
	}
	info, err := root.Lstat(transactionName(p))
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return nil, ErrReview
	}
	child, err := root.OpenRoot(transactionName(p))
	if err != nil {
		return nil, ErrReview
	}
	if err = checkDir(child); err != nil {
		child.Close()
		return nil, err
	}
	return child, nil
}

func writeNew(ctx context.Context, root *os.Root, name string, write func(io.Writer) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := checkDir(root); err != nil {
		return err
	}
	f, err := root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	if err = checkFile(root, name, f); err == nil {
		err = write(f)
	}
	if err == nil {
		err = ctx.Err()
	}
	if err == nil {
		err = f.Sync()
	}
	if err == nil {
		err = checkFile(root, name, f)
	}
	err = errors.Join(err, f.Close())
	if err != nil {
		return err // preserve incomplete evidence, never truncate or unlink
	}
	if err = syncOfflineDir(root); err != nil {
		return err
	}
	return ctx.Err()
}

func writeRecord(ctx context.Context, root *os.Root, name string, raw []byte) error {
	if err := writeNew(ctx, root, name, func(w io.Writer) error {
		n, err := w.Write(raw)
		if err == nil && n != len(raw) {
			err = io.ErrShortWrite
		}
		return err
	}); err != nil {
		return err
	}
	exact, err := exactRecord(root, name, raw)
	if err != nil || !exact {
		return ErrReview
	}
	return ctx.Err()
}

// Recovery can encounter complete bytes from an interrupted write which
// never reached its original Sync. Flush those exact existing files before
// committing a new receipt; this does not modify their contents.
func syncStagedEvidence(ctx context.Context, root *os.Root, p Plan) error {
	for _, name := range []string{intentFile, manifestRecord, signatureRecord, p.Manifest.File} {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := checkDir(root); err != nil {
			return err
		}
		f, err := root.OpenFile(name, os.O_RDWR, 0)
		if err != nil {
			return err
		}
		if err = checkFile(root, name, f); err == nil {
			err = f.Sync()
		}
		if err == nil {
			err = checkFile(root, name, f)
		}
		if err = errors.Join(err, f.Close()); err != nil {
			return err
		}
	}
	if err := syncOfflineDir(root); err != nil {
		return err
	}
	return ctx.Err()
}

func readRecord(root *os.Root, name string, limit int64) ([]byte, error) {
	st, err := root.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() || st.Size() <= 0 || st.Size() > limit {
		return nil, ErrReview
	}
	f, err := root.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if err = checkFile(root, name, f); err != nil {
		return nil, err
	}
	raw, err := io.ReadAll(io.LimitReader(f, limit+1))
	after, statErr := f.Stat()
	if err != nil || statErr != nil || int64(len(raw)) != st.Size() ||
		after.Size() != st.Size() || !after.ModTime().Equal(st.ModTime()) ||
		!os.SameFile(st, after) || checkFile(root, name, f) != nil {
		return nil, ErrReview
	}
	return raw, nil
}

func exactRecord(root *os.Root, name string, expected []byte) (bool, error) {
	raw, err := readRecord(root, name, int64(len(expected)))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil || !bytes.Equal(raw, expected) {
		return false, ErrReview
	}
	return true, nil
}

func verifyStaged(ctx context.Context, root *os.Root, p Plan, key []byte) error {
	intent, err := exactRecord(root, intentFile, planRecord(p))
	if err != nil || !intent {
		return ErrReview
	}
	raw, err := readRecord(root, manifestRecord, 16<<10)
	if err != nil || shaHex(raw) != p.ManifestSHA256 {
		return ErrReview
	}
	sig, err := readRecord(root, signatureRecord, ed25519.SignatureSize)
	if err != nil {
		return ErrReview
	}
	m, err := verifyManifestBytes(raw, sig, key, p.Manifest.File, p.CurrentVersion, runtime.GOOS, runtime.GOARCH)
	if err != nil || m != p.Manifest {
		return ErrReview
	}
	if err = checkDir(root); err != nil {
		return err
	}
	if err = verifyPackage(ctx, filepath.Join(root.Name(), p.Manifest.File), m, nil); err != nil {
		return err
	}
	return checkDir(root)
}

func inspectTransaction(ctx context.Context, root *os.Root, p Plan, key []byte) (Transaction, error) {
	entries, err := rootEntries(root, 8)
	if err != nil {
		return review(p, "transaction_layout")
	}
	activation := false
	for _, entry := range entries {
		switch entry.Name() {
		case activationDir:
			if !entry.IsDir() {
				return review(p, "transaction_entry_type")
			}
			activation = true
		case intentFile, manifestRecord, signatureRecord, p.Manifest.File, stagedRecord, rollbackIntent, rollbackRecord:
			if !entry.Type().IsRegular() {
				return review(p, "transaction_entry_type")
			}
		default:
			return review(p, "transaction_layout")
		}
	}
	if err = verifyStaged(ctx, root, p, key); err != nil {
		if ctx.Err() != nil {
			return Transaction{}, ctx.Err()
		}
		return review(p, "unverified_staged_evidence")
	}
	staged, err := exactRecord(root, stagedRecord, checkpoint(p, StateStaged))
	if err != nil {
		return review(p, "invalid_staged_checkpoint")
	}
	pending, err := exactRecord(root, rollbackIntent, checkpoint(p, StateRollbackPending))
	if err != nil {
		return review(p, "invalid_rollback_intent")
	}
	rolled, err := exactRecord(root, rollbackRecord, checkpoint(p, StateRolledBack))
	if err != nil {
		return review(p, "invalid_rollback_checkpoint")
	}
	if (rolled && !pending) || (pending && !staged) || (activation && (!staged || pending)) {
		return review(p, "checkpoint_order")
	}
	// An offline stage receipt is not an activation receipt. The activation
	// journal requires a different externally reviewed plan for inspection.
	state := Transaction{Plan: p, State: StateStaged, ActivationEvidencePresent: activation}
	switch {
	case rolled:
		state.State = StateRolledBack
	case pending:
		state.State = StateRollbackPending
		state.Recoverable = true
		state.Reason = "rollback_checkpoint_missing"
	case !staged:
		state.State = StateNeedsReview
		state.Recoverable = true
		state.Reason = "staged_checkpoint_missing"
	}
	if err := ctx.Err(); err != nil {
		return Transaction{}, err
	}
	return state, nil
}

// StageOffline verifies the signed source and the exact reviewed plan before
// creating any workspace entry. Repeated staging cannot overwrite evidence.
func StageOffline(ctx context.Context, in OfflineInput, expected Plan, stagingRoot string) (Transaction, error) {
	if !validPlan(expected) {
		return Transaction{}, ErrInvalid
	}
	signed, err := readOfflineInput(ctx, in)
	if err != nil {
		return Transaction{}, err
	}
	if signed.plan != expected {
		return Transaction{}, ErrReview
	}
	return withOfflineRoot(ctx, stagingRoot, expected, true, func(root *os.Root, exists bool) (Transaction, error) {
		if exists {
			return Transaction{}, ErrReplay
		}
		if err := ensureOfflineSpace(root, expected.Manifest.Bytes+OfflineReserveBytes); err != nil {
			return Transaction{}, err
		}
		if err := root.Mkdir(transactionName(expected), 0700); err != nil {
			return Transaction{}, err
		}
		if err := syncOfflineDir(root); err != nil {
			return review(expected, "transaction_directory_sync")
		}
		child, err := openTransaction(root, expected)
		if err != nil {
			return review(expected, "transaction_directory")
		}
		defer child.Close()
		fail := func(err error) (Transaction, error) {
			t, e := review(expected, "staging_interrupted")
			return t, errors.Join(e, err)
		}
		for _, r := range []struct {
			name string
			data []byte
		}{
			{intentFile, planRecord(expected)}, {manifestRecord, signed.raw}, {signatureRecord, signed.sig},
		} {
			if err = writeRecord(ctx, child, r.name, r.data); err != nil {
				return fail(err)
			}
		}
		err = writeNew(ctx, child, expected.Manifest.File, func(w io.Writer) error {
			return verifyPackage(ctx, in.PackageFile, expected.Manifest, &reserveWriter{root: child, dst: w})
		})
		if err != nil {
			return fail(err)
		}
		key, err := trustedPlanKey(ctx, expected, in.TrustedKeyFile)
		if err != nil {
			return fail(err)
		}
		if err = verifyStaged(ctx, child, expected, key); err != nil {
			return fail(err)
		}
		if err = writeRecord(ctx, child, stagedRecord, checkpoint(expected, StateStaged)); err != nil {
			return fail(err)
		}
		return inspectTransaction(ctx, child, expected, key)
	})
}

// reserveWriter checks physical capacity periodically during the bounded copy;
// no additional source or output is opened when the reserve is exhausted.
type reserveWriter struct {
	root      *os.Root
	dst       io.Writer
	unchecked int64
}

func (w *reserveWriter) Write(b []byte) (int, error) {
	if w.unchecked == 0 || w.unchecked >= 1<<20 {
		if err := ensureOfflineSpace(w.root, OfflineReserveBytes+1<<20); err != nil {
			return 0, err
		}
		w.unchecked = 0
	}
	n, err := w.dst.Write(b)
	w.unchecked += int64(n)
	return n, err
}

func inspectWithKey(ctx context.Context, stagingRoot string, expected Plan, trustedKeyFile string,
	fn func(*os.Root, Transaction) (Transaction, error)) (Transaction, error) {
	key, err := trustedPlanKey(ctx, expected, trustedKeyFile)
	if err != nil {
		return Transaction{}, err
	}
	return withOfflineRoot(ctx, stagingRoot, expected, false, func(root *os.Root, exists bool) (Transaction, error) {
		if !exists {
			return fn(nil, Transaction{Plan: expected, State: StateAbsent})
		}
		child, err := openTransaction(root, expected)
		if err != nil {
			return review(expected, "transaction_directory")
		}
		defer child.Close()
		t, err := inspectTransaction(ctx, child, expected, key)
		if err != nil {
			return t, err
		}
		return fn(child, t)
	})
}

// InspectOffline reads existing evidence only; it never adopts staged bytes,
// creates an intent or confers installation permission.
func InspectOffline(ctx context.Context, stagingRoot string, expected Plan, trustedKeyFile string) (Transaction, error) {
	return inspectWithKey(ctx, stagingRoot, expected, trustedKeyFile, func(_ *os.Root, t Transaction) (Transaction, error) {
		return t, nil
	})
}

// RecoverOffline repairs only a missing stage checkpoint when all signed
// staged bytes already exist and match. Partial/corrupt evidence is retained;
// no retry writes source bytes and a rollback intent always takes precedence.
func RecoverOffline(ctx context.Context, stagingRoot string, expected Plan, trustedKeyFile string) (Transaction, error) {
	return inspectWithKey(ctx, stagingRoot, expected, trustedKeyFile, func(root *os.Root, t Transaction) (Transaction, error) {
		// Even a complete staging receipt cannot be treated as a recovery
		// success once activation has separate evidence to reconcile.
		if t.ActivationEvidencePresent {
			return t, ErrReview
		}
		switch t.State {
		case StateStaged:
			return t, nil
		case StateRolledBack, StateRollbackPending:
			return t, ErrReplay
		case StateNeedsReview:
			if !t.Recoverable || t.Reason != "staged_checkpoint_missing" {
				return t, ErrReview
			}
		default:
			return t, ErrReview
		}
		if err := syncStagedEvidence(ctx, root, expected); err != nil {
			result, reviewErr := review(expected, "recovery_interrupted")
			return result, errors.Join(reviewErr, err)
		}
		if err := writeRecord(ctx, root, stagedRecord, checkpoint(expected, StateStaged)); err != nil {
			result, reviewErr := review(expected, "recovery_interrupted")
			return result, errors.Join(reviewErr, err)
		}
		return Transaction{Plan: expected, State: StateStaged}, nil
	})
}

// RollbackOffline is a local transaction tombstone, not installed binary/data
// rollback. It retains all bytes and permanently rejects staging the same root.
// A complete rollback intent may be finished explicitly after process restart.
func RollbackOffline(ctx context.Context, stagingRoot string, expected Plan, trustedKeyFile string) (Transaction, error) {
	return inspectWithKey(ctx, stagingRoot, expected, trustedKeyFile, func(root *os.Root, t Transaction) (Transaction, error) {
		switch t.State {
		case StateRolledBack:
			return t, nil
		case StateStaged:
			if _, err := root.Lstat(activationDir); !errors.Is(err, os.ErrNotExist) {
				return t, ErrReview // activation has its own exact rollback protocol
			}
			if err := writeRecord(ctx, root, rollbackIntent, checkpoint(expected, StateRollbackPending)); err != nil {
				result, reviewErr := review(expected, "rollback_interrupted")
				return result, errors.Join(reviewErr, err)
			}
			t.State, t.Recoverable, t.Reason = StateRollbackPending, true, "rollback_checkpoint_missing"
		case StateRollbackPending:
			// Resume only the exact already durable rollback intent.
		default:
			return t, ErrReview
		}
		if err := writeRecord(ctx, root, rollbackRecord, checkpoint(expected, StateRolledBack)); err != nil {
			result, reviewErr := review(expected, "rollback_interrupted")
			return result, errors.Join(reviewErr, err)
		}
		return Transaction{Plan: expected, State: StateRolledBack}, nil
	})
}

func ensureOfflineSpace(root *os.Root, required int64) error {
	if required <= 0 || required > maxPackage+OfflineReserveBytes+1<<20 {
		return ErrInvalid
	}
	if err := checkDir(root); err != nil {
		return err
	}
	available, err := offlineFreeBytes(root)
	if err != nil {
		return fmt.Errorf("%w: cannot determine workspace capacity", ErrSpace)
	}
	if available < uint64(required) {
		return ErrSpace
	}
	return nil
}
