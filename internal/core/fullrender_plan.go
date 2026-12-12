package core

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sort"
	"strings"

	"github.com/whiteexcellent/vod-automation/internal/assets"
	"github.com/whiteexcellent/vod-automation/internal/chatrender"
	"github.com/whiteexcellent/vod-automation/internal/composition"
	"github.com/whiteexcellent/vod-automation/internal/jobs"
)

const FullRenderKind = "multitrack_full_export"
const fullRenderPlanVersion = "multitrack-v3-full-60s-v1"
const fullRenderSectionMS int64 = 60000
const fullRenderMaxSections = 2048

// A full render is pinned to an explicitly saved project and exact immutable
// catalog media. No mutable project lookup is allowed to replace its document.
type fullRenderSourcePin struct {
	AssetID string `json:"asset_id"`
	SHA256  string `json:"sha256"`
	Bytes   int64  `json:"bytes"`
}
type fullRenderPayload struct {
	Document        json.RawMessage       `json:"document"`
	Name            string                `json:"name"`
	ProjectID       string                `json:"project_id"`
	ProjectRevision int64                 `json:"project_revision"`
	Sources         []fullRenderSourcePin `json:"source_pins"`
	Chat            *ChatLayerRequest     `json:"chat,omitempty"`
}
type fullRenderPlan struct {
	Payload  fullRenderPayload
	Document composition.MultitrackDocument
	Sections []composition.MultitrackRangePlan
	Catalog  map[string]jobs.Asset
}
type fullRenderBounds struct {
	StartMS int64 `json:"start_ms"`
	EndMS   int64 `json:"end_ms"`
}

func canonicalRenderJSON(raw []byte) ([]byte, error) {
	var obj map[string]any
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	if !uniqueCleanupJSON(raw) || d.Decode(&obj) != nil || obj == nil {
		return nil, jobs.ErrInvalid
	}
	return json.Marshal(obj)
}
func sameRenderJSON(a, b []byte) bool {
	x, e := canonicalRenderJSON(a)
	if e != nil {
		return false
	}
	y, e := canonicalRenderJSON(b)
	return e == nil && bytes.Equal(x, y)
}
func (m MultitrackJobs) validateFullProject(ctx context.Context, p fullRenderPayload) error {
	if m.Library == nil || m.Library.Store == nil {
		return jobs.ErrInvalid
	}
	project, err := m.Library.Store.Project(ctx, p.ProjectID)
	if err != nil {
		return err
	}
	if project.Revision != p.ProjectRevision || project.Name != p.Name {
		return jobs.ErrConflict
	}
	var saved multitrackProject
	if !uniqueCleanupJSON(project.Document) || strictJSON(project.Document, &saved) != nil || saved.Kind != multitrackLongProjectKind || !sameRenderJSON(saved.Document, p.Document) {
		return jobs.ErrConflict
	}
	// Compare normalized typed chat on both sides (RFC3339 timestamps and
	// omitted empty filter fields may serialize differently in a browser).
	x, e := json.Marshal(saved.Chat)
	y, f := json.Marshal(p.Chat)
	if e != nil || f != nil || !bytes.Equal(x, y) {
		return jobs.ErrConflict
	}
	return nil
}

func (m MultitrackJobs) fullPlan(ctx context.Context, r jobs.Request) (fullRenderPlan, error) {
	var out fullRenderPlan
	if m.Library == nil || m.Library.Store == nil || r.Kind != FullRenderKind || !uniqueCleanupJSON(r.Payload) || strictJSON(r.Payload, &out.Payload) != nil {
		return out, jobs.ErrInvalid
	}
	p := out.Payload
	if !localID.MatchString(p.ProjectID) || p.ProjectRevision < 1 || strings.TrimSpace(p.Name) != p.Name || p.Name == "" || len(p.Name) > 180 || len(p.Sources) > composition.MaxMultitrackLongLayers+chatrender.MaxGraphicMappings {
		return out, jobs.ErrInvalid
	}
	d, err := composition.DecodeMultitrack(bytes.NewReader(p.Document))
	if err != nil || d.Version != composition.MultitrackLongVersion || validateMultitrackChat(d, p.Chat) != nil || p.Chat != nil && (m.Chat == nil || !m.ChatAvailable) {
		return out, jobs.ErrInvalid
	}
	if err = m.validateFullProject(ctx, p); err != nil {
		return out, err
	}
	sections, err := composition.PlanMultitrackChunks(d, 0, d.DurationMS, fullRenderSectionMS)
	if err != nil || len(sections) == 0 || len(sections) > fullRenderMaxSections {
		return out, jobs.ErrInvalid
	}
	if p.Chat != nil {
		for _, s := range sections {
			if chatrender.ValidateFrameWindow(chatrender.Window{StartMS: s.StartMS, EndMS: s.EndMS}, d.DurationMS, d.FPS) != nil {
				return out, jobs.ErrInvalid
			}
		}
	}
	pins := map[string]fullRenderSourcePin{}
	last := ""
	for _, pin := range p.Sources {
		if !localID.MatchString(pin.AssetID) || pin.AssetID <= last || !validProxySHA(pin.SHA256) || pin.Bytes <= 0 {
			return out, jobs.ErrInvalid
		}
		last = pin.AssetID
		pins[pin.AssetID] = pin
	}
	catalog := map[string]jobs.Asset{}
	for _, ref := range d.References() {
		pin, ok := pins[ref.AssetID]
		if !ok {
			return out, jobs.ErrInvalid
		}
		a, ok := catalog[ref.AssetID]
		if !ok {
			a, err = finalMediaAsset(ctx, m.Library.Store, ref.AssetID)
			if err != nil {
				return out, err
			}
			if a.SHA256 != pin.SHA256 || a.Bytes != pin.Bytes {
				return out, jobs.ErrConflict
			}
			catalog[a.ID] = a
		}
		if !strings.HasPrefix(assets.MediaType(a.Name), ref.Kind+"/") {
			return out, jobs.ErrInvalid
		}
	}
	if err = m.addGraphicCatalog(ctx, p.Chat, catalog); err != nil {
		return out, err
	}
	for id, a := range catalog {
		pin, ok := pins[id]
		if !ok || pin.SHA256 != a.SHA256 || pin.Bytes != a.Bytes {
			return out, jobs.ErrConflict
		}
	}
	if len(catalog) != len(pins) {
		return out, jobs.ErrInvalid
	}
	out.Document = d
	out.Sections = sections
	out.Catalog = catalog
	return out, nil
}

// Plan identity includes the canonical job payload, exact section boundaries,
// renderer/tool profile and (when present) frozen chat snapshot digest.
func fullRenderIdentity(plan fullRenderPlan, profile, chatSHA string) (string, error) {
	payload, err := json.Marshal(plan.Payload)
	if err != nil {
		return "", err
	}
	payload, err = canonicalRenderJSON(payload)
	if err != nil {
		return "", err
	}
	bounds := make([]fullRenderBounds, len(plan.Sections))
	for i, s := range plan.Sections {
		bounds[i] = fullRenderBounds{s.StartMS, s.EndMS}
	}
	// Defend against accidental nondeterminism in callers; catalog IDs are sorted.
	ids := make([]string, 0, len(plan.Catalog))
	for id := range plan.Catalog {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	raw, err := json.Marshal(struct {
		Version    string
		Payload    json.RawMessage
		Bounds     []fullRenderBounds
		CatalogIDs []string
		Profile    string
		ChatSHA    string
	}{fullRenderPlanVersion, payload, bounds, ids, profile, chatSHA})
	if err != nil {
		return "", err
	}
	h := sha256.Sum256(raw)
	return hex.EncodeToString(h[:]), nil
}

func (m MultitrackJobs) ValidateFullRender(ctx context.Context, r jobs.Request) error {
	_, err := m.fullPlan(ctx, r)
	return err
}

// Different browser tabs or user-supplied keys cannot create two full
// exports for the same immutable revision/source set.
func fullRenderJobKey(raw json.RawMessage) (string, error) {
	var p fullRenderPayload
	if !uniqueCleanupJSON(raw) || strictJSON(raw, &p) != nil || !localID.MatchString(p.ProjectID) || p.ProjectRevision < 1 {
		return "", jobs.ErrInvalid
	}
	b, err := json.Marshal([]any{p.ProjectID, p.ProjectRevision})
	if err != nil {
		return "", err
	}
	h := sha256.Sum256(b)
	return "full-render-v1:" + hex.EncodeToString(h[:]), nil
}
