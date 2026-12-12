package update

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	_ "modernc.org/sqlite"
)

// SlotRuntime owns a continuous exclusive maintenance lease covering every
// path and writer until the engine returns. Inspect mode may start the Core
// only with user writes disabled. Migration modifies the inactive copy only.
type SlotRuntime interface {
	Lease(context.Context) error
	ProcessIdentity(context.Context, ActivationPlan) (ActivationIdentity, bool, error)
	Stop(context.Context, ActivationPlan) error
	StartSlot(context.Context, ActivationPlan, ActivationIdentity, string, string) error
	Probe(context.Context, ActivationPlan, ActivationIdentity) error
	MigrateCopy(context.Context, string, ActivationIdentity) error
}

type SlotAdapter struct {
	plan    ActivationPlan
	runtime SlotRuntime
	binary  string
	budget  uint64
}

// binary is a pre-extracted reviewed binary, independently pinned to Next by
// the trusted plan. The signed opaque installer is never executed.
func NewSlotAdapter(p ActivationPlan, r SlotRuntime, binary string, additionalBytes uint64) (*SlotAdapter, error) {
	if !validActivationPlan(p) || r == nil || !filepath.IsAbs(binary) || additionalBytes == 0 {
		return nil, ErrInvalid
	}
	return &SlotAdapter{p, r, binary, additionalBytes}, nil
}

var _ ActivationSpaceOps = (*SlotAdapter)(nil)

func (a *SlotAdapter) guard(ctx context.Context, p ActivationPlan) error {
	if ctx == nil || a == nil || a.plan != p {
		return ErrInvalid
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return a.runtime.Lease(ctx)
}
func (a *SlotAdapter) AdditionalBytes(ctx context.Context, p ActivationPlan) (uint64, error) {
	return a.budget, a.guard(ctx, p)
}
func slotPaths(p ActivationPlan, next bool) (string, string) {
	prefix := "original"
	if next {
		prefix = p.ID
	}
	return filepath.Join(p.InstallRoot, prefix+".exe"), filepath.Join(p.DataRoot, prefix+".sqlite")
}
func slotDigest(ctx context.Context, path string) (string, error) {
	f, err := openLocal(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	_, err = io.Copy(h, activationReader{ctx, f})
	if err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
func sealedDB(path string) error {
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		if _, err := os.Lstat(path + suffix); !errors.Is(err, os.ErrNotExist) {
			return ErrReview
		}
	}
	return nil
}
func verifySlot(ctx context.Context, binary, data string, id ActivationIdentity) error {
	if err := sealedDB(data); err != nil {
		return err
	}
	for path, want := range map[string]string{binary: id.BinarySHA256, data: id.DataSHA256} {
		got, err := slotDigest(ctx, path)
		if err != nil {
			return err
		}
		if got != want {
			return ErrIntegrity
		}
	}
	return verifySlotDB(ctx, data, id.DataID, id.Schema)
}
func verifySlotDB(ctx context.Context, data, dataID string, schema int) error {
	if err := sealedDB(data); err != nil {
		return err
	}
	name := filepath.ToSlash(data)
	if !strings.HasPrefix(name, "/") {
		name = "/" + name
	}
	u := url.URL{Scheme: "file", Path: name, RawQuery: "mode=ro&immutable=1"}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return ErrReview
	}
	defer db.Close()
	if err = VerifySQLiteSnapshot(ctx, db, schema); err != nil {
		return err
	}
	var actual string
	if err = db.QueryRowContext(ctx, "SELECT value FROM settings WHERE key='data_id_v1'").Scan(&actual); err != nil || actual != dataID {
		return ErrIntegrity
	}
	return sealedDB(data)
}

// Selection records are append-only and bound to one reviewed plan. An
// incomplete marker requires operator review, including during startup.
func (a *SlotAdapter) selected(ctx context.Context, p ActivationPlan) (bool, error) {
	if err := a.guard(ctx, p); err != nil {
		return false, err
	}
	return readSlotSelection(p)
}

func readSlotSelection(p ActivationPlan) (bool, error) {
	root, err := safeDir(p.InstallRoot)
	if err != nil {
		return false, err
	}
	defer root.Close()
	applied, err := exactRecord(root, p.ID+".selected", []byte(p.ID))
	if err != nil {
		return false, err
	}
	rolled, err := exactRecord(root, p.ID+".restored", []byte(p.ID))
	if err != nil {
		return false, err
	}
	prepared, err := exactRecord(root, p.ID+".switch-intent", []byte(p.ID))
	if err != nil {
		return false, err
	}
	if prepared != applied || rolled && !applied {
		return false, ErrReview
	}
	return applied && !rolled, nil
}
func (a *SlotAdapter) Observe(ctx context.Context, p ActivationPlan) (ActivationObservation, error) {
	next, err := a.selected(ctx, p)
	if err != nil {
		return ActivationObservation{}, err
	}
	b, d := slotPaths(p, next)
	id := p.Old
	if next {
		id = p.Next
	}
	if err = verifySlot(ctx, b, d, id); err != nil {
		return ActivationObservation{}, err
	}
	live, running, err := a.runtime.ProcessIdentity(ctx, p)
	if err != nil {
		return ActivationObservation{}, err
	}
	if running && live != id {
		return ActivationObservation{}, ErrReview
	}
	return ActivationObservation{id, running}, nil
}
func (a *SlotAdapter) Compatible(ctx context.Context, p ActivationPlan) error {
	if err := a.guard(ctx, p); err != nil {
		return err
	}
	digest, err := slotDigest(ctx, a.binary)
	if err != nil {
		return err
	}
	if digest != p.Next.BinarySHA256 {
		return ErrIntegrity
	}
	return nil
}
func (a *SlotAdapter) Stop(ctx context.Context, p ActivationPlan) error {
	if err := a.guard(ctx, p); err != nil {
		return err
	}
	return a.runtime.Stop(ctx, p)
}
func (a *SlotAdapter) stopped(ctx context.Context, p ActivationPlan) error {
	if err := a.guard(ctx, p); err != nil {
		return err
	}
	_, running, err := a.runtime.ProcessIdentity(ctx, p)
	if err != nil {
		return err
	}
	if running {
		return ErrReview
	}
	return nil
}
func copySlot(ctx context.Context, src, dst string, executable bool) error {
	in, err := openLocal(src)
	if err != nil {
		return err
	}
	defer in.Close()
	root, err := safeDir(filepath.Dir(dst))
	if err != nil {
		return err
	}
	defer root.Close()
	err = writeNew(ctx, root, filepath.Base(dst), func(w io.Writer) error {
		if executable {
			if err := w.(*os.File).Chmod(0700); err != nil {
				return err
			}
		}
		_, err := io.Copy(&reserveWriter{root: root, dst: w}, activationReader{ctx, in})
		return err
	})
	return err
}
func (a *SlotAdapter) Backup(ctx context.Context, p ActivationPlan) error {
	if err := a.stopped(ctx, p); err != nil {
		return err
	}
	b, d := slotPaths(p, false)
	if err := verifySlot(ctx, b, d, p.Old); err != nil {
		return err
	}
	if err := copySlot(ctx, b, filepath.Join(p.BackupRoot, "original.exe"), true); err != nil {
		return err
	}
	return copySlot(ctx, d, filepath.Join(p.BackupRoot, "original.sqlite"), false)
}
func (a *SlotAdapter) VerifyBackup(ctx context.Context, p ActivationPlan) (ActivationIdentity, error) {
	if err := a.guard(ctx, p); err != nil {
		return ActivationIdentity{}, err
	}
	err := verifySlot(ctx, filepath.Join(p.BackupRoot, "original.exe"), filepath.Join(p.BackupRoot, "original.sqlite"), p.Old)
	if err != nil {
		return ActivationIdentity{}, err
	}
	return p.Old, nil
}
func (a *SlotAdapter) mark(ctx context.Context, p ActivationPlan, suffix string) error {
	if err := a.stopped(ctx, p); err != nil {
		return err
	}
	root, err := safeDir(p.InstallRoot)
	if err != nil {
		return err
	}
	defer root.Close()
	return writeRecord(ctx, root, p.ID+suffix, []byte(p.ID))
}
func (a *SlotAdapter) Apply(ctx context.Context, p ActivationPlan, pkg io.Reader) error {
	if err := a.stopped(ctx, p); err != nil {
		return err
	}
	if pkg == nil {
		return ErrInvalid
	}
	h := sha256.New()
	n, err := io.Copy(h, activationReader{ctx, io.LimitReader(pkg, p.Stage.Manifest.Bytes+1)})
	if err != nil {
		return err
	}
	if n != p.Stage.Manifest.Bytes || hex.EncodeToString(h.Sum(nil)) != p.Stage.Manifest.SHA256 {
		return ErrIntegrity
	}
	oldB, oldD := slotPaths(p, false)
	if err = verifySlot(ctx, oldB, oldD, p.Old); err != nil {
		return err
	}
	b, d := slotPaths(p, true)
	if err = copySlot(ctx, a.binary, b, true); err != nil {
		return err
	}
	if err = copySlot(ctx, oldD, d, false); err != nil {
		return err
	}
	if err = a.runtime.MigrateCopy(ctx, d, p.Next); err != nil {
		return err
	}
	if err = verifySlot(ctx, b, d, p.Next); err != nil {
		return err
	}
	f, err := os.OpenFile(d, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	if err = errors.Join(f.Sync(), f.Close()); err != nil {
		return err
	}
	if err = a.mark(ctx, p, ".switch-intent"); err != nil {
		return err
	}
	return a.mark(ctx, p, ".selected")
}
func (a *SlotAdapter) Restore(ctx context.Context, p ActivationPlan) error {
	if err := a.stopped(ctx, p); err != nil {
		return err
	}
	if _, err := a.VerifyBackup(ctx, p); err != nil {
		return err
	}
	b, d := slotPaths(p, false)
	if err := verifySlot(ctx, b, d, p.Old); err != nil {
		return err
	}
	// Never discard new user data to force a rollback.
	b, d = slotPaths(p, true)
	if err := verifySlot(ctx, b, d, p.Next); err != nil {
		return err
	}
	return a.mark(ctx, p, ".restored")
}
func (a *SlotAdapter) Start(ctx context.Context, p ActivationPlan, id ActivationIdentity) error {
	obs, err := a.Observe(ctx, p)
	if err != nil {
		return err
	}
	if obs.Running || obs.Identity != id {
		return ErrReview
	}
	b, d := slotPaths(p, id == p.Next)
	return a.runtime.StartSlot(ctx, p, id, b, d)
}
func (a *SlotAdapter) Healthy(ctx context.Context, p ActivationPlan, id ActivationIdentity) error {
	obs, err := a.Observe(ctx, p)
	if err != nil {
		return err
	}
	if !obs.Running || obs.Identity != id {
		return ErrReview
	}
	return a.runtime.Probe(ctx, p, id)
}

// ResolveReceiptSlot is the cold-start contract after maintenance. The
// lifecycle engine uses StartSlot separately while the journal is pending.
func (a *SlotAdapter) ResolveReceiptSlot(ctx context.Context, p ActivationPlan, key string) (string, string, error) {
	if err := a.guard(ctx, p); err != nil {
		return "", "", err
	}
	receipt, err := InspectReceiptSlot(ctx, p, key)
	if err != nil {
		return "", "", err
	}
	if err = a.guard(ctx, p); err != nil {
		return "", "", err
	}
	b, d := slotPaths(p, receipt.State == ActivationCommitted)
	return b, d, nil
}

// InspectReceiptSlot verifies the quiescent, selected binary and jobs DB
// against a terminal receipt under the same staging lock. This evidence
// never authorizes startup or substitutes for a runtime maintenance lease.
func InspectReceiptSlot(ctx context.Context, p ActivationPlan, key string) (ActivationResult, error) {
	return withActivation(ctx, p, key, func(s *activationSession, j *activationJournal) (ActivationResult, error) {
		if j == nil {
			return ActivationResult{}, ErrReview
		}
		r := j.result()
		if r.State != ActivationCommitted && r.State != ActivationRolledBack {
			return ActivationResult{}, ErrReview
		}
		next := r.State == ActivationCommitted
		check := func() error {
			selected, err := readSlotSelection(p)
			if err != nil {
				return err
			}
			if selected != next {
				return ErrReview
			}
			return nil
		}
		err := s.call(ctx, func() error {
			if err := check(); err != nil {
				return err
			}
			b, d := slotPaths(p, next)
			id := p.Old
			if next {
				id = p.Next
			}
			if err := verifySlot(ctx, b, d, id); err != nil {
				return err
			}
			return check()
		})
		return r, err
	})
}
