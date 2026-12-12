package backupschedule

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/instance"
)

func TestInstalledLedgerExclusiveIntentAndInterruptedStage(t *testing.T) {
	ctx := context.Background()
	j, c, dir := journalFixture(t)
	root := filepath.Dir(dir)
	installDir := filepath.Join(root, "install")
	if err := os.Mkdir(installDir, 0700); err != nil {
		t.Fatal(err)
	}
	var initial JournalState
	if err := j.WithSession(ctx, func(s *Session) error {
		var err error
		initial, err = s.Snapshot(ctx)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	target := InstalledTarget{Directory: filepath.Join(root, "binding"), InstallationID: c.InstallationID, DataDir: c.SourceDir, InstallDir: installDir}
	b := InstalledBinding{Target: target, JournalDir: dir, KeyDir: filepath.Join(root, "protected"), Config: c,
		InitialSequence: initial.Sequence, InitialJournalSHA256: JournalProof(initial)}
	if err := CreateInstalled(ctx, b, c.NextDueUTC.Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	d, err := Plan(c, c.NextDueUTC, nil)
	if err != nil {
		t.Fatal(err)
	}
	var escaped *InstalledSession
	if err := WithInstalled(ctx, target, func(s *InstalledSession) error {
		escaped = s
		if err := WithInstalled(ctx, target, func(*InstalledSession) error { return nil }); !errors.Is(err, instance.ErrLocked) {
			t.Fatal("binding lock not exclusive", err)
		}
		if err := s.Intent(ctx, d.Occurrence, c.NextDueUTC); err != nil {
			return err
		}
		if err := s.Finish(ctx, d.Occurrence, initial, c.NextDueUTC); !errors.Is(err, ErrInstalledReview) {
			t.Fatal("finish accepted missing verified receipt", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := escaped.Intent(ctx, d.Occurrence, c.NextDueUTC); !errors.Is(err, ErrInstalledReview) {
		t.Fatal("escaped session remained mutable", err)
	}
	if err := WithInstalled(ctx, target, func(s *InstalledSession) error {
		if s.State().Pending == nil || *s.State().Pending != d.Occurrence {
			t.Fatal("intent not recovered")
		}
		if err := s.Intent(ctx, d.Occurrence, c.NextDueUTC); err == nil {
			t.Fatal("duplicate intent accepted")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	tmp, err := createJournalStage(target.Directory, ".journal-stage-")
	if err != nil {
		t.Fatal(err)
	}
	stage := tmp.Name()
	_, writeErr := tmp.WriteString("interrupted synthetic record")
	if err := errors.Join(writeErr, tmp.Close()); err != nil {
		t.Fatal(err)
	}
	if err := WithInstalled(ctx, target, func(*InstalledSession) error { t.Fatal("unexpected stage was adopted"); return nil }); !errors.Is(err, ErrInstalledReview) {
		t.Fatal("unexpected stage not fenced", err)
	}
	if raw, err := os.ReadFile(stage); err != nil || string(raw) != "interrupted synthetic record" {
		t.Fatal("stage was modified", err)
	}
}
