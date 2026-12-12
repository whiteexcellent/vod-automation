//go:build windows || linux

package adminauth

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func storeFixture(t *testing.T) StoreConfig {
	t.Helper()
	parent := t.TempDir()
	cfg := StoreConfig{Root: filepath.Join(parent, "admin"), DataDir: filepath.Join(parent, "data"), DataID: strings.Repeat("a", 32)}
	privateTestDir(t, cfg.Root)
	privateTestDir(t, cfg.DataDir)
	return cfg
}
func openTestStore(t *testing.T, c StoreConfig) *VerifierStore {
	t.Helper()
	s, err := openNativeTestStore(context.Background(), c)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}
func TestNativeVerifierStoreLifecycle(t *testing.T) {
	ctx := context.Background()
	c := storeFixture(t)
	s := openTestStore(t, c)
	st, err := s.Inspect(ctx)
	if err != nil || st.State != StoreEmpty {
		t.Fatalf("empty: %v %v", st, err)
	}
	_, err = s.Load(ctx)
	assertErr(t, err, ErrNotEnrolled)
	other, err := openNativeTestStore(ctx, c)
	if other != nil {
		other.Close()
		t.Fatal("second store opened")
	}
	assertErr(t, err, ErrStoreBusy)
	r, secret, err := s.EnrollExclusive(ctx)
	if err != nil || r.Generation != 1 || secret.Reveal() == "" {
		t.Fatal("enroll failed", err)
	}
	got, err := s.Load(ctx)
	if err != nil || got != r {
		t.Fatal("load", err)
	}
	_, _, err = s.EnrollExclusive(ctx)
	assertErr(t, err, ErrStoreConflict)
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s = openTestStore(t, c)
	got, err = s.Load(ctx)
	if err != nil || got != r {
		t.Fatal("reopen", err)
	}
	next, nextSecret, err := s.RotateCAS(ctx, r)
	if err != nil || next.Generation != 2 || nextSecret.Reveal() == secret.Reveal() {
		t.Fatal("rotate", err)
	}
	_, _, err = s.RotateCAS(ctx, r)
	assertErr(t, err, ErrStoreConflict)
	got, err = s.Load(ctx)
	if err != nil || got != next {
		t.Fatal("load rotated", err)
	}
	m, err := New(got, testConfig())
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	_, err = m.Login(loginReq(), secret.Reveal())
	assertErr(t, err, ErrUnauthorized)
	_ = login(t, m, nextSecret)
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s = openTestStore(t, c)
	got, err = s.Load(ctx)
	if err != nil || got != next {
		t.Fatal("restart after rotation", err)
	}
	names, err := os.ReadDir(c.Root)
	if err != nil || len(names) != 5 {
		t.Fatal("unbounded or missing layout", err)
	}
	for _, name := range []string{latchName, recordName, anchorName, intentName} {
		raw, err := os.ReadFile(filepath.Join(c.Root, name))
		if err != nil {
			t.Fatal(err)
		}
		for _, v := range []string{secret.Reveal(), nextSecret.Reveal()} {
			if bytes.Contains(raw, []byte(v)) {
				t.Fatal("plaintext credential persisted")
			}
		}
	}
}
func TestStoreConfigRejection(t *testing.T) {
	ctx := context.Background()
	c := storeFixture(t)
	for _, tc := range []struct {
		name string
		edit func(*StoreConfig)
	}{
		{"relative", func(c *StoreConfig) { c.Root = "admin" }},
		{"same", func(c *StoreConfig) { c.Root = c.DataDir }},
		{"inside_data", func(c *StoreConfig) { c.Root = filepath.Join(c.DataDir, "admin") }},
		{"inside_auth", func(c *StoreConfig) { c.DataDir = filepath.Join(c.Root, "data") }},
		{"legacy", func(c *StoreConfig) { c.Root = filepath.Join(filepath.Dir(c.Root), ".legacy-local", "admin") }},
		{"wrong_id", func(c *StoreConfig) { c.DataID = "invalid" }},
		{"zero_id", func(c *StoreConfig) { c.DataID = strings.Repeat("0", 32) }},
		{"ads", func(c *StoreConfig) { c.Root += ":stream" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bad := c
			tc.edit(&bad)
			s, err := OpenStore(ctx, bad)
			if s != nil {
				s.Close()
				t.Fatal("unsafe config opened")
			}
			assertErr(t, err, ErrInvalid)
		})
	}
}

type failingBackend struct {
	verifierBackend
	name  string
	after bool
}

func (b failingBackend) publish(name string, raw []byte, replace bool) error {
	if name == b.name && !b.after {
		return ErrStoreIO
	}
	err := b.verifierBackend.publish(name, raw, replace)
	if err == nil && name == b.name && b.after {
		return ErrStoreDurability
	}
	return err
}
func TestNativeStoreCrashBoundaries(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name, target                      string
		after, rotate, recoverable, ready bool
	}{
		{"enroll_latch", latchName, true, false, false, false},
		{"enroll_intent", intentName, true, false, false, false},
		{"enroll_record", recordName, true, false, true, false},
		{"enroll_anchor", anchorName, true, false, false, true},
		{"rotate_intent", intentName, true, true, false, false},
		{"rotate_record", recordName, true, true, true, false},
		{"rotate_anchor", anchorName, true, true, false, true},
		{"rotate_before_intent", intentName, false, true, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := storeFixture(t)
			s := openTestStore(t, c)
			var prior CredentialRecord
			if tc.rotate {
				r, _, err := s.EnrollExclusive(ctx)
				if err != nil {
					t.Fatal(err)
				}
				prior = r
			}
			s.backend = failingBackend{s.backend, tc.target, tc.after}
			var got CredentialRecord
			var secret Secret
			var err error
			if tc.rotate {
				got, secret, err = s.RotateCAS(ctx, prior)
			} else {
				got, secret, err = s.EnrollExclusive(ctx)
			}
			if err == nil || secret.Reveal() != "" || got != (CredentialRecord{}) {
				t.Fatal("uncertain commit revealed credentials")
			}
			_, err = s.Load(ctx)
			assertErr(t, err, ErrStoreReview)
			if err = s.Close(); err != nil {
				t.Fatal(err)
			}
			s = openTestStore(t, c)
			status, err := s.Inspect(ctx)
			switch {
			case tc.ready:
				if err != nil || status.State != StoreReady {
					t.Fatal("exact ready evidence", status, err)
				}
			case tc.recoverable:
				if err != nil || status.State != StorePending || !status.Recoverable {
					t.Fatal("pending", status, err)
				}
				_, err = s.Load(ctx)
				assertErr(t, err, ErrStoreReview)
				status, err = s.Reconcile(ctx)
				if err != nil || status.State != StoreReady {
					t.Fatal("reconcile", status, err)
				}
				r, err := s.Load(ctx)
				if err != nil || r.Generation != status.Generation {
					t.Fatal("reconciled record", err)
				}
				// Recovery never provides the lost generated credential.
				if _, replacement, e := s.RotateCAS(ctx, r); e != nil || replacement.Reveal() == "" {
					t.Fatal("explicit replacement", e)
				}
			default:
				assertErr(t, err, ErrStoreReview)
				if status.State != StoreNeedsReview || status.Recoverable {
					t.Fatal("unexpected review", status)
				}
				_, err = s.Load(ctx)
				assertErr(t, err, ErrStoreReview)
				_, err = s.Reconcile(ctx)
				assertErr(t, err, ErrStoreReview)
				_, secret, err = s.EnrollExclusive(ctx)
				if err == nil || secret.Reveal() != "" {
					t.Fatal("re-enrollment admitted")
				}
			}
		})
	}
}

func TestStoreBindingAndTamper(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []string{"data_id", "different_data_dir", "record_rollback", "anchor_rollback", "intent_rollback", "missing_anchor", "unexpected_temp", "noncanonical_record", "hardlink", "missing_latch", "symlink"} {
		t.Run(tc, func(t *testing.T) {
			c := storeFixture(t)
			s := openTestStore(t, c)
			r, _, err := s.EnrollExclusive(ctx)
			if err != nil {
				t.Fatal(err)
			}
			old := map[string][]byte{}
			for _, n := range []string{recordName, anchorName, intentName} {
				old[n], err = os.ReadFile(filepath.Join(c.Root, n))
				if err != nil {
					t.Fatal(err)
				}
			}
			if _, _, err = s.RotateCAS(ctx, r); err != nil {
				t.Fatal(err)
			}
			if err = s.Close(); err != nil {
				t.Fatal(err)
			}
			write := func(name string, b []byte) {
				t.Helper()
				if e := os.WriteFile(filepath.Join(c.Root, name), b, 0600); e != nil {
					t.Fatal(e)
				}
			}
			switch tc {
			case "data_id":
				c.DataID = strings.Repeat("b", 32)
			case "different_data_dir":
				c.DataDir = filepath.Join(filepath.Dir(c.DataDir), "other-data")
				privateTestDir(t, c.DataDir)
			case "record_rollback":
				write(recordName, old[recordName])
			case "anchor_rollback":
				write(anchorName, old[anchorName])
			case "intent_rollback":
				write(intentName, old[intentName])
			case "missing_anchor":
				if err = os.Remove(filepath.Join(c.Root, anchorName)); err != nil {
					t.Fatal(err)
				}
			case "unexpected_temp":
				write(tempName, []byte("retained"))
			case "noncanonical_record":
				b, e := os.ReadFile(filepath.Join(c.Root, recordName))
				if e != nil {
					t.Fatal(e)
				}
				write(recordName, append(b, ' '))
			case "hardlink":
				target := filepath.Join(filepath.Dir(c.Root), "alias")
				if err = os.Link(filepath.Join(c.Root, recordName), target); err != nil {
					t.Fatal(err)
				}
			case "missing_latch":
				if err = os.Remove(filepath.Join(c.Root, latchName)); err != nil {
					t.Fatal(err)
				}
			case "symlink":
				target := filepath.Join(filepath.Dir(c.Root), "other-record")
				if err = os.WriteFile(target, old[recordName], 0600); err != nil {
					t.Fatal(err)
				}
				if err = os.Remove(filepath.Join(c.Root, recordName)); err != nil {
					t.Fatal(err)
				}
				if err = os.Symlink(target, filepath.Join(c.Root, recordName)); err != nil {
					t.Skip("native file symlink unavailable")
				}
			}
			s = openTestStore(t, c)
			_, err = s.Load(ctx)
			assertErr(t, err, ErrStoreReview)
			_, secret, err := s.EnrollExclusive(ctx)
			if err == nil || secret.Reveal() != "" {
				t.Fatal("tampered store re-enrolled")
			}
			// A stale anchor with exact new record/intent is indistinguishable
			// from a crash, but can ONLY advance to the new verifier.
			if tc == "anchor_rollback" {
				status, err := s.Reconcile(ctx)
				if err != nil || status.Generation != 2 || status.State != StoreReady {
					t.Fatal("anchor forward only", status, err)
				}
			} else {
				_, err = s.Reconcile(ctx)
				assertErr(t, err, ErrStoreReview)
			}
		})
	}
}

func TestCanceledStoreOperations(t *testing.T) {
	c := storeFixture(t)
	s := openTestStore(t, c)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, secret, err := s.EnrollExclusive(ctx)
	if !errors.Is(err, context.Canceled) || secret.Reveal() != "" {
		t.Fatal("canceled enrollment", err)
	}
	status, err := s.Inspect(context.Background())
	if err != nil || status.State != StoreEmpty {
		t.Fatal("canceled operation wrote state", status, err)
	}
}

func TestNativeStoreCrossProcessLock(t *testing.T) {
	ctx := context.Background()
	if os.Getenv("VOD_TEST_ADMIN_LOCK_CHILD") == "1" {
		c := StoreConfig{Root: os.Getenv("VOD_TEST_ADMIN_ROOT"), DataDir: os.Getenv("VOD_TEST_ADMIN_DATA"), DataID: strings.Repeat("a", 32)}
		s, err := openNativeTestStore(ctx, c)
		if s != nil {
			s.Close()
			t.Fatal("cross-process lock escaped")
		}
		assertErr(t, err, ErrStoreBusy)
		return
	}
	c := storeFixture(t)
	s := openTestStore(t, c)
	cmd := exec.Command(os.Args[0], "-test.run=^TestNativeStoreCrossProcessLock$")
	cmd.Env = append(os.Environ(), "VOD_TEST_ADMIN_LOCK_CHILD=1", "VOD_TEST_ADMIN_ROOT="+c.Root, "VOD_TEST_ADMIN_DATA="+c.DataDir)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("synthetic child lock test failed: %v %s", err, out)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = openTestStore(t, c)
	if status, err := s.Inspect(ctx); err != nil || status.State != StoreEmpty {
		t.Fatal("reopen after lock release", status, err)
	}
}

func TestMissingStoreLockIsNotRecreated(t *testing.T) {
	ctx := context.Background()
	c := storeFixture(t)
	s := openTestStore(t, c)
	if _, _, err := s.EnrollExclusive(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(c.Root, lockName)
	if err := os.Remove(p); err != nil {
		t.Fatal(err)
	}
	other, err := openNativeTestStore(ctx, c)
	if other != nil {
		other.Close()
		t.Fatal("missing lock recreated")
	}
	assertErr(t, err, ErrStoreReview)
	if _, err = os.Stat(p); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("missing lock mutated")
	}
}
