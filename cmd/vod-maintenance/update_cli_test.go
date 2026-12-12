package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/whiteexcellent/vod-automation/internal/update"
)

type updateCLIFixture struct {
	home, workspace, manifest, signature, key, pkg, planFile string
	plan                                                     update.Plan
	planBytes, payload                                       []byte
}

func updateCLIHash(b []byte) string {
	digest := sha256.Sum256(b)
	return hex.EncodeToString(digest[:])
}

func writeUpdateCLIFixture(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
}

func (f updateCLIFixture) candidateArgs() []string {
	return []string{"--manifest", f.manifest, "--signature", f.signature, "--public-key", f.key,
		"--package", f.pkg, "--current-version", f.plan.CurrentVersion}
}

func (f updateCLIFixture) reviewArgs() []string {
	return []string{"--expected-plan", f.planFile, "--plan-sha256", updateCLIHash(f.planBytes), "--staging-root", f.workspace}
}

func (f updateCLIFixture) stageArgs() []string {
	return append(append(append([]string{"stage-update"}, f.candidateArgs()...), f.reviewArgs()...), "--confirm-stage", "stage:"+f.plan.ID)
}

func (f updateCLIFixture) inspectArgs() []string {
	return append(append([]string{"inspect-update"}, f.reviewArgs()...), "--public-key", f.key)
}

func (f updateCLIFixture) stageActionArgs(abandon bool) []string {
	cmd, flag, confirm := "recover-update-stage", "--confirm-recover", "recover:"
	if abandon {
		cmd, flag, confirm = "abandon-update-stage", "--confirm-abandon", "abandon:"
	}
	return append(append(append([]string{cmd}, f.reviewArgs()...), "--public-key", f.key), flag, confirm+f.plan.ID)
}

func updateCLIRun(t *testing.T, ctx context.Context, args []string) ([]byte, error) {
	t.Helper()
	var out, stderr bytes.Buffer
	err := run(ctx, args, &out, &stderr)
	return out.Bytes(), err
}

func makeUpdateCLIFixture(t *testing.T) updateCLIFixture {
	t.Helper()
	if runtime.GOARCH != "amd64" || (runtime.GOOS != "windows" && runtime.GOOS != "linux") {
		t.Skip("supported offline targets only")
	}
	f := updateCLIFixture{home: t.TempDir(), payload: []byte("inert signed fixture, not a real archive or executable")}
	f.workspace = filepath.Join(f.home, update.OfflineRootName)
	if err := os.Mkdir(f.workspace, 0700); err != nil {
		t.Fatal(err)
	}
	name := "vod-automation-studio-0.4.0-" + runtime.GOOS + "-amd64"
	if runtime.GOOS == "windows" {
		name += ".zip"
	} else {
		name += ".tar.gz"
	}
	f.manifest = filepath.Join(f.home, "candidate.json")
	f.signature = filepath.Join(f.home, "candidate.sig")
	f.key = filepath.Join(f.home, "trusted.pub")
	f.pkg = filepath.Join(f.home, name)
	f.planFile = filepath.Join(f.home, "reviewed-plan.json")
	m := update.Manifest{Schema: 1, Version: "0.4.0", OS: runtime.GOOS, Arch: "amd64", File: name,
		Bytes: int64(len(f.payload)), SHA256: updateCLIHash(f.payload)}
	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	key := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{0x29}, ed25519.SeedSize))
	for path, data := range map[string][]byte{
		f.manifest: raw, f.signature: ed25519.Sign(key, raw), f.key: key.Public().(ed25519.PublicKey), f.pkg: f.payload,
	} {
		writeUpdateCLIFixture(t, path, data)
	}
	f.plan.CurrentVersion = "0.3.2"
	f.planBytes, err = updateCLIRun(t, context.Background(), append([]string{"plan-update"}, f.candidateArgs()...))
	if err != nil || json.Unmarshal(f.planBytes, &f.plan) != nil || f.plan.Manifest != m || f.plan.CurrentVersion != "0.3.2" {
		t.Fatalf("plan-update failed: %v", err)
	}
	canonical, err := json.Marshal(f.plan)
	if err != nil || !bytes.Equal(f.planBytes, append(canonical, '\n')) {
		t.Fatal("CLI plan must be exact compact JSON plus LF", err)
	}
	writeUpdateCLIFixture(t, f.planFile, f.planBytes)
	assertUpdateCLIEmpty(t, f.workspace)
	return f
}

func assertUpdateCLIEmpty(t *testing.T, root string) {
	t.Helper()
	entries, err := os.ReadDir(root)
	if err != nil || len(entries) != 0 {
		t.Fatal("unexpected workspace mutation", entries, err)
	}
}

func assertUpdateCLIState(t *testing.T, raw []byte, state update.OfflineState, activation bool) update.Transaction {
	t.Helper()
	var tx update.Transaction
	if err := json.Unmarshal(raw, &tx); err != nil || tx.State != state || tx.ActivationEvidencePresent != activation {
		t.Fatalf("unexpected transaction report %q: %v", raw, err)
	}
	return tx
}

func TestCLIUpdatePlanStageInspectReplay(t *testing.T) {
	f := makeUpdateCLIFixture(t)
	ctx := context.Background()
	raw, err := updateCLIRun(t, ctx, f.inspectArgs())
	if err != nil {
		t.Fatal(err)
	}
	assertUpdateCLIState(t, raw, update.StateAbsent, false)
	assertUpdateCLIEmpty(t, f.workspace)
	raw, err = updateCLIRun(t, ctx, f.stageArgs())
	if err != nil {
		t.Fatal(err)
	}
	tx := assertUpdateCLIState(t, raw, update.StateStaged, false)
	if tx.Plan != f.plan || tx.Recoverable {
		t.Fatal("stage did not retain exact reviewed plan")
	}
	dir := filepath.Join(f.workspace, "txn-"+f.plan.ID)
	staged := filepath.Join(dir, f.plan.Manifest.File)
	got, err := os.ReadFile(staged)
	if err != nil || !bytes.Equal(got, f.payload) {
		t.Fatal("staged payload differs", err)
	}
	raw, err = updateCLIRun(t, ctx, f.inspectArgs())
	if err != nil {
		t.Fatal(err)
	}
	assertUpdateCLIState(t, raw, update.StateStaged, false)
	if raw, err = updateCLIRun(t, ctx, f.stageArgs()); !errors.Is(err, update.ErrReplay) || len(raw) != 0 {
		t.Fatal("stage replay accepted", err)
	}
	// A missing stage receipt is a review result, not success or a repair.
	receipt := filepath.Join(dir, "staged.json")
	if err := os.Remove(receipt); err != nil {
		t.Fatal(err)
	}
	raw, err = updateCLIRun(t, ctx, f.inspectArgs())
	if !errors.Is(err, update.ErrReview) {
		t.Fatal("incomplete receipt reported as success", err)
	}
	tx = assertUpdateCLIState(t, raw, update.StateNeedsReview, false)
	if !tx.Recoverable || tx.Reason != "staged_checkpoint_missing" {
		t.Fatal("wrong recovery evidence", tx)
	}
	if _, err := os.Stat(receipt); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("inspection repaired receipt", err)
	}
	writeUpdateCLIFixture(t, staged, bytes.Repeat([]byte("x"), len(f.payload)))
	raw, err = updateCLIRun(t, ctx, f.inspectArgs())
	if !errors.Is(err, update.ErrReview) {
		t.Fatal("tampered stage reported as success", err)
	}
	assertUpdateCLIState(t, raw, update.StateNeedsReview, false)
	original, err := os.ReadFile(f.pkg)
	if err != nil || !bytes.Equal(original, f.payload) {
		t.Fatal("source package changed", err)
	}
}

func updateCLIChange(args []string, name, value string) []string {
	copy := append([]string(nil), args...)
	for i := 1; i+1 < len(copy); i++ {
		if copy[i] == "--"+name {
			copy[i+1] = value
			return copy
		}
	}
	return copy
}

func TestCLIUpdateRejectsBeforeWriting(t *testing.T) {
	f := makeUpdateCLIFixture(t)
	ctx := context.Background()
	base := f.stageArgs()
	for name, args := range map[string][]string{
		"missing confirmation": base[:len(base)-2],
		"wrong confirmation":   updateCLIChange(base, "confirm-stage", "stage:wrong"),
		"wrong pin":            updateCLIChange(base, "plan-sha256", strings.Repeat("0", 64)),
		"current mismatch":     updateCLIChange(base, "current-version", "0.3.1"),
		"relative plan":        updateCLIChange(base, "expected-plan", "plan.json"),
		"wrong root":           updateCLIChange(base, "staging-root", filepath.Join(f.home, "wrong-root")),
		"workspace key":        updateCLIChange(base, "public-key", filepath.Join(f.workspace, "key.pub")),
		"workspace plan":       updateCLIChange(base, "expected-plan", filepath.Join(f.workspace, "plan.json")),
		"duplicate":            append(append([]string(nil), base...), "--confirm-stage=stage:"+f.plan.ID),
		"unknown":              append(append([]string(nil), base...), "--activate=true"),
		"positional":           append(append([]string(nil), base...), "unexpected"),
	} {
		t.Run(name, func(t *testing.T) {
			if raw, err := updateCLIRun(t, ctx, args); err == nil || len(raw) != 0 {
				t.Fatal("invalid stage accepted or emitted success", err)
			}
			assertUpdateCLIEmpty(t, f.workspace)
		})
	}
	altered := bytes.Replace(f.planBytes, []byte(`"schema":1`), []byte(`"schema":1,"schema":1`), 1)
	writeUpdateCLIFixture(t, f.planFile, altered)
	if _, err := updateCLIRun(t, ctx, updateCLIChange(base, "plan-sha256", updateCLIHash(altered))); !errors.Is(err, update.ErrInvalid) {
		t.Fatal("ambiguous re-pinned plan accepted", err)
	}
	assertUpdateCLIEmpty(t, f.workspace)
	writeUpdateCLIFixture(t, f.planFile, f.planBytes)
	wrongKey := filepath.Join(f.home, "wrong.pub")
	writeUpdateCLIFixture(t, wrongKey, bytes.Repeat([]byte{0x11}, ed25519.PublicKeySize))
	if _, err := updateCLIRun(t, ctx, updateCLIChange(base, "public-key", wrongKey)); !errors.Is(err, update.ErrSignature) {
		t.Fatal("wrong signer accepted for stage", err)
	}
	if _, err := updateCLIRun(t, ctx, updateCLIChange(f.inspectArgs(), "public-key", wrongKey)); !errors.Is(err, update.ErrSignature) {
		t.Fatal("wrong signer accepted for inspection", err)
	}
	assertUpdateCLIEmpty(t, f.workspace)
	if _, err := updateCLIRun(t, ctx, updateCLIChange(append([]string{"plan-update"}, f.candidateArgs()...), "current-version", f.plan.Manifest.Version)); !errors.Is(err, update.ErrVersion) {
		t.Fatal("same-version plan accepted", err)
	}
	assertUpdateCLIEmpty(t, f.workspace)
	writeUpdateCLIFixture(t, f.pkg, bytes.Repeat([]byte("x"), len(f.payload)))
	if _, err := updateCLIRun(t, ctx, base); !errors.Is(err, update.ErrIntegrity) {
		t.Fatal("changed source accepted", err)
	}
	assertUpdateCLIEmpty(t, f.workspace)
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := updateCLIRun(t, cancelled, base); !errors.Is(err, context.Canceled) {
		t.Fatal("cancel ignored", err)
	}
	assertUpdateCLIEmpty(t, f.workspace)
	for _, cmd := range []string{"activate-update", "rollback-update", "recover-update", "recover-update-receipt", "install-update"} {
		if raw, err := updateCLIRun(t, ctx, []string{cmd}); err == nil || len(raw) != 0 {
			t.Fatal("unavailable lifecycle command exposed", cmd, err)
		}
	}
	assertUpdateCLIEmpty(t, f.workspace)
}

func assertStageActionReport(t *testing.T, raw []byte, state update.OfflineState, activation bool) {
	t.Helper()
	assertUpdateCLIState(t, raw, state, activation)
	var evidence struct {
		Scope                  string `json:"scope"`
		InstalledStateVerified *bool  `json:"installed_state_verified"`
		InstalledChanges       *bool  `json:"installed_changes_performed"`
	}
	if err := json.Unmarshal(raw, &evidence); err != nil || evidence.Scope != "staging_only" ||
		evidence.InstalledStateVerified == nil || *evidence.InstalledStateVerified ||
		evidence.InstalledChanges == nil || *evidence.InstalledChanges {
		t.Fatal("ambiguous stage-action report", err, string(raw))
	}
}

func TestCLIUpdateStageActionRecoveryAndAbandonment(t *testing.T) {
	f := makeUpdateCLIFixture(t)
	ctx := context.Background()
	recoverArgs, abandonArgs := f.stageActionArgs(false), f.stageActionArgs(true)
	for _, args := range [][]string{recoverArgs, abandonArgs} {
		raw, err := updateCLIRun(t, ctx, args)
		if !errors.Is(err, update.ErrReview) {
			t.Fatal("absent transaction reported success", err)
		}
		assertStageActionReport(t, raw, update.StateAbsent, false)
		assertUpdateCLIEmpty(t, f.workspace)
	}
	if _, err := updateCLIRun(t, ctx, f.stageArgs()); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(f.workspace, "txn-"+f.plan.ID)
	receipt := filepath.Join(dir, "staged.json")
	expectedReceipt, err := os.ReadFile(receipt)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.Remove(receipt); err != nil {
		t.Fatal(err)
	}
	staged := filepath.Join(dir, f.plan.Manifest.File)
	for _, args := range [][]string{
		updateCLIChange(recoverArgs, "confirm-recover", "recover:wrong"),
		updateCLIChange(recoverArgs, "plan-sha256", strings.Repeat("0", 64)),
		updateCLIChange(recoverArgs, "public-key", filepath.Join(f.workspace, "key.pub")),
		append(append([]string(nil), recoverArgs...), "--confirm-recover=recover:"+f.plan.ID),
		recoverArgs[:len(recoverArgs)-2],
	} {
		if raw, err := updateCLIRun(t, ctx, args); err == nil || len(raw) != 0 {
			t.Fatal("invalid recovery precondition accepted", err)
		}
		if _, err := os.Stat(receipt); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("rejected recovery changed receipt", err)
		}
	}
	// Complete staged bytes, not the external candidate, authorize repair.
	if err := os.Remove(f.pkg); err != nil {
		t.Fatal(err)
	}
	raw, err := updateCLIRun(t, ctx, recoverArgs)
	if err != nil {
		t.Fatal(err)
	}
	assertStageActionReport(t, raw, update.StateStaged, false)
	if got, err := os.ReadFile(receipt); err != nil || !bytes.Equal(got, expectedReceipt) {
		t.Fatal("recovery did not reproduce exact receipt", err)
	}
	if raw, err := updateCLIRun(t, ctx, updateCLIChange(abandonArgs, "confirm-abandon", "recover:"+f.plan.ID)); err == nil || len(raw) != 0 {
		t.Fatal("wrong abandonment confirmation accepted", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "rollback-intent.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("rejected abandonment wrote intent", err)
	}
	raw, err = updateCLIRun(t, ctx, abandonArgs)
	if err != nil {
		t.Fatal(err)
	}
	assertStageActionReport(t, raw, update.StateRolledBack, false)
	tombstone := filepath.Join(dir, "rolled-back.json")
	expectedTombstone, err := os.ReadFile(tombstone)
	if err != nil {
		t.Fatal(err)
	}
	// An interrupted abandonment is completed only by the same explicit action.
	if err := os.Remove(tombstone); err != nil {
		t.Fatal(err)
	}
	raw, err = updateCLIRun(t, ctx, recoverArgs)
	if !errors.Is(err, update.ErrReplay) {
		t.Fatal("recovery crossed abandonment intent", err)
	}
	assertStageActionReport(t, raw, update.StateRollbackPending, false)
	raw, err = updateCLIRun(t, ctx, abandonArgs)
	if err != nil {
		t.Fatal(err)
	}
	assertStageActionReport(t, raw, update.StateRolledBack, false)
	if got, err := os.ReadFile(tombstone); err != nil || !bytes.Equal(got, expectedTombstone) {
		t.Fatal("abandonment did not reproduce exact tombstone", err)
	}
	if got, err := os.ReadFile(staged); err != nil || !bytes.Equal(got, f.payload) {
		t.Fatal("stage action deleted or rewrote signed payload", err)
	}
	writeUpdateCLIFixture(t, f.pkg, f.payload)
	if raw, err = updateCLIRun(t, ctx, f.stageArgs()); !errors.Is(err, update.ErrReplay) || len(raw) != 0 {
		t.Fatal("abandonment did not fence replay", err)
	}
}

func TestCLIUpdateStageActionRefusesCorruptOrActivationEvidence(t *testing.T) {
	f := makeUpdateCLIFixture(t)
	ctx := context.Background()
	if _, err := updateCLIRun(t, ctx, f.stageArgs()); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(f.workspace, "txn-"+f.plan.ID)
	receipt := filepath.Join(dir, "staged.json")
	staged := filepath.Join(dir, f.plan.Manifest.File)
	original, err := os.ReadFile(receipt)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(receipt); err != nil {
		t.Fatal(err)
	}
	bad := bytes.Repeat([]byte("x"), len(f.payload))
	writeUpdateCLIFixture(t, staged, bad)
	for _, args := range [][]string{f.stageActionArgs(false), f.stageActionArgs(true)} {
		raw, err := updateCLIRun(t, ctx, args)
		if !errors.Is(err, update.ErrReview) {
			t.Fatal("corrupt stage accepted", err)
		}
		assertStageActionReport(t, raw, update.StateNeedsReview, false)
	}
	if got, err := os.ReadFile(staged); err != nil || !bytes.Equal(got, bad) {
		t.Fatal("corrupt evidence was overwritten", err)
	}
	if _, err := os.Stat(receipt); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("corrupt stage was repaired", err)
	}
	writeUpdateCLIFixture(t, staged, f.payload)
	writeUpdateCLIFixture(t, receipt, original)
	activation := filepath.Join(dir, "activation")
	if err := os.Mkdir(activation, 0700); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{f.stageActionArgs(false), f.stageActionArgs(true)} {
		raw, err := updateCLIRun(t, ctx, args)
		if !errors.Is(err, update.ErrReview) {
			t.Fatal("activation evidence bypassed", err)
		}
		assertStageActionReport(t, raw, update.StateStaged, true)
		assertUpdateCLIEmpty(t, activation)
		if _, err := os.Stat(filepath.Join(dir, "rollback-intent.json")); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("activation evidence was abandoned", err)
		}
	}
}

func TestCLIUpdateActivationInspectionNoAdapter(t *testing.T) {
	f := makeUpdateCLIFixture(t)
	ctx := context.Background()
	if _, err := updateCLIRun(t, ctx, f.stageArgs()); err != nil {
		t.Fatal(err)
	}
	p := update.ActivationPlan{Stage: f.plan, StagingRoot: f.workspace,
		InstallRoot: filepath.Join(f.home, "install-fixture"), DataRoot: filepath.Join(f.home, "data-fixture"), BackupRoot: filepath.Join(f.home, "backup-fixture"),
		Old:  update.ActivationIdentity{Version: f.plan.CurrentVersion, BinarySHA256: strings.Repeat("a", 64), DataSHA256: strings.Repeat("b", 64), DataID: "fixture", Schema: 1},
		Next: update.ActivationIdentity{Version: f.plan.Manifest.Version, BinarySHA256: strings.Repeat("c", 64), DataSHA256: strings.Repeat("d", 64), DataID: "fixture", Schema: 2},
	}
	for _, dir := range []string{p.InstallRoot, p.DataRoot, p.BackupRoot} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	p, err := update.BindActivation(p)
	if err != nil {
		t.Fatal(err)
	}
	planBytes, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	planBytes = append(planBytes, '\n')
	path := filepath.Join(f.home, "activation-plan.json")
	writeUpdateCLIFixture(t, path, planBytes)
	args := []string{"inspect-update-activation", "--expected-activation-plan", path, "--plan-sha256", updateCLIHash(planBytes), "--public-key", f.key}
	slotArgs := append([]string{"inspect-update-slot"}, args[1:]...)
	if b, e := updateCLIRun(t, ctx, slotArgs); !errors.Is(e, update.ErrReview) || len(b) != 0 {
		t.Fatal("absent receipt verified", e, string(b))
	}
	raw, err := updateCLIRun(t, ctx, args)
	var report struct {
		update.ActivationResult
		EvidenceOnly          bool `json:"evidence_only"`
		CurrentHealthVerified bool `json:"current_health_verified"`
	}
	if err != nil || json.Unmarshal(raw, &report) != nil || report.State != update.ActivationAbsent || !report.EvidenceOnly || report.CurrentHealthVerified {
		t.Fatal("unexpected activation inspection", err, string(raw))
	}
	journal := filepath.Join(f.workspace, "txn-"+f.plan.ID, "activation")
	if _, err := os.Stat(journal); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("read-only inspection created activation evidence", err)
	}
	// An incomplete activation journal must not become a healthy receipt.
	if err := os.Mkdir(journal, 0700); err != nil {
		t.Fatal(err)
	}
	raw, err = updateCLIRun(t, ctx, f.inspectArgs())
	if err != nil {
		t.Fatal(err)
	}
	assertUpdateCLIState(t, raw, update.StateStaged, true)
	raw, err = updateCLIRun(t, ctx, args)
	if !errors.Is(err, update.ErrReview) || json.Unmarshal(raw, &report) != nil || report.State != update.ActivationReview || !report.EvidenceOnly || report.CurrentHealthVerified {
		t.Fatal("incomplete activation journal accepted", err, string(raw))
	}
	assertUpdateCLIEmpty(t, journal)
	// Model only an exact, durable intent in the temporary fixture. There is
	// no runtime adapter and no effect; pending must not be a success exit.
	intent := filepath.Join(journal, "intent.json")
	writeUpdateCLIFixture(t, intent, planBytes[:len(planBytes)-1])
	raw, err = updateCLIRun(t, ctx, args)
	if !errors.Is(err, update.ErrReview) || json.Unmarshal(raw, &report) != nil || report.State != update.ActivationPending || !report.EvidenceOnly || report.CurrentHealthVerified {
		t.Fatal("pending activation did not require review", err, string(raw))
	}
	if b, e := updateCLIRun(t, ctx, slotArgs); !errors.Is(e, update.ErrReview) || len(b) != 0 {
		t.Fatal("pending receipt verified", e, string(b))
	}
	entries, err := os.ReadDir(journal)
	if err != nil || len(entries) != 1 || entries[0].Name() != "intent.json" {
		t.Fatal("inspection changed pending journal", entries, err)
	}
	for _, dir := range []string{p.InstallRoot, p.DataRoot, p.BackupRoot} {
		assertUpdateCLIEmpty(t, dir)
	}
}

func TestCLIUpdateHelpOnlyExposesSupportedCommands(t *testing.T) {
	for _, args := range [][]string{{"help"}, {"plan-update", "--help"}, {"stage-update", "--help"}, {"inspect-update", "--help"}, {"inspect-update-activation", "--help"}, {"recover-update-stage", "--help"}, {"abandon-update-stage", "--help"}} {
		raw, err := updateCLIRun(t, context.Background(), args)
		if err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"verify-update", "plan-update", "stage-update", "inspect-update", "inspect-update-activation", "recover-update-stage", "abandon-update-stage"} {
			if !strings.Contains(string(raw), "vod-maintenance "+name+" ") {
				t.Fatal("missing supported command", name)
			}
		}
		for _, name := range []string{"activate-update", "rollback-update", "recover-update", "install-update"} {
			if strings.Contains(string(raw), "vod-maintenance "+name+" ") {
				t.Fatal("unsupported lifecycle command exposed in help", name)
			}
		}
	}
}
