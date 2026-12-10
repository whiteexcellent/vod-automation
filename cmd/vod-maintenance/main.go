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
	"runtime"
	"syscall"

	"github.com/whiteexcellent/vod-automation/internal/backup"
	"github.com/whiteexcellent/vod-automation/internal/update"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "Maintenance failed:", err)
		os.Exit(1)
	}
}

func usage(w io.Writer) {
	fmt.Fprintln(w, "Usage (Core must be stopped; paths must be absolute):")
	fmt.Fprintln(w, "  vod-maintenance backup  --data-dir PATH --archive NEW.zip [--metadata-only]")
	fmt.Fprintln(w, "  vod-maintenance verify  --archive BACKUP.zip")
	fmt.Fprintln(w, "  vod-maintenance restore --archive BACKUP.zip --data-dir NEW_DIRECTORY [--media-from DIRECTORY]")
	fmt.Fprintln(w, "  vod-maintenance verify-update --manifest FILE --signature FILE --public-key FILE --package FILE")
	fmt.Fprintln(w, "Backups exclude account credentials, operational job payloads/results and unregistered media. Restored jobs require review; the queue is paused.")
}

func run(ctx context.Context, args []string, out, stderr io.Writer) error {
	if len(args) == 0 {
		usage(stderr)
		return errors.New("explicit maintenance command required")
	}
	if args[0] == "--help" || args[0] == "-h" || args[0] == "help" {
		usage(out)
		return nil
	}
	cmd := args[0]
	if cmd == "verify-update" {
		fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
		fs.SetOutput(stderr)
		manifest := fs.String("manifest", "", "signed manifest JSON (absolute path)")
		signature := fs.String("signature", "", "64-byte raw Ed25519 signature")
		key := fs.String("public-key", "", "trusted 32-byte raw Ed25519 public key")
		pkg := fs.String("package", "", "offline package")
		if e := fs.Parse(args[1:]); e != nil {
			return e
		}
		if fs.NArg() != 0 {
			return errors.New("unexpected arguments")
		}
		m, e := update.Verify(ctx, *manifest, *signature, *key, *pkg, update.CurrentVersion, runtime.GOOS, runtime.GOARCH)
		if e != nil {
			return e
		}
		return json.NewEncoder(out).Encode(m)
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
