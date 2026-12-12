package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/backup"
	"github.com/whiteexcellent/vod-automation/internal/backupschedule"
)

func installedBackupUsage(w io.Writer) {
	fmt.Fprintln(w, "  vod-maintenance backup-installed-arm TARGET --journal-dir PATH --destination-dir PATH --protected-key-dir PATH --data-id ID --revision N --mode full|catalog --key-ref REF --expected-sequence N --confirm")
	fmt.Fprintln(w, "  vod-maintenance backup-installed-status TARGET")
	fmt.Fprintln(w, "  vod-maintenance backup-installed-tick TARGET --confirm")
	fmt.Fprintln(w, "  TARGET: --binding-dir PATH --installation-id ID --data-dir PATH")
	fmt.Fprintln(w, "Arm requires existing enabled schedule, recoverable native protected key, stopped Core and a new private binding directory. The executable directory is pinned across restarts. Arm does not install or enable an OS task. Tick is one offline due check. Pending intent or key loss requires explicit review; no automatic replay, deletion or reconciliation.")
}

func runInstalledBackupCLI(ctx context.Context, cmd string, args []string, out io.Writer) error {
	exe, err := os.Executable()
	if err != nil {
		return backup.ErrPath
	}
	return runInstalledBackupCLIAt(ctx, cmd, args, out, filepath.Dir(exe), time.Now)
}

// The executable directory and clock are explicit only for isolated tests.
// A real launcher cannot override either through CLI options.
func runInstalledBackupCLIAt(ctx context.Context, cmd string, args []string, out io.Writer, installDir string, clock func() time.Time) error {
	if ctx == nil || clock == nil {
		return errScheduledArgs
	}
	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	target := backupschedule.InstalledTarget{InstallDir: installDir}
	fs.StringVar(&target.Directory, "binding-dir", "", "exact private installed binding directory")
	fs.StringVar(&target.InstallationID, "installation-id", "", "independently approved stable installation identifier")
	fs.StringVar(&target.DataDir, "data-dir", "", "exact application data directory")
	var a backup.ScheduledAuthority
	var journal, keyDir, mode string
	var expected uint64
	var confirm bool
	switch cmd {
	case "backup-installed-arm":
		fs.StringVar(&journal, "journal-dir", "", "exact existing schedule journal")
		fs.StringVar(&keyDir, "protected-key-dir", "", "exact existing native protected key directory")
		fs.StringVar(&a.DataID, "data-id", "", "exact existing source database identity")
		fs.StringVar(&a.DestinationDir, "destination-dir", "", "exact existing encrypted archive directory")
		fs.StringVar(&a.KeyRef, "key-ref", "", "committed public backup key reference")
		fs.StringVar(&mode, "mode", "", "full or catalog")
		fs.Uint64Var(&a.Revision, "revision", 0, "exact schedule policy revision")
		fs.Uint64Var(&expected, "expected-sequence", 0, "exact current schedule sequence")
		fs.BoolVar(&confirm, "confirm", false, "explicitly opt into this installed binding")
	case "backup-installed-tick":
		fs.BoolVar(&confirm, "confirm", false, "authorize one installed schedule tick")
	case "backup-installed-status":
	default:
		return errScheduledArgs
	}
	fs.VisitAll(func(f *flag.Flag) { f.Value = &onceEncryptedFlag{Value: f.Value} })
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			installedBackupUsage(out)
			return nil
		}
		return errScheduledArgs
	}
	if fs.NArg() != 0 || target.Validate() != nil || (cmd != "backup-installed-status" && !confirm) {
		return errScheduledArgs
	}
	enc := json.NewEncoder(out)
	switch cmd {
	case "backup-installed-arm":
		a.InstallationID, a.SourceDir, a.Mode = target.InstallationID, target.DataDir, backupschedule.Mode(mode)
		if expected == 0 || expected >= backupschedule.MaxJournalRecords-3 {
			return errScheduledArgs
		}
		if err := backup.ArmInstalledBackup(ctx, target, journal, keyDir, a, expected, clock); err != nil {
			return err
		}
		r, err := backup.InspectInstalledBackup(ctx, target)
		return errors.Join(err, enc.Encode(r))
	case "backup-installed-status":
		r, err := backup.InspectInstalledBackup(ctx, target)
		return errors.Join(err, enc.Encode(r))
	default:
		r, err := backup.TickInstalledBackup(ctx, target, clock)
		return errors.Join(err, enc.Encode(r))
	}
}
