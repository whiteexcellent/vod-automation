package core

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"syscall"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/assets"
	"github.com/whiteexcellent/vod-automation/internal/jobs"
)

const (
	DefaultChannelArchiveQuotaBytes            int64 = 256 << 30
	DefaultChannelArchiveAggregateQuotaBytes   int64 = 1 << 40
	MaxChannelArchiveRetainedPartials                = 8
	MaxChannelArchiveAggregateRetainedPartials       = 64
	channelArchiveBufferBytes                        = 64 << 10
)

var (
	ErrChannelArchiveSpace = fmt.Errorf("channel archive storage budget exhausted: %w", assets.ErrSpace)
	channelArchiveFinal    = regexp.MustCompile(`^[0-9a-f]{32}-[0-9a-f]{64}\.(mp4|mkv|mov|webm|ts)$`)
	channelArchivePartial  = regexp.MustCompile(`^\.partial-[0-9a-f]{32}$`)
	channelArchiveChannel  = regexp.MustCompile(`^[0-9a-f]{32}$`)
)

// ChannelArchiveJobs materializes an independent per-channel copy of an
// already verified source asset. Library remains the primary media location.
type ChannelArchiveJobs struct {
	Library             *assets.Library
	QuotaBytes          int64
	AggregateQuotaBytes int64
}

func (m ChannelArchiveJobs) aggregateQuota() (int64, error) {
	quota := m.AggregateQuotaBytes
	if quota == 0 {
		quota = DefaultChannelArchiveAggregateQuotaBytes
	}
	if quota < 1 || quota > 1<<52 {
		return 0, jobs.ErrInvalid
	}
	return quota, nil
}

func (m ChannelArchiveJobs) quota() (int64, error) {
	quota := m.QuotaBytes
	if quota == 0 {
		quota = DefaultChannelArchiveQuotaBytes
	}
	if quota < 1 || quota > 1<<50 {
		return 0, jobs.ErrInvalid
	}
	return quota, nil
}

func (m ChannelArchiveJobs) valid() bool {
	return m.Library != nil && m.Library.Root != nil && m.Library.Store != nil &&
		m.Library.MaxBytes > 0 && m.Library.Reserve >= 0
}

func (m ChannelArchiveJobs) source(ctx context.Context, payload jobs.ChannelArchivePayload) (jobs.ChannelArchiveSourceProof, error) {
	if !m.valid() {
		return jobs.ChannelArchiveSourceProof{}, jobs.ErrInvalid
	}
	proof, err := m.Library.Store.ChannelArchiveSource(ctx, payload.ChannelID, payload.SourceJobID)
	if err != nil {
		return jobs.ChannelArchiveSourceProof{}, err
	}
	if payload.ChannelID != proof.Channel.ID || payload.SourceJobID != proof.Job.ID ||
		payload.AssetID != proof.Asset.ID || payload.SourceSHA256 != proof.Asset.SHA256 ||
		payload.SourceBytes != proof.Asset.Bytes || payload.Name != proof.Asset.Name ||
		proof.Asset.Bytes > m.Library.MaxBytes {
		return jobs.ChannelArchiveSourceProof{}, jobs.ErrConflict
	}
	return proof, nil
}

func (m ChannelArchiveJobs) Queue(ctx context.Context, channelID, sourceJobID string) (jobs.Job, bool, error) {
	if !m.valid() {
		return jobs.Job{}, false, jobs.ErrInvalid
	}
	if _, err := m.quota(); err != nil {
		return jobs.Job{}, false, err
	}
	if _, err := m.aggregateQuota(); err != nil {
		return jobs.Job{}, false, err
	}
	proof, err := m.Library.Store.ChannelArchiveSource(ctx, channelID, sourceJobID)
	if err != nil {
		return jobs.Job{}, false, err
	}
	if proof.Asset.Bytes > m.Library.MaxBytes {
		return jobs.Job{}, false, jobs.ErrInvalid
	}
	payload := jobs.ChannelArchivePayload{
		ChannelID: proof.Channel.ID, SourceJobID: proof.Job.ID, AssetID: proof.Asset.ID,
		SourceSHA256: proof.Asset.SHA256, SourceBytes: proof.Asset.Bytes, Name: proof.Asset.Name,
	}
	if _, err = jobs.ChannelArchiveRelativePath(payload); err != nil {
		return jobs.Job{}, false, err
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return jobs.Job{}, false, err
	}
	return m.Library.Store.Create(ctx, jobs.Request{
		Kind: jobs.ChannelArchiveKind, Key: jobs.ChannelArchiveIdempotencyKey(channelID, sourceJobID),
		ChannelID: channelID, DependsOn: []string{sourceJobID}, Payload: raw,
	})
}

func (m ChannelArchiveJobs) Validate(ctx context.Context, request jobs.Request) error {
	if request.Kind != jobs.ChannelArchiveKind || !m.valid() ||
		request.ChannelID == "" || len(request.DependsOn) != 1 {
		return jobs.ErrInvalid
	}
	if _, err := m.quota(); err != nil {
		return err
	}
	if _, err := m.aggregateQuota(); err != nil {
		return err
	}
	payload, err := jobs.ParseChannelArchivePayload(request.Payload)
	if err != nil || payload.ChannelID != request.ChannelID ||
		request.Key != jobs.ChannelArchiveIdempotencyKey(payload.ChannelID, payload.SourceJobID) ||
		request.DependsOn[0] != payload.SourceJobID {
		return jobs.ErrConflict
	}
	_, err = m.source(ctx, payload)
	return err
}

func (m ChannelArchiveJobs) Handlers() map[string]jobs.Handler {
	return map[string]jobs.Handler{jobs.ChannelArchiveKind: m.archive}
}

func ensureArchiveDirectory(parent *os.Root, name string) (*os.Root, error) {
	info, err := parent.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		if err = parent.Mkdir(name, 0700); err != nil && !errors.Is(err, os.ErrExist) {
			return nil, err
		}
		info, err = parent.Lstat(name)
	}
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		if err != nil {
			return nil, err
		}
		return nil, jobs.ErrConflict
	}
	root, err := parent.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	opened, err := root.Stat(".")
	if err != nil || !opened.IsDir() || !os.SameFile(info, opened) {
		root.Close()
		if err != nil {
			return nil, err
		}
		return nil, jobs.ErrConflict
	}
	dir, err := root.Open(".")
	if err != nil {
		root.Close()
		return nil, err
	}
	safe := channelArchiveSafeHandle(dir, true)
	_ = dir.Close()
	if !safe {
		root.Close()
		return nil, jobs.ErrConflict
	}
	return root, nil
}

func openChannelArchiveRoot(library *assets.Library, channelID string) (*os.Root, error) {
	if library == nil || library.Root == nil {
		return nil, jobs.ErrInvalid
	}
	archives, err := openChannelArchivesRoot(library)
	if err != nil {
		return nil, err
	}
	defer archives.Close()
	return ensureArchiveDirectory(archives, channelID)
}

func openChannelArchivesRoot(library *assets.Library) (*os.Root, error) {
	if library == nil || library.Root == nil {
		return nil, jobs.ErrInvalid
	}
	return ensureArchiveDirectory(library.Root, "channel-archives")
}

type channelArchiveUsage struct {
	Bytes        int64
	PartialCount int
	PartialBytes int64
}

func scanChannelArchiveUsage(root *os.Root) (channelArchiveUsage, error) {
	var usage channelArchiveUsage
	dir, err := root.Open(".")
	if err != nil {
		return usage, err
	}
	defer dir.Close()
	entries, err := dir.ReadDir(-1)
	if err != nil {
		return usage, err
	}
	for _, entry := range entries {
		info, e := root.Lstat(entry.Name())
		if e != nil {
			return usage, e
		}
		if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 || info.Size() < 0 ||
			(!channelArchiveFinal.MatchString(entry.Name()) && !channelArchivePartial.MatchString(entry.Name())) {
			return usage, jobs.ErrConflict
		}
		if info.Size() > int64(^uint64(0)>>1)-usage.Bytes {
			return usage, jobs.ErrConflict
		}
		usage.Bytes += info.Size()
		if channelArchivePartial.MatchString(entry.Name()) {
			usage.PartialCount++
			usage.PartialBytes += info.Size()
		}
	}
	return usage, nil
}

func scanChannelArchiveAggregateUsage(root *os.Root) (channelArchiveUsage, error) {
	var aggregate channelArchiveUsage
	dir, err := root.Open(".")
	if err != nil {
		return aggregate, err
	}
	defer dir.Close()
	entries, err := dir.ReadDir(-1)
	if err != nil {
		return aggregate, err
	}
	for _, entry := range entries {
		info, e := root.Lstat(entry.Name())
		if e != nil {
			return aggregate, e
		}
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || !channelArchiveChannel.MatchString(entry.Name()) {
			return aggregate, jobs.ErrConflict
		}
		channelRoot, e := ensureArchiveDirectory(root, entry.Name())
		if e != nil {
			return aggregate, e
		}
		usage, scanErr := scanChannelArchiveUsage(channelRoot)
		channelRoot.Close()
		if scanErr != nil {
			return aggregate, scanErr
		}
		if usage.Bytes > int64(^uint64(0)>>1)-aggregate.Bytes ||
			usage.PartialCount > int(^uint(0)>>1)-aggregate.PartialCount {
			return aggregate, jobs.ErrConflict
		}
		aggregate.Bytes += usage.Bytes
		aggregate.PartialCount += usage.PartialCount
		aggregate.PartialBytes += usage.PartialBytes
	}
	return aggregate, nil
}

func channelArchiveName(payload jobs.ChannelArchivePayload) (string, string, error) {
	relative, err := jobs.ChannelArchiveRelativePath(payload)
	if err != nil {
		return "", "", err
	}
	filename := filepath.Base(filepath.FromSlash(relative))
	return filename, ".partial-" + payload.SourceJobID, nil
}

func verifyChannelArchiveFile(ctx context.Context, root *os.Root, name string, payload jobs.ChannelArchivePayload) error {
	info, err := root.Lstat(name)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 || info.Size() != payload.SourceBytes {
		return jobs.ErrConflict
	}
	file, err := root.Open(name)
	if err != nil {
		return err
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil || !opened.Mode().IsRegular() || opened.Size() != payload.SourceBytes ||
		!os.SameFile(info, opened) || !channelArchiveSafeHandle(file, false) {
		return jobs.ErrConflict
	}
	digest, size, err := hashOpenAsset(ctx, file)
	if err != nil {
		return err
	}
	if size != payload.SourceBytes || digest != payload.SourceSHA256 {
		return jobs.ErrConflict
	}
	after, err := file.Stat()
	latest, pathErr := root.Lstat(name)
	if err != nil || pathErr != nil || !after.Mode().IsRegular() || !latest.Mode().IsRegular() ||
		!os.SameFile(opened, after) || !os.SameFile(opened, latest) ||
		after.Size() != size || latest.Size() != size ||
		!opened.ModTime().Equal(after.ModTime()) || !opened.ModTime().Equal(latest.ModTime()) ||
		!channelArchiveSafeHandle(file, false) {
		return jobs.ErrConflict
	}
	return nil
}

func verifyChannelArchivePrefix(ctx context.Context, source, partial *os.File, size, expected int64) (hash.Hash, error) {
	if size < 0 || size > expected {
		return nil, jobs.ErrConflict
	}
	if _, err := source.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	if _, err := partial.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	h := sha256.New()
	left := size
	bufSource := make([]byte, channelArchiveBufferBytes)
	bufPartial := make([]byte, channelArchiveBufferBytes)
	for left > 0 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		chunk := int64(len(bufSource))
		if left < chunk {
			chunk = left
		}
		if _, err := io.ReadFull(source, bufSource[:int(chunk)]); err != nil {
			return nil, jobs.ErrConflict
		}
		if _, err := io.ReadFull(partial, bufPartial[:int(chunk)]); err != nil {
			return nil, jobs.ErrConflict
		}
		if !bytes.Equal(bufSource[:int(chunk)], bufPartial[:int(chunk)]) {
			return nil, jobs.ErrConflict
		}
		_, _ = h.Write(bufPartial[:int(chunk)])
		left -= chunk
	}
	if _, err := source.Seek(size, io.SeekStart); err != nil {
		return nil, err
	}
	return h, nil
}

func (m ChannelArchiveJobs) checkFreeSpace(needed int64) error {
	if needed < 0 {
		return jobs.ErrInvalid
	}
	if needed == 0 {
		return nil
	}
	free, err := m.Library.FreeBytes()
	if err != nil {
		return err
	}
	if free <= uint64(m.Library.Reserve) || uint64(needed) > free-uint64(m.Library.Reserve) {
		return assets.ErrSpace
	}
	return nil
}

func (m ChannelArchiveJobs) inspectResume(ctx context.Context, payload jobs.ChannelArchivePayload) (*os.Root, string, string, int64, error) {
	quota, err := m.quota()
	if err != nil {
		return nil, "", "", 0, err
	}
	aggregateQuota, err := m.aggregateQuota()
	if err != nil {
		return nil, "", "", 0, err
	}
	archivesRoot, err := openChannelArchivesRoot(m.Library)
	if err != nil {
		return nil, "", "", 0, err
	}
	root, err := ensureArchiveDirectory(archivesRoot, payload.ChannelID)
	if err != nil {
		archivesRoot.Close()
		return nil, "", "", 0, err
	}
	aggregate, aggregateErr := scanChannelArchiveAggregateUsage(archivesRoot)
	archivesRoot.Close()
	if aggregateErr != nil {
		root.Close()
		return nil, "", "", 0, aggregateErr
	}
	finalName, partialName, err := channelArchiveName(payload)
	if err != nil {
		root.Close()
		return nil, "", "", 0, err
	}
	if err = verifyChannelArchiveFile(ctx, root, finalName, payload); err == nil {
		return root, finalName, partialName, payload.SourceBytes, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		root.Close()
		return nil, "", "", 0, err
	}
	usage, err := scanChannelArchiveUsage(root)
	if err != nil {
		root.Close()
		return nil, "", "", 0, err
	}
	if usage.PartialCount > MaxChannelArchiveRetainedPartials {
		root.Close()
		return nil, "", "", 0, jobs.ErrConflict
	}
	if aggregate.PartialCount > MaxChannelArchiveAggregateRetainedPartials {
		root.Close()
		return nil, "", "", 0, jobs.ErrConflict
	}
	partialSize := int64(0)
	partialInfo, partialErr := root.Lstat(partialName)
	if partialErr == nil {
		if !partialInfo.Mode().IsRegular() || partialInfo.Mode()&os.ModeSymlink != 0 ||
			partialInfo.Size() < 0 || partialInfo.Size() > payload.SourceBytes {
			root.Close()
			return nil, "", "", 0, jobs.ErrConflict
		}
		partialSize = partialInfo.Size()
		partial, openErr := root.Open(partialName)
		if openErr != nil {
			root.Close()
			return nil, "", "", 0, openErr
		}
		opened, statErr := partial.Stat()
		safe := statErr == nil && opened.Mode().IsRegular() &&
			os.SameFile(partialInfo, opened) && opened.Size() == partialSize &&
			channelArchiveSafeHandle(partial, false)
		_ = partial.Close()
		if !safe {
			root.Close()
			return nil, "", "", 0, jobs.ErrConflict
		}
	} else if !errors.Is(partialErr, os.ErrNotExist) {
		root.Close()
		return nil, "", "", 0, partialErr
	}
	if partialErr != nil && usage.PartialCount >= MaxChannelArchiveRetainedPartials {
		root.Close()
		return nil, "", "", 0, ErrChannelArchiveSpace
	}
	if partialErr != nil && aggregate.PartialCount >= MaxChannelArchiveAggregateRetainedPartials {
		root.Close()
		return nil, "", "", 0, ErrChannelArchiveSpace
	}
	if usage.Bytes < partialSize || usage.Bytes-partialSize > quota-payload.SourceBytes {
		root.Close()
		return nil, "", "", 0, ErrChannelArchiveSpace
	}
	if aggregate.Bytes < partialSize || aggregate.Bytes-partialSize > aggregateQuota-payload.SourceBytes {
		root.Close()
		return nil, "", "", 0, ErrChannelArchiveSpace
	}
	if err = m.checkFreeSpace(payload.SourceBytes - partialSize); err != nil {
		root.Close()
		return nil, "", "", 0, err
	}
	return root, finalName, partialName, partialSize, nil
}

func (m ChannelArchiveJobs) Resume(ctx context.Context, snapshot jobs.Job) (jobs.Job, error) {
	if !m.valid() || snapshot.Kind != jobs.ChannelArchiveKind ||
		(snapshot.State != jobs.NeedsReview && snapshot.State != jobs.WaitingSpace) ||
		snapshot.CancelRequested || snapshot.LeaseToken != "" || snapshot.Attempts < 1 {
		return jobs.Job{}, jobs.ErrConflict
	}
	payload, err := jobs.ParseChannelArchivePayload(snapshot.Payload)
	if err != nil || payload.ChannelID != snapshot.ChannelID ||
		len(snapshot.DependsOn) != 1 || snapshot.DependsOn[0] != payload.SourceJobID {
		return jobs.Job{}, jobs.ErrConflict
	}
	if _, err = m.source(ctx, payload); err != nil {
		return jobs.Job{}, err
	}
	release, err := m.Library.Acquire(ctx)
	if err != nil {
		return jobs.Job{}, err
	}
	defer release()
	root, finalName, _, _, err := m.inspectResume(ctx, payload)
	if err != nil {
		return jobs.Job{}, err
	}
	defer root.Close()
	if err = verifyChannelArchiveFile(ctx, root, finalName, payload); err == nil {
		var receipt jobs.ChannelArchiveReceipt
		if len(snapshot.Result) != 0 {
			receipt, err = jobs.ReadChannelArchiveReceipt(snapshot.Result, payload)
			if err != nil {
				return jobs.Job{}, err
			}
		} else {
			receipt = channelArchiveReceipt(payload, time.Now().UTC())
		}
		if err = CheckWorkflowEffect(ctx); err != nil {
			return jobs.Job{}, err
		}
		return m.Library.Store.CompleteChannelArchive(ctx, snapshot, receipt)
	} else if !errors.Is(err, os.ErrNotExist) {
		return jobs.Job{}, err
	}
	if len(snapshot.Result) != 0 {
		return jobs.Job{}, jobs.ErrConflict
	}
	if err = m.Library.VerifyIntegrity(ctx, payload.AssetID); err != nil {
		return jobs.Job{}, jobs.ErrConflict
	}
	_, partialName, err := channelArchiveName(payload)
	if err != nil {
		return jobs.Job{}, err
	}
	partialInfo, partialErr := root.Lstat(partialName)
	if partialErr == nil && partialInfo.Size() > 0 {
		asset, source, openErr := m.Library.OpenAsset(ctx, payload.AssetID)
		if openErr != nil || asset.Bytes != payload.SourceBytes || asset.SHA256 != payload.SourceSHA256 {
			return jobs.Job{}, jobs.ErrConflict
		}
		defer source.Close()
		partial, openErr := root.Open(partialName)
		if openErr != nil {
			return jobs.Job{}, jobs.ErrConflict
		}
		opened, statErr := partial.Stat()
		if statErr != nil || !opened.Mode().IsRegular() || !os.SameFile(partialInfo, opened) ||
			!channelArchiveSafeHandle(partial, false) {
			partial.Close()
			return jobs.Job{}, jobs.ErrConflict
		}
		prefixHash, verifyErr := verifyChannelArchivePrefix(ctx, source, partial, partialInfo.Size(), payload.SourceBytes)
		partial.Close()
		if verifyErr != nil || (partialInfo.Size() == payload.SourceBytes &&
			hex.EncodeToString(prefixHash.Sum(nil)) != payload.SourceSHA256) {
			return jobs.Job{}, jobs.ErrConflict
		}
	} else if partialErr != nil && !errors.Is(partialErr, os.ErrNotExist) {
		return jobs.Job{}, jobs.ErrConflict
	}
	if err = CheckWorkflowEffect(ctx); err != nil {
		return jobs.Job{}, err
	}
	return m.Library.Store.ResumeChannelArchive(ctx, snapshot)
}

func channelArchiveReceipt(payload jobs.ChannelArchivePayload, completed time.Time) jobs.ChannelArchiveReceipt {
	path, _ := jobs.ChannelArchiveRelativePath(payload)
	return jobs.ChannelArchiveReceipt{
		Version: jobs.ChannelArchiveReceiptVersion, ChannelID: payload.ChannelID,
		SourceJobID: payload.SourceJobID, AssetID: payload.AssetID,
		SHA256: payload.SourceSHA256, Bytes: payload.SourceBytes, Name: payload.Name,
		Path: path, Status: "complete", CompletedAt: completed.UTC(),
	}
}

func (m ChannelArchiveJobs) archive(ctx context.Context, job jobs.Job, progress func(int) error) jobs.Outcome {
	if !m.valid() || job.Kind != jobs.ChannelArchiveKind || job.State != jobs.Running ||
		job.LeaseToken == "" || progress == nil || len(job.DependsOn) != 1 {
		return fail(jobs.ErrInvalid)
	}
	payload, err := jobs.ParseChannelArchivePayload(job.Payload)
	if err != nil || payload.ChannelID != job.ChannelID || job.DependsOn[0] != payload.SourceJobID {
		return fail(jobs.ErrConflict)
	}
	proof, err := m.source(ctx, payload)
	if err != nil {
		return jobs.Outcome{State: jobs.NeedsReview, Message: "The verified source identity changed; archive copy was not started."}
	}
	if err = m.Library.Store.CheckLeaseChecked(ctx, job); err != nil {
		return downloadLeaseDenied()
	}
	release, err := m.Library.Acquire(ctx)
	if err != nil {
		return fail(err)
	}
	defer release()
	if err = CheckWorkflowEffect(ctx); err != nil {
		return jobs.Outcome{State: jobs.NeedsReview, Message: "Workflow association changed; no new archive copy started."}
	}
	root, finalName, partialName, partialSize, err := m.inspectResume(ctx, payload)
	if err != nil {
		if errors.Is(err, assets.ErrSpace) || errors.Is(err, ErrChannelArchiveSpace) {
			return jobs.Outcome{State: jobs.WaitingSpace, Message: "Channel archive disk reserve, quota or retained-partial budget reached."}
		}
		return jobs.Outcome{State: jobs.NeedsReview, Message: "Channel archive destination or retained partial requires review."}
	}
	defer root.Close()
	if err = verifyChannelArchiveFile(ctx, root, finalName, payload); err == nil {
		if err = CheckWorkflowEffect(ctx); err != nil {
			return jobs.Outcome{State: jobs.NeedsReview, Message: "Existing archive retained; workflow association changed before receipt verification."}
		}
		return jobs.Outcome{State: jobs.Succeeded, Result: marshalChannelArchiveReceipt(payload, time.Now().UTC())}
	} else if !errors.Is(err, os.ErrNotExist) {
		return jobs.Outcome{State: jobs.NeedsReview, Message: "An existing channel archive file does not match the pinned source SHA."}
	}
	asset, source, err := m.Library.OpenAsset(ctx, payload.AssetID)
	if err != nil || asset.ID != proof.Asset.ID || asset.SHA256 != payload.SourceSHA256 || asset.Bytes != payload.SourceBytes {
		return jobs.Outcome{State: jobs.NeedsReview, Message: "The primary source file is unavailable or no longer matches its verified catalog identity."}
	}
	defer source.Close()
	if err = progress(10); err != nil {
		return downloadLeaseDenied()
	}
	partialInfo, partialErr := root.Lstat(partialName)
	var partial *os.File
	var prefixHash hash.Hash = sha256.New()
	if errors.Is(partialErr, os.ErrNotExist) {
		partial, err = root.OpenFile(partialName, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if err != nil {
			return archiveCopyFailure(ctx, err)
		}
	} else if partialErr != nil {
		return jobs.Outcome{State: jobs.NeedsReview, Message: "The retained channel archive partial cannot be inspected."}
	} else {
		if !partialInfo.Mode().IsRegular() || partialInfo.Mode()&os.ModeSymlink != 0 || partialInfo.Size() != partialSize {
			return jobs.Outcome{State: jobs.NeedsReview, Message: "The retained channel archive partial changed before resume."}
		}
		readPartial, openErr := root.Open(partialName)
		if openErr != nil {
			return jobs.Outcome{State: jobs.NeedsReview, Message: "The retained channel archive partial cannot be opened."}
		}
		opened, statErr := readPartial.Stat()
		if statErr != nil || !opened.Mode().IsRegular() || !os.SameFile(partialInfo, opened) ||
			!channelArchiveSafeHandle(readPartial, false) {
			readPartial.Close()
			return jobs.Outcome{State: jobs.NeedsReview, Message: "The retained channel archive partial identity changed."}
		}
		prefixHash, err = verifyChannelArchivePrefix(ctx, source, readPartial, partialSize, payload.SourceBytes)
		readPartial.Close()
		if err != nil {
			return jobs.Outcome{State: jobs.NeedsReview, Message: "The retained channel archive partial is not an exact prefix of the verified source."}
		}
		partial, err = root.OpenFile(partialName, os.O_WRONLY|os.O_APPEND, 0600)
		if err != nil {
			return jobs.Outcome{State: jobs.NeedsReview, Message: "The retained channel archive partial cannot be resumed."}
		}
		opened, statErr = partial.Stat()
		latest, latestErr := root.Lstat(partialName)
		if statErr != nil || latestErr != nil || !opened.Mode().IsRegular() ||
			!os.SameFile(opened, latest) || !os.SameFile(opened, partialInfo) ||
			opened.Size() != partialSize || !channelArchiveSafeHandle(partial, false) {
			partial.Close()
			return jobs.Outcome{State: jobs.NeedsReview, Message: "The retained channel archive partial changed during resume."}
		}
	}
	if !channelArchiveSafeHandle(partial, false) {
		partial.Close()
		return jobs.Outcome{State: jobs.NeedsReview, Message: "The channel archive partial must be an independent file."}
	}
	copyErr := copyChannelArchiveRemainder(ctx, m, source, partial, prefixHash, partialSize, payload.SourceBytes, payload.SourceSHA256)
	syncErr := partial.Sync()
	closeErr := partial.Close()
	if copyErr != nil || syncErr != nil || closeErr != nil {
		if copyErr != nil {
			return archiveCopyFailure(ctx, copyErr)
		}
		return jobs.Outcome{State: jobs.NeedsReview, Message: "The retained channel archive partial could not be flushed safely."}
	}
	if err = verifyChannelArchiveFile(ctx, root, partialName, payload); err != nil {
		return jobs.Outcome{State: jobs.NeedsReview, Message: "The staged archive copy failed independent SHA-256 verification."}
	}
	if err = m.Library.Store.CheckLeaseChecked(ctx, job); err != nil {
		return downloadLeaseDenied()
	}
	if err = progress(95); err != nil {
		return downloadLeaseDenied()
	}
	if err = CheckWorkflowEffect(ctx); err != nil {
		return jobs.Outcome{State: jobs.NeedsReview, Message: "Staged archive retained; workflow association changed before publication."}
	}
	if err = publishChannelArchive(root, partialName, finalName); err != nil {
		if errors.Is(err, os.ErrExist) {
			if verifyErr := verifyChannelArchiveFile(ctx, root, finalName, payload); verifyErr == nil {
				return jobs.Outcome{State: jobs.Succeeded, Result: marshalChannelArchiveReceipt(payload, time.Now().UTC())}
			}
		}
		return jobs.Outcome{State: jobs.NeedsReview, Message: "The channel archive destination already exists or could not be published without replacement."}
	}
	if err = verifyChannelArchiveFile(ctx, root, finalName, payload); err != nil {
		return jobs.Outcome{State: jobs.NeedsReview, Message: "The published channel archive copy failed its SHA-256 verification."}
	}
	if err = m.Library.Store.CheckLeaseChecked(ctx, job); err != nil {
		return jobs.Outcome{State: jobs.NeedsReview, Message: "The verified copy was published; reconcile its exact receipt after lease recovery."}
	}
	return jobs.Outcome{State: jobs.Succeeded, Result: marshalChannelArchiveReceipt(payload, time.Now().UTC())}
}

func copyChannelArchiveRemainder(ctx context.Context, manager ChannelArchiveJobs, source, partial *os.File, digest hash.Hash, offset, total int64, expectedSHA string) error {
	if _, err := source.Seek(offset, io.SeekStart); err != nil {
		return err
	}
	remaining := total - offset
	buffer := make([]byte, channelArchiveBufferBytes)
	for remaining > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		chunk := int64(len(buffer))
		if remaining < chunk {
			chunk = remaining
		}
		if err := manager.checkFreeSpace(chunk); err != nil {
			return err
		}
		n, readErr := io.ReadFull(source, buffer[:int(chunk)])
		if n > 0 {
			written, writeErr := partial.Write(buffer[:n])
			if written > 0 {
				_, _ = digest.Write(buffer[:written])
				remaining -= int64(written)
			}
			if writeErr != nil {
				return writeErr
			}
			if written != n {
				return io.ErrShortWrite
			}
		}
		if readErr != nil {
			return readErr
		}
	}
	if hex.EncodeToString(digest.Sum(nil)) != expectedSHA {
		return errors.New("channel archive source digest changed during copy")
	}
	return nil
}

func archiveCopyFailure(ctx context.Context, err error) jobs.Outcome {
	if errors.Is(err, assets.ErrSpace) || errors.Is(err, syscall.ENOSPC) {
		return jobs.Outcome{State: jobs.WaitingSpace, Message: "Channel archive copy paused at the disk reserve; its verified prefix was retained."}
	}
	if ctx.Err() != nil {
		return jobs.Outcome{State: jobs.Canceled, Message: "Channel archive copy interrupted; the bounded partial is retained for explicit review."}
	}
	return jobs.Outcome{State: jobs.NeedsReview, Message: "Channel archive copy failed; the retained partial requires inspection."}
}

func marshalChannelArchiveReceipt(payload jobs.ChannelArchivePayload, completed time.Time) json.RawMessage {
	result, err := json.Marshal(jobs.ChannelArchiveResult{Archive: channelArchiveReceipt(payload, completed)})
	if err != nil {
		return nil
	}
	return result
}
