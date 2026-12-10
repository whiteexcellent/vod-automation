package backup

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
)

var (
	ErrPath      = errors.New("unsafe path, link, or protected legacy directory")
	ErrExists    = errors.New("destination already exists")
	ErrArchive   = errors.New("invalid or unsupported backup archive")
	ErrLimit     = errors.New("backup size or entry limit exceeded")
	ErrDatabase  = errors.New("missing, corrupt, or unsupported application database")
	ErrIntegrity = errors.New("registered media or backup checksum mismatch")
)

// Only explicit local paths are accepted. Resolve the parent before creating
// anything, including Windows short names and junctions.
func absolutePath(raw string) (string, error) {
	if !filepath.IsAbs(raw) || strings.ContainsAny(raw, "\x00\r\n?#") || protectedPath(raw) || !localVolume(raw) {
		return "", ErrPath
	}
	for _, part := range strings.Split(strings.ReplaceAll(raw, "\\", "/"), "/") {
		if part == ".." {
			return "", ErrPath
		}
	}
	p := filepath.Clean(raw)
	if protectedPath(p) {
		return "", ErrPath
	}
	if strings.Contains(strings.TrimPrefix(p, filepath.VolumeName(p)), ":") {
		return "", ErrPath
	}
	return p, nil
}

func protectedPath(p string) bool {
	for _, part := range strings.Split(strings.ReplaceAll(p, "\\", "/"), "/") {
		if strings.EqualFold(strings.TrimRight(part, " ."), ".legacy-local") {
			return true
		}
		if part != "" && part != "." && part != ".." && strings.TrimRight(part, " .") != part {
			return true
		}
	}
	return false
}

func existingPath(raw string, directory bool) (string, error) {
	p, err := absolutePath(raw)
	if err != nil {
		return "", err
	}
	// Walk ancestors from the root without following any symlink/junction.
	// In particular, a caller cannot route a local path to a UNC share or
	// a protected legacy directory using an intermediate link.
	var ancestors []string
	for q := filepath.Dir(p); q != p; {
		ancestors = append(ancestors, q)
		parent := filepath.Dir(q)
		if parent == q {
			break
		}
		q = parent
	}
	for i := len(ancestors) - 1; i >= 0; i-- {
		st, e := os.Lstat(ancestors[i])
		if e != nil {
			return "", e
		}
		if !st.IsDir() || st.Mode()&os.ModeSymlink != 0 {
			return "", ErrPath
		}
	}
	info, err := os.Lstat(p)
	if err != nil || directory != info.IsDir() || !directory && !info.Mode().IsRegular() {
		return "", ErrPath
	}
	f, err := os.Open(p)
	if err != nil {
		return "", err
	}
	defer f.Close()
	canonical, err := canonicalHandle(f)
	if err != nil || protectedPath(canonical) || !localVolume(canonical) {
		return "", ErrPath
	}
	st, err := f.Stat()
	if err != nil || directory != st.IsDir() || !directory && !st.Mode().IsRegular() || !os.SameFile(info, st) {
		return "", ErrPath
	}
	if !directory {
		if err = singleLink(f); err != nil {
			return "", err
		}
	}
	return canonical, nil
}

func absentPath(raw string) (string, error) {
	p, err := absolutePath(raw)
	if err != nil {
		return "", err
	}
	parent, err := existingPath(filepath.Dir(p), true)
	if err != nil {
		return "", err
	}
	p = filepath.Join(parent, filepath.Base(p))
	if protectedPath(p) {
		return "", ErrPath
	}
	if _, err = os.Lstat(p); err == nil {
		return "", ErrExists
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	return p, nil
}

// For known internal files, aliases (even to another legitimate file) are
// disallowed. The source directory is caller-controlled and protected by its
// cooperative core lock; malicious concurrent filesystem mutation is outside
// the offline tool's trust model.
func openRegular(path string) (*os.File, error) {
	st, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() || protectedPath(path) {
		return nil, ErrPath
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	ok := false
	defer func() {
		if !ok {
			f.Close()
		}
	}()
	actual, err := f.Stat()
	if err != nil || !actual.Mode().IsRegular() || !os.SameFile(st, actual) {
		return nil, ErrPath
	}
	canonical, err := canonicalHandle(f)
	if err != nil || !samePath(canonical, path) || filepath.Base(canonical) != filepath.Base(path) || protectedPath(canonical) {
		return nil, ErrPath
	}
	if err = singleLink(f); err != nil {
		return nil, err
	}
	ok = true
	return f, nil
}

func checkDirectory(path string) (bool, error) {
	st, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !st.IsDir() {
		return false, ErrPath
	}
	canonical, err := existingPath(path, true)
	if err != nil || !samePath(path, canonical) || filepath.Base(canonical) != filepath.Base(path) {
		return false, ErrPath
	}
	return true, nil
}

func inside(parent, child string) bool {
	if samePath(parent, child) {
		return true
	}
	rel, err := filepath.Rel(parent, child)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

type contextReader struct {
	ctx interface{ Err() error }
	r   io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(p)
}
