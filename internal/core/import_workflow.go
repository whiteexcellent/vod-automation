package core

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/whiteexcellent/vod-automation/internal/assets"
	"github.com/whiteexcellent/vod-automation/internal/jobs"
	"github.com/whiteexcellent/vod-automation/internal/media"
)

// A local VOD workflow is an assertion about the original source. A settled
// render may be uploaded directly, but must not be relabeled as that source.
func importedWorkflowSource(ctx context.Context, store *jobs.Store, id string) (jobs.Asset, error) {
	a, err := store.CatalogAsset(ctx, id)
	if err != nil {
		return jobs.Asset{}, err
	}
	if a.Role != "source" || !strings.HasPrefix(assets.MediaType(a.Name), "video/") {
		return jobs.Asset{}, jobs.ErrInvalid
	}
	return a.Asset, nil
}

// Verify an already imported video without copying, changing or discovering
// any media. The operator supplied stream association is not provider proof.
func (m MediaJobs) verifyImportedVideo(ctx context.Context, j jobs.Job, progress func(int) error) jobs.Outcome {
	return verifyLocalVideo(ctx, m.Library, j, progress, m.Engine.Probe)
}

func verifyLocalVideo(ctx context.Context, l *assets.Library, j jobs.Job, progress func(int) error, probe func(context.Context, string) (media.MediaInfo, error)) jobs.Outcome {
	var p probePayload
	if strictJSON(j.Payload, &p) != nil || !localID.MatchString(p.AssetID) || l == nil || l.Store == nil || probe == nil {
		return fail(jobs.ErrInvalid)
	}
	release, err := l.Acquire(ctx)
	if err != nil {
		return fail(err)
	}
	defer release()
	a, err := importedWorkflowSource(ctx, l.Store, p.AssetID)
	if err != nil {
		return fail(err)
	}
	if err = l.VerifyIntegrity(ctx, p.AssetID); err != nil {
		return jobs.Outcome{State: jobs.NeedsReview, Message: "Imported asset failed integrity verification."}
	}
	if err = progress(40); err != nil {
		return fail(err)
	}
	checkSource := func() error {
		current, e := importedWorkflowSource(ctx, l.Store, p.AssetID)
		if e != nil {
			return e
		}
		if !sameCommittedAsset(a, current) {
			return jobs.ErrConflict
		}
		return nil
	}
	if err = checkSource(); err != nil {
		return jobs.Outcome{State: jobs.NeedsReview, Message: "Imported source identity or role changed before verification."}
	}
	path, err := l.LocalPath(ctx, p.AssetID)
	if err != nil {
		return fail(err)
	}
	info, err := probe(ctx, path)
	if err != nil || info.SizeBytes != a.Bytes || info.DurationSeconds <= 0 {
		return jobs.Outcome{State: jobs.NeedsReview, Message: "Imported file did not pass media verification."}
	}
	if _, ok := info.Video(); !ok {
		return jobs.Outcome{State: jobs.NeedsReview, Message: "Imported file contains no video."}
	}
	if err = l.VerifyIntegrity(ctx, p.AssetID); err != nil {
		return jobs.Outcome{State: jobs.NeedsReview, Message: "Imported file changed during verification."}
	}
	if err = checkSource(); err != nil {
		return jobs.Outcome{State: jobs.NeedsReview, Message: "Imported source identity or role changed during verification."}
	}
	if err = CheckWorkflowEffect(ctx); err != nil {
		return jobs.Outcome{State: jobs.NeedsReview, Message: "Signed workflow association changed during local source verification."}
	}
	info.Path = ""
	result, err := json.Marshal(map[string]any{"asset": a, "source": info, "reencoded": false, "local_import": true})
	if err != nil {
		return fail(err)
	}
	return jobs.Outcome{State: jobs.Succeeded, Result: result}
}
