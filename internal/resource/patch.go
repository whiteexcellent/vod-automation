package resource

import (
	"bytes"
	"encoding/json"
	"io"
	"unicode/utf8"
)

// MaxSettingsJSONBytes bounds both persisted settings and patch requests.
const MaxSettingsJSONBytes = 4096

// MaxRevision is the largest exactly representable JavaScript integer.
const MaxRevision int64 = 1<<53 - 1

// Snapshot binds a settings revision to the local database identity.
// Portable restores get a new DataID and may start again at revision zero.
type Snapshot struct {
	Settings
	Revision int64  `json:"revision"`
	DataID   string `json:"data_id"`
}

type VersionedPlan struct {
	Plan
	Revision int64  `json:"revision"`
	DataID   string `json:"data_id"`
}

func (s Snapshot) Plan() VersionedPlan {
	return VersionedPlan{Plan: s.Settings.Plan(), Revision: s.Revision, DataID: s.DataID}
}

// Patch is an immutable, presence-aware settings edit. Its zero value is
// invalid. Construct it with DecodePatch, then merge under a write fence.
type Patch struct {
	raw         []byte
	revision    int64
	hasRevision bool
}

func (p Patch) ExpectedRevision() (int64, bool) {
	return p.revision, p.hasRevision
}

// strictObject accepts only a single bounded JSON object. JSON's decoded
// member names are case-sensitive; escaped aliases also count as duplicates.
// Unmarshal alone accepts duplicate names, case-folded names and null scalars.
func strictObject(raw []byte) (map[string]json.RawMessage, error) {
	if len(raw) == 0 || len(raw) > MaxSettingsJSONBytes || !utf8.Valid(raw) {
		return nil, ErrInvalid
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	first, err := d.Token()
	if err != nil || first != json.Delim('{') {
		return nil, ErrInvalid
	}
	fields := make(map[string]json.RawMessage)
	for d.More() {
		name, err := d.Token()
		key, ok := name.(string)
		if err != nil || !ok {
			return nil, ErrInvalid
		}
		if _, exists := fields[key]; exists {
			return nil, ErrInvalid
		}
		var value json.RawMessage
		if err := d.Decode(&value); err != nil || bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
			return nil, ErrInvalid
		}
		fields[key] = value
	}
	last, err := d.Token()
	if err != nil || last != json.Delim('}') {
		return nil, ErrInvalid
	}
	if _, err = d.Token(); err != io.EOF {
		return nil, ErrInvalid
	}
	return fields, nil
}

// checkSettingsFields validates exact field names and recursively checks the
// only two permitted nested objects. It returns the count of editable leaves.
func checkSettingsFields(fields map[string]json.RawMessage, patch bool) (int, error) {
	count := 0
	for key, raw := range fields {
		switch key {
		case "profile", "download_bytes_per_second", "upload_bytes_per_second":
			count++
		case "custom", "transfer":
			children, err := strictObject(raw)
			if err != nil {
				return 0, err
			}
			for child := range children {
				switch key {
				case "custom":
					switch child {
					case "threads", "concurrent_jobs", "process_priority", "proxy_height":
					default:
						return 0, ErrInvalid
					}
				case "transfer":
					switch child {
					case "daily_bytes", "monthly_bytes", "time_zone", "window_enabled", "start_minute", "end_minute", "block_metered", "live_bytes_per_second":
					default:
						return 0, ErrInvalid
					}
				}
				count++
			}
		case "expected_revision":
			if !patch {
				return 0, ErrInvalid
			}
		default:
			return 0, ErrInvalid
		}
	}
	return count, nil
}

// DecodeSettings decodes the full persisted settings object, including legacy
// objects without custom/transfer or rate fields. Profile is required.
// Omitted fields are zero. No patch metadata is accepted.
func DecodeSettings(raw []byte) (Settings, error) {
	fields, err := strictObject(raw)
	if err != nil {
		return Settings{}, err
	}
	if _, err = checkSettingsFields(fields, false); err != nil {
		return Settings{}, err
	}
	var s Settings
	if _, ok := fields["profile"]; !ok || json.Unmarshal(raw, &s) != nil || s.Validate() != nil {
		return Settings{}, ErrInvalid
	}
	return s, nil
}

// DecodePatch checks syntax, keys, scalar types and revision bounds.
// Cross-field validation is performed against the current settings by Apply.
// Without expected_revision only old explicit fields may be edited.
// An empty object is not a reset: send explicit zero/false/empty-string leaves.
func DecodePatch(raw []byte) (Patch, error) {
	fields, err := strictObject(raw)
	if err != nil {
		return Patch{}, err
	}
	count, err := checkSettingsFields(fields, true)
	if err != nil || count == 0 {
		return Patch{}, ErrInvalid
	}
	var p Patch
	if rev, ok := fields["expected_revision"]; ok {
		p.hasRevision = true
		if json.Unmarshal(rev, &p.revision) != nil || p.revision < 0 || p.revision > MaxRevision {
			return Patch{}, ErrInvalid
		}
	} else {
		if _, ok := fields["custom"]; ok {
			return Patch{}, ErrInvalid
		}
		if _, ok := fields["transfer"]; ok {
			return Patch{}, ErrInvalid
		}
	}
	var s Settings
	if json.Unmarshal(raw, &s) != nil {
		return Patch{}, ErrInvalid
	}
	p.raw = bytes.Clone(raw)
	return p, nil
}

// Apply merges only present fields, including individual nested leaves, and
// validates the entire resulting settings snapshot. It never mutates base.
func (p Patch) Apply(base Settings) (Settings, error) {
	if len(p.raw) == 0 || base.Validate() != nil ||
		json.Unmarshal(p.raw, &base) != nil || base.Validate() != nil {
		return Settings{}, ErrInvalid
	}
	return base, nil
}
