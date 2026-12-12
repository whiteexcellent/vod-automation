package jobs

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
)

// A profile belongs to the local Kick channel identity. Jobs keep a resolved
// copy of its policy so later edits never change work already authorized.
type WorkflowProfile struct {
	Mode     string `json:"mode"`
	Revision int64  `json:"revision"`
	// Zero selects the normal source policy (highest for HLS); positive
	// values require an exact advertised HLS variant height.
	QualityHeight    int    `json:"quality_height,omitempty"`
	ArchiveCopy      bool   `json:"archive_copy,omitempty"`
	PostArchive      string `json:"post_archive,omitempty"`
	AccountID        string `json:"account_id,omitempty"`
	TitleTemplate    string `json:"title_template,omitempty"`
	ThumbnailAssetID string `json:"thumbnail_asset_id,omitempty"`
	MadeForKids      *bool  `json:"made_for_kids,omitempty"`
}

func (p WorkflowProfile) valid() bool {
	if !p.ValidQualityPreference() || (p.ArchiveCopy && p.Mode != "archive") ||
		(p.PostArchive != "" && (p.PostArchive != PostArchiveEditReview || p.Mode != "archive" || !p.ArchiveCopy)) {
		return false
	}
	switch p.Mode {
	case "off", "archive":
		return p.AccountID == "" && p.TitleTemplate == "" && p.ThumbnailAssetID == "" && p.MadeForKids == nil
	case "private_upload":
		return p.AccountID != "" && p.MadeForKids != nil
	}
	return false
}

// ValidQualityPreference is also checked at the HTTP boundary before
// acquiring account resources. An off profile has no download preference.
func (p WorkflowProfile) ValidQualityPreference() bool {
	return p.QualityHeight >= 0 && p.QualityHeight <= 16384 && (p.Mode != "off" || p.QualityHeight == 0)
}

func workflowProfile(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, channel string) (string, WorkflowProfile, error) {
	var key string
	var raw sql.NullString
	err := q.QueryRowContext(ctx, `SELECT 'workflow_profile_v1:' || c.id, s.value FROM channels c
		LEFT JOIN settings s ON s.key='workflow_profile_v1:' || c.id
		WHERE c.platform='kick' AND c.slug=?`, channel).Scan(&key, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return "", WorkflowProfile{}, ErrNotFound
	}
	if err != nil {
		return "", WorkflowProfile{}, err
	}
	if !raw.Valid {
		return key, WorkflowProfile{Mode: "off"}, nil
	}
	var p WorkflowProfile
	if json.Unmarshal([]byte(raw.String), &p) != nil || !p.valid() || p.Revision < 1 {
		return "", WorkflowProfile{}, errors.New("invalid persisted workflow profile")
	}
	return key, p, nil
}

func (s *Store) WorkflowProfile(ctx context.Context, channel string) (WorkflowProfile, error) {
	_, p, err := workflowProfile(ctx, s.db, channel)
	return p, err
}

func (s *Store) SetWorkflowProfile(ctx context.Context, channel string, p WorkflowProfile) (WorkflowProfile, error) {
	if !slugPattern.MatchString(channel) || !p.valid() || p.Revision < 0 {
		return WorkflowProfile{}, ErrInvalid
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return WorkflowProfile{}, err
	}
	defer tx.Rollback()
	if err = fenceStoreWrite(ctx, tx); err != nil {
		return WorkflowProfile{}, err
	}
	key, old, err := workflowProfile(ctx, tx, channel)
	if err != nil {
		return WorkflowProfile{}, err
	}
	if old.Revision != p.Revision {
		return WorkflowProfile{}, ErrConflict
	}
	if p.Mode == "private_upload" {
		var exists bool
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM youtube_accounts WHERE id=?)", p.AccountID).Scan(&exists); err != nil {
			return WorkflowProfile{}, err
		}
		if !exists {
			return WorkflowProfile{}, ErrNotFound
		}
	}
	p.Revision++
	raw, err := json.Marshal(p)
	if err != nil {
		return WorkflowProfile{}, err
	}
	_, err = tx.ExecContext(ctx, "INSERT INTO settings(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value", key, string(raw))
	if err != nil {
		return WorkflowProfile{}, err
	}
	return p, tx.Commit()
}
