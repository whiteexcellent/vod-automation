package core

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/assets"
	"github.com/whiteexcellent/vod-automation/internal/jobs"
)

const fullRenderWorkSuffix = ".fullrender"
const fullRenderStagingQuota int64 = 128 << 30
const fullRenderMaxScan = 100000
const fullRenderMarker = "identity.txt"
const fullRenderFirstIntent = "first-section-intent.json"

// A stage also writes bounded ASS/font/filter or concat metadata. Keep this
// allowance out of the output cap so -fs cannot spend the entire reserve.
const fullRenderScratchHeadroom int64 = 64 << 20

// Workspace paths are derived from job IDs, never supplied by a client.
// The library slot and Core instance lock protect cooperative writers;
// an external administrator modifying a private directory is unsupported.
type fullRenderWorkspace struct {
	root       *os.Root
	lib        *assets.Library
	name, path string
	identity   string
}

func (w *fullRenderWorkspace) Close() { _ = w.root.Close() }

func openFullRenderWorkspace(l *assets.Library, id, identity string, create bool) (*fullRenderWorkspace, error) {
	if l == nil || !validProxyID(id) || !validProxySHA(identity) {
		return nil, jobs.ErrInvalid
	}
	name := id + fullRenderWorkSuffix
	p := filepath.Join(l.Path, name)
	parent, err := l.Root.Stat(".")
	if err != nil {
		return nil, err
	}
	actual, err := gcExistingPath(l.Path, true)
	if err != nil || !os.SameFile(parent, actual) {
		return nil, jobs.ErrConflict
	}
	st, err := l.Root.Lstat(name)
	created := false
	if errors.Is(err, os.ErrNotExist) && create {
		if err = l.Root.Mkdir(name, 0700); err != nil {
			return nil, err
		}
		created = true
		st, err = l.Root.Lstat(name)
	}
	if err != nil {
		return nil, err
	}
	if !st.IsDir() || st.Mode()&os.ModeSymlink != 0 {
		return nil, jobs.ErrConflict
	}
	safe, err := gcExistingPath(p, true)
	if err != nil || !os.SameFile(st, safe) {
		return nil, jobs.ErrConflict
	}
	root, err := l.Root.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	w := &fullRenderWorkspace{root: root, lib: l, name: name, path: p, identity: identity}
	if created {
		f, e := root.OpenFile(fullRenderMarker, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if e == nil {
			_, e = f.WriteString(identity + "\n")
			if e == nil {
				e = f.Sync()
			}
			e = errors.Join(e, f.Close())
		}
		if e != nil {
			w.Close()
			return nil, e
		}
	}
	if err = w.check(); err != nil {
		w.Close()
		return nil, err
	}
	return w, nil
}
func (w *fullRenderWorkspace) check() error {
	st, err := w.root.Stat(".")
	if err != nil {
		return err
	}
	now, err := gcExistingPath(w.path, true)
	if err != nil || !os.SameFile(st, now) {
		return jobs.ErrConflict
	}
	mark, err := w.root.Lstat(fullRenderMarker)
	if err != nil || !mark.Mode().IsRegular() || mark.Size() != 65 {
		return jobs.ErrConflict
	}
	f, err := w.root.Open(fullRenderMarker)
	if err != nil {
		return err
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !os.SameFile(mark, opened) {
		return jobs.ErrConflict
	}
	b, err := io.ReadAll(io.LimitReader(f, 66))
	if err != nil || !bytes.Equal(b, []byte(w.identity+"\n")) {
		return jobs.ErrConflict
	}
	return nil
}
func (w *fullRenderWorkspace) file(name string) (string, error) {
	if name == "" || name != filepath.Base(name) || strings.ContainsAny(name, "/\\:\x00\r\n") || name == "." || name == ".." {
		return "", jobs.ErrInvalid
	}
	if err := w.check(); err != nil {
		return "", err
	}
	return filepath.Join(w.path, name), nil
}

type renderFirstIntent struct {
	Version      int    `json:"version"`
	DataID       string `json:"data_id"`
	JobID        string `json:"job_id"`
	PlanSHA256   string `json:"plan_sha256"`
	PinsSHA256   string `json:"pins_sha256"`
	SectionIndex int    `json:"section_index"`
}

func expectedFirstIntent(cp jobs.RenderCheckpoint) renderFirstIntent {
	return renderFirstIntent{Version: 1, DataID: cp.DataID, JobID: cp.JobID, PlanSHA256: cp.PlanSHA256, PinsSHA256: cp.PinsSHA256, SectionIndex: 0}
}
func (w *fullRenderWorkspace) verifyFirstIntent(cp jobs.RenderCheckpoint) error {
	if cp.Final != nil || len(cp.Sections) != 0 || cp.PinsSHA256 != w.identity || w.name != cp.JobID+fullRenderWorkSuffix {
		return jobs.ErrConflict
	}
	if e := w.check(); e != nil {
		return e
	}
	st, e := w.root.Lstat(fullRenderFirstIntent)
	if e != nil {
		return e
	}
	if !st.Mode().IsRegular() || st.Size() < 1 || st.Size() > 1024 {
		return jobs.ErrConflict
	}
	f, e := w.root.Open(fullRenderFirstIntent)
	if e != nil {
		return e
	}
	defer f.Close()
	opened, e := f.Stat()
	if e != nil || !os.SameFile(st, opened) || opened.Size() != st.Size() {
		return jobs.ErrConflict
	}
	raw, e := io.ReadAll(io.LimitReader(f, 1025))
	if e != nil {
		return e
	}
	expected, e := json.Marshal(expectedFirstIntent(cp))
	if e != nil || !bytes.Equal(raw, expected) {
		return jobs.ErrConflict
	}
	return nil
}

// An intent is NOT a completed media receipt. It establishes that a live
// owner reached the first encode boundary with no published final. Explicit
// restart may use a new lease-specific filename, but never adopts or deletes
// any previous uncommitted scratch or output.
func (w *fullRenderWorkspace) writeFirstIntent(ctx context.Context, j jobs.Job, cp jobs.RenderCheckpoint) error {
	if cp.Final != nil || len(cp.Sections) != 0 || cp.JobID != j.ID || cp.PinsSHA256 != w.identity {
		return jobs.ErrConflict
	}
	if e := w.lib.Store.CheckLeaseChecked(ctx, j); e != nil {
		return e
	}
	if e := w.verifyFirstIntent(cp); e == nil {
		return nil
	} else if !errors.Is(e, os.ErrNotExist) {
		return e
	}
	raw, e := json.Marshal(expectedFirstIntent(cp))
	if e != nil {
		return e
	}
	f, e := w.root.OpenFile(fullRenderFirstIntent, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if e != nil {
		return e
	}
	n, e := f.Write(raw)
	if e == nil && n != len(raw) {
		e = io.ErrShortWrite
	}
	if e == nil {
		e = f.Sync()
	}
	e = errors.Join(e, f.Close())
	if e != nil {
		return e
	}
	if e = w.verifyFirstIntent(cp); e != nil {
		return e
	}
	return w.lib.Store.CheckLeaseChecked(ctx, j)
}

// Sync and hash a file using a bounded reader. No symlink/size/path identity
// changes can be accepted as a durable receipt.
func hashFullRenderFile(ctx context.Context, root *os.Root, name string, limit int64, syncFile bool) (string, int64, error) {
	if limit <= 0 {
		return "", 0, jobs.ErrInvalid
	}
	st, err := root.Lstat(name)
	if err != nil {
		return "", 0, err
	}
	if !st.Mode().IsRegular() || st.Size() < 1 || st.Size() > limit {
		return "", 0, jobs.ErrConflict
	}
	flags := os.O_RDONLY
	if syncFile {
		flags = os.O_RDWR
	}
	f, err := root.OpenFile(name, flags, 0)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	before, err := f.Stat()
	if err != nil || !os.SameFile(before, st) || before.Size() != st.Size() {
		return "", 0, jobs.ErrConflict
	}
	if syncFile {
		if err = f.Sync(); err != nil {
			return "", 0, err
		}
	}
	h := sha256.New()
	n, err := io.CopyBuffer(h, io.LimitReader(hashContextReader{ctx: ctx, r: f}, limit+1), make([]byte, 64<<10))
	if err != nil {
		return "", 0, err
	}
	after, err := root.Lstat(name)
	if err != nil || n != st.Size() || !after.Mode().IsRegular() || !os.SameFile(st, after) || after.Size() != n || !after.ModTime().Equal(st.ModTime()) {
		return "", 0, jobs.ErrConflict
	}
	return hex.EncodeToString(h.Sum(nil)), n, ctx.Err()
}

// Bounded global accounting includes all retained full-render workspaces,
// including orphan scratch files. Unknown/symlink entries fail closed.
func fullRenderStagingUsage(ctx context.Context, l *assets.Library) (int64, error) {
	dir, err := l.Root.Open(".")
	if err != nil {
		return 0, err
	}
	defer dir.Close()
	var total int64
	count := 0
	var scan func(string, int) error
	scan = func(name string, depth int) error {
		if depth > 4 {
			return jobs.ErrConflict
		}
		d, e := l.Root.Open(name)
		if e != nil {
			return e
		}
		defer d.Close()
		for {
			if e = ctx.Err(); e != nil {
				return e
			}
			entries, readErr := d.ReadDir(128)
			for _, entry := range entries {
				count++
				if count > fullRenderMaxScan {
					return jobs.ErrConflict
				}
				p := filepath.Join(name, entry.Name())
				st, e := l.Root.Lstat(p)
				if e != nil {
					return e
				}
				if st.IsDir() && st.Mode()&os.ModeSymlink == 0 {
					if e = scan(p, depth+1); e != nil {
						return e
					}
					continue
				}
				if !st.Mode().IsRegular() || st.Size() < 0 || st.Size() > math.MaxInt64-total {
					return jobs.ErrConflict
				}
				total += st.Size()
			}
			if errors.Is(readErr, io.EOF) {
				return nil
			}
			if readErr != nil {
				return readErr
			}
		}
	}
	for {
		entries, e := dir.ReadDir(128)
		if e != nil && !errors.Is(e, io.EOF) {
			return 0, e
		}
		for _, entry := range entries {
			count++
			if count > fullRenderMaxScan {
				return 0, jobs.ErrConflict
			}
			name := entry.Name()
			if !strings.HasSuffix(name, fullRenderWorkSuffix) || !validProxyID(strings.TrimSuffix(name, fullRenderWorkSuffix)) {
				continue
			}
			if !entry.IsDir() || entry.Type()&os.ModeSymlink != 0 {
				return 0, jobs.ErrConflict
			}
			err = scan(name, 0)
			if err != nil {
				return 0, err
			}
		}
		if errors.Is(e, io.EOF) {
			break
		}
	}
	return total, nil
}
func fullRenderBudget(ctx context.Context, l *assets.Library, ceiling int64) (int64, error) {
	return fullRenderBudgetWithHeadroom(ctx, l, ceiling, 0)
}

func fullRenderBudgetWithHeadroom(ctx context.Context, l *assets.Library, ceiling, headroom int64) (int64, error) {
	used, err := fullRenderStagingUsage(ctx, l)
	if err != nil {
		return 0, err
	}
	free, err := l.FreeBytes()
	if err != nil {
		return 0, err
	}
	return fullRenderAvailable(used, free, l.Reserve, ceiling, headroom)
}

func fullRenderAvailable(used int64, free uint64, reserve, ceiling, headroom int64) (int64, error) {
	if used < 0 || reserve < 0 || ceiling <= 0 || headroom < 0 || headroom > fullRenderStagingQuota {
		return 0, jobs.ErrInvalid
	}
	if used > fullRenderStagingQuota || free <= uint64(reserve) || free-uint64(reserve) <= uint64(headroom) || fullRenderStagingQuota-used <= headroom {
		return 0, assets.ErrSpace
	}
	room := min(ceiling, fullRenderStagingQuota-used-headroom, int64(min(free-uint64(reserve)-uint64(headroom), uint64(fullRenderStagingQuota))))
	if room < 1<<20 {
		return 0, assets.ErrSpace
	}
	return room, nil
}

// Same exact local tool binaries and resource profile are required on resume.
// Hash executable bytes with bounded memory, not arbitrary user-supplied paths.
func fullRenderToolProfile(ctx context.Context, ffmpeg, ffprobe string, threads int) (string, error) {
	names := []string{ffmpeg, ffprobe}
	defaults := []string{"ffmpeg", "ffprobe"}
	h := sha256.New()
	for i, n := range names {
		if n == "" {
			n = defaults[i]
		}
		p, err := exec.LookPath(n)
		if err != nil {
			return "", err
		}
		p, err = filepath.Abs(p)
		if err != nil {
			return "", err
		}
		root, err := os.OpenRoot(filepath.Dir(p))
		if err != nil {
			return "", err
		}
		digest, _, err := hashFullRenderFile(ctx, root, filepath.Base(p), 512<<20, false)
		root.Close()
		if err != nil {
			return "", err
		}
		_, _ = io.WriteString(h, digest+"\n")
	}
	_, _ = io.WriteString(h, string(rune('0'+threads))+"\n"+fullRenderPlanVersion)
	return hex.EncodeToString(h.Sum(nil)), nil
}

// One cooperative watchdog per full render, no unbounded FFmpeg process.
func fullRenderDiskGuard(parent context.Context, l *assets.Library) (context.Context, func()) {
	return fullRenderDiskGuardWith(parent, l.FreeBytes, l.Reserve, 500*time.Millisecond)
}
func fullRenderDiskGuardWith(parent context.Context, freeBytes func() (uint64, error), reserve int64, interval time.Duration) (context.Context, func()) {
	ctx, cancel := context.WithCancelCause(parent)
	check := func() bool {
		free, err := freeBytes()
		if err != nil {
			cancel(jobs.ErrConflict)
			return false
		}
		if free <= uint64(reserve) {
			cancel(assets.ErrSpace)
			return false
		}
		return true
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		if !check() {
			return
		}
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if !check() {
					return
				}
			}
		}
	}()
	return ctx, func() { cancel(nil); <-done }
}
