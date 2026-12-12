package chat

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"
)

func validBroadcasterID(id string) bool {
	n, err := strconv.ParseInt(id, 10, 64)
	return err == nil && n > 0 && strconv.FormatInt(n, 10) == id
}

func signedInstants(s Stream) (string, string) {
	start := s.StartedAt.UTC().Format(time.RFC3339Nano)
	end := ""
	if s.EndedAt != nil {
		end = s.EndedAt.UTC().Format(time.RFC3339Nano)
	}
	return start, end
}

func streamFingerprint(s Stream) string {
	start, end := signedInstants(s)
	// Delivery timestamp can change on a retransmission. Bind the ID to
	// the normalized lifecycle payload, not to the receipt time.
	b, _ := json.Marshal([]string{s.Channel, s.BroadcasterID, start, end, s.Title})
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func insertStreamEvidence(ctx context.Context, tx *sql.Tx, s Stream, id string) error {
	start, end := signedInstants(s)
	_, err := tx.ExecContext(ctx, `INSERT INTO stream_event_evidence(event_id,fingerprint,channel,broadcaster_id,start_ms,start_at,end_at) VALUES(?,?,?,?,?,?,?)`,
		id, streamFingerprint(s), s.Channel, s.BroadcasterID, s.StartedAt.UnixMilli(), start, end)
	return err
}

func checkStreamDelivery(ctx context.Context, tx *sql.Tx, s Stream, id string) error {
	var fingerprint, channel string
	var start int64
	err := tx.QueryRowContext(ctx, "SELECT fingerprint,channel,start_ms FROM stream_event_evidence WHERE event_id=?", id).Scan(&fingerprint, &channel, &start)
	if errors.Is(err, sql.ErrNoRows) {
		// Older archives retained only IDs. Never reinterpret a legacy
		// delivery as fresh evidence or silently accept a changed payload.
		return ErrConflict
	}
	if err != nil {
		return err
	}
	if fingerprint != streamFingerprint(s) {
		// A reused delivery ID with different signed lifecycle content is
		// itself conflicting evidence. Preserve the original ID and payload.
		if _, err = tx.ExecContext(ctx, "INSERT INTO stream_lifecycle_conflicts(channel,start_ms) VALUES(?,?) ON CONFLICT DO NOTHING", channel, start); err != nil {
			return err
		}
		if err = tx.Commit(); err != nil {
			return err
		}
		return ErrConflict
	}
	return tx.Commit()
}

func signedIntervalConflict(ctx context.Context, tx *sql.Tx, s Stream) (bool, error) {
	start, end := signedInstants(s)
	var conflict bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM stream_event_evidence
	 WHERE channel=? AND start_ms=? AND (broadcaster_id<>? OR start_at<>? OR (?<>'' AND end_at<>'' AND end_at<>?)))`,
		s.Channel, s.StartedAt.UnixMilli(), s.BroadcasterID, start, end, end).Scan(&conflict)
	return conflict, err
}

// Preserve the incompatible evidence flag without consuming a failed
// delivery ID or replacing a previously accepted exact endpoint.
func recordStreamConflict(ctx context.Context, tx *sql.Tx, s Stream, id string) error {
	if _, err := tx.ExecContext(ctx, "INSERT INTO stream_lifecycle_conflicts(channel,start_ms) VALUES(?,?) ON CONFLICT DO NOTHING", s.Channel, s.StartedAt.UnixMilli()); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM stream_event_evidence WHERE event_id=?", id); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM stream_events WHERE event_id=?", id); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	return ErrConflict
}

// MatchCompletedStream verifies an exact local signed lifecycle association,
// not the existence, rights, completeness, or identity of any media file.
// Unknown, inferred, overlapping, conflicting or legacy millisecond-only
// intervals are rejected. The caller must also check the registered ID and
// explicitly authorized media source. This read never contacts Kick.
func (s *Store) MatchCompletedStream(ctx context.Context, channel, broadcaster string, start, end time.Time) (Stream, error) {
	channel = strings.ToLower(channel)
	if !slugPattern.MatchString(channel) || !validBroadcasterID(broadcaster) ||
		start.IsZero() || start.UTC().Year() < 2000 || end.UTC().Year() > 2100 || !end.After(start) {
		return Stream{}, ErrInvalid
	}
	start, end = start.UTC(), end.UTC()
	var out Stream
	var observed int64
	var exactStart, exactEnd string
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return out, err
	}
	defer tx.Rollback()
	err = tx.QueryRowContext(ctx, `SELECT s.channel,s.broadcaster_id,s.title,s.end_source,s.observed_ms,e.start_at,e.end_at
	 FROM streams s JOIN stream_event_evidence e ON e.channel=s.channel AND e.start_ms=s.start_ms AND e.broadcaster_id=s.broadcaster_id
	 JOIN stream_events d ON d.event_id=e.event_id
	 WHERE s.channel=? AND s.broadcaster_id=? AND s.start_ms=? AND s.end_ms=? AND s.end_source='signed_webhook'
	 AND e.start_at=? AND e.end_at=? LIMIT 1`, channel, broadcaster, start.UnixMilli(), end.UnixMilli(), start.Format(time.RFC3339Nano), end.Format(time.RFC3339Nano)).
		Scan(&out.Channel, &out.BroadcasterID, &out.Title, &out.EndSource, &observed, &exactStart, &exactEnd)
	if errors.Is(err, sql.ErrNoRows) {
		return Stream{}, ErrConflict
	}
	if err != nil {
		return Stream{}, err
	}
	var ambiguous bool
	err = tx.QueryRowContext(ctx, `SELECT
	 EXISTS(SELECT 1 FROM streams x WHERE x.channel=? AND x.broadcaster_id<>?) OR
	 EXISTS(SELECT 1 FROM stream_lifecycle_conflicts c WHERE c.channel=? AND c.start_ms=?) OR
	 EXISTS(SELECT 1 FROM stream_event_evidence e WHERE e.channel=? AND e.start_ms=? AND (e.broadcaster_id<>? OR e.start_at<>? OR (e.end_at<>'' AND e.end_at<>?)))`,
		channel, broadcaster, channel, start.UnixMilli(),
		channel, start.UnixMilli(), broadcaster, exactStart, exactEnd).Scan(&ambiguous)
	if err != nil {
		return Stream{}, err
	}
	if ambiguous {
		return Stream{}, ErrConflict
	}
	// Include equal millisecond boundaries: two different nanosecond
	// instants in the same ms can still overlap. Exact signed adjacency
	// is permitted; an unknown end is never treated as an exact endpoint.
	rows, err := tx.QueryContext(ctx, `SELECT x.start_ms,x.end_ms,x.end_source,
	 COALESCE((SELECT start_at FROM stream_event_evidence e WHERE e.channel=x.channel AND e.start_ms=x.start_ms ORDER BY e.event_id LIMIT 1),''),
	 COALESCE((SELECT end_at FROM stream_event_evidence e WHERE e.channel=x.channel AND e.start_ms=x.start_ms AND e.end_at<>'' ORDER BY e.event_id LIMIT 1),'')
	 FROM streams x WHERE x.channel=? AND x.start_ms<>? AND x.start_ms<=? AND (x.end_ms IS NULL OR x.end_ms>=?)
	 LIMIT 201`, channel, start.UnixMilli(), end.UnixMilli(), start.UnixMilli())
	if err != nil {
		return Stream{}, err
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		n++
		if n > 200 {
			return Stream{}, ErrConflict
		}
		var a int64
		var b sql.NullInt64
		var source, sa, sb string
		if err = rows.Scan(&a, &b, &source, &sa, &sb); err != nil {
			return Stream{}, err
		}
		earliest := time.UnixMilli(a)
		if sa != "" {
			earliest, err = time.Parse(time.RFC3339Nano, sa)
			if err != nil || earliest.UnixMilli() != a {
				return Stream{}, ErrConflict
			}
		}
		if !earliest.Before(end) {
			continue
		}
		if b.Valid {
			latest := time.UnixMilli(b.Int64).Add(time.Millisecond - time.Nanosecond)
			if source == "signed_webhook" && sb != "" {
				latest, err = time.Parse(time.RFC3339Nano, sb)
				if err != nil || latest.UnixMilli() != b.Int64 {
					return Stream{}, ErrConflict
				}
			} else if source == "observed_superseded" && b.Int64 == start.UnixMilli() {
				// This bound came from the known start, not a guessed
				// timestamp for the previous stream's exact completion.
				latest = start
			}
			if !latest.After(start) {
				continue
			}
		}
		return Stream{}, ErrConflict
	}
	if err = rows.Err(); err != nil {
		return Stream{}, err
	}
	if err = rows.Close(); err != nil {
		return Stream{}, err
	}
	out.StartedAt, out.EndedAt, out.LastObserved = start, &end, time.UnixMilli(observed).UTC()
	out.VODStatus = "unverified"
	return out, tx.Commit()
}
