// vod-maintenance is an explicitly offline command-line utility.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/whiteexcellent/vod-automation/internal/backup"
	"github.com/whiteexcellent/vod-automation/internal/core"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := runWithInput(ctx, os.Args[1:], os.Stdin, os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "Maintenance failed:", err)
		os.Exit(1)
	}
}

func usage(w io.Writer) {
	fmt.Fprintln(w, "Usage (Core must be stopped; paths must be absolute):")
	fmt.Fprintln(w, "  vod-maintenance backup  --data-dir PATH --archive NEW.zip [--metadata-only]")
	fmt.Fprintln(w, "  vod-maintenance verify  --archive BACKUP.zip")
	fmt.Fprintln(w, "  vod-maintenance restore --archive BACKUP.zip --data-dir NEW_DIRECTORY [--media-from DIRECTORY]")
	encryptedUsage(w)
	scheduledUsage(w)
	installedBackupUsage(w)
	adminEnrollmentUsage(w)
	fmt.Fprintln(w, "  vod-maintenance admin-check --data-dir PATH --data-id ID --auth-root PATH")
	updateUsage(w)
	fmt.Fprintln(w, "  vod-maintenance proxy-gc --data-dir PATH --data-id ID --asset-id ID --expected-sha256 SHA256 [--confirm]")
	fmt.Fprintln(w, "Proxy GC previews one exact unreferenced preview; --confirm rechecks all proofs while Core is stopped. Interrupted eviction requires manual review.")
	fmt.Fprintln(w, "Backups exclude account credentials, operational job payloads/results and unregistered media. Restored jobs require review; the queue is paused.")
}

func run(ctx context.Context, args []string, out, stderr io.Writer) error {
	return runWithInput(ctx, args, nil, out, stderr)
}

func runWithInput(ctx context.Context, args []string, in io.Reader, out, stderr io.Writer) error {
	if len(args) == 0 {
		usage(stderr)
		return errors.New("explicit maintenance command required")
	}
	if args[0] == "--help" || args[0] == "-h" || args[0] == "help" {
		usage(out)
		return nil
	}
	cmd := args[0]
	switch cmd {
	case "admin-check":
		return runAdminCheck(ctx, args[1:], out, openAdminOfflineInstallation)
	case "backup-encrypted", "verify-encrypted", "restore-encrypted":
		return runEncrypted(ctx, cmd, args[1:], in, out)
	case "backup-schedule-key-reference":
		return runScheduledKeyReference(ctx, args[1:], in, out)
	case "backup-installed-arm", "backup-installed-status", "backup-installed-tick":
		return runInstalledBackupCLI(ctx, cmd, args[1:], out)
	case "backup-schedule-init", "backup-schedule-status", "backup-schedule-configure", "backup-schedule-run", "backup-schedule-watch", "backup-schedule-reconcile", "backup-schedule-abandon", "backup-schedule-retention", "backup-schedule-key-provision", "backup-schedule-key-status":
		return runScheduledCLI(ctx, cmd, args[1:], in, out)
	case "admin-enroll", "admin-rotate":
		return runAdminEnrollment(ctx, cmd, args[1:], in, out)
	case "verify-update", "plan-update", "stage-update", "inspect-update", "inspect-update-activation", "inspect-update-slot", "recover-update-stage", "abandon-update-stage":
		return runUpdate(ctx, cmd, args[1:], out, stderr)
	}
	if cmd == "proxy-gc" {
		fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
		fs.SetOutput(stderr)
		data := fs.String("data-dir", "", "existing absolute application data directory")
		dataID := fs.String("data-id", "", "exact database identity")
		assetID := fs.String("asset-id", "", "exact proxy asset ID")
		digest := fs.String("expected-sha256", "", "exact expected proxy SHA256")
		confirm := fs.Bool("confirm", false, "explicitly evict the verified proxy")
		if err := fs.Parse(args[1:]); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				usage(out)
				return nil
			}
			return err
		}
		if fs.NArg() != 0 || *data == "" || *dataID == "" || *assetID == "" || *digest == "" {
			return errors.New("exact data directory, data ID, asset ID and digest are required")
		}
		report, err := core.OfflineProxyGC(ctx, core.ProxyGCRequest{DataDir: *data, DataID: *dataID, AssetID: *assetID, ExpectedSHA256: *digest, Confirm: *confirm})
		encoder := json.NewEncoder(out)
		encoder.SetIndent("", "  ")
		return errors.Join(err, encoder.Encode(report))
	}
	switch cmd {
	case "backup", "verify", "restore":
	default:
		usage(stderr)
		return errors.New("unknown maintenance command")
	}
	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	fs.SetOutput(stderr)
	archive := fs.String("archive", "", "explicit absolute archive path")
	var metadataOnly bool
	var mediaFrom string
	if cmd == "backup" {
		fs.BoolVar(&metadataOnly, "metadata-only", false, "include catalog, projects and chat; keep media on separate storage")
	}
	if cmd == "restore" {
		fs.StringVar(&mediaFrom, "media-from", "", "copy and verify external assets from this absolute media directory")
	}
	var data *string
	if cmd != "verify" {
		data = fs.String("data-dir", "", "explicit absolute application data directory")
	}
	if err := fs.Parse(args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			usage(out)
			return nil
		}
		return err
	}
	if *archive == "" || data != nil && *data == "" || fs.NArg() != 0 {
		usage(stderr)
		return errors.New("required explicit paths missing or unexpected arguments")
	}
	var manifest backup.Manifest
	var err error
	switch cmd {
	case "backup":
		if metadataOnly {
			manifest, err = backup.BackupCatalog(ctx, *data, *archive)
		} else {
			manifest, err = backup.Backup(ctx, *data, *archive)
		}
	case "verify":
		manifest, err = backup.Verify(ctx, *archive)
	case "restore":
		manifest, err = backup.RestoreWithMedia(ctx, *archive, *data, mediaFrom)
	}
	if err != nil {
		return err
	}
	encoder := json.NewEncoder(out)
	encoder.SetIndent("", "  ")
	return encoder.Encode(manifest)
}
