package download

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"hash"
	"io"
	"os"
	"path/filepath"
	"strings"
)

var (
	ErrSpace         = errors.New("download disk reserve or free space exhausted")
	ErrCheckpoint    = errors.New("download checkpoint is invalid or conflicting; review required")
	ErrSourceChanged = errors.New("download source identity changed; review required")
)

const checkpointVersion = 1
const maxCheckpointBytes = 8 << 20
const checkpointInterval = 8 << 20

type CheckpointState string

const (
	CheckpointAbsent    CheckpointState = "absent"
	CheckpointPartial   CheckpointState = "partial"
	CheckpointReady     CheckpointState = "ready"
	CheckpointPublished CheckpointState = "published"
)

// CheckpointInspection contains only local evidence. Partial means the local
// prefix is valid; it does not assert that the remote representation is unchanged.
type CheckpointInspection struct {
	State          CheckpointState
	Result         Result
	HLS            HLSResult
	CommittedBytes int64
}

type directEvidence struct {
	Final       string `json:"final"`
	Validator   string `json:"validator,omitempty"`
	Expected    int64  `json:"expected"`
	ContentType string `json:"content_type"`
}

type segmentEvidence struct {
	URI       string `json:"uri"`
	Final     string `json:"final"`
	FinalKey  string `json:"final_key"`
	Validator string `json:"validator,omitempty"`
	Bytes     int64  `json:"bytes"`
	SHA256    string `json:"sha256"`
}

type checkpointRecord struct {
	Version      int               `json:"version"`
	Binding      string            `json:"binding"`
	Committed    int64             `json:"committed"`
	PrefixSHA256 string            `json:"prefix_sha256"`
	Direct       *directEvidence   `json:"direct,omitempty"`
	Manifest     string            `json:"manifest,omitempty"`
	SegmentCount int               `json:"segment_count,omitempty"`
	Segments     []segmentEvidence `json:"segments,omitempty"`
	Complete     bool              `json:"complete,omitempty"`
	Result       Result            `json:"result"`
	HLS          HLSResult         `json:"hls"`
}

type durableState struct {
	req                                   Request
	destination, part, metadata, lockPath string
	lock, file                            *os.File
	hash                                  hash.Hash
	cp                                    checkpointRecord
	state                                 CheckpointState
	hls                                   bool
}

func digestBytes(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func digestStrings(values ...string) string {
	// Length-delimited JSON prevents delimiter collisions. Only the digest
	// is stored, including for URLs and opaque provider validators.
	b, _ := json.Marshal(values)
	return digestBytes(b)
}

func validDigest(s string) bool {
	if len(s) != sha256.Size*2 || s != strings.ToLower(s) {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

func validCheckpointID(s string) bool {
	if len(s) == 0 || len(s) > 64 {
		return false
	}
	for _, c := range s {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

func checkWriteSpace(ctx context.Context, check func(context.Context, int64) error, n int64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if check == nil {
		return nil
	}
	err := check(ctx, n)
	if err == nil {
		return nil
	}
	if errors.Is(err, ErrSpace) {
		return ErrSpace
	}
	if errors.Is(err, context.Canceled) {
		return context.Canceled
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return context.DeadlineExceeded
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return ErrIO
}

func localWriteError(err error) error {
	if isDiskFull(err) {
		return ErrSpace
	}
	return ErrIO
}

func checkpointPaths(req Request, hls bool) (*durableState, error) {
	if !validCheckpointID(req.CheckpointID) || req.Destination == "" || req.MaxBytes <= 0 || req.BytesPerSecond < 0 {
		return nil, ErrInvalidRequest
	}
	if hls {
		if req.AllowQuery || req.QualityHeight < 0 || req.QualityHeight > 16384 || ValidateHLSURL(req.URL) != nil {
			return nil, ErrInvalidRequest
		}
	} else if req.QualityHeight != 0 || ValidateURL(req.URL, req.AllowQuery) != nil {
		return nil, ErrInvalidRequest
	}
	dest, err := filepath.Abs(req.Destination)
	if err != nil {
		return nil, ErrInvalidRequest
	}
	// Reserve the checkpoint namespace. The app-owned parent directory is
	// trusted; never adopt a destination as a sidecar or vice versa.
	if strings.HasPrefix(strings.ToLower(filepath.Base(dest)), ".vod-") {
		return nil, ErrInvalidRequest
	}
	prefix := filepath.Join(filepath.Dir(dest), ".vod-"+req.CheckpointID)
	identity, _ := json.Marshal(struct {
		ID, Destination, URL string
		HLS, AllowQuery      bool
		MaxBytes             int64
		QualityHeight        int
	}{req.CheckpointID, dest, req.URL, hls, req.AllowQuery, req.MaxBytes, req.QualityHeight})
	return &durableState{req: req, destination: dest, part: prefix + ".part", metadata: prefix + ".checkpoint.json", lockPath: prefix + ".lock", hls: hls, hash: sha256.New(), state: CheckpointAbsent, cp: checkpointRecord{Version: checkpointVersion, Binding: digestBytes(identity), PrefixSHA256: digestBytes(nil)}}, nil
}

// localRegular rejects symlinks and other special files. A missing path is
// distinguishable from an inaccessible or unexpected entry.
func localRegular(path string) (os.FileInfo, error) {
	st, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil || !st.Mode().IsRegular() {
		return nil, ErrCheckpoint
	}
	return st, nil
}

func sameOpened(path string, f *os.File) bool {
	a, err := localRegular(path)
	if err != nil || a == nil {
		return false
	}
	b, err := f.Stat()
	return err == nil && b.Mode().IsRegular() && os.SameFile(a, b)
}

func openRegular(path string, flags int) (*os.File, error) {
	st, err := localRegular(path)
	if err != nil || st == nil {
		return nil, ErrCheckpoint
	}
	f, err := os.OpenFile(path, flags, 0600)
	if err != nil {
		return nil, ErrCheckpoint
	}
	got, err := f.Stat()
	if err != nil || !got.Mode().IsRegular() || !os.SameFile(st, got) || !sameOpened(path, f) {
		f.Close()
		return nil, ErrCheckpoint
	}
	return f, nil
}

func (s *durableState) close() {
	if s.file != nil {
		_ = s.file.Close()
		s.file = nil
	}
	if s.lock != nil {
		_ = s.lock.Close()
		s.lock = nil
	}
}

func (s *durableState) acquire(ctx context.Context, inspect bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	st, err := localRegular(s.lockPath)
	if err != nil {
		return err
	}
	if st == nil && inspect {
		// An absent lock is expected only before the first durable call.
		// Inspection does not create a new file or alter a partial download.
		for _, path := range []string{s.part, s.metadata, s.destination} {
			entry, e := localRegular(path)
			if e != nil || entry != nil {
				if path == s.destination {
					return ErrDestination
				}
				return ErrCheckpoint
			}
		}
		return nil
	}
	if st == nil {
		if err = checkWriteSpace(ctx, s.req.CheckSpace, 0); err != nil {
			return err
		}
		s.lock, err = os.OpenFile(s.lockPath, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
		if errors.Is(err, os.ErrExist) {
			s.lock, err = openRegular(s.lockPath, os.O_RDWR)
		}
	} else {
		s.lock, err = openRegular(s.lockPath, os.O_RDWR)
	}
	if err != nil {
		if errors.Is(err, ErrCheckpoint) {
			return ErrCheckpoint
		}
		return localWriteError(err)
	}
	if !sameOpened(s.lockPath, s.lock) || !singleLink(s.lock) || lockCheckpoint(s.lock) != nil {
		return ErrCheckpoint
	}
	return nil
}

func loadState(ctx context.Context, req Request, hls, inspect bool) (*durableState, error) {
	return loadStateExpected(ctx, req, hls, inspect, nil)
}

func loadStateExpected(ctx context.Context, req Request, hls, inspect bool, expected *Result) (_ *durableState, retErr error) {
	if ctx == nil {
		return nil, ErrInvalidRequest
	}
	s, err := checkpointPaths(req, hls)
	if err != nil {
		return nil, err
	}
	defer func() {
		if retErr != nil {
			s.close()
		}
	}()
	if err = s.acquire(ctx, inspect); err != nil {
		return nil, err
	}
	if inspect && s.lock == nil {
		return s, nil
	}
	final, err := localRegular(s.destination)
	if err != nil {
		return nil, ErrDestination
	}
	part, err := localRegular(s.part)
	if err != nil {
		return nil, err
	}
	meta, err := localRegular(s.metadata)
	if err != nil {
		return nil, err
	}
	if meta == nil {
		if final != nil {
			return nil, ErrDestination
		}
		if part != nil {
			return nil, ErrCheckpoint
		}
		return s, nil
	}
	if meta.Size() <= 0 || meta.Size() > maxCheckpointBytes {
		return nil, ErrCheckpoint
	}
	mf, err := openRegular(s.metadata, os.O_RDONLY)
	if err != nil {
		return nil, err
	}
	b, err := io.ReadAll(io.LimitReader(mf, maxCheckpointBytes+1))
	_ = mf.Close()
	if err != nil || int64(len(b)) != meta.Size() || len(b) > maxCheckpointBytes {
		return nil, ErrCheckpoint
	}
	var cp checkpointRecord
	if json.Unmarshal(b, &cp) != nil || !s.validRecord(cp) {
		return nil, ErrCheckpoint
	}
	// Our records are canonical JSON. Reject unknown/duplicate fields,
	// noncanonical substitutions and ambiguous encodings on recovery.
	canonical, err := json.Marshal(cp)
	if err != nil || !bytes.Equal(b, canonical) {
		return nil, ErrCheckpoint
	}
	s.cp = cp
	// Cleanup knows the committed catalog/result size and digest. Check the
	// receipt before hashing so corrupt metadata cannot exceed its read budget.
	if expected != nil && (!cp.Complete || cp.Result != *expected || final == nil) {
		return nil, ErrCheckpoint
	}
	if final != nil && !cp.Complete {
		return nil, ErrDestination
	}
	if final != nil {
		if part != nil && !os.SameFile(part, final) {
			return nil, ErrCheckpoint
		}
		s.file, err = openRegular(s.destination, os.O_RDONLY)
		s.state = CheckpointPublished
	} else {
		if part == nil {
			return nil, ErrCheckpoint
		}
		flags := os.O_RDWR
		if inspect {
			flags = os.O_RDONLY
		}
		s.file, err = openRegular(s.part, flags)
		s.state = CheckpointPartial
		if cp.Complete {
			s.state = CheckpointReady
		}
	}
	if err != nil {
		return nil, err
	}
	if final == nil && !singleLink(s.file) {
		return nil, ErrCheckpoint
	}
	if err = s.verifyPrefix(ctx); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *durableState) validRecord(cp checkpointRecord) bool {
	if cp.Version != checkpointVersion || cp.Binding != s.cp.Binding || cp.Committed < 0 || cp.Committed > s.req.MaxBytes || !validDigest(cp.PrefixSHA256) {
		return false
	}
	if s.hls {
		if cp.Direct != nil || !validDigest(cp.Manifest) || cp.SegmentCount <= 0 || cp.SegmentCount > maxSegments || len(cp.Segments) > cp.SegmentCount {
			return false
		}
		var total int64
		seenURI, seenFinal := map[string]bool{}, map[string]bool{}
		for _, seg := range cp.Segments {
			if !validDigest(seg.URI) || !validDigest(seg.Final) || !validDigest(seg.FinalKey) || !validDigest(seg.SHA256) || (seg.Validator != "" && !validDigest(seg.Validator)) || seg.Bytes <= 0 || seg.Bytes%tsPacketSize != 0 || seg.Bytes > s.req.MaxBytes-total || seenURI[seg.URI] || seenFinal[seg.FinalKey] {
				return false
			}
			seenURI[seg.URI] = true
			seenFinal[seg.FinalKey] = true
			total += seg.Bytes
		}
		if total != cp.Committed || cp.Complete && len(cp.Segments) != cp.SegmentCount {
			return false
		}
	} else {
		d := cp.Direct
		if d == nil || !validDigest(d.Final) || (d.Validator != "" && !validDigest(d.Validator)) || d.Expected < -1 || d.Expected == 0 || d.Expected > s.req.MaxBytes || (d.Expected >= 0 && cp.Committed > d.Expected) || !validContentType(d.ContentType) || cp.Manifest != "" || len(cp.Segments) != 0 || cp.SegmentCount != 0 {
			return false
		}
		if cp.Complete && d.Expected >= 0 && d.Expected != cp.Committed {
			return false
		}
		if !cp.Complete && (d.Expected >= 0 && cp.Committed >= d.Expected || cp.Committed > 0 && (d.Expected < 0 || d.Validator == "")) {
			return false
		}
	}
	if cp.Complete {
		if cp.Committed <= 0 || cp.Result.Bytes != cp.Committed || cp.Result.SHA256 != cp.PrefixSHA256 || !validContentType(cp.Result.ContentType) {
			return false
		}
		if s.hls {
			h := cp.HLS
			if h.Result != cp.Result || h.ContentType != "video/mp2t" || h.Segments != cp.SegmentCount || h.DurationMS <= 0 || h.DurationMS > 7*24*60*60*1000 || h.Width < 0 || h.Width > 16384 || h.Height < 0 || h.Height > 16384 || h.FPS < 0 || h.FPS > 1000 || h.Bandwidth < 0 || (s.req.QualityHeight > 0 && h.Height != s.req.QualityHeight) {
				return false
			}
		} else if cp.Result.ContentType != cp.Direct.ContentType || cp.HLS != (HLSResult{}) {
			return false
		}
	} else if cp.Result != (Result{}) || cp.HLS != (HLSResult{}) {
		return false
	}
	return true
}

func validContentType(value string) bool {
	return len(value) > 0 && len(value) <= 256 && (strings.HasPrefix(value, "video/") || value == "application/octet-stream") && !strings.ContainsAny(value, "\r\n\x00")
}

func hashSection(ctx context.Context, f *os.File, start, n int64, w io.Writer, buf []byte, validate func([]byte) bool) error {
	r := io.NewSectionReader(f, start, n)
	var total int64
	for total < n {
		if err := ctx.Err(); err != nil {
			return err
		}
		k, err := r.Read(buf)
		if k > 0 {
			if validate != nil && !validate(buf[:k]) {
				return ErrCheckpoint
			}
			if _, e := w.Write(buf[:k]); e != nil {
				return ErrCheckpoint
			}
			total += int64(k)
		}
		if err != nil && (err != io.EOF || total != n) || k == 0 && total < n {
			return ErrCheckpoint
		}
	}
	return nil
}

func (s *durableState) verifyPrefix(ctx context.Context) error {
	st, err := s.file.Stat()
	if err != nil || st.Size() < s.cp.Committed || st.Size() > s.req.MaxBytes || s.cp.Complete && st.Size() != s.cp.Committed {
		return ErrCheckpoint
	}
	s.hash.Reset()
	buf := make([]byte, bufferSize)
	if s.hls {
		buf = buf[:len(buf)/tsPacketSize*tsPacketSize]
		var start int64
		for _, seg := range s.cp.Segments {
			h := sha256.New()
			if err = hashSection(ctx, s.file, start, seg.Bytes, io.MultiWriter(h, s.hash), buf, validTSPackets); err != nil {
				return err
			}
			if hex.EncodeToString(h.Sum(nil)) != seg.SHA256 {
				return ErrCheckpoint
			}
			start += seg.Bytes
		}
	} else {
		if err = hashSection(ctx, s.file, 0, s.cp.Committed, s.hash, buf, nil); err != nil {
			return err
		}
		if s.cp.Committed > 0 {
			buf := make([]byte, min(int64(512), s.cp.Committed))
			n, e := s.file.ReadAt(buf, 0)
			if e != nil && e != io.EOF || !videoSignature(buf[:n]) {
				return ErrCheckpoint
			}
		}
	}
	if hex.EncodeToString(s.hash.Sum(nil)) != s.cp.PrefixSHA256 {
		return ErrCheckpoint
	}
	after, err := s.file.Stat()
	if err != nil || after.Size() != st.Size() || !os.SameFile(st, after) || !after.ModTime().Equal(st.ModTime()) {
		return ErrCheckpoint
	}
	return nil
}

func (s *durableState) initialize(ctx context.Context) error {
	if err := checkWriteSpace(ctx, s.req.CheckSpace, 0); err != nil {
		return err
	}
	f, err := os.OpenFile(s.part, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			return ErrCheckpoint
		}
		return localWriteError(err)
	}
	s.file = f
	if err = s.save(ctx); err != nil {
		// No data has been written. Remove only our newly created empty file
		// when metadata definitely does not exist; otherwise preserve evidence.
		if st, e := localRegular(s.metadata); e == nil && st == nil && sameOpened(s.part, f) {
			_ = f.Close()
			s.file = nil
			_ = os.Remove(s.part)
		}
		return err
	}
	s.state = CheckpointPartial
	return nil
}

func (s *durableState) resumeWrites() error {
	if !sameOpened(s.part, s.file) || !singleLink(s.file) {
		return ErrCheckpoint
	}
	// Only truncate bytes beyond the verified committed prefix. Never overwrite
	// a prefix or restart on an ambiguous file.
	if err := s.file.Truncate(s.cp.Committed); err != nil {
		return localWriteError(err)
	}
	if _, err := s.file.Seek(s.cp.Committed, io.SeekStart); err != nil {
		return ErrIO
	}
	return nil
}

func (s *durableState) save(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !sameOpened(s.part, s.file) || !singleLink(s.file) {
		return ErrCheckpoint
	}
	st, err := s.file.Stat()
	if err != nil || !s.validRecord(s.cp) || st.Size() < s.cp.Committed || st.Size() > s.req.MaxBytes || s.cp.Complete && st.Size() != s.cp.Committed {
		return ErrCheckpoint
	}
	if err := s.file.Sync(); err != nil {
		return localWriteError(err)
	}
	b, err := json.Marshal(s.cp)
	if err != nil || len(b) > maxCheckpointBytes {
		return ErrCheckpoint
	}
	if err = checkWriteSpace(ctx, s.req.CheckSpace, int64(len(b))); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(s.metadata), filepath.Base(s.metadata)+"-*.tmp")
	if err != nil {
		return localWriteError(err)
	}
	defer os.Remove(f.Name())
	defer f.Close()
	if n, e := f.Write(b); e != nil || n != len(b) {
		return localWriteError(e)
	}
	if err = f.Sync(); err != nil {
		return localWriteError(err)
	}
	if err = f.Close(); err != nil {
		return localWriteError(err)
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	if _, err = localRegular(s.metadata); err != nil {
		return err
	}
	if err = replaceCheckpoint(f.Name(), s.metadata); err != nil {
		return localWriteError(err)
	}
	if err = syncCheckpointDir(filepath.Dir(s.metadata)); err != nil {
		return ErrCheckpoint
	}
	return nil
}

func (s *durableState) commit(ctx context.Context, total int64) error {
	s.cp.Committed = total
	s.cp.PrefixSHA256 = hex.EncodeToString(s.hash.Sum(nil))
	return s.save(ctx)
}

func (s *durableState) publish(ctx context.Context) error {
	if !s.cp.Complete || !sameOpened(s.part, s.file) || !singleLink(s.file) {
		return ErrCheckpoint
	}
	if err := s.verifyPrefix(ctx); err != nil {
		return err
	}
	if err := checkWriteSpace(ctx, s.req.CheckSpace, 0); err != nil {
		return err
	}
	if err := s.file.Sync(); err != nil {
		return localWriteError(err)
	}
	opened, err := s.file.Stat()
	if err != nil || opened.Size() != s.cp.Committed || !sameOpened(s.part, s.file) || !singleLink(s.file) {
		return ErrCheckpoint
	}
	if err := s.file.Close(); err != nil {
		return localWriteError(err)
	}
	s.file = nil
	if err := ctx.Err(); err != nil {
		return err
	}
	part, err := localRegular(s.part)
	if err != nil || part == nil || !os.SameFile(opened, part) {
		return ErrCheckpoint
	}
	if err := checkPublishEffect(ctx, s.req); err != nil {
		return err
	}
	if err := os.Link(s.part, s.destination); err != nil {
		if isDiskFull(err) {
			return ErrSpace
		}
		return ErrDestination
	}
	final, err := localRegular(s.destination)
	if err != nil || final == nil || !os.SameFile(opened, final) || final.Size() != s.cp.Committed {
		return ErrCheckpoint
	}
	// Keep the receipt and part until registration is durable. A crash or
	// sync failure after linking is reconciled through InspectCheckpoint.
	if err := syncCheckpointDir(filepath.Dir(s.destination)); err != nil {
		return ErrCheckpoint
	}
	s.state = CheckpointPublished
	return nil
}

func (s *durableState) inspection() CheckpointInspection {
	return CheckpointInspection{State: s.state, Result: s.cp.Result, HLS: s.cp.HLS, CommittedBytes: s.cp.Committed}
}

// InspectCheckpoint checks the same job/source/cap/destination binding and
// exact local prefix or final file bytes, without contacting a provider.
func InspectCheckpoint(ctx context.Context, req Request, hls bool) (CheckpointInspection, error) {
	s, err := loadState(ctx, req, hls, true)
	if err != nil {
		return CheckpointInspection{}, err
	}
	defer s.close()
	return s.inspection(), nil
}

// CleanupCommittedCheckpoint deletes only the verified sidecars of a published
// checkpoint. authorize MUST check the caller's current durable success and
// exact asset/result identity; it runs while the same cross-process job lock
// protects receipt verification and removal. It must not acquire that lock.
// No final file, lock file, unrelated artifact or staging file is deleted.
// Missing both sidecars is an idempotent no-op (false, nil). A part without a
// receipt is ambiguous and retained. Part-first removal permits recovery after
// interruption: a remaining complete receipt can still prove the final bytes.
func CleanupCommittedCheckpoint(ctx context.Context, req Request, hls bool, expected Result, authorize func(CheckpointInspection) error) (bool, error) {
	if expected.Bytes <= 0 || !validDigest(expected.SHA256) || !validContentType(expected.ContentType) {
		return false, ErrInvalidRequest
	}
	return cleanupCommittedCheckpoint(ctx, req, hls, &expected, authorize)
}

func cleanupCommittedCheckpoint(ctx context.Context, req Request, hls bool, expected *Result, authorize func(CheckpointInspection) error) (bool, error) {
	if ctx == nil || authorize == nil {
		return false, ErrInvalidRequest
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	paths, err := checkpointPaths(req, hls)
	if err != nil {
		return false, err
	}
	// Fast no-op avoids opening/hashing an already-cleaned final file.
	meta, err := localRegular(paths.metadata)
	if err != nil {
		return false, err
	}
	part, err := localRegular(paths.part)
	if err != nil {
		return false, err
	}
	if meta == nil {
		if part != nil {
			return false, ErrCheckpoint
		}
		return false, nil
	}
	s, err := loadStateExpected(ctx, req, hls, true, expected)
	if err != nil {
		return false, err
	}
	defer s.close()
	if s.state != CheckpointPublished {
		return false, ErrCheckpoint
	}
	opened, err := s.file.Stat()
	if err != nil || opened.Size() != s.cp.Committed {
		return false, ErrCheckpoint
	}
	if err = authorize(s.inspection()); err != nil {
		return false, err
	}
	if err = ctx.Err(); err != nil {
		return false, err
	}
	// Reject substituted paths or a receipt changed since verification. The
	// app-owned directory and the job lock exclude cooperating writers. An
	// external filesystem edit detected here leaves all evidence in place.
	current, err := s.file.Stat()
	if err != nil || !os.SameFile(opened, current) || current.Size() != opened.Size() || !current.ModTime().Equal(opened.ModTime()) || !sameOpened(s.destination, s.file) {
		return false, ErrCheckpoint
	}
	part, err = localRegular(s.part)
	if err != nil || part != nil && !os.SameFile(opened, part) {
		return false, ErrCheckpoint
	}
	mf, err := openRegular(s.metadata, os.O_RDONLY)
	if err != nil {
		return false, ErrCheckpoint
	}
	metadataInfo, err := mf.Stat()
	if err != nil || metadataInfo.Size() > maxCheckpointBytes || metadataInfo.Size() <= 0 {
		mf.Close()
		return false, ErrCheckpoint
	}
	raw, err := io.ReadAll(io.LimitReader(mf, maxCheckpointBytes+1))
	canonical, marshalErr := json.Marshal(s.cp)
	unchanged := err == nil && marshalErr == nil && bytes.Equal(raw, canonical) && sameOpened(s.metadata, mf)
	_ = mf.Close()
	if !unchanged {
		return false, ErrCheckpoint
	}
	if err = s.file.Close(); err != nil {
		return false, ErrIO
	}
	s.file = nil
	if err = ctx.Err(); err != nil {
		return false, err
	}
	if part != nil {
		entry, e := localRegular(s.part)
		if e != nil || entry == nil || !os.SameFile(opened, entry) {
			return false, ErrCheckpoint
		}
		if err = os.Remove(s.part); err != nil {
			return false, ErrIO
		}
	}
	if err = syncCheckpointDir(filepath.Dir(s.part)); err != nil {
		return false, ErrIO
	}
	// Cancellation here is intentionally recoverable: retain the complete
	// receipt until the next independently authorized cleanup.
	if err = ctx.Err(); err != nil {
		return false, err
	}
	entry, err := localRegular(s.metadata)
	if err != nil || entry == nil || !os.SameFile(metadataInfo, entry) || entry.Size() != metadataInfo.Size() || !entry.ModTime().Equal(metadataInfo.ModTime()) {
		return false, ErrCheckpoint
	}
	final, err := localRegular(s.destination)
	if err != nil || final == nil || !os.SameFile(opened, final) || final.Size() != opened.Size() || !final.ModTime().Equal(opened.ModTime()) {
		return false, ErrCheckpoint
	}
	if err = os.Remove(s.metadata); err != nil {
		return false, ErrIO
	}
	if err = syncCheckpointDir(filepath.Dir(s.metadata)); err != nil {
		return false, ErrIO
	}
	return true, nil
}

// CleanupCheckpoint is a low-level compatibility helper for callers that have
// already proven durable success. Core uses CleanupCommittedCheckpoint so its
// database authorization is checked under the publication lock.
func CleanupCheckpoint(ctx context.Context, req Request, hls bool) error {
	_, err := cleanupCommittedCheckpoint(ctx, req, hls, nil, func(CheckpointInspection) error { return nil })
	return err
}
