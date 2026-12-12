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
)

var (
	errEncryptedArgs = errors.New("invalid encrypted maintenance arguments; use the command help")
	errKeyStdin      = errors.New("key input requires a non-interactive binary stdin pipe with exactly 32 raw bytes and EOF")
)

func encryptedUsage(w io.Writer) {
	fmt.Fprintln(w, "  vod-maintenance backup-encrypted --data-dir PATH --archive NEW.vodenc --key-stdin [--metadata-only]")
	fmt.Fprintln(w, "  vod-maintenance verify-encrypted --archive BACKUP.vodenc --key-stdin")
	fmt.Fprintln(w, "  vod-maintenance restore-encrypted --archive BACKUP.vodenc --data-dir NEW_DIRECTORY --key-stdin [--media-from DIRECTORY]")
	fmt.Fprintln(w, "Encrypted commands require 32 random raw key bytes via a trusted binary stdin pipe, then EOF; never put key bytes in arguments or environment variables.")
}

const keyPipeTimeout = 30 * time.Second
const keyPipePoll = 25 * time.Millisecond

// The caller exclusively owns the stdin pipe, including closing its write end.
// Read only available bytes so inherited synchronous handles can be canceled.
func readCLIKey(ctx context.Context, in io.Reader, key *[32]byte) error {
	if ctx == nil {
		return backup.ErrPath
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	file, ok := in.(*os.File)
	if !ok || file == nil {
		return errKeyStdin
	}
	info, err := file.Stat()
	if err != nil || info.Mode()&os.ModeNamedPipe == 0 {
		return errKeyStdin
	}
	bounded, cancel := context.WithTimeout(ctx, keyPipeTimeout)
	defer cancel()
	return readKeyBytes(bounded, keyPipeReader{bounded, file}, key)
}

type keyPipeReader struct {
	ctx  context.Context
	file *os.File
}

func (r keyPipeReader) Read(p []byte) (int, error) {
	return readReadyKeyPipe(r.ctx, r.file, p)
}

func readKeyBytes(ctx context.Context, in io.Reader, key *[32]byte) error {
	// One extra byte is enough to reject overlong input without reading
	// attacker-controlled amounts of data. Exactly 32 bytes is valid only
	// when followed by EOF. Don't propagate arbitrary read error text.
	var raw [33]byte
	defer clear(raw[:])
	n, err := io.ReadFull(in, raw[:])
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if n != len(key) || err != io.ErrUnexpectedEOF {
		return errKeyStdin
	}
	copy(key[:], raw[:n])
	return nil
}

// FlagSet normally accepts repeated flags and silently keeps the final value.
// For encrypted commands every flag may appear at most once.
type onceEncryptedFlag struct {
	flag.Value
	seen bool
}

func (f *onceEncryptedFlag) Set(s string) error {
	if f.seen {
		return errEncryptedArgs
	}
	f.seen = true
	return f.Value.Set(s)
}

func (f *onceEncryptedFlag) IsBoolFlag() bool {
	b, ok := f.Value.(interface{ IsBoolFlag() bool })
	return ok && b.IsBoolFlag()
}

func runEncrypted(ctx context.Context, cmd string, args []string, in io.Reader, out io.Writer) error {
	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	// flag.Parse diagnostics can echo malformed values, including an
	// accidentally pasted key. Emit only fixed, non-sensitive errors.
	fs.SetOutput(io.Discard)
	archive := fs.String("archive", "", "explicit absolute archive path")
	keyStdin := fs.Bool("key-stdin", false, "read exactly 32 raw key bytes from binary stdin pipe")
	var data, mediaFrom string
	var metadataOnly bool
	switch cmd {
	case "backup-encrypted":
		fs.StringVar(&data, "data-dir", "", "existing absolute application data directory")
		fs.BoolVar(&metadataOnly, "metadata-only", false, "catalog only, omit media bytes")
	case "restore-encrypted":
		fs.StringVar(&data, "data-dir", "", "absent absolute restore directory")
		fs.StringVar(&mediaFrom, "media-from", "", "explicit absolute external media directory")
	case "verify-encrypted":
	default:
		return errEncryptedArgs
	}
	fs.VisitAll(func(f *flag.Flag) { f.Value = &onceEncryptedFlag{Value: f.Value} })
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			encryptedUsage(out)
			return nil
		}
		return errEncryptedArgs
	}
	if fs.NArg() != 0 || !*keyStdin || !filepath.IsAbs(*archive) ||
		(cmd != "verify-encrypted" && !filepath.IsAbs(data)) ||
		(mediaFrom != "" && !filepath.IsAbs(mediaFrom)) {
		return errEncryptedArgs
	}
	var key [32]byte
	defer clear(key[:])
	if err := readCLIKey(ctx, in, &key); err != nil {
		return err
	}
	var manifest backup.Manifest
	var err error
	switch cmd {
	case "backup-encrypted":
		if metadataOnly {
			manifest, err = backup.BackupCatalogEncrypted(ctx, data, *archive, key[:])
		} else {
			manifest, err = backup.BackupEncrypted(ctx, data, *archive, key[:])
		}
	case "verify-encrypted":
		manifest, err = backup.VerifyEncrypted(ctx, *archive, key[:])
	case "restore-encrypted":
		manifest, err = backup.RestoreEncryptedWithMedia(ctx, *archive, data, mediaFrom, key[:])
	}
	if err != nil {
		return err
	}
	encoder := json.NewEncoder(out)
	encoder.SetIndent("", "  ")
	return encoder.Encode(manifest)
}
