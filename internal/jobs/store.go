// Package jobs implements the durable task queue. All ownership changes are
// fenced by a random lease token; uncertain interrupted jobs need review.
package jobs

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/jobschema"
	_ "modernc.org/sqlite"
)

type State string

const (
	Queued       State = "queued"
	Running      State = "running"
	Succeeded    State = "succeeded"
	Failed       State = "failed"
	Canceled     State = "canceled"
	NeedsReview  State = "needs_review"
	WaitingSpace State = "waiting_space"
)

var (
	ErrNotFound        = errors.New("not found")
	ErrConflict        = errors.New("conflicting operation")
	ErrLeaseLost       = errors.New("job lease lost")
	ErrInvalid         = errors.New("invalid request")
	ErrCancelRequested = errors.New("job cancellation requested")
)

type Job struct {
	Schedule
	ChannelID        string           `json:"channel_id,omitempty"`
	ChannelPaused    bool             `json:"channel_paused"`
	DependsOn        []string         `json:"depends_on,omitempty"`
	DependencyStatus DependencyStatus `json:"dependency_status"`
	RetryNotBefore   *time.Time       `json:"retry_not_before,omitempty"`
	ID               string           `json:"id"`
	Kind             string           `json:"kind"`
	State            State            `json:"state"`
	Payload          json.RawMessage  `json:"payload"`
	PayloadSHA256    string           `json:"-"`
	Progress         int              `json:"progress"`
	Attempts         int              `json:"attempts"`
	Error            string           `json:"error,omitempty"`
	Result           json.RawMessage  `json:"result,omitempty"`
	CreatedAt        time.Time        `json:"created_at"`
	UpdatedAt        time.Time        `json:"updated_at"`
	CancelRequested  bool             `json:"cancel_requested"`
	LeaseToken       string           `json:"-"`
	// FreshUploadRetry is durable proof that an upload stopped for space
	// before its first authorized provider write. BeginEffect consumes it.
	FreshUploadRetry bool `json:"-"`
	// Once a partial transfer is authorized for continuation, a later
	// attempt must never silently start from an empty destination.
	DownloadResumeRequired bool `json:"-"`
}

type Request struct {
	Schedule
	ChannelID string          `json:"channel_id,omitempty"`
	DependsOn []string        `json:"depends_on,omitempty"`
	Kind      string          `json:"kind"`
	Key       string          `json:"idempotency_key"`
	Payload   json.RawMessage `json:"payload"`
}

type Store struct{ db *sql.DB }

// fenceStoreWrite acquires SQLite's write lock before a read-modify-write
// transaction takes a snapshot. Otherwise a competing commit can make a
// deferred reader fail to upgrade with SQLITE_BUSY_SNAPSHOT.
func fenceStoreWrite(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, "UPDATE settings SET value=value WHERE key='paused'")
	return err
}

type Schedule struct {
	Priority  int        `json:"priority"`
	NotBefore *time.Time `json:"not_before,omitempty"`
}

func (v Schedule) notBeforeMillis() (int64, error) {
	if v.Priority < -1 || v.Priority > 1 {
		return 0, ErrInvalid
	}
	if v.NotBefore == nil {
		return 0, nil
	}
	// Round up so even a sub-millisecond timestamp is never claimed early.
	utc := v.NotBefore.UTC()
	if utc.Year() < 1970 || utc.Year() > 9999 {
		return 0, ErrInvalid
	}
	ms := utc.UnixMilli()
	if utc.Nanosecond()%1_000_000 != 0 {
		ms++
	}
	if ms > 253402300799999 {
		return 0, ErrInvalid
	}
	return ms, nil
}

func Open(ctx context.Context, path string) (*Store, error) {
	if !filepath.IsAbs(path) {
		return nil, fmt.Errorf("%w: absolute database path required", ErrInvalid)
	}
	// SQLite receives a literal filename, avoiding arbitrary DSN query options.
	// The application's data directory is trusted configuration.
	if strings.ContainsAny(path, "?#") {
		return nil, fmt.Errorf("%w: unsupported database path", ErrInvalid)
	}
	db, err := sql.Open("sqlite", filepath.ToSlash(path))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	s := &Store{db: db}
	for _, statement := range []string{
		"PRAGMA busy_timeout=5000", "PRAGMA journal_mode=WAL", "PRAGMA synchronous=FULL",
		"PRAGMA foreign_keys=ON", "PRAGMA cache_size=-4096", "PRAGMA temp_store=FILE",
	} {
		if _, err = db.ExecContext(ctx, statement); err != nil {
			db.Close()
			return nil, err
		}
	}
	if err = s.migrate(ctx, path); err != nil {
		db.Close()
		return nil, err
	}
	if _, err = s.DataID(ctx); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) Close() error { return s.db.Close() }

// DataID identifies a local project database, not a process, user or secret.
// Sanitized portable restores deliberately omit it and generate a new ID.
func (s *Store) DataID(ctx context.Context) (string, error) {
	var value string
	err := s.db.QueryRowContext(ctx, "SELECT value FROM settings WHERE key='data_id_v1'").Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		var random [16]byte
		if _, err = rand.Read(random[:]); err != nil {
			return "", err
		}
		if _, err = s.db.ExecContext(ctx, "INSERT INTO settings(key,value) VALUES('data_id_v1',?) ON CONFLICT(key) DO NOTHING", hex.EncodeToString(random[:])); err != nil {
			return "", err
		}
		err = s.db.QueryRowContext(ctx, "SELECT value FROM settings WHERE key='data_id_v1'").Scan(&value)
	}
	if err != nil {
		return "", err
	}
	if b, e := hex.DecodeString(value); e != nil || len(b) != 16 || strings.ToLower(value) != value {
		return "", ErrInvalid
	}
	return value, nil
}

func (s *Store) migrate(ctx context.Context, path string) error {
	var previous int
	if err := s.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&previous); err != nil {
		return err
	}
	if previous > 0 && previous < 5 {
		if err := s.backupBeforeMigration(ctx, path, previous); err != nil {
			return fmt.Errorf("pre-migration backup: %w", err)
		}
	}
	if previous < 0 {
		return fmt.Errorf("invalid database schema %d", previous)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var version int
	if err = tx.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return err
	}
	if version > 5 {
		return fmt.Errorf("database schema %d is newer than supported schema 5", version)
	}
	if version == 0 {
		for _, q := range []string{
			`CREATE TABLE jobs (
                id TEXT PRIMARY KEY, kind TEXT NOT NULL, idem_key TEXT NOT NULL UNIQUE,
                payload TEXT NOT NULL, state TEXT NOT NULL CHECK(state IN ('queued','running','succeeded','failed','canceled','needs_review','waiting_space')),
                progress INTEGER NOT NULL DEFAULT 0 CHECK(progress BETWEEN 0 AND 100),
                attempts INTEGER NOT NULL DEFAULT 0, error TEXT NOT NULL DEFAULT '', result TEXT,
                created_ms INTEGER NOT NULL, updated_ms INTEGER NOT NULL,
                cancel_requested INTEGER NOT NULL DEFAULT 0 CHECK(cancel_requested IN (0,1)),
                lease_token TEXT NOT NULL DEFAULT '', lease_until_ms INTEGER NOT NULL DEFAULT 0
            )`,
			"CREATE INDEX jobs_queue ON jobs(state,created_ms,id)",
			"CREATE INDEX jobs_lease ON jobs(state,lease_until_ms)",
			"CREATE TABLE settings (key TEXT PRIMARY KEY,value TEXT NOT NULL)",
			"INSERT INTO settings(key,value) VALUES('paused','0')",
			`CREATE TABLE channels (id TEXT PRIMARY KEY, platform TEXT NOT NULL, slug TEXT NOT NULL, created_ms INTEGER NOT NULL, UNIQUE(platform,slug))`,
			`CREATE TABLE projects (id TEXT PRIMARY KEY,name TEXT NOT NULL,document TEXT NOT NULL,revision INTEGER NOT NULL DEFAULT 1,created_ms INTEGER NOT NULL,updated_ms INTEGER NOT NULL)`,
			`CREATE TABLE assets (id TEXT PRIMARY KEY,name TEXT NOT NULL,filename TEXT NOT NULL UNIQUE,bytes INTEGER NOT NULL CHECK(bytes>0),sha256 TEXT NOT NULL,created_ms INTEGER NOT NULL)`,
			"PRAGMA user_version=1",
		} {
			if _, err = tx.ExecContext(ctx, q); err != nil {
				return err
			}
		}
	}
	if version < 2 {
		if _, err = tx.ExecContext(ctx, `CREATE TABLE youtube_accounts (id TEXT PRIMARY KEY,label TEXT NOT NULL,channel_id TEXT NOT NULL UNIQUE,created_ms INTEGER NOT NULL)`); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, "PRAGMA user_version=2"); err != nil {
			return err
		}
	}
	if version < 3 {
		if _, err = tx.ExecContext(ctx, `CREATE TABLE workflows (id TEXT PRIMARY KEY,channel TEXT NOT NULL,source_id TEXT NOT NULL,spec TEXT NOT NULL,download_job_id TEXT NOT NULL UNIQUE REFERENCES jobs(id),upload_job_id TEXT UNIQUE REFERENCES jobs(id),canceled INTEGER NOT NULL DEFAULT 0 CHECK(canceled IN (0,1)),error TEXT NOT NULL DEFAULT '',created_ms INTEGER NOT NULL,updated_ms INTEGER NOT NULL,UNIQUE(channel,source_id))`); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `CREATE INDEX workflows_pending ON workflows(canceled,upload_job_id,created_ms,id)`); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, "PRAGMA user_version=3"); err != nil {
			return err
		}
	}
	if version < 4 {
		for _, q := range []string{jobschema.AddPriority, jobschema.AddNotBefore, jobschema.DispatchIndex, jobschema.HistoryIndex, "PRAGMA user_version=4"} {
			if _, err = tx.ExecContext(ctx, q); err != nil {
				return err
			}
		}
	}
	if version < 5 {
		for _, q := range []string{
			jobschema.JobDependencies, jobschema.DependencyReverseIndex,
			jobschema.BackfillWorkflowDependencies, jobschema.KickChannelTracking,
			jobschema.AddRetryNotBefore, jobschema.DropDispatchIndex, jobschema.RetryDispatchIndex,
			jobschema.AddJobChannelID, jobschema.ChannelQueueIndex,
			jobschema.BackfillDownloadChannel, jobschema.BackfillUploadChannel,
			"PRAGMA user_version=5",
		} {
			if _, err = tx.ExecContext(ctx, q); err != nil {
				return err
			}
		}
	}
	// Earlier builds could terminal-cancel a resumed upload that already
	// recorded a remote identity. Preserve that evidence and restore the
	// account deletion guard by making these rows review-only again. Rows
	// without durable evidence are not guessed to have remote effects.
	if _, err = tx.ExecContext(ctx, `UPDATE jobs SET state='needs_review',cancel_requested=1,
		error='Previously canceled upload has recorded provider effects; reconciliation required.',updated_ms=?
		WHERE kind='youtube_upload' AND state='canceled' AND (`+knownUploadResultSQL+` OR `+ambiguousUploadMarkerSQL+`)`, time.Now().UnixMilli()); err != nil {
		return err
	}
	return tx.Commit()
}

func randomID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

// Use a reserved settings namespace to persist upload retry provenance without
// a schema migration. Absence is never proof of freshness on a retry.
const uploadRetryPrefix = "upload_retry_v1:"
const freshUploadSQL = `EXISTS(SELECT 1 FROM settings WHERE key='` + uploadRetryPrefix + `' || jobs.id AND value='fresh')`
const ambiguousUploadMarkerSQL = `EXISTS(SELECT 1 FROM settings WHERE key='` + uploadRetryPrefix + `' || jobs.id AND value<>'fresh')`
const knownUploadResultSQL = `(CASE WHEN json_valid(result) THEN COALESCE(json_extract(result,'$.video.id'),'')<>'' ELSE 0 END)`
const columns = `id,kind,state,payload,progress,attempts,error,result,created_ms,updated_ms,cancel_requested,lease_token,priority,not_before_ms,retry_not_before_ms, (kind='youtube_upload' AND state IN ('queued','running','waiting_space') AND ` + freshUploadSQL + `),` + dependencyColumns + `,COALESCE(channel_id,''),` + channelPausedSQL + `,` + downloadResumeRequiredSQL

type scanner interface{ Scan(...any) error }

func scanJob(row scanner) (Job, error) {
	var j Job
	var payload string
	var dependencies string
	var result sql.NullString
	var created, updated, notBefore, retryNotBefore int64
	var cancel int
	err := row.Scan(&j.ID, &j.Kind, &j.State, &payload, &j.Progress, &j.Attempts, &j.Error, &result, &created, &updated, &cancel, &j.LeaseToken, &j.Priority, &notBefore, &retryNotBefore, &j.FreshUploadRetry, &dependencies, &j.DependencyStatus, &j.ChannelID, &j.ChannelPaused, &j.DownloadResumeRequired)
	if errors.Is(err, sql.ErrNoRows) {
		return Job{}, ErrNotFound
	}
	if err != nil {
		return Job{}, err
	}
	if err := json.Unmarshal([]byte(dependencies), &j.DependsOn); err != nil {
		return Job{}, err
	}
	j.Payload = json.RawMessage(payload)
	canonicalPayload, err := canonicalObject(j.Payload)
	if err != nil {
		return Job{}, ErrConflict
	}
	payloadDigest := sha256.Sum256([]byte(canonicalPayload))
	j.PayloadSHA256 = hex.EncodeToString(payloadDigest[:])
	if result.Valid {
		j.Result = json.RawMessage(result.String)
	}
	j.CreatedAt = time.UnixMilli(created).UTC()
	j.UpdatedAt = time.UnixMilli(updated).UTC()
	if notBefore != 0 {
		utc := time.UnixMilli(notBefore).UTC()
		j.NotBefore = &utc
	}
	if retryNotBefore != 0 {
		utc := time.UnixMilli(retryNotBefore).UTC()
		j.RetryNotBefore = &utc
	}
	j.CancelRequested = cancel != 0
	return j, nil
}

func canonicalObject(raw json.RawMessage) (string, error) {
	if len(raw) == 0 {
		raw = json.RawMessage("{}")
	}
	if len(raw) > 1<<20 {
		return "", fmt.Errorf("%w: payload exceeds 1 MiB", ErrInvalid)
	}
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil || m == nil || !json.Valid(raw) {
		return "", fmt.Errorf("%w: expected JSON object", ErrInvalid)
	}
	b, err := json.Marshal(m)
	return string(b), err
}

func (s *Store) Create(ctx context.Context, r Request) (Job, bool, error) {
	if r.Kind == ChatImportKind || strings.HasPrefix(r.Key, chatImportPrefix) {
		return Job{}, false, ErrInvalid
	}
	return s.createWithChat(ctx, r, "", nil)
}

func (s *Store) createWithChat(ctx context.Context, r Request, dataID string, archive []byte) (Job, bool, error) {
	if len(r.Kind) == 0 || len(r.Kind) > 80 || len(r.Key) == 0 || len(r.Key) > 200 {
		return Job{}, false, ErrInvalid
	}
	payload, err := canonicalObject(r.Payload)
	if err != nil {
		return Job{}, false, err
	}
	notBefore, err := r.Schedule.notBeforeMillis()
	if err != nil {
		return Job{}, false, err
	}
	prerequisites, err := normalizeDependencies(r.DependsOn)
	if err != nil {
		return Job{}, false, err
	}
	id, err := randomID()
	if err != nil {
		return Job{}, false, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Job{}, false, err
	}
	defer tx.Rollback()
	if r.ChannelID != "" {
		if err := fenceStoreWrite(ctx, tx); err != nil {
			return Job{}, false, err
		}
		if err := checkQueueChannel(ctx, tx, r.ChannelID); err != nil {
			return Job{}, false, err
		}
	}
	now := time.Now().UnixMilli()
	// Acquire the write lock before validating the edges. Claim cannot see the
	// new job until its complete prerequisite set is committed.
	res, err := tx.ExecContext(ctx, `INSERT INTO jobs(id,kind,idem_key,payload,state,created_ms,updated_ms,priority,not_before_ms,channel_id) VALUES(?,?,?,?,'queued',?,?,?,?,?) ON CONFLICT(idem_key) DO NOTHING`, id, r.Kind, r.Key, payload, now, now, r.Priority, notBefore, nullableChannelID(r.ChannelID))
	if err != nil {
		return Job{}, false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return Job{}, false, err
	}
	if n == 1 {
		if err := checkTransferIdentity(ctx, tx, r.Kind, payload, id, true); err != nil {
			return Job{}, false, err
		}
		if err := addDependencies(ctx, tx, id, prerequisites); err != nil {
			return Job{}, false, err
		}
		if err := failNewBlockedJob(ctx, tx, id); err != nil {
			return Job{}, false, err
		}
	}
	j, err := scanJob(tx.QueryRowContext(ctx, "SELECT "+columns+" FROM jobs WHERE idem_key=?", r.Key))
	if err != nil {
		return Job{}, false, err
	}
	if containsDependency(prerequisites, j.ID) {
		return Job{}, false, fmt.Errorf("%w: self dependency", ErrInvalid)
	}
	if j.Kind != r.Kind || string(j.Payload) != payload || j.ChannelID != r.ChannelID || !sameDependencies(j.DependsOn, prerequisites) {
		return Job{}, false, ErrConflict
	}
	if archive != nil {
		if err = stageChat(ctx, tx, j.ID, dataID, archive, n == 1); err != nil {
			return Job{}, false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return Job{}, false, err
	}
	return j, n == 1, nil
}

// SetSchedule and Claim compete in the same SQLite write transaction order.
// An already claimed job cannot have its dispatch settings changed.
func (s *Store) SetSchedule(ctx context.Context, id string, schedule Schedule, expected *Schedule) (Job, error) {
	return s.setSchedule(ctx, id, schedule, expected, "")
}

// SetWaveformSchedule requires the current data identity in the same write
// that changes the queued job. The HTTP caller also fences the Core instance.
func (s *Store) SetWaveformSchedule(ctx context.Context, id string, schedule Schedule, expected *Schedule, dataID string) (Job, error) {
	if !validChannelID(dataID) || expected == nil {
		return Job{}, ErrConflict
	}
	return s.setSchedule(ctx, id, schedule, expected, dataID)
}

func (s *Store) setSchedule(ctx context.Context, id string, schedule Schedule, expected *Schedule, dataID string) (Job, error) {
	notBefore, err := schedule.notBeforeMillis()
	if err != nil {
		return Job{}, err
	}
	query := `UPDATE jobs SET priority=?,not_before_ms=?,
		updated_ms=MAX(updated_ms,CAST(unixepoch('subsec')*1000 AS INTEGER))
		WHERE id=? AND state='queued'`
	args := []any{schedule.Priority, notBefore, id}
	if dataID == "" {
		query += " AND kind<>'media_waveform'"
	} else {
		query += " AND kind='media_waveform' AND EXISTS(SELECT 1 FROM settings WHERE key='data_id_v1' AND value=?)"
		args = append(args, dataID)
	}
	if expected != nil {
		previous, err := expected.notBeforeMillis()
		if err != nil {
			return Job{}, err
		}
		query += " AND priority=? AND not_before_ms=?"
		args = append(args, expected.Priority, previous)
	}
	job, err := scanJob(s.db.QueryRowContext(ctx, query+" RETURNING "+columns, args...))
	if errors.Is(err, ErrNotFound) {
		if _, lookupErr := s.Get(ctx, id); lookupErr != nil {
			return Job{}, lookupErr
		}
		return Job{}, ErrConflict
	}
	return job, err
}

func (s *Store) Get(ctx context.Context, id string) (Job, error) {
	return scanJob(s.db.QueryRowContext(ctx, "SELECT "+columns+" FROM jobs WHERE id=?", id))
}

func (s *Store) List(ctx context.Context, cursor string, limit int) ([]Job, string, error) {
	if limit < 1 || limit > 200 {
		return nil, "", ErrInvalid
	}
	var rows *sql.Rows
	var err error
	if cursor == "" {
		rows, err = s.db.QueryContext(ctx, "SELECT "+columns+" FROM jobs ORDER BY created_ms DESC,id DESC LIMIT ?", limit+1)
	} else {
		var ms int64
		if err = s.db.QueryRowContext(ctx, "SELECT created_ms FROM jobs WHERE id=?", cursor).Scan(&ms); errors.Is(err, sql.ErrNoRows) {
			return nil, "", ErrInvalid
		} else if err != nil {
			return nil, "", err
		}
		rows, err = s.db.QueryContext(ctx, "SELECT "+columns+" FROM jobs WHERE (created_ms,id)<(?,?) ORDER BY created_ms DESC,id DESC LIMIT ?", ms, cursor, limit+1)
	}
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()
	result := make([]Job, 0, limit)
	for rows.Next() {
		j, e := scanJob(rows)
		if e != nil {
			return nil, "", e
		}
		result = append(result, j)
	}
	if err = rows.Err(); err != nil {
		return nil, "", err
	}
	next := ""
	if len(result) > limit {
		result = result[:limit]
		next = result[len(result)-1].ID
	}
	return result, next, nil
}

func (s *Store) Paused(ctx context.Context) (bool, error) {
	var value string
	err := s.db.QueryRowContext(ctx, "SELECT value FROM settings WHERE key='paused'").Scan(&value)
	return value == "1", err
}

func (s *Store) SetPaused(ctx context.Context, paused bool) error {
	value := "0"
	if paused {
		value = "1"
	}
	_, err := s.db.ExecContext(ctx, "UPDATE settings SET value=? WHERE key='paused'", value)
	return err
}

// Keep the database clock as an uncast numeric expression. An INTEGER cast on
// its result prevents SQLite from using the time range of the expression index.
const nextDueJobBase = `(SELECT id FROM jobs INDEXED BY jobs_dispatch WHERE state='queued' AND priority=?
	AND ` + jobschema.RetryEligibility + `<=unixepoch('subsec')*1000
	AND cancel_requested=0 AND NOT ` + dependencyUnreadySQL + `
	AND NOT ` + channelPausedSQL
const nextDueJobOrder = ` ORDER BY ` + jobschema.RetryEligibility + `,created_ms,id LIMIT 1)`
const nextDueJob = nextDueJobBase + nextDueJobOrder

// Claim is a single atomic write, also across multiple core processes. At most
// one job can run in this database; no job starts while paused.
func (s *Store) Claim(ctx context.Context, lease time.Duration) (Job, error) {
	if lease < time.Second {
		return Job{}, ErrInvalid
	}
	token, err := randomID()
	if err != nil {
		return Job{}, err
	}
	// At most three index seeks, including when every high priority job is
	// scheduled far into the future. Equal priorities use eligibility time.
	return scanJob(s.db.QueryRowContext(ctx, `UPDATE jobs SET state='running',attempts=attempts+1,lease_token=?,
        lease_until_ms=CAST(unixepoch('subsec')*1000 AS INTEGER)+?,updated_ms=CAST(unixepoch('subsec')*1000 AS INTEGER)
        WHERE id=coalesce(`+nextDueJob+`,`+nextDueJob+`,`+nextDueJob+`)
        AND state='queued' AND cancel_requested=0 AND NOT `+dependencyUnreadySQL+` AND NOT `+channelPausedSQL+`
        AND NOT EXISTS(SELECT 1 FROM jobs WHERE state='running')
        AND (SELECT value FROM settings WHERE key='paused')='0'
        RETURNING `+columns, token, lease.Milliseconds(), 1, 0, -1))
}

// Heartbeat fails once a lease expires; old owners can no longer complete.
func (s *Store) Heartbeat(ctx context.Context, id, token string, lease time.Duration) (bool, error) {
	if lease < time.Second {
		return false, ErrInvalid
	}
	var cancel int
	err := s.db.QueryRowContext(ctx, `UPDATE jobs SET lease_until_ms=CAST(unixepoch('subsec')*1000 AS INTEGER)+?,
        updated_ms=CAST(unixepoch('subsec')*1000 AS INTEGER)
        WHERE id=? AND state='running' AND lease_token=? AND lease_until_ms>CAST(unixepoch('subsec')*1000 AS INTEGER)
        RETURNING cancel_requested`, lease.Milliseconds(), id, token).Scan(&cancel)
	if errors.Is(err, sql.ErrNoRows) {
		return false, ErrLeaseLost
	}
	return cancel != 0, err
}

// HeartbeatChecked renews only the exact payload revision originally claimed
// by Runner. The revision comparison and lease extension share one transaction.
func (s *Store) HeartbeatChecked(ctx context.Context, snapshot Job, lease time.Duration) (bool, error) {
	if snapshot.ID == "" || snapshot.LeaseToken == "" || len(snapshot.PayloadSHA256) != 64 || lease < time.Second {
		return false, ErrInvalid
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	j, err := lockRunning(ctx, tx, snapshot.ID, snapshot.LeaseToken)
	if err != nil {
		return false, err
	}
	if j.PayloadSHA256 != snapshot.PayloadSHA256 {
		return false, ErrConflict
	}
	res, err := tx.ExecContext(ctx, `UPDATE jobs SET lease_until_ms=CAST(unixepoch('subsec')*1000 AS INTEGER)+?,
		updated_ms=CAST(unixepoch('subsec')*1000 AS INTEGER)
		WHERE id=? AND state='running' AND lease_token=? AND lease_until_ms>CAST(unixepoch('subsec')*1000 AS INTEGER)
		AND payload=? AND updated_ms=?`, lease.Milliseconds(), j.ID, snapshot.LeaseToken, string(j.Payload), j.UpdatedAt.UnixMilli())
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	if n != 1 {
		return false, ErrLeaseLost
	}
	if err = tx.Commit(); err != nil {
		return false, err
	}
	return j.CancelRequested, nil
}

// CheckLease is a non-consuming fence for pre-handler and read-only checks.
// Unlike BeginEffect, it does not authorize a provider mutation or change
// upload retry provenance.
func (s *Store) CheckLease(ctx context.Context, id, token string) error {
	return checkEffect(s.db.QueryRowContext(ctx, `UPDATE jobs SET
		updated_ms=CASE WHEN cancel_requested=0 THEN CAST(unixepoch('subsec')*1000 AS INTEGER) ELSE updated_ms END
		WHERE id=? AND state='running' AND lease_token=? AND lease_until_ms>CAST(unixepoch('subsec')*1000 AS INTEGER)
		RETURNING cancel_requested`, id, token))
}

func (s *Store) CheckLeaseChecked(ctx context.Context, snapshot Job) error {
	if snapshot.ID == "" || snapshot.LeaseToken == "" || len(snapshot.PayloadSHA256) != 64 {
		return ErrConflict
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	j, err := lockRunning(ctx, tx, snapshot.ID, snapshot.LeaseToken)
	if err != nil {
		return err
	}
	if j.PayloadSHA256 != snapshot.PayloadSHA256 {
		return ErrConflict
	}
	if j.CancelRequested {
		return ErrCancelRequested
	}
	return tx.Commit()
}

// lockRunning obtains the SQLite write lock before inspecting provenance or
// cancellation. All changes made using this transaction are serialized with
// Cancel, CancelWorkflow and other lease owners, including other connections.
func lockRunning(ctx context.Context, tx *sql.Tx, id, token string) (Job, error) {
	j, err := scanJob(tx.QueryRowContext(ctx, `UPDATE jobs SET updated_ms=updated_ms
		WHERE id=? AND state='running' AND lease_token=? AND lease_until_ms>CAST(unixepoch('subsec')*1000 AS INTEGER)
		RETURNING `+columns, id, token))
	if errors.Is(err, ErrNotFound) {
		return Job{}, ErrLeaseLost
	}
	return j, err
}

func setUploadRetry(ctx context.Context, tx *sql.Tx, id, value string) error {
	if value == "" {
		_, err := tx.ExecContext(ctx, `DELETE FROM settings WHERE key=?`, uploadRetryPrefix+id)
		return err
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO settings(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, uploadRetryPrefix+id, value)
	return err
}

// BeginEffect is the linearization point for starting a new external effect.
// A cancellation that commits first prevents authorization. For uploads the
// same transaction durably records possible effects and consumes fresh retry
// permission before the caller sends its first provider mutation.
func (s *Store) BeginEffect(ctx context.Context, id, token string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	j, err := lockRunning(ctx, tx, id, token)
	if err != nil {
		return err
	}
	if j.CancelRequested {
		return ErrCancelRequested
	}
	if err = checkRunnerTransferAdmissionTx(ctx, tx, j); err != nil {
		return err
	}
	if j.Kind == "youtube_upload" {
		if err = setUploadRetry(ctx, tx, id, "ambiguous"); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// Progress also refuses a canceled lease, so handlers that already check
// progress can stop without waiting for the next heartbeat.
func (s *Store) Progress(ctx context.Context, id, token string, progress int) error {
	if progress < 0 || progress > 99 {
		return ErrInvalid
	}
	return checkEffect(s.db.QueryRowContext(ctx, `UPDATE jobs SET
		progress=CASE WHEN cancel_requested=0 THEN MAX(progress,?) ELSE progress END,
		updated_ms=CASE WHEN cancel_requested=0 THEN CAST(unixepoch('subsec')*1000 AS INTEGER) ELSE updated_ms END
		WHERE id=? AND state='running' AND lease_token=? AND lease_until_ms>CAST(unixepoch('subsec')*1000 AS INTEGER)
		RETURNING cancel_requested`, progress, id, token))
}

func (s *Store) ProgressChecked(ctx context.Context, snapshot Job, progress int) error {
	if snapshot.ID == "" || snapshot.LeaseToken == "" || len(snapshot.PayloadSHA256) != 64 || progress < 0 || progress > 99 {
		return ErrInvalid
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	j, err := lockRunning(ctx, tx, snapshot.ID, snapshot.LeaseToken)
	if err != nil {
		return err
	}
	if j.PayloadSHA256 != snapshot.PayloadSHA256 {
		return ErrConflict
	}
	if j.CancelRequested {
		return ErrCancelRequested
	}
	res, err := tx.ExecContext(ctx, `UPDATE jobs SET progress=MAX(progress,?),
		updated_ms=CAST(unixepoch('subsec')*1000 AS INTEGER)
		WHERE id=? AND state='running' AND cancel_requested=0 AND lease_token=?
		AND lease_until_ms>CAST(unixepoch('subsec')*1000 AS INTEGER) AND payload=? AND updated_ms=?`,
		progress, j.ID, snapshot.LeaseToken, string(j.Payload), j.UpdatedAt.UnixMilli())
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrLeaseLost
	}
	return tx.Commit()
}

func checkEffect(row scanner) error {
	var requested int
	if err := row.Scan(&requested); errors.Is(err, sql.ErrNoRows) {
		return ErrLeaseLost
	} else if err != nil {
		return err
	}
	if requested != 0 {
		return ErrCancelRequested
	}
	return nil
}

func (s *Store) Finish(ctx context.Context, id, token string, state State, result json.RawMessage, message string) error {
	_, err := s.finish(ctx, id, token, state, result, message, false)
	return err
}

// finish classifies an interruption using the durable cancellation flag in
// the same fenced write that records the outcome. Known success and ambiguous
// effects reported by the handler are preserved, even after cancellation.
func (s *Store) finish(ctx context.Context, id, token string, state State, result json.RawMessage, message string, interrupted bool) (State, error) {
	return s.finishWithRecovery(ctx, id, token, state, result, message, interrupted, false, 0)
}

func (s *Store) finishWithRecovery(ctx context.Context, id, token string, state State, result json.RawMessage, message string, interrupted, checkpointRequired bool, retryAfter time.Duration) (State, error) {
	return s.finishWithRecoveryExpected(ctx, id, token, "", state, result, message, interrupted, checkpointRequired, retryAfter)
}

// finishWithRecoveryChecked is the production runner path. It fences the
// original claimed payload revision inside the same write transaction as the
// terminal/review transition.
func (s *Store) finishWithRecoveryChecked(ctx context.Context, snapshot Job, state State, result json.RawMessage, message string, interrupted, checkpointRequired bool, retryAfter time.Duration) (State, error) {
	if snapshot.ID == "" || snapshot.LeaseToken == "" || len(snapshot.PayloadSHA256) != 64 {
		return "", ErrConflict
	}
	return s.finishWithRecoveryExpected(ctx, snapshot.ID, snapshot.LeaseToken, snapshot.PayloadSHA256, state, result, message, interrupted, checkpointRequired, retryAfter)
}

func (s *Store) finishWithRecoveryExpected(ctx context.Context, id, token, expectedPayloadSHA256 string, state State, result json.RawMessage, message string, interrupted, checkpointRequired bool, retryAfter time.Duration) (State, error) {
	switch state {
	case Succeeded, Failed, Canceled, NeedsReview, WaitingSpace:
	default:
		return "", ErrInvalid
	}
	if len(result) > 1<<20 || (len(result) > 0 && !json.Valid(result)) {
		return "", ErrInvalid
	}
	if len(message) > 2048 {
		message = message[:2048]
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	j, err := lockRunning(ctx, tx, id, token)
	if err != nil {
		return "", err
	}
	if expectedPayloadSHA256 != "" && j.PayloadSHA256 != expectedPayloadSHA256 {
		return "", ErrConflict
	}
	if interrupted && (state == Canceled || state == Failed) {
		if j.CancelRequested {
			state = Canceled
		} else {
			state = NeedsReview
			message = "Worker interrupted without an explicit cancel request; reconcile partial effects before retrying."
		}
	}
	// Cancellation may commit after the handler reports waiting for disk space
	// but before Finish obtains its write lock. Never revive a canceled job.
	if state == WaitingSpace && j.CancelRequested {
		state = Canceled
	}
	// Source waveform analysis is a pure read. Unlike a completed upload
	// or published media artifact, its result can be discarded without
	// losing evidence of an irreversible effect. Fence the late cancel in
	// this same transaction, including after a handler returned success.
	if j.Kind == "media_waveform" {
		if j.CancelRequested {
			state, message = Canceled, "Audio waveform analysis canceled; no result published."
		} else if interrupted || (state == Succeeded && (len(result) == 0 || len(result) > 256<<10)) {
			state, message = NeedsReview, "Audio waveform attempt interrupted or incomplete; start a new explicit analysis."
		}
		if state != Succeeded {
			result = nil
		}
	}
	if j.Kind == "multitrack_full_export" {
		if state == Succeeded {
			verified, e := finishFullRenderTx(ctx, tx, j, result)
			if errors.Is(e, ErrConflict) || errors.Is(e, ErrNotFound) || errors.Is(e, ErrInvalid) {
				// No catalog insertion may survive a failed proof. Validation
				// errors are returned before the INSERT by finishFullRenderTx.
				state = NeedsReview
				result = nil
				message = "Full render final proof, saved revision or ownership requires reconciliation."
			} else if e != nil {
				return "", e
			} else {
				result = verified
			}
		} else {
			cp, e := loadRenderCheckpoint(ctx, tx, j.ID)
			if e == nil && cp.Final != nil {
				state = NeedsReview
				result = nil
				message = "Full render final proof retained; explicit reconciliation required."
			} else if e != nil && !errors.Is(e, ErrNotFound) && !errors.Is(e, ErrConflict) {
				return "", e
			}
		}
	}
	if j.Kind == "media_proxy" && state == Succeeded {
		// Both new outputs and cache hits must still have an eligible source
		// when the terminal result becomes durable. Preserve the registered
		// asset and sealed receipt for review; never expose a false success.
		if e := checkProxyPublicationSourceTx(ctx, tx, j); e != nil {
			if !errors.Is(e, ErrConflict) && !errors.Is(e, ErrNotFound) && !errors.Is(e, ErrInvalid) {
				return "", e
			}
			state = NeedsReview
			result = nil
			message = "Preview source or publication authorization changed; reconcile retained evidence before any retry."
		}
	}
	var retryMS int64
	if isDownloadKind(j.Kind) && state != Succeeded {
		registered, err := registeredDownload(ctx, tx, j.ID)
		if err != nil {
			return "", err
		}
		if registered || len(j.Result) != 0 || len(result) != 0 {
			state = NeedsReview
			message = "Download has a registered artifact or result; reconcile before any new transfer."
			if len(j.Result) != 0 {
				result = j.Result
			}
		}
		if checkpointRequired {
			if err := requireDownloadCheckpoint(ctx, tx, id); err != nil {
				return "", err
			}
		}
		// Even if shutdown prevents a normal automatic retry transaction,
		// preserve a reported provider delay with the same review transition.
		if (checkpointRequired || j.DownloadResumeRequired) && retryAfter > 0 && (state == NeedsReview || state == WaitingSpace) {
			retryMS = ceilRetryMilliseconds(retryAfter)
		}
	}
	if j.Kind == "youtube_upload" {
		var provenance string
		err = tx.QueryRowContext(ctx, `SELECT value FROM settings WHERE key=?`, uploadRetryPrefix+id).Scan(&provenance)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return "", err
		}
		// Legacy retries without proof of freshness must be treated as
		// ambiguous. A first BeginEffect also creates the ambiguous marker.
		ambiguous := (provenance != "" && provenance != "fresh") || (j.Attempts > 1 && !j.FreshUploadRetry) || uploadVideoID(j.Result) != "" || uploadVideoID(result) != ""
		if state != Succeeded && ambiguous {
			if state != NeedsReview {
				message = "Upload may have prior provider effects; reconcile before discarding or retrying."
			}
			state = NeedsReview
		}
		oldID := uploadVideoID(j.Result)
		newID := uploadVideoID(result)
		if state == Succeeded && oldID != "" && newID != "" && oldID != newID {
			state = NeedsReview
			message = "Upload result differs from the recorded provider identity; reconcile before retrying."
		}
		if state != Succeeded || oldID != "" {
			// A later interruption without a new identity cannot erase the
			// remote video already recorded by a previous attempt.
			if len(result) == 0 || (oldID != "" && newID != oldID) {
				result = j.Result
			}
		}
		marker := ""
		switch state {
		case WaitingSpace:
			marker = "fresh"
		case NeedsReview:
			marker = "ambiguous"
		}
		if err = setUploadRetry(ctx, tx, id, marker); err != nil {
			return "", err
		}
	}
	var val any
	if len(result) > 0 {
		val = string(result)
	}
	var final State
	err = tx.QueryRowContext(ctx, `UPDATE jobs SET
		state=?,progress=CASE WHEN ?='succeeded' THEN 100 ELSE progress END,
			retry_not_before_ms=CASE WHEN ?>0 THEN MAX(retry_not_before_ms,CAST(unixepoch('subsec')*1000 AS INTEGER)+?+1) ELSE retry_not_before_ms END,
		result=?,error=?,lease_token='',lease_until_ms=0,updated_ms=CAST(unixepoch('subsec')*1000 AS INTEGER)
		WHERE id=? AND state='running' AND lease_token=? AND lease_until_ms>CAST(unixepoch('subsec')*1000 AS INTEGER)
			RETURNING state`, state, state, retryMS, retryMS, val, message, id, token).Scan(&final)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrLeaseLost
	}
	if err != nil {
		return "", err
	}
	if err = failDependentJobs(ctx, tx, id); err != nil {
		return "", err
	}
	if j.Kind == ChatImportKind && final != Queued {
		if err = clearChat(ctx, tx, id); err != nil {
			return "", err
		}
	}
	if err = tx.Commit(); err != nil {
		return "", err
	}
	return final, nil
}

func uploadVideoID(raw json.RawMessage) string {
	var report struct {
		Video struct {
			ID string `json:"id"`
		} `json:"video"`
	}
	if json.Unmarshal(raw, &report) != nil {
		return ""
	}
	return report.Video.ID
}

// A queued upload with previous attempts is safe to terminal-cancel only
// when its durable marker proves no provider mutation was authorized.
const ambiguousQueuedUploadSQL = `(kind='youtube_upload' AND ((attempts>0 AND NOT ` + freshUploadSQL + `) OR ` + knownUploadResultSQL + ` OR ` + ambiguousUploadMarkerSQL + `))`
const cancelStateSQL = `CASE WHEN state='running' THEN state WHEN ` + ambiguousQueuedUploadSQL + ` THEN 'needs_review' ELSE 'canceled' END`
const cancelErrorSQL = `CASE WHEN state<>'running' AND ` + ambiguousQueuedUploadSQL + ` THEN 'Upload canceled with possible prior provider effects; reconciliation required.' ELSE error END`

func (s *Store) Cancel(ctx context.Context, id string) (Job, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Job{}, err
	}
	defer tx.Rollback()
	now := time.Now().UnixMilli()
	j, err := scanJob(tx.QueryRowContext(ctx, `UPDATE jobs SET
			state=CASE WHEN state='needs_review' THEN state ELSE `+cancelStateSQL+` END,
			error=CASE WHEN state='needs_review' THEN error ELSE `+cancelErrorSQL+` END,
	        cancel_requested=1,updated_ms=? WHERE id=? AND (state IN ('queued','running','waiting_space') OR
			(kind IN ('media_download','media_hls_download') AND state='needs_review' AND cancel_requested=0))
        RETURNING `+columns, now, id))
	if errors.Is(err, ErrNotFound) {
		existing, e := scanJob(tx.QueryRowContext(ctx, "SELECT "+columns+" FROM jobs WHERE id=?", id))
		if e != nil {
			return Job{}, e
		}
		if existing.State == Canceled || (existing.State == NeedsReview && existing.CancelRequested) {
			return existing, nil
		}
		return Job{}, ErrConflict
	}
	if err != nil {
		return Job{}, err
	}
	if err = failDependentJobs(ctx, tx, id); err != nil {
		return Job{}, err
	}
	if j.Kind == ChatImportKind && j.State == Canceled {
		if err = clearChat(ctx, tx, id); err != nil {
			return Job{}, err
		}
	}
	if err = tx.Commit(); err != nil {
		return Job{}, err
	}
	return j, err
}

// Expired operations are ambiguous, especially an interrupted external upload.
// Do not automatically retry. Require a separate reconciliation workflow.
func (s *Store) RecoverExpired(ctx context.Context) (int64, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `UPDATE jobs SET state='needs_review',lease_token='',lease_until_ms=0,
        error='Worker lease expired; reconcile external or partial effects before retrying.',updated_ms=CAST(unixepoch('subsec')*1000 AS INTEGER)
        WHERE state='running' AND lease_until_ms<=CAST(unixepoch('subsec')*1000 AS INTEGER)`)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, err
	}
	if n > 0 {
		if _, err = tx.ExecContext(ctx, `DELETE FROM settings WHERE key GLOB 'chat-import:*' AND NOT EXISTS (SELECT 1 FROM jobs WHERE jobs.id=substr(settings.key,13) AND kind='import_chat' AND state IN ('queued','running'))`); err != nil {
			return 0, err
		}
	}
	return n, tx.Commit()
}

// Requeue preserves identity and payload; only the integration may authorize
// a resume after checking its durable external checkpoint. Downloads require
// ResumeDownload's explicit evidence and snapshot fences instead.
func (s *Store) Requeue(ctx context.Context, id string, expected State) (Job, error) {
	return s.requeue(ctx, id, expected, nil)
}

// RequeueChecked consumes only the exact snapshot inspected by Core before
// resuming a protected checkpoint. No stale authorization across attempts.
func (s *Store) RequeueChecked(ctx context.Context, snapshot Job) (Job, error) {
	return s.requeue(ctx, snapshot.ID, snapshot.State, &snapshot)
}

func (s *Store) requeue(ctx context.Context, id string, expected State, snapshot *Job) (Job, error) {
	if expected != NeedsReview && expected != WaitingSpace {
		return Job{}, ErrInvalid
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Job{}, err
	}
	defer tx.Rollback()
	if snapshot != nil {
		if err = fenceStoreWrite(ctx, tx); err != nil {
			return Job{}, err
		}
		current, e := scanJob(tx.QueryRowContext(ctx, "SELECT "+columns+" FROM jobs WHERE id=?", id))
		if e != nil {
			return Job{}, e
		}
		if current.Kind != snapshot.Kind || current.State != snapshot.State || current.Attempts != snapshot.Attempts || current.Progress != snapshot.Progress || current.Error != snapshot.Error || !current.CreatedAt.Equal(snapshot.CreatedAt) || !current.UpdatedAt.Equal(snapshot.UpdatedAt) || !bytes.Equal(current.Payload, snapshot.Payload) || !bytes.Equal(current.Result, snapshot.Result) || current.CancelRequested || snapshot.CancelRequested || current.LeaseToken != "" || snapshot.LeaseToken != "" || current.FreshUploadRetry != snapshot.FreshUploadRetry || current.ChannelID != snapshot.ChannelID || !sameDependencies(current.DependsOn, snapshot.DependsOn) || current.DependencyStatus != DependenciesReady || current.Priority != snapshot.Priority || !sameEffectTime(current.NotBefore, snapshot.NotBefore) || !sameEffectTime(current.RetryNotBefore, snapshot.RetryNotBefore) {
			return Job{}, ErrConflict
		}
	}
	j, err := scanJob(tx.QueryRowContext(ctx, `UPDATE jobs SET state='queued',cancel_requested=0,error='',updated_ms=MAX(updated_ms+1,?) WHERE id=? AND state=?
		AND kind NOT IN ('media_download','media_hls_download','youtube_metadata','youtube_playlist_add','youtube_thumbnail','multitrack_full_export','media_proxy','channel_archive','media_waveform')
		AND NOT(kind IN ('multitrack_export','multitrack_preview') AND state='needs_review') AND cancel_requested=0
		AND (kind<>'youtube_upload' OR state<>'waiting_space' OR `+freshUploadSQL+`)
			AND NOT `+dependencyUnreadySQL+`
		AND NOT EXISTS(SELECT 1 FROM workflows WHERE canceled=1 AND (download_job_id=jobs.id OR upload_job_id=jobs.id)) RETURNING `+columns, time.Now().UnixMilli(), id, expected))
	if errors.Is(err, ErrNotFound) {
		return Job{}, ErrConflict
	}
	if err != nil {
		return j, err
	}
	if j.Kind == "youtube_upload" && expected == NeedsReview {
		if err = setUploadRetry(ctx, tx, id, "ambiguous"); err != nil {
			return Job{}, err
		}
		j.FreshUploadRetry = false
	}
	if err = tx.Commit(); err != nil {
		return Job{}, err
	}
	return j, nil
}
