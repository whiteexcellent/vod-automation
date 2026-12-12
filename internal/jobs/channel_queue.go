package jobs

import (
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"strings"
)

const channelPausePrefix = "channel_queue_pause_v1:"

// A malformed stored pause marker also blocks dispatch. Only deleting the
// marker explicitly resumes this channel. Manual unscoped jobs stay eligible.
const channelPausedSQL = `EXISTS(SELECT 1 FROM settings WHERE key='` + channelPausePrefix + `' || jobs.channel_id)`

type ChannelQueue struct {
	ChannelID string          `json:"channel_id"`
	Paused    bool            `json:"paused"`
	Counts    map[State]int64 `json:"counts"`
}

func validChannelID(id string) bool {
	if len(id) != 32 || strings.ToLower(id) != id {
		return false
	}
	_, err := hex.DecodeString(id)
	return err == nil
}

type channelQueryer interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

func checkQueueChannel(ctx context.Context, q channelQueryer, id string) error {
	if !validChannelID(id) {
		return ErrInvalid
	}
	var found bool
	if err := q.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM channels WHERE id=? AND platform='kick')", id).Scan(&found); err != nil {
		return err
	}
	if !found {
		return ErrNotFound
	}
	return nil
}

func nullableChannelID(id string) any {
	if id == "" {
		return nil
	}
	return id
}

func channelQueue(ctx context.Context, q channelQueryer, id string) (ChannelQueue, error) {
	if err := checkQueueChannel(ctx, q, id); err != nil {
		return ChannelQueue{}, err
	}
	out := ChannelQueue{ChannelID: id, Counts: map[State]int64{
		Queued: 0, Running: 0, Succeeded: 0, Failed: 0,
		Canceled: 0, NeedsReview: 0, WaitingSpace: 0,
	}}
	if err := q.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM settings WHERE key=?)", channelPausePrefix+id).Scan(&out.Paused); err != nil {
		return ChannelQueue{}, err
	}
	rows, err := q.QueryContext(ctx, "SELECT state,COUNT(*) FROM jobs WHERE channel_id=? GROUP BY state", id)
	if err != nil {
		return ChannelQueue{}, err
	}
	defer rows.Close()
	for rows.Next() {
		var state State
		var count int64
		if err := rows.Scan(&state, &count); err != nil {
			return ChannelQueue{}, err
		}
		out.Counts[state] = count
	}
	return out, rows.Err()
}

// ChannelQueue reports the pause flag and job counts from one snapshot.
func (s *Store) ChannelQueue(ctx context.Context, id string) (ChannelQueue, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return ChannelQueue{}, err
	}
	defer tx.Rollback()
	return channelQueue(ctx, tx, id)
}

// SetChannelQueuePaused affects future dispatch and workflow advancement only.
// Already running work retains its lease and is not implicitly canceled.
func (s *Store) SetChannelQueuePaused(ctx context.Context, id string, paused bool) (ChannelQueue, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return ChannelQueue{}, err
	}
	defer tx.Rollback()
	if err := fenceStoreWrite(ctx, tx); err != nil {
		return ChannelQueue{}, err
	}
	if err := checkQueueChannel(ctx, tx, id); err != nil {
		return ChannelQueue{}, err
	}
	if paused {
		_, err = tx.ExecContext(ctx, "INSERT INTO settings(key,value) VALUES(?,'1') ON CONFLICT(key) DO UPDATE SET value='1'", channelPausePrefix+id)
	} else {
		_, err = tx.ExecContext(ctx, "DELETE FROM settings WHERE key=?", channelPausePrefix+id)
	}
	if err != nil {
		return ChannelQueue{}, err
	}
	out, err := channelQueue(ctx, tx, id)
	if err != nil {
		return ChannelQueue{}, err
	}
	if err := tx.Commit(); err != nil {
		return ChannelQueue{}, err
	}
	return out, nil
}

// ListChannelJobs pages only within the selected registration. A cursor from
// another channel is rejected rather than silently skipping records.
func (s *Store) ListChannelJobs(ctx context.Context, id, cursor string, limit int) ([]Job, string, error) {
	if limit < 1 || limit > 200 {
		return nil, "", ErrInvalid
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, "", err
	}
	defer tx.Rollback()
	if err := checkQueueChannel(ctx, tx, id); err != nil {
		return nil, "", err
	}
	query := "SELECT " + columns + " FROM jobs WHERE channel_id=?"
	args := []any{id}
	if cursor != "" {
		var ms int64
		err := tx.QueryRowContext(ctx, "SELECT created_ms FROM jobs WHERE id=? AND channel_id=?", cursor, id).Scan(&ms)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, "", ErrInvalid
		}
		if err != nil {
			return nil, "", err
		}
		query += " AND (created_ms,id)<(?,?)"
		args = append(args, ms, cursor)
	}
	rows, err := tx.QueryContext(ctx, query+" ORDER BY created_ms DESC,id DESC LIMIT ?", append(args, limit+1)...)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()
	out := make([]Job, 0, limit)
	for rows.Next() {
		j, err := scanJob(rows)
		if err != nil {
			return nil, "", err
		}
		out = append(out, j)
	}
	if err := rows.Err(); err != nil {
		return nil, "", err
	}
	next := ""
	if len(out) > limit {
		out = out[:limit]
		next = out[len(out)-1].ID
	}
	return out, next, nil
}
