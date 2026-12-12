//go:build windows

package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/backupschedule"
)

func TestTrayInstalledBackupReadOnlyStatus(t *testing.T) {
	root := t.TempDir()
	install, data, dest := filepath.Join(root, "install"), filepath.Join(root, "data"), filepath.Join(root, "archives")
	for _, dir := range []string{install, data, dest} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	cfg := configuration{exe: filepath.Join(install, "vod-tray.exe"), data: data}
	c := newController(cfg, nil, nil)
	if !strings.Contains(c.backupStatus(), "not configured") {
		t.Fatal("unconfigured status inferred")
	}
	target := backupschedule.InstalledTarget{Directory: filepath.Join(root, "binding"), InstallationID: "fixture-installation", DataDir: data, InstallDir: install}
	if err := cfg.configureBackupStatus(target.Directory, ""); err == nil {
		t.Fatal("partial flags accepted")
	}
	if err := cfg.configureBackupStatus(target.Directory, target.InstallationID); err != nil {
		t.Fatal(err)
	}
	c = newController(cfg, nil, nil)
	if !strings.Contains(c.backupStatus(), "unknown") {
		t.Fatal("missing binding reported as armed")
	}
	if _, err := os.Stat(target.Directory); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("status created a binding", err)
	}
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	sc := backupschedule.Config{Enabled: true, InstallationID: target.InstallationID, DataID: strings.Repeat("a", 32), Revision: 1,
		Interval: time.Minute, NextDueUTC: now, Mode: backupschedule.Catalog, SourceDir: data, DestinationDir: dest,
		KeyRef: "fixture-reference", MaxVerified: 1}
	jdir := filepath.Join(root, "journal")
	j, err := backupschedule.CreateJournal(ctx, jdir, sc, now)
	if err != nil {
		t.Fatal(err)
	}
	var state backupschedule.JournalState
	if err := j.WithSession(ctx, func(s *backupschedule.Session) error {
		var err error
		state, err = s.Snapshot(ctx)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	b := backupschedule.InstalledBinding{Target: target, JournalDir: jdir, KeyDir: filepath.Join(root, "keys"),
		Config: sc, InitialSequence: state.Sequence, InitialJournalSHA256: backupschedule.JournalProof(state)}
	if err := backupschedule.CreateInstalled(ctx, b, now); err != nil {
		t.Fatal(err)
	}
	if s := c.backupStatus(); !strings.Contains(s, "armed; next due") || !strings.Contains(s, "OS task and key availability unverified") {
		t.Fatal("status overclaimed or lost binding", s)
	}
	d, err := backupschedule.Plan(sc, now, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := backupschedule.WithInstalled(ctx, target, func(s *backupschedule.InstalledSession) error {
		return s.Intent(ctx, d.Occurrence, now)
	}); err != nil {
		t.Fatal(err)
	}
	if s := c.backupStatus(); !strings.Contains(s, "review required; automatic replay blocked") {
		t.Fatal("pending intent not reported", s)
	}
	if entries, err := os.ReadDir(dest); err != nil || len(entries) != 0 {
		t.Fatal("status attempted backup", err)
	}
}
