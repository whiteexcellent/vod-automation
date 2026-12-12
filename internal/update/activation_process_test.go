package update

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

type interruptedApply struct{ *activationFixtureOps }

func (f interruptedApply) Apply(_ context.Context, p ActivationPlan, r io.Reader) error {
	if _, err := io.Copy(io.Discard, r); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(p.InstallRoot, "core.bin"), fixtureNewBin, 0600); err != nil {
		return err
	}
	os.Exit(31)
	return nil
}
func TestSyntheticActivationProcessExit(t *testing.T) {
	const env = "VOD_UPDATE_CHILD_DESCRIPTOR"
	type descriptor struct {
		Plan ActivationPlan
		Key  string
	}
	if file := os.Getenv(env); file != "" {
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		var d descriptor
		if json.Unmarshal(data, &d) != nil {
			t.Fatal("descriptor")
		}
		_, err = ActivateOffline(t.Context(), d.Plan, d.Key, "activate:"+d.Plan.ID, interruptedApply{&activationFixtureOps{running: true, calls: map[string]int{}}})
		t.Fatalf("child did not interrupt: %v", err)
	}
	p, key, ops := activationFixture(t)
	file := filepath.Join(t.TempDir(), "child.json")
	data, err := json.Marshal(descriptor{p, key})
	if err != nil {
		t.Fatal(err)
	}
	writeFixture(t, file, data)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), exe, "-test.run=^TestSyntheticActivationProcessExit$")
	cmd.Env = append(os.Environ(), env+"="+file)
	var exit *exec.ExitError
	if out, err := cmd.CombinedOutput(); !errors.As(err, &exit) || exit.ExitCode() != 31 {
		t.Fatalf("child: %v %s", err, out)
	}
	assertFile(t, filepath.Join(p.InstallRoot, "core.bin"), fixtureNewBin)
	assertFile(t, filepath.Join(p.DataRoot, "data.bin"), fixtureOldData)
	ops.running = false
	// A dead writer may leave the exclusive workspace lock. Preserve that
	// ambiguity; a fresh process must never claim the partial activation.
	result, err := InspectActivation(t.Context(), p, key)
	if err != nil {
		if result.State != ActivationReview {
			t.Fatal(result, err)
		}
		if _, retry := ActivateOffline(t.Context(), p, key, "activate:"+p.ID, ops); retry == nil {
			t.Fatal("replayed locked activation")
		}
		return
	}
	assertActivation(t, result, nil, ActivationPending)
	result, err = RollbackActivation(t.Context(), p, key, "rollback:"+p.ID, ops)
	assertActivation(t, result, err, ActivationRolledBack)
	assertActivationIdentity(t, p, ops, p.Old, true)
}
