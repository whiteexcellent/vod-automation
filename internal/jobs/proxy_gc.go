package jobs

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const ProxyEvictionField = "proxy_eviction"
const ProxyEvictionPending = "unlink_pending"
const ProxyEvictionComplete = "unlinked"

// ProxyEvictionReceipt is part of the original successful producer result.
// Success continues to describe the historical render, not present availability.
// A pending receipt is deliberately never automatically resumed.
type ProxyEvictionReceipt struct {
	Version     int        `json:"version"`
	DataID      string     `json:"data_id"`
	AssetID     string     `json:"asset_id"`
	SHA256      string     `json:"sha256"`
	Bytes       int64      `json:"bytes"`
	Status      string     `json:"status"`
	StartedAt   time.Time  `json:"started_at"`
	CompletedAt *time.Time `json:"completed_at,omitempty"`
}

func gcHex(s string, n int) bool {
	b, err := hex.DecodeString(s)
	return err == nil && len(b) == n && s == strings.ToLower(s)
}

func validEvictionReceipt(r ProxyEvictionReceipt) bool {
	return r.Version == 1 && gcHex(r.DataID, 16) && gcHex(r.AssetID, 16) &&
		gcHex(r.SHA256, 32) && r.Bytes > 0 && !r.StartedAt.IsZero() &&
		(r.Status == ProxyEvictionPending && r.CompletedAt == nil ||
			r.Status == ProxyEvictionComplete && r.CompletedAt != nil && !r.CompletedAt.Before(r.StartedAt))
}

// Reject duplicate keys, including case variants that encoding/json treats as
// the same field. A malformed receipt must never be taken as a completed GC.
func gcUniqueJSON(raw []byte) bool {
	if len(raw) == 0 || len(raw) > 1<<20 {
		return false
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	var walk func(int) bool
	walk = func(depth int) bool {
		if depth > 32 {
			return false
		}
		tok, err := d.Token()
		if err != nil {
			return false
		}
		switch tok {
		case json.Delim('{'):
			seen := map[string]bool{}
			for d.More() {
				k, e := d.Token()
				s, ok := k.(string)
				key := strings.ToLower(s)
				if e != nil || !ok || seen[key] {
					return false
				}
				seen[key] = true
				if !walk(depth + 1) {
					return false
				}
			}
			end, e := d.Token()
			return e == nil && end == json.Delim('}')
		case json.Delim('['):
			for d.More() {
				if !walk(depth + 1) {
					return false
				}
			}
			end, e := d.Token()
			return e == nil && end == json.Delim(']')
		default:
			return true
		}
	}
	if !walk(0) {
		return false
	}
	_, err := d.Token()
	return errors.Is(err, io.EOF)
}

func ReadProxyEviction(raw json.RawMessage) (*ProxyEvictionReceipt, error) {
	var fields map[string]json.RawMessage
	if len(raw) == 0 {
		return nil, nil
	}
	if !gcUniqueJSON(raw) || json.Unmarshal(raw, &fields) != nil || fields == nil {
		return nil, ErrConflict
	}
	for key := range fields {
		if key != ProxyEvictionField && strings.EqualFold(key, ProxyEvictionField) {
			return nil, ErrConflict
		}
	}
	b, ok := fields[ProxyEvictionField]
	if !ok {
		return nil, nil
	}
	var r ProxyEvictionReceipt
	var receiptFields map[string]json.RawMessage
	if json.Unmarshal(b, &receiptFields) != nil {
		return nil, ErrConflict
	}
	for key := range receiptFields {
		switch key {
		case "version", "data_id", "asset_id", "sha256", "bytes", "status", "started_at", "completed_at":
		default:
			return nil, ErrConflict
		}
	}
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	if err := d.Decode(&r); err != nil || !validEvictionReceipt(r) {
		return nil, ErrConflict
	}
	if _, present := receiptFields["completed_at"]; present != (r.Status == ProxyEvictionComplete) {
		return nil, ErrConflict
	}
	return &r, nil
}

func proxyResultWithReceipt(raw json.RawMessage, receipt ProxyEvictionReceipt) ([]byte, error) {
	var fields map[string]json.RawMessage
	if !gcUniqueJSON(raw) || json.Unmarshal(raw, &fields) != nil || fields == nil || !validEvictionReceipt(receipt) {
		return nil, ErrConflict
	}
	b, err := json.Marshal(receipt)
	if err != nil {
		return nil, err
	}
	fields[ProxyEvictionField] = b
	return json.Marshal(fields)
}

// OpenProxyMaintenance never runs migrations, generates a data ID, or creates
// an absent database. Caller must already hold the application's instance lock
// and have validated the paths, including SQLite sidecars.
func OpenProxyMaintenance(ctx context.Context, path, expectedID string, readOnly bool) (*Store, error) {
	if !filepath.IsAbs(path) || strings.ContainsAny(path, "?#\x00") || !gcHex(expectedID, 16) {
		return nil, ErrInvalid
	}
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return nil, ErrConflict
	}
	p := filepath.ToSlash(path)
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	mode := "rw"
	if readOnly {
		mode = "ro"
	}
	u := url.URL{Scheme: "file", Path: p, RawQuery: "mode=" + mode}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	fail := func(e error) (*Store, error) { db.Close(); return nil, e }
	for _, q := range []string{"PRAGMA trusted_schema=OFF", "PRAGMA busy_timeout=5000", "PRAGMA foreign_keys=ON", "PRAGMA cache_size=-4096", "PRAGMA temp_store=FILE"} {
		if _, err = db.ExecContext(ctx, q); err != nil {
			return fail(err)
		}
	}
	if readOnly {
		if _, err = db.ExecContext(ctx, "PRAGMA query_only=ON"); err != nil {
			return fail(err)
		}
	} else if _, err = db.ExecContext(ctx, "PRAGMA synchronous=FULL"); err != nil {
		return fail(err)
	}
	var version int
	if err = db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil || version != 5 {
		return fail(fmt.Errorf("%w: maintenance requires existing schema 5", ErrConflict))
	}
	var id string
	if err = db.QueryRowContext(ctx, "SELECT value FROM settings WHERE key='data_id_v1'").Scan(&id); err != nil || id != expectedID {
		return fail(fmt.Errorf("%w: data identity mismatch", ErrConflict))
	}
	return &Store{db: db}, nil
}

// ProxyGCReference is one bounded reference-bearing value in the same SQLite
// snapshot as the producer and registration. The caller understands project
// formats and decodes all JSON strings and keys before authorizing eviction.
type ProxyGCReference struct {
	Kind, Owner, Value string
}

const gcMaxRows = 10000
const gcMaxBytes = 32 << 20
const gcMaxValue = 4 << 20

func validGCProfile(raw []byte) bool {
	if !gcUniqueJSON(raw) {
		return false
	}
	var p WorkflowProfile
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	return d.Decode(&p) == nil && p.valid() && p.Revision >= 1
}

// VisitProxyGCProfiles is the bounded advisory counterpart of the transactional
// GC scan. It returns incomplete if a profile cannot be interpreted.
func (s *Store) VisitProxyGCProfiles(ctx context.Context, visit func(json.RawMessage) error) (bool, error) {
	if visit == nil {
		return false, ErrInvalid
	}
	rows, err := s.db.QueryContext(ctx, `SELECT length(CAST(value AS BLOB)),CASE WHEN length(CAST(value AS BLOB))<=? THEN value ELSE '' END
		FROM settings WHERE key GLOB 'workflow_profile_v1:*' ORDER BY key LIMIT ?`, gcMaxValue, gcMaxRows+1)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	count, total := 0, 0
	for rows.Next() {
		var size int64
		var raw string
		if err = rows.Scan(&size, &raw); err != nil {
			return false, err
		}
		count++
		if count > gcMaxRows || size < 0 || size > gcMaxValue || size > int64(gcMaxBytes-total) {
			return false, nil
		}
		total += int(size)
		if !validGCProfile([]byte(raw)) {
			return false, nil
		}
		if err = visit(json.RawMessage(raw)); err != nil {
			return false, err
		}
	}
	return rows.Err() == nil, rows.Err()
}

func gcScanReferences(ctx context.Context, tx *sql.Tx, id string, visit func(ProxyGCReference) error) error {
	// Unknown schema objects could contain future references or trigger effects.
	rows, err := tx.QueryContext(ctx, `SELECT type,name FROM sqlite_schema WHERE name NOT LIKE 'sqlite_%' AND type IN ('table','trigger','view') LIMIT 100`)
	if err != nil {
		return err
	}
	known := map[string]bool{"jobs": true, "assets": true, "projects": true, "settings": true, "channels": true, "youtube_accounts": true, "workflows": true, "job_dependencies": true, "kick_channel_tracking": true}
	for rows.Next() {
		var kind, name string
		if err = rows.Scan(&kind, &name); err != nil {
			rows.Close()
			return err
		}
		if kind != "table" || !known[name] {
			rows.Close()
			return fmt.Errorf("%w: unknown database schema", ErrConflict)
		}
		delete(known, name)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	if len(known) != 0 {
		return fmt.Errorf("%w: incomplete database schema", ErrConflict)
	}
	var leased bool
	if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM jobs WHERE state='running' OR lease_token<>'' OR lease_until_ms<>0)`).Scan(&leased); err != nil {
		return err
	}
	if leased {
		return fmt.Errorf("%w: unsettled job lease", ErrConflict)
	}
	// All job histories, projects, workflow edges, profile/settings values,
	// and asset filenames. Do not trust SQL LIKE on JSON: escaped IDs must be
	// decoded by the visitor. Bound even a single maliciously large value.
	const query = `WITH refs(kind,owner,value) AS (
		SELECT 'job_payload',id,payload FROM jobs
		UNION ALL SELECT 'job_result',id,result FROM jobs WHERE result IS NOT NULL AND result<>''
		UNION ALL SELECT 'dependency',job_id,prerequisite_id FROM job_dependencies
		UNION ALL SELECT 'project',id,document FROM projects
		UNION ALL SELECT 'workflow',id,spec FROM workflows
		UNION ALL SELECT 'workflow_edge',id,download_job_id FROM workflows
		UNION ALL SELECT 'workflow_edge',id,upload_job_id FROM workflows WHERE upload_job_id IS NOT NULL
		UNION ALL SELECT 'setting',key,value FROM settings
		UNION ALL SELECT 'asset_filename',id,filename FROM assets WHERE id<>?
	) SELECT kind,length(CAST(owner AS BLOB)),CASE WHEN length(CAST(owner AS BLOB))<=1024 THEN owner ELSE '' END,length(CAST(value AS BLOB)),CASE WHEN length(CAST(value AS BLOB))<=? THEN value ELSE '' END FROM refs LIMIT ?`
	rows, err = tx.QueryContext(ctx, query, id, gcMaxValue, gcMaxRows+1)
	if err != nil {
		return err
	}
	defer rows.Close()
	count, total := 0, 0
	for rows.Next() {
		var r ProxyGCReference
		var ownerSize, size int64
		if err = rows.Scan(&r.Kind, &ownerSize, &r.Owner, &size, &r.Value); err != nil {
			return err
		}
		count++
		if count > gcMaxRows || ownerSize < 0 || ownerSize > 1024 || size < 0 || size > gcMaxValue || size+ownerSize > int64(gcMaxBytes-total) {
			return fmt.Errorf("%w: incomplete reference scan", ErrConflict)
		}
		total += int(size) + len(r.Owner)
		if r.Kind == "setting" && strings.HasPrefix(r.Owner, "workflow_profile_v1:") {
			if !validGCProfile([]byte(r.Value)) {
				return fmt.Errorf("%w: invalid channel workflow profile", ErrConflict)
			}
		}
		if err = visit(r); err != nil {
			return err
		}
	}
	return rows.Err()
}

func sameGCSnapshot(a, b Job) bool {
	return a.ID == b.ID && a.Kind == b.Kind && a.State == b.State && a.Attempts == b.Attempts &&
		a.Progress == b.Progress && a.CancelRequested == b.CancelRequested && a.LeaseToken == b.LeaseToken &&
		a.CreatedAt.Equal(b.CreatedAt) && a.UpdatedAt.Equal(b.UpdatedAt) &&
		bytes.Equal(a.Payload, b.Payload) && bytes.Equal(a.Result, b.Result)
}

func gcSameAsset(a, b Asset) bool {
	return a.ID == b.ID && a.Name == b.Name && a.Filename == b.Filename && a.Bytes == b.Bytes &&
		a.SHA256 == b.SHA256 && a.CreatedAt.Equal(b.CreatedAt)
}

func gcDataIdentity(ctx context.Context, tx *sql.Tx, expected string) error {
	var id string
	if err := tx.QueryRowContext(ctx, "SELECT value FROM settings WHERE key='data_id_v1'").Scan(&id); err != nil || id != expected {
		return fmt.Errorf("%w: data identity mismatch", ErrConflict)
	}
	return nil
}

// PrepareProxyEviction checks a current, complete reference snapshot. On
// confirmation it atomically removes the registration and writes the pending
// receipt. A failed/ambiguous commit must never authorize a filesystem effect.
// This low-level transaction is only for the exclusively locked offline caller.
func (s *Store) PrepareProxyEviction(ctx context.Context, dataID string, expected Job, asset Asset, visit func(ProxyGCReference) error, confirm bool) (ProxyEvictionReceipt, error) {
	var receipt ProxyEvictionReceipt
	if !gcHex(dataID, 16) || !gcHex(asset.ID, 16) || !gcHex(asset.SHA256, 32) || asset.Bytes <= 0 || asset.Filename != asset.ID+".mp4" || expected.ID != asset.ID || visit == nil {
		return receipt, ErrInvalid
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return receipt, err
	}
	defer tx.Rollback()
	if confirm {
		if err = fenceStoreWrite(ctx, tx); err != nil {
			return receipt, err
		}
	}
	if err = gcDataIdentity(ctx, tx, dataID); err != nil {
		return receipt, err
	}
	j, err := scanJob(tx.QueryRowContext(ctx, "SELECT "+columns+" FROM jobs WHERE id=?", asset.ID))
	if err != nil {
		return receipt, err
	}
	if !sameGCSnapshot(j, expected) || j.Kind != "media_proxy" || j.State != Succeeded || j.Progress != 100 || j.Attempts < 1 || j.CancelRequested || j.LeaseToken != "" {
		return receipt, ErrConflict
	}
	old, err := ReadProxyEviction(j.Result)
	if err != nil || old != nil {
		return receipt, ErrConflict
	}
	a, err := scanAsset(tx.QueryRowContext(ctx, "SELECT "+assetCols+" FROM assets WHERE id=?", asset.ID))
	if err != nil {
		return receipt, err
	}
	if !gcSameAsset(a, asset) {
		return receipt, ErrConflict
	}
	if err = gcScanReferences(ctx, tx, a.ID, visit); err != nil {
		return receipt, err
	}
	if !confirm {
		return receipt, tx.Commit()
	}
	receipt = ProxyEvictionReceipt{Version: 1, DataID: dataID, AssetID: a.ID, SHA256: a.SHA256, Bytes: a.Bytes, Status: ProxyEvictionPending, StartedAt: time.Now().UTC()}
	raw, err := proxyResultWithReceipt(j.Result, receipt)
	if err != nil {
		return ProxyEvictionReceipt{}, err
	}
	result, err := tx.ExecContext(ctx, "UPDATE jobs SET result=? WHERE id=? AND state='succeeded' AND cancel_requested=0 AND lease_token='' AND lease_until_ms=0", string(raw), a.ID)
	if err != nil {
		return ProxyEvictionReceipt{}, err
	}
	if n, e := result.RowsAffected(); e != nil || n != 1 {
		return ProxyEvictionReceipt{}, ErrConflict
	}
	result, err = tx.ExecContext(ctx, "DELETE FROM assets WHERE id=? AND sha256=? AND filename=?", a.ID, a.SHA256, a.Filename)
	if err != nil {
		return ProxyEvictionReceipt{}, err
	}
	if n, e := result.RowsAffected(); e != nil || n != 1 {
		return ProxyEvictionReceipt{}, ErrConflict
	}
	if err = tx.Commit(); err != nil {
		return ProxyEvictionReceipt{}, err
	}
	return receipt, nil
}

// CompleteProxyEviction only records an already verified filesystem effect.
// It does not delete or retry anything and cannot recreate the removed row.
func (s *Store) CompleteProxyEviction(ctx context.Context, pending ProxyEvictionReceipt) (ProxyEvictionReceipt, error) {
	if !validEvictionReceipt(pending) || pending.Status != ProxyEvictionPending {
		return pending, ErrInvalid
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return pending, err
	}
	defer tx.Rollback()
	if err = fenceStoreWrite(ctx, tx); err != nil {
		return pending, err
	}
	if err = gcDataIdentity(ctx, tx, pending.DataID); err != nil {
		return pending, err
	}
	j, err := scanJob(tx.QueryRowContext(ctx, "SELECT "+columns+" FROM jobs WHERE id=?", pending.AssetID))
	if err != nil {
		return pending, err
	}
	old, err := ReadProxyEviction(j.Result)
	if err != nil || old == nil || old.Status != ProxyEvictionPending || old.Version != pending.Version || old.DataID != pending.DataID || old.AssetID != pending.AssetID || old.SHA256 != pending.SHA256 || old.Bytes != pending.Bytes || !old.StartedAt.Equal(pending.StartedAt) || j.Kind != "media_proxy" || j.State != Succeeded || j.CancelRequested || j.LeaseToken != "" {
		return pending, ErrConflict
	}
	_, err = scanAsset(tx.QueryRowContext(ctx, "SELECT "+assetCols+" FROM assets WHERE id=?", pending.AssetID))
	if !errors.Is(err, ErrNotFound) {
		return pending, ErrConflict
	}
	done := pending
	now := time.Now().UTC()
	if now.Before(done.StartedAt) {
		now = done.StartedAt
	}
	done.Status = ProxyEvictionComplete
	done.CompletedAt = &now
	raw, err := proxyResultWithReceipt(j.Result, done)
	if err != nil {
		return pending, err
	}
	res, err := tx.ExecContext(ctx, "UPDATE jobs SET result=? WHERE id=? AND result=?", string(raw), pending.AssetID, string(j.Result))
	if err != nil {
		return pending, err
	}
	if n, e := res.RowsAffected(); e != nil || n != 1 {
		return pending, ErrConflict
	}
	if err = tx.Commit(); err != nil {
		return pending, err
	}
	return done, nil
}
