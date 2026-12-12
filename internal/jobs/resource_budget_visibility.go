package jobs

import (
	"context"
	"database/sql"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/resource"
)

type ResourceBudgetPeriodView struct {
	Complete              bool  `json:"complete"`
	MeasuredDownloadBytes int64 `json:"measured_download_bytes"`
	MeasuredUploadBytes   int64 `json:"measured_upload_bytes"`
	BoundaryDownloadBytes int64 `json:"boundary_download_bytes"`
	BoundaryUploadBytes   int64 `json:"boundary_upload_bytes"`
	ReservedDownloadBytes int64 `json:"reserved_download_bytes"`
	ReservedUploadBytes   int64 `json:"reserved_upload_bytes"`
	ChargeBytes           int64 `json:"charge_bytes"`
}

func budgetPeriodView(v ResourceBudgetPeriodUsage) ResourceBudgetPeriodView {
	return ResourceBudgetPeriodView(v)
}

// ResourceBudgetRuntimeView distinguishes a saved preference from a live
// runtime and from complete period evidence. All amounts are application
// payload, not wire traffic, provider acknowledgements, or OS-wide quotas.
type ResourceBudgetRuntimeView struct {
	State                string                    `json:"state"`
	Scope                string                    `json:"scope"`
	RuntimeOptIn         bool                      `json:"runtime_opt_in"`
	SchemaPresent        bool                      `json:"schema_present"`
	ContinuityUnverified bool                      `json:"continuity_unverified"`
	CoverageStart        *time.Time                `json:"coverage_start,omitempty"`
	Rows                 int64                     `json:"rows"`
	DownloadPolicyAllows bool                      `json:"download_policy_allows"`
	UploadPolicyAllows   bool                      `json:"upload_policy_allows"`
	PeriodKeys           *resource.PeriodKeys      `json:"period_keys,omitempty"`
	Daily                *ResourceBudgetPeriodView `json:"daily,omitempty"`
	Monthly              *ResourceBudgetPeriodView `json:"monthly,omitempty"`
	Reason               string                    `json:"reason,omitempty"`
}

// ResourceRuntimeSnapshot returns settings, ledger evidence and current
// dispatch policy in one read transaction; never changes coverage or usage.
// runtimeOptIn is a trusted startup capability, never a request parameter.
func (s *Store) ResourceRuntimeSnapshot(ctx context.Context, runtimeOptIn bool) (resource.Snapshot, ResourceBudgetRuntimeView, error) {
	v := ResourceBudgetRuntimeView{State: "blocked", Scope: "local_media_payload", RuntimeOptIn: runtimeOptIn}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return resource.Snapshot{}, v, err
	}
	defer tx.Rollback()
	snapshot, err := readResourceSnapshot(ctx, tx)
	if err != nil {
		return resource.Snapshot{}, v, err
	}
	status, err := resourceBudgetStatusInSnapshot(ctx, tx)
	if err != nil {
		v.Reason = "Ledger state could not be verified."
		return snapshot, v, nil
	}
	v.SchemaPresent, v.ContinuityUnverified, v.CoverageStart, v.Rows = status.SchemaPresent, status.ContinuityUnverified, status.CoverageStart, status.Rows
	if status.SchemaPresent {
		m, e := budgetMetadata(ctx, tx)
		if e != nil {
			v.Reason = "Ledger state could not be verified."
			return snapshot, v, nil
		}
		policy, e := snapshot.Settings.CompileTransferPolicy()
		if e != nil {
			return snapshot, v, e
		}
		now, e := budgetClock(ctx, tx, m)
		if e != nil {
			v.Reason = "Ledger clock could not be verified."
			return snapshot, v, nil
		}
		usage, _, e := budgetUsageAt(ctx, tx, snapshot.Settings, policy, m, now)
		if e != nil {
			v.Reason = "Ledger usage could not be verified."
			return snapshot, v, nil
		}
		day, month := budgetPeriodView(usage.Daily), budgetPeriodView(usage.Monthly)
		v.PeriodKeys, v.Daily, v.Monthly = &usage.PeriodKeys, &day, &month
	}
	p, err := runnerResourcePolicyInTx(ctx, tx, false, runtimeOptIn, false)
	if err != nil {
		v.Reason = "Transfer admission could not be verified."
		return snapshot, v, nil
	}
	v.DownloadPolicyAllows, v.UploadPolicyAllows = p.downloadAllowed, p.uploadAllowed
	switch {
	case status.ContinuityUnverified:
		v.Reason = "Restored coverage is unverified; payload transfers are blocked."
	case runtimeOptIn && status.CoverageStart != nil:
		v.State = "local_payload_accounting"
		if !p.downloadAllowed || !p.uploadAllowed {
			v.Reason = "Current policy, incomplete period coverage or ledger capacity blocks new payload admission."
		}
	case !runtimeOptIn && p.downloadAllowed && p.uploadAllowed:
		v.State = "legacy_unmetered"
		v.Reason = "Aggregate payload accounting is not active."
	default:
		v.Reason = "Explicit local runtime activation and verified coverage are required."
	}
	if err = tx.Commit(); err != nil {
		return resource.Snapshot{}, v, err
	}
	return snapshot, v, nil
}
