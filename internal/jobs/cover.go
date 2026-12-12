package jobs

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"reflect"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/cover"
)

// Settings namespaces intentionally preserve schema 5; backup and GC must
// explicitly recognize them. All changes share the catalog's SQLite lock.
func coverSetting(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, key string) ([]byte, error) {
	var raw string
	err := q.QueryRowContext(ctx, "SELECT CASE WHEN length(CAST(value AS BLOB))<=? THEN value ELSE '' END FROM settings WHERE key=?", cover.RecordLimit, key).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if cover.ValidateSetting(key, raw) != nil {
		return nil, ErrConflict
	}
	return []byte(raw), nil
}

func (s *Store) CoverDraft(ctx context.Context, id string) (cover.Draft, error) {
	if !cover.Hex(id, 16) {
		return cover.Draft{}, ErrInvalid
	}
	raw, err := coverSetting(ctx, s.db, cover.DraftPrefix+id)
	if err != nil {
		return cover.Draft{}, err
	}
	return cover.DecodeDraft(raw)
}

func sameCoverWrite(d cover.Draft, w cover.DraftWrite) bool {
	return d.ID == w.ID && d.Name == w.Name && d.Template == w.Template && reflect.DeepEqual(d.Locks, w.Locks)
}

func (s *Store) WriteCoverDraft(ctx context.Context, w cover.DraftWrite) (cover.Draft, error) {
	next, err := cover.NewDraft(w, time.Now().UTC())
	if err != nil {
		return cover.Draft{}, ErrInvalid
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return cover.Draft{}, err
	}
	defer tx.Rollback()
	if err = fenceStoreWrite(ctx, tx); err != nil {
		return cover.Draft{}, err
	}
	key := cover.DraftPrefix + w.ID
	raw, err := coverSetting(ctx, tx, key)
	switch {
	case errors.Is(err, ErrNotFound):
		if w.ExpectedRevision != 0 {
			return cover.Draft{}, ErrNotFound
		}
	case err != nil:
		return cover.Draft{}, err
	default:
		current, err := cover.DecodeDraft(raw)
		if err != nil {
			return cover.Draft{}, ErrConflict
		}
		// Recover an exact lost acknowledgment, but never overwrite a newer
		// or different revision, including when creating a new ID.
		if current.Revision == w.ExpectedRevision+1 && sameCoverWrite(current, w) {
			return current, nil
		}
		if w.ExpectedRevision == 0 || current.Revision != w.ExpectedRevision {
			return cover.Draft{}, ErrConflict
		}
		next.CreatedAt = current.CreatedAt
		if next.UpdatedAt.Before(current.UpdatedAt) {
			next.UpdatedAt = current.UpdatedAt
		}
	}
	b, err := json.Marshal(next)
	if err != nil || len(b) > cover.RecordLimit {
		return cover.Draft{}, ErrInvalid
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO settings(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value", key, string(b)); err != nil {
		return cover.Draft{}, err
	}
	if err = tx.Commit(); err != nil {
		return cover.Draft{}, err
	}
	return next, nil
}

func (s *Store) CoverDrafts(ctx context.Context, cursor string, limit int) ([]cover.Draft, string, error) {
	if limit < 1 || limit > 20 || (cursor != "" && !cover.Hex(cursor, 16)) {
		return nil, "", ErrInvalid
	}
	rows, err := s.db.QueryContext(ctx, `SELECT key,CASE WHEN length(CAST(value AS BLOB))<=? THEN value ELSE '' END
		FROM settings WHERE key GLOB 'cover_draft_v1:*' AND key>? ORDER BY key LIMIT ?`, cover.RecordLimit, cover.DraftPrefix+cursor, limit+1)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()
	out := make([]cover.Draft, 0, limit)
	for rows.Next() {
		var key, raw string
		if err = rows.Scan(&key, &raw); err != nil {
			return nil, "", err
		}
		d, e := cover.DecodeDraft([]byte(raw))
		if e != nil || key != cover.DraftPrefix+d.ID {
			return nil, "", ErrConflict
		}
		out = append(out, d)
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

func (s *Store) CoverExport(ctx context.Context, id string) (cover.Export, error) {
	if !cover.Hex(id, 16) {
		return cover.Export{}, ErrInvalid
	}
	raw, err := coverSetting(ctx, s.db, cover.ExportPrefix+id)
	if err != nil {
		return cover.Export{}, err
	}
	return cover.DecodeExport(raw)
}

// CommitCoverExport atomically registers the already verified immutable file
// and its provenance. No generic import is ever relabeled as a derivative.
// A failed/uncertain DB commit leaves the published file for explicit review.
func (s *Store) CommitCoverExport(ctx context.Context, e cover.Export, a Asset) (Asset, error) {
	if !cover.ValidExport(e) || !e.MatchesAsset(a.ID, a.Name, a.Filename, a.SHA256, a.Bytes) {
		return Asset{}, ErrInvalid
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Asset{}, err
	}
	defer tx.Rollback()
	if err = fenceStoreWrite(ctx, tx); err != nil {
		return Asset{}, err
	}
	raw, err := coverSetting(ctx, tx, cover.DraftPrefix+e.Draft.ID)
	if err != nil {
		return Asset{}, err
	}
	current, err := cover.DecodeDraft(raw)
	if err != nil || !reflect.DeepEqual(current, e.Draft) {
		return Asset{}, ErrConflict
	}
	for _, input := range e.Inputs {
		existing, err := scanCatalogAsset(tx.QueryRowContext(ctx, catalogAssetSelect+" WHERE a.id=?", input.ID))
		if err != nil {
			return Asset{}, err
		}
		if existing.Role == "review" || existing.Bytes != input.Bytes || existing.SHA256 != input.SHA256 {
			return Asset{}, ErrConflict
		}
	}
	// Avoid colliding with existing producer IDs, even if the producer has
	// not registered an asset yet.
	var taken bool
	if err = tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM jobs WHERE id=? UNION ALL SELECT 1 FROM assets WHERE id=? UNION ALL SELECT 1 FROM settings WHERE key=?)", a.ID, a.ID, cover.ExportPrefix+a.ID).Scan(&taken); err != nil {
		return Asset{}, err
	}
	if taken {
		return Asset{}, ErrConflict
	}
	b, err := json.Marshal(e)
	if err != nil || len(b) > cover.RecordLimit {
		return Asset{}, ErrInvalid
	}
	out, err := scanAsset(tx.QueryRowContext(ctx, "INSERT INTO assets(id,name,filename,bytes,sha256,created_ms) VALUES(?,?,?,?,?,?) RETURNING "+assetCols, a.ID, a.Name, a.Filename, a.Bytes, a.SHA256, e.CreatedAt.UnixMilli()))
	if err != nil {
		return Asset{}, err
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO settings(key,value) VALUES(?,?)", cover.ExportPrefix+a.ID, string(b)); err != nil {
		return Asset{}, err
	}
	if err = tx.Commit(); err != nil {
		return Asset{}, err
	}
	return out, nil
}

// VisitCoverReferences is a bounded advisory scan. The transactional GC scan
// independently checks the same records immediately before eviction.
func (s *Store) VisitCoverReferences(ctx context.Context, visit func(json.RawMessage) error) (bool, error) {
	if visit == nil {
		return false, ErrInvalid
	}
	rows, err := s.db.QueryContext(ctx, `SELECT key,length(CAST(value AS BLOB)),CASE WHEN length(CAST(value AS BLOB))<=? THEN value ELSE '' END
		FROM settings WHERE key GLOB 'cover_draft_v1:*' OR key GLOB 'cover_export_v1:*' ORDER BY key LIMIT ?`, cover.RecordLimit, gcMaxRows+1)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	count, total := 0, 0
	for rows.Next() {
		var key, raw string
		var size int64
		if err = rows.Scan(&key, &size, &raw); err != nil {
			return false, err
		}
		count++
		if count > gcMaxRows || size < 0 || size > cover.RecordLimit || size > int64(gcMaxBytes-total) || cover.ValidateSetting(key, raw) != nil {
			return false, nil
		}
		total += int(size)
		if err = visit(json.RawMessage(raw)); err != nil {
			return false, err
		}
	}
	return rows.Err() == nil, rows.Err()
}
