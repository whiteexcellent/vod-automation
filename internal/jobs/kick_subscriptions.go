package jobs

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"regexp"
	"strconv"
	"time"
)

const kickSubscriptionPrefix = "kick_subscription_v1:"

var subscriptionIdentifier = regexp.MustCompile(`^[A-Za-z0-9_-]{1,100}$`)

// This is local authorization/reconciliation evidence, never proof of actual
// webhook delivery. Store exact decimal provider identity without JS rounding.
type KickSubscriptionRecord struct {
	ChannelID      string    `json:"channel_id"`
	AppID          string    `json:"app_id"`
	BroadcasterID  string    `json:"broadcaster_id"`
	Event          string    `json:"event"`
	Version        int       `json:"version"`
	State          string    `json:"state"`
	SubscriptionID string    `json:"subscription_id,omitempty"`
	Revision       int64     `json:"revision"`
	UpdatedAt      time.Time `json:"updated_at"`
	// Observation is separate from authorization revision and durable
	// pending intent. Only a fresh exact match can activate a managed binding.
	ObservedAt  *time.Time `json:"observed_at,omitempty"`
	Observation string     `json:"observation,omitempty"`
}

func validSubscriptionEvent(event string) bool {
	return event == "chat.message.sent" || event == "livestream.status.updated"
}
func validKickRecord(r KickSubscriptionRecord) bool {
	bid, err := strconv.ParseInt(r.BroadcasterID, 10, 64)
	if err != nil || bid <= 0 || strconv.FormatInt(bid, 10) != r.BroadcasterID {
		return false
	}
	if !validChannelID(r.ChannelID) || !subscriptionIdentifier.MatchString(r.AppID) || r.BroadcasterID == "" || !validSubscriptionEvent(r.Event) || r.Version != 1 || r.Revision < 0 {
		return false
	}
	if r.Observation != "" {
		if r.State != "present" || r.ObservedAt == nil || r.ObservedAt.IsZero() ||
			(r.Observation != "match" && r.Observation != "drift" && r.Observation != "unknown") {
			return false
		}
	} else if r.ObservedAt != nil {
		return false
	}
	switch r.State {
	case "unmanaged":
		return r.Revision == 0 && r.SubscriptionID == ""
	case "create_pending":
		return r.Revision > 0 && (r.SubscriptionID == "" || subscriptionIdentifier.MatchString(r.SubscriptionID))
	case "present", "delete_pending", "absent":
		return r.Revision > 0 && subscriptionIdentifier.MatchString(r.SubscriptionID)
	default:
		return false
	}
}

type kickRecordQuery interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func kickRecord(ctx context.Context, q kickRecordQuery, c Channel, app, event string) (KickSubscriptionRecord, error) {
	r := KickSubscriptionRecord{ChannelID: c.ID, AppID: app, BroadcasterID: c.BroadcasterID, Event: event, Version: 1, State: "unmanaged"}
	if !validKickRecord(r) {
		return KickSubscriptionRecord{}, ErrInvalid
	}
	var raw string
	err := q.QueryRowContext(ctx, "SELECT value FROM settings WHERE key=?", kickSubscriptionPrefix+c.ID+":"+event).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return r, nil
	}
	if err != nil {
		return KickSubscriptionRecord{}, err
	}
	var stored KickSubscriptionRecord
	if len(raw) > 4096 || json.Unmarshal([]byte(raw), &stored) != nil || !validKickRecord(stored) || stored.ChannelID != r.ChannelID || stored.AppID != app || stored.BroadcasterID != r.BroadcasterID || stored.Event != event {
		return KickSubscriptionRecord{}, ErrConflict
	}
	return stored, nil
}
func (s *Store) KickSubscription(ctx context.Context, channelID, app, event string) (KickSubscriptionRecord, error) {
	c, err := s.RegisteredKickChannelByID(ctx, channelID)
	if err != nil {
		return KickSubscriptionRecord{}, err
	}
	return kickRecord(ctx, s.db, c, app, event)
}

// CompareKickSubscription is called only by trusted Core after fresh provider
// observation or immediately before an explicitly authorized provider write.
// Pending intent survives crashes and cannot be reset to unmanaged by absence.
func (s *Store) CompareKickSubscription(ctx context.Context, expected KickSubscriptionRecord, state, id string) (KickSubscriptionRecord, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return KickSubscriptionRecord{}, err
	}
	defer tx.Rollback()
	if err = fenceStoreWrite(ctx, tx); err != nil {
		return KickSubscriptionRecord{}, err
	}
	c, err := scanChannel(tx.QueryRowContext(ctx, channelSelect+" WHERE c.platform='kick' AND c.id=?", expected.ChannelID))
	if err != nil {
		return KickSubscriptionRecord{}, err
	}
	old, err := kickRecord(ctx, tx, c, expected.AppID, expected.Event)
	if err != nil {
		return KickSubscriptionRecord{}, err
	}
	if old.Revision != expected.Revision || old.State != expected.State || old.SubscriptionID != expected.SubscriptionID || old.BroadcasterID != expected.BroadcasterID {
		return KickSubscriptionRecord{}, ErrConflict
	}
	allowed := false
	switch state {
	case "create_pending":
		allowed = (old.State == "unmanaged" || old.State == "absent") && id == "" && c.Enabled && (old.Event != "chat.message.sent" || c.CollectChat)
		// Persist a receipt only once; it is still pending, not active proof.
		allowed = allowed || (old.State == "create_pending" && old.SubscriptionID == "" && id != "")
	case "delete_pending":
		allowed = old.State == "present" && id == old.SubscriptionID
	case "present":
		allowed = (old.State == "unmanaged" || old.State == "absent" || old.State == "create_pending" || old.State == "present") && id != "" && (old.State != "create_pending" || old.SubscriptionID == "" || old.SubscriptionID == id) && (old.State != "present" || old.SubscriptionID == id)
	case "absent":
		allowed = (old.State == "present" || old.State == "delete_pending") && id == old.SubscriptionID
	}
	if !allowed {
		return KickSubscriptionRecord{}, ErrConflict
	}
	next := old
	next.State = state
	next.SubscriptionID = id
	next.Revision++
	next.UpdatedAt = time.Now().UTC()
	next.ObservedAt, next.Observation = nil, ""
	if state == "present" {
		at := next.UpdatedAt
		next.ObservedAt, next.Observation = &at, "match"
	}
	if !validKickRecord(next) {
		return KickSubscriptionRecord{}, ErrInvalid
	}
	raw, err := json.Marshal(next)
	if err != nil {
		return KickSubscriptionRecord{}, err
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO settings(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value", kickSubscriptionPrefix+c.ID+":"+old.Event, string(raw)); err != nil {
		return KickSubscriptionRecord{}, err
	}
	if err = tx.Commit(); err != nil {
		return KickSubscriptionRecord{}, err
	}
	return next, nil
}

// RecordKickSubscriptionObservation changes only observation evidence, never
// the durable authorization state, subscription ID or expected revision.
// A competing mutation invalidates the observation; stale checks cannot
// reactivate a revoked binding.
func (s *Store) RecordKickSubscriptionObservation(ctx context.Context, expected KickSubscriptionRecord, observation string, at time.Time) (KickSubscriptionRecord, error) {
	if expected.State != "present" || (observation != "match" && observation != "drift" && observation != "unknown") ||
		at.IsZero() || at.After(time.Now().Add(time.Second)) {
		return KickSubscriptionRecord{}, ErrInvalid
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return KickSubscriptionRecord{}, err
	}
	defer tx.Rollback()
	if err = fenceStoreWrite(ctx, tx); err != nil {
		return KickSubscriptionRecord{}, err
	}
	c, err := scanChannel(tx.QueryRowContext(ctx, channelSelect+" WHERE c.platform='kick' AND c.id=?", expected.ChannelID))
	if err != nil {
		return KickSubscriptionRecord{}, err
	}
	old, err := kickRecord(ctx, tx, c, expected.AppID, expected.Event)
	if err != nil {
		return KickSubscriptionRecord{}, err
	}
	if old.Revision != expected.Revision || old.State != "present" || old.SubscriptionID != expected.SubscriptionID ||
		old.BroadcasterID != expected.BroadcasterID || (old.ObservedAt != nil && at.Before(*old.ObservedAt)) {
		return KickSubscriptionRecord{}, ErrConflict
	}
	utc := at.UTC()
	old.ObservedAt, old.Observation = &utc, observation
	raw, err := json.Marshal(old)
	if err != nil {
		return KickSubscriptionRecord{}, err
	}
	if _, err = tx.ExecContext(ctx, "UPDATE settings SET value=? WHERE key=?", string(raw), kickSubscriptionPrefix+c.ID+":"+old.Event); err != nil {
		return KickSubscriptionRecord{}, err
	}
	if err = tx.Commit(); err != nil {
		return KickSubscriptionRecord{}, err
	}
	return old, nil
}

func (s *Store) ConfirmedKickSubscriptions(ctx context.Context, app string) ([]KickSubscriptionRecord, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT key,value FROM settings WHERE key GLOB 'kick_subscription_v1:*' ORDER BY key LIMIT 10001")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []KickSubscriptionRecord{}
	n := 0
	for rows.Next() {
		n++
		var key, raw string
		if err = rows.Scan(&key, &raw); err != nil {
			return nil, err
		}
		var r KickSubscriptionRecord
		if n > 10000 || len(raw) > 4096 || json.Unmarshal([]byte(raw), &r) != nil || !validKickRecord(r) || key != kickSubscriptionPrefix+r.ChannelID+":"+r.Event {
			return nil, ErrConflict
		}
		if r.AppID == app && r.State == "present" {
			out = append(out, r)
		}
	}
	return out, rows.Err()
}
