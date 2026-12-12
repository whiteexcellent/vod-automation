package backupschedule

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/instance"
)

// InstalledTarget is independently supplied by the launcher, not inferred
// from the mutable schedule. The installation ID is stable across restarts
// and same-directory upgrades; a different data or installation path fails.
type InstalledTarget struct {
	Directory, InstallationID, DataDir, InstallDir string
}

type InstalledBinding struct {
	Target               InstalledTarget
	JournalDir, KeyDir   string
	Config               Config
	InitialSequence      uint64
	InitialJournalSHA256 string
}

type InstalledState struct {
	Binding         InstalledBinding
	Sequence        uint64
	JournalSequence uint64
	JournalSHA256   string
	Pending         *Occurrence
	NextDueUTC      time.Time
	LastUTC         time.Time
}

var ErrInstalledReview = errors.New("installed backup requires explicit review; no automatic replay")

func disjoint(a, b string) bool {
	return safeJournalPath(a) && safeJournalPath(b) && !containsPath(a, b) && !containsPath(b, a)
}

func (t InstalledTarget) Validate() error {
	if !token(t.InstallationID) || !disjoint(t.Directory, t.DataDir) ||
		!disjoint(t.Directory, t.InstallDir) || !disjoint(t.DataDir, t.InstallDir) {
		return ErrJournalPath
	}
	return nil
}

func (b InstalledBinding) Validate() error {
	if b.Target.Validate() != nil || b.Config.Validate() != nil || !b.Config.Enabled ||
		b.Config.InstallationID != b.Target.InstallationID || b.Config.SourceDir != b.Target.DataDir ||
		b.Config.DataID == "00000000000000000000000000000000" ||
		b.InitialSequence < 1 || b.InitialSequence >= MaxJournalRecords-3 ||
		!hexToken(b.InitialJournalSHA256, 64) ||
		!disjoint(b.Config.SourceDir, b.Config.DestinationDir) ||
		!journalDisjoint(b.JournalDir, b.Config) ||
		CheckProtectedKeyLocation(b.KeyDir, b.JournalDir, b.Config.SourceDir, b.Config.DestinationDir) != nil {
		return ErrJournalInvalid
	}
	for _, p := range []string{b.JournalDir, b.KeyDir, b.Config.DestinationDir} {
		if !disjoint(b.Target.Directory, p) || !disjoint(b.Target.InstallDir, p) {
			return ErrJournalPath
		}
	}
	return nil
}

// JournalProof binds the full canonical state, not just the sequence number.
// This detects same-sequence substitution and accidental rollback. As with
// the schedule journal, the local owner/administrator remains trusted.
func JournalProof(s JournalState) string {
	raw, err := json.Marshal(s)
	if err != nil {
		return ""
	}
	return eventDigest(raw)
}

type installedEvent struct {
	Version     int
	Sequence    uint64
	PreviousSHA string
	AtUTC       time.Time
	Kind        string
	Binding     *InstalledBinding `json:",omitempty"`
	Occurrence  *Occurrence       `json:",omitempty"`
	JournalSeq  uint64            `json:",omitempty"`
	JournalSHA  string            `json:",omitempty"`
}

func applyInstalled(s InstalledState, previous string, e installedEvent) (InstalledState, error) {
	bad := func() (InstalledState, error) { return InstalledState{}, ErrJournalInvalid }
	if e.Version != 1 || e.Sequence != s.Sequence+1 || e.Sequence > MaxJournalRecords ||
		e.PreviousSHA != previous || !utcSecond(e.AtUTC) || e.AtUTC.Before(s.LastUTC) {
		return bad()
	}
	if s.Sequence == 0 {
		if e.Kind != "arm" || e.Binding == nil || e.Binding.Validate() != nil || e.Occurrence != nil || e.JournalSeq != 0 || e.JournalSHA != "" {
			return bad()
		}
		s.Binding = *e.Binding
		s.JournalSequence, s.JournalSHA256 = e.Binding.InitialSequence, e.Binding.InitialJournalSHA256
		s.NextDueUTC = e.Binding.Config.NextDueUTC
	} else {
		if e.Binding != nil || e.Occurrence == nil || e.Occurrence.Validate() != nil {
			return bad()
		}
		o, c := *e.Occurrence, s.Binding.Config
		if o.InstallationID != c.InstallationID || o.DataID != c.DataID || o.Revision != c.Revision ||
			o.Mode != c.Mode || filepath.Dir(o.ArchivePath) != c.DestinationDir {
			return bad()
		}
		switch e.Kind {
		case "intent":
			if s.Pending != nil || e.JournalSeq != 0 || e.JournalSHA != "" ||
				e.Sequence >= MaxJournalRecords || s.JournalSequence >= MaxJournalRecords-3 {
				return bad()
			}
			c.NextDueUTC = s.NextDueUTC
			d, err := Plan(c, e.AtUTC, nil)
			if err != nil || d.Kind != PlanRun || d.Occurrence != o {
				return bad()
			}
			s.Pending = &o
		case "verified":
			if s.Pending == nil || *s.Pending != o || !hexToken(e.JournalSHA, 64) {
				return bad()
			}
			if e.JournalSeq != s.JournalSequence+3 || e.JournalSHA == s.JournalSHA256 {
				return bad()
			}
			s.JournalSequence, s.JournalSHA256 = e.JournalSeq, e.JournalSHA
			s.NextDueUTC = o.DueUTC.Add(c.Interval)
			s.Pending = nil
		default:
			return bad()
		}
	}
	s.Sequence, s.LastUTC = e.Sequence, e.AtUTC
	return s, nil
}

// InstalledSession exists only inside WithInstalled. Intent is durable
// before any backup effect; an incomplete intent is never resumed.
type InstalledSession struct {
	mu               sync.Mutex
	state            InstalledState
	prev             string
	dir              string
	closed, poisoned bool
}

func (s *InstalledSession) State() InstalledState {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.state
	if out.Pending != nil {
		p := *out.Pending
		out.Pending = &p
	}
	return out
}

func (s *InstalledSession) commit(ctx context.Context, e installedEvent, now time.Time) error {
	if ctx == nil || s.closed || s.poisoned || now.IsZero() {
		return ErrInstalledReview
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	e.Version, e.Sequence, e.PreviousSHA, e.AtUTC = 1, s.state.Sequence+1, s.prev, now.UTC().Truncate(time.Second)
	next, err := applyInstalled(s.state, s.prev, e)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(e)
	if err != nil || len(raw) > maxJournalRecordBytes {
		return ErrJournalInvalid
	}
	if err = (&Journal{dir: s.dir}).append(ctx, e.Sequence, raw); err != nil {
		s.poisoned = true
		return errors.Join(ErrInstalledReview, ErrJournalUncertain, err)
	}
	s.state, s.prev = next, eventDigest(raw)
	return nil
}

func (s *InstalledSession) Intent(ctx context.Context, o Occurrence, now time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.commit(ctx, installedEvent{Kind: "intent", Occurrence: &o}, now)
}

// Finish is called only by the trusted backup adapter after independently
// checking the exact schedule state and its verified receipt.
func (s *InstalledSession) Finish(ctx context.Context, o Occurrence, journal JournalState, now time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := journal.Config
	c.NextDueUTC = s.state.Binding.Config.NextDueUTC
	if c != s.state.Binding.Config || journal.Current != nil || len(journal.History) == 0 ||
		!journal.Config.NextDueUTC.Equal(o.DueUTC.Add(c.Interval)) {
		return ErrInstalledReview
	}
	last := journal.History[len(journal.History)-1]
	if last.Status != Verified || last.Occurrence != o || last.Receipt == nil || !last.Receipt.ValidFor(o) {
		return ErrInstalledReview
	}
	return s.commit(ctx, installedEvent{Kind: "verified", Occurrence: &o, JournalSeq: journal.Sequence, JournalSHA: JournalProof(journal)}, now)
}

func loadInstalled(ctx context.Context, t InstalledTarget) (*InstalledSession, error) {
	d, err := os.Open(t.Directory)
	if err != nil {
		return nil, ErrJournalPath
	}
	entries, readErr := d.ReadDir(MaxJournalRecords + 2)
	closeErr := d.Close()
	if (readErr != nil && !errors.Is(readErr, io.EOF)) || closeErr != nil || len(entries) > MaxJournalRecords+1 {
		return nil, ErrJournalInvalid
	}
	var names []string
	lockSeen := false
	for _, entry := range entries {
		name := entry.Name()
		if name == "core.lock" {
			lockSeen = true
		} else if _, ok := recordSequence(name); ok && entry.Type().IsRegular() {
			names = append(names, name)
		} else {
			// Even a stranded temporary record is evidence requiring review.
			return nil, ErrInstalledReview
		}
	}
	if !lockSeen || len(names) == 0 {
		return nil, ErrJournalInvalid
	}
	sort.Strings(names)
	s := &InstalledSession{dir: t.Directory}
	for i, name := range names {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if name != recordName(uint64(i+1)) {
			return nil, ErrJournalInvalid
		}
		f, err := checkedRecord(filepath.Join(t.Directory, name))
		if err != nil {
			return nil, err
		}
		raw, err := io.ReadAll(io.LimitReader(f, maxJournalRecordBytes+1))
		closeErr := f.Close()
		var e installedEvent
		if err != nil || closeErr != nil || len(raw) > maxJournalRecordBytes || json.Unmarshal(raw, &e) != nil {
			return nil, ErrJournalInvalid
		}
		canonical, err := json.Marshal(e)
		if err != nil || !bytes.Equal(raw, canonical) {
			return nil, ErrJournalInvalid
		}
		s.state, err = applyInstalled(s.state, s.prev, e)
		if err != nil || s.state.Binding.Target != t {
			return nil, ErrJournalInvalid
		}
		s.prev = eventDigest(raw)
	}
	return s, nil
}

// CreateInstalled never adopts/replaces a prior or incomplete directory.
// The caller must have independently verified the schedule and key first.
func CreateInstalled(ctx context.Context, b InstalledBinding, now time.Time) error {
	if ctx == nil || b.Validate() != nil || now.IsZero() {
		return ErrJournalInvalid
	}
	t := b.Target
	if err := ctx.Err(); err != nil {
		return err
	}
	if checkedDirectory(t.InstallDir, false) != nil || checkedDirectory(filepath.Dir(t.Directory), false) != nil {
		return ErrJournalPath
	}
	if _, err := os.Lstat(t.Directory); err == nil {
		return ErrJournalExists
	} else if !errors.Is(err, os.ErrNotExist) {
		return ErrJournalPath
	}
	if err := nativeJournalMkdir(t.Directory); err != nil {
		return err
	}
	if checkedDirectory(t.Directory, true) != nil {
		return ErrJournalPath
	}
	if err := prepareJournalLock(t.Directory); err != nil {
		return err
	}
	lock, err := instance.Acquire(t.Directory)
	if err != nil {
		return err
	}
	defer lock.Close()
	f, err := checkedRecord(filepath.Join(t.Directory, "core.lock"))
	if err != nil {
		return err
	}
	f.Close()
	s := &InstalledSession{dir: t.Directory}
	return s.commit(ctx, installedEvent{Kind: "arm", Binding: &b}, now)
}

func WithInstalled(ctx context.Context, t InstalledTarget, use func(*InstalledSession) error) error {
	if ctx == nil || use == nil || t.Validate() != nil {
		return ErrJournalInvalid
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if checkedDirectory(t.Directory, true) != nil || checkedDirectory(t.InstallDir, false) != nil {
		return ErrJournalPath
	}
	// An absent/incomplete record must never become armed on startup.
	for _, name := range []string{recordName(1), "core.lock"} {
		f, err := checkedRecord(filepath.Join(t.Directory, name))
		if err != nil {
			return err
		}
		f.Close()
	}
	lock, err := instance.Acquire(t.Directory)
	if err != nil {
		return err
	}
	defer lock.Close()
	s, err := loadInstalled(ctx, t)
	if err != nil {
		return err
	}
	defer func() { s.mu.Lock(); s.closed = true; s.mu.Unlock() }()
	return use(s)
}
