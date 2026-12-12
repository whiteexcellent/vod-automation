package jobs

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strings"
)

// BeginEffectChecked is the production authorization boundary for an external
// YouTube mutation. It binds the effect to the exact job snapshot claimed by
// Runner; a changed payload under the same lease cannot authorize a provider request.
func (s *Store) BeginEffectChecked(ctx context.Context, snapshot Job) error {
	if s == nil || s.db == nil || ctx == nil || snapshot.ID == "" || snapshot.LeaseToken == "" ||
		snapshot.State != Running || !validRenderHex(snapshot.PayloadSHA256, 32) ||
		!strings.HasPrefix(snapshot.Kind, "youtube_") {
		return ErrConflict
	}
	canonical, err := canonicalObject(snapshot.Payload)
	if err != nil || !bytes.Equal([]byte(canonical), snapshot.Payload) {
		return ErrConflict
	}
	digest := sha256.Sum256([]byte(canonical))
	if hex.EncodeToString(digest[:]) != snapshot.PayloadSHA256 {
		return ErrConflict
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	current, err := lockRunning(ctx, tx, snapshot.ID, snapshot.LeaseToken)
	if err != nil {
		return err
	}
	if current.Kind != snapshot.Kind || current.PayloadSHA256 != snapshot.PayloadSHA256 ||
		!bytes.Equal(current.Payload, snapshot.Payload) {
		return ErrConflict
	}
	if current.CancelRequested {
		return ErrCancelRequested
	}
	if err = checkRunnerTransferAdmissionTx(ctx, tx, current); err != nil {
		return err
	}
	if current.Kind == "youtube_upload" {
		if err = setUploadRetry(ctx, tx, current.ID, "ambiguous"); err != nil {
			return err
		}
	}
	return tx.Commit()
}
