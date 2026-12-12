package update

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"unicode/utf8"
)

const activationDir = "activation"

// ActivationIdentity is a trusted, independently measured release and data
// snapshot. The digest algorithms/canonicalization belong to the trusted
// installed-runtime adapter, not the opaque schema-1 package.
type ActivationIdentity struct {
	Version      string `json:"version"`
	BinarySHA256 string `json:"binary_sha256"`
	DataSHA256   string `json:"data_sha256"`
	DataID       string `json:"data_id"`
	Schema       int    `json:"schema"`
}

// ActivationPlan must be retained in trusted configuration outside staging.
// It binds one reviewed signed package to exactly one installation, data
// directory, backup directory, and expected old/new snapshot.
type ActivationPlan struct {
	ID          string             `json:"id"`
	Stage       Plan               `json:"stage"`
	StagingRoot string             `json:"staging_root"`
	InstallRoot string             `json:"install_root"`
	DataRoot    string             `json:"data_root"`
	BackupRoot  string             `json:"backup_root"`
	Old         ActivationIdentity `json:"old"`
	Next        ActivationIdentity `json:"next"`
}

func activationPlanBytes(p ActivationPlan) []byte {
	b, _ := json.Marshal(p)
	return b
}

func activationID(p ActivationPlan) string {
	p.ID = ""
	return shaHex(activationPlanBytes(p))
}

func validIdentity(i ActivationIdentity) bool {
	_, ok := version(i.Version)
	return ok && isSHA(i.BinarySHA256) && isSHA(i.DataSHA256) &&
		i.Schema > 0 && len(i.DataID) > 0 && len(i.DataID) <= 128 && utf8.ValidString(i.DataID) &&
		!strings.ContainsAny(i.DataID, "\x00\r\n/\\:")
}

func disjointActivationPaths(paths []string) bool {
	for i, a := range paths {
		if protectedPath(a) || strings.ContainsAny(a, "\x00\r\n?#") || strings.Contains(strings.TrimPrefix(a, filepath.VolumeName(a)), ":") || !localVolume(a) || !utf8.ValidString(a) || !filepath.IsAbs(a) || filepath.Clean(a) != a || filepath.Dir(a) == a {
			return false
		}
		for _, b := range paths[:i] {
			x, y := a, b
			if runtime.GOOS == "windows" {
				x, y = strings.ToLower(x), strings.ToLower(y)
			}
			for _, pair := range [][2]string{{x, y}, {y, x}} {
				rel, err := filepath.Rel(pair[0], pair[1])
				if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
					return false
				}
			}
		}
	}
	return true
}

func validActivationPlan(p ActivationPlan) bool {
	return validPlan(p.Stage) && p.ID == activationID(p) &&
		filepath.Base(p.StagingRoot) == OfflineRootName &&
		disjointActivationPaths([]string{p.StagingRoot, p.InstallRoot, p.DataRoot, p.BackupRoot}) &&
		validIdentity(p.Old) && validIdentity(p.Next) &&
		p.Old.Version == p.Stage.CurrentVersion && p.Next.Version == p.Stage.Manifest.Version &&
		p.Old.DataID == p.Next.DataID && p.Next.Schema >= p.Old.Schema &&
		p.Old.BinarySHA256 != p.Next.BinarySHA256
}

// BindActivation constructs a reviewable plan from trusted installed-runtime
// inputs. This is not proof of compatibility or authority to activate.
func BindActivation(p ActivationPlan) (ActivationPlan, error) {
	p.ID = activationID(p)
	if !validActivationPlan(p) {
		return ActivationPlan{}, ErrInvalid
	}
	return p, nil
}

type ActivationObservation struct {
	Identity ActivationIdentity
	Running  bool
}

// ActivationRecoveryOps exposes only independently measured, read-only
// evidence. Receipt recovery has no access to lifecycle mutations.
type ActivationRecoveryOps interface {
	Observe(context.Context, ActivationPlan) (ActivationObservation, error)
	VerifyBackup(context.Context, ActivationPlan) (ActivationIdentity, error)
	Healthy(context.Context, ActivationPlan, ActivationIdentity) error
}

// ActivationOps is a privileged caller-owned adapter. All operations are
// scoped to the exact trusted plan, honor context, and leave unrelated files
// untouched. Observe, Compatible, VerifyBackup and Healthy are read-only.
// Stop must quiesce all writers. Backup must create a no-replace snapshot;
// VerifyBackup independently verifies every required byte and schema.
// Apply consumes the exact verified package reader, never a journal path;
// it must authenticate the package-to-release mapping and independently
// verify compatibility before changing a stopped installation. Restore must
// verify the exact backup again and restore binary AND data without starting.
// Start may start only the specified trusted identity; Healthy must verify
// that identity and its data integrity. This package supplies no real adapter.
type ActivationOps interface {
	ActivationRecoveryOps
	Compatible(context.Context, ActivationPlan) error
	Stop(context.Context, ActivationPlan) error
	Backup(context.Context, ActivationPlan) error
	Apply(context.Context, ActivationPlan, io.Reader) error
	Restore(context.Context, ActivationPlan) error
	Start(context.Context, ActivationPlan, ActivationIdentity) error
}

type ActivationState string

const (
	ActivationAbsent          ActivationState = "absent"
	ActivationPending         ActivationState = "activation_pending"
	ActivationCommitted       ActivationState = "activated_receipt"
	ActivationRollbackPending ActivationState = "rollback_pending"
	ActivationRolledBack      ActivationState = "rolled_back_receipt"
	ActivationReview          ActivationState = "needs_review"
)

type ActivationResult struct {
	ID     string          `json:"id"`
	State  ActivationState `json:"state"`
	Reason string          `json:"reason,omitempty"`
}

const (
	aIntent        = "intent.json"
	aStop          = "stop-intent.json"
	aBackup        = "backup-verified.json"
	aApply         = "apply-intent.json"
	aApplied       = "applied.json"
	aStart         = "start-intent.json"
	aCommit        = "activated.json"
	aRollback      = "rollback-intent.json"
	aRollbackStop  = "rollback-stop-intent.json"
	aRestore       = "restore-intent.json"
	aRollbackStart = "rollback-start-intent.json"
	aRolled        = "rolled-back.json"
)

var activationForward = []string{aIntent, aStop, aBackup, aApply, aApplied, aStart, aCommit}
var activationRollback = []string{aRollback, aRollbackStop, aRestore, aRollbackStart, aRolled}

func activationRecord(p ActivationPlan, name string) []byte {
	if name == aIntent {
		return activationPlanBytes(p)
	}
	b, _ := json.Marshal(struct {
		ID         string `json:"id"`
		PlanSHA256 string `json:"plan_sha256"`
		Phase      string `json:"phase"`
	}{p.ID, shaHex(activationPlanBytes(p)), name})
	return b
}

type activationJournal struct {
	p    ActivationPlan
	root *os.Root
	seen map[string]bool
}

func readActivation(root *os.Root, p ActivationPlan) (*activationJournal, error) {
	j := &activationJournal{p: p, root: root, seen: map[string]bool{}}
	entries, err := rootEntries(root, len(activationForward)+len(activationRollback))
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		name := e.Name()
		known := false
		for _, n := range append(append([]string{}, activationForward...), activationRollback...) {
			if name == n {
				known = true
				break
			}
		}
		if !known || !e.Type().IsRegular() {
			return nil, ErrReview
		}
		exact, err := exactRecord(root, name, activationRecord(p, name))
		if err != nil || !exact {
			return nil, ErrReview
		}
		j.seen[name] = true
	}
	if !j.seen[aIntent] {
		return nil, ErrReview
	}
	for i, n := range activationForward[1:] {
		if j.seen[n] && !j.seen[activationForward[i]] {
			return nil, ErrReview
		}
	}
	for _, n := range activationRollback[1:] {
		if j.seen[n] && !j.seen[aRollback] {
			return nil, ErrReview
		}
	}
	if j.seen[aRestore] && !j.seen[aApply] ||
		j.seen[aRollbackStop] && !j.seen[aApply] {
		return nil, ErrReview
	}
	return j, nil
}

func (j *activationJournal) mark(ctx context.Context, name string) error {
	if j.seen[name] {
		return ErrReplay
	}
	if err := writeRecord(ctx, j.root, name, activationRecord(j.p, name)); err != nil {
		return err
	}
	j.seen[name] = true
	return nil
}

func (j *activationJournal) result() ActivationResult {
	state := ActivationPending
	switch {
	case j.seen[aRolled]:
		state = ActivationRolledBack
	case j.seen[aRollback]:
		state = ActivationRollbackPending
	case j.seen[aCommit]:
		state = ActivationCommitted
	}
	return ActivationResult{ID: j.p.ID, State: state}
}

// Flush exact existing evidence before acting after a restart.
func (j *activationJournal) sync(ctx context.Context) error {
	for name := range j.seen {
		if err := ctx.Err(); err != nil {
			return err
		}
		f, err := j.root.OpenFile(name, os.O_RDWR, 0)
		if err != nil {
			return err
		}
		if err = checkFile(j.root, name, f); err == nil {
			err = f.Sync()
		}
		if err = errors.Join(err, f.Close()); err != nil {
			return err
		}
		exact, err := exactRecord(j.root, name, activationRecord(j.p, name))
		if err != nil || !exact {
			return ErrReview
		}
	}
	return syncOfflineDir(j.root)
}

type activationSession struct {
	p     ActivationPlan
	stage *os.Root
	roots []*os.Root
}

func (s *activationSession) guard(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	for _, r := range append([]*os.Root{s.stage}, s.roots...) {
		if err := checkDir(r); err != nil {
			return err
		}
	}
	return nil
}

func (s *activationSession) call(ctx context.Context, fn func() error) error {
	if err := s.guard(ctx); err != nil {
		return err
	}
	if err := fn(); err != nil {
		return err
	}
	return s.guard(ctx)
}

func (s *activationSession) observe(ctx context.Context, ops ActivationRecoveryOps) (ActivationObservation, error) {
	var o ActivationObservation
	err := s.call(ctx, func() error {
		var err error
		o, err = ops.Observe(ctx, s.p)
		return err
	})
	return o, err
}

func (s *activationSession) expect(ctx context.Context, ops ActivationRecoveryOps, id ActivationIdentity, running bool) error {
	o, err := s.observe(ctx, ops)
	if err != nil {
		return err
	}
	if o.Identity != id || o.Running != running {
		return ErrReview
	}
	return nil
}

func (s *activationSession) healthy(ctx context.Context, ops ActivationRecoveryOps, id ActivationIdentity) error {
	if err := s.expect(ctx, ops, id, true); err != nil {
		return err
	}
	if err := s.call(ctx, func() error { return ops.Healthy(ctx, s.p, id) }); err != nil {
		return err
	}
	return s.expect(ctx, ops, id, true)
}

func (s *activationSession) backupVerified(ctx context.Context, ops ActivationRecoveryOps) error {
	return s.call(ctx, func() error {
		b, err := ops.VerifyBackup(ctx, s.p)
		if err != nil {
			return err
		}
		if b != s.p.Old {
			return ErrIntegrity
		}
		return nil
	})
}

// Scope every activation action under the W12 staging lock. Reopen and
// authenticate the exact signed staging evidence on every entry.
func withActivation(ctx context.Context, p ActivationPlan, key string,
	fn func(*activationSession, *activationJournal) (ActivationResult, error)) (ActivationResult, error) {
	result := ActivationResult{ID: p.ID, State: ActivationReview}
	if ctx == nil || !validActivationPlan(p) {
		return result, ErrInvalid
	}
	_, err := inspectWithKey(ctx, p.StagingRoot, p.Stage, key, func(stage *os.Root, t Transaction) (Transaction, error) {
		if t.State != StateStaged {
			return t, ErrReview
		}
		s := &activationSession{p: p, stage: stage}
		defer func() {
			for _, r := range s.roots {
				r.Close()
			}
		}()
		// Include the staging parent when comparing physical directory identities.
		parent, err := safeDir(p.StagingRoot)
		if err != nil {
			return t, err
		}
		s.roots = append(s.roots, parent)
		for _, path := range []string{p.InstallRoot, p.DataRoot, p.BackupRoot} {
			r, err := safeDir(path)
			if err != nil {
				return t, err
			}
			s.roots = append(s.roots, r)
		}
		var infos []os.FileInfo
		for _, r := range append([]*os.Root{stage}, s.roots...) {
			info, err := r.Stat(".")
			if err != nil {
				return t, err
			}
			for _, old := range infos {
				if os.SameFile(old, info) {
					return t, ErrInvalid
				}
			}
			infos = append(infos, info)
		}
		if err := s.guard(ctx); err != nil {
			return t, err
		}
		var journal *activationJournal
		info, err := stage.Lstat(activationDir)
		if err == nil {
			if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
				return t, ErrReview
			}
			r, err := stage.OpenRoot(activationDir)
			if err != nil {
				return t, err
			}
			defer r.Close()
			if err := checkDir(r); err != nil {
				return t, err
			}
			journal, err = readActivation(r, p)
			if err != nil {
				return t, err
			}
			s.roots = append(s.roots, r)
		} else if !errors.Is(err, os.ErrNotExist) {
			return t, err
		}
		result, err = fn(s, journal)
		return t, err
	})
	if err != nil {
		// An error may have arrived after a durable write; reopen to determine
		// the exact state. Never advertise a successful receipt on an error.
		return ActivationResult{ID: p.ID, State: ActivationReview, Reason: "reinspect_same_transaction"}, err
	}
	return result, nil
}

// InspectActivation reads authenticated journal evidence only. A receipt
// describes the measured historical transition, not current runtime health.
func InspectActivation(ctx context.Context, p ActivationPlan, key string) (ActivationResult, error) {
	return withActivation(ctx, p, key, func(_ *activationSession, j *activationJournal) (ActivationResult, error) {
		if j == nil {
			return ActivationResult{ID: p.ID, State: ActivationAbsent}, nil
		}
		return j.result(), nil
	})
}

type activationReader struct {
	ctx context.Context
	r   io.Reader
}

func (r activationReader) Read(b []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(b)
}

func (s *activationSession) apply(ctx context.Context, ops ActivationOps) error {
	p := s.p.Stage
	return s.call(ctx, func() error {
		f, err := openLocal(filepath.Join(s.stage.Name(), p.Manifest.File))
		if err != nil {
			return err
		}
		defer f.Close()
		st, err := f.Stat()
		if err != nil || st.Size() != p.Manifest.Bytes || checkFile(s.stage, p.Manifest.File, f) != nil {
			return ErrIntegrity
		}
		h := sha256.New()
		n, err := io.Copy(h, activationReader{ctx, io.LimitReader(f, p.Manifest.Bytes+1)})
		if err != nil {
			return err
		}
		if n != p.Manifest.Bytes || hex.EncodeToString(h.Sum(nil)) != p.Manifest.SHA256 {
			return ErrIntegrity
		}
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return err
		}
		if err := s.guard(ctx); err != nil {
			return err
		}
		h.Reset()
		reader := &io.LimitedReader{R: activationReader{ctx, f}, N: p.Manifest.Bytes}
		// The trusted adapter must use these verified bytes, never reopen a
		// package path from the plan. This engine supplies no execution facility.
		if err := ops.Apply(ctx, s.p, io.TeeReader(reader, h)); err != nil {
			return err
		}
		after, err := f.Stat()
		if err != nil || reader.N != 0 || hex.EncodeToString(h.Sum(nil)) != p.Manifest.SHA256 ||
			after.Size() != st.Size() || !after.ModTime().Equal(st.ModTime()) ||
			checkFile(s.stage, p.Manifest.File, f) != nil {
			return ErrIntegrity
		}
		return nil
	})
}

// ActivateOffline performs exactly one explicitly confirmed forward attempt.
// Any interruption leaves the journal for explicit rollback, never replay.
func ActivateOffline(ctx context.Context, p ActivationPlan, key, confirmation string, ops ActivationOps) (ActivationResult, error) {
	if ops == nil || confirmation != "activate:"+p.ID {
		return ActivationResult{}, ErrInvalid
	}
	return withActivation(ctx, p, key, func(s *activationSession, j *activationJournal) (ActivationResult, error) {
		fail := func(err error) (ActivationResult, error) { return ActivationResult{}, err }
		if j != nil {
			return fail(ErrReplay)
		}
		if err := s.healthy(ctx, ops, p.Old); err != nil {
			return fail(err)
		}
		if err := s.call(ctx, func() error { return ops.Compatible(ctx, p) }); err != nil {
			return fail(err)
		}
		// Backup destination must be empty; do not adopt or replace old files.
		entries, err := rootEntries(s.roots[3], 0)
		if err != nil || len(entries) != 0 {
			return fail(ErrReview)
		}
		if err := s.stage.Mkdir(activationDir, 0700); err != nil {
			return fail(err)
		}
		if err := syncOfflineDir(s.stage); err != nil {
			return fail(err)
		}
		root, err := s.stage.OpenRoot(activationDir)
		if err != nil {
			return fail(err)
		}
		defer root.Close()
		if err := checkDir(root); err != nil {
			return fail(err)
		}
		s.roots = append(s.roots, root)
		j = &activationJournal{p: p, root: root, seen: map[string]bool{}}
		if err := j.mark(ctx, aIntent); err != nil {
			return fail(err)
		}
		if err := j.mark(ctx, aStop); err != nil {
			return fail(err)
		}
		if err := s.call(ctx, func() error { return ops.Stop(ctx, p) }); err != nil {
			return fail(err)
		}
		if err := s.expect(ctx, ops, p.Old, false); err != nil {
			return fail(err)
		}
		if err := s.call(ctx, func() error { return ops.Backup(ctx, p) }); err != nil {
			return fail(err)
		}
		if err := s.backupVerified(ctx, ops); err != nil {
			return fail(err)
		}
		if err := s.expect(ctx, ops, p.Old, false); err != nil {
			return fail(err)
		}
		if err := j.mark(ctx, aBackup); err != nil {
			return fail(err)
		}
		if err := j.mark(ctx, aApply); err != nil {
			return fail(err)
		}
		if err := s.apply(ctx, ops); err != nil {
			return fail(err)
		}
		if err := s.expect(ctx, ops, p.Next, false); err != nil {
			return fail(err)
		}
		if err := j.mark(ctx, aApplied); err != nil {
			return fail(err)
		}
		if err := j.mark(ctx, aStart); err != nil {
			return fail(err)
		}
		if err := s.call(ctx, func() error { return ops.Start(ctx, p, p.Next) }); err != nil {
			return fail(err)
		}
		if err := s.healthy(ctx, ops, p.Next); err != nil {
			return fail(err)
		}
		if err := j.mark(ctx, aCommit); err != nil {
			return fail(err)
		}
		return j.result(), nil
	})
}

// RollbackActivation explicitly restores the exact trusted old snapshot.
// Ambiguous destructive operations are never repeated: a persisted restore
// or start intent without the expected observed outcome requires review.
// After candidate start, changed data or an unknown running identity is
// never overwritten. A completed receipt may be rolled back only if the
// candidate/old snapshot still matches exactly (no post-start data loss).
func RollbackActivation(ctx context.Context, p ActivationPlan, key, confirmation string, ops ActivationOps) (ActivationResult, error) {
	if ops == nil || confirmation != "rollback:"+p.ID {
		return ActivationResult{}, ErrInvalid
	}
	return withActivation(ctx, p, key, func(s *activationSession, j *activationJournal) (ActivationResult, error) {
		fail := func(err error) (ActivationResult, error) { return ActivationResult{}, err }
		if j == nil {
			return fail(ErrReview)
		}
		if j.seen[aRolled] {
			return j.result(), nil
		}
		if err := j.sync(ctx); err != nil {
			return fail(err)
		}
		o, err := s.observe(ctx, ops)
		if err != nil {
			return fail(err)
		}
		if j.seen[aApply] {
			if err := s.backupVerified(ctx, ops); err != nil {
				return fail(err)
			}
		} else if o.Identity != p.Old {
			return fail(ErrReview)
		}
		if !j.seen[aRollback] {
			if (o.Running || j.seen[aStart]) && o.Identity != p.Old && o.Identity != p.Next {
				return fail(ErrReview)
			}
			if err := j.mark(ctx, aRollback); err != nil {
				return fail(err)
			}
		}
		if o.Identity != p.Old {
			if !j.seen[aApply] || j.seen[aRestore] || j.seen[aRollbackStart] {
				return fail(ErrReview)
			}
			if o.Running {
				if o.Identity != p.Next || j.seen[aRollbackStop] {
					return fail(ErrReview)
				}
				if err := j.mark(ctx, aRollbackStop); err != nil {
					return fail(err)
				}
				if err := s.call(ctx, func() error { return ops.Stop(ctx, p) }); err != nil {
					return fail(err)
				}
				if err := s.expect(ctx, ops, p.Next, false); err != nil {
					return fail(err)
				}
			} else if j.seen[aStart] && o.Identity != p.Next {
				return fail(ErrReview)
			}
			if err := s.backupVerified(ctx, ops); err != nil {
				return fail(err)
			}
			o, err = s.observe(ctx, ops)
			if err != nil || o.Running || (j.seen[aStart] && o.Identity != p.Next) {
				return fail(errors.Join(ErrReview, err))
			}
			if err := j.mark(ctx, aRestore); err != nil {
				return fail(err)
			}
			if err := s.call(ctx, func() error { return ops.Restore(ctx, p) }); err != nil {
				return fail(err)
			}
			if err := s.expect(ctx, ops, p.Old, false); err != nil {
				return fail(err)
			}
			o = ActivationObservation{Identity: p.Old}
		}
		if !o.Running {
			if j.seen[aRollbackStart] {
				return fail(ErrReview)
			}
			if err := s.expect(ctx, ops, p.Old, false); err != nil {
				return fail(err)
			}
			if err := j.mark(ctx, aRollbackStart); err != nil {
				return fail(err)
			}
			if err := s.call(ctx, func() error { return ops.Start(ctx, p, p.Old) }); err != nil {
				return fail(err)
			}
		}
		if err := s.healthy(ctx, ops, p.Old); err != nil {
			return fail(err)
		}
		if err := j.mark(ctx, aRolled); err != nil {
			return fail(err)
		}
		return j.result(), nil
	})
}
