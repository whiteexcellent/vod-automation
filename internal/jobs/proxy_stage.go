package jobs

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/media"
)

// ProxyStagePrefix identifies internal recovery evidence. It must be preserved
// by backup/restore, and never be writable through user settings.
const ProxyStagePrefix = "proxy_stage_v1:"
const proxyStageReceiptLimit = 256 << 10

// ProxyStagePin binds a derivative to the exact original asset and immutable job
// request. The filename is a catalog identity, never a user-supplied path.
type ProxyStagePin struct {
	Version         int    `json:"version"`
	JobID           string `json:"job_id"`
	PayloadSHA256   string `json:"payload_sha256"`
	SourceID        string `json:"source_id"`
	SourceSHA256    string `json:"source_sha256"`
	SourceBytes     int64  `json:"source_bytes"`
	SourceFilename  string `json:"source_filename"`
	SourceName      string `json:"source_name"`
	SourceCreatedMS int64  `json:"source_created_ms"`
	ProfileVersion  string `json:"profile_version"`
}

type proxyStageRecord struct {
	Version     int             `json:"version"`
	Phase       string          `json:"phase"`
	Attempt     int             `json:"attempt"`
	LeaseSHA256 string          `json:"lease_sha256,omitempty"`
	Pin         json.RawMessage `json:"pin"`
	Receipt     json.RawMessage `json:"receipt,omitempty"`
}

type proxyStageQuery interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func proxyStageDigest(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func proxyStageObject(raw json.RawMessage, limit int) (json.RawMessage, error) {
	if !renderJSONUnique(raw, limit) {
		return nil, ErrInvalid
	}
	c, err := canonicalObject(raw)
	return json.RawMessage(c), err
}

func proxyStagePin(raw json.RawMessage) (ProxyStagePin, error) {
	var p ProxyStagePin
	if !renderJSONUnique(raw, 4096) {
		return p, ErrInvalid
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if dec.Decode(&p) != nil || p.Version != 1 || !validRenderHex(p.JobID, 16) ||
		!validRenderHex(p.PayloadSHA256, 32) || !validRenderHex(p.SourceID, 16) ||
		p.SourceID == p.JobID || !validRenderHex(p.SourceSHA256, 32) || p.SourceBytes <= 0 ||
		p.SourceFilename == "" || p.SourceName == "" || p.SourceCreatedMS <= 0 ||
		p.ProfileVersion != "h264-aac-v1" {
		return p, ErrInvalid
	}
	return p, nil
}

type proxyReceiptMeta struct {
	ProfileHeight int    `json:"profileHeight"`
	StartMS       int64  `json:"startMS"`
	EndMS         int64  `json:"endMS"`
	OutputSHA256  string `json:"outputSha256"`
	Input         struct {
		Path string `json:"path"`
		Size int64  `json:"sizeBytes"`
	} `json:"input"`
	Output struct {
		Path string `json:"path"`
		Size int64  `json:"sizeBytes"`
	} `json:"output"`
}

func proxyReceipt(raw json.RawMessage) (proxyReceiptMeta, error) {
	var r proxyReceiptMeta
	if !renderJSONUnique(raw, proxyStageReceiptLimit) || json.Unmarshal(raw, &r) != nil ||
		(r.ProfileHeight != 360 && r.ProfileHeight != 540) ||
		r.StartMS < 0 || r.EndMS > media.MaxProxyOffset.Milliseconds() || r.EndMS <= r.StartMS ||
		r.EndMS-r.StartMS < 100 || r.EndMS-r.StartMS > media.MaxProxyDuration.Milliseconds() ||
		!validRenderHex(r.OutputSHA256, 32) || r.Input.Size <= 0 || r.Output.Size <= 0 ||
		r.Output.Size >= 256<<20 || r.Input.Path != "" || r.Output.Path != "" {
		return r, ErrInvalid
	}
	// Decode the entire report schema, not merely its identity fields. This
	// also lets GC reject malformed settings unrelated to the target asset.
	var q media.ProxyReport
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if d.Decode(&q) != nil || !q.Reencoded || q.CadenceMode != "passthrough" || q.Threads < 1 || q.Threads > 4 ||
		q.ExpectedDurationSeconds <= 0 || math.Abs(q.ExpectedDurationSeconds-float64(r.EndMS-r.StartMS)/1000) > .001 ||
		q.Input.DurationSeconds <= 0 || q.Output.DurationSeconds <= 0 {
		return r, ErrInvalid
	}
	in, inOK := q.Input.Video()
	out, outOK := q.Output.Video()
	tolerance := .12
	if fps := in.FPS(); fps > 0 {
		tolerance = max(tolerance, min(.25, 2/fps))
	}
	if !inOK || !outOK || out.Codec != "h264" || out.PixelFormat != "yuv420p" ||
		out.Width < 2 || out.Height < 2 || out.Width%2 != 0 || out.Height%2 != 0 ||
		math.Abs(q.Output.DurationSeconds-q.ExpectedDurationSeconds) > tolerance {
		return r, ErrInvalid
	}
	if _, hasAudio := q.Input.Audio(); hasAudio {
		if a, ok := q.Output.Audio(); !ok || a.Codec != "aac" {
			return r, ErrInvalid
		}
	}
	return r, nil
}

func loadProxyStage(ctx context.Context, db proxyStageQuery, id string) (proxyStageRecord, error) {
	var rec proxyStageRecord
	var raw string
	err := db.QueryRowContext(ctx, "SELECT value FROM settings WHERE key=?", ProxyStagePrefix+id).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return rec, ErrNotFound
	}
	if err != nil {
		return rec, err
	}
	return decodeProxyStage(raw, id)
}

func decodeProxyStage(raw, id string) (proxyStageRecord, error) {
	var rec proxyStageRecord
	if !validRenderHex(id, 16) || !renderJSONUnique([]byte(raw), proxyStageReceiptLimit+8192) {
		return rec, ErrConflict
	}
	d := json.NewDecoder(bytes.NewBufferString(raw))
	d.DisallowUnknownFields()
	if d.Decode(&rec) != nil || rec.Version != 1 || rec.Attempt < 1 {
		return rec, ErrConflict
	}
	p, err := proxyStagePin(rec.Pin)
	if err != nil || p.JobID != id {
		return rec, ErrConflict
	}
	switch rec.Phase {
	case "authorized":
		if rec.LeaseSHA256 != "" || len(rec.Receipt) != 0 {
			return rec, ErrConflict
		}
	case "prepared", "encoding", "sealed":
		if !validRenderHex(rec.LeaseSHA256, 32) || (rec.Phase == "sealed") != (len(rec.Receipt) != 0) {
			return rec, ErrConflict
		}
		if rec.Phase == "sealed" {
			r, e := proxyReceipt(rec.Receipt)
			if e != nil || r.Input.Size != p.SourceBytes {
				return rec, ErrConflict
			}
		}
	default:
		return rec, ErrConflict
	}
	return rec, nil
}

// ValidateProxyStageGCSetting is called for every recovery setting in an
// offline GC reference scan. Only the target producer's own exact sealed
// receipt is exempt from the ordinary self-reference check. Every other
// record must remain visible to the generic JSON reference visitor.
func ValidateProxyStageGCSetting(owner, value string, producer Job, asset, source Asset) (bool, error) {
	if !strings.HasPrefix(owner, ProxyStagePrefix) {
		return false, ErrInvalid
	}
	id := strings.TrimPrefix(owner, ProxyStagePrefix)
	rec, err := decodeProxyStage(value, id)
	if err != nil {
		return false, ErrConflict
	}
	p, err := proxyStagePin(rec.Pin)
	if err != nil {
		return false, ErrConflict
	}
	if id != asset.ID {
		if p.SourceID == asset.ID {
			return false, fmt.Errorf("%w: proxy recovery source reference", ErrConflict)
		}
		return false, nil
	}
	// The Core independently verified the candidate and its source bytes;
	// match that exact snapshot and the immutable quality result.
	if producer.ID != id || producer.Kind != "media_proxy" || producer.State != Succeeded ||
		producer.Progress != 100 || producer.CancelRequested || producer.LeaseToken != "" ||
		rec.Phase != "sealed" || rec.Attempt != producer.Attempts || p.PayloadSHA256 != proxyStageDigest(producer.Payload) ||
		p.SourceID != source.ID || p.SourceSHA256 != source.SHA256 || p.SourceBytes != source.Bytes ||
		p.SourceFilename != source.Filename || p.SourceName != source.Name || p.SourceCreatedMS != source.CreatedAt.UnixMilli() ||
		asset.Filename != id+".mp4" || !validRenderHex(asset.SHA256, 32) || asset.Bytes <= 0 {
		return false, ErrConflict
	}
	r, err := proxyReceipt(rec.Receipt)
	if err != nil || !checkProxyReceiptPayload(producer, p, r) || r.OutputSHA256 != asset.SHA256 || r.Output.Size != asset.Bytes {
		return false, ErrConflict
	}
	var fields map[string]json.RawMessage
	var proof struct {
		Asset            Asset  `json:"asset"`
		SourceID         string `json:"source_asset_id"`
		SourceSHA        string `json:"source_sha256"`
		Profile          string `json:"profile_version"`
		Height           int    `json:"height"`
		StartMS          int64  `json:"start_ms"`
		EndMS            int64  `json:"end_ms"`
		RequestedStartMS int64  `json:"requested_start_ms"`
		RequestedEndMS   int64  `json:"requested_end_ms"`
		Reused           bool   `json:"reused"`
		ReusedFromJobID  string `json:"reused_from_job_id"`
	}
	var req struct {
		AssetID string `json:"asset_id"`
		StartMS int64  `json:"start_ms"`
		EndMS   int64  `json:"end_ms"`
	}
	if !renderJSONUnique(producer.Payload, 4096) || !renderJSONUnique(producer.Result, 1<<20) ||
		json.Unmarshal(producer.Payload, &req) != nil || json.Unmarshal(producer.Result, &fields) != nil ||
		json.Unmarshal(producer.Result, &proof) != nil || req.AssetID != source.ID ||
		proof.SourceID != source.ID || proof.SourceSHA != source.SHA256 || proof.Profile != p.ProfileVersion ||
		proof.Height != r.ProfileHeight || proof.StartMS != r.StartMS || proof.EndMS != r.EndMS ||
		proof.RequestedStartMS != req.StartMS || proof.RequestedEndMS != req.EndMS || proof.Reused || proof.ReusedFromJobID != "" ||
		proof.Asset.ID != asset.ID || proof.Asset.Name != asset.Name || proof.Asset.SHA256 != asset.SHA256 ||
		proof.Asset.Bytes != asset.Bytes || !proof.Asset.CreatedAt.Equal(asset.CreatedAt) {
		return false, ErrConflict
	}
	quality, err := proxyStageObject(fields["quality"], proxyStageReceiptLimit)
	sealed, sealErr := proxyStageObject(rec.Receipt, proxyStageReceiptLimit)
	if err != nil || sealErr != nil || !bytes.Equal(quality, sealed) {
		return false, ErrConflict
	}
	return true, nil
}

func saveProxyStage(ctx context.Context, tx *sql.Tx, id string, rec proxyStageRecord) error {
	raw, err := json.Marshal(rec)
	if err != nil || len(raw) > proxyStageReceiptLimit+8192 {
		return ErrInvalid
	}
	_, err = tx.ExecContext(ctx, "INSERT INTO settings(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value", ProxyStagePrefix+id, string(raw))
	return err
}

func checkProxyStagePin(ctx context.Context, tx *sql.Tx, j Job, raw json.RawMessage) (ProxyStagePin, error) {
	p, err := proxyStagePin(raw)
	if err != nil {
		return p, err
	}
	if j.Kind != "media_proxy" || p.JobID != j.ID || p.PayloadSHA256 != proxyStageDigest(j.Payload) || j.DependencyStatus != DependenciesReady || len(j.Result) != 0 {
		return p, ErrConflict
	}
	var req struct {
		AssetID string `json:"asset_id"`
		SHA     string `json:"source_sha256"`
		Bytes   int64  `json:"source_bytes"`
		Profile string `json:"profile_version"`
	}
	if !renderJSONUnique(j.Payload, 4096) || json.Unmarshal(j.Payload, &req) != nil || req.AssetID != p.SourceID ||
		(req.SHA != "" || req.Bytes != 0 || req.Profile != "") &&
			(req.SHA != p.SourceSHA256 || req.Bytes != p.SourceBytes || req.Profile != p.ProfileVersion) {
		return p, ErrConflict
	}
	a, err := publicationSourceTx(ctx, tx, p.SourceID)
	if err != nil {
		return p, err
	}
	if a.SHA256 != p.SourceSHA256 || a.Bytes != p.SourceBytes || a.Filename != p.SourceFilename ||
		a.Name != p.SourceName || a.CreatedAt.UnixMilli() != p.SourceCreatedMS {
		return p, ErrConflict
	}
	return p, nil
}

// checkProxyPublicationSourceTx is the source-only fence for ordinary proxy
// asset registration and terminal success (including cache reuse). The caller
// must already hold the live-job write fence. Modern stages retain the exact
// source identity; a legacy stage-less request still needs a current eligible
// catalog source and must satisfy any immutable range pin in its payload.
func checkProxyPublicationSourceTx(ctx context.Context, tx *sql.Tx, j Job) error {
	if j.Kind != "media_proxy" || j.CancelRequested || j.DependencyStatus != DependenciesReady || len(j.Result) != 0 {
		return ErrConflict
	}
	rec, err := loadProxyStage(ctx, tx, j.ID)
	if err == nil {
		if rec.Attempt != j.Attempts || rec.LeaseSHA256 != proxyStageDigest([]byte(j.LeaseToken)) ||
			(rec.Phase != "prepared" && rec.Phase != "sealed") {
			return ErrConflict
		}
		_, err = checkProxyStagePin(ctx, tx, j, rec.Pin)
		return err
	}
	if !errors.Is(err, ErrNotFound) {
		return err
	}
	var req struct {
		AssetID string `json:"asset_id"`
		SHA     string `json:"source_sha256"`
		Bytes   int64  `json:"source_bytes"`
		Profile string `json:"profile_version"`
		Range   string `json:"range_version"`
	}
	if !renderJSONUnique(j.Payload, 4096) || json.Unmarshal(j.Payload, &req) != nil ||
		!validRenderHex(req.AssetID, 16) || req.AssetID == j.ID {
		return ErrConflict
	}
	a, err := publicationSourceTx(ctx, tx, req.AssetID)
	if err != nil {
		return err
	}
	if req.SHA != "" || req.Bytes != 0 || req.Profile != "" || req.Range != "" {
		if req.SHA != a.SHA256 || req.Bytes != a.Bytes || req.Profile != "h264-aac-v1" || req.Range != "grid-60s-v1" {
			return ErrConflict
		}
	}
	return nil
}

func checkProxyReceiptPayload(j Job, p ProxyStagePin, r proxyReceiptMeta) bool {
	var req struct {
		Height  int   `json:"height"`
		StartMS int64 `json:"start_ms"`
		EndMS   int64 `json:"end_ms"`
	}
	return json.Unmarshal(j.Payload, &req) == nil && req.Height == r.ProfileHeight &&
		req.StartMS == r.StartMS && (req.EndMS == 0 || req.EndMS == r.EndMS) && r.Input.Size == p.SourceBytes
}

// ProxyStage returns a copy of the durable exact pin and, when present, the
// verified receipt. An invalid record is uncertainty, never a missing stage.
func (s *Store) ProxyStage(ctx context.Context, id string) (pin, receipt json.RawMessage, err error) {
	if !validRenderHex(id, 16) {
		return nil, nil, ErrInvalid
	}
	rec, err := loadProxyStage(ctx, s.db, id)
	return rec.Pin, rec.Receipt, err
}

// VisitProxyStageSettings is the bounded, read-only reference scan for the
// advisory storage preview. Close each page's cursor before invoking callers:
// the Store has a single SQLite connection and the visitor may read the source
// catalog to validate a successful producer's own receipt.
func (s *Store) VisitProxyStageSettings(ctx context.Context, visit func(owner string, raw json.RawMessage) error) (bool, error) {
	if visit == nil {
		return false, ErrInvalid
	}
	type entry struct{ owner, raw string }
	cursor := ""
	count, total := 0, 0
	const page = 32
	const limit = proxyStageReceiptLimit + 8192
	for {
		rows, err := s.db.QueryContext(ctx, `SELECT length(CAST(key AS BLOB)),
			CASE WHEN length(CAST(key AS BLOB))<=? THEN key ELSE '' END,length(CAST(value AS BLOB)),
			CASE WHEN length(CAST(value AS BLOB))<=? THEN value ELSE '' END
			FROM settings WHERE key GLOB ? AND key>? ORDER BY key LIMIT ?`, len(ProxyStagePrefix)+32, limit, ProxyStagePrefix+"*", cursor, page)
		if err != nil {
			return false, err
		}
		batch := make([]entry, 0, page)
		for rows.Next() {
			var item entry
			var ownerSize, size int
			if err = rows.Scan(&ownerSize, &item.owner, &size, &item.raw); err != nil {
				rows.Close()
				return false, err
			}
			count++
			if count > gcMaxRows || size <= 0 || size > limit || ownerSize != len(ProxyStagePrefix)+32 || len(item.owner) != ownerSize ||
				size+len(item.owner) > gcMaxBytes-total {
				rows.Close()
				return false, nil
			}
			total += size + len(item.owner)
			id := strings.TrimPrefix(item.owner, ProxyStagePrefix)
			if _, err = decodeProxyStage(item.raw, id); err != nil {
				rows.Close()
				return false, nil
			}
			batch = append(batch, item)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return false, err
		}
		for _, item := range batch {
			if err = ctx.Err(); err != nil {
				return false, err
			}
			if err = visit(item.owner, json.RawMessage(item.raw)); err != nil {
				return false, err
			}
		}
		if len(batch) < page {
			return true, nil
		}
		cursor = batch[len(batch)-1].owner
	}
}

// PrepareProxyStage pins even pre-encoder space waits. A later claim can only
// enter with an explicit durable authorization made by ResumeProxyFresh.
func (s *Store) PrepareProxyStage(ctx context.Context, id, token string, pin json.RawMessage) error {
	return s.transitionProxyStage(ctx, id, token, pin, nil, "prepared")
}

// BeginProxyStage consumes the prepared stage before launching FFmpeg.
func (s *Store) BeginProxyStage(ctx context.Context, id, token string, pin json.RawMessage) error {
	return s.transitionProxyStage(ctx, id, token, pin, nil, "encoding")
}

// SealProxyStage records only the complete, verified, published output report
// under the exact live encoder lease. It cannot be replaced or promoted by a
// later lease, even if the output filename matches.
func (s *Store) SealProxyStage(ctx context.Context, id, token string, pin, receipt json.RawMessage) error {
	return s.transitionProxyStage(ctx, id, token, pin, receipt, "sealed")
}

func (s *Store) transitionProxyStage(ctx context.Context, id, token string, pin, receipt json.RawMessage, phase string) error {
	if !validRenderHex(id, 16) || !validRenderHex(token, 16) {
		return ErrInvalid
	}
	pin, err := proxyStageObject(pin, 4096)
	if err != nil {
		return err
	}
	if phase == "sealed" {
		receipt, err = proxyStageObject(receipt, proxyStageReceiptLimit)
		if err != nil {
			return err
		}
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	j, err := lockRunning(ctx, tx, id, token)
	if err != nil {
		return err
	}
	if j.CancelRequested {
		return ErrCancelRequested
	}
	p, err := checkProxyStagePin(ctx, tx, j, pin)
	if err != nil {
		return err
	}
	if exists, e := registeredDownload(ctx, tx, id); e != nil {
		return e
	} else if exists {
		return ErrConflict
	}
	rec, loadErr := loadProxyStage(ctx, tx, id)
	leaseSHA := proxyStageDigest([]byte(token))
	switch phase {
	case "prepared":
		switch {
		case errors.Is(loadErr, ErrNotFound) && j.Attempts == 1:
		case loadErr == nil && rec.Phase == "authorized" && rec.Attempt == j.Attempts && bytes.Equal(rec.Pin, pin):
		default:
			if loadErr != nil && !errors.Is(loadErr, ErrNotFound) {
				return loadErr
			}
			return ErrConflict
		}
	case "encoding", "sealed":
		if loadErr != nil {
			return loadErr
		}
		want := "prepared"
		if phase == "sealed" {
			want = "encoding"
		}
		if rec.Phase != want || rec.Attempt != j.Attempts || rec.LeaseSHA256 != leaseSHA || !bytes.Equal(rec.Pin, pin) {
			return ErrConflict
		}
		if phase == "sealed" {
			r, e := proxyReceipt(receipt)
			if e != nil || !checkProxyReceiptPayload(j, p, r) {
				return ErrConflict
			}
		}
	default:
		return ErrInvalid
	}
	// Check the database clock again immediately before the stage write.
	if _, err = lockRunning(ctx, tx, id, token); err != nil {
		return err
	}
	if err = saveProxyStage(ctx, tx, id, proxyStageRecord{Version: 1, Phase: phase, Attempt: j.Attempts, LeaseSHA256: leaseSHA, Pin: pin, Receipt: receipt}); err != nil {
		return err
	}
	return tx.Commit()
}

func proxyReviewSnapshot(ctx context.Context, tx *sql.Tx, snapshot Job) (Job, error) {
	if snapshot.Kind != "media_proxy" || (snapshot.State != NeedsReview && snapshot.State != WaitingSpace) ||
		snapshot.CancelRequested || snapshot.LeaseToken != "" || snapshot.Attempts < 1 || len(snapshot.Result) != 0 {
		return Job{}, ErrConflict
	}
	if err := fenceStoreWrite(ctx, tx); err != nil {
		return Job{}, err
	}
	j, err := scanJob(tx.QueryRowContext(ctx, "SELECT "+columns+" FROM jobs WHERE id=?", snapshot.ID))
	if err != nil {
		return Job{}, err
	}
	if j.Kind != snapshot.Kind || j.State != snapshot.State || j.Attempts != snapshot.Attempts ||
		j.Progress != snapshot.Progress || j.Error != snapshot.Error || !j.CreatedAt.Equal(snapshot.CreatedAt) ||
		!j.UpdatedAt.Equal(snapshot.UpdatedAt) || !bytes.Equal(j.Payload, snapshot.Payload) || len(j.Result) != 0 ||
		j.CancelRequested || j.LeaseToken != "" || j.DependencyStatus != DependenciesReady ||
		j.ChannelID != snapshot.ChannelID || !sameDependencies(j.DependsOn, snapshot.DependsOn) ||
		j.Priority != snapshot.Priority || !sameEffectTime(j.NotBefore, snapshot.NotBefore) ||
		!sameEffectTime(j.RetryNotBefore, snapshot.RetryNotBefore) {
		return Job{}, ErrConflict
	}
	return j, nil
}

// ResumeProxyFresh is an explicit same-job authorization for a pre-encoder
// space wait. Core must have checked the absence of any final/workspace/asset
// and verified the exact source under its media lock. An encoding or sealed
// stage is never eligible, even when the workspace has disappeared.
func (s *Store) ResumeProxyFresh(ctx context.Context, snapshot Job, pin json.RawMessage) (Job, error) {
	if snapshot.State != WaitingSpace || snapshot.Attempts >= 8 {
		return Job{}, ErrConflict
	}
	pin, err := proxyStageObject(pin, 4096)
	if err != nil {
		return Job{}, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Job{}, err
	}
	defer tx.Rollback()
	j, err := proxyReviewSnapshot(ctx, tx, snapshot)
	if err != nil {
		return Job{}, err
	}
	if _, err = checkProxyStagePin(ctx, tx, j, pin); err != nil {
		return Job{}, err
	}
	if exists, e := registeredDownload(ctx, tx, j.ID); e != nil {
		return Job{}, e
	} else if exists {
		return Job{}, ErrConflict
	}
	rec, err := loadProxyStage(ctx, tx, j.ID)
	// The only stage-less authorization is a legacy first pre-encoder wait.
	if !(errors.Is(err, ErrNotFound) && j.Attempts == 1) &&
		!(err == nil && rec.Phase == "prepared" && rec.Attempt == j.Attempts && bytes.Equal(rec.Pin, pin)) {
		return Job{}, ErrConflict
	}
	if err = saveProxyStage(ctx, tx, j.ID, proxyStageRecord{Version: 1, Phase: "authorized", Attempt: j.Attempts + 1, Pin: pin}); err != nil {
		return Job{}, err
	}
	out, err := scanJob(tx.QueryRowContext(ctx, `UPDATE jobs SET state='queued',progress=0,error='',updated_ms=MAX(updated_ms+1,CAST(unixepoch('subsec')*1000 AS INTEGER))
		WHERE id=? AND state='waiting_space' AND cancel_requested=0 AND lease_token='' AND lease_until_ms=0 AND result IS NULL
		AND NOT `+dependencyUnreadySQL+` AND NOT EXISTS(SELECT 1 FROM workflows WHERE canceled=1 AND (download_job_id=jobs.id OR upload_job_id=jobs.id))
		RETURNING `+columns, j.ID))
	if errors.Is(err, ErrNotFound) {
		return Job{}, ErrConflict
	}
	if err != nil {
		return Job{}, err
	}
	if err = tx.Commit(); err != nil {
		return Job{}, err
	}
	return out, nil
}

// ReconcileProxyStage atomically adopts the exact previously sealed local
// output (or its already registered immutable row) and marks the same job
// successful. No renderer, network operation, or new job is authorized.
func (s *Store) ReconcileProxyStage(ctx context.Context, snapshot Job, pin, receipt json.RawMessage, a Asset, result json.RawMessage) (Job, error) {
	pin, err := proxyStageObject(pin, 4096)
	if err != nil {
		return Job{}, err
	}
	receipt, err = proxyStageObject(receipt, proxyStageReceiptLimit)
	if err != nil {
		return Job{}, err
	}
	if !validRenderHex(snapshot.ID, 16) || !renderJSONUnique(result, 1<<20) {
		return Job{}, ErrInvalid
	}
	var fields map[string]json.RawMessage
	var proof struct {
		Asset            Asset  `json:"asset"`
		SourceAssetID    string `json:"source_asset_id"`
		SourceSHA256     string `json:"source_sha256"`
		ProfileVersion   string `json:"profile_version"`
		Height           int    `json:"height"`
		StartMS          int64  `json:"start_ms"`
		EndMS            int64  `json:"end_ms"`
		RequestedStartMS int64  `json:"requested_start_ms"`
		RequestedEndMS   int64  `json:"requested_end_ms"`
		Reused           bool   `json:"reused"`
		ReusedFromJobID  string `json:"reused_from_job_id"`
	}
	if json.Unmarshal(result, &fields) != nil || json.Unmarshal(result, &proof) != nil {
		return Job{}, ErrInvalid
	}
	quality, err := proxyStageObject(fields["quality"], proxyStageReceiptLimit)
	if err != nil || !bytes.Equal(quality, receipt) {
		return Job{}, fmt.Errorf("%w: result does not match sealed report", ErrConflict)
	}
	r, err := proxyReceipt(receipt)
	if err != nil || a.ID != snapshot.ID || a.Filename != snapshot.ID+".mp4" || a.Name != "Preview "+snapshot.ID[:8]+".mp4" ||
		a.Bytes != r.Output.Size || a.SHA256 != r.OutputSHA256 || proof.Asset.ID != a.ID ||
		proof.Asset.Name != a.Name || proof.Asset.Bytes != a.Bytes || proof.Asset.SHA256 != a.SHA256 ||
		!proof.Asset.CreatedAt.Equal(a.CreatedAt) {
		return Job{}, fmt.Errorf("%w: output identity differs from sealed report", ErrConflict)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Job{}, err
	}
	defer tx.Rollback()
	j, err := proxyReviewSnapshot(ctx, tx, snapshot)
	if err != nil {
		return Job{}, fmt.Errorf("proxy recovery snapshot: %w", err)
	}
	p, err := checkProxyStagePin(ctx, tx, j, pin)
	if err != nil {
		return Job{}, fmt.Errorf("proxy recovery source pin: %w", err)
	}
	var req struct {
		StartMS int64 `json:"start_ms"`
		EndMS   int64 `json:"end_ms"`
	}
	if json.Unmarshal(j.Payload, &req) != nil || !checkProxyReceiptPayload(j, p, r) ||
		proof.SourceAssetID != p.SourceID || proof.SourceSHA256 != p.SourceSHA256 ||
		proof.ProfileVersion != p.ProfileVersion || proof.Height != r.ProfileHeight || proof.StartMS != r.StartMS ||
		proof.EndMS != r.EndMS || proof.RequestedStartMS != req.StartMS || proof.RequestedEndMS != req.EndMS ||
		proof.Reused || proof.ReusedFromJobID != "" {
		return Job{}, fmt.Errorf("%w: result range or source differs from request", ErrConflict)
	}
	rec, err := loadProxyStage(ctx, tx, j.ID)
	if err != nil || rec.Phase != "sealed" || rec.Attempt != j.Attempts || !bytes.Equal(rec.Pin, pin) || !bytes.Equal(rec.Receipt, receipt) {
		return Job{}, fmt.Errorf("%w: stage or receipt changed", ErrConflict)
	}
	registered, err := scanAsset(tx.QueryRowContext(ctx, "SELECT "+assetCols+" FROM assets WHERE id=?", a.ID))
	if errors.Is(err, ErrNotFound) {
		if !a.CreatedAt.IsZero() {
			return Job{}, fmt.Errorf("%w: inspected registration disappeared", ErrConflict)
		}
		registered, err = scanAsset(tx.QueryRowContext(ctx, "INSERT INTO assets(id,name,filename,bytes,sha256,created_ms) VALUES(?,?,?,?,?,?) RETURNING "+assetCols, a.ID, a.Name, a.Filename, a.Bytes, a.SHA256, time.Now().UnixMilli()))
	} else if err == nil && (a.CreatedAt.IsZero() || !registered.CreatedAt.Equal(a.CreatedAt)) {
		return Job{}, fmt.Errorf("%w: registration changed after inspection", ErrConflict)
	}
	if err != nil {
		return Job{}, err
	}
	if registered.ID != a.ID || registered.Name != a.Name || registered.Filename != a.Filename || registered.Bytes != a.Bytes || registered.SHA256 != a.SHA256 {
		return Job{}, fmt.Errorf("%w: existing asset differs from receipt", ErrConflict)
	}
	fields["asset"], err = json.Marshal(registered)
	if err != nil {
		return Job{}, err
	}
	raw, err := json.Marshal(fields)
	if err != nil || len(raw) > 1<<20 {
		return Job{}, ErrInvalid
	}
	out, err := scanJob(tx.QueryRowContext(ctx, `UPDATE jobs SET state='succeeded',progress=100,result=?,error='',updated_ms=MAX(updated_ms+1,CAST(unixepoch('subsec')*1000 AS INTEGER))
		WHERE id=? AND state=? AND cancel_requested=0 AND lease_token='' AND lease_until_ms=0 AND result IS NULL
		AND NOT `+dependencyUnreadySQL+` AND NOT EXISTS(SELECT 1 FROM workflows WHERE canceled=1 AND (download_job_id=jobs.id OR upload_job_id=jobs.id))
		RETURNING `+columns, string(raw), j.ID, j.State))
	if errors.Is(err, ErrNotFound) {
		return Job{}, fmt.Errorf("%w: reconciliation state changed", ErrConflict)
	}
	if err != nil {
		return Job{}, err
	}
	if err = tx.Commit(); err != nil {
		return Job{}, err
	}
	return out, nil
}
