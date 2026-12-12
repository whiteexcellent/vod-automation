package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"runtime"
	"strings"

	"github.com/whiteexcellent/vod-automation/internal/update"
)

func updateUsage(w io.Writer) {
	fmt.Fprintln(w, "  vod-maintenance verify-update --manifest FILE --signature FILE --public-key FILE --package FILE")
	fmt.Fprintln(w, "  vod-maintenance plan-update --manifest FILE --signature FILE --public-key FILE --package FILE --current-version VERSION")
	fmt.Fprintln(w, "  vod-maintenance stage-update --manifest FILE --signature FILE --public-key FILE --package FILE --current-version VERSION --expected-plan FILE --plan-sha256 SHA256 --staging-root PATH --confirm-stage stage:PLAN_ID")
	fmt.Fprintln(w, "  vod-maintenance inspect-update --expected-plan FILE --plan-sha256 SHA256 --staging-root PATH --public-key FILE")
	fmt.Fprintln(w, "  vod-maintenance recover-update-stage --expected-plan FILE --plan-sha256 SHA256 --staging-root PATH --public-key FILE --confirm-recover recover:PLAN_ID")
	fmt.Fprintln(w, "  vod-maintenance abandon-update-stage --expected-plan FILE --plan-sha256 SHA256 --staging-root PATH --public-key FILE --confirm-abandon abandon:PLAN_ID")
	fmt.Fprintln(w, "  vod-maintenance inspect-update-activation --expected-activation-plan FILE --plan-sha256 SHA256 --public-key FILE")
	fmt.Fprintln(w, "  vod-maintenance inspect-update-slot --expected-activation-plan FILE --plan-sha256 SHA256 --public-key FILE")
	fmt.Fprintln(w, "Offline updates require separately trusted key, installed version and reviewed plan; stage only copies signed bytes into an existing private update-staging directory. Recover only completes a missing receipt for an already verified complete copy. Abandon records a permanent staging tombstone (rolled_back) and retains all bytes. Neither changes installed software or data. Inspection reports evidence, not current runtime health. No install, activation or installed rollback command is available.")
}

// Retain the old verification command's flags, manifest output and compiled
// version comparison. It is deliberately not an installed-version discovery.
func runLegacyUpdateVerify(ctx context.Context, args []string, out, stderr io.Writer) error {
	fs := flag.NewFlagSet("verify-update", flag.ContinueOnError)
	fs.SetOutput(stderr)
	manifest := fs.String("manifest", "", "signed manifest JSON (absolute path)")
	signature := fs.String("signature", "", "64-byte raw Ed25519 signature")
	key := fs.String("public-key", "", "trusted 32-byte raw Ed25519 public key")
	pkg := fs.String("package", "", "offline package")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return errors.New("unexpected arguments")
	}
	m, err := update.Verify(ctx, *manifest, *signature, *key, *pkg, update.CurrentVersion, runtime.GOOS, runtime.GOARCH)
	if err != nil {
		return err
	}
	return json.NewEncoder(out).Encode(m)
}

// New commands accept exactly one explicit value for each required option.
// No defaults, duplicate flags, positionals, automatic discovery or generic
// confirmation flag. Do not echo untrusted option values in diagnostics.
func parseUpdateArgs(args []string, required ...string) (map[string]string, error) {
	if len(args) < len(required) || len(args) > 2*len(required) {
		return nil, update.ErrInvalid
	}
	allowed := make(map[string]bool, len(required))
	for _, name := range required {
		allowed[name] = true
	}
	values := make(map[string]string, len(required))
	for i := 0; i < len(args); i++ {
		arg, ok := strings.CutPrefix(args[i], "--")
		if !ok {
			return nil, update.ErrInvalid
		}
		name, value, inline := strings.Cut(arg, "=")
		if !allowed[name] || values[name] != "" {
			return nil, update.ErrInvalid
		}
		if !inline {
			i++
			if i == len(args) {
				return nil, update.ErrInvalid
			}
			value = args[i]
		}
		if value == "" || len(value) > 32768 || strings.HasPrefix(value, "--") || strings.ContainsAny(value, "\x00\r\n") {
			return nil, update.ErrInvalid
		}
		values[name] = value
	}
	if len(values) != len(required) {
		return nil, update.ErrInvalid
	}
	return values, nil
}

func updateInput(values map[string]string) update.OfflineInput {
	return update.OfflineInput{
		ManifestFile:   values["manifest"],
		SignatureFile:  values["signature"],
		TrustedKeyFile: values["public-key"],
		PackageFile:    values["package"],
		CurrentVersion: values["current-version"],
	}
}

func writeUpdateTransaction(out io.Writer, tx update.Transaction, err error) error {
	if tx.State == "" {
		if err == nil {
			return update.ErrReview
		}
		return err
	}
	if err == nil && (tx.State == update.StateNeedsReview || tx.State == update.StateRollbackPending) {
		err = update.ErrReview
	}
	return errors.Join(err, json.NewEncoder(out).Encode(tx))
}

// Keep the existing transaction schema for inspection, and explicitly identify
// the scope of these new journal-only mutations. A rolled_back stage is not
// proof that an installed application or its data was restored.
func writeUpdateStageAction(out io.Writer, tx update.Transaction, want update.OfflineState, err error) error {
	if tx.State == "" {
		if err == nil {
			return update.ErrReview
		}
		return err
	}
	if err == nil && (tx.State != want || tx.ActivationEvidencePresent) {
		err = update.ErrReview
	}
	return errors.Join(err, json.NewEncoder(out).Encode(struct {
		update.Transaction
		Scope                  string `json:"scope"`
		InstalledStateVerified bool   `json:"installed_state_verified"`
		InstalledChanges       bool   `json:"installed_changes_performed"`
	}{Transaction: tx, Scope: "staging_only"}))
}

func runUpdate(ctx context.Context, cmd string, args []string, out, stderr io.Writer) error {
	if len(args) == 1 && (args[0] == "--help" || args[0] == "-h") {
		updateUsage(out)
		return nil
	}
	if ctx == nil {
		return update.ErrInvalid
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if cmd == "verify-update" {
		return runLegacyUpdateVerify(ctx, args, out, stderr)
	}
	candidate := []string{"manifest", "signature", "public-key", "package", "current-version"}
	review := []string{"expected-plan", "plan-sha256", "staging-root"}
	var required []string
	switch cmd {
	case "plan-update":
		required = candidate
	case "stage-update":
		required = append(append(candidate, review...), "confirm-stage")
	case "inspect-update":
		required = append(review, "public-key")
	case "recover-update-stage":
		required = append(review, "public-key", "confirm-recover")
	case "abandon-update-stage":
		required = append(review, "public-key", "confirm-abandon")
	case "inspect-update-activation", "inspect-update-slot":
		required = []string{"expected-activation-plan", "plan-sha256", "public-key"}
	default:
		return update.ErrInvalid
	}
	v, err := parseUpdateArgs(args, required...)
	if err != nil {
		return err
	}
	if cmd == "plan-update" {
		p, err := update.PlanOffline(ctx, updateInput(v))
		if err != nil {
			return err
		}
		return json.NewEncoder(out).Encode(p)
	}
	if cmd == "inspect-update-activation" || cmd == "inspect-update-slot" {
		p, err := update.ReadReviewedActivationPlan(ctx, v["expected-activation-plan"], v["plan-sha256"])
		if err != nil {
			return err
		}
		for _, root := range []string{p.StagingRoot, p.InstallRoot, p.DataRoot, p.BackupRoot} {
			if err := update.RequireExternalUpdateFiles(root, v["expected-activation-plan"], v["public-key"]); err != nil {
				return err
			}
		}
		if cmd == "inspect-update-slot" {
			r, err := update.InspectReceiptSlot(ctx, p, v["public-key"])
			if err != nil {
				return err
			}
			return json.NewEncoder(out).Encode(struct {
				update.ActivationResult
				SelectedSlotVerified  bool `json:"selected_slot_verified"`
				CurrentHealthVerified bool `json:"current_health_verified"`
				EvidenceOnly          bool `json:"evidence_only"`
			}{ActivationResult: r, SelectedSlotVerified: true, EvidenceOnly: true})
		}
		r, err := update.InspectActivation(ctx, p, v["public-key"])
		if r.State == "" {
			return errors.Join(update.ErrReview, err)
		}
		if err == nil && (r.State == update.ActivationPending || r.State == update.ActivationRollbackPending || r.State == update.ActivationReview) {
			err = update.ErrReview
		}
		// The receipt is historical; this command invokes no runtime adapter.
		return errors.Join(err, json.NewEncoder(out).Encode(struct {
			update.ActivationResult
			EvidenceOnly          bool `json:"evidence_only"`
			CurrentHealthVerified bool `json:"current_health_verified"`
		}{ActivationResult: r, EvidenceOnly: true}))
	}
	root := v["staging-root"]
	paths := []string{v["expected-plan"], v["public-key"]}
	if cmd == "stage-update" {
		paths = append(paths, v["manifest"], v["signature"], v["package"])
	}
	if err := update.RequireExternalUpdateFiles(root, paths...); err != nil {
		return err
	}
	p, err := update.ReadReviewedPlan(ctx, v["expected-plan"], v["plan-sha256"])
	if err != nil {
		return err
	}
	if cmd == "inspect-update" {
		tx, err := update.InspectOffline(ctx, root, p, v["public-key"])
		return writeUpdateTransaction(out, tx, err)
	}
	if cmd == "recover-update-stage" {
		if v["confirm-recover"] != "recover:"+p.ID {
			return update.ErrReview
		}
		tx, err := update.RecoverOffline(ctx, root, p, v["public-key"])
		return writeUpdateStageAction(out, tx, update.StateStaged, err)
	}
	if cmd == "abandon-update-stage" {
		if v["confirm-abandon"] != "abandon:"+p.ID {
			return update.ErrReview
		}
		tx, err := update.RollbackOffline(ctx, root, p, v["public-key"])
		return writeUpdateStageAction(out, tx, update.StateRolledBack, err)
	}
	if v["confirm-stage"] != "stage:"+p.ID || v["current-version"] != p.CurrentVersion {
		return update.ErrReview
	}
	tx, err := update.StageOffline(ctx, updateInput(v), p, root)
	return writeUpdateTransaction(out, tx, err)
}
