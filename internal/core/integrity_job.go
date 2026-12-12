package core

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/whiteexcellent/vod-automation/internal/jobs"
)

const VerifyMediaKind = "verify_media"

// A read-only verification binds a specific catalog revision by content.
// No path or URL is accepted and no data is published or repaired.
func (m MediaJobs) verificationSource(ctx context.Context, raw json.RawMessage) (exportSourceProof, error) {
	var p exportSourceProof
	if m.Library == nil || m.Library.Store == nil || strictJSON(raw, &p) != nil || !localID.MatchString(p.AssetID) || len(p.SHA256) != 64 || p.Bytes < 1 {
		return exportSourceProof{}, jobs.ErrInvalid
	}
	a, err := m.Library.Store.Asset(ctx, p.AssetID)
	if err != nil {
		return exportSourceProof{}, err
	}
	if a.SHA256 != p.SHA256 || a.Bytes != p.Bytes {
		return exportSourceProof{}, jobs.ErrConflict
	}
	return p, nil
}

func (m MediaJobs) ValidateVerification(ctx context.Context, r jobs.Request) error {
	if r.Kind != VerifyMediaKind {
		return jobs.ErrInvalid
	}
	_, err := m.verificationSource(ctx, r.Payload)
	return err
}

func (m MediaJobs) VerifyMedia(ctx context.Context, j jobs.Job, progress func(int) error) jobs.Outcome {
	if j.Kind != VerifyMediaKind || m.Library == nil {
		return fail(jobs.ErrInvalid)
	}
	release, err := m.Library.Acquire(ctx)
	if err != nil {
		return fail(err)
	}
	defer release()
	p, err := m.verificationSource(ctx, j.Payload)
	if err != nil {
		return fail(err)
	}
	if err = m.Library.VerifyIntegrity(ctx, p.AssetID); err != nil {
		if ctx.Err() != nil {
			return fail(ctx.Err())
		}
		return fail(errors.New("registered media failed integrity verification"))
	}
	if _, err = m.verificationSource(ctx, j.Payload); err != nil {
		return fail(err)
	}
	result, err := json.Marshal(p)
	if err != nil {
		return fail(err)
	}
	return jobs.Outcome{State: jobs.Succeeded, Result: result}
}
