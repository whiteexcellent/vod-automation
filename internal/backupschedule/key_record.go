package backupschedule

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
)

// The private file boundary is shared with the journal's checked local
// directory, ownership, ACL and native no-replace publication primitives.
// Only the dedicated backupkey provider may supply authenticated ciphertext.
const (
	ProtectedKeyMagic     = "VODBKEY1\n"
	MaxProtectedKeyRecord = 64 << 10
)

// Preserve the original Windows DPAPI name; Linux credentials use their
// own protected format and are not cross-platform recovery copies.
func ProtectedKeyRecordName() string {
	if runtime.GOOS == "linux" {
		return "backup-key.systemd"
	}
	return "backup-key.dpapi"
}

// CheckProtectedKeyLocation validates a dedicated, independent store location.
// Source and archive directories may be lost during reconciliation, so this
// checks their lexical separation without requiring them to exist.
func CheckProtectedKeyLocation(dir, journal, source, destination string) error {
	if !safeJournalPath(dir) || filepath.Dir(dir) == dir {
		return ErrJournalPath
	}
	for _, other := range []string{journal, source, destination} {
		if !safeJournalPath(other) || containsPath(dir, other) || containsPath(other, dir) {
			return ErrJournalPath
		}
	}
	return nil
}

func validProtectedKeyRecord(raw []byte) bool {
	return len(raw) > len(ProtectedKeyMagic) && len(raw) <= MaxProtectedKeyRecord &&
		bytes.HasPrefix(raw, []byte(ProtectedKeyMagic))
}

// Check the exact directory identity as well as the current native path and
// ACL. Parent/store handles are retained through publication and readback;
// replacement of either name is a hard failure under the trusted-parent
// contract, never a reason to adopt the replacement.
func openProtectedDirectory(path string, private bool) (*os.File, os.FileInfo, error) {
	if err := checkedDirectory(path, private); err != nil {
		return nil, nil, err
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, ErrJournalPath
	}
	info, err := f.Stat()
	current, pathErr := os.Lstat(path)
	if err != nil || pathErr != nil || !info.IsDir() || !os.SameFile(info, current) ||
		!nativeJournalCheck(f, path, true, private) {
		f.Close()
		return nil, nil, ErrJournalPath
	}
	return f, info, nil
}

func recheckProtectedDirectory(f *os.File, path string, private bool, before os.FileInfo) bool {
	if checkedDirectory(path, private) != nil {
		return false
	}
	after, err := f.Stat()
	current, pathErr := os.Lstat(path)
	return err == nil && pathErr == nil && after.IsDir() &&
		os.SameFile(before, after) && os.SameFile(before, current) &&
		nativeJournalCheck(f, path, true, private)
}

// CreateProtectedKeyRecord is an explicit, non-replacing operation. The new
// directory is created with the native private ACL/mode; existing directories,
// even empty ones, are never adopted. Interrupted or uncertain publication
// leaves evidence for operator review. No plaintext is accepted by contract.
func CreateProtectedKeyRecord(ctx context.Context, dir, journal, source, destination string, ciphertext []byte) error {
	if ctx == nil || !validProtectedKeyRecord(ciphertext) {
		return ErrJournalInvalid
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := CheckProtectedKeyLocation(dir, journal, source, destination); err != nil {
		return err
	}
	parentPath := filepath.Dir(dir)
	parent, parentInfo, err := openProtectedDirectory(parentPath, false)
	if err != nil {
		return err
	}
	defer parent.Close()
	if _, err := os.Lstat(dir); err == nil {
		return ErrJournalExists
	} else if !errors.Is(err, os.ErrNotExist) {
		return ErrJournalPath
	}
	if err := nativeJournalMkdir(dir); err != nil {
		return err
	}
	store, storeInfo, err := openProtectedDirectory(dir, true)
	if err != nil {
		return err
	}
	defer store.Close()
	if !recheckProtectedDirectory(parent, parentPath, false, parentInfo) {
		return ErrJournalPath
	}
	f, err := createJournalStage(dir, ".key-stage-")
	if err != nil {
		return ErrJournalIO
	}
	name := f.Name()
	defer f.Close()
	// Preserve a failed stage; it contains only protected ciphertext.
	before, err := f.Stat()
	if err != nil || !nativeJournalCheck(f, name, false, true) {
		return ErrJournalPath
	}
	if n, err := f.Write(ciphertext); err != nil || n != len(ciphertext) {
		return ErrJournalIO
	}
	if f.Sync() != nil || f.Close() != nil {
		return ErrJournalIO
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if !recheckProtectedDirectory(parent, parentPath, false, parentInfo) ||
		!recheckProtectedDirectory(store, dir, true, storeInfo) {
		return ErrJournalPath
	}
	stage, err := checkedRecord(name)
	if err != nil {
		return err
	}
	current, statErr := stage.Stat()
	closeErr := stage.Close()
	if statErr != nil || closeErr != nil || !os.SameFile(before, current) || current.Size() != int64(len(ciphertext)) {
		return ErrJournalPath
	}
	final := filepath.Join(dir, ProtectedKeyRecordName())
	if err := nativeJournalPublish(name, final); err != nil {
		return ErrJournalUncertain
	}
	got, err := ReadProtectedKeyRecord(ctx, dir, journal, source, destination)
	published, publishedErr := os.Lstat(final)
	if err != nil || publishedErr != nil || !os.SameFile(before, published) || !bytes.Equal(got, ciphertext) ||
		!recheckProtectedDirectory(parent, parentPath, false, parentInfo) ||
		!recheckProtectedDirectory(store, dir, true, storeInfo) {
		return ErrJournalUncertain
	}
	return nil
}

// ReadProtectedKeyRecord reads exactly one bounded single-link private file.
// Unknown or incomplete store contents are never repaired or overwritten.
func ReadProtectedKeyRecord(ctx context.Context, dir, journal, source, destination string) ([]byte, error) {
	if ctx == nil {
		return nil, ErrJournalInvalid
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := CheckProtectedKeyLocation(dir, journal, source, destination); err != nil {
		return nil, err
	}
	parentPath := filepath.Dir(dir)
	parent, parentInfo, err := openProtectedDirectory(parentPath, false)
	if err != nil {
		return nil, err
	}
	defer parent.Close()
	d, storeInfo, err := openProtectedDirectory(dir, true)
	if err != nil {
		return nil, err
	}
	defer d.Close()
	entries, err := d.ReadDir(2)
	if (err != nil && !errors.Is(err, io.EOF)) || len(entries) != 1 || entries[0].Name() != ProtectedKeyRecordName() {
		return nil, ErrJournalInvalid
	}
	path := filepath.Join(dir, ProtectedKeyRecordName())
	f, err := checkedRecord(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	before, err := f.Stat()
	if err != nil || before.Size() <= int64(len(ProtectedKeyMagic)) || before.Size() > MaxProtectedKeyRecord {
		return nil, ErrJournalInvalid
	}
	raw, err := io.ReadAll(io.LimitReader(f, MaxProtectedKeyRecord+1))
	after, statErr := f.Stat()
	current, pathErr := os.Lstat(path)
	if err != nil || statErr != nil || pathErr != nil || !os.SameFile(before, after) || !os.SameFile(before, current) ||
		after.Size() != before.Size() || !after.ModTime().Equal(before.ModTime()) || int64(len(raw)) != before.Size() || !validProtectedKeyRecord(raw) ||
		!nativeJournalCheck(f, path, false, true) ||
		!recheckProtectedDirectory(parent, parentPath, false, parentInfo) ||
		!recheckProtectedDirectory(d, dir, true, storeInfo) {
		return nil, ErrJournalInvalid
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return raw, nil
}
