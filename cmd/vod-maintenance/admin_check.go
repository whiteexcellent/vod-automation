package main

import (
	"context"
	"encoding/json"
	"io"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/adminauth"
)

// Only inspect the pre-existing installation. Do not call OpenStore here:
// first open can create auth.lock, and a pass says nothing about enrollment.
func runAdminCheck(ctx context.Context, args []string, out io.Writer, open func(context.Context, adminauth.StoreConfig) (adminOfflineInstallation, error)) error {
	if ctx == nil || out == nil || open == nil {
		return errAdminArgs
	}
	if len(args) == 1 && (args[0] == "--help" || args[0] == "-h") {
		_, err := io.WriteString(out, "admin-check --data-dir PATH --data-id ID --auth-root PATH\nChecks offline paths and SQLite identity only. Does not enroll or display credentials.\n")
		return err
	}
	v, err := parseUpdateArgs(args, "data-dir", "data-id", "auth-root")
	if err != nil {
		return errAdminArgs
	}
	cfg := adminauth.StoreConfig{Root: v["auth-root"], DataDir: v["data-dir"], DataID: v["data-id"]}
	if adminauth.ValidateStoreConfig(cfg) != nil {
		return errAdminArgs
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if err = ctx.Err(); err != nil {
		return err
	}
	install, err := open(ctx, cfg)
	if err != nil {
		if err == errAdminIdentity {
			return errAdminIdentity
		}
		return safeAdminStoreError(err)
	}
	checkErr := install.Check(ctx)
	if err = install.Close(); err != nil {
		return errAdminClose
	}
	if checkErr != nil {
		return errAdminIdentity
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	return json.NewEncoder(out).Encode(struct {
		Scope             string `json:"scope"`
		Verified          bool   `json:"verified"`
		EnrollmentChecked bool   `json:"enrollment_checked"`
	}{"offline_paths_and_database_identity", true, false})
}
