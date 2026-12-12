package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"

	"github.com/whiteexcellent/vod-automation/internal/jobs"
	"github.com/whiteexcellent/vod-automation/internal/media"
)

type proxyRangeKey struct{ start, end int64 }

// Index only the bounded current query; jobs/results remain the persistent
// source of truth. Malformed relevant rows make absence unprovable rather
// than silently disappearing from the index.
func indexProxyRanges(records []proxyCatalogRecord, req ProxyRangeRequest) (map[proxyRangeKey][]proxyCatalogRecord, bool) {
	index := make(map[proxyRangeKey][]proxyCatalogRecord)
	complete := true
	for _, r := range records {
		var p proxyPayload
		if !uniqueCleanupJSON(r.item.Job.Payload) || strictJSON(r.item.Job.Payload, &p) != nil || p.AssetID != req.AssetID || p.Height != req.Height {
			complete = false
			continue
		}
		key := proxyRangeKey{p.StartMS, p.EndMS}
		index[key] = append(index[key], r)
	}
	return index, complete
}

// An absent file or catalog row alone is never eviction proof. Accept only
// the completed, data-ID-bound GC receipt appended to the exact committed
// historical producer result by the offline maintenance transaction. The
// reconstructed asset here verifies historical metadata, not present bytes.
func (m ProxyJobs) completedProxyEviction(ctx context.Context, r proxyCatalogRecord, source jobs.Asset, p proxyPayload) bool {
	j := r.item.Job
	if r.item.Asset != nil || r.uncertain || j.State != jobs.Succeeded || j.CancelRequested || j.LeaseToken != "" || !uniqueCleanupJSON(j.Result) {
		return false
	}
	receipt, err := jobs.ReadProxyEviction(j.Result)
	if err != nil || receipt == nil || receipt.Status != jobs.ProxyEvictionComplete || receipt.AssetID != j.ID {
		return false
	}
	dataID, err := m.Library.Store.ProxyCatalogDataID(ctx)
	if err != nil || dataID != receipt.DataID {
		return false
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(j.Result, &fields) != nil {
		return false
	}
	delete(fields, jobs.ProxyEvictionField)
	raw, err := json.Marshal(fields)
	if err != nil {
		return false
	}
	var result proxyJobResult
	if strictJSON(raw, &result) != nil || result.Asset.ID != receipt.AssetID || result.Asset.SHA256 != receipt.SHA256 || result.Asset.Bytes != receipt.Bytes || result.Asset.CreatedAt.IsZero() {
		return false
	}
	a := result.Asset
	a.Filename = a.ID + ".mp4"
	historical := r
	historical.item.Asset = &a
	historical.item.Job.Result = raw
	request, result, valid := validProxyProducer(historical)
	if !valid || !sameProxyRange(request, p) || result.SourceSHA256 != source.SHA256 || result.Quality.Input.SizeBytes != source.Bytes || !validPlannedProxyRange(p, result.Quality.Input) {
		return false
	}
	for _, name := range []string{j.ID + ".mp4", media.ProxyWorkspaceName(j.ID + ".mp4")} {
		if _, err = m.Library.Root.Lstat(name); !errors.Is(err, os.ErrNotExist) {
			return false
		}
	}
	current, err := m.Library.Store.ProxyCatalogJob(ctx, j.ID)
	return err == nil && current.Asset == nil && current.Job.State == jobs.Succeeded && !current.Job.CancelRequested && current.Job.LeaseToken == "" && bytes.Equal(current.Job.Payload, j.Payload) && bytes.Equal(current.Job.Result, j.Result) && ctx.Err() == nil
}
