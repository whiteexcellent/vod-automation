package jobs

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

type YouTubeAccount struct {
	ID        string    `json:"id"`
	Label     string    `json:"label"`
	ChannelID string    `json:"channel_id"`
	CreatedAt time.Time `json:"created_at"`
}

func (s *Store) AddYouTubeAccount(ctx context.Context, a YouTubeAccount) error {
	if a.ID == "" || a.Label == "" || a.ChannelID == "" {
		return ErrInvalid
	}
	res, err := s.db.ExecContext(ctx, "INSERT INTO youtube_accounts(id,label,channel_id,created_ms) VALUES(?,?,?,?) ON CONFLICT DO NOTHING", a.ID, a.Label, a.ChannelID, time.Now().UnixMilli())
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrConflict
	}
	return nil
}
func scanAccount(row scanner) (YouTubeAccount, error) {
	var a YouTubeAccount
	var ms int64
	err := row.Scan(&a.ID, &a.Label, &a.ChannelID, &ms)
	if errors.Is(err, sql.ErrNoRows) {
		return a, ErrNotFound
	}
	a.CreatedAt = time.UnixMilli(ms).UTC()
	return a, err
}
func (s *Store) YouTubeAccount(ctx context.Context, id string) (YouTubeAccount, error) {
	return scanAccount(s.db.QueryRowContext(ctx, "SELECT id,label,channel_id,created_ms FROM youtube_accounts WHERE id=?", id))
}
func (s *Store) YouTubeAccounts(ctx context.Context) ([]YouTubeAccount, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT id,label,channel_id,created_ms FROM youtube_accounts ORDER BY created_ms,id LIMIT 200")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]YouTubeAccount, 0)
	for rows.Next() {
		a, e := scanAccount(rows)
		if e != nil {
			return nil, e
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// YouTubeUploadJobIDs returns checkpoint identities associated with an
// account. Callers use these only after the account-deletion guard succeeds.
func (s *Store) YouTubeUploadJobIDs(ctx context.Context, accountID string) ([]string, error) {
	if accountID == "" {
		return nil, ErrInvalid
	}
	rows, err := s.db.QueryContext(ctx, `SELECT id FROM jobs
		WHERE kind='youtube_upload' AND json_extract(payload,'$.account_id')=? ORDER BY id`, accountID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ids := make([]string, 0)
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func youtubeAccountDeletionBlocked(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, accountID string) (bool, error) {
	var blocked int
	err := q.QueryRowContext(ctx, `SELECT EXISTS(
		SELECT 1 FROM jobs
		WHERE json_extract(payload,'$.account_id')=?
		AND state IN ('queued','running','waiting_space','needs_review')
		UNION ALL
		SELECT 1 FROM workflows w
		LEFT JOIN jobs u ON u.id=w.upload_job_id
		WHERE json_extract(w.spec,'$.account_id')=? AND w.canceled=0
		AND (w.upload_job_id IS NULL OR u.id IS NULL OR u.state IN ('queued','running','waiting_space','needs_review'))
		UNION ALL
		SELECT 1 FROM settings WHERE key GLOB 'workflow_profile_v1:*' AND json_extract(value,'$.account_id')=?
	)`, accountID, accountID, accountID).Scan(&blocked)
	return blocked != 0, err
}

// CheckYouTubeAccountDeletion gives the UI a useful conflict before any
// protected credential/checkpoint file is removed.
func (s *Store) CheckYouTubeAccountDeletion(ctx context.Context, accountID string) error {
	if accountID == "" {
		return ErrInvalid
	}
	if _, err := s.YouTubeAccount(ctx, accountID); err != nil {
		return err
	}
	blocked, err := youtubeAccountDeletionBlocked(ctx, s.db, accountID)
	if err != nil {
		return err
	}
	if blocked {
		return ErrConflict
	}
	return nil
}

// DeleteYouTubeAccount rechecks references in the same transaction as the
// deletion. Active, waiting, ambiguous and not-yet-uploaded workflows retain
// their account until they are resolved or explicitly canceled.
func (s *Store) DeleteYouTubeAccount(ctx context.Context, accountID string) error {
	if accountID == "" {
		return ErrInvalid
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = fenceStoreWrite(ctx, tx); err != nil {
		return err
	}
	var exists int
	if err = tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM youtube_accounts WHERE id=?)", accountID).Scan(&exists); err != nil {
		return err
	}
	if exists == 0 {
		return ErrNotFound
	}
	blocked, err := youtubeAccountDeletionBlocked(ctx, tx, accountID)
	if err != nil {
		return err
	}
	if blocked {
		return ErrConflict
	}
	if err = rememberAccountUploads(ctx, tx, accountID); err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, "DELETE FROM youtube_accounts WHERE id=?", accountID)
	if err != nil {
		return err
	}
	if n, e := res.RowsAffected(); e != nil {
		return e
	} else if n != 1 {
		return ErrNotFound
	}
	return tx.Commit()
}
