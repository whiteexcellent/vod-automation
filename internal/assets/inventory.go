package assets

import (
	"context"
	"encoding/hex"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/jobs"
)

const inventoryExampleLimit = 50
const inventoryEntryLimit = 100000
const inventoryChannelLimit = 200
const inventoryTimeout = 15 * time.Second

var ErrInventoryLimit = errors.New("media inventory scan limit exceeded")

type Usage struct {
	Files int64 `json:"files"`
	Bytes int64 `json:"bytes"`
}

func (u *Usage) add(n int64) {
	u.Files++
	u.Bytes += n
}

type Findings struct {
	Count    int      `json:"count"`
	Examples []string `json:"examples"`
}

func (f *Findings) add(id string) {
	f.Count++
	if len(f.Examples) < inventoryExampleLimit {
		f.Examples = append(f.Examples, id)
	}
}

type Duplicate struct {
	AssetID    string `json:"asset_id"`
	MatchingID string `json:"matching_id"`
}

type DuplicateCopies struct {
	Count    int         `json:"count"`
	Bytes    int64       `json:"bytes"`
	Examples []Duplicate `json:"examples"`
}

type Inventory struct {
	Catalog             Usage            `json:"catalog"`
	RegisteredDisk      Usage            `json:"registered_disk"`
	ByType              map[string]Usage `json:"by_type"`
	ByRole              map[string]Usage `json:"by_role"`
	Missing             Findings         `json:"missing"`
	Changed             Findings         `json:"changed"`
	Orphans             Findings         `json:"orphans"`
	OtherEntries        int              `json:"other_entries"`
	CheckpointArtifacts Usage            `json:"checkpoint_artifacts"`
	DuplicateCopies     DuplicateCopies  `json:"duplicate_copies"`
	// All observed regular-file sizes are logical, including hard links.
	Scope                  string           `json:"scope"`
	Accounting             string           `json:"accounting"`
	CleanupAuthorized      bool             `json:"cleanup_authorized"`
	ObservedLogical        Usage            `json:"observed_logical"`
	ObservedByClass        map[string]Usage `json:"observed_by_class"`
	ByProducerChannel      map[string]Usage `json:"by_producer_channel"`
	UnassignedCatalog      Usage            `json:"unassigned_catalog"`
	ChannelOverflowCatalog Usage            `json:"channel_overflow_catalog"`
	JobAssociatedMedia     Findings         `json:"job_associated_media"`
	UnknownEntries         int              `json:"unknown_entries"`
	NonRegularEntries      int              `json:"non_regular_entries"`
}

type inventoryProducer struct {
	kind, channel string
}

// Only a same-ID job with a known media-producing kind is an association.
// Neither the association nor a filename establishes a cleanup receipt.
func inventoryLookupProducer(ctx context.Context, store *jobs.Store, id string) (inventoryProducer, error) {
	j, err := store.Get(ctx, id)
	if errors.Is(err, jobs.ErrNotFound) {
		return inventoryProducer{}, nil
	}
	if err != nil {
		return inventoryProducer{}, err
	}
	switch j.Kind {
	case "media_download", "media_hls_download", "media_proxy", "multitrack_preview", "media_export", "composition_export", "chat_overlay", "multitrack_export", "multitrack_full_export":
		p := inventoryProducer{kind: j.Kind}
		if inventoryHexID(j.ChannelID) {
			p.channel = j.ChannelID
		}
		return p, nil
	default:
		return inventoryProducer{}, nil
	}
}

func inventoryHexID(id string) bool {
	if len(id) != 32 || id != strings.ToLower(id) {
		return false
	}
	_, err := hex.DecodeString(id)
	return err == nil
}

func inventoryRegisteredClass(role string, p inventoryProducer) string {
	switch role {
	case "source":
		if p.kind == "media_download" || p.kind == "media_hls_download" {
			return "registered_vod"
		}
		return "registered_source"
	case "render":
		return "registered_export"
	case "proxy":
		return "registered_proxy"
	case "preview":
		return "registered_preview"
	case "cover":
		return "registered_cover"
	default:
		return "registered_review"
	}
}

func (i *Inventory) observe(class string, size int64) error {
	if size < 0 || size > math.MaxInt64-i.ObservedLogical.Bytes {
		return ErrInventoryLimit
	}
	i.ObservedLogical.add(size)
	u := i.ObservedByClass[class]
	u.add(size)
	i.ObservedByClass[class] = u
	return nil
}

func isMediaFilename(name string) bool {
	ext := filepath.Ext(name)
	if _, ok := allowed[ext]; !ok {
		return false
	}
	return inventoryHexID(strings.TrimSuffix(name, ext))
}

// Inventory compares catalog rows to direct entries in the app-owned media
// root. It reads directory metadata only. Digests used for duplicate detection
// are the values recorded at registration. Transient files and directories are
// never followed. Examples contain only canonical identifier-shaped names;
// unregistered names, even if shaped like an app artifact, are candidates.
// Channel groups reflect the catalog's same-ID producer job, not references
// from projects or total channel consumption. Other roots (including chat,
// archives, render workspaces and protected credentials) are outside scope.
// This is a bounded observation, not an atomic snapshot or integrity/GC proof.
func (l *Library) Inventory(ctx context.Context) (Inventory, error) {
	ctx, cancel := context.WithTimeout(ctx, inventoryTimeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return Inventory{}, err
	}
	select {
	case l.slot <- struct{}{}:
		defer func() { <-l.slot }()
	default:
		return Inventory{}, ErrBusy
	}
	result := Inventory{
		ByType:  make(map[string]Usage),
		ByRole:  make(map[string]Usage),
		Missing: Findings{Examples: []string{}}, Changed: Findings{Examples: []string{}},
		Orphans: Findings{Examples: []string{}}, DuplicateCopies: DuplicateCopies{Examples: []Duplicate{}},
		Scope: "media_root_direct_entries", Accounting: "logical_metadata_only",
		ObservedByClass: make(map[string]Usage), ByProducerChannel: make(map[string]Usage),
		JobAssociatedMedia: Findings{Examples: []string{}},
	}
	type registeredEntry struct {
		id, class string
		size      int64
	}
	names := make(map[string]registeredEntry)
	type fingerprint struct {
		sum  string
		size int64
	}
	first := make(map[fingerprint]string)
	cursor := ""
	for {
		batch, next, err := l.Store.CatalogAssets(ctx, cursor, 200)
		if err != nil {
			return Inventory{}, err
		}
		for _, a := range batch {
			if err := ctx.Err(); err != nil {
				return Inventory{}, err
			}
			_, digestErr := hex.DecodeString(a.SHA256)
			if !isMediaFilename(a.Filename) || a.Filename[:32] != a.ID || a.Bytes < 1 || len(a.SHA256) != 64 || a.SHA256 != strings.ToLower(a.SHA256) || digestErr != nil {
				return Inventory{}, errors.New("invalid media catalog record")
			}
			if len(names) >= inventoryEntryLimit {
				return Inventory{}, ErrInventoryLimit
			}
			if a.Bytes > math.MaxInt64-result.Catalog.Bytes {
				return Inventory{}, ErrInventoryLimit
			}
			result.Catalog.add(a.Bytes)
			role := result.ByRole[a.Role]
			role.add(a.Bytes)
			result.ByRole[a.Role] = role
			mime := MediaType(a.Filename)
			group := result.ByType[mime]
			group.add(a.Bytes)
			result.ByType[mime] = group
			producer, err := inventoryLookupProducer(ctx, l.Store, a.ID)
			if err != nil {
				return Inventory{}, err
			}
			names[a.Filename] = registeredEntry{a.ID, inventoryRegisteredClass(a.Role, producer), a.Bytes}
			if producer.channel == "" {
				result.UnassignedCatalog.add(a.Bytes)
			} else if u, ok := result.ByProducerChannel[producer.channel]; ok || len(result.ByProducerChannel) < inventoryChannelLimit {
				u.add(a.Bytes)
				result.ByProducerChannel[producer.channel] = u
			} else {
				result.ChannelOverflowCatalog.add(a.Bytes)
			}
			key := fingerprint{a.SHA256, a.Bytes}
			if id, ok := first[key]; ok {
				result.DuplicateCopies.Count++
				result.DuplicateCopies.Bytes += a.Bytes
				if len(result.DuplicateCopies.Examples) < inventoryExampleLimit {
					result.DuplicateCopies.Examples = append(result.DuplicateCopies.Examples, Duplicate{a.ID, id})
				}
			} else {
				first[key] = a.ID
			}
		}
		if next == "" {
			break
		}
		cursor = next
	}

	dir, err := l.Root.Open(".")
	if err != nil {
		return Inventory{}, err
	}
	defer dir.Close()
	scanned := 0
	for {
		if err := ctx.Err(); err != nil {
			return Inventory{}, err
		}
		entries, err := dir.ReadDir(256)
		scanned += len(entries)
		if scanned > inventoryEntryLimit {
			return Inventory{}, ErrInventoryLimit
		}
		for _, entry := range entries {
			if err := ctx.Err(); err != nil {
				return Inventory{}, err
			}
			name := entry.Name()
			st, statErr := l.Root.Lstat(name)
			if statErr != nil {
				// An entry changed during observation. Never publish partial totals.
				return Inventory{}, statErr
			}
			if !st.Mode().IsRegular() {
				result.NonRegularEntries++
			}
			if a, ok := names[name]; ok {
				delete(names, name)
				if !st.Mode().IsRegular() {
					result.Changed.add(a.id)
					continue
				}
				if err := result.observe(a.class, st.Size()); err != nil {
					return Inventory{}, err
				}
				result.RegisteredDisk.add(st.Size())
				if st.Size() != a.size {
					result.Changed.add(a.id)
				}
				continue
			}
			if !st.Mode().IsRegular() {
				result.OtherEntries++
				result.UnknownEntries++
				continue
			}
			class := "unknown"
			switch {
			case checkpointArtifactName(name):
				class = "download_checkpoint_candidate"
				if strings.HasSuffix(name, ".part") {
					class = "download_part_candidate"
				}
				if err := result.observe(class, st.Size()); err != nil {
					return Inventory{}, err
				}
				result.CheckpointArtifacts.add(st.Size())
				continue
			case isMediaFilename(name):
				producer, err := inventoryLookupProducer(ctx, l.Store, name[:32])
				if err != nil {
					return Inventory{}, err
				}
				if producer.kind != "" {
					class = "job_associated_media_candidate"
					result.JobAssociatedMedia.add(name)
				} else {
					class = "orphan_media_candidate"
					result.Orphans.add(name)
				}
			case strings.HasSuffix(name, ".partial") && inventoryHexID(strings.TrimSuffix(name, ".partial")):
				class = "import_partial_candidate"
				result.OtherEntries++ // legacy count includes import partials
			default:
				result.OtherEntries++
				result.UnknownEntries++
			}
			if err := result.observe(class, st.Size()); err != nil {
				return Inventory{}, err
			}
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return Inventory{}, err
		}
	}
	// Entries not observed under their exact catalog names may be genuinely
	// missing, a case alias on Windows, or a concurrent change. A present alias
	// must not be counted twice or reported as a proven missing file.
	for name, a := range names {
		if err := ctx.Err(); err != nil {
			return Inventory{}, err
		}
		_, err := l.Root.Lstat(name)
		switch {
		case errors.Is(err, os.ErrNotExist):
			result.Missing.add(a.id)
		case err != nil:
			return Inventory{}, err
		default:
			result.Changed.add(a.id)
		}
	}
	if err := ctx.Err(); err != nil {
		return Inventory{}, err
	}
	sort.Strings(result.Missing.Examples)
	sort.Strings(result.Changed.Examples)
	sort.Strings(result.Orphans.Examples)
	sort.Strings(result.JobAssociatedMedia.Examples)
	return result, nil
}

// Count logical recovery artifact bytes separately; a published .part may
// be a hard link to a registered file, so this is not physical space usage.
func checkpointArtifactName(name string) bool {
	if !strings.HasPrefix(name, ".vod-") || len(name) < 37 {
		return false
	}
	id := name[5:37]
	if id != strings.ToLower(id) {
		return false
	}
	if _, err := hex.DecodeString(id); err != nil {
		return false
	}
	suffix := name[37:]
	return suffix == ".part" || suffix == ".checkpoint.json" || suffix == ".lock" || (strings.HasPrefix(suffix, ".checkpoint.json-") && strings.HasSuffix(suffix, ".tmp"))
}
