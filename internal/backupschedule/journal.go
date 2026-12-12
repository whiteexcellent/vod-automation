package backupschedule

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"
)

var (
	ErrJournalInvalid   = errors.New("invalid or corrupt backup schedule journal")
	ErrJournalConflict  = errors.New("backup schedule journal revision or occurrence conflict")
	ErrJournalUncertain = errors.New("backup schedule journal commit uncertain; reopen and reconcile")
	ErrJournalLimit     = errors.New("backup schedule journal history limit reached")
	ErrNotDue           = errors.New("backup schedule is disabled or not due")
)

const (
	MaxJournalRecords           = 4096
	maxJournalRecordBytes       = 16 << 10
	MaxCiphertextBytes    int64 = 513 << 30
)

// Receipt binds a single prepared encrypted publication. It contains only
// local evidence, not key bytes, credentials, or user-authored manifest data.
// The backup adapter must obtain SourceDataID from the exact private source
// snapshot, and hash the same authenticated ciphertext/manifest it publishes.
type Receipt struct {
	OccurrenceID     string
	SourceDataID     string
	CiphertextBytes  int64
	CiphertextSHA256 string
	ManifestSHA256   string
}

func (r Receipt) ValidFor(o Occurrence) bool {
	return o.valid() && r.OccurrenceID == o.ID && r.SourceDataID == o.DataID &&
		r.CiphertextBytes >= 134 && r.CiphertextBytes <= MaxCiphertextBytes &&
		hexToken(r.CiphertextSHA256, 64) && hexToken(r.ManifestSHA256, 64)
}

type RunStatus string

const (
	Running     RunStatus = "running"
	Prepared    RunStatus = "prepared"
	NeedsReview RunStatus = "needs_review"
	Verified    RunStatus = "verified"
	Abandoned   RunStatus = "abandoned"
)

type ReviewReason string

const (
	MissingReceipt     ReviewReason = "missing_receipt"
	MissingArchive     ReviewReason = "missing_archive"
	VerificationFailed ReviewReason = "verification_failed"
	ProofMismatch      ReviewReason = "proof_mismatch"
	KeyUnavailable     ReviewReason = "key_unavailable"
)

func (r ReviewReason) valid() bool {
	return r == MissingReceipt || r == MissingArchive || r == VerificationFailed || r == ProofMismatch || r == KeyUnavailable
}

type RunRecord struct {
	Occurrence Occurrence
	Status     RunStatus
	Receipt    *Receipt `json:",omitempty"`
	StartedUTC time.Time
	UpdatedUTC time.Time
	Reason     ReviewReason `json:",omitempty"`
}

type JournalState struct {
	Sequence uint64
	Config   Config
	LastUTC  time.Time
	Current  *RunRecord
	History  []RunRecord
}

func (r RunRecord) clone() RunRecord {
	if r.Receipt != nil {
		p := *r.Receipt
		r.Receipt = &p
	}
	return r
}

func (s JournalState) clone() JournalState {
	if s.Current != nil {
		r := s.Current.clone()
		s.Current = &r
	}
	s.History = append([]RunRecord(nil), s.History...)
	for i := range s.History {
		s.History[i] = s.History[i].clone()
	}
	return s
}

// Only one bounded canonical event is appended per transition. PreviousSHA
// detects accidental edits, reordering and holes, not malicious rollback by a
// privileged local account. The directory must be independently protected.
type journalEvent struct {
	Version      int
	Sequence     uint64
	PreviousSHA  string
	AtUTC        time.Time
	Kind         string
	Config       *Config      `json:",omitempty"`
	Occurrence   *Occurrence  `json:",omitempty"`
	FollowingDue *time.Time   `json:",omitempty"`
	Receipt      *Receipt     `json:",omitempty"`
	Reason       ReviewReason `json:",omitempty"`
}

func validJournalConfig(c Config) bool {
	// A disabled journal still binds a fully specified config/installation.
	c.Enabled = true
	return c.Validate() == nil
}

func eventDigest(raw []byte) string {
	h := sha256.Sum256(raw)
	return hex.EncodeToString(h[:])
}

func encodeJournalEvent(e journalEvent) ([]byte, error) {
	raw, err := json.Marshal(e)
	if err != nil || len(raw) == 0 || len(raw) > maxJournalRecordBytes {
		return nil, ErrJournalInvalid
	}
	return raw, nil
}

func decodeJournalEvent(raw []byte) (journalEvent, error) {
	var e journalEvent
	if len(raw) == 0 || len(raw) > maxJournalRecordBytes || json.Unmarshal(raw, &e) != nil {
		return e, ErrJournalInvalid
	}
	canonical, err := encodeJournalEvent(e)
	if err != nil || !bytes.Equal(raw, canonical) {
		return e, ErrJournalInvalid
	}
	return e, nil
}

func applyJournalEvent(s JournalState, previous string, e journalEvent) (JournalState, error) {
	invalid := func() (JournalState, error) { return JournalState{}, ErrJournalInvalid }
	if e.Version != 1 || e.Sequence != s.Sequence+1 || e.Sequence > MaxJournalRecords || e.PreviousSHA != previous || !utcSecond(e.AtUTC) || e.AtUTC.Before(s.LastUTC) {
		return invalid()
	}
	// Check exact payload shape for each transition. No ignored data or
	// patch metadata can enter the durable journal.
	configOnly := e.Config != nil && e.Occurrence == nil && e.FollowingDue == nil && e.Receipt == nil && e.Reason == ""
	if s.Sequence == 0 {
		if e.Kind != "init" || !configOnly || !validJournalConfig(*e.Config) {
			return invalid()
		}
		s.Config = *e.Config
	} else {
		switch e.Kind {
		case "configure":
			if !configOnly || s.Current != nil || !validJournalConfig(*e.Config) || e.Config.InstallationID != s.Config.InstallationID || s.Config.Revision == ^uint64(0) || e.Config.Revision != s.Config.Revision+1 {
				return invalid()
			}
			s.Config = *e.Config
		case "begin":
			if e.Config != nil || e.Occurrence == nil || e.FollowingDue == nil || e.Receipt != nil || e.Reason != "" || s.Current != nil || e.Sequence > MaxJournalRecords-3 {
				return invalid()
			}
			d, err := Plan(s.Config, e.AtUTC, nil)
			if err != nil || d.Kind != PlanRun || *e.Occurrence != d.Occurrence || !e.FollowingDue.Equal(d.FollowingDue) || !utcSecond(*e.FollowingDue) {
				return invalid()
			}
			s.Config.NextDueUTC = *e.FollowingDue
			s.Current = &RunRecord{Occurrence: *e.Occurrence, Status: Running, StartedUTC: e.AtUTC, UpdatedUTC: e.AtUTC}
		case "prepare", "verify", "review", "abandon":
			if e.Config != nil || e.Occurrence == nil || e.FollowingDue != nil || s.Current == nil || *e.Occurrence != s.Current.Occurrence {
				return invalid()
			}
			r := s.Current.clone()
			r.UpdatedUTC = e.AtUTC
			switch e.Kind {
			case "prepare":
				if r.Status != Running || r.Receipt != nil || e.Receipt == nil || !e.Receipt.ValidFor(r.Occurrence) || e.Reason != "" {
					return invalid()
				}
				p := *e.Receipt
				r.Receipt = &p
				r.Status = Prepared
			case "verify":
				if (r.Status != Prepared && r.Status != NeedsReview) || r.Receipt == nil || e.Receipt == nil || *r.Receipt != *e.Receipt || e.Reason != "" {
					return invalid()
				}
				r.Status = Verified
				r.Reason = ""
				s.History = append(s.History, r)
				s.Current = nil
			case "review":
				if (r.Status != Running && r.Status != Prepared) || e.Receipt != nil || !e.Reason.valid() || (r.Receipt == nil) != (e.Reason == MissingReceipt) {
					return invalid()
				}
				r.Status = NeedsReview
				r.Reason = e.Reason
			case "abandon":
				// This is an explicit operator decision, not proof of absence,
				// deletion, a verified backup, or permission to retry this ID.
				if r.Status != NeedsReview || e.Receipt != nil || !e.Reason.valid() || e.Reason != r.Reason {
					return invalid()
				}
				r.Status = Abandoned
				s.History = append(s.History, r)
				s.Current = nil
			}
			if e.Kind != "verify" && e.Kind != "abandon" {
				s.Current = &r
			}
		default:
			return invalid()
		}
	}
	s.Sequence = e.Sequence
	s.LastUTC = e.AtUTC
	return s, nil
}

// Session is valid only within Journal.WithSession. It holds the journal's
// native exclusive lock across preparation, publication and verification.
// All mutation methods use the exact prior sequence and occurrence.
type Session struct {
	mu                  sync.Mutex
	state               JournalState
	previous            string
	appendRecord        func(context.Context, uint64, []byte) error
	validateConfig      func(Config) error
	validateDestination func(Config) error
	closed, poisoned    bool
}

func (s *Session) usable(ctx context.Context) error {
	if ctx == nil || s.closed {
		return ErrJournalInvalid
	}
	if s.poisoned {
		return ErrJournalUncertain
	}
	return ctx.Err()
}

func (s *Session) Snapshot(ctx context.Context) (JournalState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.usable(ctx); err != nil {
		return JournalState{}, err
	}
	return s.state.clone(), nil
}

// CheckPaths revalidates the native paths under the same journal lock used
// for admission. Reconciliation requires only the destination: the original
// source may have been lost. Neither check creates directories or files.
func (s *Session) CheckPaths(ctx context.Context, expected uint64, includeSource bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.usable(ctx); err != nil {
		return err
	}
	if expected != s.state.Sequence {
		return ErrJournalConflict
	}
	check := s.validateDestination
	if includeSource {
		check = s.validateConfig
	}
	if check == nil {
		return ErrJournalInvalid
	}
	if err := check(s.state.Config); err != nil {
		return err
	}
	return ctx.Err()
}

func (s *Session) commit(ctx context.Context, expected uint64, now time.Time, e journalEvent) (JournalState, error) {
	if err := s.usable(ctx); err != nil {
		return JournalState{}, err
	}
	if expected != s.state.Sequence {
		return JournalState{}, ErrJournalConflict
	}
	if expected >= MaxJournalRecords {
		return JournalState{}, ErrJournalLimit
	}
	e.Version = 1
	e.Sequence = expected + 1
	e.PreviousSHA = s.previous
	e.AtUTC = now.UTC().Truncate(time.Second)
	if now.IsZero() || e.AtUTC.Before(s.state.LastUTC) {
		return JournalState{}, ErrJournalConflict
	}
	next, err := applyJournalEvent(s.state.clone(), s.previous, e)
	if err != nil {
		return JournalState{}, ErrJournalConflict
	}
	raw, err := encodeJournalEvent(e)
	if err != nil {
		return JournalState{}, err
	}
	if err = s.appendRecord(ctx, e.Sequence, raw); err != nil {
		// A write error may occur after the record reached the final name.
		// Never allow this session to make another effect on an uncertain base.
		s.poisoned = true
		return JournalState{}, fmt.Errorf("%w: %w", ErrJournalUncertain, err)
	}
	s.state = next
	s.previous = eventDigest(raw)
	return next.clone(), nil
}

func (s *Session) Configure(ctx context.Context, expected uint64, c Config, now time.Time) (JournalState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.usable(ctx); err != nil {
		return JournalState{}, err
	}
	if expected != s.state.Sequence || s.state.Current != nil {
		return JournalState{}, ErrJournalConflict
	}
	if s.validateConfig != nil {
		if err := s.validateConfig(c); err != nil {
			return JournalState{}, err
		}
	}
	return s.commit(ctx, expected, now, journalEvent{Kind: "configure", Config: &c})
}

// Begin commits occurrence identity and advances the cursor in one event.
// Running is a one-shot admission; a reopened running record is uncertain,
// never an instruction to begin the backup again.
func (s *Session) Begin(ctx context.Context, expected uint64, now time.Time) (JournalState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.usable(ctx); err != nil {
		return JournalState{}, err
	}
	if expected != s.state.Sequence || s.state.Current != nil {
		return JournalState{}, ErrJournalConflict
	}
	if now.IsZero() || now.UTC().Truncate(time.Second).Before(s.state.LastUTC) {
		return JournalState{}, ErrJournalConflict
	}
	if expected >= MaxJournalRecords-3 {
		return JournalState{}, ErrJournalLimit
	}
	d, err := Plan(s.state.Config, now.UTC().Truncate(time.Second), nil)
	if err != nil {
		return JournalState{}, err
	}
	if d.Kind != PlanRun {
		return JournalState{}, ErrNotDue
	}
	return s.commit(ctx, expected, now, journalEvent{Kind: "begin", Occurrence: &d.Occurrence, FollowingDue: &d.FollowingDue})
}

func (s *Session) Prepare(ctx context.Context, expected uint64, occurrenceID string, p Receipt, now time.Time) (JournalState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state.Current == nil || s.state.Current.Occurrence.ID != occurrenceID {
		return JournalState{}, ErrJournalConflict
	}
	o := s.state.Current.Occurrence
	return s.commit(ctx, expected, now, journalEvent{Kind: "prepare", Occurrence: &o, Receipt: &p})
}

// Complete is for a trusted backup adapter only, after authenticating the
// exact final path and matching every prepared proof field. It cannot by
// itself verify a filesystem or key. A supplied receipt is not a bearer grant.
func (s *Session) Complete(ctx context.Context, expected uint64, occurrenceID string, observed Receipt, now time.Time) (JournalState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state.Current == nil || s.state.Current.Occurrence.ID != occurrenceID {
		return JournalState{}, ErrJournalConflict
	}
	o := s.state.Current.Occurrence
	return s.commit(ctx, expected, now, journalEvent{Kind: "verify", Occurrence: &o, Receipt: &observed})
}

func (s *Session) MarkReview(ctx context.Context, expected uint64, occurrenceID string, reason ReviewReason, now time.Time) (JournalState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state.Current == nil || s.state.Current.Occurrence.ID != occurrenceID {
		return JournalState{}, ErrJournalConflict
	}
	o := s.state.Current.Occurrence
	return s.commit(ctx, expected, now, journalEvent{Kind: "review", Occurrence: &o, Reason: reason})
}

// AbandonReview is an explicitly authorized terminal acknowledgment of a
// reviewed failure. It preserves the receipt and reason in immutable history,
// never changes the next due cursor, and never touches an archive or source.
// Do not call it automatically on missing files, cancellation or key loss.
func (s *Session) AbandonReview(ctx context.Context, expected uint64, occurrenceID string, reason ReviewReason, now time.Time) (JournalState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state.Current == nil || s.state.Current.Occurrence.ID != occurrenceID {
		return JournalState{}, ErrJournalConflict
	}
	o := s.state.Current.Occurrence
	return s.commit(ctx, expected, now, journalEvent{Kind: "abandon", Occurrence: &o, Reason: reason})
}
