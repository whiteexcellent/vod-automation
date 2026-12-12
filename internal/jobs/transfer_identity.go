package jobs

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// A different idempotency key is not authority to repeat an existing effect.
// Only an unclaimed, terminal job with no result can release its reservation.
var ErrDuplicateTransfer = fmt.Errorf("%w: matching transfer already exists; inspect its original job", ErrConflict)

const effectMayExist = "(j.state NOT IN ('failed','canceled') OR j.attempts>0 OR j.result IS NOT NULL OR EXISTS(SELECT 1 FROM assets WHERE id=j.id))"
const uploadIdentityPrefix = "upload_identity_v1:"

type transferIdentity struct {
	URL       string `json:"url"`
	AccountID string `json:"account_id"`
	AssetID   string `json:"asset_id"`
}

func uploadIdentity(ctx context.Context, tx *sql.Tx, p transferIdentity) (string, string, int64, error) {
	var channel, digest string
	var size int64
	err := tx.QueryRowContext(ctx, `SELECT a.channel_id,b.sha256,b.bytes FROM youtube_accounts a CROSS JOIN assets b WHERE a.id=? AND b.id=?`, p.AccountID, p.AssetID).Scan(&channel, &digest, &size)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", 0, nil
	}
	if err != nil {
		return "", "", 0, err
	}
	if size < 1 || len(digest) != 64 || digest != strings.ToLower(digest) {
		return "", "", 0, ErrInvalid
	}
	if _, err = hex.DecodeString(digest); err != nil {
		return "", "", 0, ErrInvalid
	}
	// The account row may later be deleted/recreated; use immutable provider
	// channel identity and the exact content digest, never a mutable label.
	raw, _ := json.Marshal([]any{channel, digest, size})
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), digest, size, nil
}

// checkTransferIdentity must run inside the same write transaction as job
// creation. It also covers pre-upgrade jobs which do not yet have a ledger.
// A workflow reservation protects an already registered source until its
// dependent upload is created. The advancement transaction itself orders
// competing workflows: first job wins, the other is marked for inspection.
func checkTransferIdentity(ctx context.Context, tx *sql.Tx, kind, raw, jobID string, pendingWorkflow bool) error {
	if !isDownloadKind(kind) && kind != "youtube_upload" {
		return nil
	}
	var p transferIdentity
	if json.Unmarshal([]byte(raw), &p) != nil {
		return ErrInvalid
	}
	var found bool
	if isDownloadKind(kind) {
		if p.URL == "" {
			return nil
		} // internal legacy/synthetic jobs; Core validates source
		err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM jobs j WHERE j.id<>? AND j.kind IN ('media_download','media_hls_download') AND json_extract(j.payload,'$.url')=? AND `+effectMayExist+`)`, jobID, p.URL).Scan(&found)
		if err != nil {
			return err
		}
		if found {
			return ErrDuplicateTransfer
		}
		return nil
	}
	if p.AccountID == "" || p.AssetID == "" {
		return nil
	}
	fp, digest, size, err := uploadIdentity(ctx, tx, p)
	if err != nil {
		return err
	}
	err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM jobs j LEFT JOIN assets a ON a.id=json_extract(j.payload,'$.asset_id')
	WHERE j.id<>? AND j.kind='youtube_upload' AND json_extract(j.payload,'$.account_id')=? AND
	(json_extract(j.payload,'$.asset_id')=? OR (?<>'' AND a.sha256=? AND a.bytes=?)) AND `+effectMayExist+`)`, jobID, p.AccountID, p.AssetID, digest, digest, size).Scan(&found)
	if err != nil {
		return err
	}
	if found {
		return ErrDuplicateTransfer
	}
	if fp != "" {
		err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM settings i LEFT JOIN jobs j ON j.id=i.value WHERE i.key GLOB ? AND i.value<>? AND (j.id IS NULL OR `+effectMayExist+`))`, uploadIdentityPrefix+fp+":*", jobID).Scan(&found)
		if err != nil {
			return err
		}
		if found {
			return ErrDuplicateTransfer
		}
	}
	if pendingWorkflow {
		err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM workflows w JOIN jobs d ON d.id=w.download_job_id
		 LEFT JOIN assets a ON a.id=COALESCE(NULLIF(json_extract(w.spec,'$.local_asset_id'),''),w.download_job_id)
		 WHERE w.canceled=0 AND w.error='' AND w.upload_job_id IS NULL AND d.state NOT IN ('failed','canceled')
		 AND json_extract(w.spec,'$.account_id')=? AND
		 (COALESCE(NULLIF(json_extract(w.spec,'$.local_asset_id'),''),w.download_job_id)=? OR (?<>'' AND a.sha256=? AND a.bytes=?)))`, p.AccountID, p.AssetID, digest, digest, size).Scan(&found)
		if err != nil {
			return err
		}
		if found {
			return ErrDuplicateTransfer
		}
	}
	if fp != "" && jobID != "" {
		_, err = tx.ExecContext(ctx, `INSERT INTO settings(key,value) VALUES(?,?) ON CONFLICT(key) DO NOTHING`, uploadIdentityPrefix+fp+":"+jobID, jobID)
	}
	return err
}

// Preserve the exact content/channel reservation of old, terminal uploads
// before deleting their account identity. No credentials enter this ledger.
func rememberAccountUploads(ctx context.Context, tx *sql.Tx, accountID string) error {
	rows, err := tx.QueryContext(ctx, `SELECT j.id,json_extract(j.payload,'$.asset_id') FROM jobs j JOIN assets a ON a.id=json_extract(j.payload,'$.asset_id')
	WHERE j.kind='youtube_upload' AND json_extract(j.payload,'$.account_id')=? AND `+effectMayExist, accountID)
	if err != nil {
		return err
	}
	type prior struct{ id, asset string }
	var page []prior
	for rows.Next() {
		var p prior
		if err = rows.Scan(&p.id, &p.asset); err != nil {
			rows.Close()
			return err
		}
		page = append(page, p)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	for _, p := range page {
		fp, _, _, e := uploadIdentity(ctx, tx, transferIdentity{AccountID: accountID, AssetID: p.asset})
		if e != nil {
			return e
		}
		if fp != "" {
			if _, e = tx.ExecContext(ctx, `INSERT INTO settings(key,value) VALUES(?,?) ON CONFLICT(key) DO NOTHING`, uploadIdentityPrefix+fp+":"+p.id, p.id); e != nil {
				return e
			}
		}
	}
	return nil
}
