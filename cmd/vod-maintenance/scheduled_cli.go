package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"path/filepath"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/backup"
	"github.com/whiteexcellent/vod-automation/internal/backupkey"
	"github.com/whiteexcellent/vod-automation/internal/backupschedule"
)

var errScheduledArgs = errors.New("invalid scheduled backup arguments; use the command help")

func scheduledUsage(w io.Writer) {
	fmt.Fprintln(w, "  vod-maintenance backup-schedule-init AUTHORITY --enabled=true|false --interval DURATION --next-due-utc RFC3339 --max-verified N --confirm")
	fmt.Fprintln(w, "  vod-maintenance backup-schedule-status AUTHORITY")
	fmt.Fprintln(w, "  vod-maintenance backup-schedule-configure AUTHORITY --expected-sequence N --enabled=true|false --interval DURATION --next-due-utc RFC3339 --max-verified N --confirm")
	fmt.Fprintln(w, "  vod-maintenance backup-schedule-run AUTHORITY --expected-sequence N --key-stdin --confirm")
	fmt.Fprintln(w, "  vod-maintenance backup-schedule-watch AUTHORITY --expected-sequence N --max-runtime DURATION --max-runs N --key-stdin --retain-key-in-memory --confirm")
	fmt.Fprintln(w, "  vod-maintenance backup-schedule-reconcile AUTHORITY --expected-sequence N --key-stdin --confirm")
	fmt.Fprintln(w, "  vod-maintenance backup-schedule-abandon AUTHORITY --expected-sequence N --occurrence-id ID --reason CODE --confirm")
	fmt.Fprintln(w, "  vod-maintenance backup-schedule-retention AUTHORITY --expected-sequence N")
	fmt.Fprintln(w, "  vod-maintenance backup-schedule-key-reference --installation-id ID --data-id ID --key-stdin --confirm-recoverable-key")
	fmt.Fprintln(w, "  vod-maintenance backup-schedule-key-provision AUTHORITY --expected-sequence N --protected-key-dir NEW_PATH --key-stdin --confirm-recoverable-key --confirm")
	fmt.Fprintln(w, "  vod-maintenance backup-schedule-key-status AUTHORITY --expected-sequence N --protected-key-dir PATH")
	fmt.Fprintln(w, "  AUTHORITY: --journal-dir PATH --installation-id ID --data-id ID --revision N --data-dir PATH --destination-dir PATH --mode full|catalog --key-ref REF")
	fmt.Fprintln(w, "Use independently approved local authority, not values copied from an untrusted journal. These manual commands are offline. Init requires revision 1; configure increments revision. Installed tick requires a separate explicit binding; no OS scheduler activation or retention deletion starts.")
	fmt.Fprintln(w, "Run/reconcile/watch accept either a trusted binary stdin pipe with exactly 32 recoverable random raw key bytes and EOF, or explicit --protected-key-dir PATH (native same-account protection, committed bk1- key reference). Never combine these. No key arguments, environment keys or plaintext fallback.")
	fmt.Fprintln(w, "Watch is foreground only (at most 1 hour and 8 verified runs). Pipe watch requires --retain-key-in-memory; protected watch loads and clears a fresh key per due run. It stops on any failure or authority change. No automatic retry or reconciliation. Core must remain stopped for each due run.")
	fmt.Fprintln(w, "Protected key provisioning requires an independently retained recovery copy and a new dedicated directory outside source, destination and journal. The committed reference is public; use only high-entropy random keys. No automatic key creation, replacement, OS scheduler activation or unprotected provider fallback.")
}

type scheduledRetentionReport struct {
	AdvisoryOnly bool                             `json:"advisory_only"`
	Reverified   bool                             `json:"archives_reauthenticated"`
	Candidates   []backupschedule.VerifiedArchive `json:"historically_verified_candidates"`
}

func runScheduledCLI(ctx context.Context, cmd string, args []string, in io.Reader, out io.Writer) error {
	return runScheduledCLIWithClock(ctx, cmd, args, in, out, time.Now)
}

// clock is injected only for deterministic offline tests; callers of the
// command cannot override actual time or bypass the journal's UTC cursor.
func runScheduledCLIWithClock(ctx context.Context, cmd string, args []string, in io.Reader, out io.Writer, clock func() time.Time) error {
	if ctx == nil || clock == nil {
		return backup.ErrPath
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	// Do not echo malformed values (e.g. a key accidentally pasted in a flag).
	fs.SetOutput(io.Discard)
	var a backup.ScheduledAuthority
	var mode string
	journal := fs.String("journal-dir", "", "exact private installation-bound schedule journal directory")
	fs.StringVar(&a.InstallationID, "installation-id", "", "independently authorized installation identifier")
	fs.StringVar(&a.DataID, "data-id", "", "independently authorized source database identity")
	fs.Uint64Var(&a.Revision, "revision", 0, "exact independently authorized schedule revision")
	fs.StringVar(&a.SourceDir, "data-dir", "", "independently authorized source directory")
	fs.StringVar(&a.DestinationDir, "destination-dir", "", "independently authorized destination directory")
	fs.StringVar(&mode, "mode", "", "full or catalog encrypted backup")
	fs.StringVar(&a.KeyRef, "key-ref", "", "opaque independently authorized key reference, not key bytes")
	var expected uint64
	var confirm, keyStdin, enabled bool
	var retainKey bool
	var protectedDir string
	var recoverable bool
	var watchOpts backup.ScheduledWatchOptions
	var interval time.Duration
	var dueRaw, occurrence, reason string
	var maxVerified int
	switch cmd {
	case "backup-schedule-init", "backup-schedule-configure":
		fs.BoolVar(&enabled, "enabled", false, "explicitly enable or disable one-shot due admission")
		fs.DurationVar(&interval, "interval", 0, "whole-second recurrence")
		fs.StringVar(&dueRaw, "next-due-utc", "", "UTC whole-second RFC3339 due instant")
		fs.IntVar(&maxVerified, "max-verified", 0, "advisory verified recovery-point count")
	case "backup-schedule-run", "backup-schedule-reconcile":
		fs.BoolVar(&keyStdin, "key-stdin", false, "trusted binary pipe containing exactly 32 raw key bytes and EOF")
		fs.StringVar(&protectedDir, "protected-key-dir", "", "explicit independent protected backup key directory")
	case "backup-schedule-watch":
		fs.BoolVar(&keyStdin, "key-stdin", false, "trusted binary pipe containing exactly 32 raw key bytes and EOF")
		fs.StringVar(&protectedDir, "protected-key-dir", "", "explicit independent protected backup key directory")
		fs.BoolVar(&retainKey, "retain-key-in-memory", false, "authorize retaining one key in process memory for this bounded invocation")
		fs.DurationVar(&watchOpts.MaxRuntime, "max-runtime", 0, "explicit foreground runtime limit, at most one hour")
		fs.IntVar(&watchOpts.MaxRuns, "max-runs", 0, "explicit verified run limit, at most eight")
	case "backup-schedule-key-provision":
		fs.StringVar(&protectedDir, "protected-key-dir", "", "new independent protected backup key directory")
		fs.BoolVar(&keyStdin, "key-stdin", false, "trusted binary pipe containing exactly 32 raw key bytes and EOF")
		fs.BoolVar(&recoverable, "confirm-recoverable-key", false, "confirm independently retained high-entropy recovery key")
	case "backup-schedule-key-status":
		fs.StringVar(&protectedDir, "protected-key-dir", "", "exact independent protected backup key directory")
	case "backup-schedule-abandon":
		fs.StringVar(&occurrence, "occurrence-id", "", "exact reviewed occurrence ID")
		fs.StringVar(&reason, "reason", "", "exact persisted review reason")
	case "backup-schedule-status", "backup-schedule-retention":
	default:
		return errScheduledArgs
	}
	if cmd != "backup-schedule-init" && cmd != "backup-schedule-status" {
		fs.Uint64Var(&expected, "expected-sequence", 0, "exact previous journal sequence")
	}
	mutation := cmd != "backup-schedule-status" && cmd != "backup-schedule-retention" && cmd != "backup-schedule-key-status"
	if mutation {
		fs.BoolVar(&confirm, "confirm", false, "explicitly authorize this offline journal operation")
	}
	fs.VisitAll(func(f *flag.Flag) { f.Value = &onceEncryptedFlag{Value: f.Value} })
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			scheduledUsage(out)
			return nil
		}
		return errScheduledArgs
	}
	a.Mode = backupschedule.Mode(mode)
	// Reuse the schedule grammar even for commands that do not set policy.
	// Actual configuration is always compared under the native journal lock.
	cfg := backupschedule.Config{Enabled: true, InstallationID: a.InstallationID, DataID: a.DataID,
		Revision: a.Revision, Mode: a.Mode, SourceDir: a.SourceDir, DestinationDir: a.DestinationDir,
		KeyRef: a.KeyRef, Interval: time.Minute, NextDueUTC: time.Unix(0, 0).UTC(), MaxVerified: 1}
	protected := protectedDir != ""
	keyOperation := cmd == "backup-schedule-key-provision" || cmd == "backup-schedule-key-status"
	backupOperation := cmd == "backup-schedule-run" || cmd == "backup-schedule-reconcile" || cmd == "backup-schedule-watch"
	binding := backupkey.Binding{InstallationID: a.InstallationID, DataID: a.DataID, KeyRef: a.KeyRef,
		Directory: protectedDir, Journal: *journal, Source: a.SourceDir, Destination: a.DestinationDir, Mode: a.Mode}
	if fs.NArg() != 0 || !filepath.IsAbs(*journal) || filepath.Clean(*journal) != *journal ||
		cfg.Validate() != nil || mutation && !confirm ||
		backupkey.IsCommittedReference(a.KeyRef) && !backupkey.ValidCommittedReference(a.KeyRef) ||
		cmd != "backup-schedule-init" && cmd != "backup-schedule-status" && (expected == 0 || expected > backupschedule.MaxJournalRecords) ||
		backupOperation && keyStdin == protected ||
		cmd == "backup-schedule-watch" && (retainKey != keyStdin || watchOpts.Validate() != nil) ||
		keyOperation && !protected ||
		cmd == "backup-schedule-key-provision" && (!keyStdin || !recoverable) ||
		protected && binding.Validate() != nil ||
		cmd == "backup-schedule-abandon" && (occurrence == "" || !validScheduledReviewReason(backupschedule.ReviewReason(reason))) {
		return errScheduledArgs
	}
	if protected && backupOperation && !backupkey.Supported() {
		return backupkey.ErrUnsupported
	}
	if cmd == "backup-schedule-init" || cmd == "backup-schedule-configure" {
		var enabledSpecified bool
		fs.Visit(func(f *flag.Flag) { enabledSpecified = enabledSpecified || f.Name == "enabled" })
		due, err := time.Parse(time.RFC3339, dueRaw)
		if !enabledSpecified || err != nil || due.UTC().Format(time.RFC3339) != dueRaw ||
			cmd == "backup-schedule-init" && a.Revision != 1 {
			return errScheduledArgs
		}
		cfg.Interval, cfg.NextDueUTC, cfg.MaxVerified = interval, due.UTC(), maxVerified
		if cfg.Validate() != nil {
			return errScheduledArgs
		}
		cfg.Enabled = enabled
	}
	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")
	if cmd == "backup-schedule-init" {
		j, err := backupschedule.CreateJournal(ctx, *journal, cfg, clock())
		if err != nil {
			return err
		}
		state, err := backup.InspectScheduled(ctx, j, a)
		if err != nil {
			return err
		}
		return enc.Encode(state)
	}
	j, err := backupschedule.OpenJournal(ctx, *journal, a.InstallationID)
	if err != nil {
		return err
	}
	switch cmd {
	case "backup-schedule-key-provision", "backup-schedule-key-status":
		return runScheduledKeyAction(ctx, cmd, j, expected, a, binding, in, enc)
	case "backup-schedule-status":
		state, err := backup.InspectScheduled(ctx, j, a)
		if err != nil {
			return err
		}
		return enc.Encode(state)
	case "backup-schedule-configure":
		state, err := backup.ConfigureScheduled(ctx, j, expected, a, enabled, interval, cfg.NextDueUTC, maxVerified, clock())
		if err != nil {
			return err
		}
		return enc.Encode(state)
	case "backup-schedule-abandon":
		if err := backup.AcknowledgeScheduledReview(ctx, j, expected, a, occurrence, backupschedule.ReviewReason(reason), clock); err != nil {
			return err
		}
		return enc.Encode(struct{ AbandonedOccurrence string }{occurrence})
	case "backup-schedule-retention":
		candidates, err := backup.ScheduledRetentionAdvice(ctx, j, expected, a)
		if err != nil {
			return err
		}
		if candidates == nil {
			candidates = []backupschedule.VerifiedArchive{}
		}
		return enc.Encode(scheduledRetentionReport{AdvisoryOnly: true, Candidates: candidates})
	}

	// Resolve lazily, only after the adapter has validated the exact authority,
	// sequence, path and due/source fences. Never read key bytes from args,
	// config or environment; the same private binary pipe contract as the
	// encrypted maintenance CLI applies. Clear the caller-owned key afterward.
	var key [32]byte
	defer clear(key[:])
	used := false
	watch := cmd == "backup-schedule-watch"
	resolve := func(ctx context.Context, ref string) ([]byte, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if ref != a.KeyRef {
			return nil, backup.ErrScheduledKeyUnavailable
		}
		if protected {
			clear(key[:])
			loaded, err := backupkey.Load(ctx, binding)
			defer clear(loaded)
			if err != nil {
				return nil, err
			}
			copy(key[:], loaded)
			return key[:], nil
		}
		if used {
			if watch {
				return key[:], nil
			}
			return nil, backup.ErrScheduledKeyUnavailable
		}
		if err := readCLIKey(ctx, in, &key); err != nil {
			return nil, err
		}
		used = true
		return key[:], nil
	}
	if watch {
		var result backup.ScheduledWatchResult
		var err error
		if protected {
			result, err = backup.WatchScheduledWithKeyRelease(ctx, j, expected, a, resolve, func() { clear(key[:]) }, clock, watchOpts)
		} else {
			result, err = backup.WatchScheduled(ctx, j, expected, a, resolve, clock, watchOpts)
		}
		// Do not retain the key while a slow or blocked stdout consumer
		// handles the final report.
		clear(key[:])
		if err != nil {
			return errors.Join(errors.New("scheduled watch stopped; inspect exact journal status before any new invocation"), err)
		}
		return enc.Encode(result)
	}
	var manifest backup.Manifest
	if cmd == "backup-schedule-run" {
		manifest, err = backup.RunScheduled(ctx, j, expected, a, resolve, clock)
	} else {
		manifest, err = backup.ReconcileScheduled(ctx, j, expected, a, resolve, clock)
	}
	clear(key[:])
	if err != nil {
		return err
	}
	return enc.Encode(manifest)
}

func validScheduledReviewReason(reason backupschedule.ReviewReason) bool {
	switch reason {
	case backupschedule.MissingReceipt, backupschedule.MissingArchive, backupschedule.VerificationFailed,
		backupschedule.ProofMismatch, backupschedule.KeyUnavailable:
		return true
	default:
		return false
	}
}
