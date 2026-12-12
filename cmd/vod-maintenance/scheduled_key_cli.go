package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"

	"github.com/whiteexcellent/vod-automation/internal/backup"
	"github.com/whiteexcellent/vod-automation/internal/backupkey"
	"github.com/whiteexcellent/vod-automation/internal/backupschedule"
)

type scheduledKeyReport struct {
	NativeProviderSupported bool   `json:"native_provider_supported"`
	ProtectedPathValidated  bool   `json:"protected_path_validated"`
	Available               bool   `json:"available"`
	Backend                 string `json:"backend"`
	InstallationAuthority   string `json:"installation_authority"`
	InstalledScheduler      bool   `json:"installed_scheduler_enabled"`
}

func protectedKeyReport() scheduledKeyReport {
	backend := backupkey.Backend()
	r := scheduledKeyReport{NativeProviderSupported: backend != "unsupported", Backend: backend,
		InstallationAuthority: "independent_operator_supplied"}
	return r
}

// Only the public commitment is emitted; raw key material stays in the
// trusted pipe and transient buffer. No path or journal is created.
func runScheduledKeyReference(ctx context.Context, args []string, in io.Reader, out io.Writer) error {
	if ctx == nil {
		return backup.ErrPath
	}
	fs := flag.NewFlagSet("backup-schedule-key-reference", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	installation := fs.String("installation-id", "", "independently authorized installation identifier")
	data := fs.String("data-id", "", "independently authorized database identity")
	keyStdin := fs.Bool("key-stdin", false, "trusted binary pipe")
	recoverable := fs.Bool("confirm-recoverable-key", false, "confirm independently retained high-entropy recovery key")
	fs.VisitAll(func(f *flag.Flag) { f.Value = &onceEncryptedFlag{Value: f.Value} })
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			scheduledUsage(out)
			return nil
		}
		return errScheduledArgs
	}
	var key [32]byte
	defer clear(key[:])
	// Validate identity grammar before accepting the pipe. The dummy
	// commitment is discarded and never used as authority.
	if _, err := backupkey.Reference(*installation, *data, key[:]); err != nil ||
		fs.NArg() != 0 || !*keyStdin || !*recoverable {
		return errScheduledArgs
	}
	if err := readCLIKey(ctx, in, &key); err != nil {
		return err
	}
	ref, err := backupkey.Reference(*installation, *data, key[:])
	clear(key[:])
	if err != nil {
		return err
	}
	return json.NewEncoder(out).Encode(struct {
		KeyRef string `json:"key_ref"`
	}{ref})
}

func runScheduledKeyAction(ctx context.Context, cmd string, j *backupschedule.Journal, expected uint64, a backup.ScheduledAuthority, binding backupkey.Binding, in io.Reader, out *json.Encoder) error {
	report := protectedKeyReport()
	err := backup.WithScheduledKeyAuthority(ctx, j, expected, a, func(ctx context.Context) error {
		if cmd == "backup-schedule-key-provision" {
			if !report.NativeProviderSupported {
				return backupkey.ErrUnsupported
			}
			var key [32]byte
			defer clear(key[:])
			if err := readCLIKey(ctx, in, &key); err != nil {
				return err
			}
			if err := backupkey.Provision(ctx, binding, key[:]); err != nil {
				return err
			}
			report.Available = true
			report.ProtectedPathValidated = true
			return nil
		}
		if !report.NativeProviderSupported {
			return nil
		}
		key, err := backupkey.Load(ctx, binding)
		defer clear(key)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil && !errors.Is(err, backupkey.ErrUnavailable) {
			return err
		}
		report.Available = err == nil
		report.ProtectedPathValidated = report.Available
		return nil
	})
	if err != nil {
		return err
	}
	return out.Encode(report)
}
