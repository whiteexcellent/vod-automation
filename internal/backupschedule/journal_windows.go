//go:build windows

package backupschedule

import (
	"crypto/rand"
	"encoding/binary"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Elevated Windows tokens can default to the Administrators group as
// owner. Bind every new record to the same user as its protected parent
// at creation, before writing any bytes. Never repair an existing object.
func createJournalFile(path string) (*os.File, error) {
	sid, err := journalSID()
	if err != nil {
		return nil, err
	}
	s := sid.String()
	sd, err := windows.SecurityDescriptorFromString("O:" + s + "D:P(A;;FA;;;" + s + ")(A;;FA;;;SY)(A;;FA;;;BA)")
	if err != nil {
		return nil, ErrJournalPath
	}
	sa := windows.SecurityAttributes{Length: uint32(unsafe.Sizeof(windows.SecurityAttributes{})), SecurityDescriptor: sd}
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, ErrJournalPath
	}
	h, err := windows.CreateFile(p, windows.GENERIC_READ|windows.GENERIC_WRITE, 0, &sa, windows.CREATE_NEW, windows.FILE_ATTRIBUTE_NORMAL|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return nil, ErrJournalIO
	}
	f := os.NewFile(uintptr(h), path)
	if f == nil {
		_ = windows.CloseHandle(h)
		return nil, ErrJournalIO
	}
	return f, nil
}

func prepareJournalLock(dir string) error {
	f, err := createJournalFile(filepath.Join(dir, "core.lock"))
	if err != nil {
		return err
	}
	return f.Close()
}

func createJournalStage(dir, prefix string) (*os.File, error) {
	var nonce [8]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return nil, ErrJournalIO
	}
	return createJournalFile(filepath.Join(dir, prefix+strconv.FormatUint(binary.LittleEndian.Uint64(nonce[:]), 10)))
}

func journalSID() (*windows.SID, error) {
	u, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil || u.User.Sid == nil || !u.User.Sid.IsValid() {
		return nil, ErrJournalPath
	}
	return u.User.Sid.Copy()
}

func nativeJournalMkdir(path string) error {
	sid, err := journalSID()
	if err != nil {
		return ErrJournalPath
	}
	s := sid.String()
	// Protected ACL with explicit inheritable access for the local owner,
	// LocalSystem and Administrators. No public or inherited ancestor grants.
	sd, err := windows.SecurityDescriptorFromString("O:" + s + "D:P(A;OICI;FA;;;" + s + ")(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)")
	if err != nil {
		return ErrJournalPath
	}
	sa := windows.SecurityAttributes{Length: uint32(unsafe.Sizeof(windows.SecurityAttributes{})), SecurityDescriptor: sd}
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return ErrJournalPath
	}
	if err = windows.CreateDirectory(p, &sa); err != nil {
		return ErrJournalIO
	}
	return nil
}

func journalACL(f *os.File, dir bool) bool {
	sid, err := journalSID()
	if err != nil {
		return false
	}
	sd, err := windows.GetSecurityInfo(windows.Handle(f.Fd()), windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil || sd == nil || !sd.IsValid() {
		return false
	}
	owner, _, err := sd.Owner()
	if err != nil || owner == nil || !owner.Equals(sid) {
		return false
	}
	control, _, err := sd.Control()
	if err != nil || control&windows.SE_DACL_PRESENT == 0 || dir && control&windows.SE_DACL_PROTECTED == 0 {
		return false
	}
	acl, _, err := sd.DACL()
	if err != nil || acl == nil || acl.AceCount == 0 || acl.AceCount > 128 {
		return false
	}
	ownerAllow := false
	for i := uint32(0); i < uint32(acl.AceCount); i++ {
		var ace *windows.ACCESS_ALLOWED_ACE
		if windows.GetAce(acl, i, &ace) != nil || ace == nil || ace.Header.AceSize < 16 || (ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE && ace.Header.AceType != windows.ACCESS_DENIED_ACE_TYPE) || ace.Header.AceFlags & ^uint8(0x1f) != 0 {
			return false
		}
		who := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
		if !who.IsValid() || who.Len()+8 > int(ace.Header.AceSize) {
			return false
		}
		if !who.Equals(sid) && !who.IsWellKnown(windows.WinLocalSystemSid) && !who.IsWellKnown(windows.WinBuiltinAdministratorsSid) {
			return false
		}
		if ace.Header.AceType == windows.ACCESS_ALLOWED_ACE_TYPE && who.Equals(sid) && ace.Header.AceFlags&0x08 == 0 {
			ownerAllow = true
		}
	}
	return ownerAllow
}

func nativeJournalCheck(f *os.File, path string, dir, private bool) bool {
	v := filepath.VolumeName(path)
	if len(v) != 2 || v[1] != ':' {
		return false
	}
	root, err := windows.UTF16PtrFromString(v + `\`)
	if err != nil || windows.GetDriveType(root) != windows.DRIVE_FIXED {
		return false
	}
	h := windows.Handle(f.Fd())
	var info windows.ByHandleFileInformation
	if windows.GetFileInformationByHandle(h, &info) != nil || info.FileAttributes&(windows.FILE_ATTRIBUTE_REPARSE_POINT|windows.FILE_ATTRIBUTE_DEVICE) != 0 || (info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0) != dir || !dir && info.NumberOfLinks != 1 {
		return false
	}
	var flags uint32
	var fs [32]uint16
	if windows.GetVolumeInformationByHandle(h, nil, 0, nil, nil, &flags, &fs[0], uint32(len(fs))) != nil || flags&windows.FILE_PERSISTENT_ACLS == 0 || flags&windows.FILE_READ_ONLY_VOLUME != 0 || windows.UTF16ToString(fs[:]) != "NTFS" {
		return false
	}
	buf := make([]uint16, 32768)
	n, err := windows.GetFinalPathNameByHandle(h, &buf[0], uint32(len(buf)), 2)
	if err != nil || n == 0 || n >= uint32(len(buf)) {
		return false
	}
	for _, p := range strings.Split(windows.UTF16ToString(buf[:n]), `\`) {
		if strings.EqualFold(strings.TrimRight(p, " ."), ".legacy-local") {
			return false
		}
	}
	n, err = windows.GetFinalPathNameByHandle(h, &buf[0], uint32(len(buf)), 0)
	if err != nil || n == 0 || n >= uint32(len(buf)) {
		return false
	}
	canonical := windows.UTF16ToString(buf[:n])
	const prefix = `\\?\`
	if !strings.HasPrefix(canonical, prefix) || !strings.EqualFold(strings.TrimPrefix(canonical, prefix), path) {
		return false
	}
	return !private || journalACL(f, dir)
}

func nativeJournalPublish(src, dst string) error {
	a, err := windows.UTF16PtrFromString(src)
	if err != nil {
		return ErrJournalPath
	}
	b, err := windows.UTF16PtrFromString(dst)
	if err != nil {
		return ErrJournalPath
	}
	// Same-volume, no replace; request write-through for publication.
	if windows.MoveFileEx(a, b, windows.MOVEFILE_WRITE_THROUGH) != nil {
		return ErrJournalIO
	}
	return nil
}
