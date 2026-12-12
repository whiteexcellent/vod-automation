package core

import (
	"context"
	"errors"
	"io"
	"os"

	"github.com/whiteexcellent/vod-automation/internal/assets"
	"github.com/whiteexcellent/vod-automation/internal/download"
	"github.com/whiteexcellent/vod-automation/internal/jobs"
	"github.com/whiteexcellent/vod-automation/internal/remote"
)

// A pending write is evidence of an interrupted local CAS, never authority
// to transfer or finish. Only the precise successor of the committed record
// is admissible, and a changed fence must still be recovered at the coordinator.
func validAgentPendingSuccessor(current, pending agentRecoveryRecord, got download.Result, hls download.HLSResult, receiptSHA, prefix string, spoolVerified bool) bool {
	if !validAgentRecoveryRecord(current) || !validAgentRecoveryRecord(pending) || current.Revision == ^uint64(0) || current.Phase == agentRecoveryFinished {
		return false
	}
	expected := current
	expected.Revision++
	expected.Phase = pending.Phase
	rotated := current.LeaseFingerprintSHA256 != pending.LeaseFingerprintSHA256
	if rotated {
		if current.LeaseGeneration == ^uint64(0) || pending.LeaseGeneration != current.LeaseGeneration+1 || pending.LeaseUpdatedMS <= current.LeaseUpdatedMS {
			return false
		}
		expected.LeaseGeneration = pending.LeaseGeneration
		expected.LeaseFingerprintSHA256 = pending.LeaseFingerprintSHA256
		expected.LeaseUpdatedMS = pending.LeaseUpdatedMS
		if pending.Phase != agentRecoveryTransferring && pending.Phase != agentRecoverySealed {
			return false
		}
		if current.Phase == agentRecoverySealed && pending.Phase != agentRecoverySealed {
			return false
		}
	} else if agentRecoveryPhaseOrder(pending.Phase) != agentRecoveryPhaseOrder(current.Phase)+1 {
		return false
	}
	if current.Phase == agentRecoveryDownloading {
		// The first completed-source receipt must be independently verified;
		// never derive these values solely from the temporary journal.
		if !spoolVerified {
			return false
		}
		expected.SourceBytes, expected.SpoolBytes = got.Bytes, got.Bytes
		expected.SourceSHA256, expected.SpoolSHA256 = got.SHA256, got.SHA256
		expected.DownloaderResult, expected.DownloaderHLS = got, hls
		expected.DownloaderReceiptSHA256 = receiptSHA
	}
	if current.Phase != agentRecoverySealed && !spoolVerified {
		return false
	}
	if pending.Phase == agentRecoverySealed && current.Phase != agentRecoverySealed {
		if !agentRecoveryDigest(prefix) || pending.CoordinatorSealedProof.PrefixProof != prefix {
			return false
		}
		expected.CoordinatorSealedProof = pending.CoordinatorSealedProof
	}
	return sameAgentRecoveryWrite(expected, pending)
}

// Inspect under the journal lock when promoting. A finished successor is
// intentionally left pending until the existing authenticated terminal
// reconciliation confirms the exact original fence and sealed proof.
func inspectAgentPending(root *os.Root, job remote.Job, current agentRecoveryRecord, got download.Result, hls download.HLSResult, receiptSHA, prefix string, spoolVerified bool) (agentRecoveryRecord, bool, error) {
	pending, err := readAgentRecoveryFile(root, agentRecoveryTempFilename(job))
	if errors.Is(err, jobs.ErrNotFound) {
		return current, false, nil
	}
	if err != nil || !validAgentPendingSuccessor(current, pending, got, hls, receiptSHA, prefix, spoolVerified) {
		return current, false, jobs.ErrConflict
	}
	return pending, true, nil
}

// Re-read the exact pending file through a single-link opened handle, sync
// it, then recheck the named identity. Never discard a conflicting temp.
func syncAgentPending(root *os.Root, name string, expected agentRecoveryRecord) error {
	namedBefore, err := root.Lstat(name)
	if err != nil || !namedBefore.Mode().IsRegular() {
		return jobs.ErrConflict
	}
	f, err := root.OpenFile(name, os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() || !os.SameFile(namedBefore, st) || st.Size() <= 0 || st.Size() > agentRecoveryLimit || !agentRecoverySingleLink(f) {
		return jobs.ErrConflict
	}
	raw, err := io.ReadAll(io.LimitReader(f, agentRecoveryLimit+1))
	if err != nil || int64(len(raw)) != st.Size() {
		return jobs.ErrConflict
	}
	got, err := decodeAgentRecovery(raw)
	if err != nil || !sameAgentRecoveryWrite(got, expected) {
		return jobs.ErrConflict
	}
	if err = f.Sync(); err != nil {
		return err
	}
	named, err := root.Lstat(name)
	if err != nil || !named.Mode().IsRegular() || !os.SameFile(st, named) || named.Size() != st.Size() || !named.ModTime().Equal(st.ModTime()) {
		return jobs.ErrConflict
	}
	return f.Close()
}

func settleAgentPendingRecovery(ctx context.Context, lib *assets.Library, current agentRecoveryRecord, got download.Result, hls download.HLSResult, receiptSHA, prefix string, spoolVerified bool) (agentRecoveryRecord, bool, error) {
	dir, err := agentRecoveryDirectory(lib)
	if err != nil {
		return current, false, err
	}
	job := remote.Job{ID: current.JobID, Scope: current.Scope, OwnerID: current.DeviceID}
	out := current
	terminalPending := false
	err = withAgentRecoveryLock(dir, agentRecoveryLockFilename(job), func(root *os.Root) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		latest, err := readAgentRecoveryFile(root, agentRecoveryFilename(job))
		if err != nil || !sameAgentRecoveryWrite(latest, current) {
			return jobs.ErrConflict
		}
		pending, exists, err := inspectAgentPending(root, job, current, got, hls, receiptSHA, prefix, spoolVerified)
		if err != nil || !exists {
			return err
		}
		if pending.Phase == agentRecoveryFinished {
			terminalPending = true
			return nil
		}
		name := agentRecoveryTempFilename(job)
		if err = syncAgentPending(root, name, pending); err != nil {
			return err
		}
		if err = ctx.Err(); err != nil {
			return err
		}
		if err = replaceAgentRecovery(root, dir, name, agentRecoveryFilename(job)); err != nil {
			return err
		}
		out = pending
		return syncAgentRecoveryDir(root)
	})
	return out, terminalPending, err
}
