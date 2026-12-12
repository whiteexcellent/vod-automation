package diagnostics

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"
)

const (
	MaxDirectoryFiles       = 32
	MaxDirectoryBytes int64 = 8 << 20
)

// Exporter uses an existing, dedicated, trusted private directory selected
// locally by the operator. The integration must own the directory exclusively
// (including across processes); this is not a hostile shared-directory API.
// No automatic disk pruning, raw filesystem ingestion or directory creation.
type Exporter struct {
	mu   sync.Mutex
	root *os.Root
}

// ExportResult contains a generated basename, never an absolute path. If
// Published is true, publication occurred even if cleanup/durability failed;
// callers must report that distinction and must not automatically retry.
type ExportResult struct {
	Name      string
	Bytes     int
	Published bool
}

func validPath(p string) bool {
	if len(p) > 4096 || !utf8.ValidString(p) || !filepath.IsAbs(p) || filepath.Clean(p) != p || filepath.Dir(p) == p {
		return false
	}
	for _, r := range p {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return false
		}
	}
	for _, part := range strings.FieldsFunc(p, func(r rune) bool { return r == '/' || r == '\\' }) {
		if strings.EqualFold(strings.TrimRight(part, " ."), ".legacy-local") {
			return false
		}
	}
	return true
}

func OpenExporter(dir string) (*Exporter, error) {
	if !validPath(dir) {
		return nil, ErrInvalid
	}
	if !localVolume(dir) {
		return nil, ErrUnavailable
	}
	// Check ancestors from the volume root down without following an existing
	// symlink/junction. A trusted local owner must still exclude concurrent
	// directory replacement; final opened-handle identity is checked below.
	var ancestors []string
	for p := dir; filepath.Dir(p) != p; p = filepath.Dir(p) {
		ancestors = append(ancestors, p)
	}
	for i := len(ancestors) - 1; i >= 0; i-- {
		st, err := os.Lstat(ancestors[i])
		if err != nil || !st.IsDir() || !plainDirectory(st) {
			return nil, ErrUnavailable
		}
	}
	st, err := os.Lstat(dir)
	if err != nil || !st.IsDir() || st.Mode()&os.ModeSymlink != 0 {
		return nil, ErrUnavailable
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, ErrUnavailable
	}
	f, err := root.Open(".")
	if err != nil {
		root.Close()
		return nil, ErrUnavailable
	}
	opened, statErr := f.Stat()
	ok := statErr == nil && os.SameFile(st, opened) && checkDirectory(f, dir)
	closeErr := f.Close()
	if !ok || closeErr != nil {
		root.Close()
		return nil, ErrUnavailable
	}
	return &Exporter{root: root}, nil
}

func (e *Exporter) Close() error {
	if e == nil {
		return ErrClosed
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.root == nil {
		return nil
	}
	err := e.root.Close()
	e.root = nil
	if err != nil {
		return ErrIO
	}
	return nil
}

func canceled(ctx context.Context) error {
	if ctx == nil {
		return ErrInvalid
	}
	if err := ctx.Err(); err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return context.DeadlineExceeded
		}
		return context.Canceled
	}
	return nil
}

// Export copies only the bounded selected snapshot into an exclusive staged
// file, syncs it, then atomically adds the final name without replacement.
// Cancellation is checked before publication; after publication it cannot undo
// a visible result. Local filesystem syscalls themselves may not be cancellable.
func (e *Exporter) Export(ctx context.Context, l *Log, s Selection) (ExportResult, error) {
	var id [16]byte
	if err := canceled(ctx); err != nil {
		return ExportResult{}, err
	}
	if _, err := rand.Read(id[:]); err != nil || id == ([16]byte{}) {
		return ExportResult{}, ErrUnavailable
	}
	return e.export(ctx, l, s, id)
}

func (e *Exporter) export(ctx context.Context, l *Log, s Selection, id [16]byte) (ExportResult, error) {
	if e == nil || id == ([16]byte{}) {
		return ExportResult{}, ErrInvalid
	}
	if err := canceled(ctx); err != nil {
		return ExportResult{}, err
	}
	if !e.mu.TryLock() {
		return ExportResult{}, ErrBusy
	}
	defer e.mu.Unlock()
	if e.root == nil {
		return ExportResult{}, ErrClosed
	}
	snapshot, err := l.Snapshot(s)
	if err != nil {
		return ExportResult{}, err
	}
	raw, err := json.Marshal(snapshot)
	if err != nil {
		return ExportResult{}, ErrIO
	}
	if len(raw)+1 > MaxSnapshotBytes {
		return ExportResult{}, ErrQuota
	}
	raw = append(raw, '\n')
	if err = e.checkQuota(int64(len(raw))); err != nil {
		return ExportResult{}, err
	}
	return publishSnapshot(ctx, e.root, raw, id)
}

// Count every directory entry (including unknown or interrupted files), never
// read their contents, and refuse to add anything if capacity is uncertain.
// Reserve two names/bytes conservatively for staging + publication overlap.
// The caller must prevent other processes/actors writing this directory.
func (e *Exporter) checkQuota(size int64) error {
	d, err := e.root.Open(".")
	if err != nil {
		return ErrIO
	}
	entries, readErr := d.ReadDir(MaxDirectoryFiles + 1)
	closeErr := d.Close()
	if readErr != nil && !errors.Is(readErr, io.EOF) || closeErr != nil {
		return ErrIO
	}
	if len(entries)+2 > MaxDirectoryFiles {
		return ErrQuota
	}
	var used int64
	for _, entry := range entries {
		st, err := e.root.Lstat(entry.Name())
		if err != nil || !st.Mode().IsRegular() || st.Size() < 0 {
			return ErrQuota
		}
		if st.Size() > MaxDirectoryBytes-used {
			return ErrQuota
		}
		used += st.Size()
	}
	if size <= 0 || size > MaxSnapshotBytes || size*2 > MaxDirectoryBytes-used {
		return ErrQuota
	}
	return nil
}

func safeFileError(err error) error {
	if errors.Is(err, os.ErrExist) {
		return ErrCollision
	}
	return ErrIO
}

// Only used for this invocation's exclusively created stage. We never remove
// a file based on a filename pattern, age or a previous process's marker.
func removeOwned(root *os.Root, name string, expected os.FileInfo) error {
	if expected == nil {
		return ErrCleanup
	}
	current, err := root.Lstat(name)
	if err != nil || !current.Mode().IsRegular() || !os.SameFile(current, expected) {
		return ErrCleanup
	}
	if err = root.Remove(name); err != nil {
		return ErrCleanup
	}
	return nil
}

func publishSnapshot(ctx context.Context, root *os.Root, raw []byte, id [16]byte) (out ExportResult, retErr error) {
	if err := canceled(ctx); err != nil {
		return out, err
	}
	if root == nil || len(raw) == 0 || len(raw) > MaxSnapshotBytes || id == ([16]byte{}) {
		return out, ErrInvalid
	}
	base := hex.EncodeToString(id[:])
	name := "support-" + base + ".json"
	stage := ".support-" + base + ".partial"
	// Avoid unnecessary staging if final already exists, while still relying
	// on the actual no-replace link operation to fence a publication race.
	if _, err := root.Lstat(name); err == nil {
		return out, ErrCollision
	} else if !errors.Is(err, os.ErrNotExist) {
		return out, ErrIO
	}
	f, err := root.OpenFile(stage, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return out, safeFileError(err)
	}
	created, statErr := f.Stat()
	open := true
	defer func() {
		if open {
			if err := f.Close(); err != nil {
				retErr = errors.Join(retErr, ErrIO)
			}
		}
		if err := removeOwned(root, stage, created); err != nil {
			retErr = errors.Join(retErr, err)
		}
		if out.Published {
			if !syncDirectory(root) {
				retErr = errors.Join(retErr, ErrDurability)
			}
		}
	}()
	if statErr != nil || !created.Mode().IsRegular() || !singleLink(f) {
		return out, ErrIO
	}
	for offset := 0; offset < len(raw); {
		if err = canceled(ctx); err != nil {
			return out, err
		}
		end := min(offset+(32<<10), len(raw))
		n, writeErr := f.Write(raw[offset:end])
		if writeErr != nil || n != end-offset {
			return out, ErrIO
		}
		offset = end
	}
	if err = f.Sync(); err != nil {
		return out, ErrIO
	}
	st, err := f.Stat()
	if err != nil || !os.SameFile(st, created) || st.Size() != int64(len(raw)) || !singleLink(f) {
		return out, ErrIO
	}
	if err = f.Close(); err != nil {
		open = false
		return out, ErrIO
	}
	open = false
	current, err := root.Lstat(stage)
	if err != nil || !current.Mode().IsRegular() || !os.SameFile(current, created) || current.Size() != st.Size() || !current.ModTime().Equal(st.ModTime()) {
		return out, ErrIO
	}
	if err = canceled(ctx); err != nil {
		return out, err
	}
	// Root.Link confines both names to the opened directory and never
	// replaces an existing destination. Both names are generated basenames.
	if err = root.Link(stage, name); err != nil {
		return out, safeFileError(err)
	}
	out = ExportResult{Name: name, Bytes: len(raw), Published: true}
	final, err := root.Lstat(name)
	if err != nil || !final.Mode().IsRegular() || !os.SameFile(final, created) || final.Size() != st.Size() {
		return out, ErrIO
	}
	return out, nil
}
