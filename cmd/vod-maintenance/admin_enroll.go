package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"strconv"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/adminauth"
)

var (
	errAdminArgs        = errors.New("invalid admin maintenance arguments; explicit data identity, auth root and consent required")
	errAdminConsole     = errors.New("verified private operator console unavailable; no credential displayed")
	errAdminNativeGate  = errors.New("native admin enrollment disabled pending private console, verifier and startup-policy acceptance")
	errAdminIdentity    = errors.New("existing installation identity or offline lock could not be verified")
	errAdminConsent     = errors.New("explicit operator confirmation declined or unavailable")
	errAdminPublication = errors.New("admin verifier publication/readback uncertain; inspect preserved evidence offline before any retry")
	errAdminUnrevealed  = errors.New("admin verifier committed; credential display failed or was incomplete; explicit offline rotation required")
	errAdminClose       = errors.New("admin maintenance resource release failed; inspect offline state before retrying")
)

type adminEnrollStore interface {
	Inspect(context.Context) (adminauth.StoreStatus, error)
	Load(context.Context) (adminauth.CredentialRecord, error)
	EnrollExclusive(context.Context) (adminauth.CredentialRecord, adminauth.Secret, error)
	RotateCAS(context.Context, adminauth.CredentialRecord) (adminauth.CredentialRecord, adminauth.Secret, error)
	Close() error
}

type adminOfflineInstallation interface {
	Check(context.Context) error
	OpenStore(context.Context) (adminEnrollStore, error)
	Close() error
}

// Only a native, independently accepted private console adapter may implement
// Reveal in production. It must recheck its exact handle, operator/session and
// privacy before displaying, with no output-file, pipe or log fallback. Neither
// the ordinary stdout writer nor an arbitrary character device is proof.
type adminPrivateConsole interface {
	Check() error
	Confirm(context.Context, string, adminauth.StoreConfig, uint64) error
	Reveal(adminauth.Secret) error
	Close() error
}

type adminEnrollmentDeps struct {
	console      func(io.Reader, io.Writer) (adminPrivateConsole, error)
	installation func(context.Context, adminauth.StoreConfig) (adminOfflineInstallation, error)
}

type onceAdminFlag struct {
	flag.Value
	seen bool
}

func (f *onceAdminFlag) Set(s string) error {
	if f.seen {
		return errAdminArgs
	}
	f.seen = true
	return f.Value.Set(s)
}

func (f *onceAdminFlag) IsBoolFlag() bool {
	b, ok := f.Value.(interface{ IsBoolFlag() bool })
	return ok && b.IsBoolFlag()
}

func adminEnrollmentUsage(w io.Writer) {
	fmt.Fprintln(w, "  vod-maintenance admin-enroll --data-dir PATH --data-id ID --auth-root PATH --confirm")
	fmt.Fprintln(w, "  vod-maintenance admin-rotate --data-dir PATH --data-id ID --auth-root PATH --expected-generation N --confirm")
	fmt.Fprintln(w, "Admin enrollment/rotation is currently disabled pending native verifier, private console and startup-policy acceptance. No credential arguments or redirected display are supported.")
}

func runAdminEnrollment(ctx context.Context, cmd string, args []string, in io.Reader, out io.Writer) error {
	return runAdminEnrollmentWith(ctx, cmd, args, in, out, adminEnrollmentDeps{
		// There is no accepted native private-console implementation or
		// protected auth-required startup latch yet. Keep the public command
		// fail-closed before instance locks, SQLite or verifier state are opened.
		console:      func(io.Reader, io.Writer) (adminPrivateConsole, error) { return nil, errAdminNativeGate },
		installation: openAdminOfflineInstallation,
	})
}

func runAdminEnrollmentWith(ctx context.Context, cmd string, args []string, in io.Reader, out io.Writer, deps adminEnrollmentDeps) (retErr error) {
	if ctx == nil || (cmd != "admin-enroll" && cmd != "admin-rotate") {
		return errAdminArgs
	}
	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	// Never echo malformed arguments, including an accidentally pasted secret.
	fs.SetOutput(io.Discard)
	var cfg adminauth.StoreConfig
	fs.StringVar(&cfg.Root, "auth-root", "", "existing dedicated private auth root")
	fs.StringVar(&cfg.DataDir, "data-dir", "", "existing application data directory")
	fs.StringVar(&cfg.DataID, "data-id", "", "exact existing data identity")
	confirm := fs.Bool("confirm", false, "explicit authorization for offline mutation")
	var generation string
	if cmd == "admin-rotate" {
		fs.StringVar(&generation, "expected-generation", "", "exact current verifier generation")
	}
	fs.VisitAll(func(f *flag.Flag) { f.Value = &onceAdminFlag{Value: f.Value} })
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			adminEnrollmentUsage(out)
			return nil
		}
		return errAdminArgs
	}
	if fs.NArg() != 0 || !*confirm || adminauth.ValidateStoreConfig(cfg) != nil {
		return errAdminArgs
	}
	var expected uint64
	if cmd == "admin-rotate" {
		var err error
		expected, err = strconv.ParseUint(generation, 10, 64)
		if err != nil || expected == 0 || expected == ^uint64(0) || strconv.FormatUint(expected, 10) != generation {
			return errAdminArgs
		}
	}
	if deps.console == nil || deps.installation == nil {
		return errAdminNativeGate
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return err
	}
	console, err := deps.console(in, out)
	if errors.Is(err, errAdminNativeGate) {
		return errAdminNativeGate
	}
	if err != nil || console == nil {
		return errAdminConsole
	}
	defer func() {
		if console.Close() != nil {
			retErr = errors.Join(retErr, errAdminClose)
		}
	}()
	if console.Check() != nil {
		return errAdminConsole
	}
	installation, err := deps.installation(ctx, cfg)
	if err != nil || installation == nil {
		return errAdminIdentity
	}
	defer func() {
		if installation.Close() != nil {
			retErr = errors.Join(retErr, errAdminClose)
		}
	}()
	if installation.Check(ctx) != nil {
		return errAdminIdentity
	}
	store, err := installation.OpenStore(ctx)
	if err != nil || store == nil {
		return safeAdminStoreError(err)
	}
	defer func() {
		if store.Close() != nil {
			retErr = errors.Join(retErr, errAdminClose)
		}
	}()
	status, err := store.Inspect(ctx)
	if err != nil {
		return safeAdminStoreError(err)
	}
	var previous adminauth.CredentialRecord
	if cmd == "admin-enroll" {
		if status.State != adminauth.StoreEmpty {
			return adminauth.ErrStoreConflict
		}
	} else {
		if status.State != adminauth.StoreReady {
			return adminauth.ErrStoreReview
		}
		if status.Generation != expected {
			return adminauth.ErrStoreConflict
		}
		previous, err = store.Load(ctx)
		if err != nil {
			return safeAdminStoreError(err)
		}
		if previous.Generation != expected {
			return adminauth.ErrStoreConflict
		}
	}
	if console.Check() != nil {
		return errAdminConsole
	}
	if console.Confirm(ctx, cmd, cfg, expected) != nil {
		return errAdminConsent
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	if console.Check() != nil {
		return errAdminConsole
	}
	if installation.Check(ctx) != nil {
		return errAdminIdentity
	}
	var record adminauth.CredentialRecord
	var secret adminauth.Secret
	if cmd == "admin-enroll" {
		record, secret, err = store.EnrollExclusive(ctx)
	} else {
		record, secret, err = store.RotateCAS(ctx, previous)
	}
	// No retry, rollback, or secret output on an uncertain result.
	if err != nil {
		return errors.Join(errAdminPublication, safeAdminStoreError(err))
	}
	readback, err := store.Load(ctx)
	if err != nil || readback != record || record.Generation != expected+1 {
		return errAdminPublication
	}
	if !record.MatchesSecret(secret) || ctx.Err() != nil || installation.Check(ctx) != nil {
		return errAdminUnrevealed
	}
	if console.Check() != nil || ctx.Err() != nil || console.Reveal(secret) != nil {
		return errAdminUnrevealed
	}
	return nil
}

func safeAdminStoreError(err error) error {
	for _, known := range []error{adminauth.ErrStoreUnsupported, adminauth.ErrStoreUnsafe, adminauth.ErrStoreBusy, adminauth.ErrStoreReview, adminauth.ErrStoreConflict, adminauth.ErrNotEnrolled, adminauth.ErrStoreIO, adminauth.ErrStoreDurability, adminauth.ErrInvalid, context.Canceled, context.DeadlineExceeded} {
		if errors.Is(err, known) {
			return known
		}
	}
	return adminauth.ErrStoreIO
}
