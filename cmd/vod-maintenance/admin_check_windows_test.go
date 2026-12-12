//go:build windows

package main

import (
	"bytes"
	"crypto/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unsafe"

	"github.com/whiteexcellent/vod-automation/internal/instance"
	"github.com/whiteexcellent/vod-automation/internal/jobs"
	"golang.org/x/sys/windows"
)

func TestAdminCheckPrivateWindowsInstallation(t *testing.T) {
	if os.Getenv("VOD_TEST_PRIVATE_NTFS") != "1" {
		t.Skip("opt-in private NTFS integration")
	}
	u, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	create := func(path, flags string) {
		sid := u.User.Sid.String()
		sd, e := windows.SecurityDescriptorFromString("O:" + sid + "D:P(A;" + flags + ";FA;;;" + sid + ")(A;" + flags + ";FA;;;SY)(A;" + flags + ";FA;;;BA)")
		if e != nil {
			t.Fatal(e)
		}
		sa := windows.SecurityAttributes{Length: uint32(unsafe.Sizeof(windows.SecurityAttributes{})), SecurityDescriptor: sd}
		p, e := windows.UTF16PtrFromString(path)
		if e != nil {
			t.Fatal(e)
		}
		if e = windows.CreateDirectory(p, &sa); e != nil {
			t.Fatal(e)
		}
	}
	root := filepath.Join(filepath.VolumeName(os.TempDir())+string(os.PathSeparator), "vod-check-"+rand.Text())
	create(root, "")
	t.Cleanup(func() {
		if err := os.RemoveAll(root); err != nil {
			t.Error(err)
		}
	})
	data, auth := filepath.Join(root, "data"), filepath.Join(root, "auth")
	create(auth, "")
	create(data, "OICI")
	lock, err := instance.Acquire(data)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if lock != nil {
			_ = lock.Close()
		}
	}()
	db := filepath.Join(data, "studio.sqlite")
	s, err := jobs.Open(t.Context(), db)
	if err != nil {
		t.Fatal(err)
	}
	id, err := s.DataID(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(db)
	if err != nil {
		t.Fatal(err)
	}
	check := func(identity string, want bool) {
		t.Helper()
		var out, stderr bytes.Buffer
		err := run(t.Context(), []string{"admin-check", "--data-dir", data, "--data-id", identity, "--auth-root", auth}, &out, &stderr)
		if (err == nil) != want || stderr.Len() != 0 || (!want && out.Len() != 0) || (want && !strings.Contains(out.String(), "\"verified\":true")) {
			t.Fatalf("check success wanted %t, got %v, report %s", want, err, &out)
		}
	}
	check(id, false)
	if err = lock.Close(); err != nil {
		t.Fatal(err)
	}
	lock = nil
	check(id, true)
	check(strings.Repeat("b", 32), false)
	if err = os.WriteFile(db+"-wal", nil, 0600); err != nil {
		t.Fatal(err)
	}
	check(id, false)
	if after, err := os.ReadFile(db); err != nil || !bytes.Equal(before, after) {
		t.Fatal("database changed")
	}
	if names, err := os.ReadDir(auth); err != nil || len(names) != 0 {
		t.Fatal("auth state created")
	}
}
