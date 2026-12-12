// Package backupschedule contains planning and isolated durable journal
// primitives for a future encrypted offline backup coordinator. It starts no
// scheduler or process, reads no keys and performs no retention deletion.
package backupschedule

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

var ErrInvalid = errors.New("invalid backup schedule or ledger proof")

const MaxHistory = 4096

type Mode string

const (
	Full    Mode = "full"
	Catalog Mode = "catalog"
)

// KeyRef identifies a future key broker entry, never raw key bytes. A runtime
// coordinator must validate recoverability and local path ownership separately.
type Config struct {
	Enabled        bool
	InstallationID string
	DataID         string
	Revision       uint64
	Interval       time.Duration
	NextDueUTC     time.Time
	Mode           Mode
	SourceDir      string
	DestinationDir string
	KeyRef         string
	MaxVerified    int
}

func token(s string) bool {
	if len(s) == 0 || len(s) > 128 {
		return false
	}
	for _, c := range []byte(s) {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

func hexToken(s string, n int) bool {
	if len(s) != n {
		return false
	}
	for _, c := range []byte(s) {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

func utcSecond(t time.Time) bool {
	return !t.IsZero() && t.Location() == time.UTC && t.Year() >= 1970 && t.Year() <= 9999 && t.Nanosecond() == 0
}

func localAbsolutePath(p string) bool {
	return len(p) > 0 && len(p) <= 4096 && !strings.ContainsRune(p, 0) && filepath.IsAbs(p) && filepath.Clean(p) == p && !strings.HasPrefix(filepath.VolumeName(p), `\\`)
}

// Lexical check only: aliases, links, volume mounts and native path ownership
// must be checked again by the future coordinator at execution time.
func outside(source, dest string) bool {
	if !localAbsolutePath(source) || !localAbsolutePath(dest) {
		return false
	}
	if !strings.EqualFold(filepath.VolumeName(source), filepath.VolumeName(dest)) {
		return true
	}
	rel, err := filepath.Rel(source, dest)
	return err == nil && (rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

func (c Config) Validate() error {
	if !c.Enabled {
		return nil
	}
	if !token(c.InstallationID) || !hexToken(c.DataID, 32) || c.Revision == 0 ||
		c.Interval < time.Minute || c.Interval > 365*24*time.Hour || c.Interval%time.Second != 0 ||
		!utcSecond(c.NextDueUTC) || (c.Mode != Full && c.Mode != Catalog) ||
		!outside(c.SourceDir, c.DestinationDir) || !token(c.KeyRef) || c.MaxVerified < 1 || c.MaxVerified > MaxHistory {
		return ErrInvalid
	}
	return nil
}

type Occurrence struct {
	ID             string
	InstallationID string
	DataID         string
	Revision       uint64
	DueUTC         time.Time
	Mode           Mode
	ArchivePath    string
}

func occurrenceID(installation, data string, revision uint64, due time.Time) string {
	// Token grammar excludes separators, and UTC instants have one encoding.
	sum := sha256.Sum256([]byte(fmt.Sprintf("vod-backup-occurrence/v1\n%s\n%s\n%d\n%d", installation, data, revision, due.Unix())))
	return hex.EncodeToString(sum[:])
}

func occurrencePath(dir, id string) string {
	return filepath.Join(dir, "backup-"+id+".vodenc")
}

func (o Occurrence) valid() bool {
	return token(o.InstallationID) && hexToken(o.DataID, 32) && o.Revision > 0 && utcSecond(o.DueUTC) &&
		(o.Mode == Full || o.Mode == Catalog) && o.ID == occurrenceID(o.InstallationID, o.DataID, o.Revision, o.DueUTC) &&
		localAbsolutePath(o.ArchivePath) && o.ArchivePath == occurrencePath(filepath.Dir(o.ArchivePath), o.ID)
}

// Validate checks canonical identity, due instant, mode and archive filename.
// It does not establish filesystem ownership or authenticate an archive.
func (o Occurrence) Validate() error {
	if !o.valid() {
		return ErrInvalid
	}
	return nil
}

type DecisionKind string

const (
	Disabled  DecisionKind = "disabled"
	NotDue    DecisionKind = "not_due"
	Reconcile DecisionKind = "reconcile"
	PlanRun   DecisionKind = "plan_run"
)

type Decision struct {
	Kind         DecisionKind
	Occurrence   Occurrence
	FollowingDue time.Time
	Skipped      uint64
}

// Plan is advisory. The coordinator must read the cursor and outstanding
// occurrence under a durable per-installation fence, persist the exact planned
// occurrence and cursor atomically, then verify lock/key/path before any backup.
// An unresolved occurrence from the same installation always fences new work,
// including after a configuration or data identity change. Never retry it by
// computing a new name. Missed intervals coalesce to the latest due slot.
func Plan(c Config, now time.Time, outstanding *Occurrence) (Decision, error) {
	if !c.Enabled {
		return Decision{Kind: Disabled}, nil
	}
	if c.Validate() != nil || now.IsZero() || now.Year() < 1970 || now.Year() > 9999 {
		return Decision{}, ErrInvalid
	}
	if outstanding != nil {
		if !outstanding.valid() || outstanding.InstallationID != c.InstallationID {
			return Decision{}, ErrInvalid
		}
		return Decision{Kind: Reconcile, Occurrence: *outstanding, FollowingDue: c.NextDueUTC}, nil
	}
	if now.Before(c.NextDueUTC) {
		return Decision{Kind: NotDue, FollowingDue: c.NextDueUTC}, nil
	}
	step := int64(c.Interval / time.Second)
	missed := (now.Unix() - c.NextDueUTC.Unix()) / step
	due := time.Unix(c.NextDueUTC.Unix()+missed*step, 0).UTC()
	following := due.Add(c.Interval)
	if !utcSecond(following) {
		return Decision{}, ErrInvalid
	}
	id := occurrenceID(c.InstallationID, c.DataID, c.Revision, due)
	o := Occurrence{ID: id, InstallationID: c.InstallationID, DataID: c.DataID, Revision: c.Revision, DueUTC: due, Mode: c.Mode, ArchivePath: occurrencePath(c.DestinationDir, id)}
	if !o.valid() {
		return Decision{}, ErrInvalid
	}
	return Decision{Kind: PlanRun, Occurrence: o, FollowingDue: following, Skipped: uint64(missed)}, nil
}

// VerifiedArchive is a trusted ledger record for an encrypted archive that the
// coordinator has already authenticated. This package never verifies a file;
// a filename, extension or filesystem timestamp is not ownership evidence.
type VerifiedArchive struct {
	Occurrence
	ArchiveSHA256 string
	CompletedUTC  time.Time
	Pinned        bool
}

// RetentionCandidates returns advisory excess verified records, oldest first.
// The newest verified recovery point and all pinned records are protected.
// Unknown files, other installations/data identities/destinations and prior
// legacy archives never enter the candidates. No deletion is performed.
func RetentionCandidates(c Config, ledger []VerifiedArchive) ([]VerifiedArchive, error) {
	if !c.Enabled {
		return nil, nil
	}
	if c.Validate() != nil || len(ledger) > MaxHistory {
		return nil, ErrInvalid
	}
	var owned []VerifiedArchive
	seen := make(map[string]bool)
	for _, r := range ledger {
		if r.InstallationID != c.InstallationID || r.DataID != c.DataID || filepath.Dir(r.ArchivePath) != c.DestinationDir {
			continue
		}
		if !r.Occurrence.valid() || !hexToken(r.ArchiveSHA256, 64) || !utcSecond(r.CompletedUTC) || r.CompletedUTC.Before(r.DueUTC) || seen[r.ID] {
			return nil, ErrInvalid
		}
		seen[r.ID] = true
		owned = append(owned, r)
	}
	if len(owned) <= c.MaxVerified {
		return nil, nil
	}
	sort.Slice(owned, func(i, j int) bool {
		if !owned[i].CompletedUTC.Equal(owned[j].CompletedUTC) {
			return owned[i].CompletedUTC.Before(owned[j].CompletedUTC)
		}
		if !owned[i].DueUTC.Equal(owned[j].DueUTC) {
			return owned[i].DueUTC.Before(owned[j].DueUTC)
		}
		return owned[i].ID < owned[j].ID
	})
	var result []VerifiedArchive
	excess := len(owned) - c.MaxVerified
	for i, r := range owned {
		if excess == 0 {
			break
		}
		if i == len(owned)-1 || r.Pinned {
			continue
		}
		result = append(result, r)
		excess--
	}
	return result, nil
}
