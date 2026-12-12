package diagnostics

import (
	"context"
	"database/sql"
	"strconv"
	"time"
)

// History uses a dedicated coordinator-owned SQLite database. Initialize before
// publishing it to writers. No application database or arbitrary text is accepted.
const historyBytes = 512 << 10

type History struct {
	db        *sql.DB
	pageLimit int
}

func OpenHistory(ctx context.Context, db *sql.DB) (*History, error) {
	if db == nil {
		return nil, ErrInvalid
	}
	db.SetMaxOpenConns(1)
	conn, err := db.Conn(ctx)
	if err != nil {
		return nil, ErrUnavailable
	}
	defer conn.Close()
	var mode string
	var size int
	if conn.QueryRowContext(ctx, "PRAGMA journal_mode=DELETE").Scan(&mode) != nil || mode != "delete" || conn.QueryRowContext(ctx, "PRAGMA page_size").Scan(&size) != nil || size < 512 || size > 65536 {
		return nil, ErrUnavailable
	}
	var limit int
	if conn.QueryRowContext(ctx, "PRAGMA max_page_count="+strconv.Itoa(historyBytes/size)).Scan(&limit) != nil || limit != historyBytes/size {
		return nil, ErrQuota
	}
	_, err = conn.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS diagnostic_event (
 seq INTEGER PRIMARY KEY, observed INTEGER NOT NULL, operation INTEGER NOT NULL,
 code INTEGER NOT NULL, correlation BLOB NOT NULL CHECK(length(correlation)=16))`)
	if err != nil {
		return nil, ErrIO
	}
	return &History{db, historyBytes / size}, nil
}

// Record rotates inside the insert transaction. A full disk rolls back both operations.
func (h *History) Record(ctx context.Context, op Operation, code Code, c Correlation) error {
	if h == nil || h.db == nil || !op.valid() || !code.valid() {
		return ErrInvalid
	}
	conn, err := h.db.Conn(ctx)
	if err != nil {
		return ErrIO
	}
	defer conn.Close()
	var limit int
	if conn.QueryRowContext(ctx, "PRAGMA max_page_count="+strconv.Itoa(h.pageLimit)).Scan(&limit) != nil || limit != h.pageLimit {
		return ErrQuota
	}
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return ErrIO
	}
	defer tx.Rollback()
	now := time.Now()
	_, err = tx.ExecContext(ctx, "INSERT INTO diagnostic_event(observed,operation,code,correlation) VALUES(?,?,?,?)", now.UnixMilli(), op, code, c.nonce[:])
	if err != nil {
		return ErrIO
	}
	_, err = tx.ExecContext(ctx, "DELETE FROM diagnostic_event WHERE seq <= last_insert_rowid()-? OR observed <= ?", MaxEvents, now.Add(-MaxEventAge).UnixMilli())
	if err != nil || tx.Commit() != nil {
		return ErrIO
	}
	return nil
}

// Restore reconstructs a new bounded in-memory log in sequence order.
func (h *History) Restore(ctx context.Context) (*Log, error) {
	if h == nil || h.db == nil {
		return nil, ErrInvalid
	}
	now := time.Now()
	rows, err := h.db.QueryContext(ctx, "SELECT seq,observed,operation,code,correlation FROM (SELECT * FROM diagnostic_event ORDER BY seq DESC LIMIT ?) WHERE observed>? AND observed<=? ORDER BY seq", MaxEvents, now.Add(-MaxEventAge).UnixMilli(), now.UnixMilli())
	if err != nil {
		return nil, ErrIO
	}
	defer rows.Close()
	l, _ := New(Config{MaxSegments, MaxEventsPerSegment})
	for rows.Next() {
		var e entry
		var ms int64
		var b []byte
		if rows.Scan(&e.seq, &ms, &e.op, &e.code, &b) != nil || e.seq <= l.sequence || !e.op.valid() || !e.code.valid() || len(b) != 16 {
			return nil, ErrInvalid
		}
		e.at = time.UnixMilli(ms)
		copy(e.correlation.nonce[:], b)
		if len(l.segments[l.active]) == l.perSegment {
			l.active++
		}
		l.sequence = e.seq
		l.segments[l.active] = append(l.segments[l.active], e)
	}
	if rows.Err() != nil {
		return nil, ErrIO
	}
	return l, nil
}
