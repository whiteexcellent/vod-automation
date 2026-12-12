package jobs

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

// publicationSourceTx reads the source eligibility and its identity in the
// caller's already write-fenced transaction. Outputs being registered or
// reconciled must not pass through this source-only check.
func publicationSourceTx(ctx context.Context, tx *sql.Tx, id string) (Asset, error) {
	a, err := scanCatalogAsset(tx.QueryRowContext(ctx, catalogAssetSelect+" WHERE a.id=?", id))
	if errors.Is(err, ErrNotFound) {
		return Asset{}, ErrConflict
	}
	if err != nil {
		return Asset{}, err
	}
	if a.Role != "source" && a.Role != "render" {
		return Asset{}, ErrConflict
	}
	return a.Asset, nil
}

// Recheck the saved revision and all catalog source identities while holding
// the same write lock that will publish the successful job result. The Core
// independently verifies file bytes before this transaction.
func checkFullRenderPinsTx(ctx context.Context, tx *sql.Tx, j Job) error {
	var p struct {
		ProjectID string `json:"project_id"`
		Revision  int64  `json:"project_revision"`
		Name      string `json:"name"`
		Sources   []struct {
			ID    string `json:"asset_id"`
			SHA   string `json:"sha256"`
			Bytes int64  `json:"bytes"`
		} `json:"source_pins"`
	}
	if !renderJSONUnique(j.Payload, 1<<20) || json.Unmarshal(j.Payload, &p) != nil || !validRenderHex(p.ProjectID, 16) || p.Revision < 1 || p.Name == "" || len(p.Sources) > 320 {
		return ErrConflict
	}
	var revision int64
	var name string
	err := tx.QueryRowContext(ctx, "SELECT revision,name FROM projects WHERE id=?", p.ProjectID).Scan(&revision, &name)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrConflict
	}
	if err != nil {
		return err
	}
	if revision != p.Revision || name != p.Name {
		return ErrConflict
	}
	last := ""
	for _, pin := range p.Sources {
		if !validRenderHex(pin.ID, 16) || pin.ID <= last || !validRenderHex(pin.SHA, 32) || pin.Bytes < 1 {
			return ErrConflict
		}
		last = pin.ID
		a, err := publicationSourceTx(ctx, tx, pin.ID)
		if err != nil {
			return err
		}
		if a.Bytes != pin.Bytes || a.SHA256 != pin.SHA {
			return ErrConflict
		}
	}
	return nil
}

// finishFullRenderTx never exposes a render catalog row before its successful
// terminal result. The filesystem link has already been made under Core's
// media slot and is recoverable from the durable final proof on rollback.
// The caller owns the transaction and the live running-job write fence.
func finishFullRenderTx(ctx context.Context, tx *sql.Tx, j Job, result json.RawMessage) (json.RawMessage, error) {
	if j.CancelRequested || j.DependencyStatus != DependenciesReady || len(j.Result) != 0 {
		return nil, ErrConflict
	}
	cp, e := loadRenderCheckpoint(ctx, tx, j.ID)
	if e != nil {
		return nil, e
	}
	if cp.Final == nil {
		return nil, ErrConflict
	}
	if !renderResultMatchesChat(j.Payload, result, cp) {
		return nil, ErrConflict
	}
	if e = checkFullRenderPinsTx(ctx, tx, j); e != nil {
		return nil, e
	}
	var fields map[string]json.RawMessage
	var asset Asset
	if !renderJSONUnique(result, 1<<20) || json.Unmarshal(result, &fields) != nil || json.Unmarshal(fields["asset"], &asset) != nil || asset.ID != j.ID || asset.Name == "" || len(asset.Name) > 200 || strings.TrimSpace(asset.Name) != asset.Name || asset.Bytes != cp.Final.Bytes || asset.SHA256 != cp.Final.SHA256 || !renderResultMatchesFinal(result, asset, *cp.Final) {
		return nil, ErrConflict
	}
	asset.Filename = j.ID + ".mp4"
	// Older builds could register a final before terminal commit. Do not adopt
	// an existing row here: explicit reconciliation is the only readback path.
	var exists int
	if e = tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM assets WHERE id=?)", j.ID).Scan(&exists); e != nil {
		return nil, e
	}
	if exists != 0 {
		return nil, ErrConflict
	}
	registered, e := scanAsset(tx.QueryRowContext(ctx, `INSERT INTO assets(id,name,filename,bytes,sha256,created_ms)
 SELECT ?,?,?,?,?,? FROM jobs WHERE id=? AND state='running' AND lease_token=? AND cancel_requested=0
 AND lease_until_ms>CAST(unixepoch('subsec')*1000 AS INTEGER) RETURNING `+assetCols, asset.ID, asset.Name, asset.Filename, asset.Bytes, asset.SHA256, time.Now().UnixMilli(), j.ID, j.LeaseToken))
	if errors.Is(e, ErrNotFound) {
		return nil, ErrLeaseLost
	}
	if e != nil {
		return nil, e
	}
	fields["asset"], e = json.Marshal(registered)
	if e != nil {
		return nil, e
	}
	canonical, e := json.Marshal(fields)
	if e != nil {
		return nil, e
	}
	if len(canonical) > 1<<20 {
		return nil, errors.New("render commit result exceeds limit")
	}
	return canonical, nil
}
