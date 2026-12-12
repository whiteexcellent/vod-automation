package core

import (
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/jobs"
	"github.com/whiteexcellent/vod-automation/internal/remote"
)

const (
	agentInventoryMaxEntries = 1024
	agentInventoryMaxRecords = 128
	agentInventoryCursorTTL  = 2 * time.Minute
)

// One ephemeral directory iterator per local Agent. Keeping a cursor on the
// open directory bounds each page without walking every prior entry or
// sorting/allocating the entire directory. It is deliberately advisory: a
// directory changed during scanning is not a consistent snapshot.
type agentRecoveryInventoryCursor struct {
	file                    *os.File
	token                   string
	expires                 time.Time
	timer                   *time.Timer
	dataID, scope, deviceID string
}

type AgentRecoveryPage struct {
	Jobs       []AgentRecoveryStatus `json:"jobs"`
	NextCursor string                `json:"next_cursor"`
	Complete   bool                  `json:"complete"`
	Advisory   bool                  `json:"advisory"`
}

// Caller holds recoveryInventoryMu. Closing the iterator never removes or
// changes recovery records, spool files or source evidence.
func (a *Agent) closeRecoveryInventory() {
	if c := a.recoveryInventory; c != nil {
		if c.timer != nil {
			c.timer.Stop()
		}
		_ = c.file.Close()
		a.recoveryInventory = nil
	}
}

func (a *Agent) RecoveryStatusPage(ctx context.Context, cursor string) (AgentRecoveryPage, error) {
	var zero AgentRecoveryPage
	if a == nil || ctx == nil || a.ResumableLibrary == nil || a.ResumableLibrary.Store == nil || (cursor != "" && !validAgentOpaqueID(cursor)) {
		return zero, jobs.ErrInvalid
	}
	a.recoveryInventoryMu.Lock()
	defer a.recoveryInventoryMu.Unlock()
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	if cursor == "" {
		a.closeRecoveryInventory()
	} else if a.recoveryInventory == nil || a.recoveryInventory.token != cursor {
		return zero, jobs.ErrConflict
	} else if !time.Now().Before(a.recoveryInventory.expires) {
		a.closeRecoveryInventory()
		return zero, jobs.ErrConflict
	}
	keep := false
	defer func() {
		if !keep {
			a.closeRecoveryInventory()
		}
	}()
	dir, err := agentRecoveryDirectory(a.ResumableLibrary)
	if err != nil {
		return zero, err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return zero, err
	}
	defer root.Close()
	dataID, err := a.ResumableLibrary.Store.DataID(ctx)
	if err != nil {
		return zero, err
	}
	device := a.Credentials.Device
	if !validAgentOpaqueID(device.ID) || !validAgentScope(device.Scope) {
		return zero, jobs.ErrConflict
	}
	if cursor == "" {
		file, e := os.Open(dir)
		if e != nil {
			return zero, e
		}
		a.recoveryInventory = &agentRecoveryInventoryCursor{file: file, dataID: dataID, scope: device.Scope, deviceID: device.ID}
	}
	c := a.recoveryInventory
	st, e := c.file.Stat()
	current, e2 := root.Stat(".")
	if e != nil || e2 != nil || !st.IsDir() || !os.SameFile(st, current) || c.dataID != dataID || c.scope != device.Scope || c.deviceID != device.ID {
		return zero, jobs.ErrConflict
	}
	page := AgentRecoveryPage{Jobs: make([]AgentRecoveryStatus, 0, agentInventoryMaxRecords), Advisory: true}
	records := 0
	for scanned := 0; scanned < agentInventoryMaxEntries && records < agentInventoryMaxRecords; scanned++ {
		if err = ctx.Err(); err != nil {
			return zero, err
		}
		entries, e := c.file.ReadDir(1)
		if e != nil && !errors.Is(e, io.EOF) {
			return zero, e
		}
		if len(entries) == 0 {
			if !errors.Is(e, io.EOF) {
				return zero, jobs.ErrConflict
			}
			page.Complete = true
			return page, nil
		}
		name := entries[0].Name()
		if !strings.HasPrefix(name, ".") || !strings.HasSuffix(name, ".agent-recovery.json") {
			continue
		}
		records++
		r, e := readAgentRecoveryFile(root, name)
		if e != nil {
			page.Jobs = append(page.Jobs, AgentRecoveryStatus{Phase: "needs_review", Reason: "local_checkpoint_invalid"})
			continue
		}
		if r.Scope != c.scope || r.DeviceID != c.deviceID {
			continue
		}
		if r.DataID != c.dataID || name != agentRecoveryFilename(remote.Job{ID: r.JobID, Scope: r.Scope}) {
			page.Jobs = append(page.Jobs, AgentRecoveryStatus{JobID: r.JobID, Phase: "needs_review", Reason: "local_identity_mismatch"})
			continue
		}
		// Historical seal evidence is identified, but no local bytes are
		// verified in the list. Explicit per-job inspection is required.
		status := AgentRecoveryStatus{JobID: r.JobID, Phase: string(r.Phase), CoordinatorProof: validAgentSealedProof(r), Reason: "inspect_exact_job"}
		if r.Phase == agentRecoveryFinished {
			status.Reason = "already_finished"
		}
		page.Jobs = append(page.Jobs, status)
	}
	if err = ctx.Err(); err != nil {
		return zero, err
	}
	page.NextCursor, err = remote.NewAttemptID()
	if err != nil {
		return zero, err
	}
	if c.timer != nil {
		c.timer.Stop()
	}
	c.token = page.NextCursor
	c.expires = time.Now().Add(agentInventoryCursorTTL)
	token := c.token
	c.timer = time.AfterFunc(agentInventoryCursorTTL, func() {
		a.recoveryInventoryMu.Lock()
		defer a.recoveryInventoryMu.Unlock()
		if a.recoveryInventory == c && c.token == token {
			a.closeRecoveryInventory()
		}
	})
	keep = true
	return page, nil
}

// RecoveryStatus verifies precisely one same-device local record. The
// directory scan size cannot deny inspection of this exact job. No remote
// requests, source fetches, writes to evidence, or recovery are performed.
func (a *Agent) RecoveryStatus(ctx context.Context, id string) (AgentRecoveryStatus, error) {
	var zero AgentRecoveryStatus
	if a == nil || ctx == nil || !validAgentOpaqueID(id) || a.ResumableLibrary == nil || a.ResumableLibrary.Store == nil {
		return zero, jobs.ErrInvalid
	}
	device := a.Credentials.Device
	if !validAgentOpaqueID(device.ID) || !validAgentScope(device.Scope) {
		return zero, jobs.ErrConflict
	}
	dir, err := agentRecoveryDirectory(a.ResumableLibrary)
	if err != nil {
		return zero, err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return zero, err
	}
	defer root.Close()
	job := remote.Job{ID: id, Scope: device.Scope, OwnerID: device.ID}
	name := agentRecoveryFilename(job)
	r, err := readAgentRecoveryFile(root, name)
	if err != nil {
		return zero, err
	}
	dataID, err := a.ResumableLibrary.Store.DataID(ctx)
	if err != nil {
		return zero, err
	}
	if r.JobID != id || r.Scope != device.Scope || r.DeviceID != device.ID || r.DataID != dataID {
		return zero, jobs.ErrConflict
	}
	if r.Phase == agentRecoveryFinished {
		return AgentRecoveryStatus{JobID: id, Phase: string(r.Phase), CoordinatorProof: validAgentSealedProof(r), Reason: "already_finished"}, nil
	}
	got, hls, receiptSHA, prefix, verified, spool, e := inspectAgentRecoverySource(ctx, a.ResumableLibrary, r)
	if err = ctx.Err(); err != nil {
		return zero, err
	}
	status := AgentRecoveryStatus{JobID: id, Phase: string(r.Phase), SourceVerified: verified, SpoolVerified: spool, CoordinatorProof: validAgentSealedProof(r)}
	// Reject a concurrent or substituted journal read, even if the source
	// happened to hash to the same bytes during the long inspection.
	latest, err := readAgentRecoveryFile(root, name)
	if err != nil || !sameAgentRecoveryWrite(latest, r) {
		return zero, jobs.ErrConflict
	}
	if e != nil || !verified || (!spool && !validAgentSealedProof(r)) {
		status.Phase = "needs_review"
		status.Reason = "local_source_receipt_unverified"
		return status, nil
	}
	if _, _, e = inspectAgentPending(root, job, r, got, hls, receiptSHA, prefix, spool); e != nil {
		status.Phase = "needs_review"
		status.Reason = "local_checkpoint_invalid"
		return status, nil
	}
	status.RecoveryAvailable = true
	if r.Phase == agentRecoveryDownloading {
		status.Reason = "published_receipt_pending_recovery"
	}
	return status, nil
}
