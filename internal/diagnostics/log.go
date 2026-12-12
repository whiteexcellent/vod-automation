// Package diagnostics records only closed, structured event vocabulary.
// It deliberately has no adapter for arbitrary log messages or error strings.
package diagnostics

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"math"
	"sync"
	"time"
)

const (
	MaxSegments         = 8
	MaxEventsPerSegment = 128
	MaxEvents           = MaxSegments * MaxEventsPerSegment
	MaxSnapshotBytes    = 256 << 10
	MaxEventAge         = 24 * time.Hour
)

var (
	ErrInvalid     = errors.New("invalid diagnostics input")
	ErrUnavailable = errors.New("diagnostics storage unavailable")
	ErrQuota       = errors.New("diagnostics storage limit reached")
	ErrCollision   = errors.New("diagnostics destination already exists")
	ErrIO          = errors.New("diagnostics storage operation failed")
	ErrCleanup     = errors.New("diagnostics staging cleanup not confirmed")
	ErrDurability  = errors.New("diagnostics directory durability not confirmed")
	ErrBusy        = errors.New("diagnostics export already in progress")
	ErrClosed      = errors.New("diagnostics exporter closed")
)

// Operation and Code are numeric closed enums. No string parser, arbitrary
// attributes, filenames, provider identity, message, error or URL is accepted.
type Operation uint8

const (
	Core Operation = iota + 1
	Queue
	Media
	Workflow
	Archive
	Backup
	Restore
	Remote
	Update
	Authentication
	Provider
)

var operationNames = [...]string{"", "core", "queue", "media", "workflow", "archive", "backup", "restore", "remote", "update", "authentication", "provider"}

type Code uint8

const (
	Started Code = iota + 1
	Completed
	Rejected
	Unavailable
	Interrupted
	RetryScheduled
	Failed
	IntegrityMismatch
	QuotaExceeded
	NeedsReview
)

var codeNames = [...]string{"", "started", "completed", "rejected", "unavailable", "interrupted", "retry_scheduled", "failed", "integrity_mismatch", "quota_exceeded", "needs_review"}

func (op Operation) valid() bool { return op > 0 && int(op) < len(operationNames) }
func (code Code) valid() bool    { return code > 0 && int(code) < len(codeNames) }

// Correlation is an optional process-generated random nonce, never an actual
// job, account, installation, user, provider or media identifier. No public
// constructor accepts caller-provided bytes or strings. Zero means absent.
type Correlation struct{ nonce [16]byte }

func NewCorrelation() (Correlation, error) {
	var c Correlation
	if _, err := rand.Read(c.nonce[:]); err != nil || c == (Correlation{}) {
		return Correlation{}, ErrUnavailable
	}
	return c, nil
}

type OperationMask uint16

const AllOperations OperationMask = (1 << (len(operationNames) - 1)) - 1

func Mask(op Operation) OperationMask {
	if !op.valid() {
		return 0
	}
	return 1 << (op - 1)
}

type Config struct {
	Segments         int
	EventsPerSegment int
}

// Log is process-local and deliberately does not persist raw events. Rotation
// clears an entire oldest segment; there is no background I/O or goroutine.
type Log struct {
	mu         sync.Mutex
	segments   [][]entry
	active     int
	perSegment int
	sequence   uint64
	evicted    uint64
}

type entry struct {
	seq         uint64
	at          time.Time
	op          Operation
	code        Code
	correlation Correlation
}

func New(cfg Config) (*Log, error) {
	if cfg == (Config{}) {
		cfg = Config{Segments: 4, EventsPerSegment: 64}
	}
	if cfg.Segments < 1 || cfg.Segments > MaxSegments || cfg.EventsPerSegment < 1 || cfg.EventsPerSegment > MaxEventsPerSegment {
		return nil, ErrInvalid
	}
	l := &Log{segments: make([][]entry, cfg.Segments), perSegment: cfg.EventsPerSegment}
	for i := range l.segments {
		l.segments[i] = make([]entry, 0, cfg.EventsPerSegment)
	}
	return l, nil
}

// Record copies only enum values and an opaque correlation; timestamp and
// sequence are assigned here. Invalid enums fail without altering the log.
func (l *Log) Record(op Operation, code Code, c Correlation) error {
	if l == nil || !op.valid() || !code.valid() {
		return ErrInvalid
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.segments) == 0 || l.sequence == math.MaxUint64 {
		return ErrUnavailable
	}
	now := time.Now()
	l.pruneLocked(now)
	if len(l.segments[l.active]) == l.perSegment {
		l.active = (l.active + 1) % len(l.segments)
		l.evicted += uint64(len(l.segments[l.active]))
		clear(l.segments[l.active])
		l.segments[l.active] = l.segments[l.active][:0]
	}
	l.sequence++
	l.segments[l.active] = append(l.segments[l.active], entry{seq: l.sequence, at: now, op: op, code: code, correlation: c})
	return nil
}

// Enforce age retention on access, using process-monotonic elapsed time.
// No worker or ticker is needed; an idle log is not physically cleared until
// its next access, and no expired event can be returned in a snapshot.
func (l *Log) pruneLocked(now time.Time) {
	for i, segment := range l.segments {
		n := 0
		for n < len(segment) && now.Sub(segment[n].at) >= MaxEventAge {
			n++
		}
		if n > 0 {
			copy(segment, segment[n:])
			clear(segment[len(segment)-n:])
			l.segments[i] = segment[:len(segment)-n]
			l.evicted += uint64(n)
		}
	}
}

// Stats contains only process-local retention counters. It is not included in
// support exports, because unselected operations should not be disclosed.
type Stats struct {
	Retained int
	Evicted  uint64
}

func (l *Log) Stats() Stats {
	if l == nil {
		return Stats{}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.pruneLocked(time.Now())
	s := Stats{Evicted: l.evicted}
	for _, segment := range l.segments {
		s.Retained += len(segment)
	}
	return s
}

// Selection is mandatory and explicit. Zero, unknown operation bits and
// out-of-range event counts fail closed. Correlations are excluded by default.
type Selection struct {
	Operations         OperationMask
	MaxEvents          int
	IncludeCorrelation bool
}

func (s Selection) valid() bool {
	return s.Operations != 0 && s.Operations&^AllOperations == 0 && s.MaxEvents >= 1 && s.MaxEvents <= MaxEvents
}

// Event and Snapshot are detached views. Export accepts a Log and Selection,
// not arbitrary Snapshot/Event values, so callers cannot inject text through
// these serializable output types.
type Event struct {
	Sequence    uint64 `json:"sequence"`
	TimeUTC     string `json:"time_utc"`
	Operation   string `json:"operation"`
	Code        string `json:"code"`
	Correlation string `json:"correlation,omitempty"`
}

type Snapshot struct {
	Version             int      `json:"version"`
	Operations          []string `json:"operations"`
	IncludesCorrelation bool     `json:"includes_correlation"`
	Truncated           bool     `json:"truncated"`
	Events              []Event  `json:"events"`
}

// Snapshot returns the newest matching retained events in sequence order.
// Truncated refers only to retained selected events omitted by MaxEvents;
// older rotated-away events are not represented and cannot be reconstructed.
func (l *Log) Snapshot(s Selection) (Snapshot, error) {
	if l == nil || !s.valid() {
		return Snapshot{}, ErrInvalid
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.segments) == 0 {
		return Snapshot{}, ErrUnavailable
	}
	l.pruneLocked(time.Now())
	out := Snapshot{Version: 1, IncludesCorrelation: s.IncludeCorrelation, Events: make([]Event, 0, s.MaxEvents)}
	for i := 1; i < len(operationNames); i++ {
		if s.Operations&Mask(Operation(i)) != 0 {
			out.Operations = append(out.Operations, operationNames[i])
		}
	}
	// Walk newest to oldest so we never allocate more than requested.
	for i := 0; i < len(l.segments); i++ {
		segment := l.segments[(l.active+len(l.segments)-i)%len(l.segments)]
		for j := len(segment) - 1; j >= 0; j-- {
			e := segment[j]
			if s.Operations&Mask(e.op) == 0 {
				continue
			}
			if len(out.Events) == s.MaxEvents {
				out.Truncated = true
				break
			}
			item := Event{Sequence: e.seq, TimeUTC: e.at.UTC().Format(time.RFC3339Nano), Operation: operationNames[e.op], Code: codeNames[e.code]}
			if s.IncludeCorrelation && e.correlation != (Correlation{}) {
				item.Correlation = hex.EncodeToString(e.correlation.nonce[:])
			}
			out.Events = append(out.Events, item)
		}
		if out.Truncated {
			break
		}
	}
	for a, b := 0, len(out.Events)-1; a < b; a, b = a+1, b-1 {
		out.Events[a], out.Events[b] = out.Events[b], out.Events[a]
	}
	return out, nil
}
