package backupschedule

import (
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func fixtureConfig(t *testing.T) Config {
	t.Helper()
	root := t.TempDir()
	return Config{Enabled: true, InstallationID: "fixture-installation", DataID: strings.Repeat("a", 32), Revision: 1,
		Interval: 24 * time.Hour, NextDueUTC: time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC), Mode: Full,
		SourceDir: filepath.Join(root, "source"), DestinationDir: filepath.Join(root, "backups"), KeyRef: "fixture-key-reference", MaxVerified: 2}
}

func TestDisabledAndInvalidSchedule(t *testing.T) {
	if d, err := Plan(Config{}, time.Time{}, nil); err != nil || d.Kind != Disabled {
		t.Fatalf("default must be disabled: %v", err)
	}
	if got, err := RetentionCandidates(Config{}, nil); err != nil || len(got) != 0 {
		t.Fatal("disabled retention generated work")
	}
	for _, tc := range []struct {
		name   string
		mutate func(*Config)
	}{
		{"identity", func(c *Config) { c.DataID = "bad" }},
		{"revision", func(c *Config) { c.Revision = 0 }},
		{"interval", func(c *Config) { c.Interval = time.Second }},
		{"due zone", func(c *Config) { c.NextDueUTC = c.NextDueUTC.In(time.FixedZone("fixture", 3600)) }},
		{"plaintext", func(c *Config) { c.Mode = "zip" }},
		{"same dir", func(c *Config) { c.DestinationDir = c.SourceDir }},
		{"inside source", func(c *Config) { c.DestinationDir = filepath.Join(c.SourceDir, "nested") }},
		{"relative", func(c *Config) { c.DestinationDir = "relative" }},
		{"key ref", func(c *Config) { c.KeyRef = "" }},
		{"count", func(c *Config) { c.MaxVerified = 0 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := fixtureConfig(t)
			tc.mutate(&c)
			if _, err := Plan(c, c.NextDueUTC, nil); !errors.Is(err, ErrInvalid) {
				t.Fatalf("invalid configuration: %v", err)
			}
		})
	}
}

func TestPlanDeterministicOccurrenceAndBoundedCatchup(t *testing.T) {
	c := fixtureConfig(t)
	if d, err := Plan(c, c.NextDueUTC.Add(-time.Nanosecond), nil); err != nil || d.Kind != NotDue {
		t.Fatalf("early plan: %v", err)
	}
	now := c.NextDueUTC.Add(15*24*time.Hour + 3*time.Hour)
	d, err := Plan(c, now, nil)
	if err != nil || d.Kind != PlanRun || d.Skipped != 15 || !d.Occurrence.DueUTC.Equal(c.NextDueUTC.Add(15*24*time.Hour)) || !d.FollowingDue.Equal(c.NextDueUTC.Add(16*24*time.Hour)) {
		t.Fatalf("catchup plan: %+v %v", d, err)
	}
	if d.Occurrence.ArchivePath != filepath.Join(c.DestinationDir, "backup-"+d.Occurrence.ID+".vodenc") || len(d.Occurrence.ID) != 64 {
		t.Fatal("nondeterministic path")
	}
	if again, err := Plan(c, now.In(time.FixedZone("other", 3600)), nil); err != nil || again != d {
		t.Fatal("same instant produced different occurrence")
	}
	if c.NextDueUTC.Equal(d.FollowingDue) {
		t.Fatal("planner mutated cursor")
	}
	c.NextDueUTC = d.FollowingDue
	if next, err := Plan(c, now, nil); err != nil || next.Kind != NotDue {
		t.Fatal("persisted cursor should prevent duplicate")
	}
	// A prior uncertain occurrence survives a revision and destination change.
	c.Revision++
	c.Mode = Catalog
	c.DestinationDir = filepath.Join(filepath.Dir(c.SourceDir), "new-destination")
	c.DataID = strings.Repeat("b", 32)
	if held, err := Plan(c, now.Add(100*24*time.Hour), &d.Occurrence); err != nil || held.Kind != Reconcile || held.Occurrence != d.Occurrence {
		t.Fatal("outstanding occurrence lost on config change", err)
	}
	bad := d.Occurrence
	bad.ArchivePath = filepath.Join(filepath.Dir(bad.ArchivePath), "unrelated.vodenc")
	if _, err := Plan(c, now, &bad); !errors.Is(err, ErrInvalid) {
		t.Fatal("invalid outstanding path accepted")
	}
}

func TestRetentionAdvisoryOnlyVerifiedOwnedAndUnpinned(t *testing.T) {
	c := fixtureConfig(t)
	var ledger []VerifiedArchive
	for i := 0; i < 5; i++ {
		d, err := Plan(c, c.NextDueUTC.Add(time.Duration(i)*c.Interval), nil)
		if err != nil {
			t.Fatal(err)
		}
		ledger = append(ledger, VerifiedArchive{Occurrence: d.Occurrence, ArchiveSHA256: strings.Repeat("a", 64), CompletedUTC: d.Occurrence.DueUTC.Add(time.Minute), Pinned: i == 1})
	}
	other := c
	other.DataID = strings.Repeat("b", 32)
	d, err := Plan(other, other.NextDueUTC, nil)
	if err != nil {
		t.Fatal(err)
	}
	ledger = append(ledger, VerifiedArchive{Occurrence: d.Occurrence, ArchiveSHA256: strings.Repeat("b", 64), CompletedUTC: d.Occurrence.DueUTC.Add(time.Minute)})
	other = c
	other.DestinationDir = filepath.Join(filepath.Dir(c.DestinationDir), "another-destination")
	d, err = Plan(other, other.NextDueUTC, nil)
	if err != nil {
		t.Fatal(err)
	}
	ledger = append(ledger, VerifiedArchive{Occurrence: d.Occurrence, ArchiveSHA256: strings.Repeat("b", 64), CompletedUTC: d.Occurrence.DueUTC.Add(time.Minute)})
	// Out of order input must not change retention order or mutate the ledger.
	ledger[0], ledger[3] = ledger[3], ledger[0]
	before := append([]VerifiedArchive(nil), ledger...)
	got, err := RetentionCandidates(c, ledger)
	if err != nil || !reflect.DeepEqual(got, []VerifiedArchive{ledger[3], ledger[2], ledger[0]}) || !reflect.DeepEqual(ledger, before) {
		t.Fatalf("advisory retention: %+v %v", got, err)
	}
	c.MaxVerified = 1
	got, err = RetentionCandidates(c, ledger)
	if err != nil || len(got) != 3 {
		t.Fatal("pinned/newest records must survive when limit impossible")
	}
	if _, err = RetentionCandidates(c, append(ledger, ledger[0])); !errors.Is(err, ErrInvalid) {
		t.Fatal("duplicate ledger ownership accepted")
	}
	bad := append([]VerifiedArchive(nil), ledger...)
	bad[0].ArchiveSHA256 = "not-verified"
	if _, err = RetentionCandidates(c, bad); !errors.Is(err, ErrInvalid) {
		t.Fatal("missing verification proof accepted")
	}
}
