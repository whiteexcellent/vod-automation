package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/composition"
	"github.com/whiteexcellent/vod-automation/internal/jobs"
)

const (
	proxyReferenceRows           = 10000
	proxyReferenceBytes          = 32 << 20
	proxyPreviewEntries          = 100
	proxyPreviewHashBudget int64 = 512 << 20
)

// ProxyStoragePreview is advisory only. Logical bytes include known proxy
// artifacts, not physical disk allocation. No entry is authorization to delete.
// Any incomplete catalog/reference scan disables all cleanup candidates.
type ProxyStoragePreview struct {
	QuotaBytes         int64               `json:"quota_bytes"`
	AccountedBytes     int64               `json:"accounted_bytes"`
	RegisteredBytes    int64               `json:"registered_bytes"`
	UnregisteredBytes  int64               `json:"unregistered_bytes"`
	AvailableBytes     int64               `json:"available_bytes"`
	AccountingComplete bool                `json:"accounting_complete"`
	ReferencesComplete bool                `json:"references_complete"`
	UnknownWorkspaces  int                 `json:"unknown_workspaces"`
	ScannedProxyJobs   int                 `json:"scanned_proxy_jobs"`
	CandidateCount     int                 `json:"candidate_count"`
	CandidateBytes     int64               `json:"candidate_bytes"`
	ProtectedCount     int                 `json:"protected_count"`
	EntriesTruncated   bool                `json:"entries_truncated"`
	ReadOnly           bool                `json:"read_only"`
	Entries            []ProxyStorageEntry `json:"entries"`
}

type ProxyStorageEntry struct {
	JobID         string   `json:"job_id"`
	AssetID       string   `json:"asset_id,omitempty"`
	SourceAssetID string   `json:"source_asset_id,omitempty"`
	SourceSHA256  string   `json:"source_sha256,omitempty"`
	Height        int      `json:"height,omitempty"`
	StartMS       int64    `json:"start_ms"`
	EndMS         int64    `json:"end_ms"`
	Bytes         int64    `json:"bytes"`
	Status        string   `json:"status"` // candidate or protected; never deletable.
	Reasons       []string `json:"reasons"`
}

type proxyReferences struct {
	ids         map[string]map[string]bool
	complete    bool
	rows, bytes int
}

func (r *proxyReferences) mark(id, reason string) {
	if _, ok := r.ids[id]; ok {
		r.ids[id][reason] = true
	}
}

// Match every possible canonical asset ID in decoded JSON strings and keys,
// including references nested in future multitrack layers or embedded in
// URL-like values. False positives protect extra data; never miss a plain ID.
func (r *proxyReferences) text(s, reason, ignore string) {
	if len(s) < 32 {
		return
	}
	s = strings.ToLower(s)
	run := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= '0' && c <= '9' || c >= 'a' && c <= 'f' {
			run++
		} else {
			run = 0
		}
		if run >= 32 {
			id := s[i-31 : i+1]
			if id != ignore {
				r.mark(id, reason)
			}
		}
	}
}

func (r *proxyReferences) take(raw []byte) bool {
	if r.rows >= proxyReferenceRows || len(raw) > proxyReferenceBytes-r.bytes {
		r.complete = false
		return false
	}
	r.rows++
	r.bytes += len(raw)
	return true
}

func (r *proxyReferences) scanJSON(ctx context.Context, raw []byte, reason, ignore string) error {
	if len(raw) == 0 {
		return nil
	}
	if !r.take(raw) {
		return nil
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	depth := 0
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		t, err := d.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			r.complete = false
			return nil
		}
		switch v := t.(type) {
		case string:
			r.text(v, reason, ignore)
		case json.Delim:
			if v == '{' || v == '[' {
				depth++
			} else {
				depth--
			}
			if depth > 64 || depth < 0 {
				r.complete = false
				return nil
			}
		}
	}
	if depth != 0 || !json.Valid(raw) {
		r.complete = false
	}
	return nil
}

// Only recognized project document families can prove absence of a reference.
// Unknown or malformed documents conservatively protect ALL derivatives even
// if no literal ID was found. Known documents still scan all nested values.
func knownProxyProject(raw json.RawMessage) bool {
	if !uniqueCleanupJSON(raw) {
		return false
	}
	// The shared save validator recognizes strict multitrack wrappers,
	// including their optional chat layer. Do not accept arbitrary future
	// kinds merely because the general save validator tolerates legacy data.
	var tag struct {
		Kind string `json:"kind"`
	}
	if json.Unmarshal(raw, &tag) != nil {
		return false
	}
	if tag.Kind == "multitrack-v2" || tag.Kind == "multitrack-v3" {
		return validateVersionedProject(raw) == nil
	}
	var wrapped struct {
		Kind     string          `json:"kind"`
		Document json.RawMessage `json:"document"`
	}
	if strictJSON(raw, &wrapped) == nil && len(wrapped.Document) > 0 {
		switch wrapped.Kind {
		case "composition-v1":
			_, err := composition.Decode(bytes.NewReader(wrapped.Document))
			return err == nil
		}
		return false
	}
	var timeline struct {
		SchemaVersion int `json:"schema_version"`
		Segments      []struct {
			ID      string `json:"id"`
			AssetID string `json:"asset_id"`
			StartMS int64  `json:"start_ms"`
			EndMS   int64  `json:"end_ms"`
		} `json:"segments"`
		ExportMode string `json:"export_mode"`
	}
	if strictJSON(raw, &timeline) != nil || timeline.SchemaVersion != 1 || timeline.Segments == nil || len(timeline.Segments) > 32 || (timeline.ExportMode != "auto" && timeline.ExportMode != "copy" && timeline.ExportMode != "encode") {
		return false
	}
	for _, segment := range timeline.Segments {
		if segment.ID == "" || !validProxyID(segment.AssetID) || segment.StartMS < 0 || segment.EndMS < 0 || segment.StartMS > 7*24*60*60*1000 || segment.EndMS > 7*24*60*60*1000 || (segment.EndMS != 0 && segment.EndMS <= segment.StartMS) {
			return false
		}
	}
	return true
}

func (m ProxyJobs) proxyReferenceScan(ctx context.Context, c proxyCatalogSnapshot) (proxyReferences, error) {
	r := proxyReferences{ids: map[string]map[string]bool{}, complete: true}
	for _, record := range c.records {
		if record.item.Asset != nil {
			r.ids[record.item.Job.ID] = map[string]bool{}
		}
	}
	// Include all job histories, not just pending work, because reused proxy
	// results and dependency edges can retain a producer asset. Ignore only a
	// producer's self-reference in its own success result.
	cursor := ""
	for {
		if r.rows >= proxyReferenceRows {
			r.complete = false
			return r, nil
		}
		batch, next, err := m.Library.Store.List(ctx, cursor, min(64, proxyReferenceRows-r.rows))
		if err != nil {
			return r, err
		}
		for _, j := range batch {
			if err = r.scanJSON(ctx, j.Payload, "job_reference", ""); err != nil {
				return r, err
			}
			ignore := ""
			if j.Kind == "media_proxy" && j.State == jobs.Succeeded {
				ignore = j.ID
			}
			if err = r.scanJSON(ctx, j.Result, "job_result_reference", ignore); err != nil {
				return r, err
			}
			for _, id := range j.DependsOn {
				r.mark(id, "job_dependency")
			}
			// Count even empty or unusually shaped rows against the row cap.
			if !r.take(nil) {
				return r, nil
			}
			if r.rows >= proxyReferenceRows || r.bytes >= proxyReferenceBytes {
				r.complete = false
				return r, nil
			}
		}
		if next == "" {
			break
		}
		cursor = next
	}
	cursor = ""
	for {
		if r.rows >= proxyReferenceRows {
			r.complete = false
			return r, nil
		}
		batch, next, err := m.Library.Store.Projects(ctx, cursor, min(64, proxyReferenceRows-r.rows))
		if err != nil {
			return r, err
		}
		for _, p := range batch {
			if !knownProxyProject(p.Document) {
				r.complete = false
			}
			if err = r.scanJSON(ctx, p.Document, "project_reference", ""); err != nil {
				return r, err
			}
			if r.rows >= proxyReferenceRows || r.bytes >= proxyReferenceBytes {
				r.complete = false
				return r, nil
			}
		}
		if next == "" {
			break
		}
		cursor = next
	}
	cursor = ""
	for {
		if r.rows >= proxyReferenceRows {
			r.complete = false
			return r, nil
		}
		batch, next, err := m.Library.Store.Workflows(ctx, cursor, min(64, proxyReferenceRows-r.rows))
		if err != nil {
			return r, err
		}
		for _, w := range batch {
			r.mark(w.DownloadJobID, "workflow_reference")
			r.mark(w.UploadJobID, "workflow_reference")
			r.mark(w.Spec.LocalAssetID, "workflow_reference")
			r.mark(w.Spec.ThumbnailAssetID, "workflow_reference")
			raw, e := json.Marshal(w.Spec)
			if e != nil {
				r.complete = false
				continue
			}
			if err = r.scanJSON(ctx, raw, "workflow_reference", ""); err != nil {
				return r, err
			}
			if r.rows >= proxyReferenceRows || r.bytes >= proxyReferenceBytes {
				r.complete = false
				return r, nil
			}
		}
		if next == "" {
			break
		}
		cursor = next
	}
	complete, err := m.Library.Store.VisitProxyGCProfiles(ctx, func(raw json.RawMessage) error {
		return r.scanJSON(ctx, raw, "channel_profile_reference", "")
	})
	if !complete {
		r.complete = false
	}
	if err != nil || !r.complete {
		return r, err
	}
	complete, err = m.Library.Store.VisitCoverReferences(ctx, func(raw json.RawMessage) error {
		return r.scanJSON(ctx, raw, "cover_reference", "")
	})
	if !complete {
		r.complete = false
	}
	if err != nil || !r.complete {
		return r, err
	}
	// Recovery stages are additional durable references. Ignore a producer's
	// own job ID only when its exact sealed stage agrees with the successful
	// result and source catalog; preserve all non-self references. A malformed
	// record anywhere prevents the preview from promising a cleanup candidate.
	producers := make(map[string]proxyCatalogRecord, len(c.records))
	for _, record := range c.records {
		if record.item.Asset != nil {
			producers[record.item.Job.ID] = record
		}
	}
	complete, err = m.Library.Store.VisitProxyStageSettings(ctx, func(owner string, raw json.RawMessage) error {
		id := strings.TrimPrefix(owner, jobs.ProxyStagePrefix)
		ignore := ""
		if record, ok := producers[id]; ok {
			_, proof, valid := validProxyProducer(record)
			if valid {
				source, e := m.Library.Store.Asset(ctx, proof.SourceAssetID)
				if e != nil {
					r.complete = false
				} else {
					own, e := jobs.ValidateProxyStageGCSetting(owner, string(raw), record.item.Job, *record.item.Asset, source)
					if e != nil || !own {
						r.complete = false
					} else {
						ignore = id
					}
				}
			}
		}
		return r.scanJSON(ctx, raw, "proxy_stage_reference", ignore)
	})
	if !complete {
		r.complete = false
	}
	return r, err
}

// StoragePreview is a bounded, read-only cache report. It never unlinks a
// file, changes a job, or promises that a future delete would be safe. Project
// changes may occur after the snapshot; any future mutator must revalidate.
func (m ProxyJobs) StoragePreview(ctx context.Context) (ProxyStoragePreview, error) {
	out := ProxyStoragePreview{QuotaBytes: m.proxyQuota(), ReadOnly: true, Entries: []ProxyStorageEntry{}}
	if ctx == nil || m.Library == nil {
		return out, jobs.ErrInvalid
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	release, err := m.Library.Acquire(ctx)
	if err != nil {
		return out, err
	}
	defer release()
	c, err := m.scanProxyCatalog(ctx)
	if err != nil {
		return out, err
	}
	out.AccountedBytes = c.accounted
	out.RegisteredBytes = c.registered
	out.UnregisteredBytes = c.unregistered
	out.AccountingComplete = c.complete
	out.UnknownWorkspaces = c.unknownWorkspaces
	out.ScannedProxyJobs = len(c.records)
	if c.complete {
		out.AvailableBytes = max(int64(0), out.QuotaBytes-c.accounted)
	}
	refs, err := m.proxyReferenceScan(ctx, c)
	if err != nil {
		return out, err
	}
	out.ReferencesComplete = refs.complete
	remaining := proxyPreviewHashBudget
	for _, record := range c.records {
		if err = ctx.Err(); err != nil {
			return out, err
		}
		// Reuse aliases and empty never-started jobs have no owned bytes.
		if record.item.Asset == nil && record.bytes == 0 && !record.uncertain {
			continue
		}
		entry := ProxyStorageEntry{JobID: record.item.Job.ID, Bytes: record.bytes, Status: "protected", Reasons: []string{}}
		if record.item.Asset != nil {
			entry.AssetID = record.item.Asset.ID
		}
		_, proof, valid := validProxyProducer(record)
		if !valid {
			entry.Reasons = append(entry.Reasons, "unverified_or_ambiguous_producer")
		} else {
			entry.SourceAssetID = proof.SourceAssetID
			entry.SourceSHA256 = proof.SourceSHA256
			entry.Height = proof.Height
			entry.StartMS = proof.StartMS
			entry.EndMS = proof.EndMS
			// Verify source catalog identity. The original source is never a
			// deletion target; missing/changed provenance is review evidence.
			source, e := m.Library.Store.Asset(ctx, proof.SourceAssetID)
			if e != nil || source.SHA256 != proof.SourceSHA256 || source.Bytes != proof.Quality.Input.SizeBytes {
				entry.Reasons = append(entry.Reasons, "source_identity_unverified")
			}
		}
		for _, reason := range []string{"job_reference", "job_result_reference", "job_dependency", "project_reference", "workflow_reference", "channel_profile_reference", "cover_reference", "proxy_stage_reference"} {
			if refs.ids[entry.JobID][reason] {
				entry.Reasons = append(entry.Reasons, reason)
			}
		}
		if !c.complete {
			entry.Reasons = append(entry.Reasons, "accounting_incomplete")
		}
		if !refs.complete {
			entry.Reasons = append(entry.Reasons, "reference_scan_incomplete")
		}
		if len(entry.Reasons) == 0 {
			if proof.Asset.Bytes > remaining {
				entry.Reasons = append(entry.Reasons, "verification_deferred")
			} else {
				remaining -= proof.Asset.Bytes
				verifyCtx, verifyCancel := context.WithTimeout(ctx, 2*time.Second)
				e := m.verifyExactProxyAsset(verifyCtx, proof.Asset)
				verifyCancel()
				if e != nil {
					entry.Reasons = append(entry.Reasons, "file_integrity_unverified")
				}
			}
		}
		if len(entry.Reasons) == 0 {
			entry.Status = "candidate"
			out.CandidateCount++
			if !addProxyBytes(&out.CandidateBytes, entry.Bytes) {
				return out, jobs.ErrConflict
			}
		} else {
			out.ProtectedCount++
		}
		if len(out.Entries) < proxyPreviewEntries {
			out.Entries = append(out.Entries, entry)
		} else {
			out.EntriesTruncated = true
		}
	}
	return out, nil
}
