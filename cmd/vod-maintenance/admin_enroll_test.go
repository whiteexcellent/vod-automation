package main

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/whiteexcellent/vod-automation/internal/adminauth"
	"github.com/whiteexcellent/vod-automation/internal/instance"
)

const syntheticAdminDataID = "123456789012345678901234567890ab"

func syntheticAdminConfig(t *testing.T) adminauth.StoreConfig {
	t.Helper()
	dir := t.TempDir()
	return adminauth.StoreConfig{Root: filepath.Join(dir, "auth"), DataDir: filepath.Join(dir, "data"), DataID: syntheticAdminDataID}
}

func adminTestArgs(c adminauth.StoreConfig) []string {
	return []string{"--auth-root", c.Root, "--data-dir", c.DataDir, "--data-id", c.DataID, "--confirm"}
}

type fakeAdminEnrollment struct {
	events                                                   []string
	cfg                                                      adminauth.StoreConfig
	state                                                    adminauth.StoreState
	record                                                   adminauth.CredentialRecord
	old                                                      adminauth.CredentialRecord
	secret                                                   adminauth.Secret
	failAt                                                   string
	consoleChecks, identityChecks, loads, mutations, reveals int
	cancel                                                   context.CancelFunc
}

func (f *fakeAdminEnrollment) event(s string) error {
	f.events = append(f.events, s)
	if f.failAt == s {
		return errors.New("synthetic-private-error-must-not-escape")
	}
	return nil
}

type fakeAdminConsole struct{ f *fakeAdminEnrollment }

func (c fakeAdminConsole) Check() error {
	c.f.consoleChecks++
	if c.f.failAt == "console-after-commit" && c.f.mutations > 0 {
		return errors.New("console lost")
	}
	return c.f.event("console-check")
}
func (c fakeAdminConsole) Confirm(_ context.Context, _ string, cfg adminauth.StoreConfig, generation uint64) error {
	if cfg != c.f.cfg || generation != c.f.record.Generation {
		return errors.New("confirmation mismatch")
	}
	return c.f.event("confirm")
}
func (c fakeAdminConsole) Reveal(s adminauth.Secret) error {
	c.f.reveals++
	if c.f.mutations != 1 || c.f.record.Generation == 0 || s != c.f.secret || c.f.loads == 0 {
		return errors.New("premature or incorrect reveal")
	}
	// Synthetic test observes only that the exact secret reached the trusted
	// reveal sink. Never emit, persist, or format the generated credential.
	return c.f.event("reveal")
}
func (c fakeAdminConsole) Close() error { return c.f.event("console-close") }

type fakeAdminInstallation struct{ f *fakeAdminEnrollment }

func (i fakeAdminInstallation) Check(_ context.Context) error {
	i.f.identityChecks++
	if i.f.failAt == "identity-after-commit" && i.f.mutations > 0 {
		return errors.New("identity changed")
	}
	return i.f.event("identity-check")
}
func (i fakeAdminInstallation) OpenStore(_ context.Context) (adminEnrollStore, error) {
	if err := i.f.event("store-open"); err != nil {
		return nil, err
	}
	return fakeAdminStore{i.f}, nil
}
func (i fakeAdminInstallation) Close() error { return i.f.event("instance-close") }

type fakeAdminStore struct{ f *fakeAdminEnrollment }

func (s fakeAdminStore) Inspect(_ context.Context) (adminauth.StoreStatus, error) {
	return adminauth.StoreStatus{State: s.f.state, Generation: s.f.record.Generation}, s.f.event("inspect")
}
func (s fakeAdminStore) Load(_ context.Context) (adminauth.CredentialRecord, error) {
	s.f.loads++
	if s.f.failAt == "readback" && s.f.mutations > 0 {
		return adminauth.CredentialRecord{}, errors.New("readback unavailable")
	}
	if s.f.failAt == "wrong-readback" && s.f.mutations > 0 {
		return s.f.old, nil
	}
	return s.f.record, s.f.event("load")
}
func (s fakeAdminStore) EnrollExclusive(_ context.Context) (adminauth.CredentialRecord, adminauth.Secret, error) {
	s.f.mutations++
	if s.f.state != adminauth.StoreEmpty {
		return adminauth.CredentialRecord{}, adminauth.Secret{}, adminauth.ErrStoreConflict
	}
	if err := s.f.event("enroll"); err != nil {
		return adminauth.CredentialRecord{}, adminauth.Secret{}, err
	}
	var err error
	s.f.record, s.f.secret, err = adminauth.Enroll()
	s.f.state = adminauth.StoreReady
	if s.f.failAt == "wrong-secret" {
		return s.f.record, adminauth.Secret{}, err
	}
	if s.f.cancel != nil {
		s.f.cancel()
	}
	return s.f.record, s.f.secret, err
}
func (s fakeAdminStore) RotateCAS(_ context.Context, expected adminauth.CredentialRecord) (adminauth.CredentialRecord, adminauth.Secret, error) {
	s.f.mutations++
	if expected != s.f.old || expected != s.f.record {
		return adminauth.CredentialRecord{}, adminauth.Secret{}, adminauth.ErrStoreConflict
	}
	if err := s.f.event("rotate"); err != nil {
		return adminauth.CredentialRecord{}, adminauth.Secret{}, err
	}
	var err error
	s.f.record, s.f.secret, err = adminauth.RotateCredential(expected)
	s.f.state = adminauth.StoreReady
	return s.f.record, s.f.secret, err
}
func (s fakeAdminStore) Close() error { return s.f.event("store-close") }

func (f *fakeAdminEnrollment) deps() adminEnrollmentDeps {
	return adminEnrollmentDeps{
		console: func(_ io.Reader, _ io.Writer) (adminPrivateConsole, error) {
			if err := f.event("console-open"); err != nil {
				return nil, err
			}
			return fakeAdminConsole{f}, nil
		},
		installation: func(_ context.Context, c adminauth.StoreConfig) (adminOfflineInstallation, error) {
			if c != f.cfg {
				return nil, errors.New("wrong data identity")
			}
			if err := f.event("instance-open"); err != nil {
				return nil, err
			}
			return fakeAdminInstallation{f}, nil
		},
	}
}

func TestAdminEnrollmentAndRotationOrdering(t *testing.T) {
	for _, cmd := range []string{"admin-enroll", "admin-rotate"} {
		t.Run(cmd, func(t *testing.T) {
			f := &fakeAdminEnrollment{cfg: syntheticAdminConfig(t), state: adminauth.StoreEmpty}
			args := adminTestArgs(f.cfg)
			if cmd == "admin-rotate" {
				var err error
				f.record, _, err = adminauth.Enroll()
				if err != nil {
					t.Fatal(err)
				}
				f.old = f.record
				f.state = adminauth.StoreReady
				args = append(args, "--expected-generation", "1")
			}
			var out bytes.Buffer
			if err := runAdminEnrollmentWith(context.Background(), cmd, args, nil, &out, f.deps()); err != nil {
				t.Fatal(err)
			}
			if out.Len() != 0 || f.mutations != 1 || f.reveals != 1 {
				t.Fatal("unexpected output or mutation count")
			}
			want := []string{"console-open", "console-check", "instance-open", "identity-check", "store-open", "inspect"}
			if cmd == "admin-rotate" {
				want = append(want, "load")
			}
			want = append(want, "console-check", "confirm", "console-check", "identity-check")
			if cmd == "admin-rotate" {
				want = append(want, "rotate")
			} else {
				want = append(want, "enroll")
			}
			want = append(want, "load", "identity-check", "console-check", "reveal", "store-close", "instance-close", "console-close")
			if !reflect.DeepEqual(want, f.events) {
				t.Fatalf("order %v", f.events)
			}
		})
	}
}

func TestAdminEnrollmentFailureNeverFallsBack(t *testing.T) {
	tests := []struct {
		at                 string
		want               error
		mutations, reveals int
	}{
		{"console-open", errAdminConsole, 0, 0},
		{"console-check", errAdminConsole, 0, 0},
		{"instance-open", errAdminIdentity, 0, 0},
		{"identity-check", errAdminIdentity, 0, 0},
		{"store-open", adminauth.ErrStoreIO, 0, 0},
		{"inspect", adminauth.ErrStoreIO, 0, 0},
		{"confirm", errAdminConsent, 0, 0},
		{"enroll", errAdminPublication, 1, 0},
		{"readback", errAdminPublication, 1, 0},
		{"wrong-readback", errAdminPublication, 1, 0},
		{"wrong-secret", errAdminUnrevealed, 1, 0},
		{"identity-after-commit", errAdminUnrevealed, 1, 0},
		{"console-after-commit", errAdminUnrevealed, 1, 0},
		{"reveal", errAdminUnrevealed, 1, 1},
		{"store-close", errAdminClose, 1, 1},
	}
	for _, tt := range tests {
		t.Run(tt.at, func(t *testing.T) {
			f := &fakeAdminEnrollment{cfg: syntheticAdminConfig(t), state: adminauth.StoreEmpty, failAt: tt.at}
			var out bytes.Buffer
			err := runAdminEnrollmentWith(context.Background(), "admin-enroll", adminTestArgs(f.cfg), nil, &out, f.deps())
			if !errors.Is(err, tt.want) || f.mutations != tt.mutations || f.reveals != tt.reveals || out.Len() != 0 || strings.Contains(err.Error(), "synthetic-private-error") {
				t.Fatalf("unexpected failure: %v, events %v", err, f.events)
			}
		})
	}
}

func TestAdminEnrollmentRejectsUnexpectedStateOrArguments(t *testing.T) {
	for _, state := range []adminauth.StoreState{adminauth.StoreReady, adminauth.StorePending, adminauth.StoreNeedsReview} {
		t.Run(string(state), func(t *testing.T) {
			f := &fakeAdminEnrollment{cfg: syntheticAdminConfig(t), state: state}
			if err := runAdminEnrollmentWith(context.Background(), "admin-enroll", adminTestArgs(f.cfg), nil, io.Discard, f.deps()); !errors.Is(err, adminauth.ErrStoreConflict) || f.mutations != 0 {
				t.Fatal("nonempty enrollment allowed", err)
			}
		})
	}
	f := &fakeAdminEnrollment{cfg: syntheticAdminConfig(t), state: adminauth.StoreEmpty}
	for _, args := range [][]string{
		adminTestArgs(f.cfg)[:6],
		append(adminTestArgs(f.cfg), "--confirm"),
		append(adminTestArgs(f.cfg), "--credential", "synthetic-private-error-must-not-escape"),
		append(adminTestArgs(f.cfg), "extra"),
		append(adminTestArgs(f.cfg), "--data-id", f.cfg.DataID),
	} {
		if err := runAdminEnrollmentWith(context.Background(), "admin-enroll", args, nil, io.Discard, f.deps()); !errors.Is(err, errAdminArgs) || strings.Contains(err.Error(), "synthetic-private-error") {
			t.Fatal("bad argument accepted", err)
		}
	}
	for _, gen := range []string{"", "0", "01", "+1", "18446744073709551615", "18446744073709551616"} {
		args := append(adminTestArgs(f.cfg), "--expected-generation", gen)
		if err := runAdminEnrollmentWith(context.Background(), "admin-rotate", args, nil, io.Discard, f.deps()); !errors.Is(err, errAdminArgs) {
			t.Fatal("invalid generation accepted", err)
		}
	}
	if len(f.events) != 0 {
		t.Fatal("invalid arguments touched dependencies")
	}
}

func TestAdminRotationStaleGenerationAndCanceledCommit(t *testing.T) {
	f := &fakeAdminEnrollment{cfg: syntheticAdminConfig(t), state: adminauth.StoreReady}
	var err error
	f.record, _, err = adminauth.Enroll()
	if err != nil {
		t.Fatal(err)
	}
	args := append(adminTestArgs(f.cfg), "--expected-generation", "2")
	if err = runAdminEnrollmentWith(context.Background(), "admin-rotate", args, nil, io.Discard, f.deps()); !errors.Is(err, adminauth.ErrStoreConflict) || f.mutations != 0 {
		t.Fatal("stale generation permitted", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f = &fakeAdminEnrollment{cfg: syntheticAdminConfig(t), state: adminauth.StoreEmpty, cancel: cancel}
	if err = runAdminEnrollmentWith(ctx, "admin-enroll", adminTestArgs(f.cfg), nil, io.Discard, f.deps()); !errors.Is(err, errAdminUnrevealed) || f.reveals != 0 || f.mutations != 1 {
		t.Fatal("cancel after commit revealed credential", err)
	}
}

func TestAdminNativeCommandsRemainClosed(t *testing.T) {
	cfg := syntheticAdminConfig(t)
	for _, dir := range []string{cfg.Root, cfg.DataDir} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	var out bytes.Buffer
	if err := runAdminEnrollment(context.Background(), "admin-enroll", adminTestArgs(cfg), strings.NewReader("synthetic"), &out); !errors.Is(err, errAdminNativeGate) || out.Len() != 0 {
		t.Fatal("native command did not fail closed", err)
	}
	if runtime.GOOS == "windows" {
		if s, err := openAdminOfflineInstallation(context.Background(), cfg); s != nil || !(errors.Is(err, adminauth.ErrStoreUnsupported) || errors.Is(err, adminauth.ErrStoreUnsafe)) {
			t.Fatal("Windows path guard admitted unaccepted store", err)
		}
	}
	for _, dir := range []string{cfg.Root, cfg.DataDir} {
		if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
			t.Fatal("disabled command touched installation", err)
		}
	}
}

func TestAdminExistingIdentityImmutableRead(t *testing.T) {
	for _, caseName := range []string{"exact", "missing", "wrong", "duplicate", "case-alias", "schema", "sidecar", "missing-db"} {
		t.Run(caseName, func(t *testing.T) {
			cfg := syntheticAdminConfig(t)
			if err := os.Mkdir(cfg.DataDir, 0700); err != nil {
				t.Fatal(err)
			}
			lock, err := instance.Acquire(cfg.DataDir)
			if err != nil {
				t.Fatal(err)
			}
			defer lock.Close()
			path := filepath.Join(cfg.DataDir, "studio.sqlite")
			if caseName != "missing-db" {
				db, err := sql.Open("sqlite", path)
				if err != nil {
					t.Fatal(err)
				}
				if _, err = db.Exec("CREATE TABLE settings(key TEXT,value TEXT); PRAGMA user_version=5"); err != nil {
					db.Close()
					t.Fatal(err)
				}
				switch caseName {
				case "missing":
				case "wrong":
					_, err = db.Exec("INSERT INTO settings VALUES('data_id_v1','other')")
				case "duplicate":
					_, err = db.Exec("INSERT INTO settings VALUES('data_id_v1',?),('data_id_v1',?)", cfg.DataID, cfg.DataID)
				case "case-alias":
					_, err = db.Exec("INSERT INTO settings VALUES('data_id_v1',?),('DATA_ID_V1',?)", cfg.DataID, cfg.DataID)
				default:
					_, err = db.Exec("INSERT INTO settings VALUES('data_id_v1',?)", cfg.DataID)
				}
				if err == nil && caseName == "schema" {
					_, err = db.Exec("PRAGMA user_version=4")
				}
				if err != nil {
					db.Close()
					t.Fatal(err)
				}
				if err = db.Close(); err != nil {
					t.Fatal(err)
				}
			}
			if caseName == "sidecar" {
				if err = os.WriteFile(path+"-wal", []byte("synthetic"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			before, readErr := os.ReadFile(path)
			err = verifyExistingAdminDataID(context.Background(), cfg)
			if caseName == "exact" {
				if err != nil {
					t.Fatal("valid identity rejected", err)
				}
			} else if !errors.Is(err, errAdminIdentity) {
				t.Fatal("unverified identity accepted", err)
			}
			after, afterErr := os.ReadFile(path)
			if (readErr == nil) != (afterErr == nil) || !bytes.Equal(before, after) {
				t.Fatal("identity read changed DB")
			}
			for _, suffix := range []string{"-wal", "-shm", "-journal"} {
				_, err = os.Lstat(path + suffix)
				if caseName == "sidecar" && suffix == "-wal" {
					if err != nil {
						t.Fatal("sidecar removed", err)
					}
				} else if !errors.Is(err, os.ErrNotExist) {
					t.Fatal("identity read created sidecar", err)
				}
			}
		})
	}
}
