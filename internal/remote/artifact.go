package remote

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
)

// Artifact transfers are deliberately a SMALL-file protocol. The existing
// bounded JSON transport can carry a 48 KiB binary chunk without changing
// its body limit. Large VODs require a different, separately reviewed data
// plane. Limits count reserved logical bytes, not SQLite/WAL disk usage.
const (
	ArtifactChunkBytes = 48 << 10
	MaxArtifactBytes   = 8 << 20
	MaxArtifactTotal   = 32 << 20
	maxArtifactRecords = 64
)

type ArtifactConfig struct {
	MaxFileBytes  int64
	MaxTotalBytes int64
}

func (c ArtifactConfig) valid() bool {
	return c.MaxFileBytes > 0 && c.MaxFileBytes <= MaxArtifactBytes && c.MaxTotalBytes >= c.MaxFileBytes && c.MaxTotalBytes <= MaxArtifactTotal
}

var artifactSHA = regexp.MustCompile(`^[0-9a-f]{64}$`)

// All remote operations require the exact live job lease, in addition to the
// bearer. Scope comes exclusively from the authenticated device and job.
type ArtifactLease struct {
	JobID         string `json:"job_id"`
	Fence         string `json:"fence"`
	PayloadSHA256 string `json:"payload_sha256"`
}

type ArtifactBeginRequest struct {
	ArtifactLease
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

type ArtifactAppendRequest struct {
	ArtifactLease
	Offset int64  `json:"offset"`
	Data   []byte `json:"data"`
}

type ArtifactReadRequest struct {
	ArtifactLease
	Offset int64 `json:"offset"`
}

type ArtifactStatus struct {
	JobID    string `json:"job_id"`
	Scope    string `json:"scope"`
	DeviceID string `json:"device_id"`
	Size     int64  `json:"size"`
	SHA256   string `json:"sha256"`
	Received int64  `json:"received"`
	Sealed   bool   `json:"sealed"`
}

type ArtifactChunk struct {
	Status ArtifactStatus `json:"status"`
	Offset int64          `json:"offset"`
	Data   []byte         `json:"data"`
}

func validArtifactLease(l ArtifactLease) bool {
	return validToken(l.JobID) && validToken(l.Fence) && artifactSHA.MatchString(l.PayloadSHA256)
}
func validArtifactStatus(a ArtifactStatus) bool {
	return validToken(a.JobID) && identifier.MatchString(a.Scope) && validToken(a.DeviceID) && a.Size > 0 && a.Size <= MaxArtifactBytes && artifactSHA.MatchString(a.SHA256) && a.Received >= 0 && a.Received <= a.Size && (a.Received == a.Size || a.Received%ArtifactChunkBytes == 0) && (!a.Sealed || a.Received == a.Size)
}

// This additive schema is created only when explicitly enabled. There is no
// automatic deletion or replay of abandoned transfers; reservations persist
// across restart and limit disk growth from repeated failed uploads.
func (s *Coordinator) initializeArtifacts(ctx context.Context) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS remote_artifacts (
 job_id TEXT PRIMARY KEY, scope TEXT NOT NULL, max_bytes INTEGER NOT NULL CHECK(max_bytes BETWEEN 1 AND 8388608),
 device_id TEXT NOT NULL DEFAULT '', fence_hash BLOB, size INTEGER NOT NULL DEFAULT 0 CHECK(size BETWEEN 0 AND max_bytes),
 sha256 TEXT NOT NULL DEFAULT '', received INTEGER NOT NULL DEFAULT 0 CHECK(received BETWEEN 0 AND size),
 sealed INTEGER NOT NULL DEFAULT 0 CHECK(sealed IN (0,1)));
CREATE TABLE IF NOT EXISTS remote_artifact_chunks (
 job_id TEXT NOT NULL, offset INTEGER NOT NULL CHECK(offset>=0), data BLOB NOT NULL CHECK(length(data) BETWEEN 1 AND 49152),
 PRIMARY KEY(job_id,offset));`); err != nil {
		return err
	}
	return tx.Commit()
}

// AuthorizeArtifact is a trusted local administrative opt-in for one queued
// download job. It neither starts a transfer nor changes job state. Existing
// jobs and callers without this permission keep metadata-only semantics.
func (s *Coordinator) AuthorizeArtifact(ctx context.Context, jobID string) error {
	if s.artifacts == nil {
		return ErrNotFound
	}
	if !validToken(jobID) {
		return ErrInvalid
	}
	if s.transferAdmissionDenied(ctx) {
		return ErrConflict
	}
	_, err := transact(ctx, s, func(tx *sql.Tx, now int64) (bool, error) {
		j, e := scanJob(tx.QueryRowContext(ctx, "SELECT "+jobCols+" FROM remote_jobs WHERE id=?", jobID))
		if e != nil {
			return false, e
		}
		if j.State != StateQueued || !s.kinds[j.Kind] || (j.Kind != "media_download" && j.Kind != "media_hls_download") {
			return false, ErrConflict
		}
			if e = pinQueuedRemotePayload(ctx, tx, j); e != nil {
			return false, e
		}
		var existing int
		if e = tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM remote_artifacts WHERE job_id=? AND scope=?)", j.ID, j.Scope).Scan(&existing); e != nil {
			return false, e
		}
		if existing != 0 {
			return true, nil
		}
		var count int
		if e = tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM remote_artifacts").Scan(&count); e != nil {
			return false, e
		}
		if count >= maxArtifactRecords {
			return false, ErrConflict
		}
		_, e = tx.ExecContext(ctx, "INSERT INTO remote_artifacts(job_id,scope,max_bytes) VALUES(?,?,?)", j.ID, j.Scope, s.artifacts.MaxFileBytes)
		return e == nil, e
	})
	return err
}

type artifactRecord struct {
	ArtifactStatus
	maxBytes int64
	fence    []byte
}

func scanArtifact(row scanner) (artifactRecord, error) {
	var a artifactRecord
	err := row.Scan(&a.JobID, &a.Scope, &a.DeviceID, &a.Size, &a.SHA256, &a.Received, &a.Sealed, &a.maxBytes, &a.fence)
	if errors.Is(err, sql.ErrNoRows) {
		return a, ErrConflict
	}
	return a, err
}

const artifactCols = "a.job_id,a.scope,a.device_id,a.size,a.sha256,a.received,a.sealed,a.max_bytes,a.fence_hash"

func (s *Coordinator) activeArtifact(ctx context.Context, tx *sql.Tx, now int64, bearer string, l ArtifactLease) (artifactRecord, Job, error) {
	var zero artifactRecord
	d, err := authenticate(ctx, tx, bearer, now)
	if err != nil {
		return zero, Job{}, err
	}
	if _, err = expire(ctx, tx, now); err != nil {
		return zero, Job{}, err
	}
	j, err := scanJob(tx.QueryRowContext(ctx, "SELECT "+jobCols+" FROM remote_jobs WHERE id=? AND scope=? AND owner_id=? AND fence_hash=? AND state='leased' AND lease_until_ms>?", l.JobID, d.Scope, d.ID, hashToken(l.Fence), now))
	if errors.Is(err, ErrNotFound) {
		return zero, Job{}, ErrConflict
	}
	if err != nil {
		return zero, Job{}, err
	}
	if !s.kinds[j.Kind] || (j.Kind != "media_download" && j.Kind != "media_hls_download") {
		return zero, Job{}, ErrConflict
	}
	if err = s.checkPayloadFence(ctx, tx, j, l.PayloadSHA256, true); err != nil {
		return zero, Job{}, err
	}
	a, err := scanArtifact(tx.QueryRowContext(ctx, "SELECT "+artifactCols+" FROM remote_artifacts a WHERE a.job_id=? AND a.scope=?", j.ID, j.Scope))
	if err != nil {
		return zero, Job{}, err
	}
	if a.Size != 0 && (!validArtifactStatus(a.ArtifactStatus) || a.DeviceID != d.ID || !bytes.Equal(a.fence, hashToken(l.Fence)) || a.Size > min(a.maxBytes, s.artifacts.MaxFileBytes)) {
		return zero, Job{}, ErrConflict
	}
	return a, j, nil
}

func (s *Coordinator) stillLive(j Job, started int64) error {
	now := s.now().UnixMilli()
	if now < started || now >= j.LeaseUntilMS {
		return ErrConflict
	}
	return nil
}

// A logical conflict commits deliberate expiry/auth bookkeeping in transact.
// After staging a mutation we must instead return a non-logical error so a
// late lease loss rolls back every artifact write in that transaction.
func (s *Coordinator) mutationStillLive(j Job, started int64) error {
	if s.stillLive(j, started) != nil {
		return fmt.Errorf("artifact mutation lost lease: %w", ErrUnavailable)
	}
	return nil
}

// BeginArtifact reserves the entire declared size before accepting any data.
// Repeating exactly the same manifest reports the durable resume offset; a
// changed size/hash never resets or overwrites existing data.
func (s *Coordinator) BeginArtifact(ctx context.Context, bearer string, req ArtifactBeginRequest) (ArtifactStatus, error) {
	if s.artifacts == nil {
		return ArtifactStatus{}, ErrNotFound
	}
	if !validArtifactLease(req.ArtifactLease) || req.Size <= 0 || req.Size > s.artifacts.MaxFileBytes || !artifactSHA.MatchString(req.SHA256) {
		return ArtifactStatus{}, ErrInvalid
	}
	if s.transferAdmissionDenied(ctx) {
		return ArtifactStatus{}, ErrConflict
	}
	return transact(ctx, s, func(tx *sql.Tx, now int64) (ArtifactStatus, error) {
		a, j, err := s.activeArtifact(ctx, tx, now, bearer, req.ArtifactLease)
		if err != nil {
			return ArtifactStatus{}, err
		}
		if a.Size != 0 {
			if a.Size != req.Size || a.SHA256 != req.SHA256 {
				return ArtifactStatus{}, ErrConflict
			}
			if err = s.stillLive(j, now); err != nil {
				return ArtifactStatus{}, err
			}
			return a.ArtifactStatus, nil
		}
		var reserved int64
		if err = tx.QueryRowContext(ctx, "SELECT COALESCE(SUM(size),0) FROM remote_artifacts").Scan(&reserved); err != nil {
			return ArtifactStatus{}, err
		}
		if req.Size > a.maxBytes || reserved < 0 || reserved > s.artifacts.MaxTotalBytes-req.Size {
			return ArtifactStatus{}, ErrConflict
		}
		if err = s.stillLive(j, now); err != nil {
			return ArtifactStatus{}, err
		}
		_, err = tx.ExecContext(ctx, "UPDATE remote_artifacts SET size=?,sha256=?,device_id=?,fence_hash=? WHERE job_id=?", req.Size, req.SHA256, j.OwnerID, hashToken(req.Fence), j.ID)
		if err != nil {
			return ArtifactStatus{}, err
		}
		if err = s.mutationStillLive(j, now); err != nil {
			return ArtifactStatus{}, err
		}
		return ArtifactStatus{JobID: j.ID, Scope: j.Scope, DeviceID: j.OwnerID, Size: req.Size, SHA256: req.SHA256}, nil
	})
}

func chunkLength(size, offset int64) int64 {
	if offset < 0 || offset >= size || offset%ArtifactChunkBytes != 0 {
		return 0
	}
	return min(int64(ArtifactChunkBytes), size-offset)
}

// AppendArtifact accepts exact sequential chunks and exact duplicate chunks
// after a lost response. The bytes and acknowledged offset commit together.
func (s *Coordinator) AppendArtifact(ctx context.Context, bearer string, req ArtifactAppendRequest) (ArtifactStatus, error) {
	if s.artifacts == nil {
		return ArtifactStatus{}, ErrNotFound
	}
	if !validArtifactLease(req.ArtifactLease) || req.Offset < 0 || req.Offset%ArtifactChunkBytes != 0 || len(req.Data) == 0 || len(req.Data) > ArtifactChunkBytes {
		return ArtifactStatus{}, ErrInvalid
	}
	if s.transferAdmissionDenied(ctx) {
		return ArtifactStatus{}, ErrConflict
	}
	return transact(ctx, s, func(tx *sql.Tx, now int64) (ArtifactStatus, error) {
		a, j, err := s.activeArtifact(ctx, tx, now, bearer, req.ArtifactLease)
		if err != nil {
			return ArtifactStatus{}, err
		}
		if a.Size == 0 || int64(len(req.Data)) != chunkLength(a.Size, req.Offset) || req.Offset > a.Received {
			return ArtifactStatus{}, ErrConflict
		}
		if req.Offset < a.Received {
			var old []byte
			if err = tx.QueryRowContext(ctx, "SELECT data FROM remote_artifact_chunks WHERE job_id=? AND offset=?", a.JobID, req.Offset).Scan(&old); err != nil {
				return ArtifactStatus{}, err
			}
			if !bytes.Equal(old, req.Data) {
				return ArtifactStatus{}, ErrConflict
			}
			if err = s.stillLive(j, now); err != nil {
				return ArtifactStatus{}, err
			}
			return a.ArtifactStatus, nil
		}
		if a.Sealed {
			return ArtifactStatus{}, ErrConflict
		}
		if err = s.stillLive(j, now); err != nil {
			return ArtifactStatus{}, err
		}
		if _, err = tx.ExecContext(ctx, "INSERT INTO remote_artifact_chunks(job_id,offset,data) VALUES(?,?,?)", a.JobID, req.Offset, req.Data); err != nil {
			return ArtifactStatus{}, err
		}
		a.Received += int64(len(req.Data))
		_, err = tx.ExecContext(ctx, "UPDATE remote_artifacts SET received=? WHERE job_id=?", a.Received, a.JobID)
		if err != nil {
			return ArtifactStatus{}, err
		}
		if err = s.mutationStillLive(j, now); err != nil {
			return ArtifactStatus{}, err
		}
		return a.ArtifactStatus, nil
	})
}

// verifyArtifact streams one bounded chunk at a time and verifies the exact
// size, contiguous offsets and SHA256 before publication. No caller-supplied
// file names, commands or paths enter the wire protocol.
func verifyArtifact(ctx context.Context, tx *sql.Tx, a ArtifactStatus) error {
	rows, err := tx.QueryContext(ctx, "SELECT offset,data FROM remote_artifact_chunks WHERE job_id=? ORDER BY offset", a.JobID)
	if err != nil {
		return err
	}
	defer rows.Close()
	h := sha256.New()
	var total int64
	for rows.Next() {
		var off int64
		var data []byte
		if err = rows.Scan(&off, &data); err != nil {
			return err
		}
		if off != total || len(data) == 0 || int64(len(data)) != chunkLength(a.Size, off) {
			return ErrConflict
		}
		_, _ = h.Write(data)
		total += int64(len(data))
	}
	if err = rows.Err(); err != nil {
		return err
	}
	if total != a.Size || hex.EncodeToString(h.Sum(nil)) != a.SHA256 {
		return ErrConflict
	}
	return nil
}

// SealArtifact atomically publishes verified bytes in SQLite. Remote readers
// must still hold the exact live lease. Local readers additionally require a
// successful terminal job; a seal never completes a job on the agent's behalf.
func (s *Coordinator) SealArtifact(ctx context.Context, bearer string, req ArtifactLease) (ArtifactStatus, error) {
	if s.artifacts == nil {
		return ArtifactStatus{}, ErrNotFound
	}
	if !validArtifactLease(req) {
		return ArtifactStatus{}, ErrInvalid
	}
	if s.transferAdmissionDenied(ctx) {
		return ArtifactStatus{}, ErrConflict
	}
	return transact(ctx, s, func(tx *sql.Tx, now int64) (ArtifactStatus, error) {
		a, j, err := s.activeArtifact(ctx, tx, now, bearer, req)
		if err != nil {
			return ArtifactStatus{}, err
		}
		if a.Size == 0 || a.Received != a.Size {
			return ArtifactStatus{}, ErrConflict
		}
		if !a.Sealed {
			if err = verifyArtifact(ctx, tx, a.ArtifactStatus); err != nil {
				return ArtifactStatus{}, err
			}
		}
		if err = s.stillLive(j, now); err != nil {
			return ArtifactStatus{}, err
		}
		if !a.Sealed {
			_, err = tx.ExecContext(ctx, "UPDATE remote_artifacts SET sealed=1 WHERE job_id=?", a.JobID)
			if err != nil {
				return ArtifactStatus{}, err
			}
			if err = s.mutationStillLive(j, now); err != nil {
				return ArtifactStatus{}, err
			}
			a.Sealed = true
		}
		return a.ArtifactStatus, nil
	})
}

func readArtifactChunk(ctx context.Context, tx *sql.Tx, a ArtifactStatus, offset int64) (ArtifactChunk, error) {
	if !a.Sealed || chunkLength(a.Size, offset) == 0 {
		return ArtifactChunk{}, ErrConflict
	}
	var data []byte
	if err := tx.QueryRowContext(ctx, "SELECT data FROM remote_artifact_chunks WHERE job_id=? AND offset=?", a.JobID, offset).Scan(&data); err != nil {
		return ArtifactChunk{}, err
	}
	if int64(len(data)) != chunkLength(a.Size, offset) {
		return ArtifactChunk{}, ErrConflict
	}
	return ArtifactChunk{Status: a, Offset: offset, Data: data}, nil
}

// ReadArtifactChunk permits bounded verified readback only by the uploading
// device under the same still-active lease. Other devices, even in the same
// scope, cannot download this artifact. This is not cross-agent file sharing.
func (s *Coordinator) ReadArtifactChunk(ctx context.Context, bearer string, req ArtifactReadRequest) (ArtifactChunk, error) {
	if s.artifacts == nil {
		return ArtifactChunk{}, ErrNotFound
	}
	if !validArtifactLease(req.ArtifactLease) || req.Offset < 0 || req.Offset%ArtifactChunkBytes != 0 {
		return ArtifactChunk{}, ErrInvalid
	}
	if s.transferAdmissionDenied(ctx) {
		return ArtifactChunk{}, ErrConflict
	}
	return transact(ctx, s, func(tx *sql.Tx, now int64) (ArtifactChunk, error) {
		a, j, err := s.activeArtifact(ctx, tx, now, bearer, req.ArtifactLease)
		if err != nil {
			return ArtifactChunk{}, err
		}
		out, err := readArtifactChunk(ctx, tx, a.ArtifactStatus, req.Offset)
		if err != nil {
			return ArtifactChunk{}, err
		}
		if err = s.stillLive(j, now); err != nil {
			return ArtifactChunk{}, err
		}
		return out, nil
	})
}

// PublishedArtifact is a local-only metadata lookup. Success of a remote job
// alone is not proof of an artifact; a verified seal and matching owner/fence
// are required. This deliberately does not register an asset in Core.
func (s *Coordinator) PublishedArtifact(ctx context.Context, scope, jobID string) (ArtifactStatus, error) {
	if s.artifacts == nil {
		return ArtifactStatus{}, ErrNotFound
	}
	if !identifier.MatchString(scope) || !validToken(jobID) {
		return ArtifactStatus{}, ErrInvalid
	}
	return transact(ctx, s, func(tx *sql.Tx, now int64) (ArtifactStatus, error) {
		a, err := publishedArtifact(ctx, tx, scope, jobID)
		return a.ArtifactStatus, err
	})
}

func publishedArtifact(ctx context.Context, tx *sql.Tx, scope, jobID string) (artifactRecord, error) {
	a, err := scanArtifact(tx.QueryRowContext(ctx, "SELECT "+artifactCols+" FROM remote_artifacts a JOIN remote_jobs j ON j.id=a.job_id AND j.scope=a.scope AND j.owner_id=a.device_id AND j.fence_hash=a.fence_hash WHERE a.job_id=? AND a.scope=? AND a.sealed=1 AND j.state='succeeded' AND j.agent_finished=1", jobID, scope))
	if err == nil && !validArtifactStatus(a.ArtifactStatus) {
		return artifactRecord{}, ErrConflict
	}
	return a, err
}

// PublishArtifact copies verified bytes to an explicitly chosen, private local
// directory. The generated basename is jobID + ".artifact"; no remote path
// is accepted. Rehash before a no-overwrite atomic hard link. Unsupported
// filesystems fail closed, and a crash may leave a private temporary file.
// The caller must still inspect media and register it in the desired library.
func (s *Coordinator) PublishArtifact(ctx context.Context, scope, jobID, directory string) (ArtifactStatus, error) {
	if s.artifacts == nil {
		return ArtifactStatus{}, ErrNotFound
	}
	if !identifier.MatchString(scope) || !validToken(jobID) || !filepath.IsAbs(directory) {
		return ArtifactStatus{}, ErrInvalid
	}
	root, err := openDirectoryRoot(directory)
	if err != nil {
		return ArtifactStatus{}, err
	}
	defer root.Close()
	token, err := randomToken()
	if err != nil {
		return ArtifactStatus{}, err
	}
	tmp := ".artifact-" + token + ".tmp"
	f, err := root.OpenFile(tmp, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return ArtifactStatus{}, err
	}
	defer func() { _ = f.Close(); _ = root.Remove(tmp) }()
	// Limit DB lock duration to individual chunks; the sealed data and
	// successful terminal state are immutable through this protocol.
	a, err := s.PublishedArtifact(ctx, scope, jobID)
	if err != nil {
		return ArtifactStatus{}, err
	}
	for off := int64(0); off < a.Size; {
		chunk, err := transact(ctx, s, func(tx *sql.Tx, now int64) (ArtifactChunk, error) {
			record, e := publishedArtifact(ctx, tx, scope, jobID)
			if e != nil {
				return ArtifactChunk{}, e
			}
			if record.ArtifactStatus != a {
				return ArtifactChunk{}, ErrConflict
			}
			return readArtifactChunk(ctx, tx, a, off)
		})
		if err != nil {
			return ArtifactStatus{}, err
		}
		n, err := f.Write(chunk.Data)
		if err != nil || n != len(chunk.Data) {
			return ArtifactStatus{}, fmt.Errorf("artifact write failed: %w", ErrUnavailable)
		}
		off += int64(n)
	}
	if err = f.Sync(); err != nil {
		return ArtifactStatus{}, err
	}
	// Verify the actual staged file, not just the bytes passed to Write.
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() != a.Size {
		return ArtifactStatus{}, ErrConflict
	}
	if _, err = f.Seek(0, io.SeekStart); err != nil {
		return ArtifactStatus{}, err
	}
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(f, a.Size+1))
	if err != nil || n != a.Size || hex.EncodeToString(h.Sum(nil)) != a.SHA256 {
		return ArtifactStatus{}, ErrConflict
	}
	if err = f.Close(); err != nil {
		return ArtifactStatus{}, err
	}
	if err = ctx.Err(); err != nil {
		return ArtifactStatus{}, err
	}
	if err = root.Link(tmp, jobID+".artifact"); err != nil {
		return ArtifactStatus{}, err
	}
	return a, nil
}
