package jobs

import (
	"context"
	"encoding/json"
	"time"
)

// ProxyCatalogItem is read-only provenance. An asset is present only when the
// producing job owns its registration; reuse jobs deliberately have no row.
type ProxyCatalogItem struct {
	Job   Job
	Asset *Asset
}

// ProxyCatalog uses keyset pages over existing durable jobs and assets. No
// auxiliary index or migration is required; the caller bounds total rows,
// bytes, deadline and hashing. Include all states for conservative accounting.
func (s *Store) ProxyCatalog(ctx context.Context, cursor string, limit int) ([]ProxyCatalogItem, string, error) {
	if limit < 1 || limit > 100 {
		return nil, "", ErrInvalid
	}
	return s.proxyCatalogQuery(ctx, `j.kind='media_proxy' AND j.id>?`, []any{cursor}, limit)
}

// ProxyRangeCatalog restricts the durable lookup to a single source/profile
// and the start positions of a bounded playback window. json_each handles
// historical case-insensitive Go JSON field matching and omitted zero starts.
// No schema/index changes: SQLite work is bounded by the caller's deadline.
// Include every state (not just successful producers), so unresolved effects
// prevent accidental replacement requests. Results still require Core proof.
func (s *Store) ProxyRangeCatalog(ctx context.Context, assetID string, height int, firstStartMS, lastStartMS int64, cursor string, limit int) ([]ProxyCatalogItem, string, error) {
	if !validChannelID(assetID) || (height != 360 && height != 540) || firstStartMS < 0 || lastStartMS < firstStartMS || lastStartMS > 7*24*60*60*1000 || lastStartMS-firstStartMS > 11*60*1000 || limit < 1 || limit > 100 {
		return nil, "", ErrInvalid
	}
	// JSON input is canonicalized at insertion. CASE guards legacy corrupt
	// rows; unknown identities cannot authorize a hit. For missing/invalid
	// start include the row conservatively when the window starts at zero.
	return s.proxyCatalogQuery(ctx, `j.kind='media_proxy' AND j.id>? AND EXISTS(
		SELECT 1 FROM json_each(CASE WHEN json_valid(j.payload) THEN j.payload ELSE '{}' END) WHERE lower(key)='asset_id' AND type='text' AND value=?
	) AND EXISTS(
		SELECT 1 FROM json_each(CASE WHEN json_valid(j.payload) THEN j.payload ELSE '{}' END) WHERE lower(key)='height' AND type='integer' AND value=?
	) AND (EXISTS(
		SELECT 1 FROM json_each(CASE WHEN json_valid(j.payload) THEN j.payload ELSE '{}' END) WHERE lower(key)='start_ms' AND type='integer' AND value BETWEEN ? AND ?
	) OR (?=0 AND NOT EXISTS(
		SELECT 1 FROM json_each(CASE WHEN json_valid(j.payload) THEN j.payload ELSE '{}' END) WHERE lower(key)='start_ms'
	)))`, []any{cursor, assetID, height, firstStartMS, lastStartMS, firstStartMS}, limit)
}

func (s *Store) proxyCatalogQuery(ctx context.Context, where string, args []any, limit int) ([]ProxyCatalogItem, string, error) {
	// Only internal constant SQL clauses above are accepted. Bound materialized
	// rows before transferring payload/result JSON into Go memory.
	rows, err := s.db.QueryContext(ctx, `SELECT j.id,j.state,j.payload,COALESCE(j.result,''),j.progress,j.attempts,j.cancel_requested,j.lease_token,j.created_ms,j.updated_ms,
		COALESCE(a.id,''),COALESCE(a.name,''),COALESCE(a.filename,''),COALESCE(a.bytes,0),COALESCE(a.sha256,''),COALESCE(a.created_ms,0)
		FROM jobs j LEFT JOIN assets a ON a.id=j.id WHERE `+where+` ORDER BY j.id LIMIT ?`, append(args, limit+1)...)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()
	out := make([]ProxyCatalogItem, 0, limit)
	for rows.Next() {
		var j Job
		var a Asset
		var payload, result string
		var created, updated, assetCreated int64
		var canceled int
		if err = rows.Scan(&j.ID, &j.State, &payload, &result, &j.Progress, &j.Attempts, &canceled, &j.LeaseToken, &created, &updated, &a.ID, &a.Name, &a.Filename, &a.Bytes, &a.SHA256, &assetCreated); err != nil {
			return nil, "", err
		}
		j.Kind = "media_proxy"
		j.Payload = json.RawMessage(payload)
		j.Result = json.RawMessage(result)
		j.CancelRequested = canceled != 0
		j.CreatedAt = time.UnixMilli(created).UTC()
		j.UpdatedAt = time.UnixMilli(updated).UTC()
		item := ProxyCatalogItem{Job: j}
		if a.ID != "" {
			a.CreatedAt = time.UnixMilli(assetCreated).UTC()
			item.Asset = &a
		}
		out = append(out, item)
	}
	if err = rows.Err(); err != nil {
		return nil, "", err
	}
	next := ""
	if len(out) > limit {
		out = out[:limit]
		next = out[len(out)-1].Job.ID
	}
	return out, next, nil
}

// ProxyCatalogJob returns a single current joined snapshot for a producer
// recheck without a full catalog scan.
func (s *Store) ProxyCatalogJob(ctx context.Context, id string) (ProxyCatalogItem, error) {
	if !validChannelID(id) {
		return ProxyCatalogItem{}, ErrInvalid
	}
	items, _, err := s.proxyCatalogQuery(ctx, `j.kind='media_proxy' AND j.id=?`, []any{id}, 1)
	if err != nil {
		return ProxyCatalogItem{}, err
	}
	if len(items) != 1 {
		return ProxyCatalogItem{}, ErrNotFound
	}
	return items[0], nil
}

// ProxyCatalogDataID never initializes settings. Read-only planning must not
// generate a new database identity while inspecting historical eviction proof.
func (s *Store) ProxyCatalogDataID(ctx context.Context) (string, error) {
	var id string
	err := s.db.QueryRowContext(ctx, `SELECT value FROM settings WHERE key='data_id_v1'`).Scan(&id)
	if err != nil {
		return "", err
	}
	if !validChannelID(id) {
		return "", ErrConflict
	}
	return id, nil
}
