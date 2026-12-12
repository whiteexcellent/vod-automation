package update

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
)

func offlineInput(f signedFixture) OfflineInput {
	return OfflineInput{ManifestFile: f.manifest, SignatureFile: f.signature,
		TrustedKeyFile: f.key, PackageFile: f.pkg, CurrentVersion: CurrentVersion}
}

func offlineRoot(t *testing.T) string {
	t.Helper()
	root := filepath.Join(t.TempDir(), OfflineRootName)
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	return root
}

func mustPlan(t *testing.T, in OfflineInput) Plan {
	t.Helper()
	p, err := PlanOffline(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func assertEmpty(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 0 {
		t.Fatalf("unexpected workspace mutation: %v %v", entries, err)
	}
}

func assertFile(t *testing.T, path string, expected []byte) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(got, expected) {
		t.Fatalf("unexpected file contents %s: %v", filepath.Base(path), err)
	}
}

func assertState(t *testing.T, got Transaction, err error, want OfflineState) {
	t.Helper()
	if err != nil || got.State != want {
		t.Fatalf("want state %s, got %+v %v", want, got, err)
	}
}

func TestOfflinePlanStageRollback(t *testing.T) {
	ctx := context.Background()
	f := makeSignedFixture(t)
	in := offlineInput(f)
	root := offlineRoot(t)
	p := mustPlan(t, in)
	if p.Manifest != f.doc || p.Schema != OfflineSchema || !isSHA(p.ID) ||
		p.ManifestSHA256 != shaHex(f.raw) || p.SignerSHA256 != shaHex(f.priv.Public().(ed25519.PublicKey)) {
		t.Fatalf("unexpected plan %+v", p)
	}
	got, err := InspectOffline(ctx, root, p, f.key)
	assertState(t, got, err, StateAbsent)
	assertEmpty(t, root)
	got, err = StageOffline(ctx, in, p, root)
	assertState(t, got, err, StateStaged)
	if got.Recoverable {
		t.Fatal("complete stage marked recoverable")
	}
	dir := filepath.Join(root, transactionName(p))
	assertFile(t, filepath.Join(dir, p.Manifest.File), f.data)
	assertFile(t, filepath.Join(dir, manifestRecord), f.raw)
	assertFile(t, filepath.Join(dir, signatureRecord), ed25519.Sign(f.priv, f.raw))
	assertFile(t, filepath.Join(dir, stagedRecord), checkpoint(p, StateStaged))
	got, err = InspectOffline(ctx, root, p, f.key)
	assertState(t, got, err, StateStaged)
	got, err = RecoverOffline(ctx, root, p, f.key)
	assertState(t, got, err, StateStaged)
	if _, err = StageOffline(ctx, in, p, root); !errors.Is(err, ErrReplay) {
		t.Fatalf("stage replay: %v", err)
	}
	got, err = RollbackOffline(ctx, root, p, f.key)
	assertState(t, got, err, StateRolledBack)
	assertFile(t, filepath.Join(dir, rollbackIntent), checkpoint(p, StateRollbackPending))
	assertFile(t, filepath.Join(dir, rollbackRecord), checkpoint(p, StateRolledBack))
	got, err = RollbackOffline(ctx, root, p, f.key)
	assertState(t, got, err, StateRolledBack)
	got, err = InspectOffline(ctx, root, p, f.key)
	assertState(t, got, err, StateRolledBack)
	if _, err = RecoverOffline(ctx, root, p, f.key); !errors.Is(err, ErrReplay) {
		t.Fatalf("rolled-back transaction recovered: %v", err)
	}
	if _, err = StageOffline(ctx, in, p, root); !errors.Is(err, ErrReplay) {
		t.Fatalf("rollback replay: %v", err)
	}
	assertFile(t, f.pkg, f.data)
	assertFile(t, f.manifest, f.raw)
	assertFile(t, filepath.Join(dir, p.Manifest.File), f.data)
}

func TestOfflineVerificationBeforeWrites(t *testing.T) {
	ctx := context.Background()
	f := makeSignedFixture(t)
	in := offlineInput(f)
	p := mustPlan(t, in)
	for _, tc := range []struct {
		name   string
		mutate func(*OfflineInput, *Plan)
		want   error
	}{
		{"signature", func(_ *OfflineInput, _ *Plan) { writeFixture(t, f.signature, make([]byte, ed25519.SignatureSize)) }, ErrSignature},
		{"same_size_package_tamper", func(_ *OfflineInput, _ *Plan) { b := bytes.Clone(f.data); b[0] ^= 1; writeFixture(t, f.pkg, b) }, ErrIntegrity},
		{"package_size", func(_ *OfflineInput, _ *Plan) { writeFixture(t, f.pkg, append(bytes.Clone(f.data), 1)) }, ErrIntegrity},
		{"changed_current", func(i *OfflineInput, _ *Plan) { i.CurrentVersion = "0.3.1" }, ErrReview},
		{"equal_version", func(i *OfflineInput, _ *Plan) { i.CurrentVersion = f.doc.Version }, ErrVersion},
		{"downgrade", func(i *OfflineInput, _ *Plan) { i.CurrentVersion = "0.5.0" }, ErrVersion},
		{"forged_plan", func(_ *OfflineInput, p *Plan) { p.Manifest.Bytes++ }, ErrInvalid},
		{"wrong_platform_plan", func(_ *OfflineInput, p *Plan) { p.Manifest.OS = "other"; p.ID = planID(*p) }, ErrInvalid},
		{"wrong_arch_plan", func(_ *OfflineInput, p *Plan) { p.Manifest.Arch = "arm64"; p.ID = planID(*p) }, ErrInvalid},
		{"changed_signed_representation", func(_ *OfflineInput, _ *Plan) { raw, _ := json.MarshalIndent(f.doc, "", " "); f.sign(t, raw) }, ErrReview},
		{"untrusted_key", func(_ *OfflineInput, _ *Plan) {
			other := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{0x44}, ed25519.SeedSize))
			writeFixture(t, f.key, other.Public().(ed25519.PublicKey))
		}, ErrSignature},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writeFixture(t, f.pkg, f.data)
			writeFixture(t, f.key, f.priv.Public().(ed25519.PublicKey))
			f.sign(t, f.raw)
			root := offlineRoot(t)
			i, expected := in, p
			tc.mutate(&i, &expected)
			if _, err := StageOffline(ctx, i, expected, root); !errors.Is(err, tc.want) {
				t.Fatalf("want %v got %v", tc.want, err)
			}
			assertEmpty(t, root)
		})
	}
}

func TestOfflineRootSafety(t *testing.T) {
	ctx := context.Background()
	f := makeSignedFixture(t)
	in := offlineInput(f)
	p := mustPlan(t, in)
	t.Run("unknown_existing_file", func(t *testing.T) {
		root := offlineRoot(t)
		original := filepath.Join(root, "existing.bin")
		writeFixture(t, original, []byte("keep"))
		if _, err := StageOffline(ctx, in, p, root); !errors.Is(err, ErrReview) {
			t.Fatalf("unsafe occupied root: %v", err)
		}
		assertFile(t, original, []byte("keep"))
		entries, _ := os.ReadDir(root)
		if len(entries) != 1 {
			t.Fatal("unexpected mutation")
		}
	})
	t.Run("wrong_root_name", func(t *testing.T) {
		root := t.TempDir()
		if _, err := StageOffline(ctx, in, p, root); !errors.Is(err, ErrInvalid) {
			t.Fatalf("unexpected root accepted: %v", err)
		}
		assertEmpty(t, root)
	})
	t.Run("protected_ancestor", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), ".legacy-local", OfflineRootName)
		if err := os.MkdirAll(root, 0700); err != nil {
			t.Fatal(err)
		}
		if _, err := StageOffline(ctx, in, p, root); err == nil {
			t.Fatal("protected root accepted")
		}
		assertEmpty(t, root)
	})
	t.Run("junction_or_symlink", func(t *testing.T) {
		target := t.TempDir()
		root := filepath.Join(t.TempDir(), OfflineRootName)
		err := os.Symlink(target, root)
		if err != nil && runtime.GOOS == "windows" {
			_, err = exec.Command("cmd.exe", "/d", "/c", "mklink", "/J", root, target).CombinedOutput()
		}
		if err != nil {
			t.Skipf("directory link unavailable: %v", err)
		}
		if _, err = StageOffline(ctx, in, p, root); err == nil {
			t.Fatal("linked root accepted")
		}
		assertEmpty(t, target)
	})
	t.Run("hardlinked_lock", func(t *testing.T) {
		root := offlineRoot(t)
		original := filepath.Join(t.TempDir(), "lock-source")
		writeFixture(t, original, nil)
		if err := os.Link(original, filepath.Join(root, offlineLock)); err != nil {
			t.Skipf("hardlink unavailable: %v", err)
		}
		if _, err := StageOffline(ctx, in, p, root); !errors.Is(err, ErrReview) {
			t.Fatalf("linked lock accepted: %v", err)
		}
		assertFile(t, original, nil)
	})
	t.Run("different_candidate", func(t *testing.T) {
		root := offlineRoot(t)
		if got, err := StageOffline(ctx, in, p, root); err != nil || got.State != StateStaged {
			t.Fatal(got, err)
		}
		changed := in
		changed.CurrentVersion = "0.3.1"
		q := mustPlan(t, changed)
		if _, err := StageOffline(ctx, changed, q, root); !errors.Is(err, ErrReview) {
			t.Fatalf("second candidate accepted: %v", err)
		}
		got, err := InspectOffline(ctx, root, p, f.key)
		assertState(t, got, err, StateStaged)
	})
}

func TestOfflineTamperedJournal(t *testing.T) {
	ctx := context.Background()
	f := makeSignedFixture(t)
	in := offlineInput(f)
	p := mustPlan(t, in)
	for _, tc := range []struct {
		name   string
		mutate func(string)
	}{
		{"package", func(dir string) {
			b := bytes.Clone(f.data)
			b[0] ^= 1
			writeFixture(t, filepath.Join(dir, p.Manifest.File), b)
		}},
		{"signed_manifest", func(dir string) { writeFixture(t, filepath.Join(dir, manifestRecord), append(bytes.Clone(f.raw), ' ')) }},
		{"signature", func(dir string) {
			writeFixture(t, filepath.Join(dir, signatureRecord), make([]byte, ed25519.SignatureSize))
		}},
		{"intent", func(dir string) { writeFixture(t, filepath.Join(dir, intentFile), []byte("{}")) }},
		{"partial_staged_record", func(dir string) { writeFixture(t, filepath.Join(dir, stagedRecord), []byte("{")) }},
		{"partial_rollback_intent", func(dir string) { writeFixture(t, filepath.Join(dir, rollbackIntent), []byte("{")) }},
		{"rollback_out_of_order", func(dir string) { writeFixture(t, filepath.Join(dir, rollbackRecord), checkpoint(p, StateRolledBack)) }},
		{"unknown_file", func(dir string) { writeFixture(t, filepath.Join(dir, "unknown"), []byte("keep")) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := offlineRoot(t)
			got, err := StageOffline(ctx, in, p, root)
			assertState(t, got, err, StateStaged)
			dir := filepath.Join(root, transactionName(p))
			tc.mutate(dir)
			got, err = InspectOffline(ctx, root, p, f.key)
			if !errors.Is(err, ErrReview) || got.State != StateNeedsReview || got.Recoverable {
				t.Fatalf("tampered evidence accepted %+v %v", got, err)
			}
			if _, err = RecoverOffline(ctx, root, p, f.key); !errors.Is(err, ErrReview) {
				t.Fatalf("tampered evidence recovered %v", err)
			}
			if _, err = RollbackOffline(ctx, root, p, f.key); !errors.Is(err, ErrReview) {
				t.Fatalf("tampered evidence rolled back %v", err)
			}
			assertFile(t, f.pkg, f.data)
		})
	}
	t.Run("wrong_trusted_key", func(t *testing.T) {
		root := offlineRoot(t)
		got, err := StageOffline(ctx, in, p, root)
		assertState(t, got, err, StateStaged)
		other := filepath.Join(t.TempDir(), "other.pub")
		writeFixture(t, other, bytes.Repeat([]byte{5}, ed25519.PublicKeySize))
		if _, err = InspectOffline(ctx, root, p, other); !errors.Is(err, ErrSignature) {
			t.Fatalf("wrong trust accepted: %v", err)
		}
		if _, err = RollbackOffline(ctx, root, p, other); !errors.Is(err, ErrSignature) {
			t.Fatalf("wrong trust accepted: %v", err)
		}
	})
}

type cancelOnStageContext struct {
	context.Context
	cancel context.CancelFunc
	file   string
}

func (c cancelOnStageContext) Err() error {
	if st, err := os.Stat(c.file); err == nil && st.Size() > 0 {
		c.cancel()
	}
	return c.Context.Err()
}

func TestOfflineCancellationRetainsPartial(t *testing.T) {
	f := makeSignedFixture(t)
	// A few chunks, not a real release or executable.
	f.data = bytes.Repeat([]byte{0x3c}, 256<<10)
	f.doc.Bytes = int64(len(f.data))
	f.doc.SHA256 = shaHex(f.data)
	f.raw, _ = json.Marshal(f.doc)
	writeFixture(t, f.pkg, f.data)
	f.sign(t, f.raw)
	in := offlineInput(f)
	p := mustPlan(t, in)
	root := offlineRoot(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := StageOffline(ctx, in, p, root); !errors.Is(err, context.Canceled) {
		t.Fatalf("pre-stage cancellation: %v", err)
	}
	assertEmpty(t, root)
	ctx, cancel = context.WithCancel(context.Background())
	defer cancel()
	path := filepath.Join(root, transactionName(p), p.Manifest.File)
	got, err := StageOffline(cancelOnStageContext{ctx, cancel, path}, in, p, root)
	if !errors.Is(err, context.Canceled) || !errors.Is(err, ErrReview) || got.State != StateNeedsReview {
		t.Fatalf("mid-stage cancellation: %+v %v", got, err)
	}
	st, err := os.Stat(path)
	if err != nil || st.Size() <= 0 || st.Size() >= f.doc.Bytes {
		t.Fatalf("expected retained partial: %v %v", st, err)
	}
	prefix, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(prefix, f.data[:len(prefix)]) {
		t.Fatalf("unexpected partial: %v", err)
	}
	if _, err = RecoverOffline(context.Background(), root, p, f.key); !errors.Is(err, ErrReview) {
		t.Fatalf("partial recovered: %v", err)
	}
	if _, err = StageOffline(context.Background(), in, p, root); !errors.Is(err, ErrReplay) {
		t.Fatalf("partial stage replay: %v", err)
	}
	assertFile(t, path, prefix)
	assertFile(t, f.pkg, f.data)
}

// Synthesize the exact on-disk state at a process interruption immediately
// before a stage/rollback checkpoint, without deleting any committed record.
func interruptedStage(t *testing.T, f signedFixture, p Plan, root string) string {
	t.Helper()
	writeFixture(t, filepath.Join(root, offlineLock), nil)
	dir := filepath.Join(root, transactionName(p))
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	writeFixture(t, filepath.Join(dir, intentFile), planRecord(p))
	writeFixture(t, filepath.Join(dir, manifestRecord), f.raw)
	writeFixture(t, filepath.Join(dir, signatureRecord), ed25519.Sign(f.priv, f.raw))
	writeFixture(t, filepath.Join(dir, p.Manifest.File), f.data)
	return dir
}

func TestOfflineProcessRecovery(t *testing.T) {
	ctx := context.Background()
	if mode := os.Getenv("VOD_TEST_OFFLINE_RECOVERY_MODE"); mode != "" {
		var p Plan
		if err := json.Unmarshal([]byte(os.Getenv("VOD_TEST_OFFLINE_RECOVERY_PLAN")), &p); err != nil {
			t.Fatal(err)
		}
		root, key := os.Getenv("VOD_TEST_OFFLINE_RECOVERY_ROOT"), os.Getenv("VOD_TEST_OFFLINE_RECOVERY_KEY")
		switch mode {
		case "stage":
			got, err := RecoverOffline(ctx, root, p, key)
			assertState(t, got, err, StateStaged)
		case "rollback":
			got, err := RollbackOffline(ctx, root, p, key)
			assertState(t, got, err, StateRolledBack)
		case "busy":
			if _, err := InspectOffline(ctx, root, p, key); !errors.Is(err, ErrBusy) {
				t.Fatalf("expected held cross-process lock: %v", err)
			}
		default:
			t.Fatal("unexpected test mode")
		}
		return
	}
	f := makeSignedFixture(t)
	p := mustPlan(t, offlineInput(f))
	root := offlineRoot(t)
	dir := interruptedStage(t, f, p, root)
	got, err := InspectOffline(ctx, root, p, f.key)
	assertState(t, got, err, StateNeedsReview)
	if !got.Recoverable || got.Reason != "staged_checkpoint_missing" {
		t.Fatalf("unexpected recovery %+v", got)
	}
	if _, err = os.Stat(filepath.Join(dir, stagedRecord)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("inspect unexpectedly committed stage: %v", err)
	}
	raw, _ := json.Marshal(p)
	child := func(mode string) {
		t.Helper()
		cmd := exec.Command(os.Args[0], "-test.run=^TestOfflineProcessRecovery$")
		cmd.Env = append(os.Environ(), "VOD_TEST_OFFLINE_RECOVERY_MODE="+mode,
			"VOD_TEST_OFFLINE_RECOVERY_PLAN="+string(raw),
			"VOD_TEST_OFFLINE_RECOVERY_ROOT="+root,
			"VOD_TEST_OFFLINE_RECOVERY_KEY="+f.key)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("child %s: %v %s", mode, err, out)
		}
	}
	lock, err := os.OpenFile(filepath.Join(root, offlineLock), os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err = lockOffline(lock); err != nil {
		lock.Close()
		t.Fatal(err)
	}
	child("busy")
	unlockOffline(lock)
	lock.Close()
	child("stage")
	got, err = InspectOffline(ctx, root, p, f.key)
	assertState(t, got, err, StateStaged)
	writeFixture(t, filepath.Join(dir, rollbackIntent), checkpoint(p, StateRollbackPending))
	got, err = InspectOffline(ctx, root, p, f.key)
	assertState(t, got, err, StateRollbackPending)
	if _, err = RecoverOffline(ctx, root, p, f.key); !errors.Is(err, ErrReplay) {
		t.Fatalf("rollback intent ignored: %v", err)
	}
	child("rollback")
	got, err = InspectOffline(ctx, root, p, f.key)
	assertState(t, got, err, StateRolledBack)
	assertFile(t, filepath.Join(dir, p.Manifest.File), f.data)
}
