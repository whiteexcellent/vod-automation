package backupschedule

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/whiteexcellent/vod-automation/internal/instance"
)

var (
	ErrJournalPath   = errors.New("unsafe, aliased or nonprivate schedule journal path")
	ErrJournalIO     = errors.New("backup schedule journal I/O failed")
	ErrJournalExists = errors.New("backup schedule journal already exists")
)

const maxJournalStages = 32

// Journal identifies an explicitly created dedicated private directory. It
// never initializes a missing/corrupt journal on open. The installation binding
// is supplied by a trusted local caller, not derived from the archive name.
type Journal struct{ dir, installation string }

func safeJournalPath(p string) bool {
	if !localAbsolutePath(p) || !utf8.ValidString(p) || strings.ContainsAny(p, "?#") ||
		strings.Contains(strings.TrimPrefix(p, filepath.VolumeName(p)), ":") || strings.IndexFunc(p, unicode.IsControl) >= 0 {
		return false
	}
	parts := strings.Split(filepath.ToSlash(p), "/")
	if len(parts) > 64 {
		return false
	}
	for _, part := range parts {
		if strings.EqualFold(part, ".legacy-local") || strings.HasSuffix(part, ".") || strings.HasSuffix(part, " ") {
			return false
		}
	}
	return true
}

func containsPath(parent, child string) bool {
	rel, err := filepath.Rel(parent, child)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

func journalDisjoint(dir string, c Config) bool {
	return safeJournalPath(c.SourceDir) && safeJournalPath(c.DestinationDir) && !containsPath(dir, c.SourceDir) && !containsPath(c.SourceDir, dir) && !containsPath(dir, c.DestinationDir) && !containsPath(c.DestinationDir, dir)
}

// Walk ancestors without accepting links/reparse points, and verify the
// native handle spelling and file type. The final journal directory must be
// private to the caller (Windows owner/System/Admins; Linux owner only).
// Like offline backup, this assumes a trusted parent and cooperative local
// writers, not hostile same-account or privileged concurrent replacement.
func checkedDirectory(path string, private bool) error {
	if !safeJournalPath(path) {
		return ErrJournalPath
	}
	for p := path; ; p = filepath.Dir(p) {
		info, err := os.Lstat(p)
		if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return ErrJournalPath
		}
		f, err := os.Open(p)
		if err != nil {
			return ErrJournalPath
		}
		actual, err := f.Stat()
		ok := err == nil && os.SameFile(info, actual) && nativeJournalCheck(f, p, true, private && p == path)
		f.Close()
		if !ok {
			return ErrJournalPath
		}
		if filepath.Dir(p) == p {
			break
		}
	}
	return nil
}

func checkedRecord(path string) (*os.File, error) {
	if !safeJournalPath(path) {
		return nil, ErrJournalPath
	}
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return nil, ErrJournalPath
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, ErrJournalPath
	}
	actual, err := f.Stat()
	if err != nil || !os.SameFile(info, actual) || !nativeJournalCheck(f, path, false, true) {
		f.Close()
		return nil, ErrJournalPath
	}
	return f, nil
}

func (j *Journal) checkConfig(c Config) error {
	if err := j.checkDestination(c); err != nil {
		return err
	}
	if checkedDirectory(c.SourceDir, false) != nil {
		return ErrJournalPath
	}
	return nil
}

func (j *Journal) checkDestination(c Config) error {
	if !validJournalConfig(c) || !journalDisjoint(j.dir, c) || c.InstallationID != j.installation {
		return ErrJournalPath
	}
	if checkedDirectory(c.DestinationDir, false) != nil {
		return ErrJournalPath
	}
	return nil
}

func recordName(seq uint64) string { return fmt.Sprintf("record-%06d.json", seq) }

func stageName(s string) bool {
	if !strings.HasPrefix(s, ".journal-stage-") {
		return false
	}
	x := strings.TrimPrefix(s, ".journal-stage-")
	if len(x) == 0 || len(x) > 20 {
		return false
	}
	for _, c := range x {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

func recordSequence(s string) (uint64, bool) {
	if len(s) != len(recordName(1)) || !strings.HasPrefix(s, "record-") || !strings.HasSuffix(s, ".json") {
		return 0, false
	}
	n, err := strconv.ParseUint(s[7:13], 10, 64)
	return n, err == nil && n >= 1 && n <= MaxJournalRecords && s == recordName(n)
}

func (j *Journal) append(ctx context.Context, seq uint64, raw []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(raw) == 0 || len(raw) > maxJournalRecordBytes || seq == 0 || seq > MaxJournalRecords {
		return ErrJournalInvalid
	}
	if err := checkedDirectory(j.dir, true); err != nil {
		return err
	}
	tmp, err := createJournalStage(j.dir, ".journal-stage-")
	if err != nil {
		return ErrJournalIO
	}
	name := tmp.Name()
	stageInfo, statErr := tmp.Stat()
	defer func() {
		// A successful rename removes this name. Never unlink a replacement
		// that appeared at the old stage name after publication.
		if statErr == nil {
			if st, e := os.Lstat(name); e == nil && os.SameFile(stageInfo, st) {
				_ = os.Remove(name)
			}
		}
	}()
	defer tmp.Close()
	if statErr != nil || !nativeJournalCheck(tmp, name, false, true) {
		return ErrJournalPath
	}
	if n, e := tmp.Write(raw); e != nil || n != len(raw) {
		return ErrJournalIO
	}
	if tmp.Sync() != nil || tmp.Close() != nil {
		return ErrJournalIO
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	final := filepath.Join(j.dir, recordName(seq))
	if err = nativeJournalPublish(name, final); err != nil {
		return err
	}
	// A sync/rename error or read-back mismatch is uncertain. Never rewrite.
	f, err := checkedRecord(final)
	if err != nil {
		return err
	}
	got, err := io.ReadAll(io.LimitReader(f, maxJournalRecordBytes+1))
	closeErr := f.Close()
	if err != nil || closeErr != nil || !bytes.Equal(got, raw) {
		return ErrJournalIO
	}
	return nil
}

func (j *Journal) load(ctx context.Context) (*Session, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := checkedDirectory(j.dir, true); err != nil {
		return nil, err
	}
	dir, err := os.Open(j.dir)
	if err != nil {
		return nil, ErrJournalIO
	}
	entries, err := dir.ReadDir(MaxJournalRecords + maxJournalStages + 2)
	closeErr := dir.Close()
	if err != nil && !errors.Is(err, io.EOF) || closeErr != nil {
		return nil, ErrJournalIO
	}
	if len(entries) > MaxJournalRecords+maxJournalStages+1 {
		return nil, ErrJournalLimit
	}
	var names []string
	stages := 0
	lockSeen := false
	for _, entry := range entries {
		name := entry.Name()
		switch {
		case name == "core.lock":
			lockSeen = true
		case stageName(name):
			stages++
			if stages > maxJournalStages {
				return nil, ErrJournalLimit
			}
			f, e := checkedRecord(filepath.Join(j.dir, name))
			if e != nil {
				return nil, e
			}
			st, e := f.Stat()
			closeErr := f.Close()
			if e != nil || closeErr != nil || st.Size() < 0 || st.Size() > maxJournalRecordBytes {
				return nil, ErrJournalInvalid
			}
		case entry.Type().IsRegular():
			if _, ok := recordSequence(name); !ok {
				return nil, ErrJournalInvalid
			}
			names = append(names, name)
		default:
			return nil, ErrJournalInvalid
		}
	}
	if !lockSeen || len(names) == 0 {
		return nil, ErrJournalInvalid
	}
	sort.Strings(names)
	s := &Session{appendRecord: j.append, validateConfig: j.checkConfig, validateDestination: j.checkDestination}
	for i, name := range names {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if name != recordName(uint64(i+1)) {
			return nil, ErrJournalInvalid
		}
		f, e := checkedRecord(filepath.Join(j.dir, name))
		if e != nil {
			return nil, e
		}
		raw, e := io.ReadAll(io.LimitReader(f, maxJournalRecordBytes+1))
		closeErr := f.Close()
		if e != nil || closeErr != nil {
			return nil, ErrJournalIO
		}
		event, e := decodeJournalEvent(raw)
		if e != nil {
			return nil, e
		}
		s.state, e = applyJournalEvent(s.state, s.previous, event)
		if e != nil {
			return nil, e
		}
		s.previous = eventDigest(raw)
		if s.state.Config.InstallationID != j.installation || !journalDisjoint(j.dir, s.state.Config) {
			return nil, ErrJournalInvalid
		}
	}
	return s, nil
}

// CreateJournal exclusively creates a new directory and first record. If
// initialization is interrupted, it deliberately leaves the directory for
// operator review; OpenJournal cannot turn incomplete initialization into
// a fresh schedule. Parent must already exist and be trusted.
func CreateJournal(ctx context.Context, dir string, c Config, now time.Time) (*Journal, error) {
	if ctx == nil || !safeJournalPath(dir) || filepath.Dir(dir) == dir || !token(c.InstallationID) || now.IsZero() || !utcSecond(now.UTC().Truncate(time.Second)) {
		return nil, ErrJournalPath
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	j := &Journal{dir: dir, installation: c.InstallationID}
	if err := j.checkConfig(c); err != nil {
		return nil, err
	}
	if err := checkedDirectory(filepath.Dir(dir), false); err != nil {
		return nil, err
	}
	if _, err := os.Lstat(dir); err == nil {
		return nil, ErrJournalExists
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, ErrJournalPath
	}
	if err := nativeJournalMkdir(dir); err != nil {
		return nil, err
	}
	if err := checkedDirectory(dir, true); err != nil {
		return nil, err
	}
	if err := prepareJournalLock(dir); err != nil {
		return nil, err
	}
	lock, err := instance.Acquire(dir)
	if err != nil {
		return nil, err
	}
	defer lock.Close()
	f, err := checkedRecord(filepath.Join(dir, "core.lock"))
	if err != nil {
		return nil, err
	}
	f.Close()
	s := &Session{appendRecord: j.append, validateConfig: j.checkConfig, validateDestination: j.checkDestination}
	if _, err = s.commit(ctx, 0, now, journalEvent{Kind: "init", Config: &c}); err != nil {
		return nil, err
	}
	return j, nil
}

func OpenJournal(ctx context.Context, dir, installation string) (*Journal, error) {
	if ctx == nil || !safeJournalPath(dir) || filepath.Dir(dir) == dir || !token(installation) {
		return nil, ErrJournalPath
	}
	j := &Journal{dir: dir, installation: installation}
	if err := j.WithSession(ctx, func(*Session) error { return nil }); err != nil {
		return nil, err
	}
	return j, nil
}

// WithSession acquires a nonblocking native lock for the complete callback.
// Reopen on uncertainty; callers must not retain or share the session outside
// the callback. It does not acquire Core's source lock (the backup adapter
// acquires that second, and holds it through publication).
func (j *Journal) WithSession(ctx context.Context, use func(*Session) error) error {
	if j == nil || ctx == nil || use == nil || !token(j.installation) {
		return ErrJournalInvalid
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := checkedDirectory(j.dir, true); err != nil {
		return err
	}
	// Missing journal/lock is corruption, never implicit creation on open.
	for _, name := range []string{recordName(1), "core.lock"} {
		f, err := checkedRecord(filepath.Join(j.dir, name))
		if err != nil {
			return err
		}
		f.Close()
	}
	lock, err := instance.Acquire(j.dir)
	if err != nil {
		return err
	}
	defer lock.Close()
	s, err := j.load(ctx)
	if err != nil {
		return err
	}
	defer func() { s.mu.Lock(); s.closed = true; s.mu.Unlock() }()
	return use(s)
}
