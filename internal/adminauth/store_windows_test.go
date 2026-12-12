//go:build windows

package adminauth

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

func privateTestDir(t *testing.T, path string) {
	t.Helper()
	sid, err := currentSID()
	if err != nil {
		t.Fatal(err)
	}
	sa, err := privateWindowsSA(sid)
	if err != nil {
		t.Fatal(err)
	}
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	if err = windows.CreateDirectory(p, &sa); err != nil {
		t.Fatal(err)
	}
}

// Test-only: the actual host's ordinary temporary directory has unsafe
// ancestors. Exercise native private file/lock/publication primitives in
// newly created synthetic directories without asserting full path acceptance.
func openNativeTestStore(ctx context.Context, c StoreConfig) (*VerifierStore, error) {
	b := &windowsVerifier{}
	fail := func(e error) (*VerifierStore, error) { _ = b.close(); return nil, e }
	var err error
	b.sid, err = currentSID()
	if err != nil {
		return fail(err)
	}
	b.sa, err = privateWindowsSA(b.sid)
	if err != nil {
		return fail(err)
	}
	for _, v := range []struct {
		path string
		dest *[]windowsDirectory
	}{{c.Root, &b.root}, {c.DataDir, &b.data}} {
		f, e := winOpen(v.path, windows.READ_CONTROL|windows.FILE_READ_ATTRIBUTES, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, nil)
		if e != nil {
			return fail(e)
		}
		id, e := windowsFileIdentity(f, v.path, true, b.sid, true, true, 0)
		if e != nil {
			f.Close()
			return fail(e)
		}
		*v.dest = []windowsDirectory{{f, v.path, id, true, true}}
	}
	native, identity, err := b.attachLock(c)
	if err != nil {
		return nil, err
	}
	return bindVerifierStore(ctx, c, native, identity)
}

// Fixed synthetic record, never enroll a real installation or generate
// a usable operator secret for these Windows-specific acceptance tests.
func seedWindowsSyntheticReady(t *testing.T, s *VerifierStore) CredentialRecord {
	t.Helper()
	ctx := context.Background()
	if err := s.lock(ctx); err != nil {
		t.Fatal(err)
	}
	defer s.mu.Unlock()
	sum := sha256.Sum256([]byte("fixed synthetic verifier; no operator credential"))
	r := CredentialRecord{Schema: RecordSchema, Generation: 1, VerifierSHA256: hex.EncodeToString(sum[:])}
	stored := storedRecord{Schema: storeSchema, Binding: s.binding, Credential: r}
	anchor := s.anchorFor(stored)
	for _, step := range []struct {
		name  string
		value any
	}{
		{latchName, storedLatch{Schema: storeSchema, Binding: s.binding}},
		{intentName, storedIntent{Schema: storeSchema, Binding: s.binding, Next: anchor}},
		{recordName, stored}, {anchorName, anchor},
	} {
		if err := s.write(ctx, step.name, step.value, false); err != nil {
			t.Fatal(err)
		}
	}
	return r
}

func TestWindowsPublicStoreFailsClosed(t *testing.T) {
	c := storeFixture(t)
	assertErr(t, NativeStoreAvailability(), ErrStoreUnsupported)
	s, err := OpenStore(context.Background(), c)
	if s != nil {
		s.Close()
		t.Fatal("unaccepted Windows backend enabled")
	}
	assertErr(t, err, ErrStoreUnsupported)
	if !strings.Contains(err.Error(), "not independently accepted") {
		t.Fatal("public disabled entry lacked explicit diagnostic")
	}
	guard, err := OpenOfflinePaths(c)
	if guard != nil {
		_ = guard.Close()
		t.Fatal("offline guard accepted missing DB and lock")
	}
	if !errors.Is(err, ErrStoreUnsafe) && !errors.Is(err, ErrStoreUnsupported) {
		t.Fatal("offline directory policy did not fail closed", err)
	}
	entries, e := os.ReadDir(c.Root)
	if e != nil || len(entries) != 0 {
		t.Fatal("unsupported backend wrote state", e)
	}
	b, _, err := openWindowsVerifierCandidate(c)
	if err == nil {
		_ = b.close()
		t.Log("native candidate full path admitted on this host; production entry still disabled pending review")
	} else if !errors.Is(err, ErrStoreUnsafe) && !errors.Is(err, ErrStoreUnsupported) {
		t.Fatalf("unexpected candidate failure: %v", err)
	} else {
		t.Logf("native candidate denied unproven path: %v", err)
	}
}

func TestWindowsNativeACLRejectsUntrustedAccess(t *testing.T) {
	ctx := context.Background()
	c := storeFixture(t)
	s := openTestStore(t, c)
	seedWindowsSyntheticReady(t, s)
	var err error
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	// Replace only a synthetic test record with identical bytes but an
	// explicitly insecure DACL. The native reader must reject it.
	path := filepath.Join(c.Root, recordName)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.Remove(path); err != nil {
		t.Fatal(err)
	}
	sid, err := currentSID()
	if err != nil {
		t.Fatal(err)
	}
	sa, err := privateWindowsSA(sid)
	if err != nil {
		t.Fatal(err)
	}
	sa.SecurityDescriptor, err = windows.SecurityDescriptorFromString("O:" + sid.String() + "D:P(A;;FA;;;" + sid.String() + ")(A;;FA;;;WD)")
	if err != nil {
		t.Fatal(err)
	}
	f, err := winOpen(path, windows.GENERIC_WRITE, 0, windows.CREATE_NEW, windows.FILE_ATTRIBUTE_NORMAL, &sa)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.Write(raw)
	closeErr := f.Close()
	if err != nil || closeErr != nil {
		t.Fatal("fixture write failed")
	}
	s = openTestStore(t, c)
	_, err = s.Load(ctx)
	assertErr(t, err, ErrStoreReview)
}

func TestWindowsPrivateDACLRequiresExactOwnerAndTrustedACESet(t *testing.T) {
	c := storeFixture(t)
	sid, err := currentSID()
	if err != nil {
		t.Fatal(err)
	}
	f, err := winOpen(c.Root, windows.READ_CONTROL|windows.WRITE_DAC|windows.FILE_READ_ATTRIBUTES,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, windows.OPEN_EXISTING,
		windows.FILE_FLAG_BACKUP_SEMANTICS, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if !windowsACL(f, sid, true, true) {
		t.Fatal("private DACL emitted by native creator was rejected")
	}
	wrong, err := windows.CreateWellKnownSid(windows.WinBuiltinAdministratorsSid)
	if err != nil {
		t.Fatal(err)
	}
	if windowsACL(f, wrong, true, true) {
		t.Fatal("owner SID mismatch accepted")
	}
	// Only mutate the synthetic t.TempDir fixture. Each replacement leaves
	// its owner full access so the test can restore or remove the directory.
	owner := "(A;;FA;;;" + sid.String() + ")"
	for _, tc := range []struct {
		name, aces string
	}{
		{"missing-system", owner + "(A;;FA;;;BA)"},
		{"narrow-system-mask", owner + "(A;;FR;;;SY)(A;;FA;;;BA)"},
		{"duplicate-trusted-sid", owner + "(A;;FA;;;BA)(A;;FA;;;BA)"},
		{"inheritable-trusted-ace", owner + "(A;OI;FA;;;SY)(A;;FA;;;BA)"},
		{"untrusted-everyone", owner + "(A;;FA;;;WD)(A;;FA;;;BA)"},
		{"untrusted-inherit-only", owner + "(A;OICIIO;FA;;;WD)(A;;FA;;;BA)"},
		{"root-only-inheritance", owner + "(A;OICIIO;0xe0010000;;;AU)"},
		{"root-effective-write", owner + "(A;OICI;0xe0010000;;;AU)"},
		{"untrusted-inherit-read-only", owner + "(A;OICIIO;FR;;;WD)(A;;FA;;;BA)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sd, err := windows.SecurityDescriptorFromString("O:" + sid.String() + "D:P" + tc.aces)
			if err != nil {
				t.Fatal(err)
			}
			acl, _, err := sd.DACL()
			if err != nil {
				t.Fatal(err)
			}
			if err = windows.SetSecurityInfo(windows.Handle(f.Fd()), windows.SE_FILE_OBJECT,
				windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION,
				nil, nil, acl, nil); err != nil {
				t.Fatal(err)
			}
			if windowsACL(f, sid, true, true) {
				t.Fatal("non-exact private DACL accepted")
			}
			if strings.HasPrefix(tc.name, "root-") {
				if windowsACL(f, sid, false, false) || windowsPathACL(f, sid, false, false, true) != (tc.name == "root-only-inheritance") {
					t.Fatal("root inheritance changed permissions on an effective ACE or non-root")
				}
			}
			if (tc.name == "untrusted-everyone" || tc.name == "untrusted-inherit-only") && windowsACL(f, sid, false, false) {
				t.Fatal("untrusted destructive ACE accepted on a pinned ancestor")
			}
			if tc.name == "untrusted-inherit-read-only" {
				if !windowsACL(f, sid, false, false) {
					t.Fatal("nondestructive read-only ACE incorrectly rejected for a nonprivate ancestor")
				}
				if windowsACL(f, sid, false, true) {
					t.Fatal("untrusted inherited access accepted for final directory")
				}
			}
		})
	}
}

func TestWindowsDirectoryDisjointnessAllowsSharedAncestors(t *testing.T) {
	common := windowsDirectory{id: "volume-root"}
	root := []windowsDirectory{common, {id: "user"}, {id: "auth-root"}}
	data := []windowsDirectory{common, {id: "user"}, {id: "app-data"}}
	if !windowsDirsDisjoint(root, data) {
		t.Fatal("separate same-volume paths rejected because they share ancestors")
	}
	if windowsDirsDisjoint(root, root) || windowsDirsDisjoint(nil, data) || windowsDirsDisjoint(root, nil) {
		t.Fatal("missing or identical roots accepted")
	}
	nestedData := []windowsDirectory{common, {id: "user"}, {id: "auth-root"}, {id: "nested-data"}}
	if windowsDirsDisjoint(root, nestedData) {
		t.Fatal("data directory nested below verifier root accepted")
	}
	nestedRoot := []windowsDirectory{common, {id: "user"}, {id: "app-data"}, {id: "nested-auth"}}
	if windowsDirsDisjoint(nestedRoot, data) {
		t.Fatal("verifier root nested below data directory accepted")
	}
}

func TestWindowsCanonicalPathRules(t *testing.T) {
	c := storeFixture(t)
	sid, err := currentSID()
	if err != nil {
		t.Fatal(err)
	}
	drive := filepath.VolumeName(c.Root) + `\`
	if !windowsPathShape(drive, true) || windowsPathShape(drive, false) ||
		!windowsPathShape(c.Root, false) || !windowsVolume(c.Root) {
		t.Fatal("local canonical path or internal volume root rejected")
	}
	badConfig := c
	badConfig.Root = drive
	assertErr(t, ValidateStoreConfig(badConfig), ErrInvalid)
	for _, path := range []string{
		c.Root + `\..\escape`, c.Root + `\`, c.Root + ":stream", c.Root + `\NUL.txt`,
		c.Root + `\COM1`, c.Root + `\LPT².log`, c.Root + `\CONOUT$`,
		c.Root + `\ambiguous.`, c.Root + `\ambiguous `, c.Root + `\.legacy-local\private`,
		c.Root + `\a*b`, c.Root + `\a?b`, c.Root + "/alias",
		`\\?\` + c.Root, `\\.\` + c.Root, `\\server\share\auth`,
	} {
		if windowsPathShape(path, true) || windowsVolume(path) {
			t.Fatalf("unsafe native path shape accepted: %q", path)
		}
		if f, e := winOpen(path, windows.READ_CONTROL, windows.FILE_SHARE_READ, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, nil); f != nil || !errors.Is(e, ErrStoreUnsafe) {
			if f != nil {
				_ = f.Close()
			}
			t.Fatal("invalid path was not rejected before opening")
		}
	}
	if _, err = openWindowsDirs(`\\server\share\auth`, sid, true); !errors.Is(err, ErrStoreUnsupported) {
		t.Fatalf("nonlocal path classification: %v", err)
	}
	f, err := winOpen(c.Root, windows.READ_CONTROL|windows.FILE_READ_ATTRIBUTES,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if !windowsLocalHandle(f) {
		t.Skip("native test volume is not writable local NTFS with persistent ACLs")
	}
	t.Log("synthetic temp root is on fixed NTFS; full ancestry is a separate check")
}

func TestWindowsHardlinkAndReparseIdentity(t *testing.T) {
	c := storeFixture(t)
	sid, err := currentSID()
	if err != nil {
		t.Fatal(err)
	}
	sa, err := privateWindowsSA(sid)
	if err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(c.Root, "fixture.bin")
	f, err := winOpen(target, windows.GENERIC_READ|windows.GENERIC_WRITE|windows.READ_CONTROL,
		0, windows.CREATE_NEW, windows.FILE_ATTRIBUTE_NORMAL, &sa)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.Write([]byte("synthetic identity bytes")); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	if err = f.Close(); err != nil {
		t.Fatal(err)
	}
	h, err := winOpen(target, windows.GENERIC_READ|windows.READ_CONTROL, windows.FILE_SHARE_READ,
		windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = windowsFileIdentity(h, target, false, sid, true, true, maxStoreFile); err != nil {
		_ = h.Close()
		t.Fatal(err)
	}
	if _, err = windowsFileIdentity(h, filepath.Join(c.Root, "other.bin"), false, sid, true, true, maxStoreFile); !errors.Is(err, ErrStoreUnsafe) {
		_ = h.Close()
		t.Fatal("wrong native name accepted")
	}
	if err = h.Close(); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(c.Root, "hardlink.bin")
	if err = os.Link(target, alias); err != nil {
		t.Fatal(err)
	}
	h, err = winOpen(target, windows.GENERIC_READ|windows.READ_CONTROL, windows.FILE_SHARE_READ,
		windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err = windowsFileIdentity(h, target, false, sid, true, true, maxStoreFile)
	_ = h.Close()
	assertErr(t, err, ErrStoreUnsafe)
	if err = os.Remove(alias); err != nil {
		t.Fatal(err)
	}
	t.Run("symbolic_link", func(t *testing.T) {
		link := filepath.Join(c.Root, "symbolic.bin")
		if err := os.Symlink(target, link); err != nil {
			t.Skipf("native symlink creation unavailable: %v", err)
		}
		t.Cleanup(func() { _ = os.Remove(link) })
		f, err := winOpen(link, windows.READ_CONTROL|windows.FILE_READ_ATTRIBUTES,
			windows.FILE_SHARE_READ, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		_, err = windowsFileIdentity(f, link, false, sid, true, true, maxStoreFile)
		assertErr(t, err, ErrStoreUnsafe)
	})
	t.Run("junction", func(t *testing.T) {
		link := filepath.Join(c.Root, "junction")
		// cmd.exe only receives our synthetic fixture paths and no shell
		// expansion characters. Do not invoke a shell for ambiguous paths.
		if strings.ContainsAny(link+c.DataDir, "&|<>^%!\"\r\n") {
			t.Skip("synthetic temp path cannot safely be passed to mklink")
		}
		out, err := exec.Command("cmd.exe", "/d", "/c", "mklink", "/J", link, c.DataDir).CombinedOutput()
		if err != nil {
			t.Skipf("native junction creation unavailable: %v (%s)", err, strings.TrimSpace(string(out)))
		}
		t.Cleanup(func() { _ = os.Remove(link) })
		f, err := winOpen(link, windows.READ_CONTROL|windows.FILE_READ_ATTRIBUTES,
			windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		_, err = windowsFileIdentity(f, link, true, sid, false, true, 0)
		assertErr(t, err, ErrStoreUnsafe)
	})
}

func TestWindowsPinnedAncestorRechecked(t *testing.T) {
	parent := filepath.Join(t.TempDir(), "synthetic-parent")
	privateTestDir(t, parent)
	c := StoreConfig{Root: filepath.Join(parent, "admin"), DataDir: filepath.Join(parent, "data"), DataID: strings.Repeat("a", 32)}
	privateTestDir(t, c.Root)
	privateTestDir(t, c.DataDir)
	s := openTestStore(t, c)
	b := s.backend.(*windowsVerifier)
	// The real host ancestry remains unsupported. Extend only this
	// test-only private fixture with a separately pinned synthetic ancestor.
	for _, dirs := range []*[]windowsDirectory{&b.root, &b.data} {
		f, err := winOpen(parent, windows.READ_CONTROL|windows.FILE_READ_ATTRIBUTES,
			windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, nil)
		if err != nil {
			t.Fatal(err)
		}
		id, err := windowsFileIdentity(f, parent, true, b.sid, false, false, 0)
		if err != nil {
			_ = f.Close()
			t.Fatal(err)
		}
		*dirs = append([]windowsDirectory{{f: f, path: parent, id: id}}, *dirs...)
	}
	if err := b.check(); err != nil {
		t.Fatal(err)
	}
	f, err := winOpen(parent, windows.WRITE_DAC|windows.READ_CONTROL,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	sd, err := windows.SecurityDescriptorFromString("O:" + b.sid.String() + "D:P(A;;FA;;;" + b.sid.String() + ")(A;OICIIO;FA;;;WD)")
	if err != nil {
		t.Fatal(err)
	}
	acl, _, err := sd.DACL()
	if err != nil {
		t.Fatal(err)
	}
	if err = windows.SetSecurityInfo(windows.Handle(f.Fd()), windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, acl, nil); err != nil {
		t.Fatal(err)
	}
	assertErr(t, b.check(), ErrStoreUnsafe)
	_, err = s.Load(context.Background())
	assertErr(t, err, ErrStoreUnsafe)
	// A mutated ancestor must not permit a subsequent publication.
	assertErr(t, b.publish(recordName, []byte("synthetic"), false), ErrStoreUnsafe)
	if _, err = os.Stat(filepath.Join(c.Root, tempName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("unsafe ancestor allowed staging")
	}
}

func TestWindowsLockIdentityCannotAdoptPriorRecords(t *testing.T) {
	ctx := context.Background()
	c := storeFixture(t)
	s := openTestStore(t, c)
	seedWindowsSyntheticReady(t, s)
	oldBinding := s.binding
	b := s.backend.(*windowsVerifier)
	oldID := b.lockID
	before, err := os.ReadFile(filepath.Join(c.Root, recordName))
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(c.Root, lockName)
	// Keep the original synthetic file allocated to prevent accidental
	// NTFS ID reuse in this test. Never move or delete real lock files.
	if err = os.Rename(p, filepath.Join(filepath.Dir(c.Root), "retired-test-lock")); err != nil {
		t.Fatal(err)
	}
	if reopened, err := openNativeTestStore(ctx, c); reopened != nil || !errors.Is(err, ErrStoreReview) {
		if reopened != nil {
			_ = reopened.Close()
		}
		t.Fatalf("missing lock not rejected: %v", err)
	}
	if _, err = os.Lstat(p); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("missing lock was recreated")
	}
	sid, err := currentSID()
	if err != nil {
		t.Fatal(err)
	}
	sa, err := privateWindowsSA(sid)
	if err != nil {
		t.Fatal(err)
	}
	f, err := winOpen(p, windows.GENERIC_READ|windows.GENERIC_WRITE|windows.READ_CONTROL, 0,
		windows.CREATE_NEW, windows.FILE_ATTRIBUTE_NORMAL, &sa)
	if err != nil {
		t.Fatal(err)
	}
	if err = f.Close(); err != nil {
		t.Fatal(err)
	}
	s = openTestStore(t, c)
	if s.binding == oldBinding || s.backend.(*windowsVerifier).lockID == oldID {
		t.Fatal("replacement lock reused old binding")
	}
	if _, err = s.Load(ctx); !errors.Is(err, ErrStoreReview) {
		t.Fatalf("replacement lock adopted old records: %v", err)
	}
	after, err := os.ReadFile(filepath.Join(c.Root, recordName))
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("old record mutated", err)
	}
}

func TestWindowsPinnedDirectoryAndPublicationFences(t *testing.T) {
	ctx := context.Background()
	c := storeFixture(t)
	s := openTestStore(t, c)
	seedWindowsSyntheticReady(t, s)
	b := s.backend.(*windowsVerifier)
	renamed := c.Root + "-renamed"
	from, _ := windows.UTF16PtrFromString(c.Root)
	to, _ := windows.UTF16PtrFromString(renamed)
	if err := windows.MoveFileEx(from, to, 0); err == nil {
		_ = windows.MoveFileEx(to, from, 0)
		t.Fatal("pinned synthetic root was renamed")
	} else if !errors.Is(err, windows.ERROR_SHARING_VIOLATION) && !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		t.Fatal("unexpected rename result", err)
	}
	for _, name := range []string{lockName, tempName, "..\\outside", recordName + ":stream", "RECORD.JSON", ""} {
		assertErr(t, b.publish(name, []byte("synthetic"), false), ErrInvalid)
		_, err := b.read(name)
		assertErr(t, err, ErrInvalid)
	}
	assertErr(t, b.publish(recordName, nil, true), ErrInvalid)
	assertErr(t, b.publish(recordName, make([]byte, maxStoreFile+1), true), ErrInvalid)
	if _, err := os.Lstat(filepath.Join(c.Root, tempName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("invalid publication staged a file")
	}
	recordPath := filepath.Join(c.Root, recordName)
	before, err := os.ReadFile(recordPath)
	if err != nil {
		t.Fatal(err)
	}
	held, err := winOpen(recordPath, windows.GENERIC_READ|windows.READ_CONTROL,
		windows.FILE_SHARE_READ, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, nil)
	if err != nil {
		t.Fatal(err)
	}
	err = b.publish(recordName, []byte("replacement"), true)
	_ = held.Close()
	if !errors.Is(err, ErrStoreBusy) && !errors.Is(err, ErrStoreUnsafe) {
		t.Fatalf("replace under held target did not fail closed: %v", err)
	}
	after, err := os.ReadFile(recordPath)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("blocked replace changed target", err)
	}
	if _, err = os.Stat(filepath.Join(c.Root, tempName)); err != nil {
		t.Fatal("interrupted stage evidence missing", err)
	}
	status, err := s.Inspect(ctx)
	if !errors.Is(err, ErrStoreReview) || status.State != StoreNeedsReview {
		t.Fatal("retained stage was not classified for review", status, err)
	}
}

func TestWindowsNoReplacePublicationAndExactReadback(t *testing.T) {
	c := storeFixture(t)
	s := openTestStore(t, c)
	b := s.backend.(*windowsVerifier)
	original := []byte("synthetic original")
	replacement := []byte("synthetic replacement")
	if err := b.publish(recordName, original, false); err != nil {
		t.Fatal(err)
	}
	got, err := b.read(recordName)
	if err != nil || !bytes.Equal(got, original) {
		t.Fatal("incorrect initial publication", err)
	}
	if err = b.publish(recordName, replacement, true); err != nil {
		t.Fatal(err)
	}
	got, err = b.read(recordName)
	if err != nil || !bytes.Equal(got, replacement) {
		t.Fatal("incorrect replacement readback", err)
	}
	err = b.publish(recordName, original, false)
	if !errors.Is(err, ErrStoreConflict) && !errors.Is(err, ErrStoreUnsafe) {
		t.Fatalf("no-replace did not refuse existing target: %v", err)
	}
	got, err = b.read(recordName)
	if err != nil || !bytes.Equal(got, replacement) {
		t.Fatal("no-replace overwrote current bytes", err)
	}
	if _, err = os.Lstat(filepath.Join(c.Root, tempName)); err != nil {
		t.Fatal("failed stage evidence not retained", err)
	}
}

func TestWindowsStoreErrorTaxonomy(t *testing.T) {
	for _, tc := range []struct {
		name     string
		in, want error
	}{
		{"busy", windows.ERROR_SHARING_VIOLATION, ErrStoreBusy},
		{"locked", windows.ERROR_LOCK_VIOLATION, ErrStoreBusy},
		{"unsupported", windows.ERROR_NOT_SUPPORTED, ErrStoreUnsupported},
		{"access-denied", windows.ERROR_ACCESS_DENIED, ErrStoreUnsafe},
		{"already-exists", windows.ERROR_ALREADY_EXISTS, ErrStoreConflict},
		{"missing", windows.ERROR_FILE_NOT_FOUND, ErrStoreReview},
		{"io", windows.ERROR_CRC, ErrStoreIO},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assertErr(t, windowsStoreOpenError(tc.in, ErrStoreReview), tc.want)
		})
	}
}
