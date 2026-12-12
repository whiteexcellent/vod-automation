package jobs

import (
	"context"
	"strconv"
	"time"
)

// KickChannelByBroadcaster returns the immutable archive registration, not a
// new slug-based identity. IDs are exact signed-64-bit decimal strings.
func (s *Store) KickChannelByBroadcaster(ctx context.Context, broadcaster string) (Channel, error) {
	id, err := strconv.ParseInt(broadcaster, 10, 64)
	if err != nil || id <= 0 || strconv.FormatInt(id, 10) != broadcaster {
		return Channel{}, ErrInvalid
	}
	return scanChannel(s.db.QueryRowContext(ctx, channelSelect+" WHERE c.platform='kick' AND t.broadcaster_id=?", id))
}

// BindKickObservation pins the first verified provider ID. A renamed channel
// retains its original archive slug; an ID conflict never rebinds old data.
func (s *Store) BindKickObservation(ctx context.Context, registrationID, broadcaster, providerSlug string, at time.Time) (Channel, error) {
	id, err := strconv.ParseInt(broadcaster, 10, 64)
	if err != nil || id <= 0 || strconv.FormatInt(id, 10) != broadcaster || !slugPattern.MatchString(providerSlug) || at.IsZero() || at.UnixMilli() <= 0 || at.After(time.Now().Add(2*time.Minute)) {
		return Channel{}, ErrInvalid
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Channel{}, err
	}
	defer tx.Rollback()
	if err = fenceStoreWrite(ctx, tx); err != nil {
		return Channel{}, err
	}
	c, err := scanChannel(tx.QueryRowContext(ctx, channelSelect+" WHERE c.id=? AND c.platform='kick'", registrationID))
	if err != nil {
		return Channel{}, err
	}
	if !c.Enabled || (c.BroadcasterID != "" && c.BroadcasterID != broadcaster) || (c.BroadcasterID == "" && c.Slug != providerSlug) {
		return Channel{}, ErrConflict
	}
	var duplicate bool
	if err = tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM kick_channel_tracking WHERE broadcaster_id=? AND channel_id<>?)", id, registrationID).Scan(&duplicate); err != nil {
		return Channel{}, err
	}
	if duplicate {
		return Channel{}, ErrConflict
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO kick_channel_tracking(channel_id,broadcaster_id,provider_slug,checked_ms) VALUES(?,?,?,?)
ON CONFLICT(channel_id) DO UPDATE SET broadcaster_id=excluded.broadcaster_id,
provider_slug=CASE WHEN excluded.checked_ms>=kick_channel_tracking.checked_ms THEN excluded.provider_slug ELSE kick_channel_tracking.provider_slug END,
checked_ms=MAX(kick_channel_tracking.checked_ms,excluded.checked_ms)`, registrationID, id, providerSlug, at.UnixMilli())
	if err != nil {
		return Channel{}, err
	}
	c, err = scanChannel(tx.QueryRowContext(ctx, channelSelect+" WHERE c.id=?", registrationID))
	if err != nil {
		return Channel{}, err
	}
	return c, tx.Commit()
}

// SetKickTracking disables collection without deleting historical media/chat.
// The verified provider identity is intentionally retained when disabled.
func (s *Store) SetKickTracking(ctx context.Context, registrationID string, enabled, collectChat bool) (Channel, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Channel{}, err
	}
	defer tx.Rollback()
	if err = fenceStoreWrite(ctx, tx); err != nil {
		return Channel{}, err
	}
	res, err := tx.ExecContext(ctx, `INSERT INTO kick_channel_tracking(channel_id,enabled,collect_chat)
SELECT id,?,? FROM channels WHERE id=? AND platform='kick'
ON CONFLICT(channel_id) DO UPDATE SET enabled=excluded.enabled,collect_chat=excluded.collect_chat`, enabled, collectChat, registrationID)
	if err != nil {
		return Channel{}, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return Channel{}, err
	}
	if n != 1 {
		return Channel{}, ErrNotFound
	}
	c, err := scanChannel(tx.QueryRowContext(ctx, channelSelect+" WHERE c.id=?", registrationID))
	if err != nil {
		return Channel{}, err
	}
	return c, tx.Commit()
}
