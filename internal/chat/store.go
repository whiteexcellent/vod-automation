// Package chat keeps an independent, bounded chat archive. Stored messages
// retain exact identities and UTC timestamps; completeness is never inferred.
package chat

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	_ "modernc.org/sqlite"
)

var ErrInvalid = errors.New("invalid chat data")
var ErrConflict = errors.New("conflicting chat message")
var slugPattern = regexp.MustCompile(`^[a-z0-9_][a-z0-9_-]{0,24}$`)
var decimalPattern = regexp.MustCompile(`^[0-9]{1,30}$`)

// Existing 16 KiB metadata inputs may expand sixfold when marshaled. Accept
// that encoded representation on re-import, but never exceed its old maximum
// stored size. This preserves archives made before the JSONL line-size fix.
const maxEncodedMetadataBytes = 6 * (16 << 10)

// A valid exported record can be larger than its decoded fields: JSON
// escaping can require six bytes per input byte. Leave room for both metadata
// arrays, the escaped message and identity fields, and the envelope.
const maxJSONLLineBytes = 384 << 10

type Store struct {
	db           *sql.DB
	path         string
	snapshotSlot chan struct{}
}
type Message struct {
	Channel   string          `json:"channel"`
	ID        string          `json:"message_id"`
	EventID   string          `json:"event_id,omitempty"`
	UserID    string          `json:"user_id,omitempty"`
	Username  string          `json:"username"`
	Content   string          `json:"content"`
	Timestamp time.Time       `json:"timestamp"`
	Color     string          `json:"color,omitempty"`
	Badges    json.RawMessage `json:"badges,omitempty"`
	Emotes    json.RawMessage `json:"emotes,omitempty"`
	Source    string          `json:"source"`
}
type Stream struct {
	Channel       string     `json:"channel"`
	BroadcasterID string     `json:"broadcaster_id"`
	Title         string     `json:"title"`
	StartedAt     time.Time  `json:"started_at"`
	EndedAt       *time.Time `json:"ended_at,omitempty"`
	EndSource     string     `json:"end_source,omitempty"`
	LastObserved  time.Time  `json:"last_observed"`
	// A polling response can arrive after a newer signed observation.
	// Its request start fences which rows an offline response may bound.
	ObservationStarted time.Time `json:"-"`
	VODStatus          string    `json:"vod_status"`
}

func Open(ctx context.Context, path string) (*Store, error) {
	if !filepath.IsAbs(path) || strings.ContainsAny(path, "?#") {
		return nil, ErrInvalid
	}
	db, err := sql.Open("sqlite", filepath.ToSlash(path))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	for _, q := range []string{
		"PRAGMA busy_timeout=5000", "PRAGMA journal_mode=WAL", "PRAGMA synchronous=FULL", "PRAGMA cache_size=-2048", "PRAGMA temp_store=FILE",
	} {
		if _, err = db.ExecContext(ctx, q); err != nil {
			db.Close()
			return nil, err
		}
	}
	if err = migrateChat(ctx, db); err != nil {
		db.Close()
		return nil, err
	}
	return &Store{db: db, path: filepath.ToSlash(path), snapshotSlot: make(chan struct{}, 1)}, nil
}

func migrateChat(ctx context.Context, db *sql.DB) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var version int
	if err := tx.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return err
	}
	if version < 0 || version > 1 {
		return fmt.Errorf("unsupported chat schema %d", version)
	}
	for _, q := range []string{
		`CREATE TABLE IF NOT EXISTS messages(channel TEXT NOT NULL,message_id TEXT NOT NULL,event_id TEXT UNIQUE,user_id TEXT NOT NULL,username TEXT NOT NULL,content TEXT NOT NULL,ts_ms INTEGER NOT NULL,color TEXT NOT NULL,badges TEXT,emotes TEXT,source TEXT NOT NULL,PRIMARY KEY(channel,message_id))`,
		"CREATE INDEX IF NOT EXISTS messages_time ON messages(channel,ts_ms,message_id)",
		"CREATE TABLE IF NOT EXISTS chat_events(event_id TEXT PRIMARY KEY,channel TEXT NOT NULL,message_id TEXT NOT NULL)",
		`CREATE TABLE IF NOT EXISTS streams(channel TEXT NOT NULL,broadcaster_id TEXT NOT NULL,title TEXT NOT NULL,start_ms INTEGER NOT NULL,end_ms INTEGER,end_source TEXT NOT NULL DEFAULT '',observed_ms INTEGER NOT NULL,PRIMARY KEY(channel,start_ms))`,
		"CREATE INDEX IF NOT EXISTS streams_latest ON streams(channel,start_ms DESC)",
		"CREATE TABLE IF NOT EXISTS stream_events(event_id TEXT PRIMARY KEY)",
		`CREATE TABLE IF NOT EXISTS stream_event_evidence(event_id TEXT PRIMARY KEY,fingerprint TEXT NOT NULL,channel TEXT NOT NULL,broadcaster_id TEXT NOT NULL,start_ms INTEGER NOT NULL,start_at TEXT NOT NULL,end_at TEXT NOT NULL)`,
		"CREATE INDEX IF NOT EXISTS stream_evidence_interval ON stream_event_evidence(channel,start_ms,end_at)",
		"CREATE TABLE IF NOT EXISTS stream_lifecycle_conflicts(channel TEXT NOT NULL,start_ms INTEGER NOT NULL,PRIMARY KEY(channel,start_ms))",
		"PRAGMA user_version=1",
	} {
		if _, err = tx.ExecContext(ctx, q); err != nil {
			return err
		}
	}
	// Detect incompatible pre-existing development tables before publishing
	// the migration version; a failed migration rolls back all new DDL.
	for _, q := range []string{
		"SELECT event_id,fingerprint,channel,broadcaster_id,start_ms,start_at,end_at FROM stream_event_evidence LIMIT 0",
		"SELECT channel,start_ms FROM stream_lifecycle_conflicts LIMIT 0",
	} {
		rows, err := tx.QueryContext(ctx, q)
		if err != nil {
			return err
		}
		if err = rows.Close(); err != nil {
			return err
		}
	}
	return tx.Commit()
}
func (s *Store) Close() error { return s.db.Close() }
func normalizedArray(raw json.RawMessage) (string, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return "[]", nil
	}
	if len(raw) > maxEncodedMetadataBytes || !utf8.Valid(raw) {
		return "", ErrInvalid
	}
	var a []json.RawMessage
	if err := json.Unmarshal(raw, &a); err != nil || a == nil {
		return "", ErrInvalid
	}
	b, err := json.Marshal(a)
	// Bound the canonical representation too, so accepted metadata remains
	// importable after export (including HTML-escaped characters).
	if err == nil && len(b) > maxEncodedMetadataBytes {
		return "", ErrInvalid
	}
	return string(b), err
}
func validate(m *Message) (string, string, error) {
	m.Channel = strings.ToLower(m.Channel)
	if !slugPattern.MatchString(m.Channel) || m.ID == "" || len(m.ID) > 128 || len(m.EventID) > 128 || len(m.Username) > 128 || len(m.Content) > 16384 || m.Timestamp.IsZero() || m.Timestamp.UTC().Year() < 2000 || m.Timestamp.UTC().Year() > 2100 || len(m.Color) > 32 || !utf8.ValidString(m.ID) || !utf8.ValidString(m.EventID) || !utf8.ValidString(m.Username) || !utf8.ValidString(m.Content) || !utf8.ValidString(m.Color) {
		return "", "", ErrInvalid
	}
	if m.UserID != "" && !decimalPattern.MatchString(m.UserID) {
		return "", "", ErrInvalid
	}
	if m.Source != "official_webhook" && m.Source != "imported" {
		return "", "", ErrInvalid
	}
	if m.Source == "official_webhook" && m.EventID == "" {
		return "", "", ErrInvalid
	}
	if m.Source == "imported" {
		m.EventID = ""
	}
	badges, err := normalizedArray(m.Badges)
	if err != nil {
		return "", "", err
	}
	emotes, err := normalizedArray(m.Emotes)
	return badges, emotes, err
}

// Append is idempotent by channel/message ID and by official delivery ID.
// An incompatible duplicate cannot overwrite the original archived message.
func (s *Store) Append(ctx context.Context, m Message) (bool, error) {
	badges, emotes, err := validate(&m)
	if err != nil {
		return false, err
	}
	var event any
	if m.EventID != "" {
		event = m.EventID
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	if m.EventID != "" {
		_, err = tx.ExecContext(ctx, "INSERT INTO chat_events(event_id,channel,message_id) VALUES(?,?,?) ON CONFLICT DO NOTHING", m.EventID, m.Channel, m.ID)
		if err != nil {
			return false, err
		}
		var c, id string
		if err = tx.QueryRowContext(ctx, "SELECT channel,message_id FROM chat_events WHERE event_id=?", m.EventID).Scan(&c, &id); err != nil {
			return false, err
		}
		if c != m.Channel || id != m.ID {
			return false, ErrConflict
		}
		var streamDelivery bool
		if err = tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM stream_events WHERE event_id=?)", m.EventID).Scan(&streamDelivery); err != nil {
			return false, err
		}
		if streamDelivery {
			return false, ErrConflict
		}
	}
	result, err := tx.ExecContext(ctx, `INSERT INTO messages(channel,message_id,event_id,user_id,username,content,ts_ms,color,badges,emotes,source) VALUES(?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT DO NOTHING`, m.Channel, m.ID, event, m.UserID, m.Username, m.Content, m.Timestamp.UnixMilli(), m.Color, badges, emotes, m.Source)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	if n == 0 {
		var old Message
		var ms int64
		var eb, ee string
		err = tx.QueryRowContext(ctx, `SELECT channel,message_id,user_id,username,content,ts_ms,color,badges,emotes FROM messages WHERE channel=? AND message_id=?`, m.Channel, m.ID).Scan(&old.Channel, &old.ID, &old.UserID, &old.Username, &old.Content, &ms, &old.Color, &eb, &ee)
		if errors.Is(err, sql.ErrNoRows) {
			return false, ErrConflict
		}
		if err != nil {
			return false, err
		}
		if old.UserID != m.UserID || old.Username != m.Username || old.Content != m.Content || ms != m.Timestamp.UnixMilli() || old.Color != m.Color || eb != badges || ee != emotes {
			return false, ErrConflict
		}
		if m.EventID != "" {
			_, err = tx.ExecContext(ctx, "UPDATE messages SET source='official_webhook',event_id=? WHERE channel=? AND message_id=? AND source='imported'", m.EventID, m.Channel, m.ID)
			if err != nil {
				return false, err
			}
		}
	}
	return n == 1, tx.Commit()
}

type Cursor struct {
	TimestampMS int64  `json:"timestamp_ms"`
	ID          string `json:"id"`
}
type Positioned struct {
	Message
	OffsetMS int64 `json:"offset_ms"`
}

func (s *Store) Range(ctx context.Context, channel string, start, end time.Time, after Cursor, limit int) ([]Positioned, *Cursor, error) {
	return s.RangeFiltered(ctx, channel, start, end, after, limit, Filter{})
}

func (s *Store) RangeFiltered(ctx context.Context, channel string, start, end time.Time, after Cursor, limit int, filter Filter) ([]Positioned, *Cursor, error) {
	return rangeFiltered(ctx, s.db, channel, start, end, after, limit, filter)
}

func rangeArchiveQuery(channel string, start, end time.Time, after Cursor, limit int, filter Filter) (string, []any) {
	// The cursor's timestamp is also a lower bound on the indexed time range.
	// Keep it inclusive: messages at the same millisecond still need the
	// strict tuple predicate to distinguish IDs. The original start is kept
	// by rangeFiltered for offsets and validation.
	lower := start
	if after.TimestampMS > start.UnixMilli() {
		lower = time.UnixMilli(after.TimestampMS)
	}
	query, args := archiveQuery(channel, lower, end, filter)
	query += " AND (ts_ms,message_id)>(?,?) ORDER BY ts_ms,message_id LIMIT ?"
	return query, append(args, after.TimestampMS, after.ID, limit+1)
}

func rangeFiltered(ctx context.Context, q archiveQueryer, channel string, start, end time.Time, after Cursor, limit int, filter Filter) ([]Positioned, *Cursor, error) {
	channel = strings.ToLower(channel)
	if !slugPattern.MatchString(channel) || end.UnixMilli() <= start.UnixMilli() || limit < 1 || limit > 500 || len(after.ID) > 128 || !utf8.ValidString(after.ID) || filter.Validate() != nil {
		return nil, nil, ErrInvalid
	}
	if filter != (Filter{}) && end.Sub(start) > 31*24*time.Hour {
		return nil, nil, ErrInvalid
	}
	query, args := rangeArchiveQuery(channel, start, end, after, limit, filter)
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	out := make([]Positioned, 0, limit)
	for rows.Next() {
		m, err := scanPositioned(rows, start.UnixMilli())
		if err != nil {
			return nil, nil, err
		}
		out = append(out, m)
	}
	if err = rows.Err(); err != nil {
		return nil, nil, err
	}
	var next *Cursor
	if len(out) > limit {
		out = out[:limit]
		last := out[len(out)-1]
		next = &Cursor{TimestampMS: last.Timestamp.UnixMilli(), ID: last.ID}
	}
	return out, next, nil
}

type Coverage struct {
	ObservedCount       int64             `json:"observed_count"`
	First               *time.Time        `json:"first,omitempty"`
	Last                *time.Time        `json:"last,omitempty"`
	Complete            bool              `json:"complete"`
	Reason              string            `json:"reason"`
	Unobserved          []UnobservedRange `json:"unobserved_ranges"`
	GapThresholdMS      int64             `json:"gap_threshold_ms"`
	Truncated           bool              `json:"truncated"`
	OfficialCount       int64             `json:"official_count"`
	ImportedCount       int64             `json:"imported_count"`
	OtherSourceCount    int64             `json:"other_source_count"`
	InteriorGapCount    int64             `json:"interior_gap_count"`
	OmittedInteriorGaps int64             `json:"omitted_interior_gaps"`
	UnobservedMS        int64             `json:"unobserved_ms"`
}

// A gap describes absence of observations, not proof that messages were lost.
type UnobservedRange struct {
	Start  time.Time `json:"start"`
	End    time.Time `json:"end"`
	Reason string    `json:"reason"`
}

func (s *Store) Coverage(ctx context.Context, channel string, start, end time.Time) (Coverage, error) {
	var c Coverage
	err := s.WithArchiveSnapshot(ctx, func(reader ArchiveReader) error {
		var e error
		c, e = reader.Coverage(ctx, channel, start, end)
		return e
	})
	return c, err
}

type ImportResult struct {
	Inserted   int `json:"inserted"`
	Duplicates int `json:"duplicates"`
	Lines      int `json:"lines"`
	FailedLine int `json:"failed_line,omitempty"`
}

func (s *Store) ImportJSONL(ctx context.Context, r io.Reader) (ImportResult, error) {
	return readJSONL(ctx, r, s.Append)
}

// ValidateQueuedJSONL performs no writes. Bound the number of transactions
// as well as the raw byte size of a queued archive.
func ValidateQueuedJSONL(ctx context.Context, r io.Reader) error {
	n := 0
	_, err := readJSONL(ctx, r, func(_ context.Context, m Message) (bool, error) {
		n++
		if n > 2000 {
			return false, ErrInvalid
		}
		_, _, e := validate(&m)
		return false, e
	})
	if err != nil || n == 0 {
		return ErrInvalid
	}
	return nil
}

func (s *Store) ImportQueuedJSONL(ctx context.Context, r io.Reader, guard func() error) (ImportResult, error) {
	if guard == nil {
		return ImportResult{}, ErrInvalid
	}
	return readJSONL(ctx, r, func(ctx context.Context, m Message) (bool, error) {
		if err := guard(); err != nil {
			return false, err
		}
		return s.Append(ctx, m)
	})
}

func readJSONL(ctx context.Context, r io.Reader, appendMessage func(context.Context, Message) (bool, error)) (ImportResult, error) {
	var out ImportResult
	scan := bufio.NewScanner(r)
	scan.Buffer(make([]byte, 4096), maxJSONLLineBytes)
	physicalLine := 0
	failure := func(line int, err error) (ImportResult, error) {
		out.FailedLine = line
		return out, fmt.Errorf("line %d: %w", line, err)
	}
	for scan.Scan() {
		physicalLine++
		if err := ctx.Err(); err != nil {
			return failure(physicalLine, err)
		}
		if strings.TrimSpace(scan.Text()) == "" {
			continue
		}
		out.Lines++
		var m Message
		if !utf8.Valid(scan.Bytes()) || json.Unmarshal(scan.Bytes(), &m) != nil {
			return failure(physicalLine, ErrInvalid)
		}
		m.Source = "imported"
		m.EventID = ""
		new, err := appendMessage(ctx, m)
		if err != nil {
			return failure(physicalLine, err)
		}
		if new {
			out.Inserted++
		} else {
			out.Duplicates++
		}
	}
	if err := scan.Err(); err != nil {
		return failure(physicalLine+1, err)
	}
	return out, ctx.Err()
}
func (s *Store) ExportJSONL(ctx context.Context, w io.Writer, channel string, start, end time.Time) error {
	return s.ExportJSONLFiltered(ctx, w, channel, start, end, Filter{})
}

// ObserveStream stores known starts and either signed exact ends or polling
// observations. An offline observation cannot be used as an exact end time.
func (s *Store) ObserveStream(ctx context.Context, stream Stream, live bool, eventID string) error {
	stream.Channel = strings.ToLower(stream.Channel)
	if !slugPattern.MatchString(stream.Channel) || !validBroadcasterID(stream.BroadcasterID) || stream.LastObserved.IsZero() || len(stream.Title) > 512 || !utf8.ValidString(stream.Title) || len(eventID) > 128 || !utf8.ValidString(eventID) {
		return ErrInvalid
	}
	if live && (stream.StartedAt.IsZero() || stream.StartedAt.After(stream.LastObserved.Add(2*time.Minute))) {
		return ErrInvalid
	}
	if stream.EndedAt != nil && (live || stream.StartedAt.IsZero() || !stream.EndedAt.After(stream.StartedAt) || stream.EndedAt.After(stream.LastObserved.Add(2*time.Minute)) || stream.EndSource != "signed_webhook" || eventID == "") {
		return ErrInvalid
	}
	if eventID != "" && (stream.StartedAt.IsZero() || stream.StartedAt.UTC().Year() < 2000 || stream.StartedAt.UTC().Year() > 2100 || (!live && stream.EndedAt == nil)) {
		return ErrInvalid
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if eventID != "" {
		result, err := tx.ExecContext(ctx, "INSERT INTO stream_events(event_id) VALUES(?) ON CONFLICT DO NOTHING", eventID)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			return checkStreamDelivery(ctx, tx, stream, eventID)
		}
		var chatDelivery bool
		if err = tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM chat_events WHERE event_id=?)", eventID).Scan(&chatDelivery); err != nil {
			return err
		}
		if chatDelivery {
			return ErrConflict
		}
		// The stream row uses millisecond keys for historical compatibility.
		// Keep the original signed instants separately, and reject collisions
		// or inconsistent exact ends instead of rounding them into equality.
		if conflict, err := signedIntervalConflict(ctx, tx, stream); err != nil {
			return err
		} else if conflict {
			return recordStreamConflict(ctx, tx, stream, eventID)
		}
		if err = insertStreamEvidence(ctx, tx, stream, eventID); err != nil {
			return err
		}
	}
	var result sql.Result
	if live {
		stateObserved := stream.LastObserved
		if eventID != "" {
			// A delayed signed start describes when the stream began,
			// not a claim that it remains live at delivery time.
			stateObserved = stream.StartedAt
		}
		// Do not close other open streams using an invented exact time.
		// A later live observation invalidates a polling-only offline bound for
		// this same stream. A stale observation or a signed end cannot reopen it.
		result, err = tx.ExecContext(ctx, `INSERT INTO streams(channel,broadcaster_id,title,start_ms,observed_ms) VALUES(?,?,?,?,?)
ON CONFLICT(channel,start_ms) DO UPDATE SET
 title=CASE WHEN excluded.observed_ms>=streams.observed_ms AND streams.end_source<>'signed_webhook' THEN excluded.title ELSE streams.title END,
 end_ms=CASE WHEN streams.end_source='observed_offline' AND excluded.observed_ms>streams.observed_ms THEN NULL WHEN streams.end_source='observed_superseded' AND ?='' AND excluded.observed_ms>=streams.end_ms THEN NULL ELSE streams.end_ms END,
 end_source=CASE WHEN streams.end_source='observed_offline' AND excluded.observed_ms>streams.observed_ms THEN '' WHEN streams.end_source='observed_superseded' AND ?='' AND excluded.observed_ms>=streams.end_ms THEN '' ELSE streams.end_source END,
 observed_ms=MAX(streams.observed_ms,excluded.observed_ms)
WHERE streams.broadcaster_id=excluded.broadcaster_id`, stream.Channel, stream.BroadcasterID, stream.Title, stream.StartedAt.UnixMilli(), stateObserved.UnixMilli(), eventID, eventID)
	} else if stream.EndedAt != nil && stream.EndSource == "signed_webhook" {
		// An incompatible exact end must not overwrite a previously accepted
		// signed end; leave it for reconciliation, including the delivery ID.
		result, err = tx.ExecContext(ctx, `INSERT INTO streams(channel,broadcaster_id,title,start_ms,end_ms,end_source,observed_ms) VALUES(?,?,?,?,?,'signed_webhook',?) ON CONFLICT(channel,start_ms) DO UPDATE SET end_ms=excluded.end_ms,end_source=excluded.end_source,observed_ms=MAX(streams.observed_ms,excluded.observed_ms) WHERE streams.broadcaster_id=excluded.broadcaster_id AND (streams.end_source<>'signed_webhook' OR streams.end_ms=excluded.end_ms)`, stream.Channel, stream.BroadcasterID, stream.Title, stream.StartedAt.UnixMilli(), stream.EndedAt.UnixMilli(), stream.LastObserved.UnixMilli())
	} else {
		// Mark only the last observation bound; never invent an exact end.
		fence := stream.LastObserved
		if !stream.ObservationStarted.IsZero() {
			if stream.ObservationStarted.After(stream.LastObserved) {
				return ErrInvalid
			}
			fence = stream.ObservationStarted
		}
		_, err = tx.ExecContext(ctx, `UPDATE streams SET end_ms=?,end_source='observed_offline',observed_ms=? WHERE channel=? AND broadcaster_id=? AND end_ms IS NULL AND start_ms<=? AND observed_ms<=?`, stream.LastObserved.UnixMilli(), stream.LastObserved.UnixMilli(), stream.Channel, stream.BroadcasterID, fence.UnixMilli(), fence.UnixMilli())
	}
	if err != nil {
		return err
	}
	if result != nil {
		n, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			if eventID != "" {
				return recordStreamConflict(ctx, tx, stream, eventID)
			}
			return ErrConflict
		}
	}
	if live || stream.EndedAt != nil {
		// A later known start can bound a previously observed open interval,
		// but never supplies that interval's exact end. A contradictory live
		// observation or signed overlap is deliberately not "repaired".
		if _, err = tx.ExecContext(ctx, `UPDATE streams SET end_ms=?,end_source='observed_superseded'
		 WHERE channel=? AND broadcaster_id=? AND start_ms<? AND end_ms IS NULL AND observed_ms<?`,
			stream.StartedAt.UnixMilli(), stream.Channel, stream.BroadcasterID, stream.StartedAt.UnixMilli(), stream.StartedAt.UnixMilli()); err != nil {
			return err
		}
		// If an older start arrives after a newer stream is already known,
		// the same upper-bound rule applies in reverse delivery order.
		if live {
			if _, err = tx.ExecContext(ctx, `UPDATE streams SET end_ms=(
			 SELECT MIN(x.start_ms) FROM streams x WHERE x.channel=streams.channel AND x.broadcaster_id=streams.broadcaster_id AND x.start_ms>streams.start_ms),
			 end_source='observed_superseded'
			 WHERE channel=? AND broadcaster_id=? AND start_ms=? AND end_ms IS NULL
			 AND observed_ms<(SELECT MIN(x.start_ms) FROM streams x WHERE x.channel=streams.channel AND x.broadcaster_id=streams.broadcaster_id AND x.start_ms>streams.start_ms)`,
				stream.Channel, stream.BroadcasterID, stream.StartedAt.UnixMilli()); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}
func (s *Store) Streams(ctx context.Context, channel string, limit int) ([]Stream, error) {
	channel = strings.ToLower(channel)
	if limit < 1 || limit > 200 || (channel != "" && !slugPattern.MatchString(channel)) {
		return nil, ErrInvalid
	}
	rows, err := s.db.QueryContext(ctx, `SELECT channel,broadcaster_id,title,start_ms,end_ms,end_source,observed_ms,
	 COALESCE((SELECT start_at FROM stream_event_evidence e WHERE e.channel=streams.channel AND e.start_ms=streams.start_ms AND e.end_at<>'' ORDER BY e.event_id LIMIT 1),''),
	 COALESCE((SELECT end_at FROM stream_event_evidence e WHERE e.channel=streams.channel AND e.start_ms=streams.start_ms AND e.end_at<>'' ORDER BY e.event_id LIMIT 1),''),
	 EXISTS(SELECT 1 FROM stream_lifecycle_conflicts c WHERE c.channel=streams.channel AND c.start_ms=streams.start_ms)
	 FROM streams WHERE (?='' OR channel=?) ORDER BY start_ms DESC,channel LIMIT ?`, channel, channel, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]Stream, 0, limit)
	for rows.Next() {
		var item Stream
		var start, obs int64
		var end sql.NullInt64
		var exactStart, exactEnd string
		var conflict bool
		if err = rows.Scan(&item.Channel, &item.BroadcasterID, &item.Title, &start, &end, &item.EndSource, &obs, &exactStart, &exactEnd, &conflict); err != nil {
			return nil, err
		}
		item.StartedAt = time.UnixMilli(start).UTC()
		item.LastObserved = time.UnixMilli(obs).UTC()
		if end.Valid {
			t := time.UnixMilli(end.Int64).UTC()
			item.EndedAt = &t
			item.VODStatus = "unverified"
		} else {
			item.VODStatus = "stream_open_or_unknown"
		}
		if exactStart != "" && exactEnd != "" && item.EndSource == "signed_webhook" {
			a, ea := time.Parse(time.RFC3339Nano, exactStart)
			b, eb := time.Parse(time.RFC3339Nano, exactEnd)
			if ea != nil || eb != nil || a.UnixMilli() != start || !end.Valid || b.UnixMilli() != end.Int64 {
				return nil, ErrConflict
			}
			item.StartedAt, item.EndedAt = a.UTC(), &b
		}
		if conflict {
			item.VODStatus = "lifecycle_conflict"
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

// StreamIdentityCompatible guards the first provider-ID binding of an older
// slug-only registration. Never attach another broadcaster to its archive.
func (s *Store) StreamIdentityCompatible(ctx context.Context, channel, broadcaster string) (bool, error) {
	if !slugPattern.MatchString(channel) || broadcaster == "" {
		return false, ErrInvalid
	}
	var conflicts bool
	err := s.db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM streams WHERE channel=? AND broadcaster_id<>?)", channel, broadcaster).Scan(&conflicts)
	return !conflicts, err
}
