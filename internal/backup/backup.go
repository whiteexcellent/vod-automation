// Package backup creates and verifies offline, sanitized, application-owned
// data archives. It deliberately has no provider or network operations.
package backup

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/instance"
)

const (
	formatVersion          = 1
	policyVersion          = "offline-sanitized-v1"
	catalogPolicy          = "offline-catalog-v2"
	bufferSize             = 64 * 1024
	maxAssets              = 20000
	maxEntries             = maxAssets + 3
	maxOrphans             = 100000
	maxManifestBytes       = 4 * 1024 * 1024
	maxCentralBytes        = 8 * 1024 * 1024
	maxDBBytes       int64 = 4 << 30
	maxMediaBytes    int64 = 128 << 30
	maxTotalBytes    int64 = 512 << 30
)

type Entry struct {
	Path   string `json:"path"`
	Bytes  int64  `json:"bytes"`
	SHA256 string `json:"sha256"`
}
type OrphanReport struct {
	CanonicalNames []string `json:"canonical_names"`
	OtherEntries   int      `json:"other_entries"`
}
type Manifest struct {
	Version       int          `json:"version"`
	Policy        string       `json:"policy"`
	CreatedUTC    string       `json:"created_utc"`
	Files         []Entry      `json:"files"`
	Redactions    Redactions   `json:"redactions"`
	Orphans       OrphanReport `json:"orphan_media"`
	ExternalMedia []Entry      `json:"external_media,omitempty"`
}

func hexDigest(s string) bool {
	if len(s) != 64 || s != strings.ToLower(s) {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}
func canonicalMedia(s string) bool {
	ext := filepath.Ext(s)
	switch ext {
	case ".mp4", ".mkv", ".mov", ".webm", ".ts", ".mp3", ".m4a", ".wav", ".png", ".jpg", ".jpeg", ".webp":
	default:
		return false
	}
	id := strings.TrimSuffix(s, ext)
	if len(id) != 32 || id != strings.ToLower(id) {
		return false
	}
	_, err := hex.DecodeString(id)
	return err == nil
}
func entryLimit(path string) int64 {
	switch path {
	case "studio.sqlite", "chat.sqlite":
		return maxDBBytes
	default:
		if strings.HasPrefix(path, "media/") && canonicalMedia(strings.TrimPrefix(path, "media/")) {
			return maxMediaBytes
		}
		return 0
	}
}

func privateTemp() (string, error) {
	dir, err := existingPath(os.TempDir(), true)
	if err != nil {
		return "", err
	}
	return os.MkdirTemp(dir, "vod-maintenance-")
}

// Backup takes the same instance lock as Core. No source files are modified
// except creation of an empty core.lock if it did not exist. Raw database/WAL
// copies are private temporary files, never ZIP members. Ordinary failures
// remove them. A process crash can leave scratch data; see README.
func Backup(ctx context.Context, dataDir, archivePath string) (Manifest, error) {
	return backup(ctx, dataDir, archivePath, true)
}

// BackupCatalog preserves the catalog, projects and chat when media is
// stored separately. The manifest lists the files needed for playback.
func BackupCatalog(ctx context.Context, dataDir, archivePath string) (Manifest, error) {
	return backup(ctx, dataDir, archivePath, false)
}

func backup(ctx context.Context, dataDir, archivePath string, includeMedia bool) (Manifest, error) {
	var zero Manifest
	if ctx == nil {
		return zero, ErrPath
	}
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	data, err := existingPath(dataDir, true)
	if err != nil {
		return zero, err
	}
	dest, err := absentPath(archivePath)
	if err != nil {
		return zero, err
	}
	if inside(data, dest) {
		return zero, ErrPath
	}
	lock, err := acquireBackupLock(data)
	if err != nil {
		return zero, err
	}
	defer lock.Close()
	m, err := backupLocked(ctx, data, dest, includeMedia, nil)
	if err != nil {
		return zero, encryptedContextError(ctx, err)
	}
	return m, nil
}

func acquireBackupLock(data string) (*instance.Lock, error) {
	lockPath := filepath.Join(data, "core.lock")
	if f, e := openRegular(lockPath); e == nil {
		f.Close()
	} else if !errors.Is(e, os.ErrNotExist) {
		return nil, e
	}
	return instance.Acquire(data)
}

// Only clean up the exact operation-owned path. A successful publication
// removes the temporary name; a replacement subsequently created there is
// never ours to delete. Parent directories remain trusted as before.
func cleanupOwnedPath(path string, original os.FileInfo, directory bool) {
	if original == nil {
		return
	}
	st, err := os.Lstat(path)
	if err != nil || st.Mode()&os.ModeSymlink != 0 || !os.SameFile(original, st) {
		return
	}
	if directory {
		if st.IsDir() {
			_ = os.RemoveAll(path)
		}
	} else if st.Mode().IsRegular() {
		_ = os.Remove(path)
	}
}

// Caller holds the existing Core lock and has validated source/destination.
// Scheduled encryption retains that same lock beyond this private ZIP step.
func backupLocked(ctx context.Context, data, dest string, includeMedia bool, identity *snapshotIdentity) (Manifest, error) {
	var zero Manifest
	scratch, err := privateTemp()
	if err != nil {
		return zero, err
	}
	defer os.RemoveAll(scratch)
	if inside(data, scratch) {
		return zero, ErrPath
	}
	studio := filepath.Join(scratch, "studio.sqlite")
	_, red, err := snapshotDB(ctx, data, scratch, studio, "studio.sqlite", true, identity)
	if err != nil {
		return zero, err
	}
	catalog, err := verifyDB(ctx, studio, true, red)
	if err != nil {
		return zero, err
	}
	chat := filepath.Join(scratch, "chat.sqlite")
	chatPresent, _, err := snapshotDB(ctx, data, scratch, chat, "chat.sqlite", false, nil)
	if err != nil {
		return zero, err
	}
	media := filepath.Join(data, "media")
	orphans := OrphanReport{CanonicalNames: []string{}}
	if includeMedia {
		mediaExists, err := checkDirectory(media)
		if err != nil {
			return zero, err
		}
		if len(catalog) > 0 && !mediaExists {
			return zero, ErrIntegrity
		}
		if mediaExists {
			orphans, err = reportOrphans(ctx, media, catalog)
			if err != nil {
				return zero, err
			}
		}
	}
	tmp, err := os.CreateTemp(filepath.Dir(dest), ".vod-backup-*.part")
	if err != nil {
		return zero, err
	}
	tmpInfo, err := tmp.Stat()
	if err != nil {
		tmp.Close()
		return zero, err
	}
	defer cleanupOwnedPath(tmp.Name(), tmpInfo, false)
	defer tmp.Close()
	zw := zip.NewWriter(tmp)
	defer zw.Close()
	m := Manifest{Version: formatVersion, Policy: policyVersion, CreatedUTC: time.Now().UTC().Format(time.RFC3339Nano), Files: []Entry{}, Redactions: red, Orphans: orphans}
	if !includeMedia {
		m.Version, m.Policy = 2, catalogPolicy
	}
	var total int64
	add := func(source, path string, record *assetRecord) error {
		f, e := openRegular(source)
		if e != nil {
			if record != nil && errors.Is(e, os.ErrNotExist) {
				return ErrIntegrity
			}
			return e
		}
		defer f.Close()
		st, e := f.Stat()
		if e != nil {
			return e
		}
		size := st.Size()
		if size < 1 || size > entryLimit(path) || size > maxTotalBytes-total {
			return ErrLimit
		}
		if record != nil && size != record.Bytes {
			return ErrIntegrity
		}
		h := &zip.FileHeader{Name: path, Method: zip.Store}
		h.SetMode(0600)
		w, e := zw.CreateHeader(h)
		if e != nil {
			return e
		}
		digest := sha256.New()
		n, e := io.CopyBuffer(io.MultiWriter(w, digest), contextReader{ctx, io.LimitReader(f, size+1)}, make([]byte, bufferSize))
		if e != nil {
			return e
		}
		sum := hex.EncodeToString(digest.Sum(nil))
		if n != size || record != nil && sum != record.SHA256 {
			return ErrIntegrity
		}
		total += n
		m.Files = append(m.Files, Entry{Path: path, Bytes: n, SHA256: sum})
		return nil
	}
	if err = add(studio, "studio.sqlite", nil); err != nil {
		return zero, err
	}
	if chatPresent {
		if err = add(chat, "chat.sqlite", nil); err != nil {
			return zero, err
		}
	}
	for i := range catalog {
		a := &catalog[i]
		if !includeMedia {
			m.ExternalMedia = append(m.ExternalMedia, Entry{Path: "media/" + a.Filename, Bytes: a.Bytes, SHA256: a.SHA256})
			continue
		}
		if err = add(filepath.Join(media, a.Filename), "media/"+a.Filename, a); err != nil {
			return zero, err
		}
	}
	sort.Slice(m.Files, func(i, j int) bool { return m.Files[i].Path < m.Files[j].Path })
	raw, err := json.Marshal(m)
	if err != nil || len(raw) > maxManifestBytes {
		return zero, ErrLimit
	}
	h := &zip.FileHeader{Name: "manifest.json", Method: zip.Store}
	h.SetMode(0600)
	w, err := zw.CreateHeader(h)
	if err != nil {
		return zero, err
	}
	if _, err = w.Write(raw); err != nil {
		return zero, err
	}
	if err = zw.Close(); err != nil {
		return zero, err
	}
	if err = tmp.Sync(); err != nil {
		return zero, err
	}
	if err = tmp.Close(); err != nil {
		return zero, err
	}
	// Reopen the finished archive, checking the ZIP CRC, manifest SHA256,
	// database integrity, queue safety and asset catalog before publication.
	check, err := os.MkdirTemp(scratch, "verify-")
	if err != nil {
		return zero, err
	}
	var zipProof *[sha256.Size]byte
	if identity != nil {
		zipProof = &identity.verifiedZIP
	}
	got, err := verifyArchiveWithDigest(ctx, tmp.Name(), check, false, zipProof)
	if err != nil {
		return zero, err
	}
	if err = ctx.Err(); err != nil {
		return zero, err
	}
	if err = publishNoReplace(tmp.Name(), dest); err != nil {
		if _, e := os.Lstat(dest); e == nil {
			return zero, ErrExists
		}
		return zero, err
	}
	return got, nil
}

func reportOrphans(ctx context.Context, media string, catalog []assetRecord) (OrphanReport, error) {
	out := OrphanReport{CanonicalNames: []string{}}
	known := make(map[string]bool, len(catalog))
	for _, a := range catalog {
		known[a.Filename] = true
	}
	f, err := os.Open(media)
	if err != nil {
		return out, err
	}
	defer f.Close()
	count := 0
	for {
		if err = ctx.Err(); err != nil {
			return out, err
		}
		entries, e := f.ReadDir(256)
		for _, entry := range entries {
			name := entry.Name()
			if known[name] {
				continue
			}
			count++
			if count > maxOrphans {
				return out, ErrLimit
			}
			// Unknown filenames may themselves carry secrets; report a
			// count without copying or reading their contents.
			if canonicalMedia(name) && len(out.CanonicalNames) < maxAssets {
				out.CanonicalNames = append(out.CanonicalNames, name)
			} else {
				out.OtherEntries++
			}
		}
		if e == io.EOF {
			break
		}
		if e != nil {
			return out, e
		}
	}
	sort.Strings(out.CanonicalNames)
	return out, nil
}

// Verify validates the complete archive and checks its clean SQLite catalog
// and restore safety. It never starts Core and never extracts media to disk.
func Verify(ctx context.Context, archivePath string) (Manifest, error) {
	var zero Manifest
	if ctx == nil {
		return zero, ErrPath
	}
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	archive, err := existingPath(archivePath, false)
	if err != nil {
		return zero, err
	}
	stage, err := privateTemp()
	if err != nil {
		return zero, err
	}
	defer os.RemoveAll(stage)
	m, err := verifyArchive(ctx, archive, stage, false)
	if err != nil {
		return zero, encryptedContextError(ctx, err)
	}
	return m, nil
}

// Restore verifies all bytes into a private sibling staging directory. The
// destination must not exist. A native no-replace rename publishes the entire
// verified directory; neither merge nor overwrite is supported.
func Restore(ctx context.Context, archivePath, dataDir string) (Manifest, error) {
	return RestoreWithMedia(ctx, archivePath, dataDir, "")
}

// RestoreWithMedia optionally fills a catalog backup from a separate media
// directory. Every external file must match before the new directory is published.
func RestoreWithMedia(ctx context.Context, archivePath, dataDir, mediaDir string) (Manifest, error) {
	var zero Manifest
	if ctx == nil {
		return zero, ErrPath
	}
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	dest, err := absentPath(dataDir)
	if err != nil {
		return zero, err
	}
	archive, err := existingPath(archivePath, false)
	if err != nil {
		return zero, err
	}
	stage, err := os.MkdirTemp(filepath.Dir(dest), ".vod-restore-")
	if err != nil {
		return zero, err
	}
	stageDir, err := os.Open(stage)
	if err != nil {
		return zero, err
	}
	stageInfo, err := stageDir.Stat()
	closeErr := stageDir.Close()
	if err != nil {
		return zero, err
	}
	if closeErr != nil {
		return zero, closeErr
	}
	defer cleanupOwnedPath(stage, stageInfo, true)
	m, err := verifyArchive(ctx, archive, stage, true)
	if err != nil {
		return zero, encryptedContextError(ctx, err)
	}
	if mediaDir != "" {
		if m.Policy != catalogPolicy {
			return zero, errors.New("external media requires a metadata-only backup")
		}
		source, err := existingPath(mediaDir, true)
		if err != nil {
			return zero, err
		}
		var total int64
		for _, e := range m.Files {
			total += e.Bytes
		}
		for _, e := range m.ExternalMedia {
			if e.Bytes > maxTotalBytes-total {
				return zero, ErrLimit
			}
			total += e.Bytes
			f, err := openRegular(filepath.Join(source, filepath.Base(e.Path)))
			if err != nil {
				return zero, err
			}
			err = copyVerified(ctx, f, e, filepath.Join(stage, filepath.FromSlash(e.Path)))
			f.Close()
			if err != nil {
				return zero, err
			}
		}
	}
	if err = ctx.Err(); err != nil {
		return zero, err
	}
	if err = publishNoReplace(stage, dest); err != nil {
		if _, e := os.Lstat(dest); e == nil {
			return zero, ErrExists
		}
		return zero, err
	}
	return m, nil
}

func parseManifest(raw []byte) (Manifest, error) {
	var m Manifest
	if len(raw) == 0 || len(raw) > maxManifestBytes {
		return m, ErrLimit
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if d.Decode(&m) != nil || d.Decode(new(any)) != io.EOF {
		return m, ErrArchive
	}
	// Own format is canonical compact JSON. Re-encoding rejects duplicates,
	// unknown fields, alternate spellings and hidden trailing documents.
	canonical, err := json.Marshal(m)
	if err != nil || !bytes.Equal(raw, canonical) {
		return m, ErrArchive
	}
	switch {
	case m.Version == formatVersion && m.Policy == policyVersion && len(m.ExternalMedia) == 0:
	case m.Version == 2 && m.Policy == catalogPolicy && len(m.ExternalMedia) <= maxAssets && len(m.Orphans.CanonicalNames) == 0 && m.Orphans.OtherEntries == 0:
	default:
		return m, ErrArchive
	}
	if len(m.Files) < 1 || len(m.Files) > maxAssets+2 {
		return m, ErrArchive
	}
	if _, err = time.Parse(time.RFC3339Nano, m.CreatedUTC); err != nil || !strings.HasSuffix(m.CreatedUTC, "Z") {
		return m, ErrArchive
	}
	r := m.Redactions
	if r.Jobs < 0 || r.NeedsReview < 0 || r.NeedsReview > r.Jobs || r.Accounts < 0 || r.Workflows < 0 || r.Settings < 0 || !validBudgetRedactions(r) {
		return m, ErrArchive
	}
	var total int64
	last := ""
	studio := false
	for _, e := range m.Files {
		limit := entryLimit(e.Path)
		if m.Policy == catalogPolicy && strings.HasPrefix(e.Path, "media/") {
			return m, ErrArchive
		}
		if limit == 0 || e.Path <= last || e.Bytes < 1 || e.Bytes > limit || e.Bytes > maxTotalBytes-total || !hexDigest(e.SHA256) {
			return m, ErrArchive
		}
		if e.Path == "studio.sqlite" {
			studio = true
		}
		last = e.Path
		total += e.Bytes
	}
	if !studio || m.Orphans.OtherEntries < 0 || m.Orphans.OtherEntries > maxOrphans || len(m.Orphans.CanonicalNames) > maxAssets || len(m.Orphans.CanonicalNames) > maxOrphans-m.Orphans.OtherEntries {
		return m, ErrArchive
	}
	if m.Orphans.CanonicalNames == nil {
		return m, ErrArchive
	}
	last = ""
	for _, name := range m.Orphans.CanonicalNames {
		if name <= last || !canonicalMedia(name) {
			return m, ErrArchive
		}
		last = name
	}
	return m, nil
}

func verifyArchive(ctx context.Context, path, stage string, restore bool) (Manifest, error) {
	return verifyArchiveWithDigest(ctx, path, stage, restore, nil)
}

// Scheduled publication additionally binds the verified canonical manifest to
// a whole-ZIP digest from the same private file handle. Legacy verification
// does not incur this extra read.
func verifyArchiveWithDigest(ctx context.Context, path, stage string, restore bool, digest *[sha256.Size]byte) (Manifest, error) {
	var zero Manifest
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	f, err := openRegular(path)
	if err != nil {
		return zero, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return zero, err
	}
	if st.Size() < 22 || st.Size() > maxTotalBytes+maxManifestBytes+64*1024*1024 {
		return zero, ErrLimit
	}
	finish := func(m Manifest) (Manifest, error) {
		if err := ctx.Err(); err != nil {
			return zero, err
		}
		if digest == nil {
			return m, nil
		}
		if _, e := f.Seek(0, io.SeekStart); e != nil {
			return zero, e
		}
		h := sha256.New()
		n, e := io.CopyBuffer(h, contextReader{ctx, io.LimitReader(f, st.Size()+1)}, make([]byte, bufferSize))
		if e != nil {
			return zero, e
		}
		after, e := f.Stat()
		if e != nil || n != st.Size() || !os.SameFile(st, after) || after.Size() != st.Size() || !after.ModTime().Equal(st.ModTime()) {
			return zero, ErrIntegrity
		}
		copy(digest[:], h.Sum(nil))
		return m, nil
	}
	count, central, err := preflightZIP(f, st.Size())
	if err != nil {
		return zero, err
	}
	zr, err := zip.NewReader(f, st.Size())
	if err != nil || len(zr.File) != count || len(zr.File) > maxEntries {
		return zero, ErrArchive
	}
	entries := make(map[string]*zip.File, len(zr.File))
	for _, z := range zr.File {
		limit := entryLimit(z.Name)
		if z.Name == "manifest.json" {
			limit = maxManifestBytes
		}
		if limit == 0 || !z.Mode().IsRegular() || z.Method != zip.Store || z.Flags&1 != 0 || z.Comment != "" || z.UncompressedSize64 < 1 || z.UncompressedSize64 > uint64(limit) || z.UncompressedSize64 != z.CompressedSize64 {
			return zero, ErrArchive
		}
		if _, ok := entries[z.Name]; ok {
			return zero, ErrArchive
		}
		offset, e := z.DataOffset()
		if e != nil || offset < 0 || offset > central || z.CompressedSize64 > uint64(central-offset) {
			return zero, ErrArchive
		}
		entries[z.Name] = z
	}
	mz := entries["manifest.json"]
	if mz == nil {
		return zero, ErrArchive
	}
	rd, err := mz.Open()
	if err != nil {
		return zero, ErrArchive
	}
	raw, err := io.ReadAll(contextReader{ctx, io.LimitReader(rd, maxManifestBytes+1)})
	closeErr := rd.Close()
	if err != nil || closeErr != nil || uint64(len(raw)) != mz.UncompressedSize64 {
		return zero, ErrArchive
	}
	m, err := parseManifest(raw)
	if err != nil {
		return zero, err
	}
	if len(entries) != len(m.Files)+1 {
		return zero, ErrArchive
	}
	if restore {
		if err = os.Mkdir(filepath.Join(stage, "media"), 0700); err != nil {
			return zero, err
		}
	}
	for _, e := range m.Files {
		z := entries[e.Path]
		if z == nil || z.UncompressedSize64 != uint64(e.Bytes) {
			return zero, ErrArchive
		}
		dest := ""
		if restore || e.Path == "studio.sqlite" || e.Path == "chat.sqlite" {
			dest = filepath.Join(stage, filepath.FromSlash(e.Path))
		}
		if err = verifyEntry(ctx, z, e, dest); err != nil {
			return zero, err
		}
	}
	assets, err := verifyDB(ctx, filepath.Join(stage, "studio.sqlite"), true, m.Redactions)
	if err != nil {
		return zero, err
	}
	if entries["chat.sqlite"] != nil {
		if _, err = verifyDB(ctx, filepath.Join(stage, "chat.sqlite"), false, Redactions{}); err != nil {
			return zero, err
		}
	}
	if m.Policy == catalogPolicy {
		if len(m.ExternalMedia) != len(assets) {
			return zero, ErrIntegrity
		}
		for i, a := range assets {
			if m.ExternalMedia[i] != (Entry{Path: "media/" + a.Filename, Bytes: a.Bytes, SHA256: a.SHA256}) {
				return zero, ErrIntegrity
			}
		}
		return finish(m)
	}
	nMedia := 0
	byPath := make(map[string]Entry, len(m.Files))
	for _, e := range m.Files {
		byPath[e.Path] = e
		if strings.HasPrefix(e.Path, "media/") {
			nMedia++
		}
	}
	if nMedia != len(assets) {
		return zero, ErrIntegrity
	}
	for _, a := range assets {
		e, ok := byPath["media/"+a.Filename]
		if !ok || e.Bytes != a.Bytes || e.SHA256 != a.SHA256 {
			return zero, ErrIntegrity
		}
	}
	for _, name := range m.Orphans.CanonicalNames {
		if _, ok := byPath["media/"+name]; ok {
			return zero, ErrArchive
		}
	}
	return finish(m)
}

func verifyEntry(ctx context.Context, z *zip.File, e Entry, dest string) error {
	r, err := z.Open()
	if err != nil {
		return ErrArchive
	}
	defer r.Close()
	return copyVerified(ctx, r, e, dest)
}

func copyVerified(ctx context.Context, r io.Reader, e Entry, dest string) error {
	hash := sha256.New()
	var w io.Writer = hash
	var out *os.File
	if dest != "" {
		var err error
		out, err = os.OpenFile(dest, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			return err
		}
		defer out.Close()
		w = io.MultiWriter(hash, out)
	}
	n, err := io.CopyBuffer(w, contextReader{ctx, io.LimitReader(r, e.Bytes+1)}, make([]byte, bufferSize))
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// Preserve disk I/O errors; bad ZIP CRC is an integrity failure.
		if errors.Is(err, zip.ErrChecksum) {
			return ErrIntegrity
		}
		return err
	}
	if n != e.Bytes || hex.EncodeToString(hash.Sum(nil)) != e.SHA256 {
		return ErrIntegrity
	}
	if out != nil {
		if err = out.Sync(); err != nil {
			return err
		}
		if err = out.Close(); err != nil {
			return err
		}
	}
	return nil
}
