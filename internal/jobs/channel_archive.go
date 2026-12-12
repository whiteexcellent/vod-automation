package jobs

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"math"
	"path/filepath"
	"strings"
	"time"
)

const (
	ChannelArchiveKind           = "channel_archive"
	ChannelArchiveReceiptVersion = 1
	channelArchiveMaxResultBytes = 1 << 20
)

// ChannelArchivePayload pins a successful, already catalogued source. The
// destination is always derived by Core from ChannelID and the immutable asset
// identity; callers never choose a path.
type ChannelArchivePayload struct {
	ChannelID    string `json:"channel_id"`
	SourceJobID  string `json:"source_job_id"`
	AssetID      string `json:"asset_id"`
	SourceSHA256 string `json:"source_sha256"`
	SourceBytes  int64  `json:"source_bytes"`
	Name         string `json:"name"`
}

// ChannelArchiveReceipt is persisted in the archive job's terminal result.
// The relative path is stable and never exposes an arbitrary local path.
type ChannelArchiveReceipt struct {
	Version     int       `json:"version"`
	ChannelID   string    `json:"channel_id"`
	SourceJobID string    `json:"source_job_id"`
	AssetID     string    `json:"asset_id"`
	SHA256      string    `json:"sha256"`
	Bytes       int64     `json:"bytes"`
	Name        string    `json:"name"`
	Path        string    `json:"path"`
	Status      string    `json:"status"`
	CompletedAt time.Time `json:"completed_at"`
}

type ChannelArchiveResult struct {
	Archive ChannelArchiveReceipt `json:"archive"`
}

type ChannelArchiveSourceProof struct {
	Channel Channel
	Job     Job
	Asset   Asset
}

type channelArchiveQueryer interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func channelArchiveHex(value string, size int) bool {
	if len(value) != size*2 || value != strings.ToLower(value) {
		return false
	}
	decoded, err := hex.DecodeString(value)
	return err == nil && len(decoded) == size
}

func channelArchiveName(name string) bool {
	if name == "" || len(name) > 200 || strings.TrimSpace(name) != name ||
		strings.ContainsAny(name, "\x00\r\n") ||
		filepath.Base(strings.ReplaceAll(name, "\\", "/")) != name {
		return false
	}
	switch strings.ToLower(filepath.Ext(name)) {
	case ".mp4", ".mkv", ".mov", ".webm", ".ts":
		return true
	default:
		return false
	}
}

func ChannelArchiveIdempotencyKey(channelID, sourceJobID string) string {
	return "channel-archive:v1:" + channelID + ":" + sourceJobID
}

func ChannelArchiveRelativePath(p ChannelArchivePayload) (string, error) {
	if !validChannelID(p.ChannelID) || !channelArchiveHex(p.SourceJobID, 16) ||
		!channelArchiveHex(p.AssetID, 16) || !channelArchiveHex(p.SourceSHA256, 32) ||
		p.SourceBytes < 1 || !channelArchiveName(p.Name) {
		return "", ErrInvalid
	}
	filename := p.AssetID + "-" + p.SourceSHA256 + strings.ToLower(filepath.Ext(p.Name))
	return filepath.ToSlash(filepath.Join("channel-archives", p.ChannelID, filename)), nil
}

func validChannelArchiveReceipt(p ChannelArchivePayload, r ChannelArchiveReceipt) bool {
	path, err := ChannelArchiveRelativePath(p)
	return err == nil && r.Version == ChannelArchiveReceiptVersion &&
		r.ChannelID == p.ChannelID && r.SourceJobID == p.SourceJobID &&
		r.AssetID == p.AssetID && r.SHA256 == p.SourceSHA256 && r.Bytes == p.SourceBytes &&
		r.Name == p.Name && r.Path == path && r.Status == "complete" &&
		!r.CompletedAt.IsZero() && r.CompletedAt.Year() >= 2000
}

func ReadChannelArchiveReceipt(raw json.RawMessage, payload ChannelArchivePayload) (ChannelArchiveReceipt, error) {
	var result ChannelArchiveResult
	if len(raw) == 0 || len(raw) > channelArchiveMaxResultBytes || !gcUniqueJSON(raw) {
		return ChannelArchiveReceipt{}, ErrConflict
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&result); err != nil || !validChannelArchiveReceipt(payload, result.Archive) {
		return ChannelArchiveReceipt{}, ErrConflict
	}
	if err := decoder.Decode(new(any)); !errors.Is(err, io.EOF) {
		return ChannelArchiveReceipt{}, ErrConflict
	}
	return result.Archive, nil
}

func ParseChannelArchivePayload(raw json.RawMessage) (ChannelArchivePayload, error) {
	var payload ChannelArchivePayload
	if len(raw) == 0 || len(raw) > 16<<10 || !gcUniqueJSON(raw) {
		return payload, ErrInvalid
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&payload); err != nil {
		return ChannelArchivePayload{}, ErrInvalid
	}
	if _, err := ChannelArchiveRelativePath(payload); err != nil {
		return ChannelArchivePayload{}, err
	}
	return payload, nil
}

type channelArchiveSourceResult struct {
	Asset       Asset           `json:"asset"`
	Source      json.RawMessage `json:"source"`
	Reencoded   *bool           `json:"reencoded"`
	ContentType string          `json:"content_type,omitempty"`
	LocalImport *bool           `json:"local_import,omitempty"`
	HLS         json.RawMessage `json:"hls,omitempty"`
	Reconciled  bool            `json:"reconciled,omitempty"`
}

type channelArchiveMediaEvidence struct {
	Path            string  `json:"path"`
	DurationSeconds float64 `json:"durationSeconds"`
	SizeBytes       int64   `json:"sizeBytes"`
	Streams         []struct {
		Type            string `json:"type"`
		AttachedPicture bool   `json:"attachedPicture"`
	} `json:"streams"`
}

func decodeChannelArchiveObject(raw []byte, target any) error {
	if len(raw) == 0 || len(raw) > channelArchiveMaxResultBytes || !gcUniqueJSON(raw) {
		return ErrConflict
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return ErrConflict
	}
	if err := decoder.Decode(new(any)); !errors.Is(err, io.EOF) {
		return ErrConflict
	}
	return nil
}

func channelArchiveSourceFrom(ctx context.Context, q channelArchiveQueryer, channelID, sourceJobID string) (ChannelArchiveSourceProof, error) {
	var proof ChannelArchiveSourceProof
	if ctx == nil || !validChannelID(channelID) || !channelArchiveHex(sourceJobID, 16) {
		return proof, ErrInvalid
	}
	channel, err := scanChannel(q.QueryRowContext(ctx, channelSelect+" WHERE c.platform='kick' AND c.id=?", channelID))
	if err != nil {
		return proof, err
	}
	job, err := scanJob(q.QueryRowContext(ctx, "SELECT "+columns+" FROM jobs WHERE id=?", sourceJobID))
	if err != nil {
		return proof, err
	}
	if job.ID != sourceJobID || job.ChannelID != channelID || job.State != Succeeded ||
		job.CancelRequested || job.LeaseToken != "" || job.Progress != 100 || job.Attempts < 1 ||
		job.DependencyStatus != DependenciesReady {
		return proof, ErrConflict
	}
	assetResult := channelArchiveSourceResult{}
	if err = decodeChannelArchiveObject(job.Result, &assetResult); err != nil || assetResult.Reencoded == nil || *assetResult.Reencoded ||
		len(assetResult.Source) == 0 {
		return proof, ErrConflict
	}
	var evidence channelArchiveMediaEvidence
	if err = json.Unmarshal(assetResult.Source, &evidence); err != nil ||
		evidence.Path != "" || evidence.SizeBytes < 1 || evidence.DurationSeconds <= 0 ||
		math.IsNaN(evidence.DurationSeconds) || math.IsInf(evidence.DurationSeconds, 0) {
		return proof, ErrConflict
	}
	hasVideo := false
	for _, stream := range evidence.Streams {
		if stream.Type == "video" && !stream.AttachedPicture {
			hasVideo = true
			break
		}
	}
	if !hasVideo {
		return proof, ErrConflict
	}
	var expectedAssetID string
	switch job.Kind {
	case "media_download", "media_hls_download":
		var p struct {
			URL            string `json:"url"`
			Name           string `json:"name"`
			BytesPerSecond int64  `json:"bytes_per_second,omitempty"`
			QualityHeight  int    `json:"quality_height,omitempty"`
		}
		if decodeChannelArchiveObject(job.Payload, &p) != nil || p.Name != assetResult.Asset.Name ||
			p.URL == "" ||
			(assetResult.LocalImport != nil && *assetResult.LocalImport) ||
			(job.Kind == "media_hls_download") != (len(assetResult.HLS) != 0) {
			return proof, ErrConflict
		}
		expectedAssetID = job.ID
	case "media_verify_import":
		var p struct {
			AssetID string `json:"asset_id"`
		}
		if decodeChannelArchiveObject(job.Payload, &p) != nil || !channelArchiveHex(p.AssetID, 16) ||
			assetResult.LocalImport == nil || !*assetResult.LocalImport || assetResult.ContentType != "" || len(assetResult.HLS) != 0 {
			return proof, ErrConflict
		}
		expectedAssetID = p.AssetID
	default:
		return proof, ErrConflict
	}
	asset := assetResult.Asset
	if !channelArchiveHex(asset.ID, 16) || asset.ID != expectedAssetID ||
		!channelArchiveName(asset.Name) || asset.Bytes < 1 || asset.Bytes != evidence.SizeBytes ||
		!channelArchiveHex(asset.SHA256, 32) || asset.CreatedAt.IsZero() {
		return proof, ErrConflict
	}
	registered, err := scanAsset(q.QueryRowContext(ctx, "SELECT "+assetCols+" FROM assets WHERE id=?", asset.ID))
	if err != nil {
		return proof, err
	}
	if registered.ID != asset.ID || registered.Name != asset.Name || registered.Bytes != asset.Bytes ||
		registered.SHA256 != asset.SHA256 || !registered.CreatedAt.Equal(asset.CreatedAt) ||
		registered.Filename != registered.ID+strings.ToLower(filepath.Ext(registered.Name)) {
		return proof, ErrConflict
	}
	proof = ChannelArchiveSourceProof{Channel: channel, Job: job, Asset: registered}
	return proof, nil
}

func (s *Store) ChannelArchiveSource(ctx context.Context, channelID, sourceJobID string) (ChannelArchiveSourceProof, error) {
	if s == nil || s.db == nil {
		return ChannelArchiveSourceProof{}, ErrInvalid
	}
	return channelArchiveSourceFrom(ctx, s.db, channelID, sourceJobID)
}

func channelArchivePayloadMatches(p ChannelArchivePayload, proof ChannelArchiveSourceProof) bool {
	return p.ChannelID == proof.Channel.ID && p.SourceJobID == proof.Job.ID &&
		p.AssetID == proof.Asset.ID && p.SourceSHA256 == proof.Asset.SHA256 &&
		p.SourceBytes == proof.Asset.Bytes && p.Name == proof.Asset.Name
}

func channelArchiveSnapshotEqual(a, b Job) bool {
	return a.ID == b.ID && a.Kind == b.Kind && a.State == b.State && a.Progress == b.Progress &&
		a.Attempts == b.Attempts && a.Error == b.Error && a.CancelRequested == b.CancelRequested &&
		a.LeaseToken == b.LeaseToken && a.Priority == b.Priority && a.FreshUploadRetry == b.FreshUploadRetry &&
		a.DownloadResumeRequired == b.DownloadResumeRequired && a.ChannelID == b.ChannelID &&
		a.DependencyStatus == b.DependencyStatus && a.ChannelPaused == b.ChannelPaused &&
		sameDependencies(a.DependsOn, b.DependsOn) && sameEffectTime(a.NotBefore, b.NotBefore) &&
		sameEffectTime(a.RetryNotBefore, b.RetryNotBefore) &&
		a.CreatedAt.Equal(b.CreatedAt) && a.UpdatedAt.Equal(b.UpdatedAt) &&
		bytes.Equal(a.Payload, b.Payload) && bytes.Equal(a.Result, b.Result)
}

func sameChannelArchiveReceipt(a, b ChannelArchiveReceipt) bool {
	return a.Version == b.Version && a.ChannelID == b.ChannelID && a.SourceJobID == b.SourceJobID &&
		a.AssetID == b.AssetID && a.SHA256 == b.SHA256 && a.Bytes == b.Bytes &&
		a.Name == b.Name && a.Path == b.Path && a.Status == b.Status &&
		a.CompletedAt.Equal(b.CompletedAt)
}

func (s *Store) ResumeChannelArchive(ctx context.Context, snapshot Job) (Job, error) {
	if ctx == nil || snapshot.Kind != ChannelArchiveKind ||
		(snapshot.State != NeedsReview && snapshot.State != WaitingSpace) ||
		snapshot.CancelRequested || snapshot.LeaseToken != "" || snapshot.Attempts < 1 ||
		len(snapshot.Result) != 0 || snapshot.ID == "" {
		return Job{}, ErrConflict
	}
	payload, err := ParseChannelArchivePayload(snapshot.Payload)
	if err != nil || payload.ChannelID != snapshot.ChannelID ||
		len(snapshot.DependsOn) != 1 || snapshot.DependsOn[0] != payload.SourceJobID {
		return Job{}, ErrConflict
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Job{}, err
	}
	defer tx.Rollback()
	if err = fenceStoreWrite(ctx, tx); err != nil {
		return Job{}, err
	}
	current, err := scanJob(tx.QueryRowContext(ctx, "SELECT "+columns+" FROM jobs WHERE id=?", snapshot.ID))
	if err != nil {
		return Job{}, err
	}
	if !channelArchiveSnapshotEqual(current, snapshot) || current.DependencyStatus != DependenciesReady {
		return Job{}, ErrConflict
	}
	proof, err := channelArchiveSourceFrom(ctx, tx, payload.ChannelID, payload.SourceJobID)
	if err != nil || !channelArchivePayloadMatches(payload, proof) {
		return Job{}, ErrConflict
	}
	resumed, err := scanJob(tx.QueryRowContext(ctx, "UPDATE jobs SET state='queued',progress=0,error='',"+
		"cancel_requested=0,updated_ms=MAX(updated_ms+1,CAST(unixepoch('subsec')*1000 AS INTEGER)) "+
		"WHERE id=? AND kind=? AND state=? AND attempts=? AND updated_ms=? AND cancel_requested=0 "+
		"AND lease_token='' AND lease_until_ms=0 AND result IS NULL AND channel_id=? RETURNING "+columns,
		snapshot.ID, ChannelArchiveKind, snapshot.State, snapshot.Attempts, snapshot.UpdatedAt.UnixMilli(), snapshot.ChannelID))
	if errors.Is(err, ErrNotFound) {
		return Job{}, ErrConflict
	}
	if err != nil {
		return Job{}, err
	}
	if err = tx.Commit(); err != nil {
		return Job{}, err
	}
	return resumed, nil
}

func (s *Store) CompleteChannelArchive(ctx context.Context, snapshot Job, receipt ChannelArchiveReceipt) (Job, error) {
	if ctx == nil || snapshot.Kind != ChannelArchiveKind ||
		(snapshot.State != NeedsReview && snapshot.State != WaitingSpace) ||
		snapshot.CancelRequested || snapshot.LeaseToken != "" || snapshot.Attempts < 1 {
		return Job{}, ErrConflict
	}
	payload, err := ParseChannelArchivePayload(snapshot.Payload)
	if err != nil || payload.ChannelID != snapshot.ChannelID || !validChannelArchiveReceipt(payload, receipt) ||
		len(snapshot.DependsOn) != 1 || snapshot.DependsOn[0] != payload.SourceJobID {
		return Job{}, ErrConflict
	}
	if len(snapshot.Result) != 0 {
		old, e := ReadChannelArchiveReceipt(snapshot.Result, payload)
		if e != nil || !sameChannelArchiveReceipt(old, receipt) {
			return Job{}, ErrConflict
		}
	}
	result, err := json.Marshal(ChannelArchiveResult{Archive: receipt})
	if err != nil || len(result) > channelArchiveMaxResultBytes {
		return Job{}, ErrInvalid
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Job{}, err
	}
	defer tx.Rollback()
	if err = fenceStoreWrite(ctx, tx); err != nil {
		return Job{}, err
	}
	current, err := scanJob(tx.QueryRowContext(ctx, "SELECT "+columns+" FROM jobs WHERE id=?", snapshot.ID))
	if err != nil {
		return Job{}, err
	}
	if !channelArchiveSnapshotEqual(current, snapshot) || current.DependencyStatus != DependenciesReady {
		return Job{}, ErrConflict
	}
	proof, err := channelArchiveSourceFrom(ctx, tx, payload.ChannelID, payload.SourceJobID)
	if err != nil || !channelArchivePayloadMatches(payload, proof) {
		return Job{}, ErrConflict
	}
	completed, err := scanJob(tx.QueryRowContext(ctx, "UPDATE jobs SET state='succeeded',progress=100,result=?,error='',"+
		"cancel_requested=0,updated_ms=MAX(updated_ms+1,CAST(unixepoch('subsec')*1000 AS INTEGER)) "+
		"WHERE id=? AND kind=? AND state=? AND attempts=? AND updated_ms=? AND cancel_requested=0 "+
		"AND lease_token='' AND lease_until_ms=0 AND channel_id=? RETURNING "+columns,
		string(result), snapshot.ID, ChannelArchiveKind, snapshot.State, snapshot.Attempts, snapshot.UpdatedAt.UnixMilli(), snapshot.ChannelID))
	if errors.Is(err, ErrNotFound) {
		return Job{}, ErrConflict
	}
	if err != nil {
		return Job{}, err
	}
	if err = tx.Commit(); err != nil {
		return Job{}, err
	}
	return completed, nil
}
