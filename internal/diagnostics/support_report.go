package diagnostics

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"runtime"
	"time"
	"unicode/utf8"
)

const (
	MaxSupportRequestBytes = 1024
	MaxSupportBundleBytes  = MaxSnapshotBytes
	MaxSupportBundleFiles  = 3 // manifest + two optional, fixed sections
)

var ErrConsentRequired = errors.New("explicit support report consent required")

// SupportRequest is an explicit, per-invocation selection. Zero Diagnostics
// omits that section; correlations are off unless explicitly selected. The
// local integration must bind Consent to an actual informed operator action,
// not to a saved preference or an unauthenticated remote request.
type SupportRequest struct {
	Consent       bool
	IncludeHealth bool
	Diagnostics   Selection
}

func (r SupportRequest) validate() error {
	if !r.Consent {
		return ErrConsentRequired
	}
	if r.Diagnostics != (Selection{}) && !r.Diagnostics.valid() {
		return ErrInvalid
	}
	if !r.IncludeHealth && r.Diagnostics == (Selection{}) {
		return ErrInvalid
	}
	return nil
}

// DecodeSupportRequest accepts only the exact consent/selection vocabulary.
// There is deliberately no input for raw health JSON, paths, filenames,
// messages, arbitrary metadata, attachments or remote destinations.
func DecodeSupportRequest(raw []byte) (SupportRequest, error) {
	var r SupportRequest
	if len(raw) == 0 || len(raw) > MaxSupportRequestBytes || !utf8.Valid(raw) {
		return r, ErrInvalid
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	if tok, err := d.Token(); err != nil || tok != json.Delim('{') {
		return SupportRequest{}, ErrInvalid
	}
	seen := make(map[string]bool, 5)
	for d.More() {
		tok, err := d.Token()
		key, ok := tok.(string)
		if err != nil || !ok || seen[key] || len(seen) == 5 {
			return SupportRequest{}, ErrInvalid
		}
		seen[key] = true
		var dest any
		switch key {
		case "consent":
			dest = &r.Consent
		case "include_health":
			dest = &r.IncludeHealth
		case "operations":
			dest = &r.Diagnostics.Operations
		case "max_events":
			dest = &r.Diagnostics.MaxEvents
		case "include_correlation":
			dest = &r.Diagnostics.IncludeCorrelation
		default:
			return SupportRequest{}, ErrInvalid
		}
		var value json.RawMessage
		if d.Decode(&value) != nil || bytes.Equal(bytes.TrimSpace(value), []byte("null")) || json.Unmarshal(value, dest) != nil {
			return SupportRequest{}, ErrInvalid
		}
	}
	if tok, err := d.Token(); err != nil || tok != json.Delim('}') {
		return SupportRequest{}, ErrInvalid
	}
	if _, err := d.Token(); err != io.EOF {
		return SupportRequest{}, ErrInvalid
	}
	if err := r.validate(); err != nil {
		return SupportRequest{}, err
	}
	return r, nil
}

// Also fence an integration using encoding/json directly. Clear any previous
// affirmative consent before parsing here. A caller must still discard a
// request on every decoding error (including errors before this method runs).
func (r *SupportRequest) UnmarshalJSON(raw []byte) error {
	if r == nil {
		return ErrInvalid
	}
	*r = SupportRequest{}
	value, err := DecodeSupportRequest(raw)
	if err != nil {
		return err
	}
	*r = value
	return nil
}

// SupportStatus and SupportFreshness are closed vocabularies, never arbitrary
// strings. Zero explicitly means unknown, not healthy or recently measured.
type SupportStatus uint8

const (
	SupportUnknown SupportStatus = iota
	SupportReady
	SupportDegraded
	SupportUnavailable
	SupportNotConfigured
)

func (s SupportStatus) MarshalJSON() ([]byte, error) {
	switch s {
	case SupportUnknown:
		return []byte(`"unknown"`), nil
	case SupportReady:
		return []byte(`"ready"`), nil
	case SupportDegraded:
		return []byte(`"degraded"`), nil
	case SupportUnavailable:
		return []byte(`"unavailable"`), nil
	case SupportNotConfigured:
		return []byte(`"not_configured"`), nil
	default:
		return nil, ErrInvalid
	}
}

type SupportFreshness uint8

const (
	SupportFreshnessUnknown SupportFreshness = iota
	SupportCurrent
	SupportStale
)

func (f SupportFreshness) MarshalJSON() ([]byte, error) {
	switch f {
	case SupportFreshnessUnknown:
		return []byte(`"unknown"`), nil
	case SupportCurrent:
		return []byte(`"current"`), nil
	case SupportStale:
		return []byte(`"stale"`), nil
	default:
		return nil, ErrInvalid
	}
}

// SupportVersion permits only numeric release components and a dev flag;
// there is no field for a build path, branch, hostname or arbitrary version.
type SupportVersion struct {
	Known       bool   `json:"known"`
	Major       uint16 `json:"major"`
	Minor       uint16 `json:"minor"`
	Patch       uint16 `json:"patch"`
	Development bool   `json:"development"`
}

// SupportHealth is populated ONLY by a trusted local adapter using previously
// observed status. Building a report does not probe a tool, contact a provider,
// read a database, enumerate processes or infer health from configuration.
// Keep unobserved or uncertain fields unknown. Freshness describes the supplied
// snapshot; mixed/uncertain observation ages should be marked unknown/stale.
type SupportHealth struct {
	Version          SupportVersion   `json:"application_version"`
	Freshness        SupportFreshness `json:"freshness"`
	Core             SupportStatus    `json:"core"`
	Database         SupportStatus    `json:"database"`
	Disk             SupportStatus    `json:"disk"`
	CPU              SupportStatus    `json:"cpu"`
	Memory           SupportStatus    `json:"memory"`
	Queue            SupportStatus    `json:"queue"`
	Network          SupportStatus    `json:"network"`
	KickAPI          SupportStatus    `json:"kick_api"`
	Webhook          SupportStatus    `json:"webhook"`
	ChatCoverage     SupportStatus    `json:"chat_coverage"`
	YouTubeOAuth     SupportStatus    `json:"youtube_oauth"`
	ProviderQuota    SupportStatus    `json:"provider_quota"`
	RemoteAgents     SupportStatus    `json:"remote_agents"`
	Backup           SupportStatus    `json:"backup"`
	FFmpeg           SupportStatus    `json:"ffmpeg"`
	FFprobe          SupportStatus    `json:"ffprobe"`
	Multitrack       SupportStatus    `json:"multitrack"`
	HardwareEncoding SupportStatus    `json:"hardware_encoding"`
	RemoteTransfer   SupportStatus    `json:"remote_transfer"`
	BackupRestore    SupportStatus    `json:"backup_restore"`
}

// Health is an output-only, typed adapter contract, not a client JSON schema.
// Refuse even apparently valid JSON to avoid accidentally trusting client
// health claims or silently accepting extra client-provided fields.
func (*SupportHealth) UnmarshalJSON([]byte) error { return ErrInvalid }

type supportHealthView struct {
	Version int           `json:"version"`
	OS      string        `json:"os"`
	Arch    string        `json:"architecture"`
	Health  SupportHealth `json:"health"`
}

func supportPlatform() (string, string) {
	osName, arch := "unknown", "unknown"
	switch runtime.GOOS {
	case "windows", "linux":
		osName = runtime.GOOS
	}
	switch runtime.GOARCH {
	case "amd64", "arm64":
		arch = runtime.GOARCH
	}
	return osName, arch
}

type supportPart struct {
	name string
	data []byte
}

type supportManifestEntry struct {
	Name   string `json:"name"`
	Bytes  int    `json:"bytes"`
	SHA256 string `json:"sha256"`
}

type supportManifest struct {
	Version int                    `json:"version"`
	Entries []supportManifestEntry `json:"entries"`
}

func supportJSON(value any) ([]byte, error) {
	// Only called with the internal manifest/view or Log.Snapshot output.
	raw, err := json.Marshal(value)
	if err != nil {
		return nil, ErrInvalid // never propagate a marshaler's raw error
	}
	if len(raw) >= MaxSupportBundleBytes {
		return nil, ErrQuota
	}
	return append(raw, '\n'), nil
}

// BuildSupportReport constructs a deterministic, bounded ZIP entirely from
// closed-schema values. It never accepts a detached Snapshot, raw log/error,
// arbitrary file, archive, or caller-selected name. No filesystem or network
// access occurs here (Snapshot may prune its in-memory retention buffer).
func BuildSupportReport(ctx context.Context, l *Log, r SupportRequest, h SupportHealth) ([]byte, error) {
	parts, err := supportParts(ctx, l, r, h)
	if err != nil {
		return nil, err
	}
	return encodeSupportArchive(ctx, parts)
}

// BuildSupportJSON returns the exact bounded document for local preview and saving.
func BuildSupportJSON(ctx context.Context, l *Log, r SupportRequest, h SupportHealth) ([]byte, error) {
	parts, err := supportParts(ctx, l, r, h)
	if err != nil {
		return nil, err
	}
	doc := make(map[string]json.RawMessage, len(parts))
	for _, p := range parts {
		doc[p.name] = p.data
	}
	raw, err := supportJSON(doc)
	if err != nil {
		return nil, err
	}
	if err = canceled(ctx); err != nil {
		return nil, err
	}
	return raw, nil
}
func supportParts(ctx context.Context, l *Log, r SupportRequest, h SupportHealth) ([]supportPart, error) {
	if err := r.validate(); err != nil {
		return nil, err
	}
	if err := canceled(ctx); err != nil {
		return nil, err
	}
	parts := make([]supportPart, 0, 2)
	if r.IncludeHealth {
		if !h.Version.Known && h.Version != (SupportVersion{}) {
			return nil, ErrInvalid
		}
		osName, arch := supportPlatform()
		raw, err := supportJSON(supportHealthView{Version: 1, OS: osName, Arch: arch, Health: h})
		if err != nil {
			return nil, err
		}
		parts = append(parts, supportPart{"health.json", raw})
	}
	if r.Diagnostics != (Selection{}) {
		if err := canceled(ctx); err != nil {
			return nil, err
		}
		// Log.Record admits only closed enums and opaque, generated nonces.
		// Snapshot formats its own times/IDs, never caller-provided strings.
		snapshot, err := l.Snapshot(r.Diagnostics)
		if err != nil {
			return nil, err
		}
		raw, err := supportJSON(snapshot)
		if err != nil {
			return nil, err
		}
		parts = append(parts, supportPart{"diagnostics.json", raw})
	}
	return parts, nil
}

type supportZipBuffer struct {
	ctx context.Context
	buf bytes.Buffer
}

func (w *supportZipBuffer) Write(p []byte) (int, error) {
	if err := canceled(w.ctx); err != nil {
		return 0, err
	}
	if len(p) > MaxSupportBundleBytes-w.buf.Len() {
		return 0, ErrQuota
	}
	return w.buf.Write(p)
}

func supportZipError(err error) error {
	switch {
	case errors.Is(err, ErrQuota):
		return ErrQuota
	case errors.Is(err, context.Canceled):
		return context.Canceled
	case errors.Is(err, context.DeadlineExceeded):
		return context.DeadlineExceeded
	default:
		return ErrIO
	}
}

// Internal only. Defense in depth: the writer rejects unexpected/duplicate
// names and excessive count/bytes before creating any archive entry. No ZIP
// input, decompression, extraction, compression or recursive file walk exists.
func encodeSupportArchive(ctx context.Context, parts []supportPart) ([]byte, error) {
	if err := canceled(ctx); err != nil {
		return nil, err
	}
	if len(parts) == 0 || len(parts) > MaxSupportBundleFiles-1 {
		return nil, ErrInvalid
	}
	byName := make(map[string][]byte, 2)
	total := 0
	for _, p := range parts {
		if p.name != "health.json" && p.name != "diagnostics.json" {
			return nil, ErrInvalid
		}
		if _, exists := byName[p.name]; exists {
			return nil, ErrInvalid
		}
		if len(p.data) > MaxSupportBundleBytes-total {
			return nil, ErrQuota
		}
		if !json.Valid(p.data) {
			return nil, ErrInvalid
		}
		total += len(p.data)
		byName[p.name] = p.data
	}
	manifest := supportManifest{Version: 1, Entries: make([]supportManifestEntry, 0, len(parts))}
	ordered := make([]supportPart, 0, MaxSupportBundleFiles)
	for _, name := range []string{"health.json", "diagnostics.json"} {
		if data, ok := byName[name]; ok {
			digest := sha256.Sum256(data)
			manifest.Entries = append(manifest.Entries, supportManifestEntry{name, len(data), hex.EncodeToString(digest[:])})
			ordered = append(ordered, supportPart{name, data})
		}
	}
	meta, err := supportJSON(manifest)
	if err != nil {
		return nil, err
	}
	if len(meta) > MaxSupportBundleBytes-total {
		return nil, ErrQuota
	}
	ordered = append([]supportPart{{"manifest.json", meta}}, ordered...)
	buf := &supportZipBuffer{ctx: ctx}
	w := zip.NewWriter(buf)
	for _, part := range ordered {
		if err := canceled(ctx); err != nil {
			return nil, err
		}
		// Fixed timestamp/order/mode, Store only, no input path or comment.
		header := &zip.FileHeader{Name: part.name, Method: zip.Store, Modified: time.Date(1980, 1, 1, 0, 0, 0, 0, time.UTC)}
		header.SetMode(0600)
		entry, err := w.CreateHeader(header)
		if err != nil {
			return nil, supportZipError(err)
		}
		if n, err := entry.Write(part.data); err != nil || n != len(part.data) {
			return nil, supportZipError(err)
		}
	}
	if err := w.Close(); err != nil {
		return nil, supportZipError(err)
	}
	if err := canceled(ctx); err != nil {
		return nil, err
	}
	return buf.buf.Bytes(), nil
}

// SupportExportResult never exposes an absolute path. As with ExportResult,
// Published remains true if a later cleanup/durability check fails; do not
// automatically retry or remove the published result in that case.
type SupportExportResult struct {
	ExportResult
	SHA256 string
}

// ExportSupportReport shares the existing Exporter directory, mutex, quota,
// path/volume checks and no-replace publication contract. The caller must own
// a dedicated private local directory exclusively, including across processes.
func (e *Exporter) ExportSupportReport(ctx context.Context, l *Log, r SupportRequest, h SupportHealth) (SupportExportResult, error) {
	if err := r.validate(); err != nil {
		return SupportExportResult{}, err
	}
	if err := canceled(ctx); err != nil {
		return SupportExportResult{}, err
	}
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil || id == ([16]byte{}) {
		return SupportExportResult{}, ErrUnavailable
	}
	return e.exportSupportReport(ctx, l, r, h, id)
}

func (e *Exporter) exportSupportReport(ctx context.Context, l *Log, r SupportRequest, h SupportHealth, id [16]byte) (SupportExportResult, error) {
	if err := r.validate(); err != nil {
		return SupportExportResult{}, err
	}
	if e == nil || id == ([16]byte{}) {
		return SupportExportResult{}, ErrInvalid
	}
	if err := canceled(ctx); err != nil {
		return SupportExportResult{}, err
	}
	if !e.mu.TryLock() {
		return SupportExportResult{}, ErrBusy
	}
	defer e.mu.Unlock()
	if e.root == nil {
		return SupportExportResult{}, ErrClosed
	}
	raw, err := BuildSupportReport(ctx, l, r, h)
	if err != nil {
		return SupportExportResult{}, err
	}
	if err = e.checkQuota(int64(len(raw))); err != nil {
		return SupportExportResult{}, err
	}
	return publishSupportReport(ctx, e.root, raw, id)
}

func supportReportNames(id [16]byte) (string, string) {
	base := hex.EncodeToString(id[:])
	return "support-report-" + base + ".zip", ".support-report-" + base + ".partial"
}

// Only reachable from the typed, bounded builder above. This is the ZIP
// counterpart of publishSnapshot; existing JSON export stays unchanged.
func publishSupportReport(ctx context.Context, root *os.Root, raw []byte, id [16]byte) (out SupportExportResult, retErr error) {
	if err := canceled(ctx); err != nil {
		return out, err
	}
	if root == nil || len(raw) == 0 || len(raw) > MaxSupportBundleBytes || id == ([16]byte{}) {
		return out, ErrInvalid
	}
	name, stage := supportReportNames(id)
	if _, err := root.Lstat(name); err == nil {
		return out, ErrCollision
	} else if !errors.Is(err, os.ErrNotExist) {
		return out, ErrIO
	}
	f, err := root.OpenFile(stage, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return out, safeFileError(err)
	}
	created, statErr := f.Stat()
	open := true
	defer func() {
		if open {
			if err := f.Close(); err != nil {
				retErr = errors.Join(retErr, ErrIO)
			}
		}
		if err := removeOwned(root, stage, created); err != nil {
			retErr = errors.Join(retErr, err)
		}
		if out.Published && !syncDirectory(root) {
			retErr = errors.Join(retErr, ErrDurability)
		}
	}()
	if statErr != nil || !created.Mode().IsRegular() || !singleLink(f) {
		return out, ErrIO
	}
	for offset := 0; offset < len(raw); {
		if err = canceled(ctx); err != nil {
			return out, err
		}
		end := min(offset+(32<<10), len(raw))
		n, writeErr := f.Write(raw[offset:end])
		if writeErr != nil || n != end-offset {
			return out, ErrIO
		}
		offset = end
	}
	if err = f.Sync(); err != nil {
		return out, ErrIO
	}
	st, err := f.Stat()
	if err != nil || !os.SameFile(st, created) || st.Size() != int64(len(raw)) || !singleLink(f) {
		return out, ErrIO
	}
	if err = f.Close(); err != nil {
		open = false
		return out, ErrIO
	}
	open = false
	current, err := root.Lstat(stage)
	if err != nil || !current.Mode().IsRegular() || !os.SameFile(current, created) || current.Size() != st.Size() || !current.ModTime().Equal(st.ModTime()) {
		return out, ErrIO
	}
	if err = canceled(ctx); err != nil {
		return out, err
	}
	if err = root.Link(stage, name); err != nil {
		return out, safeFileError(err)
	}
	digest := sha256.Sum256(raw)
	out = SupportExportResult{ExportResult: ExportResult{Name: name, Bytes: len(raw), Published: true}, SHA256: hex.EncodeToString(digest[:])}
	final, err := root.Lstat(name)
	if err != nil || !final.Mode().IsRegular() || !os.SameFile(final, created) || final.Size() != st.Size() {
		return out, ErrIO
	}
	return out, nil
}
