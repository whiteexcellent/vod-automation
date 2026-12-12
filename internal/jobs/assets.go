package jobs

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/cover"
)

type Asset struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	Filename  string    `json:"-"`
	Bytes     int64     `json:"bytes"`
	SHA256    string    `json:"sha256"`
	CreatedAt time.Time `json:"created_at"`
}

// CatalogAsset adds an advisory origin classification without migrating or
// changing immutable asset identity. Unsettled producer results are not
// classified as verified derivatives.
type CatalogAsset struct {
	Asset
	Role string `json:"role"`
}

const catalogAssetSelect = `SELECT a.id,a.name,a.filename,a.bytes,a.sha256,a.created_ms,
		CASE WHEN c.key IS NOT NULL AND j.id IS NULL THEN 'cover_candidate'
		 WHEN c.key IS NOT NULL THEN 'review'
		 WHEN j.id IS NULL THEN 'source'
		 WHEN j.state<>'succeeded' OR j.cancel_requested<>0 THEN 'review'
		 WHEN j.kind IN ('media_download','media_hls_download') THEN 'source'
		 WHEN j.kind='media_proxy' THEN 'proxy'
		 WHEN j.kind='multitrack_preview' THEN 'preview'
		 WHEN j.kind IN ('media_export','composition_export','chat_overlay','multitrack_export','multitrack_full_export') THEN 'render'
		 ELSE 'review' END,
		CASE WHEN length(CAST(c.value AS BLOB))<=131072 THEN c.value ELSE '' END
		FROM assets a LEFT JOIN jobs j ON j.id=a.id
		LEFT JOIN settings c ON c.key='cover_export_v1:'||a.id`

func scanCatalogAsset(row scanner) (CatalogAsset, error) {
	var a CatalogAsset
	var created int64
	var receipt string
	err := row.Scan(&a.ID, &a.Name, &a.Filename, &a.Bytes, &a.SHA256, &created, &a.Role, &receipt)
	if errors.Is(err, sql.ErrNoRows) {
		return CatalogAsset{}, ErrNotFound
	}
	a.CreatedAt = time.UnixMilli(created).UTC()
	if err == nil && a.Role == "cover_candidate" {
		a.Role = "review"
		e, decodeErr := cover.DecodeExport([]byte(receipt))
		if decodeErr == nil && e.MatchesAsset(a.ID, a.Name, a.Filename, a.SHA256, a.Bytes) {
			a.Role = "cover"
		}
	}
	return a, err
}

// CatalogAsset reads current catalog identity, never a historical job result.
// A previously evicted proxy must not be resurrected by a stale UI.
func (s *Store) CatalogAsset(ctx context.Context, id string) (CatalogAsset, error) {
	if !validChannelID(id) {
		return CatalogAsset{}, ErrInvalid
	}
	return scanCatalogAsset(s.db.QueryRowContext(ctx, catalogAssetSelect+" WHERE a.id=?", id))
}

func (s *Store) CatalogAssets(ctx context.Context, cursor string, limit int) ([]CatalogAsset, string, error) {
	if limit < 1 || limit > 200 {
		return nil, "", ErrInvalid
	}
	rows, err := s.db.QueryContext(ctx, catalogAssetSelect+" WHERE a.id>? ORDER BY a.id LIMIT ?", cursor, limit+1)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()
	out := make([]CatalogAsset, 0, limit)
	for rows.Next() {
		a, e := scanCatalogAsset(rows)
		if e != nil {
			return nil, "", e
		}
		out = append(out, a)
	}
	if err = rows.Err(); err != nil {
		return nil, "", err
	}
	next := ""
	if len(out) > limit {
		out = out[:limit]
		next = out[len(out)-1].ID
	}
	return out, next, nil
}

func scanAsset(row scanner) (Asset, error) {
	var a Asset
	var created int64
	err := row.Scan(&a.ID, &a.Name, &a.Filename, &a.Bytes, &a.SHA256, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return Asset{}, ErrNotFound
	}
	if err != nil {
		return Asset{}, err
	}
	a.CreatedAt = time.UnixMilli(created).UTC()
	return a, nil
}

const assetCols = "id,name,filename,bytes,sha256,created_ms"

func (s *Store) AddAsset(ctx context.Context, a Asset) (Asset, error) {
	if a.ID == "" || a.Name == "" || a.Filename == "" || a.Bytes < 1 || len(a.SHA256) != 64 {
		return Asset{}, ErrInvalid
	}
	return scanAsset(s.db.QueryRowContext(ctx, "INSERT INTO assets(id,name,filename,bytes,sha256,created_ms) VALUES(?,?,?,?,?,?) RETURNING "+assetCols, a.ID, a.Name, a.Filename, a.Bytes, a.SHA256, time.Now().UnixMilli()))
}

// AddAssetForJob is the trusted fixture/legacy registration entry point. It
// fences the live lease but has no original claimed payload proof. Production
// local workers must use AddAssetForJobChecked instead; ordinary imports and
// the separately fenced remote coordinator continue using AddAsset.
func (s *Store) AddAssetForJob(ctx context.Context, id, token string, a Asset) (Asset, error) {
	return s.addAssetForJob(ctx, id, token, nil, a)
}

// AddAssetForJobChecked registers an already verified local output only for
// the original claim. Check the digest and exact payload under the same SQLite
// write lock as lease, cancellation, proxy source eligibility and insertion.
// Never refresh the snapshot or fall back when its claim proof is missing.
func (s *Store) AddAssetForJobChecked(ctx context.Context, snapshot Job, a Asset) (Asset, error) {
	if snapshot.ID == "" || snapshot.LeaseToken == "" || snapshot.State != Running || !validRenderHex(snapshot.PayloadSHA256, 32) {
		return Asset{}, ErrConflict
	}
	return s.addAssetForJob(ctx, snapshot.ID, snapshot.LeaseToken, &snapshot, a)
}

func (s *Store) addAssetForJob(ctx context.Context, id, token string, snapshot *Job, a Asset) (Asset, error) {
	if id == "" || token == "" || a.ID != id || a.Name == "" || a.Filename == "" || a.Bytes < 1 || len(a.SHA256) != 64 {
		return Asset{}, ErrInvalid
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Asset{}, err
	}
	defer tx.Rollback()
	j, err := lockRunning(ctx, tx, id, token)
	if err != nil {
		return Asset{}, err
	}
	if snapshot != nil && (j.Kind != snapshot.Kind || j.PayloadSHA256 != snapshot.PayloadSHA256 || !bytes.Equal(j.Payload, snapshot.Payload)) {
		return Asset{}, ErrConflict
	}
	if j.CancelRequested {
		return Asset{}, ErrCancelRequested
	}
	if j.Kind != "media_download" && j.Kind != "media_hls_download" && j.Kind != "media_proxy" &&
		j.Kind != "media_export" && j.Kind != "chat_overlay" && j.Kind != "composition_export" &&
		j.Kind != "multitrack_export" && j.Kind != "multitrack_preview" {
		return Asset{}, ErrConflict
	}
	if j.Kind == "media_proxy" {
		if err = checkProxyPublicationSourceTx(ctx, tx, j); err != nil {
			return Asset{}, err
		}
	}
	// Re-evaluate expiry in the INSERT itself: a lease that expired during
	// the transaction must not authorize an asset registration.
	registered, err := scanAsset(tx.QueryRowContext(ctx, `INSERT INTO assets(id,name,filename,bytes,sha256,created_ms)
		SELECT ?,?,?,?,?,? FROM jobs WHERE id=? AND state='running' AND lease_token=? AND cancel_requested=0
		AND lease_until_ms>CAST(unixepoch('subsec')*1000 AS INTEGER) RETURNING `+assetCols,
		a.ID, a.Name, a.Filename, a.Bytes, a.SHA256, time.Now().UnixMilli(), id, token))
	if errors.Is(err, ErrNotFound) {
		return Asset{}, ErrLeaseLost
	}
	if err != nil {
		return Asset{}, err
	}
	if err = tx.Commit(); err != nil {
		return Asset{}, err
	}
	return registered, nil
}

// AddAssetForDownloadReview records a locally verified publication only if
// the exact review snapshot is still current. This closes the cancellation
// race during the final digest pass, before any asset row is inserted.
func (s *Store) AddAssetForDownloadReview(ctx context.Context, snapshot Job, a Asset) (Asset, error) {
	if a.ID != snapshot.ID || a.ID == "" || a.Name == "" || a.Filename == "" || a.Bytes < 1 || len(a.SHA256) != 64 {
		return Asset{}, ErrInvalid
	}
	if !isDownloadKind(snapshot.Kind) || snapshot.State != NeedsReview || snapshot.CancelRequested || snapshot.LeaseToken != "" {
		return Asset{}, ErrConflict
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Asset{}, err
	}
	defer tx.Rollback()
	if err = fenceStoreWrite(ctx, tx); err != nil {
		return Asset{}, err
	}
	j, err := scanJob(tx.QueryRowContext(ctx, "SELECT "+columns+" FROM jobs WHERE id=?", snapshot.ID))
	if err != nil {
		return Asset{}, err
	}
	if j.Kind != snapshot.Kind || j.State != NeedsReview || j.CancelRequested || j.LeaseToken != "" || j.Attempts != snapshot.Attempts ||
		!j.UpdatedAt.Equal(snapshot.UpdatedAt) || !j.CreatedAt.Equal(snapshot.CreatedAt) || !bytes.Equal(j.Payload, snapshot.Payload) || !bytes.Equal(j.Result, snapshot.Result) ||
		j.ChannelID != snapshot.ChannelID || j.DownloadResumeRequired != snapshot.DownloadResumeRequired {
		return Asset{}, ErrConflict
	}
	registered, err := scanAsset(tx.QueryRowContext(ctx, `INSERT INTO assets(id,name,filename,bytes,sha256,created_ms)
		SELECT ?,?,?,?,?,? FROM jobs WHERE id=? AND state='needs_review' AND cancel_requested=0 AND lease_token='' AND lease_until_ms=0
		AND NOT EXISTS(SELECT 1 FROM workflows WHERE canceled=1 AND download_job_id=jobs.id) RETURNING `+assetCols,
		a.ID, a.Name, a.Filename, a.Bytes, a.SHA256, time.Now().UnixMilli(), j.ID))
	if errors.Is(err, ErrNotFound) {
		return Asset{}, ErrConflict
	}
	if err != nil {
		return Asset{}, err
	}
	if err = tx.Commit(); err != nil {
		return Asset{}, err
	}
	return registered, nil
}
func (s *Store) Asset(ctx context.Context, id string) (Asset, error) {
	return scanAsset(s.db.QueryRowContext(ctx, "SELECT "+assetCols+" FROM assets WHERE id=?", id))
}
func (s *Store) Assets(ctx context.Context, cursor string, limit int) ([]Asset, string, error) {
	if limit < 1 || limit > 200 {
		return nil, "", ErrInvalid
	}
	rows, err := s.db.QueryContext(ctx, "SELECT "+assetCols+" FROM assets WHERE id>? ORDER BY id LIMIT ?", cursor, limit+1)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()
	out := make([]Asset, 0, limit)
	for rows.Next() {
		a, e := scanAsset(rows)
		if e != nil {
			return nil, "", e
		}
		out = append(out, a)
	}
	if err = rows.Err(); err != nil {
		return nil, "", err
	}
	next := ""
	if len(out) > limit {
		out = out[:limit]
		next = out[len(out)-1].ID
	}
	return out, next, nil
}
