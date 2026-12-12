//go:build windows

package adminauth

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"
	"unsafe"

	"golang.org/x/sys/windows"
)

type windowsDirectory struct {
	f              *os.File
	path, id       string
	private, final bool
}
type windowsVerifier struct {
	root, data []windowsDirectory
	lock       *os.File
	lockID     string
	lockOffset windows.Overlapped
	locked     bool
	sid        *windows.SID
	sa         windows.SecurityAttributes
}

func currentSID() (*windows.SID, error) {
	u, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil || u.User.Sid == nil || !u.User.Sid.IsValid() {
		return nil, ErrStoreUnsafe
	}
	sid, err := u.User.Sid.Copy()
	if err != nil {
		return nil, ErrStoreUnsafe
	}
	return sid, nil
}
func privateWindowsSA(sid *windows.SID) (windows.SecurityAttributes, error) {
	// Explicit protected DACL, never chmod or inherited permissions.
	if sid == nil || !sid.IsValid() {
		return windows.SecurityAttributes{}, ErrStoreUnsafe
	}
	s := sid.String()
	sd, err := windows.SecurityDescriptorFromString("O:" + s + "D:P(A;;FA;;;" + s + ")(A;;FA;;;SY)(A;;FA;;;BA)")
	if err != nil {
		return windows.SecurityAttributes{}, ErrStoreUnsafe
	}
	return windows.SecurityAttributes{Length: uint32(unsafe.Sizeof(windows.SecurityAttributes{})), SecurityDescriptor: sd}, nil
}
func trustedWindowsSID(sid, owner *windows.SID, ancestor bool) bool {
	if sid == nil || owner == nil || !sid.IsValid() || !owner.IsValid() {
		return false
	}
	if sid.Equals(owner) || sid.IsWellKnown(windows.WinLocalSystemSid) || sid.IsWellKnown(windows.WinBuiltinAdministratorsSid) {
		return true
	}
	// TrustedInstaller can own protected OS ancestors, not verifier files.
	return ancestor && sid.String() == "S-1-5-80-956008885-3418522649-1831038044-1853292631-2271478464"
}
func windowsACL(f *os.File, sid *windows.SID, private, final bool) bool {
	return windowsPathACL(f, sid, private, final, false)
}

func windowsPathACL(f *os.File, sid *windows.SID, private, final, driveRoot bool) bool {
	if f == nil || sid == nil || !sid.IsValid() || private && !final {
		return false
	}
	sd, err := windows.GetSecurityInfo(windows.Handle(f.Fd()), windows.SE_FILE_OBJECT,
		windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil || sd == nil || !sd.IsValid() {
		return false
	}
	owner, _, err := sd.Owner()
	if err != nil || owner == nil || !owner.IsValid() {
		return false
	}
	if final {
		if !owner.Equals(sid) {
			return false
		}
	} else if !trustedWindowsSID(owner, sid, true) {
		return false
	}
	control, _, err := sd.Control()
	if err != nil || control&windows.SE_DACL_PRESENT == 0 || private && control&windows.SE_DACL_PROTECTED == 0 {
		return false
	}
	acl, _, err := sd.DACL()
	if err != nil || acl == nil || acl.AceCount == 0 || acl.AceCount > 128 {
		return false
	}
	// Private objects must match the protected DACL emitted by
	// privateWindowsSA, including the full access mask for every trusted SID.
	const fileAllAccess uint32 = 0x001F01FF
	if private && acl.AceCount != 3 {
		return false
	}
	privateSeen := map[string]bool{}
	// An untrusted ACE must not allow deletion/replacement of the pinned
	// ancestor, deletion of children, ACL/owner changes, or reparse/attribute
	// changes. Also reject dangerous inheritable permissions: a harmless
	// current directory ACE must not silently authorize a descendant.
	// Ordinary creation of a distinct sibling is not itself replacement.
	const ancestorDanger uint32 = 0x00000010 | 0x00000040 | 0x00000100 | 0x00010000 | 0x00040000 | 0x00080000 | 0x02000000 | 0x10000000 | 0x40000000
	for i := uint32(0); i < uint32(acl.AceCount); i++ {
		var ace *windows.ACCESS_ALLOWED_ACE
		if windows.GetAce(acl, i, &ace) != nil || ace == nil || ace.Header.AceSize < 16 {
			return false
		}
		if ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE && ace.Header.AceType != windows.ACCESS_DENIED_ACE_TYPE {
			return false
		}
		// Only documented simple allow/deny ACE formats. GetSecurityInfo
		// returns a native validated descriptor; check SID extent in the ACE.
		if ace.Header.AceFlags & ^uint8(0x1f) != 0 {
			return false
		}
		// Check the variable SID extent before asking native SID helpers
		// to inspect it. The ACE header and mask occupy the first 8 bytes.
		header := unsafe.Slice((*byte)(unsafe.Pointer(&ace.SidStart)), 8)
		sidSize := 8 + 4*int(header[1])
		if header[0] != 1 || header[1] > 15 || sidSize+8 != int(ace.Header.AceSize) {
			return false
		}
		who := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
		if !who.IsValid() || who.Len() != sidSize {
			return false
		}
		if private {
			if ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE || ace.Header.AceFlags != 0 ||
				uint32(ace.Mask) != fileAllAccess {
				return false
			}
			key := who.String()
			if privateSeen[key] || !trustedWindowsSID(who, sid, false) {
				return false
			}
			privateSeen[key] = true
			continue
		}
		if ace.Header.AceType == windows.ACCESS_DENIED_ACE_TYPE {
			continue
		}
		if !trustedWindowsSID(who, sid, !final) {
			// On a drive root Windows commonly grants Authenticated Users
			// generic RWX + DELETE for inheritance only. It has no effect on
			// the root. Every existing child is opened and checked in turn.
			// Never accept the same writable grant on an effective ACE, on
			// intermediate directories or on the final private objects.
			if driveRoot && !final && ace.Header.AceFlags == windows.OBJECT_INHERIT_ACE|windows.CONTAINER_INHERIT_ACE|windows.INHERIT_ONLY_ACE &&
				who.IsWellKnown(windows.WinAuthenticatedUserSid) && uint32(ace.Mask) == 0xe0010000 {
				continue
			}
			if final || uint32(ace.Mask)&ancestorDanger != 0 {
				return false
			}
		}
	}
	if private {
		system, e1 := windows.CreateWellKnownSid(windows.WinLocalSystemSid)
		admins, e2 := windows.CreateWellKnownSid(windows.WinBuiltinAdministratorsSid)
		return e1 == nil && e2 == nil && privateSeen[sid.String()] &&
			privateSeen[system.String()] && privateSeen[admins.String()]
	}
	return true
}

// Distinguish a drive root used internally during ancestor walking from
// a configured store/data directory. Never open UNC, device, ADS or DOS
// device-name aliases. A normalized handle name must satisfy the same rule.
func windowsPathShape(path string, allowRoot bool) bool {
	v := filepath.VolumeName(path)
	if len(v) != 2 || v[1] != ':' || !(v[0] >= 'a' && v[0] <= 'z' || v[0] >= 'A' && v[0] <= 'Z') ||
		len(path) > 4095 || !utf8.ValidString(path) || !filepath.IsAbs(path) || filepath.Clean(path) != path ||
		strings.ContainsAny(strings.TrimPrefix(path, v), `/:"<>|?*`) ||
		strings.IndexFunc(path, unicode.IsControl) >= 0 {
		return false
	}
	if path == v+`\` {
		return allowRoot
	}
	if !safeStorePath(path) {
		return false
	}
	for _, part := range strings.Split(strings.TrimPrefix(path, v+`\`), `\`) {
		if part == "" || part == "." || part == ".." {
			return false
		}
		// Windows reserves these basenames even with an extension.
		base, _, _ := strings.Cut(part, ".")
		base = strings.ToUpper(strings.TrimRight(base, " "))
		switch base {
		case "CON", "PRN", "AUX", "NUL", "CONIN$", "CONOUT$",
			"COM1", "COM2", "COM3", "COM4", "COM5", "COM6", "COM7", "COM8", "COM9",
			"LPT1", "LPT2", "LPT3", "LPT4", "LPT5", "LPT6", "LPT7", "LPT8", "LPT9",
			"COM¹", "COM²", "COM³", "LPT¹", "LPT²", "LPT³":
			return false
		}
	}
	return true
}
func windowsVolume(path string) bool {
	if !windowsPathShape(path, true) {
		return false
	}
	v := filepath.VolumeName(path)
	p, err := windows.UTF16PtrFromString(v + `\`)
	return err == nil && windows.GetDriveType(p) == windows.DRIVE_FIXED
}
func windowsLocalHandle(f *os.File) bool {
	var flags uint32
	var fs [32]uint16
	err := windows.GetVolumeInformationByHandle(windows.Handle(f.Fd()), nil, 0, nil, nil, &flags, &fs[0], uint32(len(fs)))
	return err == nil && flags&windows.FILE_PERSISTENT_ACLS != 0 && flags&windows.FILE_READ_ONLY_VOLUME == 0 && windows.UTF16ToString(fs[:]) == "NTFS"
}
func windowsFileIdentity(f *os.File, path string, dir bool, sid *windows.SID, private, final bool, limit int64) (string, error) {
	if f == nil || sid == nil || !sid.IsValid() || limit < 0 || !windowsPathShape(path, dir && !private && !final) {
		return "", fmt.Errorf("%w: invalid native path or handle", ErrStoreUnsafe)
	}
	h := windows.Handle(f.Fd())
	var st windows.ByHandleFileInformation
	if windows.GetFileInformationByHandle(h, &st) != nil ||
		st.FileAttributes&(windows.FILE_ATTRIBUTE_REPARSE_POINT|windows.FILE_ATTRIBUTE_DEVICE) != 0 ||
		(st.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0) != dir {
		return "", fmt.Errorf("%w: native type or reparse check rejected", ErrStoreUnsafe)
	}
	if !dir && (st.NumberOfLinks != 1 || uint64(st.FileSizeHigh)<<32|uint64(st.FileSizeLow) > uint64(limit)) {
		return "", fmt.Errorf("%w: file link count or size rejected", ErrStoreUnsafe)
	}
	if !windowsLocalHandle(f) {
		return "", fmt.Errorf("%w: writable local NTFS with persistent ACLs required", ErrStoreUnsupported)
	}
	buf := make([]uint16, 32768)
	n, err := windows.GetFinalPathNameByHandle(h, &buf[0], uint32(len(buf)), 2)
	if err != nil || n == 0 || n >= uint32(len(buf)) {
		return "", ErrStoreUnsafe
	}
	for _, part := range strings.Split(windows.UTF16ToString(buf[:n]), `\`) {
		if strings.EqualFold(part, ".legacy-local") {
			return "", ErrStoreUnsafe
		}
	}
	n, err = windows.GetFinalPathNameByHandle(h, &buf[0], uint32(len(buf)), 0)
	if err != nil || n == 0 || n >= uint32(len(buf)) {
		return "", ErrStoreUnsafe
	}
	p := windows.UTF16ToString(buf[:n])
	const prefix = `\\?\`
	if !strings.HasPrefix(p, prefix) {
		return "", ErrStoreUnsafe
	}
	p = strings.TrimPrefix(p, prefix)
	if !strings.EqualFold(p, path) || !windowsVolume(p) {
		return "", fmt.Errorf("%w: normalized native path mismatch", ErrStoreUnsafe)
	}
	if !windowsPathACL(f, sid, private, final, dir && !final && filepath.Dir(path) == path) {
		return "", fmt.Errorf("%w: owner or DACL policy rejected", ErrStoreUnsafe)
	}
	if st.FileIndexHigh == 0 && st.FileIndexLow == 0 {
		return "", ErrStoreUnsafe
	}
	return fmt.Sprintf("%08x:%08x:%08x", st.VolumeSerialNumber, st.FileIndexHigh, st.FileIndexLow), nil
}
func winOpen(path string, access, share, create, flags uint32, sa *windows.SecurityAttributes) (*os.File, error) {
	if !windowsPathShape(path, true) || !windowsVolume(path) {
		return nil, ErrStoreUnsafe
	}
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, ErrStoreUnsafe
	}
	h, err := windows.CreateFile(p, access, share, sa, create, flags|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(h), "admin-storage")
	if f == nil {
		windows.CloseHandle(h)
		return nil, ErrStoreIO
	}
	return f, nil
}
func windowsStoreOpenError(err, missing error) error {
	switch {
	case errors.Is(err, ErrStoreUnsafe):
		return ErrStoreUnsafe
	case errors.Is(err, windows.ERROR_SHARING_VIOLATION), errors.Is(err, windows.ERROR_LOCK_VIOLATION):
		return ErrStoreBusy
	case errors.Is(err, windows.ERROR_NOT_SUPPORTED), errors.Is(err, windows.ERROR_INVALID_FUNCTION),
		errors.Is(err, windows.ERROR_INVALID_DRIVE):
		return ErrStoreUnsupported
	case errors.Is(err, windows.ERROR_FILE_EXISTS), errors.Is(err, windows.ERROR_ALREADY_EXISTS):
		return ErrStoreConflict
	case errors.Is(err, windows.ERROR_ACCESS_DENIED), errors.Is(err, windows.ERROR_CANT_ACCESS_FILE):
		return ErrStoreUnsafe
	case errors.Is(err, windows.ERROR_FILE_NOT_FOUND), errors.Is(err, windows.ERROR_PATH_NOT_FOUND):
		return missing
	default:
		return ErrStoreIO
	}
}
func validWindowsStoreName(name string) bool {
	switch name {
	case latchName, recordName, anchorName, intentName:
		return true
	default:
		return false
	}
}
func openWindowsDirs(path string, sid *windows.SID, private bool) (dirs []windowsDirectory, err error) {
	if strings.HasPrefix(path, `\\`) && !strings.HasPrefix(path, `\\?\`) && !strings.HasPrefix(path, `\\.\`) {
		return nil, ErrStoreUnsupported
	}
	if sid == nil || !sid.IsValid() || !windowsPathShape(path, false) {
		return nil, ErrStoreUnsafe
	}
	if !windowsVolume(path) {
		return nil, ErrStoreUnsupported
	}
	v := filepath.VolumeName(path)
	parts := strings.Split(strings.TrimPrefix(path, v+`\`), `\`)
	current := v + `\`
	defer func() {
		if err != nil {
			for _, d := range dirs {
				d.f.Close()
			}
			dirs = nil
		}
	}()
	for i := 0; i <= len(parts); i++ {
		if i != 0 {
			current = filepath.Join(current, parts[i-1])
		}
		last := i == len(parts)
		// Pin each ancestor against rename/delete. No reparse traversal.
		f, e := winOpen(current, windows.READ_CONTROL|windows.FILE_READ_ATTRIBUTES, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, nil)
		if e != nil {
			err = windowsStoreOpenError(e, ErrStoreUnsafe)
			return
		}
		id, e := windowsFileIdentity(f, current, true, sid, private && last, last, 0)
		if e != nil {
			f.Close()
			err = fmt.Errorf("Windows directory component %d: %w", i, e)
			return
		}
		// All components must belong to the same pinned local volume.
		// A different serial (even without a reparse flag) is uncertainty.
		if len(dirs) > 0 && id[:8] != dirs[0].id[:8] {
			f.Close()
			err = ErrStoreUnsafe
			return
		}
		dirs = append(dirs, windowsDirectory{f, current, id, private && last, last})
	}
	return
}
func (b *windowsVerifier) rootDir() windowsDirectory { return b.root[len(b.root)-1] }
func (b *windowsVerifier) dataDir() windowsDirectory { return b.data[len(b.data)-1] }
func windowsDirsDisjoint(a, b []windowsDirectory) bool {
	if len(a) == 0 || len(b) == 0 {
		return false
	}
	rootID := a[len(a)-1].id
	dataID := b[len(b)-1].id
	for _, d := range b {
		if d.id == rootID {
			return false
		}
	}
	for _, d := range a {
		if d.id == dataID {
			return false
		}
	}
	return true
}

// The available native test host has destructively writable ancestors.
// A complete safe Windows installation-path acceptance has not been
// demonstrated. Keep the production entry point fail-closed; the native
// candidate and its isolated private-file tests do not authorize enabling it.
func nativeStoreAvailability() error {
	return fmt.Errorf("%w: Windows installation path and durability are not independently accepted", ErrStoreUnsupported)
}

func openVerifierBackend(StoreConfig) (verifierBackend, string, error) {
	return nil, "", nativeStoreAvailability()
}

func openWindowsVerifierCandidate(c StoreConfig) (verifierBackend, string, error) {
	if err := ValidateStoreConfig(c); err != nil {
		return nil, "", err
	}
	b := &windowsVerifier{}
	fail := func(err error) (verifierBackend, string, error) { _ = b.close(); return nil, "", err }
	var err error
	b.sid, err = currentSID()
	if err != nil {
		return fail(err)
	}
	b.sa, err = privateWindowsSA(b.sid)
	if err != nil {
		return fail(err)
	}
	b.root, err = openWindowsDirs(c.Root, b.sid, true)
	if err != nil {
		return fail(err)
	}
	b.data, err = openWindowsDirs(c.DataDir, b.sid, false)
	if err != nil {
		return fail(err)
	}
	return b.attachLock(c)
}

func (b *windowsVerifier) attachLock(c StoreConfig) (verifierBackend, string, error) {
	fail := func(err error) (verifierBackend, string, error) { _ = b.close(); return nil, "", err }
	var err error
	if err = b.checkDirs(); err != nil {
		return fail(err)
	}
	if c.Root != b.rootDir().path || c.DataDir != b.dataDir().path {
		return fail(ErrStoreUnsafe)
	}
	p := filepath.Join(b.rootDir().path, lockName)
	// If a lock was observed, never create a replacement when the open
	// races with its removal. A previously lockless root must be empty.
	entries, err := b.rootNames()
	if err != nil {
		return fail(err)
	}
	lockPresent := false
	for _, name := range entries {
		if strings.EqualFold(name, lockName) {
			if name != lockName || lockPresent {
				return fail(ErrStoreReview)
			}
			lockPresent = true
		}
	}
	if !lockPresent && len(entries) != 0 {
		return fail(ErrStoreReview)
	}
	created := false
	if lockPresent {
		b.lock, err = winOpen(p, windows.GENERIC_READ|windows.GENERIC_WRITE|windows.READ_CONTROL, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, nil)
	} else {
		b.lock, err = winOpen(p, windows.GENERIC_READ|windows.GENERIC_WRITE|windows.READ_CONTROL, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, windows.CREATE_NEW, windows.FILE_ATTRIBUTE_NORMAL|windows.FILE_FLAG_WRITE_THROUGH, &b.sa)
		created = err == nil
		if errors.Is(err, windows.ERROR_FILE_EXISTS) || errors.Is(err, windows.ERROR_ALREADY_EXISTS) {
			b.lock, err = winOpen(p, windows.GENERIC_READ|windows.GENERIC_WRITE|windows.READ_CONTROL, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, nil)
		}
	}
	if err != nil {
		return fail(windowsStoreOpenError(err, ErrStoreReview))
	}
	b.lockID, err = windowsFileIdentity(b.lock, p, false, b.sid, true, true, 0)
	if err != nil {
		return fail(err)
	}
	if err = windows.LockFileEx(windows.Handle(b.lock.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, &b.lockOffset); err != nil {
		return fail(windowsStoreOpenError(err, ErrStoreIO))
	}
	b.locked = true
	if err = b.check(); err != nil {
		return fail(err)
	}
	if created {
		entries, err = b.rootNames()
		if err != nil {
			return fail(err)
		}
		if len(entries) != 1 || entries[0] != lockName {
			// Preserve evidence for review. The new lock identity cannot
			// authenticate records bound to a different original lock.
			return fail(ErrStoreReview)
		}
	}
	if b.lock.Sync() != nil {
		return fail(ErrStoreDurability)
	}
	// This is a disabled candidate only. Include the lock's file identity
	// so deletion/recreation cannot silently adopt an old verifier record.
	return b, fmt.Sprintf("windows-lock-bound-v1\x00%s\x00%s\x00%s\x00%s\x00%s\x00%s", b.sid.String(), strings.ToLower(c.Root), b.rootDir().id, strings.ToLower(c.DataDir), b.dataDir().id, b.lockID), nil
}
func windowsNamedIdentity(path string, dir bool, sid *windows.SID, private, final bool, limit int64) (string, error) {
	flags := uint32(windows.FILE_ATTRIBUTE_NORMAL)
	if dir {
		flags = windows.FILE_FLAG_BACKUP_SEMANTICS
	}
	f, err := winOpen(path, windows.READ_CONTROL|windows.FILE_READ_ATTRIBUTES, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, windows.OPEN_EXISTING, flags, nil)
	if err != nil {
		return "", windowsStoreOpenError(err, ErrStoreUnsafe)
	}
	defer f.Close()
	return windowsFileIdentity(f, path, dir, sid, private, final, limit)
}
func (b *windowsVerifier) checkDirs() error {
	if b == nil || b.sid == nil || !windowsDirsDisjoint(b.root, b.data) {
		return ErrStoreUnsafe
	}
	for _, dirs := range [][]windowsDirectory{b.root, b.data} {
		for _, d := range dirs {
			id, err := windowsFileIdentity(d.f, d.path, true, b.sid, d.private, d.final, 0)
			if err != nil || id != d.id {
				return ErrStoreUnsafe
			}
			named, err := windowsNamedIdentity(d.path, true, b.sid, d.private, d.final, 0)
			if err != nil || named != id {
				return ErrStoreUnsafe
			}
		}
	}
	return nil
}
func (b *windowsVerifier) check() error {
	if err := b.checkDirs(); err != nil {
		return err
	}
	if !b.locked || b.lock == nil {
		return ErrStoreUnsafe
	}
	id, err := windowsFileIdentity(b.lock, filepath.Join(b.rootDir().path, lockName), false, b.sid, true, true, 0)
	if err != nil || id != b.lockID {
		return ErrStoreUnsafe
	}
	named, err := windowsNamedIdentity(filepath.Join(b.rootDir().path, lockName), false, b.sid, true, true, 0)
	if err != nil || named != id {
		return ErrStoreUnsafe
	}
	return nil
}
func (b *windowsVerifier) names() ([]string, error) {
	if err := b.check(); err != nil {
		return nil, err
	}
	return b.rootNames()
}

func (b *windowsVerifier) rootNames() ([]string, error) {
	d := b.rootDir()
	f, err := winOpen(d.path, windows.FILE_LIST_DIRECTORY|windows.READ_CONTROL|windows.FILE_READ_ATTRIBUTES,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, nil)
	if err != nil {
		return nil, windowsStoreOpenError(err, ErrStoreUnsafe)
	}
	defer f.Close()
	id, err := windowsFileIdentity(f, d.path, true, b.sid, d.private, d.final, 0)
	if err != nil || id != d.id {
		return nil, ErrStoreUnsafe
	}
	names, err := f.Readdirnames(7)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, ErrStoreIO
	}
	if len(names) > 6 {
		return nil, ErrStoreReview
	}
	id, err = windowsFileIdentity(f, d.path, true, b.sid, d.private, d.final, 0)
	if err != nil || id != d.id {
		return nil, ErrStoreUnsafe
	}
	return names, nil
}
func (b *windowsVerifier) readFile(f *os.File, path string) ([]byte, string, error) {
	id, err := windowsFileIdentity(f, path, false, b.sid, true, true, maxStoreFile)
	if err != nil {
		return nil, "", err
	}
	if _, err = f.Seek(0, io.SeekStart); err != nil {
		return nil, "", ErrStoreIO
	}
	before, e := f.Stat()
	if e != nil {
		return nil, "", ErrStoreUnsafe
	}
	raw, e := io.ReadAll(io.LimitReader(f, maxStoreFile+1))
	if e != nil || int64(len(raw)) != before.Size() || len(raw) > maxStoreFile {
		return nil, "", ErrStoreUnsafe
	}
	after, e := f.Stat()
	if e != nil || after.Size() != before.Size() || !after.ModTime().Equal(before.ModTime()) {
		return nil, "", ErrStoreUnsafe
	}
	afterID, e := windowsFileIdentity(f, path, false, b.sid, true, true, maxStoreFile)
	if e != nil || afterID != id {
		return nil, "", ErrStoreUnsafe
	}
	return raw, id, nil
}
func (b *windowsVerifier) read(name string) ([]byte, error) {
	if !validWindowsStoreName(name) {
		return nil, ErrInvalid
	}
	if err := b.check(); err != nil {
		return nil, err
	}
	p := filepath.Join(b.rootDir().path, name)
	f, err := winOpen(p, windows.GENERIC_READ|windows.READ_CONTROL, windows.FILE_SHARE_READ, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, nil)
	if err != nil {
		return nil, windowsStoreOpenError(err, ErrStoreReview)
	}
	defer f.Close()
	raw, id, err := b.readFile(f, p)
	if err != nil {
		return nil, err
	}
	named, err := windowsNamedIdentity(p, false, b.sid, true, true, maxStoreFile)
	if err != nil || named != id {
		return nil, ErrStoreUnsafe
	}
	return raw, b.check()
}
func (b *windowsVerifier) publish(name string, raw []byte, replace bool) error {
	if !validWindowsStoreName(name) || len(raw) == 0 || len(raw) > maxStoreFile {
		return ErrInvalid
	}
	if err := b.check(); err != nil {
		return err
	}
	dst := filepath.Join(b.rootDir().path, name)
	var target *os.File
	var oldRaw []byte
	var oldID string
	if replace {
		var err error
		target, err = winOpen(dst, windows.GENERIC_READ|windows.READ_CONTROL, windows.FILE_SHARE_READ, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, nil)
		if err != nil {
			return windowsStoreOpenError(err, ErrStoreReview)
		}
		defer target.Close()
		oldRaw, oldID, err = b.readFile(target, dst)
		if err != nil {
			return err
		}
	}
	p := filepath.Join(b.rootDir().path, tempName)
	f, err := winOpen(p, windows.GENERIC_READ|windows.GENERIC_WRITE|windows.READ_CONTROL, 0, windows.CREATE_NEW, windows.FILE_ATTRIBUTE_NORMAL|windows.FILE_FLAG_WRITE_THROUGH, &b.sa)
	if err != nil {
		return ErrStoreReview
	}
	defer f.Close()
	n, e := f.Write(raw)
	if e != nil || n != len(raw) || f.Sync() != nil {
		return ErrStoreIO
	}
	staged, id, e := b.readFile(f, p)
	if e != nil || !bytes.Equal(staged, raw) {
		return ErrStoreReview
	}
	if e = f.Close(); e != nil {
		return ErrStoreIO
	}
	if e = b.check(); e != nil {
		return e
	}
	// Verify the name still refers to the exact staged bytes. Hold the
	// previous target against rename/write during staging. MoveFileEx
	// requires release of the deny-delete handles before its own open;
	// there is no compare-and-replace-by-target-ID primitive here.
	stageCheck, e := winOpen(p, windows.GENERIC_READ|windows.READ_CONTROL, windows.FILE_SHARE_READ, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, nil)
	if e != nil {
		return ErrStoreReview
	}
	checked, checkedID, e := b.readFile(stageCheck, p)
	closeErr := stageCheck.Close()
	if e != nil || closeErr != nil || checkedID != id || !bytes.Equal(checked, raw) {
		return ErrStoreReview
	}
	if replace {
		current, currentID, e := b.readFile(target, dst)
		if e != nil || currentID != oldID || !bytes.Equal(current, oldRaw) {
			return ErrStoreReview
		}
		named, e := windowsNamedIdentity(dst, false, b.sid, true, true, maxStoreFile)
		if e != nil || named != oldID {
			return ErrStoreReview
		}
		if e = target.Close(); e != nil {
			return ErrStoreIO
		}
	}
	from, e := windows.UTF16PtrFromString(p)
	if e != nil {
		return ErrStoreUnsafe
	}
	to, e := windows.UTF16PtrFromString(dst)
	if e != nil {
		return ErrStoreUnsafe
	}
	flags := uint32(windows.MOVEFILE_WRITE_THROUGH)
	if replace {
		flags |= windows.MOVEFILE_REPLACE_EXISTING
	}
	if e = windows.MoveFileEx(from, to, flags); e != nil {
		return windowsStoreOpenError(e, ErrStoreReview)
	}
	// Native same-volume publish with write-through + file flush/readback.
	// No Windows directory metadata or physical power-loss guarantee.
	out, e := winOpen(dst, windows.GENERIC_READ|windows.GENERIC_WRITE|windows.READ_CONTROL, windows.FILE_SHARE_READ, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, nil)
	if e != nil {
		return ErrStoreDurability
	}
	defer out.Close()
	got, next, e := b.readFile(out, dst)
	if e != nil || next != id || !bytes.Equal(got, raw) || out.Sync() != nil {
		return ErrStoreDurability
	}
	named, e := windowsNamedIdentity(dst, false, b.sid, true, true, maxStoreFile)
	if e != nil || named != id {
		return ErrStoreDurability
	}
	return b.check()
}
func (b *windowsVerifier) close() error {
	var err error
	if b.locked && b.lock != nil {
		err = errors.Join(err, windows.UnlockFileEx(windows.Handle(b.lock.Fd()), 0, 1, 0, &b.lockOffset))
		b.locked = false
	}
	if b.lock != nil {
		err = errors.Join(err, b.lock.Close())
		b.lock = nil
	}
	for _, dirs := range [][]windowsDirectory{b.data, b.root} {
		for i := len(dirs) - 1; i >= 0; i-- {
			err = errors.Join(err, dirs[i].f.Close())
		}
	}
	b.root, b.data = nil, nil
	if err != nil {
		return ErrStoreIO
	}
	return nil
}
