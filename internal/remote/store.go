// Package remote implements an isolated hybrid-agent protocol foundation.
// See README.md for its trust boundaries and integration limits.
package remote

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	_ "modernc.org/sqlite"
)

var (
	ErrInvalid      = errors.New("invalid remote request")
	ErrUnauthorized = errors.New("invalid or revoked credential")
	ErrConflict     = errors.New("remote operation conflicts with durable state")
	ErrNotFound     = errors.New("remote record not found")
	ErrClock        = errors.New("coordinator clock moved backwards")
	ErrUnavailable  = errors.New("remote coordinator unavailable")
)

const (
	RoleAgent        = "agent"
	StateQueued      = "queued"
	StateLeased      = "leased"
	StateSucceeded   = "succeeded"
	StateFailed      = "failed"
	StateNeedsReview = "needs_review"
	maxJSON          = 32 << 10
	maxEnrollmentTTL = 15 * time.Minute
	applicationID    = 0x564F4452
)

var identifier = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$`)
var idempotencyKey = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:-]{0,127}$`)

type Config struct {
	LeaseTTL time.Duration
	// AllowedKinds is the trusted local coordinator's explicit job allowlist.
	// Default: media_probe, media_export, chat_overlay. No dispatcher is included.
	AllowedKinds []string
	// Artifacts enables the optional bounded transfer protocol. Nil keeps
	// the original metadata-only protocol and exposes no artifact routes.
	Artifacts *ArtifactConfig
}

type Coordinator struct {
	db                  *sql.DB
	ttl                 time.Duration
	kinds               map[string]bool
	now                 func() time.Time
	artifacts           *ArtifactConfig
	resumableReady      atomic.Bool
	transferAdmissionMu sync.RWMutex
	transferAdmission   func(context.Context) error
}

type Device struct {
	ID         string `json:"id"`
	Scope      string `json:"scope"`
	Role       string `json:"role"`
	Label      string `json:"label"`
	CreatedMS  int64  `json:"created_ms"`
	LastSeenMS int64  `json:"last_seen_ms"`
	RevokedMS  int64  `json:"revoked_ms,omitempty"`
}

type Credentials struct {
	Device Device `json:"device"`
	Bearer string `json:"bearer"`
}

type Job struct {
	ID      string          `json:"id"`
	Scope   string          `json:"scope"`
	Kind    string          `json:"kind"`
	Key     string          `json:"key"`
	Payload json.RawMessage `json:"payload"`
	// PayloadSHA256 is the immutable payload revision pinned when the job was
	// enqueued or explicitly authorized for transfer.
	PayloadSHA256 string          `json:"payload_sha256"`
	State         string          `json:"state"`
	OwnerID       string          `json:"owner_id,omitempty"`
	LeaseUntilMS  int64           `json:"lease_until_ms,omitempty"`
	Result        json.RawMessage `json:"result,omitempty"`
	Reason        string          `json:"reason,omitempty"`
	CreatedMS     int64           `json:"created_ms"`
	UpdatedMS     int64           `json:"updated_ms"`
}

type Lease struct {
	Job   Job    `json:"job"`
	Fence string `json:"fence"`
}

type ClaimRequest struct {
	AttemptID string `json:"attempt_id"`
	// Opt-in agents may claim jobs marked for the v2 data plane. Older
	// clients omit this field and will never consume those jobs.
	Resumable bool `json:"resumable,omitempty"`
}
type HeartbeatRequest struct {
	JobID         string `json:"job_id"`
	Fence         string `json:"fence"`
	PayloadSHA256 string `json:"payload_sha256"`
}
type FinishRequest struct {
	JobID         string          `json:"job_id"`
	Fence         string          `json:"fence"`
	PayloadSHA256 string          `json:"payload_sha256"`
	State         string          `json:"state"`
	Result        json.RawMessage `json:"result"`
}
type EnrollmentRequest struct {
	Code  string `json:"code"`
	Label string `json:"label"`
}

const schema = `
CREATE TABLE remote_meta(id INTEGER PRIMARY KEY CHECK(id=1), last_ms INTEGER NOT NULL);
INSERT INTO remote_meta VALUES(1,0);
CREATE TABLE enrollments (
 code_hash BLOB PRIMARY KEY, scope TEXT NOT NULL, expires_ms INTEGER NOT NULL,
 consumed_ms INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE devices (
 id TEXT PRIMARY KEY, scope TEXT NOT NULL, role TEXT NOT NULL CHECK(role='agent'),
 label TEXT NOT NULL, secret_hash BLOB NOT NULL UNIQUE, created_ms INTEGER NOT NULL, last_seen_ms INTEGER NOT NULL,
 revoked_ms INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE remote_jobs (
 id TEXT PRIMARY KEY, scope TEXT NOT NULL, kind TEXT NOT NULL, idem_key TEXT NOT NULL,
 payload BLOB NOT NULL, state TEXT NOT NULL CHECK(state IN ('queued','leased','succeeded','failed','needs_review')),
 owner_id TEXT NOT NULL DEFAULT '', fence_hash BLOB, lease_until_ms INTEGER NOT NULL DEFAULT 0,
 result BLOB, reason TEXT NOT NULL DEFAULT '', agent_finished INTEGER NOT NULL DEFAULT 0,
 created_ms INTEGER NOT NULL, updated_ms INTEGER NOT NULL,
 UNIQUE(scope,idem_key)
);
CREATE INDEX remote_queue ON remote_jobs(scope,state,created_ms,id);
CREATE INDEX remote_expiry ON remote_jobs(state,lease_until_ms);
CREATE UNIQUE INDEX remote_one_active_per_device ON remote_jobs(owner_id) WHERE state='leased';
CREATE TABLE claim_attempts (
 device_id TEXT NOT NULL, attempt_id TEXT NOT NULL, created_ms INTEGER NOT NULL,
 PRIMARY KEY(device_id,attempt_id)
);
PRAGMA application_id=1448035410;
PRAGMA user_version=1;
`

// Open requires a dedicated coordinator file in an application-owned directory.
// A foreign SQLite database is rejected before any schema or journal changes.
func Open(ctx context.Context, path string, cfg Config) (*Coordinator, error) {
	var artifactConfig *ArtifactConfig
	if cfg.Artifacts != nil {
		copyConfig := *cfg.Artifacts
		if !copyConfig.valid() {
			return nil, ErrInvalid
		}
		artifactConfig = &copyConfig
	}
	if cfg.LeaseTTL == 0 {
		cfg.LeaseTTL = 45 * time.Second
	}
	if cfg.LeaseTTL < 5*time.Second || cfg.LeaseTTL > 5*time.Minute || cfg.LeaseTTL%time.Millisecond != 0 {
		return nil, ErrInvalid
	}
	kinds := map[string]bool{}
	if len(cfg.AllowedKinds) == 0 {
		cfg.AllowedKinds = []string{"media_probe", "media_export", "chat_overlay"}
	}
	if len(cfg.AllowedKinds) > 32 {
		return nil, ErrInvalid
	}
	for _, k := range cfg.AllowedKinds {
		if !identifier.MatchString(k) {
			return nil, ErrInvalid
		}
		kinds[k] = true
	}
	if strings.TrimSpace(path) == "" || strings.ContainsAny(path, "?#\x00") {
		return nil, ErrInvalid
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	if st, e := os.Lstat(abs); e == nil {
		if !st.Mode().IsRegular() {
			return nil, ErrInvalid
		}
	} else if os.IsNotExist(e) {
		f, e := os.OpenFile(abs, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if e != nil {
			return nil, e
		}
		if e = f.Close(); e != nil {
			return nil, e
		}
	} else {
		return nil, e
	}
	db, err := sql.Open("sqlite", filepath.ToSlash(abs))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	s := &Coordinator{db: db, ttl: cfg.LeaseTTL, kinds: kinds, now: time.Now, artifacts: artifactConfig}
	if err = s.initialize(ctx); err != nil {
		db.Close()
		return nil, err
	}
	if artifactConfig != nil {
		if err = s.initializeArtifacts(ctx); err != nil {
			db.Close()
			return nil, err
		}
	}
	if _, err = s.Sweep(ctx); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}
func (s *Coordinator) Close() error { return s.db.Close() }

// SetTransferAdmission attaches the local quota boundary to the remote data
// plane. A non-nil error denies new remote download payload work.
func (s *Coordinator) SetTransferAdmission(check func(context.Context) error) {
	if s == nil {
		return
	}
	s.transferAdmissionMu.Lock()
	s.transferAdmission = check
	s.transferAdmissionMu.Unlock()
}

func (s *Coordinator) transferAdmissionDenied(ctx context.Context) bool {
	if s == nil {
		return true
	}
	s.transferAdmissionMu.RLock()
	check := s.transferAdmission
	s.transferAdmissionMu.RUnlock()
	return check != nil && check(ctx) != nil
}

func remoteDownloadKind(kind string) bool {
	return kind == "media_download" || kind == "media_hls_download"
}

func (s *Coordinator) initialize(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, "PRAGMA busy_timeout=5000"); err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var app, version int
	if err = tx.QueryRowContext(ctx, "PRAGMA application_id").Scan(&app); err != nil {
		return err
	}
	if err = tx.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return err
	}
	if app == 0 && version == 0 {
		var tables int
		if err = tx.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_master WHERE name NOT LIKE 'sqlite_%'").Scan(&tables); err != nil {
			return err
		}
		if tables != 0 {
			return errors.New("remote coordinator requires a separate database")
		}
		if _, err = tx.ExecContext(ctx, schema); err != nil {
			return err
		}
	} else if app != applicationID || version != 1 {
		return errors.New("unsupported or foreign coordinator database")
	}
	// Additive identity ledger. Existing jobs are intentionally not
	// backfilled: their enqueue-time payload cannot be proven retrospectively.
	// A queued legacy job may acquire a pin only through explicit transfer
	// authorization before it can be claimed.
	if _, err = tx.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS remote_payload_identity (
	 job_id TEXT PRIMARY KEY, scope TEXT NOT NULL,
	 payload_sha256 TEXT NOT NULL CHECK(length(payload_sha256)=64 AND payload_sha256 NOT GLOB '*[^0-9a-f]*')
	)`); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, "CREATE TABLE IF NOT EXISTS remote_payload_identity_meta (key TEXT PRIMARY KEY, value TEXT NOT NULL)"); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO remote_payload_identity_meta(key,value) VALUES('payload_identity_migration_ms',CAST(unixepoch('subsec')*1000 AS TEXT)) ON CONFLICT(key) DO NOTHING"); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	for _, q := range []string{"PRAGMA journal_mode=WAL", "PRAGMA synchronous=FULL"} {
		if _, err = s.db.ExecContext(ctx, q); err != nil {
			return err
		}
	}
	return nil
}

func randomToken() (string, error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b[:]), nil
}
func validToken(s string) bool {
	if len(s) != 43 {
		return false
	}
	b, err := base64.RawURLEncoding.Strict().DecodeString(s)
	return err == nil && len(b) == 32
}
func hashToken(s string) []byte { h := sha256.Sum256([]byte(s)); return h[:] }

// NewAttemptID generates an independent claim attempt identifier.
// Never retry an ambiguous claim with a new attempt to execute work blindly.
func NewAttemptID() (string, error) { return randomToken() }

func logicalError(err error) bool {
	return errors.Is(err, ErrInvalid) || errors.Is(err, ErrUnauthorized) || errors.Is(err, ErrConflict) ||
		errors.Is(err, ErrNotFound) || errors.Is(err, ErrClock)
}

// Every writer takes SQLite's write lock before reading state or sampling the
// server clock. This also serializes separate Coordinator handles to one file.
// Expiry transitions survive stale/conflicting requests; callbacks may return a
// logical error only if their intended mutations are absent or deliberate.
func transact[T any](ctx context.Context, s *Coordinator, fn func(*sql.Tx, int64) (T, error)) (T, error) {
	var zero T
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return zero, err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, "UPDATE remote_meta SET last_ms=last_ms WHERE id=1"); err != nil {
		return zero, err
	}
	now := s.now().UnixMilli()
	var last int64
	if err = tx.QueryRowContext(ctx, "SELECT last_ms FROM remote_meta WHERE id=1").Scan(&last); err != nil {
		return zero, err
	}
	if now < last {
		// Never extend an active lease or resurrect enrollment on clock rollback.
		if _, err = tx.ExecContext(ctx, "UPDATE remote_jobs SET state='needs_review',reason='clock_rollback',updated_ms=? WHERE state='leased'", last); err != nil {
			return zero, err
		}
		if _, err = tx.ExecContext(ctx, "UPDATE enrollments SET consumed_ms=? WHERE consumed_ms=0", last); err != nil {
			return zero, err
		}
		if err = tx.Commit(); err != nil {
			return zero, err
		}
		return zero, ErrClock
	}
	if now <= 0 {
		return zero, ErrClock
	}
	if _, err = tx.ExecContext(ctx, "UPDATE remote_meta SET last_ms=? WHERE id=1", now); err != nil {
		return zero, err
	}
	// Sweep is performed within the caller transaction; Sweep itself counts
	// transitions by calling expire explicitly.
	v, err := fn(tx, now)
	if err != nil && !logicalError(err) {
		return zero, err
	}
	if e := tx.Commit(); e != nil {
		return zero, e
	}
	return v, err
}

func expire(ctx context.Context, tx *sql.Tx, now int64) (int64, error) {
	r, err := tx.ExecContext(ctx, "UPDATE remote_jobs SET state='needs_review',reason='lease_expired',updated_ms=? WHERE state='leased' AND lease_until_ms<=?", now, now)
	if err != nil {
		return 0, err
	}
	return r.RowsAffected()
}

// Sweep is a trusted local operation. Invoke periodically even with no agents.
func (s *Coordinator) Sweep(ctx context.Context) (int64, error) {
	return transact(ctx, s, func(tx *sql.Tx, now int64) (int64, error) { return expire(ctx, tx, now) })
}

func (s *Coordinator) IssueEnrollment(ctx context.Context, scope string, ttl time.Duration) (string, error) {
	if !identifier.MatchString(scope) || ttl < time.Second || ttl > maxEnrollmentTTL {
		return "", ErrInvalid
	}
	code, err := randomToken()
	if err != nil {
		return "", err
	}
	return transact(ctx, s, func(tx *sql.Tx, now int64) (string, error) {
		if _, err := tx.ExecContext(ctx, "INSERT INTO enrollments(code_hash,scope,expires_ms) VALUES(?,?,?)", hashToken(code), scope, now+ttl.Milliseconds()); err != nil {
			return "", err
		}
		return code, nil
	})
}

func validLabel(label string) bool {
	return utf8.ValidString(label) && len(label) <= 128 && strings.TrimSpace(label) != "" &&
		strings.IndexFunc(label, unicode.IsControl) < 0
}

func (s *Coordinator) Enroll(ctx context.Context, req EnrollmentRequest) (Credentials, error) {
	if !validToken(req.Code) || !validLabel(req.Label) {
		return Credentials{}, ErrInvalid
	}
	id, err := randomToken()
	if err != nil {
		return Credentials{}, err
	}
	bearer, err := randomToken()
	if err != nil {
		return Credentials{}, err
	}
	return transact(ctx, s, func(tx *sql.Tx, now int64) (Credentials, error) {
		var scope string
		err := tx.QueryRowContext(ctx, "UPDATE enrollments SET consumed_ms=? WHERE code_hash=? AND consumed_ms=0 AND expires_ms>? RETURNING scope", now, hashToken(req.Code), now).Scan(&scope)
		if errors.Is(err, sql.ErrNoRows) {
			return Credentials{}, ErrUnauthorized
		}
		if err != nil {
			return Credentials{}, err
		}
		d := Device{ID: id, Scope: scope, Role: RoleAgent, Label: strings.TrimSpace(req.Label), CreatedMS: now, LastSeenMS: now}
		if _, err = tx.ExecContext(ctx, "INSERT INTO devices(id,scope,role,label,secret_hash,created_ms,last_seen_ms) VALUES(?,?,?,?,?,?,?)", d.ID, d.Scope, d.Role, d.Label, hashToken(bearer), now, now); err != nil {
			return Credentials{}, err
		}
		return Credentials{Device: d, Bearer: bearer}, nil
	})
}

const deviceCols = "id,scope,role,label,created_ms,last_seen_ms,revoked_ms"

func scanDevice(row scanner) (Device, error) {
	var d Device
	err := row.Scan(&d.ID, &d.Scope, &d.Role, &d.Label, &d.CreatedMS, &d.LastSeenMS, &d.RevokedMS)
	return d, err
}

func authenticate(ctx context.Context, tx *sql.Tx, bearer string, now int64) (Device, error) {
	var d Device
	if !validToken(bearer) {
		return d, ErrUnauthorized
	}
	d, err := scanDevice(tx.QueryRowContext(ctx, "UPDATE devices SET last_seen_ms=? WHERE secret_hash=? AND revoked_ms=0 AND role='agent' RETURNING "+deviceCols, now, hashToken(bearer)))
	if errors.Is(err, sql.ErrNoRows) {
		return d, ErrUnauthorized
	}
	return d, err
}

// Revoke immediately invalidates the bearer and quarantines its active job.
// A disconnected process may still be executing; do not dispatch a replacement.
func (s *Coordinator) Revoke(ctx context.Context, deviceID string) error {
	if !validToken(deviceID) {
		return ErrInvalid
	}
	_, err := transact(ctx, s, func(tx *sql.Tx, now int64) (bool, error) {
		if _, e := expire(ctx, tx, now); e != nil {
			return false, e
		}
		r, e := tx.ExecContext(ctx, "UPDATE devices SET revoked_ms=CASE WHEN revoked_ms=0 THEN ? ELSE revoked_ms END WHERE id=?", now, deviceID)
		if e != nil {
			return false, e
		}
		n, e := r.RowsAffected()
		if e != nil {
			return false, e
		}
		if n == 0 {
			return false, ErrNotFound
		}
		_, e = tx.ExecContext(ctx, "UPDATE remote_jobs SET state='needs_review',reason='device_revoked',updated_ms=? WHERE state='leased' AND owner_id=?", now, deviceID)
		return true, e
	})
	return err
}

const jobCols = "id,scope,kind,idem_key,payload,state,owner_id,lease_until_ms,result,reason,created_ms,updated_ms"

type scanner interface{ Scan(...any) error }

func scanJob(row scanner) (Job, error) {
	var j Job
	var payload, result []byte
	err := row.Scan(&j.ID, &j.Scope, &j.Kind, &j.Key, &payload, &j.State, &j.OwnerID, &j.LeaseUntilMS, &result, &j.Reason, &j.CreatedMS, &j.UpdatedMS)
	if errors.Is(err, sql.ErrNoRows) {
		return j, ErrNotFound
	}
	if err != nil {
		return j, err
	}
	j.Payload = json.RawMessage(payload)
	j.Result = json.RawMessage(result)
	j.PayloadSHA256, err = ResumablePayloadSHA256(j.Payload)
	if err != nil {
		return Job{}, ErrConflict
	}
	return j, nil
}
func canonicalObject(raw json.RawMessage) (json.RawMessage, error) {
	if len(raw) == 0 || len(raw) > maxJSON || validateJSON(raw, nil) != nil {
		return nil, ErrInvalid
	}
	var buf bytes.Buffer
	if err := json.Compact(&buf, raw); err != nil {
		return nil, ErrInvalid
	}
	return json.RawMessage(buf.Bytes()), nil
}

// Enqueue is a trusted local API. A key is permanent within its scope; an
// identical payload returns its original record even after terminal completion.
func (s *Coordinator) Enqueue(ctx context.Context, scope, kind, key string, payload json.RawMessage) (Job, error) {
	if !identifier.MatchString(scope) || !s.kinds[kind] || !idempotencyKey.MatchString(key) {
		return Job{}, ErrInvalid
	}
	if remoteDownloadKind(kind) && s.transferAdmissionDenied(ctx) {
		return Job{}, ErrConflict
	}
	payload, err := canonicalObject(payload)
	if err != nil {
		return Job{}, err
	}
	// The explicit v2 marker is reserved for the atomic permit operation.
	var marker struct {
		Resumable json.RawMessage `json:"resumable"`
	}
	if json.Unmarshal(payload, &marker) != nil || (len(marker.Resumable) != 0 && !bytes.Equal(marker.Resumable, []byte("false"))) {
		return Job{}, ErrInvalid
	}
	id, err := randomToken()
	if err != nil {
		return Job{}, err
	}
	return transact(ctx, s, func(tx *sql.Tx, now int64) (Job, error) {
		if _, e := expire(ctx, tx, now); e != nil {
			return Job{}, e
		}
		j, e := scanJob(tx.QueryRowContext(ctx, "SELECT "+jobCols+" FROM remote_jobs WHERE scope=? AND idem_key=?", scope, key))
		if e == nil {
			if j.Kind != kind || !bytes.Equal(j.Payload, payload) {
				return Job{}, ErrConflict
			}
			return j, nil
		}
		if !errors.Is(e, ErrNotFound) {
			return Job{}, e
		}
		j, e = scanJob(tx.QueryRowContext(ctx, "INSERT INTO remote_jobs(id,scope,kind,idem_key,payload,state,created_ms,updated_ms) VALUES(?,?,?,?,?,'queued',?,?) RETURNING "+jobCols, id, scope, kind, key, []byte(payload), now, now))
		if e != nil {
			return Job{}, e
		}
		if e = pinRemotePayload(ctx, tx, j); e != nil {
			return Job{}, e
		}
		return j, nil
	})
}

func (s *Coordinator) Get(ctx context.Context, id string) (Job, error) {
	if !validToken(id) {
		return Job{}, ErrInvalid
	}
	return transact(ctx, s, func(tx *sql.Tx, now int64) (Job, error) {
		if _, e := expire(ctx, tx, now); e != nil {
			return Job{}, e
		}
		return scanJob(tx.QueryRowContext(ctx, "SELECT "+jobCols+" FROM remote_jobs WHERE id=?", id))
	})
}

// ListDevices and ListJobs are bounded, trusted local administration APIs.
// LastSeenMS is evidence of a request, not proof that an agent is online.
func (s *Coordinator) ListDevices(ctx context.Context, scope string, limit int) ([]Device, error) {
	if (scope != "" && !identifier.MatchString(scope)) || limit < 1 || limit > 100 {
		return nil, ErrInvalid
	}
	return transact(ctx, s, func(tx *sql.Tx, now int64) ([]Device, error) {
		if _, e := expire(ctx, tx, now); e != nil {
			return nil, e
		}
		rows, e := tx.QueryContext(ctx, "SELECT "+deviceCols+" FROM devices WHERE (?='' OR scope=?) ORDER BY created_ms DESC,id LIMIT ?", scope, scope, limit)
		if e != nil {
			return nil, e
		}
		defer rows.Close()
		out := make([]Device, 0)
		for rows.Next() {
			d, e := scanDevice(rows)
			if e != nil {
				return nil, e
			}
			out = append(out, d)
		}
		return out, rows.Err()
	})
}

func (s *Coordinator) ListJobs(ctx context.Context, scope string, limit int) ([]Job, error) {
	if (scope != "" && !identifier.MatchString(scope)) || limit < 1 || limit > 100 {
		return nil, ErrInvalid
	}
	return transact(ctx, s, func(tx *sql.Tx, now int64) ([]Job, error) {
		if _, e := expire(ctx, tx, now); e != nil {
			return nil, e
		}
		rows, e := tx.QueryContext(ctx, "SELECT "+jobCols+" FROM remote_jobs WHERE (?='' OR scope=?) ORDER BY created_ms DESC,id LIMIT ?", scope, scope, limit)
		if e != nil {
			return nil, e
		}
		defer rows.Close()
		out := make([]Job, 0)
		for rows.Next() {
			j, e := scanJob(rows)
			if e != nil {
				return nil, e
			}
			out = append(out, j)
		}
		return out, rows.Err()
	})
}

// Claim consumes each attempt ID at most once (including empty or busy
// attempts). A successful lease is returned once; ambiguous responses are
// quarantined after expiry, rather than returning work for duplicate execution.
func (s *Coordinator) Claim(ctx context.Context, bearer string, req ClaimRequest) (*Lease, error) {
	if !validToken(req.AttemptID) {
		return nil, ErrInvalid
	}
	denyTransfers := s.transferAdmissionDenied(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	fence, err := randomToken()
	if err != nil {
		return nil, err
	}
	return transact(ctx, s, func(tx *sql.Tx, now int64) (*Lease, error) {
		d, e := authenticate(ctx, tx, bearer, now)
		if e != nil {
			return nil, e
		}
		if _, e = expire(ctx, tx, now); e != nil {
			return nil, e
		}
		r, e := tx.ExecContext(ctx, "INSERT INTO claim_attempts(device_id,attempt_id,created_ms) VALUES(?,?,?) ON CONFLICT DO NOTHING", d.ID, req.AttemptID, now)
		if e != nil {
			return nil, e
		}
		n, e := r.RowsAffected()
		if e != nil {
			return nil, e
		}
		if n != 1 {
			return nil, ErrConflict
		}
		var busy int
		if e = tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM remote_jobs WHERE owner_id=? AND state='leased')", d.ID).Scan(&busy); e != nil {
			return nil, e
		}
		if busy != 0 {
			return nil, ErrConflict
		}
		// No claim for a kind removed from the trusted local allowlist.
		// Build placeholders from validated configuration, not request SQL.
		args := []any{d.Scope}
		var placeholders []string
		for k := range s.kinds {
			placeholders = append(placeholders, "?")
			args = append(args, k)
		}
		var id string
		const optedIn = "CASE WHEN json_valid(CAST(payload AS TEXT)) THEN COALESCE(json_extract(CAST(payload AS TEXT),'$.resumable'),0)=1 ELSE 0 END"
		filter := " AND NOT (" + optedIn + ")"
		if req.Resumable && s.resumableReady.Load() {
			filter = " AND (NOT (" + optedIn + ") OR (EXISTS(SELECT 1 FROM resumable_artifacts a WHERE a.job_id=remote_jobs.id AND a.scope=remote_jobs.scope) AND EXISTS(SELECT 1 FROM remote_payload_identity p WHERE p.job_id=remote_jobs.id AND p.scope=remote_jobs.scope)))"
		}
		if s.artifacts != nil {
			filter += " AND NOT EXISTS(SELECT 1 FROM remote_artifacts a WHERE a.job_id=remote_jobs.id AND a.scope=remote_jobs.scope AND NOT EXISTS(SELECT 1 FROM remote_payload_identity p WHERE p.job_id=remote_jobs.id AND p.scope=remote_jobs.scope))"
		}
		if s.resumableReady.Load() {
			filter += " AND NOT EXISTS(SELECT 1 FROM resumable_artifacts a WHERE a.job_id=remote_jobs.id AND a.scope=remote_jobs.scope AND NOT EXISTS(SELECT 1 FROM remote_payload_identity p WHERE p.job_id=remote_jobs.id AND p.scope=remote_jobs.scope))"
		}
		if denyTransfers {
			filter += " AND kind NOT IN ('media_download','media_hls_download')"
		}
		e = tx.QueryRowContext(ctx, "SELECT id FROM remote_jobs WHERE scope=? AND state='queued' AND kind IN ("+strings.Join(placeholders, ",")+")"+filter+" ORDER BY created_ms,id LIMIT 1", args...).Scan(&id)
		if errors.Is(e, sql.ErrNoRows) {
			return nil, nil
		}
		if e != nil {
			return nil, e
		}
		// Claim validates the enqueue-time payload identity before a lease reaches an agent.
		// Heartbeat/Finish checks are too late: the agent could already have started a provider-side effect.
		j, e := scanJob(tx.QueryRowContext(ctx, "SELECT "+jobCols+" FROM remote_jobs WHERE id=? AND state='queued'", id))
		if errors.Is(e, ErrConflict) {
			// Invalid or non-canonical payload bytes cannot be dispatched or hashed safely.
			// Preserve them for operator review.
			if _, updateErr := tx.ExecContext(ctx, "UPDATE remote_jobs SET state='needs_review',owner_id='',fence_hash=NULL,lease_until_ms=0,reason='payload_changed',updated_ms=? WHERE id=? AND state='queued'", now, id); updateErr != nil {
				return nil, updateErr
			}
			return nil, nil
		}
		if e != nil {
			return nil, e
		}
		if e = pinQueuedRemotePayload(ctx, tx, j); e != nil {
			if !errors.Is(e, ErrConflict) {
				return nil, e
			}
			// Missing post-migration pins and changed payloads are durable review work, not claimable jobs.
			res, updateErr := tx.ExecContext(ctx, "UPDATE remote_jobs SET state='needs_review',owner_id='',fence_hash=NULL,lease_until_ms=0,reason='payload_changed',updated_ms=? WHERE id=? AND state='queued' AND payload=? AND updated_ms=?", now, j.ID, []byte(j.Payload), j.UpdatedMS)
			if updateErr != nil {
				return nil, updateErr
			}
			changed, updateErr := res.RowsAffected()
			if updateErr != nil {
				return nil, updateErr
			}
			if changed != 1 {
				return nil, nil
			}
			return nil, nil
		}
		// The same transaction holds SQLite's writer lock; repeat the exact payload/revision fence in the lease update.
		j, e = scanJob(tx.QueryRowContext(ctx, "UPDATE remote_jobs SET state='leased',owner_id=?,fence_hash=?,lease_until_ms=?,updated_ms=? WHERE id=? AND state='queued' AND payload=? AND updated_ms=? RETURNING "+jobCols, d.ID, hashToken(fence), now+s.ttl.Milliseconds(), now, id, []byte(j.Payload), j.UpdatedMS))
		if e != nil {
			if errors.Is(e, ErrNotFound) {
				return nil, nil
			}
			return nil, e
		}
		return &Lease{Job: j, Fence: fence}, nil
	})
}

func (s *Coordinator) Heartbeat(ctx context.Context, bearer string, req HeartbeatRequest) (Job, error) {
	if !validToken(req.JobID) || !validToken(req.Fence) || !artifactSHA.MatchString(req.PayloadSHA256) {
		return Job{}, ErrInvalid
	}
	return transact(ctx, s, func(tx *sql.Tx, now int64) (Job, error) {
		d, e := authenticate(ctx, tx, bearer, now)
		if e != nil {
			return Job{}, e
		}
		if _, e = expire(ctx, tx, now); e != nil {
			return Job{}, e
		}
		j, e := scanJob(tx.QueryRowContext(ctx, "SELECT "+jobCols+" FROM remote_jobs WHERE id=? AND scope=? AND owner_id=? AND fence_hash=? AND state='leased' AND lease_until_ms>?", req.JobID, d.Scope, d.ID, hashToken(req.Fence), now))
		if errors.Is(e, ErrNotFound) {
			return Job{}, ErrConflict
		}
		if e != nil {
			return Job{}, e
		}
		if e = s.checkPayloadFence(ctx, tx, j, req.PayloadSHA256, false); e != nil {
			return Job{}, e
		}
		return scanJob(tx.QueryRowContext(ctx, `UPDATE remote_jobs SET lease_until_ms=?,updated_ms=?
			WHERE id=? AND scope=? AND owner_id=? AND fence_hash=? AND state='leased' AND lease_until_ms>?
			AND payload=? AND updated_ms=? RETURNING `+jobCols,
			now+s.ttl.Milliseconds(), now, j.ID, d.Scope, d.ID, hashToken(req.Fence), now, []byte(j.Payload), j.UpdatedMS))
	})
}

// Finish allows an exact repeat of an already committed agent result, but never
// accepts a result from an expired/revoked lease or rewrites a terminal state.
func (s *Coordinator) Finish(ctx context.Context, bearer string, req FinishRequest) (Job, error) {
	if !validToken(req.JobID) || !validToken(req.Fence) || !artifactSHA.MatchString(req.PayloadSHA256) ||
		(req.State != StateSucceeded && req.State != StateFailed && req.State != StateNeedsReview) {
		return Job{}, ErrInvalid
	}
	result, err := canonicalObject(req.Result)
	if err != nil {
		return Job{}, err
	}
	return transact(ctx, s, func(tx *sql.Tx, now int64) (Job, error) {
		d, e := authenticate(ctx, tx, bearer, now)
		if e != nil {
			return Job{}, e
		}
		if _, e = expire(ctx, tx, now); e != nil {
			return Job{}, e
		}
		j, e := scanJob(tx.QueryRowContext(ctx, "SELECT "+jobCols+" FROM remote_jobs WHERE id=? AND scope=? AND owner_id=? AND fence_hash=?", req.JobID, d.Scope, d.ID, hashToken(req.Fence)))
		if errors.Is(e, ErrNotFound) {
			return Job{}, ErrConflict
		}
		if e != nil {
			return Job{}, e
		}
		if e = s.checkPayloadFence(ctx, tx, j, req.PayloadSHA256, false); e != nil {
			return Job{}, e
		}
		var finished int
		if e = tx.QueryRowContext(ctx, "SELECT agent_finished FROM remote_jobs WHERE id=?", req.JobID).Scan(&finished); e != nil {
			return Job{}, e
		}
		if j.State != StateLeased {
			if finished != 1 || j.State != req.State || !bytes.Equal(j.Result, result) {
				return Job{}, ErrConflict
			}
			return j, nil
		}
		_, resumable := optedInDownload(j)
		if resumable && req.State == StateSucceeded {
			if !s.resumableReady.Load() {
				return Job{}, ErrConflict
			}
			if e = verifyResumableJobResult(ctx, tx, d, req, result); e != nil {
				return Job{}, e
			}
		}
		return scanJob(tx.QueryRowContext(ctx, `UPDATE remote_jobs SET state=?,result=?,agent_finished=1,updated_ms=?
				WHERE id=? AND scope=? AND owner_id=? AND fence_hash=? AND state='leased' AND lease_until_ms>?
				AND payload=? AND updated_ms=? RETURNING `+jobCols,
			req.State, []byte(result), now, j.ID, d.Scope, d.ID, hashToken(req.Fence), now, []byte(j.Payload), j.UpdatedMS))
	})
}
