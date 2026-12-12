package main

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/whiteexcellent/vod-automation/internal/instance"
	"github.com/whiteexcellent/vod-automation/internal/jobs"
	"github.com/whiteexcellent/vod-automation/internal/resource"
)

func TestLocalTransferBudgetStartupCutoverAndRestart(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	lock, err := instance.Acquire(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	path := filepath.Join(dir, "studio.sqlite")
	store, err := jobs.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if _, err := store.DataID(ctx); err != nil {
		t.Fatal(err)
	}
	assertNoMigration := func() {
		t.Helper()
		for _, name := range []string{"studio.resource-budget-before.sqlite", "studio.resource-budget-migration.json"} {
			if _, err := os.Lstat(filepath.Join(dir, name)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("unexpected migration evidence %s: %v", name, err)
			}
		}
	}
	if status, err := prepareLocalTransferBudget(ctx, store, dir, false, false); err != nil || status.SchemaPresent {
		t.Fatalf("default startup created or rejected ledger: %+v %v", status, err)
	}
	assertNoMigration()
	if err := store.SetPaused(ctx, false); err != nil {
		t.Fatal(err)
	}
	if _, err := prepareLocalTransferBudget(ctx, store, dir, true, false); err == nil {
		t.Fatal("unpaused cutover accepted")
	}
	if _, err := prepareLocalTransferBudget(ctx, store, dir, true, true); err == nil {
		t.Fatal("remote cutover accepted")
	}
	assertNoMigration()
	if err := store.SetPaused(ctx, true); err != nil {
		t.Fatal(err)
	}
	status, err := prepareLocalTransferBudget(ctx, store, dir, true, false)
	if err != nil || !status.SchemaPresent || status.CoverageStart == nil {
		t.Fatalf("paused cutover: %+v %v", status, err)
	}
	for _, name := range []string{"studio.resource-budget-before.sqlite", "studio.resource-budget-migration.json"} {
		st, err := os.Lstat(filepath.Join(dir, name))
		if err != nil || !st.Mode().IsRegular() || st.Size() == 0 {
			t.Fatalf("missing verified migration evidence %s: %v", name, err)
		}
	}
	if paused, err := store.Paused(ctx); err != nil || !paused {
		t.Fatalf("cutover changed durable pause: %v %v", paused, err)
	}
	if err := store.SetPaused(ctx, false); err != nil {
		t.Fatal(err)
	}
	if got, err := prepareLocalTransferBudget(ctx, store, dir, true, false); err != nil || got.CoverageStart == nil || !got.CoverageStart.Equal(*status.CoverageStart) {
		t.Fatalf("restart reset coverage: %+v %v", got, err)
	}
	if paused, err := store.Paused(ctx); err != nil || paused {
		t.Fatalf("restart changed durable pause: %v %v", paused, err)
	}
	for _, flags := range [][2]bool{{false, false}, {false, true}, {true, true}} {
		if _, err := prepareLocalTransferBudget(ctx, store, dir, flags[0], flags[1]); err == nil {
			t.Fatalf("active ledger downgrade/remote accepted: %v", flags)
		}
	}
	// Model an imported ledger without continuity evidence, using only this
	// isolated synthetic database. Startup must not reset its epoch.
	db, err := sql.Open("sqlite", filepath.ToSlash(path))
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.ExecContext(ctx, "INSERT INTO settings(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value", jobs.ResourceBudgetRestoreKey, jobs.ResourceBudgetRestoreUnverified)
	closeErr := db.Close()
	if err != nil || closeErr != nil {
		t.Fatalf("restore fixture: %v %v", err, closeErr)
	}
	if _, err := prepareLocalTransferBudget(ctx, store, dir, true, false); !errors.Is(err, jobs.ErrResourceBudgetContinuity) {
		t.Fatalf("unverified restore was not denied: %v", err)
	}
	if _, err := prepareLocalTransferBudget(ctx, store, dir, false, true); err == nil {
		t.Fatal("unverified remote ledger accepted")
	}
	if got, err := prepareLocalTransferBudget(ctx, store, dir, false, false); err != nil || !got.ContinuityUnverified || got.CoverageStart != nil {
		t.Fatalf("local review lost restore state: %+v %v", got, err)
	}
}

func TestLocalTransferBudgetStartupRejectsRemoteBeforeCreatingState(t *testing.T) {
	for _, remote := range [][]string{{"--remote-tls-listen", "127.0.0.1:23456"}, {"--agent-origin", "https://example.invalid"}} {
		t.Run(remote[0], func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "absent")
			oldArgs, oldFlags := os.Args, flag.CommandLine
			os.Args = append([]string{"vod-core", "--mode", "hybrid", "--local-transfer-budget", "--data-dir", dir}, remote...)
			flag.CommandLine = flag.NewFlagSet("vod-core", flag.ContinueOnError)
			defer func() { os.Args, flag.CommandLine = oldArgs, oldFlags }()
			if err := run(); err == nil || !strings.Contains(err.Error(), "cannot run with a coordinator or remote agent") {
				t.Fatalf("startup = %v", err)
			}
			if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("refused startup created data: %v", err)
			}
		})
	}
}

func TestLocalTransferBudgetStartupRejectsRemoteUnderInactivePolicy(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	lock, err := instance.Acquire(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	path := filepath.Join(dir, "studio.sqlite")
	store, err := jobs.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if _, err := store.DataID(ctx); err != nil {
		t.Fatal(err)
	}
	if err := store.SetPaused(ctx, true); err != nil {
		t.Fatal(err)
	}
	for _, migrated := range []bool{false, true} {
		if migrated {
			if _, err := store.MigrateResourceBudgetV1WithBackup(ctx, path, filepath.Join(dir, "studio.resource-budget-before.sqlite"), filepath.Join(dir, "studio.resource-budget-migration.json")); err != nil {
				t.Fatal(err)
			}
		}
		if err := store.SetResources(ctx, resource.Default()); err != nil {
			t.Fatal(err)
		}
		if status, err := prepareLocalTransferBudget(ctx, store, dir, false, true); err != nil || status.SchemaPresent != migrated || status.CoverageStart != nil {
			t.Fatalf("default unaccounted remote startup: migrated=%v status=%+v err=%v", migrated, status, err)
		}
		for _, policy := range []resource.TransferSettings{
			{DailyBytes: 1024},
			{WindowEnabled: true, StartMinute: 60, EndMinute: 120},
		} {
			settings := resource.Default()
			settings.Transfer = policy
			if err := store.SetResources(ctx, settings); err != nil {
				t.Fatal(err)
			}
			if _, err := prepareLocalTransferBudget(ctx, store, dir, false, true); err == nil || !strings.Contains(err.Error(), "current transfer policy") {
				t.Fatalf("unaccounted remote startup admitted: migrated=%v policy=%+v err=%v", migrated, policy, err)
			}
			status, err := store.ResourceBudgetStatus(ctx)
			if err != nil || status.SchemaPresent != migrated || status.CoverageStart != nil || status.Rows != 0 {
				t.Fatalf("refused remote startup changed ledger: %+v %v", status, err)
			}
		}
	}
}

func TestLocalTransferBudgetStartupRejectsSetupOnlyBeforeCreatingState(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "absent")
	oldArgs, oldFlags := os.Args, flag.CommandLine
	os.Args = []string{"vod-core", "--admin-auth-legacy-local", "--local-transfer-budget", "--disable-media", "--data-dir", dir}
	flag.CommandLine = flag.NewFlagSet("vod-core", flag.ContinueOnError)
	defer func() { os.Args, flag.CommandLine = oldArgs, oldFlags }()
	if err := run(); err == nil || !strings.Contains(err.Error(), "setup-only mode cannot establish coverage") {
		t.Fatalf("startup = %v", err)
	}
	if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("refused startup created data: %v", err)
	}
}
