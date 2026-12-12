package remote

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sync/atomic"
)

// The resumable data plane is separate from the original 8 MiB JSON
// protocol. Payloads live in private files; SQLite stores only receipts.
// No listener, dispatcher, automatic retry or garbage collection is enabled
// by constructing this receiver.
const (
	ResumableChunkBytes          = 1 << 20
	MaxResumableFileBytes  int64 = 32 << 30
	MaxResumableTotalBytes int64 = 128 << 30
	maxResumableRecords          = 16
)

type ResumableArtifactConfig struct {
	// An existing, dedicated application-owned directory, never a shared
	// download directory. Do not modify or expose its files to consumers.
	Directory     string
	MaxFileBytes  int64
	MaxTotalBytes int64
	// Minimum physical free space retained on the stage volume.
	// Zero still checks capacity for reserved and appended bytes.
	MinFreeBytes int64
}

type ResumableArtifactStatus struct {
	JobID    string `json:"job_id"`
	Scope    string `json:"scope"`
	DeviceID string `json:"device_id"`
	Size     int64  `json:"size"`
	SHA256   string `json:"sha256"`
	Received int64  `json:"received"`
	// PrefixProof binds the ordered acknowledged chunk digests, offsets and
	// lengths. It is NOT the SHA256 of the raw prefix or a completion claim.
	PrefixProof string `json:"prefix_proof"`
	Sealed      bool   `json:"sealed"`
}

type ResumableArtifactAppendRequest struct {
	ArtifactLease
	Offset int64
	SHA256 string
	Data   []byte
}

type ResumableArtifacts struct {
	s           *Coordinator
	root        *os.Root
	cfg         ResumableArtifactConfig
	verifySlots chan struct{}
	closed      atomic.Bool
}

const resumableMarker = ".vod-resumable-store"

var emptyPrefixProof = resumableDigest(nil)

func resumableDigest(data []byte) string {
	h := sha256.Sum256(data)
	return hex.EncodeToString(h[:])
}

// Stable version-2 receipt chain: SHA256(previous raw digest || offset BE64
// || length BE64 || chunk raw digest), starting with SHA256(empty).
func nextPrefixProof(previous string, offset, length int64, digest string) string {
	var input [80]byte
	_, _ = hex.Decode(input[:32], []byte(previous))
	binary.BigEndian.PutUint64(input[32:40], uint64(offset))
	binary.BigEndian.PutUint64(input[40:48], uint64(length))
	_, _ = hex.Decode(input[48:], []byte(digest))
	return resumableDigest(input[:])
}

func resumableLength(size, offset int64) int64 {
	if offset < 0 || offset >= size || offset%ResumableChunkBytes != 0 {
		return 0
	}
	return min(int64(ResumableChunkBytes), size-offset)
}

// ResumableSourceDigests hashes exactly the declared source bytes and the
// stable v2 receipt chain in one bounded streaming pass. The caller must
// separately check the source's size and identity before and after reading.
func ResumableSourceDigests(ctx context.Context, source io.ReaderAt, size int64) (string, string, error) {
	if ctx == nil || source == nil || size <= 0 || size > MaxResumableFileBytes {
		return "", "", ErrInvalid
	}
	h := sha256.New()
	prefix := emptyPrefixProof
	buf := make([]byte, ResumableChunkBytes)
	for off := int64(0); off < size; {
		if err := ctx.Err(); err != nil {
			return "", "", err
		}
		n := resumableLength(size, off)
		part := buf[:int(n)]
		if count, err := source.ReadAt(part, off); err != nil || count != len(part) {
			return "", "", ErrConflict
		}
		_, _ = h.Write(part)
		prefix = nextPrefixProof(prefix, off, n, resumableDigest(part))
		off += n
	}
	return hex.EncodeToString(h.Sum(nil)), prefix, ctx.Err()
}

func validResumableStatus(a ResumableArtifactStatus) bool {
	return validToken(a.JobID) && identifier.MatchString(a.Scope) && validToken(a.DeviceID) &&
		a.Size > 0 && a.Size <= MaxResumableFileBytes && artifactSHA.MatchString(a.SHA256) &&
		a.Received >= 0 && a.Received <= a.Size && (a.Received == a.Size || a.Received%ResumableChunkBytes == 0) &&
		artifactSHA.MatchString(a.PrefixProof) && (a.Received != 0 || a.PrefixProof == emptyPrefixProof) &&
		(!a.Sealed || a.Received == a.Size)
}

// OpenResumableArtifacts explicitly opts a dedicated coordinator into the
// v2 protocol. The directory is bound to this DB by a persistent random
// marker. An interrupted initial pairing may need explicit local recovery;
// an existing unpaired directory is never silently adopted.
func OpenResumableArtifacts(ctx context.Context, s *Coordinator, cfg ResumableArtifactConfig) (*ResumableArtifacts, error) {
	if s == nil || !filepath.IsAbs(cfg.Directory) || cfg.MaxFileBytes <= 0 ||
		cfg.MaxFileBytes > MaxResumableFileBytes || cfg.MaxTotalBytes < cfg.MaxFileBytes ||
		cfg.MaxTotalBytes > MaxResumableTotalBytes || cfg.MinFreeBytes < 0 {
		return nil, ErrInvalid
	}
	root, err := openDirectoryRoot(cfg.Directory)
	if err != nil {
		return nil, err
	}
	r := &ResumableArtifacts{s: s, root: root, cfg: cfg, verifySlots: make(chan struct{}, 1)}
	if err = r.initialize(ctx); err != nil {
		_ = root.Close()
		return nil, err
	}
	if !s.resumableReady.CompareAndSwap(false, true) {
		_ = root.Close()
		return nil, ErrUnavailable
	}
	return r, nil
}

// Close after all handlers and local operations have stopped.
func (r *ResumableArtifacts) Close() error {
	if !r.closed.CompareAndSwap(false, true) {
		return nil
	}
	r.s.resumableReady.Store(false)
	return r.root.Close()
}

func (r *ResumableArtifacts) initialize(ctx context.Context) error {
	_, err := transact(ctx, r.s, func(tx *sql.Tx, now int64) (bool, error) {
		if _, err := tx.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS resumable_artifact_store(
 id INTEGER PRIMARY KEY CHECK(id=1), token TEXT NOT NULL, max_file_bytes INTEGER NOT NULL, max_total_bytes INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS resumable_artifacts(
 job_id TEXT PRIMARY KEY, scope TEXT NOT NULL, max_bytes INTEGER NOT NULL CHECK(max_bytes BETWEEN 1 AND 34359738368),
 device_id TEXT NOT NULL DEFAULT '', fence_hash BLOB, size INTEGER NOT NULL DEFAULT 0 CHECK(size BETWEEN 0 AND max_bytes),
 sha256 TEXT NOT NULL DEFAULT '', received INTEGER NOT NULL DEFAULT 0 CHECK(received BETWEEN 0 AND size),
 prefix_proof TEXT NOT NULL DEFAULT '', sealed INTEGER NOT NULL DEFAULT 0 CHECK(sealed IN (0,1)));
CREATE TABLE IF NOT EXISTS resumable_artifact_receipts(
 job_id TEXT NOT NULL, offset INTEGER NOT NULL CHECK(offset>=0),
 length INTEGER NOT NULL CHECK(length BETWEEN 1 AND 1048576), sha256 TEXT NOT NULL,
 PRIMARY KEY(job_id,offset));`); err != nil {
			return false, err
		}
		var token string
		var maxFile, maxTotal int64
		err := tx.QueryRowContext(ctx, "SELECT token,max_file_bytes,max_total_bytes FROM resumable_artifact_store WHERE id=1").Scan(&token, &maxFile, &maxTotal)
		if err == nil {
			if maxFile != r.cfg.MaxFileBytes || maxTotal != r.cfg.MaxTotalBytes {
				return false, fmt.Errorf("resumable store limits changed: %w", ErrUnavailable)
			}
			f, e := openRegular(r.root, resumableMarker)
			if e != nil {
				return false, fmt.Errorf("resumable store marker: %w", ErrUnavailable)
			}
			defer f.Close()
			raw, e := io.ReadAll(io.LimitReader(f, 44))
			if e != nil || !validToken(token) || string(raw) != token {
				return false, fmt.Errorf("resumable store mismatch: %w", ErrUnavailable)
			}
			return true, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return false, err
		}
		// A new pairing starts in an empty dedicated directory. Listing only
		// one entry avoids unbounded allocation from a misconfigured root.
		dir, err := r.root.Open(".")
		if err != nil {
			return false, err
		}
		names, e := dir.Readdirnames(1)
		_ = dir.Close()
		if len(names) != 0 || !errors.Is(e, io.EOF) {
			return false, fmt.Errorf("resumable store directory not empty: %w", ErrUnavailable)
		}
		token, err = randomToken()
		if err != nil {
			return false, err
		}
		f, err := r.root.OpenFile(resumableMarker, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if err != nil {
			return false, err
		}
		n, err := f.WriteString(token)
		if err == nil && n != len(token) {
			err = io.ErrShortWrite
		}
		if err == nil {
			err = f.Sync()
		}
		closeErr := f.Close()
		if err != nil {
			return false, err
		}
		if closeErr != nil {
			return false, closeErr
		}
		_, err = tx.ExecContext(ctx, "INSERT INTO resumable_artifact_store(id,token,max_file_bytes,max_total_bytes) VALUES(1,?,?,?)", token, r.cfg.MaxFileBytes, r.cfg.MaxTotalBytes)
		return err == nil, err
	})
	return err
}

func openRegular(root *os.Root, name string) (*os.File, error) {
	info, err := root.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, ErrConflict
	}
	f, err := root.Open(name)
	if err != nil {
		return nil, err
	}
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() || !os.SameFile(info, st) {
		_ = f.Close()
		return nil, ErrConflict
	}
	return f, nil
}

func resumableStage(jobID string) string { return "stage-" + resumableDigest([]byte(jobID)) }

// Authorize is a local administrative permit for a queued, allowed download
// job. Reservations are never reclaimed automatically, including on expiry.
func (r *ResumableArtifacts) Authorize(ctx context.Context, jobID string) error {
	if r == nil || r.closed.Load() || !validToken(jobID) {
		return ErrInvalid
	}
	if r.s.transferAdmissionDenied(ctx) {
		return ErrConflict
	}
	_, err := transact(ctx, r.s, func(tx *sql.Tx, now int64) (bool, error) {
		j, err := scanJob(tx.QueryRowContext(ctx, "SELECT "+jobCols+" FROM remote_jobs WHERE id=?", jobID))
		if err != nil {
			return false, err
		}
		if j.State != StateQueued || !r.s.kinds[j.Kind] || (j.Kind != "media_download" && j.Kind != "media_hls_download") {
			return false, ErrConflict
		}
		if err = pinQueuedRemotePayload(ctx, tx, j); err != nil {
			return false, err
		}
		var existing, count int
		if err = tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM resumable_artifacts WHERE job_id=? AND scope=?)", j.ID, j.Scope).Scan(&existing); err != nil {
			return false, err
		}
		if existing != 0 {
			return true, nil
		}
		if err = tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM resumable_artifacts").Scan(&count); err != nil {
			return false, err
		}
		if count >= maxResumableRecords {
			return false, ErrConflict
		}
		_, err = tx.ExecContext(ctx, "INSERT INTO resumable_artifacts(job_id,scope,max_bytes) VALUES(?,?,?)", j.ID, j.Scope, r.cfg.MaxFileBytes)
		return err == nil, err
	})
	return err
}

type resumableRecord struct {
	ResumableArtifactStatus
	maxBytes int64
	fence    []byte
}

const resumableCols = "a.job_id,a.scope,a.device_id,a.size,a.sha256,a.received,a.prefix_proof,a.sealed,a.max_bytes,a.fence_hash"

func scanResumable(row scanner) (resumableRecord, error) {
	var a resumableRecord
	err := row.Scan(&a.JobID, &a.Scope, &a.DeviceID, &a.Size, &a.SHA256, &a.Received, &a.PrefixProof, &a.Sealed, &a.maxBytes, &a.fence)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrConflict
	}
	return a, err
}

func (r *ResumableArtifacts) active(ctx context.Context, tx *sql.Tx, now int64, bearer string, l ArtifactLease) (resumableRecord, Job, error) {
	d, err := authenticate(ctx, tx, bearer, now)
	if err != nil {
		return resumableRecord{}, Job{}, err
	}
	if _, err = expire(ctx, tx, now); err != nil {
		return resumableRecord{}, Job{}, err
	}
	j, err := scanJob(tx.QueryRowContext(ctx, "SELECT "+jobCols+" FROM remote_jobs WHERE id=? AND scope=? AND owner_id=? AND fence_hash=? AND state='leased' AND lease_until_ms>?", l.JobID, d.Scope, d.ID, hashToken(l.Fence), now))
	if errors.Is(err, ErrNotFound) {
		err = ErrConflict
	}
	if err != nil {
		return resumableRecord{}, Job{}, err
	}
	if !r.s.kinds[j.Kind] || (j.Kind != "media_download" && j.Kind != "media_hls_download") {
		return resumableRecord{}, Job{}, ErrConflict
	}
	if err = r.s.checkPayloadFence(ctx, tx, j, l.PayloadSHA256, true); err != nil {
		return resumableRecord{}, Job{}, err
	}
	a, err := scanResumable(tx.QueryRowContext(ctx, "SELECT "+resumableCols+" FROM resumable_artifacts a WHERE a.job_id=? AND a.scope=?", j.ID, j.Scope))
	if err != nil {
		return resumableRecord{}, Job{}, err
	}
	if a.Size != 0 && (!validResumableStatus(a.ResumableArtifactStatus) || a.DeviceID != d.ID ||
		!bytes.Equal(a.fence, hashToken(l.Fence)) || a.Size > min(a.maxBytes, r.cfg.MaxFileBytes)) {
		return resumableRecord{}, Job{}, ErrConflict
	}
	return a, j, nil
}

// A crash after file Sync but before the SQL commit may leave at most one
// unacknowledged chunk (possibly partial). Never silently skip it.
func (r *ResumableArtifacts) stageSize(a ResumableArtifactStatus) (int64, error) {
	info, err := r.root.Lstat(resumableStage(a.JobID))
	if errors.Is(err, os.ErrNotExist) && a.Received == 0 {
		return 0, nil
	}
	if err != nil || !info.Mode().IsRegular() || info.Size() < a.Received ||
		info.Size() > min(a.Size, a.Received+ResumableChunkBytes) {
		return 0, ErrConflict
	}
	return info.Size(), nil
}

// Check the bounded receipt ledger independently of the file. A corrupt,
// missing or extra receipt is a conflict even if the final file digest
// happens to be correct.
func verifyResumableReceipts(ctx context.Context, tx *sql.Tx, a ResumableArtifactStatus) error {
	rows, err := tx.QueryContext(ctx, "SELECT offset,length,sha256 FROM resumable_artifact_receipts WHERE job_id=? ORDER BY offset LIMIT ?", a.JobID, (a.Received+ResumableChunkBytes-1)/ResumableChunkBytes+1)
	if err != nil {
		return err
	}
	defer rows.Close()
	var total int64
	prefix := emptyPrefixProof
	for rows.Next() {
		var off, length int64
		var digest string
		if err = rows.Scan(&off, &length, &digest); err != nil {
			return err
		}
		if off != total || length <= 0 || length != resumableLength(a.Size, off) || length > a.Received-total || !artifactSHA.MatchString(digest) {
			return ErrConflict
		}
		prefix = nextPrefixProof(prefix, off, length, digest)
		total += length
	}
	if err = rows.Err(); err != nil {
		return err
	}
	if total != a.Received || prefix != a.PrefixProof {
		return ErrConflict
	}
	return nil
}

// openDirectoryRoot snapshots the opened directory's file identity, then
// verifies the path before and after opening the operational root. OpenRoot
// follows its initial path; the Lstat checks reject a symlink installed during
// the open sequence. The snapshot comes from a handle because Windows Lstat
// metadata resolves its file ID lazily and cannot survive a rename.
func openDirectoryRoot(path string) (*os.Root, error) {
	snapshot, err := os.OpenRoot(path)
	if err != nil {
		return nil, err
	}
	expected, err := snapshot.Stat(".")
	closeErr := snapshot.Close()
	if err != nil {
		return nil, err
	}
	if closeErr != nil {
		return nil, closeErr
	}
	return openDirectoryRootFromInfo(path, expected)
}

func openDirectoryRootFromInfo(path string, expected os.FileInfo) (*os.Root, error) {
	if expected == nil || !expected.IsDir() {
		return nil, ErrInvalid
	}
	current, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !current.IsDir() || current.Mode()&os.ModeSymlink != 0 || !os.SameFile(expected, current) {
		return nil, ErrConflict
	}
	root, err := os.OpenRoot(path)
	if err != nil {
		return nil, err
	}
	actual, err := root.Stat(".")
	if err != nil {
		_ = root.Close()
		return nil, err
	}
	current, err = os.Lstat(path)
	if err != nil {
		_ = root.Close()
		return nil, err
	}
	if !actual.IsDir() || !current.IsDir() || current.Mode()&os.ModeSymlink != 0 ||
		!os.SameFile(expected, actual) || !os.SameFile(expected, current) {
		_ = root.Close()
		return nil, ErrConflict
	}
	return root, nil
}

func (r *ResumableArtifacts) Begin(ctx context.Context, bearer string, req ArtifactBeginRequest) (ResumableArtifactStatus, error) {
	if !validToken(bearer) {
		return ResumableArtifactStatus{}, ErrUnauthorized
	}
	if !validArtifactLease(req.ArtifactLease) || req.Size <= 0 || req.Size > r.cfg.MaxFileBytes || !artifactSHA.MatchString(req.SHA256) {
		return ResumableArtifactStatus{}, ErrInvalid
	}
	if r.s.transferAdmissionDenied(ctx) {
		return ResumableArtifactStatus{}, ErrConflict
	}
	return transact(ctx, r.s, func(tx *sql.Tx, now int64) (ResumableArtifactStatus, error) {
		a, j, err := r.active(ctx, tx, now, bearer, req.ArtifactLease)
		if err != nil {
			return ResumableArtifactStatus{}, err
		}
		if a.Size != 0 {
			if a.Size != req.Size || a.SHA256 != req.SHA256 {
				return ResumableArtifactStatus{}, ErrConflict
			}
			if _, err = r.stageSize(a.ResumableArtifactStatus); err != nil {
				return ResumableArtifactStatus{}, err
			}
			if err = verifyResumableReceipts(ctx, tx, a.ResumableArtifactStatus); err != nil {
				return ResumableArtifactStatus{}, err
			}
			return a.ResumableArtifactStatus, r.s.stillLive(j, now)
		}
		var reserved int64
		if err = tx.QueryRowContext(ctx, "SELECT COALESCE(SUM(size),0) FROM resumable_artifacts").Scan(&reserved); err != nil {
			return ResumableArtifactStatus{}, err
		}
		if req.Size > a.maxBytes || reserved < 0 || reserved > r.cfg.MaxTotalBytes-req.Size {
			return ResumableArtifactStatus{}, ErrConflict
		}
		// Include all previously reserved but unacknowledged bytes. Extra
		// uncommitted chunks make this estimate conservative, not unsafe.
		var remaining int64
		if err = tx.QueryRowContext(ctx, "SELECT COALESCE(SUM(size-received),0) FROM resumable_artifacts").Scan(&remaining); err != nil {
			return ResumableArtifactStatus{}, err
		}
		if remaining < 0 || remaining > reserved {
			return ResumableArtifactStatus{}, ErrConflict
		}
		if err = r.checkStageSpace(ctx, remaining+req.Size); err != nil {
			return ResumableArtifactStatus{}, err
		}
		if _, e := r.root.Lstat(resumableStage(j.ID)); !errors.Is(e, os.ErrNotExist) {
			return ResumableArtifactStatus{}, ErrConflict
		}
		if err = r.s.stillLive(j, now); err != nil {
			return ResumableArtifactStatus{}, err
		}
		_, err = tx.ExecContext(ctx, "UPDATE resumable_artifacts SET size=?,sha256=?,device_id=?,fence_hash=?,prefix_proof=? WHERE job_id=?", req.Size, req.SHA256, j.OwnerID, hashToken(req.Fence), emptyPrefixProof, j.ID)
		if err != nil {
			return ResumableArtifactStatus{}, err
		}
		if err = r.s.mutationStillLive(j, now); err != nil {
			return ResumableArtifactStatus{}, err
		}
		return ResumableArtifactStatus{JobID: j.ID, Scope: j.Scope, DeviceID: j.OwnerID, Size: req.Size, SHA256: req.SHA256, PrefixProof: emptyPrefixProof}, nil
	})
}

func (r *ResumableArtifacts) Append(ctx context.Context, bearer string, req ResumableArtifactAppendRequest) (ResumableArtifactStatus, error) {
	if !validToken(bearer) {
		return ResumableArtifactStatus{}, ErrUnauthorized
	}
	if !validArtifactLease(req.ArtifactLease) || req.Offset < 0 || req.Offset >= MaxResumableFileBytes ||
		req.Offset%ResumableChunkBytes != 0 || len(req.Data) == 0 || len(req.Data) > ResumableChunkBytes ||
		!artifactSHA.MatchString(req.SHA256) || resumableDigest(req.Data) != req.SHA256 {
		return ResumableArtifactStatus{}, ErrInvalid
	}
	if r.s.transferAdmissionDenied(ctx) {
		return ResumableArtifactStatus{}, ErrConflict
	}
	return transact(ctx, r.s, func(tx *sql.Tx, now int64) (ResumableArtifactStatus, error) {
		a, j, err := r.active(ctx, tx, now, bearer, req.ArtifactLease)
		if err != nil {
			return ResumableArtifactStatus{}, err
		}
		if a.Size == 0 || int64(len(req.Data)) != resumableLength(a.Size, req.Offset) || req.Offset > a.Received {
			return ResumableArtifactStatus{}, ErrConflict
		}
		size, err := r.stageSize(a.ResumableArtifactStatus)
		if err != nil {
			return ResumableArtifactStatus{}, err
		}
		name := resumableStage(a.JobID)
		if req.Offset < a.Received {
			var old string
			var length int64
			err = tx.QueryRowContext(ctx, "SELECT length,sha256 FROM resumable_artifact_receipts WHERE job_id=? AND offset=?", a.JobID, req.Offset).Scan(&length, &old)
			if err != nil || length != int64(len(req.Data)) || old != req.SHA256 {
				return ResumableArtifactStatus{}, ErrConflict
			}
			f, e := openRegular(r.root, name)
			if e != nil {
				return ResumableArtifactStatus{}, e
			}
			defer f.Close()
			existing := make([]byte, len(req.Data))
			if _, e = f.ReadAt(existing, req.Offset); e != nil || !bytes.Equal(existing, req.Data) {
				return ResumableArtifactStatus{}, ErrConflict
			}
			return a.ResumableArtifactStatus, r.s.stillLive(j, now)
		}
		if a.Sealed {
			return ResumableArtifactStatus{}, ErrConflict
		}
		if err = r.s.stillLive(j, now); err != nil {
			return ResumableArtifactStatus{}, err
		}
		// Serialize disk append and receipt update with the coordinator's
		// existing writer lock. Only one bounded chunk can be unacknowledged.
		if err = r.checkStageSpace(ctx, int64(len(req.Data))); err != nil {
			return ResumableArtifactStatus{}, err
		}
		info, e := r.root.Lstat(name)
		var f *os.File
		if errors.Is(e, os.ErrNotExist) && a.Received == 0 {
			f, err = r.root.OpenFile(name, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0600)
		} else if e == nil && info.Mode().IsRegular() {
			f, err = r.root.OpenFile(name, os.O_RDWR, 0600)
		} else {
			return ResumableArtifactStatus{}, ErrConflict
		}
		if err != nil {
			return ResumableArtifactStatus{}, err
		}
		defer f.Close()
		st, e := f.Stat()
		if e != nil || !st.Mode().IsRegular() || st.Size() != size || (info != nil && !os.SameFile(info, st)) {
			return ResumableArtifactStatus{}, ErrConflict
		}
		if extra := size - a.Received; extra > 0 {
			existing := make([]byte, int(extra))
			if _, e = f.ReadAt(existing, a.Received); e != nil || !bytes.Equal(existing, req.Data[:int(extra)]) {
				return ResumableArtifactStatus{}, ErrConflict
			}
		}
		// Existing uncommitted bytes have been compared. Rewriting the
		// same chunk is safe even after a lost response or interrupted Sync.
		n, err := f.WriteAt(req.Data, req.Offset)
		if err != nil {
			return ResumableArtifactStatus{}, err
		}
		if n != len(req.Data) {
			return ResumableArtifactStatus{}, io.ErrShortWrite
		}
		if err = f.Sync(); err != nil {
			return ResumableArtifactStatus{}, err
		}
		if err = ctx.Err(); err != nil {
			return ResumableArtifactStatus{}, err
		}
		if _, err = tx.ExecContext(ctx, "INSERT INTO resumable_artifact_receipts(job_id,offset,length,sha256) VALUES(?,?,?,?)", a.JobID, req.Offset, len(req.Data), req.SHA256); err != nil {
			return ResumableArtifactStatus{}, err
		}
		a.Received += int64(len(req.Data))
		a.PrefixProof = nextPrefixProof(a.PrefixProof, req.Offset, int64(len(req.Data)), req.SHA256)
		if _, err = tx.ExecContext(ctx, "UPDATE resumable_artifacts SET received=?,prefix_proof=? WHERE job_id=?", a.Received, a.PrefixProof, a.JobID); err != nil {
			return ResumableArtifactStatus{}, err
		}
		if err = r.s.mutationStillLive(j, now); err != nil {
			return ResumableArtifactStatus{}, err
		}
		return a.ResumableArtifactStatus, nil
	})
}

// Verify complete file bytes and the receipt chain with constant memory.
// The source is immutable through this protocol once Received == Size.
func verifyResumableFile(ctx context.Context, f *os.File, a ResumableArtifactStatus, w io.Writer) error {
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() || st.Size() != a.Size {
		return ErrConflict
	}
	h := sha256.New()
	prefix := emptyPrefixProof
	buf := make([]byte, ResumableChunkBytes)
	for off := int64(0); off < a.Size; {
		if err = ctx.Err(); err != nil {
			return err
		}
		n := resumableLength(a.Size, off)
		part := buf[:int(n)]
		if _, err = f.ReadAt(part, off); err != nil {
			return ErrConflict
		}
		_, _ = h.Write(part)
		prefix = nextPrefixProof(prefix, off, n, resumableDigest(part))
		if w != nil {
			written, e := w.Write(part)
			if e != nil {
				return e
			}
			if written != len(part) {
				return io.ErrShortWrite
			}
		}
		off += n
	}
	after, err := f.Stat()
	if err != nil || !sameResumableFile(st, after) || hex.EncodeToString(h.Sum(nil)) != a.SHA256 || prefix != a.PrefixProof {
		return ErrConflict
	}
	return ctx.Err()
}

func sameResumableFile(before, after os.FileInfo) bool {
	return before != nil && after != nil && before.Mode().IsRegular() && after.Mode().IsRegular() &&
		os.SameFile(before, after) && before.Size() == after.Size() && before.ModTime().Equal(after.ModTime())
}

func (r *ResumableArtifacts) acquireVerify() bool {
	select {
	case r.verifySlots <- struct{}{}:
		return true
	default:
		return false
	}
}

// Seal verifies the entire staged file outside the SQLite writer lock, then
// checks the same live lease and unchanged manifest again before committing.
// Repeated seal calls reverify the file, even after an acknowledgement loss.
func (r *ResumableArtifacts) Seal(ctx context.Context, bearer string, l ArtifactLease) (ResumableArtifactStatus, error) {
	return r.seal(ctx, bearer, l, nil)
}

// afterVerify is a local fault-injection seam, never exposed by the protocol.
func (r *ResumableArtifacts) seal(ctx context.Context, bearer string, l ArtifactLease, afterVerify func()) (ResumableArtifactStatus, error) {
	if !validToken(bearer) {
		return ResumableArtifactStatus{}, ErrUnauthorized
	}
	if !validArtifactLease(l) {
		return ResumableArtifactStatus{}, ErrInvalid
	}
	if r.s.transferAdmissionDenied(ctx) {
		return ResumableArtifactStatus{}, ErrConflict
	}
	if !r.acquireVerify() {
		return ResumableArtifactStatus{}, ErrUnavailable
	}
	defer func() { <-r.verifySlots }()
	a, err := transact(ctx, r.s, func(tx *sql.Tx, now int64) (ResumableArtifactStatus, error) {
		a, j, e := r.active(ctx, tx, now, bearer, l)
		if e != nil {
			return ResumableArtifactStatus{}, e
		}
		if a.Size == 0 || a.Received != a.Size {
			return ResumableArtifactStatus{}, ErrConflict
		}
		if e = verifyResumableReceipts(ctx, tx, a.ResumableArtifactStatus); e != nil {
			return ResumableArtifactStatus{}, e
		}
		return a.ResumableArtifactStatus, r.s.stillLive(j, now)
	})
	if err != nil {
		return ResumableArtifactStatus{}, err
	}
	f, err := openRegular(r.root, resumableStage(a.JobID))
	if err != nil {
		return ResumableArtifactStatus{}, err
	}
	defer f.Close()
	verified, err := f.Stat()
	if err != nil {
		return ResumableArtifactStatus{}, err
	}
	if err = verifyResumableFile(ctx, f, a, nil); err != nil {
		return ResumableArtifactStatus{}, err
	}
	if afterVerify != nil {
		afterVerify()
	}
	return transact(ctx, r.s, func(tx *sql.Tx, now int64) (ResumableArtifactStatus, error) {
		current, j, e := r.active(ctx, tx, now, bearer, l)
		if e != nil {
			return ResumableArtifactStatus{}, e
		}
		if current.ResumableArtifactStatus != a {
			return ResumableArtifactStatus{}, ErrConflict
		}
		if e = verifyResumableReceipts(ctx, tx, a); e != nil {
			return ResumableArtifactStatus{}, e
		}
		// The bytes just hashed must still be the stage named by the store.
		// Capture identity from the open handle, not lazy path metadata.
		named, e := r.root.Lstat(resumableStage(a.JobID))
		if e != nil || !sameResumableFile(verified, named) {
			return ResumableArtifactStatus{}, ErrConflict
		}
		opened, e := f.Stat()
		if e != nil || !sameResumableFile(verified, opened) {
			return ResumableArtifactStatus{}, ErrConflict
		}
		if e = r.s.stillLive(j, now); e != nil {
			return ResumableArtifactStatus{}, e
		}
		if !a.Sealed {
			if _, e = tx.ExecContext(ctx, "UPDATE resumable_artifacts SET sealed=1 WHERE job_id=?", a.JobID); e != nil {
				return ResumableArtifactStatus{}, e
			}
			if e = r.s.mutationStillLive(j, now); e != nil {
				return ResumableArtifactStatus{}, e
			}
			a.Sealed = true
		}
		return a, nil
	})
}

func (r *ResumableArtifacts) published(ctx context.Context, scope, jobID string, requirePin bool) (ResumableArtifactStatus, error) {
	return transact(ctx, r.s, func(tx *sql.Tx, now int64) (ResumableArtifactStatus, error) {
		a, e := scanResumable(tx.QueryRowContext(ctx, "SELECT "+resumableCols+" FROM resumable_artifacts a JOIN remote_jobs j ON j.id=a.job_id AND j.scope=a.scope AND j.owner_id=a.device_id AND j.fence_hash=a.fence_hash WHERE a.job_id=? AND a.scope=? AND a.sealed=1 AND j.state='succeeded' AND j.agent_finished=1", jobID, scope))
		if e != nil {
			return ResumableArtifactStatus{}, e
		}
		if !validResumableStatus(a.ResumableArtifactStatus) || a.Size > r.cfg.MaxFileBytes || a.Size > a.maxBytes {
			return ResumableArtifactStatus{}, ErrConflict
		}
		j, e := scanJob(tx.QueryRowContext(ctx, "SELECT "+jobCols+" FROM remote_jobs WHERE id=? AND scope=?", jobID, scope))
		if e != nil {
			return ResumableArtifactStatus{}, e
		}
		pinErr := checkPinnedRemotePayload(ctx, tx, j, j.PayloadSHA256)
		if requirePin && pinErr != nil {
			if errors.Is(pinErr, errPayloadPinMissing) {
				return ResumableArtifactStatus{}, ErrConflict
			}
			return ResumableArtifactStatus{}, pinErr
		}
		if !requirePin && pinErr != nil && !errors.Is(pinErr, errPayloadPinMissing) {
			return ResumableArtifactStatus{}, pinErr
		}
		// The legacy local Authorize API allows metadata-only payloads. For
		// actual opt-in jobs, require the exact terminal proof and source cap.
		var marker struct {
			Resumable bool `json:"resumable"`
		}
		if json.Unmarshal(j.Payload, &marker) != nil {
			return ResumableArtifactStatus{}, ErrConflict
		}
		if marker.Resumable {
			limit, ok := optedInDownload(j)
			var result ResumableJobResult
			if !ok || limit != a.maxBytes || j.Reason != "" ||
				decode(j.Result, &result, "device_id", "local_result", "artifact_location", "local_state", "payload_sha256") != nil ||
				result.DeviceID != j.OwnerID || result.Location != "coordinator_sealed" || result.State != StateSucceeded || result.LocalResult != a.ResumableArtifactStatus {
				return ResumableArtifactStatus{}, ErrConflict
			}
			if requirePin && result.PayloadSHA256 != j.PayloadSHA256 {
				return ResumableArtifactStatus{}, ErrConflict
			}
			if !requirePin && ((pinErr == nil && result.PayloadSHA256 != j.PayloadSHA256) || (errors.Is(pinErr, errPayloadPinMissing) && result.PayloadSHA256 != "")) {
				return ResumableArtifactStatus{}, ErrConflict
			}
		}
		if e = verifyResumableReceipts(ctx, tx, a.ResumableArtifactStatus); e != nil {
			return ResumableArtifactStatus{}, e
		}
		return a.ResumableArtifactStatus, nil
	})
}

// Publish copies verified bytes to an explicit, private local destination.
// The caller budgets an additional Size bytes there and registers the media
// separately. A deterministic staging name bounds interrupted publication
// leftovers to one file per job/directory; existing staging files require
// local inspection/recovery. A pre-existing final file is never overwritten.
func (r *ResumableArtifacts) Publish(ctx context.Context, scope, jobID, directory string) (ResumableArtifactStatus, error) {
	return r.publishNamed(ctx, scope, jobID, directory, jobID+".artifact")
}

var assetPublicationName = regexp.MustCompile(`^[0-9a-f]{32}\.(mp4|mkv|mov|webm|ts)$`)

// PublishAsset permits a trusted local caller to choose a deterministic
// application media filename, without permitting arbitrary paths or overwrite.
func (r *ResumableArtifacts) PublishAsset(ctx context.Context, scope, jobID, directory, filename string) (ResumableArtifactStatus, error) {
	if !assetPublicationName.MatchString(filename) {
		return ResumableArtifactStatus{}, ErrInvalid
	}
	return r.publishNamed(ctx, scope, jobID, directory, filename)
}

func (r *ResumableArtifacts) publishNamed(ctx context.Context, scope, jobID, directory, final string) (ResumableArtifactStatus, error) {
	if !identifier.MatchString(scope) || !validToken(jobID) || !filepath.IsAbs(directory) {
		return ResumableArtifactStatus{}, ErrInvalid
	}
	if !r.acquireVerify() {
		return ResumableArtifactStatus{}, ErrUnavailable
	}
	defer func() { <-r.verifySlots }()
	a, err := r.published(ctx, scope, jobID, true)
	if err != nil {
		return ResumableArtifactStatus{}, err
	}
	root, err := openDirectoryRoot(directory)
	if err != nil {
		return ResumableArtifactStatus{}, err
	}
	defer root.Close()
	stageDir, err := r.root.Stat(".")
	if err != nil {
		return ResumableArtifactStatus{}, err
	}
	destDir, err := root.Stat(".")
	if err != nil || os.SameFile(stageDir, destDir) {
		return ResumableArtifactStatus{}, ErrInvalid
	}
	if _, e := root.Lstat(final); e == nil {
		// Idempotent local finalization only for exact existing bytes.
		f, e := openRegular(root, final)
		if e != nil {
			return ResumableArtifactStatus{}, e
		}
		defer f.Close()
		if e = verifyResumableFile(ctx, f, a, nil); e != nil {
			return ResumableArtifactStatus{}, e
		}
		return a, nil
	} else if !errors.Is(e, os.ErrNotExist) {
		return ResumableArtifactStatus{}, e
	}
	source, err := openRegular(r.root, resumableStage(jobID))
	if err != nil {
		return ResumableArtifactStatus{}, err
	}
	defer source.Close()
	tmp := ".resumable-" + resumableDigest([]byte(jobID)) + ".tmp"
	f, err := root.OpenFile(tmp, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return ResumableArtifactStatus{}, err
	}
	defer func() { _ = f.Close(); _ = root.Remove(tmp) }()
	if err = verifyResumableFile(ctx, source, a, f); err != nil {
		return ResumableArtifactStatus{}, err
	}
	if err = f.Sync(); err != nil {
		return ResumableArtifactStatus{}, err
	}
	if err = verifyResumableFile(ctx, f, a, nil); err != nil {
		return ResumableArtifactStatus{}, err
	}
	if err = f.Close(); err != nil {
		return ResumableArtifactStatus{}, err
	}
	if err = ctx.Err(); err != nil {
		return ResumableArtifactStatus{}, err
	}
	if err = root.Link(tmp, final); err != nil {
		return ResumableArtifactStatus{}, err
	}
	return a, nil
}
