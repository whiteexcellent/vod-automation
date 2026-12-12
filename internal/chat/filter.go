package chat

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"time"
	"unicode/utf8"
)

// Filter is deliberately literal and case-sensitive. Username matches the
// entire stored name (not an identity); Text matches a contiguous substring.
// Empty values are unset. Wildcards and regular expressions have no meaning.
// Filters select observations only and must not be used to infer coverage.
type Filter struct {
	Username string `json:"username,omitempty"`
	Text     string `json:"text,omitempty"`
}

type archiveQueryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

// ArchiveReader is the bounded range interface for a consistent archive
// snapshot. It is valid only during WithArchiveSnapshot's callback.
type ArchiveReader interface {
	Range(context.Context, string, time.Time, time.Time, Cursor, int) ([]Positioned, *Cursor, error)
	RangeFiltered(context.Context, string, time.Time, time.Time, Cursor, int, Filter) ([]Positioned, *Cursor, error)
	Coverage(context.Context, string, time.Time, time.Time) (Coverage, error)
	Fingerprint(context.Context, string, time.Time, time.Time) (ArchiveFingerprint, error)
}

type archiveSnapshot struct {
	tx  *sql.Tx
	ctx context.Context
}

func (s archiveSnapshot) Range(ctx context.Context, channel string, start, end time.Time, after Cursor, limit int) ([]Positioned, *Cursor, error) {
	return s.RangeFiltered(ctx, channel, start, end, after, limit, Filter{})
}
func (s archiveSnapshot) RangeFiltered(ctx context.Context, channel string, start, end time.Time, after Cursor, limit int, filter Filter) ([]Positioned, *Cursor, error) {
	ctx, cancel, err := s.operationContext(ctx)
	if err != nil {
		return nil, nil, err
	}
	defer cancel()
	return rangeFiltered(ctx, s.tx, channel, start, end, after, limit, filter)
}

func (s archiveSnapshot) operationContext(ctx context.Context) (context.Context, context.CancelFunc, error) {
	if err := s.ctx.Err(); err != nil {
		return nil, nil, err
	}
	deadline, ok := s.ctx.Deadline()
	if !ok {
		return nil, nil, ErrInvalid
	}
	op, cancel := context.WithDeadline(ctx, deadline)
	stop := context.AfterFunc(s.ctx, cancel)
	return op, func() { stop(); cancel() }, nil
}

const MaxArchiveSnapshotDuration = 5 * time.Minute

// WithArchiveSnapshot holds one read transaction on a separate query-only
// connection, so the primary archive writer remains available under WAL.
// Only one such snapshot per Store may run at once. Callbacks must use the
// supplied reader, honor ctx cancellation, and never encode video while
// holding the transaction. WAL retention is bounded by the transaction
// deadline; it is not a guarantee about bytes written by concurrent clients.
func (s *Store) WithArchiveSnapshot(ctx context.Context, fn func(ArchiveReader) error) error {
	if fn == nil {
		return ErrInvalid
	}
	ctx, cancel := context.WithTimeout(ctx, MaxArchiveSnapshotDuration)
	defer cancel()
	select {
	case s.snapshotSlot <- struct{}{}:
		defer func() { <-s.snapshotSlot }()
	case <-ctx.Done():
		return ctx.Err()
	}
	db, err := sql.Open("sqlite", s.path)
	if err != nil {
		return err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	for _, q := range []string{"PRAGMA busy_timeout=5000", "PRAGMA query_only=ON", "PRAGMA cache_size=-2048", "PRAGMA temp_store=FILE"} {
		if _, err = conn.ExecContext(ctx, q); err != nil {
			return err
		}
	}
	tx, err := conn.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Force the WAL read snapshot now rather than at the first later page.
	var version int
	if err = tx.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return err
	}
	if version != 1 {
		return ErrInvalid
	}
	if err = fn(archiveSnapshot{tx: tx, ctx: ctx}); err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	return tx.Commit()
}

func (f Filter) Validate() error {
	if len(f.Username) > 128 || len(f.Text) > 1024 || !utf8.ValidString(f.Username) ||
		!utf8.ValidString(f.Text) || strings.ContainsRune(f.Username, 0) || strings.ContainsRune(f.Text, 0) {
		return ErrInvalid
	}
	return nil
}

func (f Filter) Matches(m Message) bool {
	return (f.Username == "" || m.Username == f.Username) && (f.Text == "" || strings.Contains(m.Content, f.Text))
}

func archiveQuery(channel string, start, end time.Time, f Filter) (string, []any) {
	query := `SELECT channel,message_id,COALESCE(event_id,''),user_id,username,content,ts_ms,color,badges,emotes,source
	 FROM messages WHERE channel=? AND ts_ms>=? AND ts_ms<?`
	args := []any{channel, start.UnixMilli(), end.UnixMilli()}
	if f.Username != "" {
		query += " AND username COLLATE BINARY=?"
		args = append(args, f.Username)
	}
	if f.Text != "" {
		query += " AND instr(content,?)>0"
		args = append(args, f.Text)
	}
	return query, args
}

func scanPositioned(rows *sql.Rows, startMS int64) (Positioned, error) {
	var m Positioned
	var ms int64
	var badges, emotes string
	if err := rows.Scan(&m.Channel, &m.ID, &m.EventID, &m.UserID, &m.Username, &m.Content, &ms, &m.Color, &badges, &emotes, &m.Source); err != nil {
		return m, err
	}
	m.Timestamp = time.UnixMilli(ms).UTC()
	m.OffsetMS = ms - startMS
	m.Badges, m.Emotes = json.RawMessage(badges), json.RawMessage(emotes)
	return m, nil
}

const MaxArchiveExportBytes = 128 << 20

var ErrArchiveLimit = errors.New("chat export exceeds archive size limit; select a shorter range")

// ExportJSONLFiltered streams a consistent read snapshot without collecting
// an unbounded slice. Original message identity, timestamps, text, source,
// badge/emote metadata and display offset are retained. Re-import deliberately
// treats these records as imported (never fresh signed webhook evidence).
// On error the caller must discard the incomplete output.
func (s *Store) ExportJSONLFiltered(ctx context.Context, w io.Writer, channel string, start, end time.Time, filter Filter) error {
	channel = strings.ToLower(channel)
	if w == nil || !slugPattern.MatchString(channel) || end.UnixMilli() <= start.UnixMilli() ||
		end.Sub(start) > 31*24*time.Hour || filter.Validate() != nil {
		return ErrInvalid
	}
	query, args := archiveQuery(channel, start, end, filter)
	rows, err := s.db.QueryContext(ctx, query+" ORDER BY ts_ms,message_id", args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	var size int64
	for rows.Next() {
		if err := ctx.Err(); err != nil {
			return err
		}
		m, err := scanPositioned(rows, start.UnixMilli())
		if err != nil {
			return err
		}
		line, err := json.Marshal(m)
		if err != nil {
			return err
		}
		if len(line)+1 >= maxJSONLLineBytes || size+int64(len(line)+1) > MaxArchiveExportBytes {
			return ErrArchiveLimit
		}
		line = append(line, '\n')
		n, err := w.Write(line)
		if err != nil {
			return err
		}
		if n != len(line) {
			return io.ErrShortWrite
		}
		size += int64(n)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	return ctx.Err()
}
