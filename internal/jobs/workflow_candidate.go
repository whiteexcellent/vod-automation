package jobs

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strconv"
	"time"
)

// These bounded local records contain only an exact signed stream interval,
// never a source URL, provider discovery result or upload authorization.
// Portable backups deliberately omit this namespace.
const workflowCandidatePrefix = "workflow_candidate_v1:"

// A separate local receipt distinguishes an attached workflow from an older
// explicit signed workflow even if the interval candidate is later missing.
// Portable backups omit both operational workflows and these settings.
const workflowCandidateAttachmentPrefix = "workflow_candidate_attachment_v1:"
const maxWorkflowCandidates = 10000
const maxWorkflowCandidateBytes = 1024

const (
	WorkflowCandidateWaiting  = "waiting_source"
	WorkflowCandidateAttached = "attached"
	// Review is a derived read-time state, never persisted as authority.
	WorkflowCandidateReview = "needs_review"
)

type WorkflowCandidate struct {
	ID            string    `json:"id"`
	Revision      int64     `json:"revision"`
	State         string    `json:"state"`
	ChannelID     string    `json:"channel_id"`
	BroadcasterID string    `json:"broadcaster_id"`
	Start         time.Time `json:"start"`
	End           time.Time `json:"end"`
	WorkflowID    string    `json:"workflow_id,omitempty"`
}

type WorkflowCandidateRef struct {
	ID       string
	Revision int64
}

func (r WorkflowCandidateRef) valid() bool {
	return channelArchiveHex(r.ID, 32) && r.Revision > 0
}

func candidateIntervalValid(c WorkflowCandidate) bool {
	n, err := strconv.ParseInt(c.BroadcasterID, 10, 64)
	return validChannelID(c.ChannelID) && err == nil && n > 0 && strconv.FormatInt(n, 10) == c.BroadcasterID &&
		c.Start.UTC().Year() >= 2000 && c.End.UTC().Year() <= 2100 && c.End.After(c.Start) && c.End.Sub(c.Start) <= 7*24*time.Hour
}

func workflowCandidateID(ctx context.Context, q channelArchiveQueryer, c WorkflowCandidate) (string, error) {
	if !candidateIntervalValid(c) {
		return "", ErrInvalid
	}
	// A portable restore generates a new data_id_v1; stale pre-restore
	// candidate IDs and revisions cannot authorize new attachments.
	var dataID string
	if err := q.QueryRowContext(ctx, "SELECT value FROM settings WHERE key='data_id_v1' AND typeof(value)='text' AND length(CAST(value AS BLOB))=32").Scan(&dataID); err != nil {
		return "", err
	}
	if !validChannelID(dataID) {
		return "", ErrConflict
	}
	raw, _ := json.Marshal([]string{"workflow_candidate_v1", dataID, c.ChannelID, c.BroadcasterID, c.Start.UTC().Format(time.RFC3339Nano), c.End.UTC().Format(time.RFC3339Nano)})
	digest := sha256.Sum256(raw)
	return hex.EncodeToString(digest[:]), nil
}

func loadWorkflowCandidate(ctx context.Context, q channelArchiveQueryer, id string) (WorkflowCandidate, error) {
	var c WorkflowCandidate
	if !channelArchiveHex(id, 32) {
		return c, ErrInvalid
	}
	var raw string
	err := q.QueryRowContext(ctx, `SELECT CASE WHEN typeof(value)='text' AND length(CAST(value AS BLOB))<=? THEN value ELSE '' END FROM settings WHERE key=?`, maxWorkflowCandidateBytes, workflowCandidatePrefix+id).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return c, ErrNotFound
	}
	if err != nil {
		return c, err
	}
	if json.Unmarshal([]byte(raw), &c) != nil || c.ID != id || !candidateIntervalValid(c) || c.Start.Location() != time.UTC || c.End.Location() != time.UTC ||
		!(c.Revision == 1 && c.State == WorkflowCandidateWaiting && c.WorkflowID == "" || c.Revision == 2 && c.State == WorkflowCandidateAttached && validChannelID(c.WorkflowID)) {
		return WorkflowCandidate{}, ErrConflict
	}
	canonical, err := json.Marshal(c)
	if err != nil || !bytes.Equal(canonical, []byte(raw)) {
		return WorkflowCandidate{}, ErrConflict
	}
	expected, err := workflowCandidateID(ctx, q, c)
	if err != nil {
		return WorkflowCandidate{}, err
	}
	if expected != id {
		return WorkflowCandidate{}, ErrConflict
	}
	return c, nil
}

func workflowCandidateChannel(ctx context.Context, q channelArchiveQueryer, c WorkflowCandidate) (Channel, error) {
	ch, err := scanChannel(q.QueryRowContext(ctx, channelSelect+" WHERE c.platform='kick' AND c.id=?", c.ChannelID))
	if errors.Is(err, ErrNotFound) || err == nil && ch.BroadcasterID != c.BroadcasterID {
		return Channel{}, ErrConflict
	}
	return ch, err
}

func candidateMatchesSpec(c WorkflowCandidate, ch Channel, spec WorkflowSpec) bool {
	return c.ChannelID == ch.ID && spec.Channel == ch.Slug && c.BroadcasterID == ch.BroadcasterID &&
		spec.StreamBroadcasterID == c.BroadcasterID && spec.Start.Equal(c.Start) && spec.End.Equal(c.End)
}

func candidateLinkedWorkflow(ctx context.Context, q channelArchiveQueryer, c WorkflowCandidate) (Workflow, error) {
	if c.State != WorkflowCandidateAttached {
		return Workflow{}, ErrConflict
	}
	ch, err := workflowCandidateChannel(ctx, q, c)
	if err != nil {
		return Workflow{}, err
	}
	w, err := scanWorkflow(q.QueryRowContext(ctx, workflowSelect+" WHERE w.id=?", c.WorkflowID))
	if errors.Is(err, ErrNotFound) || err == nil && (w.ChannelID != c.ChannelID || !candidateMatchesSpec(c, ch, w.Spec)) {
		return Workflow{}, ErrConflict
	}
	return w, err
}

// WorkflowCandidateByInterval is a bounded read-only lookup. No candidate is
// manufactured from historical archive imports, restored chat or polling.
func (s *Store) WorkflowCandidateByInterval(ctx context.Context, channelID, broadcaster string, start, end time.Time) (WorkflowCandidate, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return WorkflowCandidate{}, err
	}
	defer tx.Rollback()
	c := WorkflowCandidate{ChannelID: channelID, BroadcasterID: broadcaster, Start: start.UTC(), End: end.UTC()}
	id, err := workflowCandidateID(ctx, tx, c)
	if err != nil {
		return WorkflowCandidate{}, err
	}
	c, err = loadWorkflowCandidate(ctx, tx, id)
	if err != nil {
		return WorkflowCandidate{}, err
	}
	if c.State == WorkflowCandidateAttached {
		if _, err = candidateLinkedWorkflow(ctx, tx, c); errors.Is(err, ErrConflict) {
			c.State = WorkflowCandidateReview
		} else if err != nil {
			return WorkflowCandidate{}, err
		}
		if c.State == WorkflowCandidateAttached {
			if err = checkWorkflowCandidateAttachment(ctx, tx, c); errors.Is(err, ErrConflict) {
				c.State = WorkflowCandidateReview
			} else if err != nil {
				return WorkflowCandidate{}, err
			}
		}
	}
	return c, tx.Commit()
}

// WorkflowCandidateForWorkflow validates the exact attached interval and its
// server-owned receipt in one read snapshot. NotFound is reserved for a
// historical explicit workflow without a candidate or attachment receipt.
func (s *Store) WorkflowCandidateForWorkflow(ctx context.Context, w Workflow) (WorkflowCandidate, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return WorkflowCandidate{}, err
	}
	defer tx.Rollback()
	var receipt string
	receiptErr := tx.QueryRowContext(ctx, "SELECT value FROM settings WHERE key=?", workflowCandidateAttachmentPrefix+w.ID).Scan(&receipt)
	if receiptErr != nil && !errors.Is(receiptErr, sql.ErrNoRows) {
		return WorkflowCandidate{}, receiptErr
	}
	if w.Spec.StreamBroadcasterID == "" {
		if receiptErr == nil {
			return WorkflowCandidate{}, ErrConflict
		}
		return WorkflowCandidate{}, ErrNotFound
	}
	id, err := workflowCandidateID(ctx, tx, WorkflowCandidate{ChannelID: w.ChannelID, BroadcasterID: w.Spec.StreamBroadcasterID, Start: w.Spec.Start, End: w.Spec.End})
	if err != nil || receiptErr == nil && receipt != id {
		return WorkflowCandidate{}, ErrConflict
	}
	c, err := loadWorkflowCandidate(ctx, tx, id)
	if errors.Is(err, ErrNotFound) && receiptErr == nil {
		return WorkflowCandidate{}, ErrConflict
	}
	if err != nil {
		return WorkflowCandidate{}, err
	}
	if c.State != WorkflowCandidateAttached || c.Revision != 2 || c.WorkflowID != w.ID {
		return WorkflowCandidate{}, ErrConflict
	}
	if _, err = candidateLinkedWorkflow(ctx, tx, c); err != nil {
		return WorkflowCandidate{}, err
	}
	return c, tx.Commit()
}

func recordWorkflowCandidateAttachment(ctx context.Context, tx *sql.Tx, c WorkflowCandidate) error {
	if c.State != WorkflowCandidateAttached || c.Revision != 2 || !validChannelID(c.WorkflowID) || !channelArchiveHex(c.ID, 32) {
		return ErrConflict
	}
	key := workflowCandidateAttachmentPrefix + c.WorkflowID
	if _, err := tx.ExecContext(ctx, "INSERT INTO settings(key,value) VALUES(?,?) ON CONFLICT(key) DO NOTHING", key, c.ID); err != nil {
		return err
	}
	var actual string
	if err := tx.QueryRowContext(ctx, "SELECT value FROM settings WHERE key=?", key).Scan(&actual); err != nil {
		return err
	}
	if actual != c.ID {
		return ErrConflict
	}
	return nil
}

func checkWorkflowCandidateAttachment(ctx context.Context, tx *sql.Tx, c WorkflowCandidate) error {
	var receipt string
	err := tx.QueryRowContext(ctx, "SELECT value FROM settings WHERE key=?", workflowCandidateAttachmentPrefix+c.WorkflowID).Scan(&receipt)
	// Older attached rows have no separate receipt yet.
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if receipt != c.ID {
		return ErrConflict
	}
	return nil
}

// EnsureWorkflowCandidate is a trusted Core entry point, called only after
// MatchCompletedStream confirms a signed, conflict-free exact interval. The
// jobs DB independently checks the registered broadcaster binding. Duplicate
// deliveries never schedule work; a historical explicit workflow may be
// linked as a receipt, not as new authorization.
func (s *Store) EnsureWorkflowCandidate(ctx context.Context, channelID, broadcaster string, start, end time.Time) (WorkflowCandidate, bool, error) {
	c := WorkflowCandidate{ChannelID: channelID, BroadcasterID: broadcaster, Start: start.UTC(), End: end.UTC(), State: WorkflowCandidateWaiting, Revision: 1}
	if !candidateIntervalValid(c) || c.End.After(time.Now().Add(2*time.Minute)) {
		return WorkflowCandidate{}, false, ErrInvalid
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return WorkflowCandidate{}, false, err
	}
	defer tx.Rollback()
	if err = fenceStoreWrite(ctx, tx); err != nil {
		return WorkflowCandidate{}, false, err
	}
	ch, err := workflowCandidateChannel(ctx, tx, c)
	if err != nil {
		return WorkflowCandidate{}, false, err
	}
	if !ch.Enabled {
		return WorkflowCandidate{}, false, ErrConflict
	}
	c.ID, err = workflowCandidateID(ctx, tx, c)
	if err != nil {
		return WorkflowCandidate{}, false, err
	}
	if old, e := loadWorkflowCandidate(ctx, tx, c.ID); e == nil {
		if old.State == WorkflowCandidateAttached {
			if _, e = candidateLinkedWorkflow(ctx, tx, old); e != nil {
				return WorkflowCandidate{}, false, e
			}
			if e = recordWorkflowCandidateAttachment(ctx, tx, old); e != nil {
				return WorkflowCandidate{}, false, e
			}
			if e = tx.Commit(); e != nil {
				return WorkflowCandidate{}, false, e
			}
		}
		return old, false, nil
	} else if !errors.Is(e, ErrNotFound) {
		return WorkflowCandidate{}, false, e
	}
	var count int
	if err = tx.QueryRowContext(ctx, `SELECT count(*) FROM (SELECT key FROM settings WHERE key>=? AND key<? LIMIT ?)`, workflowCandidatePrefix, "workflow_candidate_v1;", maxWorkflowCandidates).Scan(&count); err != nil {
		return WorkflowCandidate{}, false, err
	}
	if count >= maxWorkflowCandidates {
		return WorkflowCandidate{}, false, errors.New("workflow candidate capacity reached")
	}
	// Existing Core writes exact UTC canonical timestamps. Bound any
	// legacy offset-formatted interval lookup too, and compare exact instants.
	priorID, err := signedWorkflowForInterval(ctx, tx, ch.Slug, c.BroadcasterID, c.Start, c.End)
	if err != nil {
		return WorkflowCandidate{}, false, err
	}
	if priorID != "" {
		c.State, c.Revision, c.WorkflowID = WorkflowCandidateAttached, 2, priorID
		var existingReceipt string
		e := tx.QueryRowContext(ctx, "SELECT value FROM settings WHERE key=?", workflowCandidateAttachmentPrefix+priorID).Scan(&existingReceipt)
		if e == nil {
			// A recorded attachment whose candidate disappeared is not a new
			// historical workflow; retain the discrepancy for explicit review.
			return WorkflowCandidate{}, false, ErrConflict
		}
		if !errors.Is(e, sql.ErrNoRows) {
			return WorkflowCandidate{}, false, e
		}
		if _, err = candidateLinkedWorkflow(ctx, tx, c); err != nil {
			return WorkflowCandidate{}, false, err
		}
	}
	raw, err := json.Marshal(c)
	if err != nil || len(raw) > maxWorkflowCandidateBytes {
		return WorkflowCandidate{}, false, ErrInvalid
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO settings(key,value) VALUES(?,?)", workflowCandidatePrefix+c.ID, string(raw)); err != nil {
		return WorkflowCandidate{}, false, err
	}
	if c.State == WorkflowCandidateAttached {
		if err = recordWorkflowCandidateAttachment(ctx, tx, c); err != nil {
			return WorkflowCandidate{}, false, err
		}
	}
	if err = tx.Commit(); err != nil {
		return WorkflowCandidate{}, false, err
	}
	return c, true, nil
}

// Compare exact RFC3339 instants, including legacy non-UTC offsets and
// nanoseconds. Bound legacy scan work instead of silently accepting aliases.
func signedWorkflowForInterval(ctx context.Context, tx *sql.Tx, slug, broadcaster string, start, end time.Time) (string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id, CASE WHEN typeof(spec)='text' AND length(CAST(spec AS BLOB))<=16384 THEN spec ELSE '' END FROM workflows WHERE channel=? AND json_extract(spec,'$.stream_broadcaster_id')=? LIMIT ?`, slug, broadcaster, maxWorkflowCandidates+1)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var found string
	count := 0
	for rows.Next() {
		count++
		if count > maxWorkflowCandidates {
			return "", ErrConflict
		}
		var id, raw string
		var spec WorkflowSpec
		if err = rows.Scan(&id, &raw); err != nil {
			return "", err
		}
		if !validChannelID(id) || json.Unmarshal([]byte(raw), &spec) != nil || spec.Channel != slug || spec.StreamBroadcasterID != broadcaster || !spec.End.After(spec.Start) {
			return "", ErrConflict
		}
		if spec.Start.Equal(start) && spec.End.Equal(end) {
			if found != "" {
				return "", ErrConflict
			}
			found = id
		}
	}
	return found, rows.Err()
}

// The exact candidate is optional for the legacy explicit source path. If
// one exists for that signed interval it is linked in the same transaction.
func candidateForWorkflow(ctx context.Context, q channelArchiveQueryer, spec WorkflowSpec, ref *WorkflowCandidateRef) (*WorkflowCandidate, error) {
	if ref != nil {
		if !ref.valid() {
			return nil, ErrInvalid
		}
		if ref.Revision != 1 {
			return nil, ErrConflict
		}
		c, err := loadWorkflowCandidate(ctx, q, ref.ID)
		if errors.Is(err, ErrNotFound) {
			return nil, ErrConflict
		}
		if err != nil {
			return nil, err
		}
		ch, err := workflowCandidateChannel(ctx, q, c)
		if err != nil {
			return nil, err
		}
		if !candidateMatchesSpec(c, ch, spec) {
			return nil, ErrConflict
		}
		return &c, nil
	}
	if spec.StreamBroadcasterID == "" {
		return nil, nil
	}
	ch, err := scanChannel(q.QueryRowContext(ctx, channelSelect+" WHERE c.platform='kick' AND c.slug=?", spec.Channel))
	if errors.Is(err, ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if ch.BroadcasterID != spec.StreamBroadcasterID {
		return nil, nil
	}
	seed := WorkflowCandidate{ChannelID: ch.ID, BroadcasterID: ch.BroadcasterID, Start: spec.Start.UTC(), End: spec.End.UTC()}
	// Core imposes these interval bounds. Preserve trusted Store callers
	// outside the candidate eligibility limits.
	if !candidateIntervalValid(seed) {
		return nil, nil
	}
	id, err := workflowCandidateID(ctx, q, seed)
	if err != nil {
		return nil, err
	}
	c, err := loadWorkflowCandidate(ctx, q, id)
	if errors.Is(err, ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &c, nil
}

// WorkflowCandidateReplay resolves only a completed exact attachment. A
// valid waiting candidate returns ErrNotFound to permit normal validation.
// Missing, corrupt, mismatched or stale candidates return a conflict.
func (s *Store) WorkflowCandidateReplay(ctx context.Context, ref WorkflowCandidateRef, spec WorkflowSpec) (Workflow, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return Workflow{}, err
	}
	defer tx.Rollback()
	c, err := candidateForWorkflow(ctx, tx, spec, &ref)
	if err != nil {
		return Workflow{}, err
	}
	if c.State == WorkflowCandidateWaiting {
		return Workflow{}, ErrNotFound
	}
	w, err := candidateLinkedWorkflow(ctx, tx, *c)
	if err != nil {
		return Workflow{}, err
	}
	if err = checkWorkflowCandidateAttachment(ctx, tx, *c); err != nil {
		return Workflow{}, err
	}
	a, e1 := json.Marshal(w.Spec)
	b, e2 := json.Marshal(spec)
	if e1 != nil || e2 != nil || !bytes.Equal(a, b) {
		return Workflow{}, ErrConflict
	}
	w, _, err = workflowEditReviewFrom(ctx, tx, w)
	if err != nil {
		return Workflow{}, err
	}
	return w, tx.Commit()
}

func attachWorkflowCandidate(ctx context.Context, tx *sql.Tx, c *WorkflowCandidate, w Workflow) error {
	if c == nil {
		return nil
	}
	ch, err := workflowCandidateChannel(ctx, tx, *c)
	if err != nil {
		return err
	}
	if w.ChannelID != c.ChannelID || !candidateMatchesSpec(*c, ch, w.Spec) {
		return ErrConflict
	}
	if c.State == WorkflowCandidateAttached {
		if c.WorkflowID != w.ID {
			return ErrConflict
		}
		return recordWorkflowCandidateAttachment(ctx, tx, *c)
	}
	before, err := json.Marshal(c)
	if err != nil {
		return err
	}
	next := *c
	next.State, next.Revision, next.WorkflowID = WorkflowCandidateAttached, 2, w.ID
	after, err := json.Marshal(next)
	if err != nil || len(after) > maxWorkflowCandidateBytes {
		return ErrInvalid
	}
	res, err := tx.ExecContext(ctx, "UPDATE settings SET value=? WHERE key=? AND value=?", string(after), workflowCandidatePrefix+c.ID, string(before))
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrConflict
	}
	return recordWorkflowCandidateAttachment(ctx, tx, next)
}
