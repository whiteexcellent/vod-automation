package update

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
)

var errActivationFixture = errors.New("injected lifecycle interruption")
var fixtureOldBin = []byte("old-core-binary")
var fixtureNewBin = []byte("new-core-binary")
var fixtureOldData = []byte("schema-1 exact old database")
var fixtureNewData = []byte("schema-2 exact migrated database")

type activationFixtureOps struct {
	running      bool
	packageBytes []byte
	nextData     []byte
	fail         string
	calls        map[string]int
}

func (f *activationFixtureOps) count(name string) { f.calls[name]++ }

func fixtureIdentity(bin, data []byte, p ActivationPlan) ActivationIdentity {
	id := ActivationIdentity{BinarySHA256: shaHex(bin), DataSHA256: shaHex(data), DataID: "fixture-data"}
	switch {
	case bytes.Equal(bin, fixtureOldBin):
		id.Version = p.Stage.CurrentVersion
	case bytes.Equal(bin, fixtureNewBin):
		id.Version = p.Stage.Manifest.Version
	}
	switch {
	case bytes.Equal(data, fixtureOldData) || id.DataSHA256 == p.Old.DataSHA256:
		id.Schema = 1
	case bytes.Equal(data, fixtureNewData) || id.DataSHA256 == p.Next.DataSHA256:
		id.Schema = 2
	}
	return id
}

func readFixtureIdentity(binRoot, dataRoot string, p ActivationPlan) (ActivationIdentity, error) {
	b, err := os.ReadFile(filepath.Join(binRoot, "core.bin"))
	if err != nil {
		return ActivationIdentity{}, err
	}
	d, err := os.ReadFile(filepath.Join(dataRoot, "data.bin"))
	if err != nil {
		return ActivationIdentity{}, err
	}
	return fixtureIdentity(b, d, p), nil
}

func (f *activationFixtureOps) Observe(_ context.Context, p ActivationPlan) (ActivationObservation, error) {
	id, err := readFixtureIdentity(p.InstallRoot, p.DataRoot, p)
	return ActivationObservation{Identity: id, Running: f.running}, err
}

func (f *activationFixtureOps) Compatible(_ context.Context, _ ActivationPlan) error {
	f.count("compatible")
	if f.fail == "compatibility" {
		return errActivationFixture
	}
	return nil
}

func (f *activationFixtureOps) Stop(_ context.Context, _ ActivationPlan) error {
	f.count("stop")
	f.running = false
	if f.fail == "stop-after" {
		return errActivationFixture
	}
	return nil
}

func fixtureCopyNew(src, dst string) error {
	raw, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	file, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, err = file.Write(raw)
	if err == nil {
		err = file.Sync()
	}
	return errors.Join(err, file.Close())
}

func (f *activationFixtureOps) Backup(_ context.Context, p ActivationPlan) error {
	f.count("backup")
	if f.running {
		return errActivationFixture
	}
	if err := fixtureCopyNew(filepath.Join(p.InstallRoot, "core.bin"), filepath.Join(p.BackupRoot, "core.bin")); err != nil {
		return err
	}
	if f.fail == "backup-partial" {
		return errActivationFixture
	}
	return fixtureCopyNew(filepath.Join(p.DataRoot, "data.bin"), filepath.Join(p.BackupRoot, "data.bin"))
}

func (f *activationFixtureOps) VerifyBackup(_ context.Context, p ActivationPlan) (ActivationIdentity, error) {
	f.count("verify-backup")
	return readFixtureIdentity(p.BackupRoot, p.BackupRoot, p)
}

func (f *activationFixtureOps) Apply(_ context.Context, p ActivationPlan, r io.Reader) error {
	f.count("apply")
	if f.running {
		return errActivationFixture
	}
	raw, err := io.ReadAll(r)
	if err != nil || !bytes.Equal(raw, f.packageBytes) {
		return ErrIntegrity
	}
	if err := os.WriteFile(filepath.Join(p.InstallRoot, "core.bin"), fixtureNewBin, 0600); err != nil {
		return err
	}
	if f.fail == "apply-partial" {
		return errActivationFixture
	}
	data := f.nextData
	if data == nil {
		data = fixtureNewData
	}
	return os.WriteFile(filepath.Join(p.DataRoot, "data.bin"), data, 0600)
}

func (f *activationFixtureOps) Restore(_ context.Context, p ActivationPlan) error {
	f.count("restore")
	if f.running {
		return errActivationFixture
	}
	id, err := f.VerifyBackup(context.Background(), p)
	if err != nil || id != p.Old {
		return ErrIntegrity
	}
	b, err := os.ReadFile(filepath.Join(p.BackupRoot, "core.bin"))
	if err != nil {
		return err
	}
	d, err := os.ReadFile(filepath.Join(p.BackupRoot, "data.bin"))
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(p.InstallRoot, "core.bin"), b, 0600); err != nil {
		return err
	}
	if f.fail == "restore-partial" {
		return errActivationFixture
	}
	if err := os.WriteFile(filepath.Join(p.DataRoot, "data.bin"), d, 0600); err != nil {
		return err
	}
	if f.fail == "restore-after" {
		return errActivationFixture
	}
	return nil
}

func (f *activationFixtureOps) Start(_ context.Context, p ActivationPlan, id ActivationIdentity) error {
	f.count("start")
	got, err := readFixtureIdentity(p.InstallRoot, p.DataRoot, p)
	if err != nil || got != id || f.running {
		return ErrReview
	}
	if f.fail == "start-before" {
		return errActivationFixture
	}
	f.running = true
	if f.fail == "start-after" {
		return errActivationFixture
	}
	return nil
}

func (f *activationFixtureOps) Healthy(_ context.Context, p ActivationPlan, id ActivationIdentity) error {
	if !f.running {
		return ErrReview
	}
	if f.fail == "candidate-health" && id == p.Next {
		return errActivationFixture
	}
	return nil
}

func activationFixture(t *testing.T) (ActivationPlan, string, *activationFixtureOps) {
	t.Helper()
	s := makeSignedFixture(t)
	in := offlineInput(s)
	stage := mustPlan(t, in)
	p := ActivationPlan{Stage: stage, StagingRoot: offlineRoot(t),
		InstallRoot: filepath.Join(t.TempDir(), "install"), DataRoot: filepath.Join(t.TempDir(), "data"),
		BackupRoot: filepath.Join(t.TempDir(), "backup")}
	for _, path := range []string{p.InstallRoot, p.DataRoot, p.BackupRoot} {
		if err := os.Mkdir(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	p.Old = fixtureIdentity(fixtureOldBin, fixtureOldData, p)
	p.Next = fixtureIdentity(fixtureNewBin, fixtureNewData, p)
	writeFixture(t, filepath.Join(p.InstallRoot, "core.bin"), fixtureOldBin)
	writeFixture(t, filepath.Join(p.DataRoot, "data.bin"), fixtureOldData)
	p, err := BindActivation(p)
	if err != nil {
		t.Fatal(err)
	}
	got, err := StageOffline(context.Background(), in, stage, p.StagingRoot)
	assertState(t, got, err, StateStaged)
	return p, s.key, &activationFixtureOps{running: true, packageBytes: s.data, calls: map[string]int{}}
}

func assertActivation(t *testing.T, r ActivationResult, err error, state ActivationState) {
	t.Helper()
	if err != nil || r.State != state {
		t.Fatalf("want %s got %+v: %v", state, r, err)
	}
}

func assertActivationIdentity(t *testing.T, p ActivationPlan, ops *activationFixtureOps, id ActivationIdentity, running bool) {
	t.Helper()
	got, err := ops.Observe(context.Background(), p)
	if err != nil || got.Identity != id || got.Running != running {
		t.Fatalf("unexpected observation: %+v %v", got, err)
	}
}

func TestActivationCommitAndExplicitRollback(t *testing.T) {
	ctx := context.Background()
	p, key, ops := activationFixture(t)
	got, err := InspectActivation(ctx, p, key)
	assertActivation(t, got, err, ActivationAbsent)
	got, err = ActivateOffline(ctx, p, key, "activate:"+p.ID, ops)
	assertActivation(t, got, err, ActivationCommitted)
	assertActivationIdentity(t, p, ops, p.Next, true)
	assertFile(t, filepath.Join(p.BackupRoot, "core.bin"), fixtureOldBin)
	assertFile(t, filepath.Join(p.BackupRoot, "data.bin"), fixtureOldData)
	got, err = InspectActivation(ctx, p, key)
	assertActivation(t, got, err, ActivationCommitted)
	if _, err := ActivateOffline(ctx, p, key, "activate:"+p.ID, ops); !errors.Is(err, ErrReplay) {
		t.Fatalf("forward replay: %v", err)
	}
	if _, err := RollbackOffline(ctx, p.StagingRoot, p.Stage, key); !errors.Is(err, ErrReview) {
		t.Fatalf("stage abandonment bypass: %v", err)
	}
	got, err = RollbackActivation(ctx, p, key, "rollback:"+p.ID, ops)
	assertActivation(t, got, err, ActivationRolledBack)
	assertActivationIdentity(t, p, ops, p.Old, true)
	got, err = InspectActivation(ctx, p, key)
	assertActivation(t, got, err, ActivationRolledBack)
	got, err = RollbackActivation(ctx, p, key, "rollback:"+p.ID, ops)
	assertActivation(t, got, err, ActivationRolledBack)
	if ops.calls["apply"] != 1 || ops.calls["backup"] != 1 || ops.calls["restore"] != 1 || ops.calls["start"] != 2 || ops.calls["stop"] != 2 {
		t.Fatalf("unexpected lifecycle calls: %v", ops.calls)
	}
	if _, err := ActivateOffline(ctx, p, key, "activate:"+p.ID, ops); !errors.Is(err, ErrReplay) {
		t.Fatalf("activation after rollback: %v", err)
	}
}

func TestActivationInterruptionRecovery(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		fault   string
		restore int
	}{
		{"stop-after", 0}, {"backup-partial", 0}, {"apply-partial", 1}, {"start-before", 1}, {"start-after", 1}, {"candidate-health", 1},
	} {
		t.Run(tc.fault, func(t *testing.T) {
			p, key, ops := activationFixture(t)
			ops.fail = tc.fault
			if _, err := ActivateOffline(ctx, p, key, "activate:"+p.ID, ops); !errors.Is(err, errActivationFixture) {
				t.Fatalf("expected interruption: %v", err)
			}
			got, err := InspectActivation(ctx, p, key)
			assertActivation(t, got, err, ActivationPending)
			if _, err := ActivateOffline(ctx, p, key, "activate:"+p.ID, ops); !errors.Is(err, ErrReplay) {
				t.Fatalf("forward replay: %v", err)
			}
			ops.fail = ""
			got, err = RollbackActivation(ctx, p, key, "rollback:"+p.ID, ops)
			assertActivation(t, got, err, ActivationRolledBack)
			assertActivationIdentity(t, p, ops, p.Old, true)
			if ops.calls["restore"] != tc.restore {
				t.Fatalf("unexpected restore: %v", ops.calls)
			}
		})
	}
}

func TestActivationRollbackInterruption(t *testing.T) {
	ctx := context.Background()
	t.Run("restore-completed-before-error", func(t *testing.T) {
		p, key, ops := activationFixture(t)
		got, err := ActivateOffline(ctx, p, key, "activate:"+p.ID, ops)
		assertActivation(t, got, err, ActivationCommitted)
		ops.fail = "restore-after"
		if _, err = RollbackActivation(ctx, p, key, "rollback:"+p.ID, ops); !errors.Is(err, errActivationFixture) {
			t.Fatal(err)
		}
		got, err = InspectActivation(ctx, p, key)
		assertActivation(t, got, err, ActivationRollbackPending)
		ops.fail = ""
		got, err = RollbackActivation(ctx, p, key, "rollback:"+p.ID, ops)
		assertActivation(t, got, err, ActivationRolledBack)
		assertActivationIdentity(t, p, ops, p.Old, true)
		if ops.calls["restore"] != 1 {
			t.Fatal("restore replayed")
		}
	})
	t.Run("restore-partial-is-not-replayed", func(t *testing.T) {
		p, key, ops := activationFixture(t)
		got, err := ActivateOffline(ctx, p, key, "activate:"+p.ID, ops)
		assertActivation(t, got, err, ActivationCommitted)
		ops.fail = "restore-partial"
		if _, err = RollbackActivation(ctx, p, key, "rollback:"+p.ID, ops); !errors.Is(err, errActivationFixture) {
			t.Fatal(err)
		}
		ops.fail = ""
		if _, err = RollbackActivation(ctx, p, key, "rollback:"+p.ID, ops); !errors.Is(err, ErrReview) {
			t.Fatalf("ambiguous restore accepted: %v", err)
		}
		if ops.calls["restore"] != 1 || ops.running {
			t.Fatal("unsafe retry or start")
		}
	})
	t.Run("start-completed-before-error", func(t *testing.T) {
		p, key, ops := activationFixture(t)
		got, err := ActivateOffline(ctx, p, key, "activate:"+p.ID, ops)
		assertActivation(t, got, err, ActivationCommitted)
		ops.fail = "start-after"
		if _, err = RollbackActivation(ctx, p, key, "rollback:"+p.ID, ops); !errors.Is(err, errActivationFixture) {
			t.Fatal(err)
		}
		ops.fail = ""
		got, err = RollbackActivation(ctx, p, key, "rollback:"+p.ID, ops)
		assertActivation(t, got, err, ActivationRolledBack)
		if ops.calls["start"] != 2 {
			t.Fatal("start replayed")
		}
	})
	t.Run("start-uncertain-is-not-replayed", func(t *testing.T) {
		p, key, ops := activationFixture(t)
		got, err := ActivateOffline(ctx, p, key, "activate:"+p.ID, ops)
		assertActivation(t, got, err, ActivationCommitted)
		ops.fail = "start-before"
		if _, err = RollbackActivation(ctx, p, key, "rollback:"+p.ID, ops); !errors.Is(err, errActivationFixture) {
			t.Fatal(err)
		}
		ops.fail = ""
		if _, err = RollbackActivation(ctx, p, key, "rollback:"+p.ID, ops); !errors.Is(err, ErrReview) {
			t.Fatal(err)
		}
		if ops.calls["start"] != 2 || ops.running {
			t.Fatal("unsafe start retry")
		}
	})
}

func TestActivationTrustAndNoReplace(t *testing.T) {
	ctx := context.Background()
	t.Run("identity-compatibility-confirmation", func(t *testing.T) {
		p, key, ops := activationFixture(t)
		if _, err := ActivateOffline(ctx, p, key, "activate:wrong", ops); !errors.Is(err, ErrInvalid) {
			t.Fatal(err)
		}
		for _, edit := range []func(*ActivationPlan){
			func(p *ActivationPlan) { p.Old.Version = p.Next.Version },
			func(p *ActivationPlan) { p.Next.Schema = 0 },
			func(p *ActivationPlan) { p.Next.DataID = "other" },
			func(p *ActivationPlan) { p.BackupRoot = p.DataRoot },
			func(p *ActivationPlan) { p.InstallRoot = filepath.Dir(p.StagingRoot) },
		} {
			bad := p
			edit(&bad)
			if _, err := BindActivation(bad); !errors.Is(err, ErrInvalid) {
				t.Fatalf("bad plan accepted: %+v", bad)
			}
		}
		changed := p
		changed.Next.DataSHA256 = shaHex([]byte("different"))
		if _, err := ActivateOffline(ctx, changed, key, "activate:"+changed.ID, ops); !errors.Is(err, ErrInvalid) {
			t.Fatal(err)
		}
		ops.fail = "compatibility"
		if _, err := ActivateOffline(ctx, p, key, "activate:"+p.ID, ops); !errors.Is(err, errActivationFixture) {
			t.Fatal(err)
		}
		got, err := InspectActivation(ctx, p, key)
		assertActivation(t, got, err, ActivationAbsent)
		assertActivationIdentity(t, p, ops, p.Old, true)
		if ops.calls["stop"] != 0 {
			t.Fatal("preflight stopped old runtime")
		}
	})
	t.Run("occupied-backup-and-wrong-installed-data", func(t *testing.T) {
		p, key, ops := activationFixture(t)
		marker := filepath.Join(p.BackupRoot, "keep.bin")
		writeFixture(t, marker, []byte("preserve"))
		if _, err := ActivateOffline(ctx, p, key, "activate:"+p.ID, ops); !errors.Is(err, ErrReview) {
			t.Fatal(err)
		}
		assertFile(t, marker, []byte("preserve"))
		writeFixture(t, filepath.Join(p.DataRoot, "data.bin"), []byte("unexpected"))
		if _, err := ActivateOffline(ctx, p, key, "activate:"+p.ID, ops); !errors.Is(err, ErrReview) {
			t.Fatal(err)
		}
		if ops.calls["stop"] != 0 || ops.calls["backup"] != 0 {
			t.Fatal("unsafe mutation")
		}
	})
	t.Run("journal-mapping-and-backup-tamper", func(t *testing.T) {
		p, key, ops := activationFixture(t)
		got, err := ActivateOffline(ctx, p, key, "activate:"+p.ID, ops)
		assertActivation(t, got, err, ActivationCommitted)
		bad := p
		bad.BackupRoot = t.TempDir()
		bad, err = BindActivation(bad)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = InspectActivation(ctx, bad, key); !errors.Is(err, ErrReview) {
			t.Fatal(err)
		}
		writeFixture(t, filepath.Join(p.BackupRoot, "data.bin"), []byte("tampered"))
		if _, err = RollbackActivation(ctx, p, key, "rollback:"+p.ID, ops); !errors.Is(err, ErrIntegrity) {
			t.Fatal(err)
		}
		assertActivationIdentity(t, p, ops, p.Next, true)
		if ops.calls["restore"] != 0 {
			t.Fatal("restored unverified backup")
		}
	})
	t.Run("changed-candidate-data-not-overwritten", func(t *testing.T) {
		p, key, ops := activationFixture(t)
		got, err := ActivateOffline(ctx, p, key, "activate:"+p.ID, ops)
		assertActivation(t, got, err, ActivationCommitted)
		writeFixture(t, filepath.Join(p.DataRoot, "data.bin"), []byte("new user data"))
		if _, err = RollbackActivation(ctx, p, key, "rollback:"+p.ID, ops); !errors.Is(err, ErrReview) {
			t.Fatal(err)
		}
		assertFile(t, filepath.Join(p.DataRoot, "data.bin"), []byte("new user data"))
		if ops.calls["restore"] != 0 || !ops.running {
			t.Fatal("unsafe rollback")
		}
	})
	t.Run("corrupt-receipt-is-preserved", func(t *testing.T) {
		p, key, ops := activationFixture(t)
		got, err := ActivateOffline(ctx, p, key, "activate:"+p.ID, ops)
		assertActivation(t, got, err, ActivationCommitted)
		path := filepath.Join(p.StagingRoot, transactionName(p.Stage), activationDir, aCommit)
		writeFixture(t, path, []byte("corrupt"))
		if _, err = InspectActivation(ctx, p, key); !errors.Is(err, ErrReview) {
			t.Fatal(err)
		}
		if _, err = RollbackActivation(ctx, p, key, "rollback:"+p.ID, ops); !errors.Is(err, ErrReview) {
			t.Fatal(err)
		}
		assertFile(t, path, []byte("corrupt"))
		if ops.calls["restore"] != 0 {
			t.Fatal("untrusted receipt accepted")
		}
	})
}
