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
	"io"
	"regexp"
	"slices"
	"strings"
	"time"
)

const (
	renderCheckpointPrefix            = "render_checkpoint_v1:"
	RenderCheckpointVersion           = 1
	MaxRenderCheckpointSections       = 4096
	maxRenderCheckpointBytes          = 2 << 20
	maxRenderReportBytes              = 512 << 10
	maxRenderSectionBytes       int64 = 1 << 30
	maxRenderAggregateBytes     int64 = 128 << 30
	maxRenderDurationMS         int64 = 12 * 60 * 60 * 1000
)

var (
	renderSectionName = regexp.MustCompile("^section-[0-9]{4}-[0-9a-f]{32}\\.(mp4|mkv)$")
	renderFinalName   = regexp.MustCompile("^final-[0-9a-f]{32}\\.mp4$")
)

// RenderCheckpoint is an append-only durable record for one immutable
// multitrack_full_export. PlanSHA256 binds the canonical plan/job identity;
// PinsSHA256 binds the canonical source and project revision pin set.
// Checkpoints live in settings so this feature does not require a schema migration.
type RenderCheckpoint struct {
	Version    int    `json:"version"`
	Revision   uint64 `json:"revision"`
	DataID     string `json:"data_id"`
	JobID      string `json:"job_id"`
	PlanSHA256 string `json:"plan_sha256"`
	PinsSHA256 string `json:"pins_sha256"`
	// These fields are present together for chat renders. Omitting them preserves
	// the canonical v1 encoding for existing non-chat checkpoints.
	ChatSnapshotSHA256 string                 `json:"chat_snapshot_sha256,omitempty"`
	RendererProfile    string                 `json:"renderer_profile,omitempty"`
	ChatPlanVersion    int                    `json:"chat_plan_version,omitempty"`
	ChatWindows        []RenderChatWindowPlan `json:"chat_windows,omitempty"`
	StartMS            int64                  `json:"start_ms"`
	EndMS              int64                  `json:"end_ms"`
	SectionCount       int                    `json:"section_count"`
	Sections           []RenderSectionReceipt `json:"sections"`
	Final              *RenderFinalProof      `json:"final,omitempty"`
}

// RenderSectionReceipt identifies one immutable, already-closed section file.
// Filename is a basename under the Core-owned render workspace and embeds a
// short hash of the producing lease, never the lease token itself.
type RenderSectionReceipt struct {
	Index    int    `json:"index"`
	StartMS  int64  `json:"start_ms"`
	EndMS    int64  `json:"end_ms"`
	Bytes    int64  `json:"bytes"`
	SHA256   string `json:"sha256"`
	Filename string `json:"filename"`
	// Semantic v2: exact planned window and produced overlay are committed
	// alongside the section file under the same lease and checkpoint CAS.
	ChatWindowSHA256 string `json:"chat_window_sha256,omitempty"`
	OverlaySHA256    string `json:"overlay_sha256,omitempty"`
	OverlayBytes     int64  `json:"overlay_bytes,omitempty"`
}

const RenderChatSemanticPlanVersion = 2

// RenderChatWindowPlan has no filesystem paths. Its digest identifies the
// exact ASS/placement bytes, time bounds and expected overlay frame count.
type RenderChatWindowPlan struct {
	StartMS         int64  `json:"start_ms"`
	EndMS           int64  `json:"end_ms"`
	ASSBytes        int64  `json:"ass_bytes"`
	ASSSHA256       string `json:"ass_sha256"`
	PlacementBytes  int64  `json:"placement_bytes,omitempty"`
	PlacementSHA256 string `json:"placement_sha256,omitempty"`
	Placements      int64  `json:"placements,omitempty"`
	Frames          int64  `json:"frames,omitempty"`
}

func (p RenderChatWindowPlan) Digest() string {
	raw, _ := json.Marshal(p)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// The semantic plan digest is domain-separated from the legacy plan digest
// and binds every ordered durable window proof into the Core plan identity.
func BindRenderChatWindowPlan(legacyPlanSHA string, windows []RenderChatWindowPlan) (string, error) {
	if !validRenderHex(legacyPlanSHA, 32) || len(windows) < 1 || len(windows) > 2048 {
		return "", ErrConflict
	}
	raw, err := json.Marshal(struct {
		Version int                    `json:"version"`
		Base    string                 `json:"base"`
		Windows []RenderChatWindowPlan `json:"windows"`
	}{RenderChatSemanticPlanVersion, legacyPlanSHA, windows})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

func (c RenderCheckpoint) validateChatWindows() bool {
	if c.ChatPlanVersion == 0 {
		return len(c.ChatWindows) == 0
	}
	if c.ChatPlanVersion != RenderChatSemanticPlanVersion || c.ChatSnapshotSHA256 == "" ||
		len(c.ChatWindows) != c.SectionCount || len(c.ChatWindows) > 2048 {
		return false
	}
	var cursor, total int64
	for _, p := range c.ChatWindows {
		if p.StartMS != cursor || p.EndMS <= p.StartMS || p.EndMS > c.EndMS ||
			p.EndMS-p.StartMS > 600000 || p.StartMS%10 != 0 || p.EndMS%10 != 0 ||
			p.ASSBytes < 1 || p.ASSBytes > 32<<20 || !validRenderHex(p.ASSSHA256, 32) ||
			p.Placements < 0 || p.Placements > 256 {
			return false
		}
		if p.Placements == 0 {
			if p.PlacementBytes != 0 || p.PlacementSHA256 != "" || p.Frames != 0 {
				return false
			}
		} else {
			if p.PlacementBytes < 1 || p.PlacementBytes > 512<<10 || !validRenderHex(p.PlacementSHA256, 32) ||
				p.Frames < 1 || p.Frames > 36000 {
				return false
			}
			duration := p.EndMS - p.StartMS
			if p.Frames*1000%duration != 0 {
				return false
			}
			switch p.Frames * 1000 / duration {
			case 24, 25, 30, 50, 60:
			default:
				return false
			}
		}
		total += p.ASSBytes + p.PlacementBytes
		if total > 256<<20 {
			return false
		}
		cursor = p.EndMS
	}
	return cursor == c.EndMS
}

func (c RenderCheckpoint) matchesChatSection(r RenderSectionReceipt) bool {
	if c.ChatPlanVersion == 0 {
		return r.ChatWindowSHA256 == "" && r.OverlaySHA256 == "" && r.OverlayBytes == 0
	}
	if r.Index < 0 || r.Index >= len(c.ChatWindows) {
		return false
	}
	p := c.ChatWindows[r.Index]
	if r.StartMS != p.StartMS || r.EndMS != p.EndMS || r.ChatWindowSHA256 != p.Digest() {
		return false
	}
	if p.Placements == 0 {
		return r.OverlayBytes == 0 && r.OverlaySHA256 == ""
	}
	return r.OverlayBytes > 0 && r.OverlayBytes <= 32<<20 && validRenderHex(r.OverlaySHA256, 32)
}

// RenderFinalProof is persisted before the final staging file is published.
// Report contains the bounded, path-sanitized renderer report.
type RenderFinalProof struct {
	Filename       string          `json:"filename"`
	OutputFilename string          `json:"output_filename"`
	Bytes          int64           `json:"bytes"`
	SHA256         string          `json:"sha256"`
	ReportSHA256   string          `json:"report_sha256"`
	Report         json.RawMessage `json:"report"`
}

func validRenderHex(value string, size int) bool {
	if len(value) != size*2 || value != strings.ToLower(value) {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}

func renderLeaseFingerprint(token string) (string, error) {
	if !validRenderHex(token, 16) {
		return "", ErrInvalid
	}
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:16]), nil
}

// RenderSectionFilename produces the only accepted section basename for a
// section written under the supplied current lease. Extension is "mp4" or
// "mkv"; an invalid argument returns an empty string.
func RenderSectionFilename(index int, leaseToken, extension string) string {
	extension = strings.TrimPrefix(extension, ".")
	if index < 0 || index >= MaxRenderCheckpointSections || extension != "mp4" && extension != "mkv" {
		return ""
	}
	fingerprint, err := renderLeaseFingerprint(leaseToken)
	if err != nil {
		return ""
	}
	return fmt.Sprintf("section-%04d-%s.%s", index, fingerprint, strings.TrimPrefix(extension, "."))
}

// RenderFinalFilename is the staging basename for a final output under the
// current lease. The published asset remains <jobID>.mp4.
func RenderFinalFilename(leaseToken string) string {
	fingerprint, err := renderLeaseFingerprint(leaseToken)
	if err != nil {
		return ""
	}
	return "final-" + fingerprint + ".mp4"
}

// renderJSONUnique rejects duplicate keys and excessive nesting before typed
// decoding. encoding/json otherwise silently accepts duplicate object keys.
func renderJSONUnique(raw []byte, limit int) bool {
	if len(raw) == 0 || len(raw) > limit {
		return false
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	var walk func(int) bool
	walk = func(depth int) bool {
		if depth > 32 {
			return false
		}
		tok, err := d.Token()
		if err != nil {
			return false
		}
		switch tok {
		case json.Delim('{'):
			seen := make(map[string]bool)
			for d.More() {
				keyToken, e := d.Token()
				key, ok := keyToken.(string)
				if e != nil || !ok {
					return false
				}
				key = strings.ToLower(key)
				if seen[key] {
					return false
				}
				seen[key] = true
				if !walk(depth + 1) {
					return false
				}
			}
			end, e := d.Token()
			return e == nil && end == json.Delim('}')
		case json.Delim('['):
			for d.More() {
				if !walk(depth + 1) {
					return false
				}
			}
			end, e := d.Token()
			return e == nil && end == json.Delim(']')
		default:
			return true
		}
	}
	if !walk(0) {
		return false
	}
	_, err := d.Token()
	return errors.Is(err, io.EOF)
}

func validRenderFinal(jobID string, final *RenderFinalProof) bool {
	if final == nil {
		return true
	}
	if !renderFinalName.MatchString(final.Filename) || final.OutputFilename != jobID+".mp4" ||
		final.Bytes < 1 || final.Bytes > maxRenderAggregateBytes ||
		!validRenderHex(final.SHA256, 32) || !validRenderHex(final.ReportSHA256, 32) ||
		!renderJSONUnique(final.Report, maxRenderReportBytes) || !json.Valid(final.Report) {
		return false
	}
	var report map[string]json.RawMessage
	if json.Unmarshal(final.Report, &report) != nil || report == nil {
		return false
	}
	sum := sha256.Sum256(final.Report)
	return hex.EncodeToString(sum[:]) == final.ReportSHA256
}

func (c RenderCheckpoint) Validate() error {
	if c.Version != RenderCheckpointVersion || c.Revision == 0 ||
		!validRenderHex(c.DataID, 16) || !validRenderHex(c.JobID, 16) ||
		!validRenderHex(c.PlanSHA256, 32) || !validRenderHex(c.PinsSHA256, 32) ||
		c.StartMS != 0 || c.EndMS <= 0 || c.EndMS > maxRenderDurationMS ||
		c.SectionCount < 1 || c.SectionCount > MaxRenderCheckpointSections ||
		len(c.Sections) > c.SectionCount || !validRenderFinal(c.JobID, c.Final) {
		return ErrConflict
	}
	if c.ChatSnapshotSHA256 != "" || c.RendererProfile != "" {
		profile := strings.Split(c.RendererProfile, ":")
		if !validRenderHex(c.ChatSnapshotSHA256, 32) || len(profile) != 2 || !validRenderHex(profile[0], 32) || !validRenderHex(profile[1], 32) {
			return ErrConflict
		}
	}
	if !c.validateChatWindows() {
		return ErrConflict
	}
	var cursor, total int64
	for i, section := range c.Sections {
		if section.Index != i || section.StartMS != cursor || section.EndMS <= section.StartMS ||
			section.EndMS > c.EndMS || section.Bytes < 1 || section.Bytes > maxRenderSectionBytes ||
			!validRenderHex(section.SHA256, 32) || !renderSectionName.MatchString(section.Filename) ||
			!c.matchesChatSection(section) {
			return ErrConflict
		}
		if section.Bytes > maxRenderAggregateBytes-total {
			return ErrConflict
		}
		total += section.Bytes
		cursor = section.EndMS
	}
	if len(c.Sections) == c.SectionCount && cursor != c.EndMS {
		return ErrConflict
	}
	if c.Final != nil && (len(c.Sections) != c.SectionCount || cursor != c.EndMS) {
		return ErrConflict
	}
	return nil
}

func sameRenderCheckpointIdentity(a, b RenderCheckpoint) bool {
	return a.Version == b.Version && a.DataID == b.DataID && a.JobID == b.JobID &&
		a.PlanSHA256 == b.PlanSHA256 && a.PinsSHA256 == b.PinsSHA256 &&
		a.ChatSnapshotSHA256 == b.ChatSnapshotSHA256 && a.RendererProfile == b.RendererProfile &&
		a.ChatPlanVersion == b.ChatPlanVersion && slices.Equal(a.ChatWindows, b.ChatWindows) &&
		a.StartMS == b.StartMS && a.EndMS == b.EndMS && a.SectionCount == b.SectionCount
}

// Legacy checkpoints remain readable, but a chat job without durable snapshot
// provenance cannot publish or resume based on a newly observed archive.
func renderCheckpointMatchesChatPayload(payload json.RawMessage, cp RenderCheckpoint) bool {
	var fields map[string]json.RawMessage
	if !renderJSONUnique(payload, 1<<20) || json.Unmarshal(payload, &fields) != nil || fields == nil {
		return false
	}
	chat := bytes.TrimSpace(fields["chat"])
	hasChat := len(chat) != 0 && !bytes.Equal(chat, []byte("null"))
	if hasChat != (cp.ChatSnapshotSHA256 != "") {
		return false
	}
	if cp.ChatPlanVersion != 0 {
		var spec map[string]json.RawMessage
		if json.Unmarshal(chat, &spec) != nil {
			return false
		}
		graphics := bytes.TrimSpace(spec["graphics"])
		return len(graphics) > 0 && !bytes.Equal(graphics, []byte("null"))
	}
	return true
}

func renderResultMatchesChat(payload, result json.RawMessage, cp RenderCheckpoint) bool {
	if !renderCheckpointMatchesChatPayload(payload, cp) {
		return false
	}
	var fields map[string]json.RawMessage
	if !renderJSONUnique(result, 1<<20) || json.Unmarshal(result, &fields) != nil || fields == nil {
		return false
	}
	if cp.ChatSnapshotSHA256 == "" {
		return len(fields["chat_snapshot_sha256"]) == 0 && len(fields["chat_plan_version"]) == 0
	}
	var snapshot string
	if cp.ChatPlanVersion == 0 {
		if len(fields["chat_plan_version"]) != 0 {
			return false
		}
	} else {
		var version int
		if json.Unmarshal(fields["chat_plan_version"], &version) != nil || version != cp.ChatPlanVersion {
			return false
		}
		var full struct {
			PlanSHA256   string `json:"plan_sha256"`
			SectionCount int    `json:"section_count"`
		}
		if json.Unmarshal(fields["full_render"], &full) != nil || full.PlanSHA256 != cp.PlanSHA256 || full.SectionCount != cp.SectionCount {
			return false
		}
	}
	return json.Unmarshal(fields["chat_snapshot_sha256"], &snapshot) == nil && snapshot == cp.ChatSnapshotSHA256 && bytes.Equal(fields["coverage_complete"], []byte("false"))
}

func encodeRenderCheckpoint(c RenderCheckpoint) ([]byte, error) {
	if err := c.Validate(); err != nil {
		return nil, err
	}
	raw, err := json.Marshal(c)
	if err != nil {
		return nil, err
	}
	if len(raw) > maxRenderCheckpointBytes {
		return nil, ErrInvalid
	}
	return raw, nil
}

func decodeRenderCheckpoint(raw []byte) (RenderCheckpoint, error) {
	var c RenderCheckpoint
	if !renderJSONUnique(raw, maxRenderCheckpointBytes) {
		return c, ErrConflict
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(&c); err != nil || d.Decode(new(any)) != io.EOF {
		return RenderCheckpoint{}, ErrConflict
	}
	canonical, err := encodeRenderCheckpoint(c)
	if err != nil || !bytes.Equal(canonical, raw) {
		return RenderCheckpoint{}, ErrConflict
	}
	return c, nil
}

func renderCheckpointKey(jobID string) string { return renderCheckpointPrefix + jobID }

type renderCheckpointQuery interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func loadRenderCheckpoint(ctx context.Context, q renderCheckpointQuery, jobID string) (RenderCheckpoint, error) {
	var c RenderCheckpoint
	if !validRenderHex(jobID, 16) {
		return c, ErrInvalid
	}
	var raw string
	if err := q.QueryRowContext(ctx, "SELECT value FROM settings WHERE key=?", renderCheckpointKey(jobID)).Scan(&raw); errors.Is(err, sql.ErrNoRows) {
		return c, ErrNotFound
	} else if err != nil {
		return c, err
	}
	c, err := decodeRenderCheckpoint([]byte(raw))
	if err != nil {
		return RenderCheckpoint{}, err
	}
	var kind, dataID string
	if err = q.QueryRowContext(ctx, "SELECT kind FROM jobs WHERE id=?", jobID).Scan(&kind); errors.Is(err, sql.ErrNoRows) {
		return RenderCheckpoint{}, ErrConflict
	} else if err != nil {
		return RenderCheckpoint{}, err
	}
	if err = q.QueryRowContext(ctx, "SELECT value FROM settings WHERE key='data_id_v1'").Scan(&dataID); errors.Is(err, sql.ErrNoRows) {
		return RenderCheckpoint{}, ErrConflict
	} else if err != nil {
		return RenderCheckpoint{}, err
	}
	if kind != "multitrack_full_export" || c.JobID != jobID || c.DataID != dataID {
		return RenderCheckpoint{}, ErrConflict
	}
	return c, nil
}

func renderActiveFence(ctx context.Context, tx *sql.Tx, snapshot Job) (Job, error) {
	if snapshot.Kind != "multitrack_full_export" || snapshot.State != Running ||
		snapshot.CancelRequested || snapshot.LeaseToken == "" || len(snapshot.Result) != 0 {
		return Job{}, ErrConflict
	}
	query := "UPDATE jobs SET updated_ms=updated_ms WHERE id=? AND state='running' AND lease_token=? AND lease_until_ms>CAST(unixepoch('subsec')*1000 AS INTEGER) RETURNING " + columns
	j, err := scanJob(tx.QueryRowContext(ctx, query, snapshot.ID, snapshot.LeaseToken))
	if errors.Is(err, ErrNotFound) {
		return Job{}, ErrLeaseLost
	}
	if err != nil {
		return Job{}, err
	}
	if j.Kind != snapshot.Kind || j.Attempts != snapshot.Attempts ||
		!j.CreatedAt.Equal(snapshot.CreatedAt) || !bytes.Equal(j.Payload, snapshot.Payload) ||
		j.CancelRequested || len(j.Result) != 0 || j.DependencyStatus != DependenciesReady ||
		j.ChannelID != snapshot.ChannelID || j.ChannelPaused != snapshot.ChannelPaused ||
		j.FreshUploadRetry != snapshot.FreshUploadRetry || j.DownloadResumeRequired != snapshot.DownloadResumeRequired ||
		!sameDependencies(j.DependsOn, snapshot.DependsOn) {
		if j.CancelRequested {
			return Job{}, ErrCancelRequested
		}
		return Job{}, ErrConflict
	}
	var registered int
	if err = tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM assets WHERE id=?)", j.ID).Scan(&registered); err != nil {
		return Job{}, err
	}
	if registered != 0 {
		return Job{}, ErrConflict
	}
	return j, nil
}

func renderSnapshotEqual(current, snapshot Job) bool {
	return current.ID == snapshot.ID && current.Kind == snapshot.Kind && current.State == snapshot.State &&
		current.Attempts == snapshot.Attempts && current.Progress == snapshot.Progress &&
		current.Error == snapshot.Error && current.CancelRequested == snapshot.CancelRequested &&
		current.LeaseToken == snapshot.LeaseToken && current.CreatedAt.Equal(snapshot.CreatedAt) &&
		current.UpdatedAt.Equal(snapshot.UpdatedAt) && bytes.Equal(current.Payload, snapshot.Payload) &&
		bytes.Equal(current.Result, snapshot.Result) && current.ChannelID == snapshot.ChannelID &&
		current.ChannelPaused == snapshot.ChannelPaused && current.FreshUploadRetry == snapshot.FreshUploadRetry &&
		current.DownloadResumeRequired == snapshot.DownloadResumeRequired &&
		sameDependencies(current.DependsOn, snapshot.DependsOn) && current.DependencyStatus == snapshot.DependencyStatus &&
		current.Priority == snapshot.Priority && sameEffectTime(current.NotBefore, snapshot.NotBefore) &&
		sameEffectTime(current.RetryNotBefore, snapshot.RetryNotBefore)
}

func renderCheckpointCAS(ctx context.Context, tx *sql.Tx, expected RenderCheckpoint) ([]byte, error) {
	if err := expected.Validate(); err != nil {
		return nil, err
	}
	current, err := loadRenderCheckpoint(ctx, tx, expected.JobID)
	if err != nil {
		return nil, err
	}
	currentRaw, err := encodeRenderCheckpoint(current)
	if err != nil {
		return nil, err
	}
	expectedRaw, err := encodeRenderCheckpoint(expected)
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(currentRaw, expectedRaw) {
		return nil, ErrConflict
	}
	return currentRaw, nil
}

func renderDataID(ctx context.Context, tx *sql.Tx) (string, error) {
	var dataID string
	if err := tx.QueryRowContext(ctx, "SELECT value FROM settings WHERE key='data_id_v1'").Scan(&dataID); err != nil {
		return "", err
	}
	if !validRenderHex(dataID, 16) {
		return "", ErrConflict
	}
	return dataID, nil
}

func (s *Store) GetRenderCheckpoint(ctx context.Context, jobID string) (RenderCheckpoint, error) {
	return loadRenderCheckpoint(ctx, s.db, jobID)
}

// InitRenderCheckpoint creates the immutable plan identity once under the
// current running lease. Repeating the same initialization is idempotent and
// returns existing receipts; it can never reset or replace them.
func (s *Store) InitRenderCheckpoint(ctx context.Context, running Job, initial RenderCheckpoint) (RenderCheckpoint, error) {
	if ctx == nil || !validRenderHex(running.ID, 16) || running.Kind != "multitrack_full_export" ||
		running.State != Running || running.LeaseToken == "" || running.CancelRequested ||
		initial.Revision != 0 || len(initial.Sections) != 0 || initial.Final != nil {
		return RenderCheckpoint{}, ErrInvalid
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return RenderCheckpoint{}, err
	}
	defer tx.Rollback()
	j, err := renderActiveFence(ctx, tx, running)
	if err != nil {
		return RenderCheckpoint{}, err
	}
	if err = checkFullRenderPinsTx(ctx, tx, j); err != nil {
		return RenderCheckpoint{}, err
	}
	dataID, err := renderDataID(ctx, tx)
	if err != nil {
		return RenderCheckpoint{}, err
	}
	if initial.Version != RenderCheckpointVersion || initial.JobID != j.ID ||
		initial.DataID != dataID || initial.StartMS != 0 || !renderCheckpointMatchesChatPayload(j.Payload, initial) {
		return RenderCheckpoint{}, ErrInvalid
	}
	initial.Revision = 1
	if initial.Sections == nil {
		initial.Sections = []RenderSectionReceipt{}
	}
	if err = initial.Validate(); err != nil {
		return RenderCheckpoint{}, err
	}
	key := renderCheckpointKey(j.ID)
	raw, err := encodeRenderCheckpoint(initial)
	if err != nil {
		return RenderCheckpoint{}, err
	}
	_, err = tx.ExecContext(ctx, "INSERT INTO settings(key,value) VALUES(?,?) ON CONFLICT(key) DO NOTHING", key, string(raw))
	if err != nil {
		return RenderCheckpoint{}, err
	}
	existing, err := loadRenderCheckpoint(ctx, tx, j.ID)
	if err != nil {
		return RenderCheckpoint{}, err
	}
	// A legacy partial chat checkpoint can be enriched under the live lease
	// after Core reproduces its exact original plan identity. The existing
	// plan/pins and every section receipt stay immutable. Final receipts may
	// never be enriched from a later archive observation.
	if existing.Final == nil && existing.ChatSnapshotSHA256 == "" && existing.RendererProfile == "" && initial.ChatSnapshotSHA256 != "" {
		upgraded := existing
		upgraded.ChatSnapshotSHA256, upgraded.RendererProfile = initial.ChatSnapshotSHA256, initial.RendererProfile
		if !sameRenderCheckpointIdentity(upgraded, initial) {
			return RenderCheckpoint{}, ErrConflict
		}
		upgraded.Revision++
		oldRaw, e := encodeRenderCheckpoint(existing)
		if e != nil {
			return RenderCheckpoint{}, e
		}
		newRaw, e := encodeRenderCheckpoint(upgraded)
		if e != nil {
			return RenderCheckpoint{}, e
		}
		updated, e := tx.ExecContext(ctx, "UPDATE settings SET value=? WHERE key=? AND value=?", string(newRaw), key, string(oldRaw))
		if e != nil {
			return RenderCheckpoint{}, e
		}
		if n, e := updated.RowsAffected(); e != nil || n != 1 {
			return RenderCheckpoint{}, ErrConflict
		}
		existing = upgraded
	}
	if !sameRenderCheckpointIdentity(existing, initial) {
		return RenderCheckpoint{}, ErrConflict
	}
	if err = tx.Commit(); err != nil {
		return RenderCheckpoint{}, err
	}
	return existing, nil
}

// AppendRenderSection adds exactly one closed section. Both the active lease
// and the exact previous checkpoint revision are fenced in one SQLite write.
func (s *Store) AppendRenderSection(ctx context.Context, running Job, expected RenderCheckpoint, receipt RenderSectionReceipt) (RenderCheckpoint, error) {
	if ctx == nil {
		return RenderCheckpoint{}, ErrInvalid
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return RenderCheckpoint{}, err
	}
	defer tx.Rollback()
	j, err := renderActiveFence(ctx, tx, running)
	if err != nil {
		return RenderCheckpoint{}, err
	}
	if err = checkFullRenderPinsTx(ctx, tx, j); err != nil {
		return RenderCheckpoint{}, err
	}
	oldRaw, err := renderCheckpointCAS(ctx, tx, expected)
	if err != nil {
		return RenderCheckpoint{}, err
	}
	if expected.Final != nil || len(expected.Sections) >= expected.SectionCount ||
		receipt.Index != len(expected.Sections) {
		return RenderCheckpoint{}, ErrConflict
	}
	cursor := expected.StartMS
	if len(expected.Sections) > 0 {
		cursor = expected.Sections[len(expected.Sections)-1].EndMS
	}
	fingerprint, err := renderLeaseFingerprint(j.LeaseToken)
	if err != nil {
		return RenderCheckpoint{}, err
	}
	mp4Name := fmt.Sprintf("section-%04d-%s.mp4", receipt.Index, fingerprint)
	mkvName := fmt.Sprintf("section-%04d-%s.mkv", receipt.Index, fingerprint)
	if receipt.Index < 0 || receipt.Index >= expected.SectionCount ||
		receipt.StartMS != cursor || receipt.EndMS <= receipt.StartMS || receipt.EndMS > expected.EndMS ||
		receipt.Bytes < 1 || receipt.Bytes > maxRenderSectionBytes || !validRenderHex(receipt.SHA256, 32) ||
		!renderSectionName.MatchString(receipt.Filename) || receipt.Filename != mp4Name && receipt.Filename != mkvName {
		return RenderCheckpoint{}, ErrConflict
	}
	next := expected
	next.Revision++
	next.Sections = append(append([]RenderSectionReceipt(nil), expected.Sections...), receipt)
	if err = next.Validate(); err != nil {
		return RenderCheckpoint{}, err
	}
	raw, err := encodeRenderCheckpoint(next)
	if err != nil {
		return RenderCheckpoint{}, err
	}
	result, err := tx.ExecContext(ctx, "UPDATE settings SET value=? WHERE key=? AND value=?", string(raw), renderCheckpointKey(j.ID), string(oldRaw))
	if err != nil {
		return RenderCheckpoint{}, err
	}
	if n, e := result.RowsAffected(); e != nil || n != 1 {
		return RenderCheckpoint{}, ErrConflict
	}
	if err = tx.Commit(); err != nil {
		return RenderCheckpoint{}, err
	}
	return next, nil
}

// SaveRenderFinalProof records the assembled, hashed final staging file and its
// complete report before Core publishes the canonical <jobID>.mp4 output.
func (s *Store) SaveRenderFinalProof(ctx context.Context, running Job, expected RenderCheckpoint, proof RenderFinalProof) (RenderCheckpoint, error) {
	if ctx == nil {
		return RenderCheckpoint{}, ErrInvalid
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return RenderCheckpoint{}, err
	}
	defer tx.Rollback()
	j, err := renderActiveFence(ctx, tx, running)
	if err != nil {
		return RenderCheckpoint{}, err
	}
	if err = checkFullRenderPinsTx(ctx, tx, j); err != nil {
		return RenderCheckpoint{}, err
	}
	oldRaw, err := renderCheckpointCAS(ctx, tx, expected)
	if err != nil {
		return RenderCheckpoint{}, err
	}
	fingerprint, err := renderLeaseFingerprint(j.LeaseToken)
	if err != nil {
		return RenderCheckpoint{}, err
	}
	if expected.Final != nil || len(expected.Sections) != expected.SectionCount ||
		proof.Filename != "final-"+fingerprint+".mp4" || proof.OutputFilename != j.ID+".mp4" ||
		!validRenderFinal(j.ID, &proof) || !renderCheckpointMatchesChatPayload(j.Payload, expected) {
		return RenderCheckpoint{}, ErrConflict
	}
	next := expected
	next.Revision++
	next.Final = &proof
	if err = next.Validate(); err != nil {
		return RenderCheckpoint{}, err
	}
	raw, err := encodeRenderCheckpoint(next)
	if err != nil {
		return RenderCheckpoint{}, err
	}
	result, err := tx.ExecContext(ctx, "UPDATE settings SET value=? WHERE key=? AND value=?", string(raw), renderCheckpointKey(j.ID), string(oldRaw))
	if err != nil {
		return RenderCheckpoint{}, err
	}
	if n, e := result.RowsAffected(); e != nil || n != 1 {
		return RenderCheckpoint{}, ErrConflict
	}
	if err = tx.Commit(); err != nil {
		return RenderCheckpoint{}, err
	}
	return next, nil
}

// ResumeRenderCheckpoint explicitly requeues a verified partial render under
// the same job identity. A final proof belongs to reconciliation, never rerender.
// An empty checkpoint requires Core's explicit proof that no section file exists.
// Canceled jobs require a separate explicit opt-in and a verified checkpoint.
func (s *Store) ResumeRenderCheckpoint(ctx context.Context, snapshot Job, expected RenderCheckpoint, planSHA256, pinsSHA256 string, allowFresh, allowCanceled bool) (Job, error) {
	if ctx == nil || snapshot.Kind != "multitrack_full_export" ||
		(snapshot.State != NeedsReview && snapshot.State != WaitingSpace && snapshot.State != Canceled) ||
		snapshot.LeaseToken != "" || len(snapshot.Result) != 0 || snapshot.Attempts < 1 ||
		!validRenderHex(planSHA256, 32) || !validRenderHex(pinsSHA256, 32) {
		return Job{}, ErrConflict
	}
	if snapshot.State == Canceled {
		if !allowCanceled || !snapshot.CancelRequested {
			return Job{}, ErrConflict
		}
	} else if snapshot.CancelRequested {
		return Job{}, ErrConflict
	}
	// The sole legacy exception is a pre-existing partial record. Core must
	// reproduce its old plan hash and bind provenance under the next lease;
	// SaveRenderFinalProof still rejects an unbound chat checkpoint.
	legacyPartial := expected.Revision > 0 && expected.ChatSnapshotSHA256 == "" && expected.RendererProfile == "" && expected.Final == nil
	if expected.JobID != snapshot.ID || expected.PlanSHA256 != planSHA256 || expected.PinsSHA256 != pinsSHA256 ||
		expected.Final != nil || (len(expected.Sections) == 0) != allowFresh || (!legacyPartial && !renderCheckpointMatchesChatPayload(snapshot.Payload, expected)) {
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
	if !renderSnapshotEqual(current, snapshot) || current.Kind != "multitrack_full_export" ||
		current.DependencyStatus != DependenciesReady || current.State != snapshot.State {
		return Job{}, ErrConflict
	}
	if err = checkFullRenderPinsTx(ctx, tx, current); err != nil {
		return Job{}, err
	}
	dataID, err := renderDataID(ctx, tx)
	if err != nil {
		return Job{}, err
	}
	if expected.DataID != dataID {
		return Job{}, ErrConflict
	}
	if allowFresh && expected.Revision == 0 {
		// A fresh render may not have reached InitRenderCheckpoint before
		// waiting for space. Create the empty checkpoint atomically with the
		// explicit requeue; Core has independently proved the workspace empty.
		if len(expected.Sections) != 0 || expected.Final != nil || expected.StartMS != 0 {
			return Job{}, ErrConflict
		}
		initial := expected
		initial.Revision = 1
		initial.Sections = []RenderSectionReceipt{}
		raw, e := encodeRenderCheckpoint(initial)
		if e != nil {
			return Job{}, e
		}
		inserted, e := tx.ExecContext(ctx, "INSERT INTO settings(key,value) VALUES(?,?) ON CONFLICT(key) DO NOTHING", renderCheckpointKey(snapshot.ID), string(raw))
		if e != nil {
			return Job{}, e
		}
		if n, e := inserted.RowsAffected(); e != nil || n != 1 {
			return Job{}, ErrConflict
		}
		expected = initial
	} else if _, err = renderCheckpointCAS(ctx, tx, expected); err != nil {
		return Job{}, err
	}
	var registered int
	if err = tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM assets WHERE id=?)", current.ID).Scan(&registered); err != nil {
		return Job{}, err
	}
	if registered != 0 {
		return Job{}, ErrConflict
	}
	cancelFlag := 0
	if snapshot.State == Canceled {
		cancelFlag = 1
	}
	query := "UPDATE jobs SET state='queued',cancel_requested=0,progress=0,error='',updated_ms=MAX(updated_ms+1,CAST(unixepoch('subsec')*1000 AS INTEGER)) WHERE id=? AND kind='multitrack_full_export' AND state=? AND attempts=? AND updated_ms=? AND cancel_requested=? AND lease_token='' AND lease_until_ms=0 AND result IS NULL AND NOT EXISTS(SELECT 1 FROM assets WHERE id=jobs.id) AND NOT " + dependencyUnreadySQL + " AND NOT EXISTS(SELECT 1 FROM workflows WHERE canceled=1 AND (download_job_id=jobs.id OR upload_job_id=jobs.id)) RETURNING " + columns
	resumed, err := scanJob(tx.QueryRowContext(ctx, query, current.ID, current.State, current.Attempts, current.UpdatedAt.UnixMilli(), cancelFlag))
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

func renderResultMatchesFinal(result json.RawMessage, asset Asset, proof RenderFinalProof) bool {
	if len(result) == 0 || len(result) > 1<<20 || !renderJSONUnique(result, 1<<20) {
		return false
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(result, &fields) != nil || fields == nil || len(fields["asset"]) == 0 || len(fields["quality"]) == 0 {
		return false
	}
	var reported Asset
	d := json.NewDecoder(bytes.NewReader(fields["asset"]))
	d.DisallowUnknownFields()
	if d.Decode(&reported) != nil || reported.ID != asset.ID || reported.Name != asset.Name ||
		reported.Bytes != asset.Bytes || reported.SHA256 != asset.SHA256 {
		return false
	}
	sum := sha256.Sum256(fields["quality"])
	return hex.EncodeToString(sum[:]) == proof.ReportSHA256 && bytes.Equal(fields["quality"], proof.Report)
}

// ReconcileFullRender atomically completes a review-only job after Core has
// independently verified the final file. It registers the exact proof-bound
// asset only when absent; a conflicting existing registration is never replaced.
func (s *Store) ReconcileFullRender(ctx context.Context, snapshot Job, expected RenderCheckpoint, asset Asset, result json.RawMessage) (Job, error) {
	if ctx == nil || snapshot.Kind != "multitrack_full_export" || snapshot.State != NeedsReview ||
		snapshot.CancelRequested || snapshot.LeaseToken != "" || len(snapshot.Result) != 0 ||
		asset.ID != snapshot.ID || asset.Filename != snapshot.ID+".mp4" || asset.Name == "" ||
		asset.Bytes < 1 || asset.Bytes > maxRenderAggregateBytes || !validRenderHex(asset.SHA256, 32) ||
		expected.JobID != snapshot.ID || expected.Final == nil {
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
	if !renderSnapshotEqual(current, snapshot) || current.DependencyStatus != DependenciesReady {
		return Job{}, ErrConflict
	}
	if err = checkFullRenderPinsTx(ctx, tx, current); err != nil {
		return Job{}, err
	}
	if _, err = renderCheckpointCAS(ctx, tx, expected); err != nil {
		return Job{}, err
	}
	proof := expected.Final
	if proof.OutputFilename != asset.Filename || proof.Bytes != asset.Bytes || proof.SHA256 != asset.SHA256 ||
		!renderResultMatchesFinal(result, asset, *proof) || !renderResultMatchesChat(current.Payload, result, expected) {
		return Job{}, ErrConflict
	}
	registered, err := scanAsset(tx.QueryRowContext(ctx, "SELECT "+assetCols+" FROM assets WHERE id=?", asset.ID))
	if errors.Is(err, ErrNotFound) {
		registered, err = scanAsset(tx.QueryRowContext(ctx, "INSERT INTO assets(id,name,filename,bytes,sha256,created_ms) VALUES(?,?,?,?,?,?) RETURNING "+assetCols, asset.ID, asset.Name, asset.Filename, asset.Bytes, asset.SHA256, time.Now().UnixMilli()))
	}
	if err != nil {
		return Job{}, err
	}
	if registered.ID != asset.ID || registered.Name != asset.Name || registered.Filename != asset.Filename ||
		registered.Bytes != asset.Bytes || registered.SHA256 != asset.SHA256 ||
		(!asset.CreatedAt.IsZero() && !registered.CreatedAt.Equal(asset.CreatedAt)) {
		return Job{}, ErrConflict
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(result, &fields) != nil {
		return Job{}, ErrInvalid
	}
	assetJSON, err := json.Marshal(registered)
	if err != nil {
		return Job{}, err
	}
	fields["asset"] = assetJSON
	canonicalResult, err := json.Marshal(fields)
	if err != nil || len(canonicalResult) > 1<<20 {
		return Job{}, ErrInvalid
	}
	query := "UPDATE jobs SET state='succeeded',progress=100,result=?,error='',updated_ms=MAX(updated_ms+1,CAST(unixepoch('subsec')*1000 AS INTEGER)) WHERE id=? AND kind='multitrack_full_export' AND state='needs_review' AND cancel_requested=0 AND lease_token='' AND lease_until_ms=0 AND result IS NULL AND attempts=? AND updated_ms=? AND NOT " + dependencyUnreadySQL + " RETURNING " + columns
	completed, err := scanJob(tx.QueryRowContext(ctx, query, string(canonicalResult), current.ID, current.Attempts, current.UpdatedAt.UnixMilli()))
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
