package jobs

import (
	"context"
	"database/sql"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/resource"
)

// A measured total contains only settled payload whose entire reservation
// interval falls within the period. Boundary totals contain measured bytes
// with ambiguous period attribution; each overlapping period charges all of
// them. Unsettled totals are full grants, not measured consumption.
type ResourceBudgetPeriodUsage struct {
	Complete                                   bool
	MeasuredDownloadBytes, MeasuredUploadBytes int64
	BoundaryDownloadBytes, BoundaryUploadBytes int64
	ReservedDownloadBytes, ReservedUploadBytes int64
	ChargeBytes                                int64
}

type ResourceBudgetUsage struct {
	resource.PeriodKeys
	CoverageStartedAt    *time.Time
	ContinuityUnverified bool
	AsOf                 time.Time
	Daily, Monthly       ResourceBudgetPeriodUsage
}

func (v ResourceBudgetUsage) snapshot(settings resource.Settings) resource.UsageSnapshot {
	known := v.CoverageStartedAt != nil &&
		(settings.Transfer.DailyBytes == 0 || v.Daily.Complete) &&
		(settings.Transfer.MonthlyBytes == 0 || v.Monthly.Complete)
	return resource.UsageSnapshot{Known: known, PeriodKeys: v.PeriodKeys, DailyBytes: v.Daily.ChargeBytes, MonthlyBytes: v.Monthly.ChargeBytes}
}

// ResourceBudgetUsage uses the current persisted time zone and one consistent
// read transaction. Incomplete coverage is explicit even when no rows exist.
func (s *Store) ResourceBudgetUsage(ctx context.Context) (ResourceBudgetUsage, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return ResourceBudgetUsage{}, err
	}
	defer tx.Rollback()
	m, err := budgetMetadata(ctx, tx)
	if err != nil {
		return ResourceBudgetUsage{}, err
	}
	settings, err := budgetSettings(ctx, tx)
	if err != nil {
		return ResourceBudgetUsage{}, err
	}
	policy, err := settings.CompileTransferPolicy()
	if err != nil {
		return ResourceBudgetUsage{}, err
	}
	now, err := budgetClock(ctx, tx, m)
	if err != nil {
		return ResourceBudgetUsage{}, err
	}
	v, _, err := budgetUsageAt(ctx, tx, settings, policy, m, now)
	if err != nil {
		return ResourceBudgetUsage{}, err
	}
	if err = tx.Commit(); err != nil {
		return ResourceBudgetUsage{}, err
	}
	return v, nil
}

type budgetPeriod struct {
	start, end time.Time
	continuous bool
}

// budgetCalendarPeriods calculates UTC interval envelopes of the current
// local calendar day/month. It intersects every constant-offset zone segment
// with the local calendar interval rather than trusting time.Date at ambiguous
// or nonexistent local midnight. Rare disjoint periods are overcharged, not
// undercharged, and never labeled exact measured totals.
func budgetCalendarPeriods(now time.Time, zone string) (budgetPeriod, budgetPeriod, error) {
	loc, err := time.LoadLocation(zone)
	if err != nil || zone == "Local" {
		return budgetPeriod{}, budgetPeriod{}, ErrInvalid
	}
	t := now.In(loc)
	if t.Year() < 1970 || t.Year() >= 9999 {
		return budgetPeriod{}, budgetPeriod{}, ErrInvalid
	}
	y, m, d := t.Date()
	dayStart := time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
	monthStart := time.Date(y, m, 1, 0, 0, 0, 0, time.UTC)
	day, err := budgetCalendarEnvelope(loc, dayStart, dayStart.AddDate(0, 0, 1))
	if err != nil {
		return budgetPeriod{}, budgetPeriod{}, err
	}
	month, err := budgetCalendarEnvelope(loc, monthStart, monthStart.AddDate(0, 1, 0))
	if err != nil {
		return budgetPeriod{}, budgetPeriod{}, err
	}
	if now.Before(day.start) || !now.Before(day.end) || day.start.Before(month.start) || day.end.After(month.end) {
		return budgetPeriod{}, budgetPeriod{}, ErrInvalid
	}
	return day, month, nil
}

func budgetCalendarEnvelope(loc *time.Location, wallStart, wallEnd time.Time) (budgetPeriod, error) {
	// All accepted IANA offsets are inside +/-24h. Keep an extra margin and
	// reject an out-of-range zone or unexpectedly large transition count.
	cursor, limit := wallStart.Add(-26*time.Hour), wallEnd.Add(26*time.Hour)
	var out budgetPeriod
	out.continuous = true
	for n := 0; cursor.Before(limit); n++ {
		if n >= 128 {
			return budgetPeriod{}, ErrInvalid
		}
		local := cursor.In(loc)
		_, offset := local.Zone()
		if offset <= -24*3600 || offset >= 24*3600 {
			return budgetPeriod{}, ErrInvalid
		}
		_, zoneEnd := local.ZoneBounds()
		segmentEnd := limit
		if !zoneEnd.IsZero() && zoneEnd.Before(segmentEnd) {
			segmentEnd = zoneEnd
		}
		if !segmentEnd.After(cursor) {
			return budgetPeriod{}, ErrInvalid
		}
		start, end := wallStart.Add(-time.Duration(offset)*time.Second), wallEnd.Add(-time.Duration(offset)*time.Second)
		if start.Before(cursor) {
			start = cursor
		}
		if end.After(segmentEnd) {
			end = segmentEnd
		}
		if start.Before(end) {
			if out.start.IsZero() {
				out.start = start
			} else if start.After(out.end) {
				out.continuous = false
			}
			out.end = end
		}
		cursor = segmentEnd
	}
	if out.start.IsZero() || !out.start.Before(out.end) {
		return budgetPeriod{}, ErrInvalid
	}
	return out, nil
}

func budgetUsageAt(ctx context.Context, tx *sql.Tx, settings resource.Settings, policy resource.TransferPolicy, m budgetMeta, now time.Time) (ResourceBudgetUsage, budgetPeriod, error) {
	keys, err := policy.Period(now)
	if err != nil {
		return ResourceBudgetUsage{}, budgetPeriod{}, err
	}
	day, month, err := budgetCalendarPeriods(now, keys.Zone)
	if err != nil {
		return ResourceBudgetUsage{}, budgetPeriod{}, err
	}
	v := ResourceBudgetUsage{PeriodKeys: keys, AsOf: now, ContinuityUnverified: m.restoreState == budgetRestoreUnverified}
	if m.start.Valid && !v.ContinuityUnverified {
		start := time.UnixMilli(m.start.Int64).UTC()
		v.CoverageStartedAt = &start
	}
	v.Daily, err = budgetPeriodUsage(ctx, tx, m, day)
	if err != nil {
		return ResourceBudgetUsage{}, budgetPeriod{}, err
	}
	v.Monthly, err = budgetPeriodUsage(ctx, tx, m, month)
	if err != nil {
		return ResourceBudgetUsage{}, budgetPeriod{}, err
	}
	if v.Daily.ChargeBytes > v.Monthly.ChargeBytes {
		return ResourceBudgetUsage{}, budgetPeriod{}, ErrInvalid
	}
	return v, day, nil
}

func budgetPeriodUsage(ctx context.Context, tx *sql.Tx, m budgetMeta, p budgetPeriod) (ResourceBudgetPeriodUsage, error) {
	// The ledger contains no per-period counters to reset or silently
	// misattribute after a zone change. The two indexed branches charge
	// outstanding grants indefinitely and settled intervals conservatively.
	start, end := p.start.UnixMilli(), p.end.UnixMilli()
	complete := m.restoreState != budgetRestoreUnverified && m.start.Valid && m.start.Int64 <= start
	rows, err := tx.QueryContext(ctx, `SELECT direction,bucket,SUM(bytes) FROM (
		SELECT direction,2 AS bucket,granted_bytes AS bytes FROM resource_budget_chunks
			WHERE settled_ms IS NULL AND reserved_ms<?
		UNION ALL
		SELECT direction,CASE WHEN ? AND reserved_ms>=? AND settled_ms<? THEN 0 ELSE 1 END AS bucket,
			actual_bytes AS bytes FROM resource_budget_chunks WHERE settled_ms IS NOT NULL
			AND settled_ms>=? AND reserved_ms<?
	) GROUP BY direction,bucket`, end, p.continuous, start, end, start, end)
	if err != nil {
		return ResourceBudgetPeriodUsage{}, err
	}
	defer rows.Close()
	v := ResourceBudgetPeriodUsage{Complete: complete}
	const maxCharge = int64(MaxResourceBudgetRows) * resource.MaxTransferChunkBytes
	for rows.Next() {
		var direction resource.Direction
		var bucket int
		var bytes int64
		if err = rows.Scan(&direction, &bucket, &bytes); err != nil {
			return ResourceBudgetPeriodUsage{}, err
		}
		if bytes < 0 || bytes > maxCharge-v.ChargeBytes {
			return ResourceBudgetPeriodUsage{}, ErrInvalid
		}
		v.ChargeBytes += bytes
		switch {
		case direction == resource.Download && bucket == 0:
			v.MeasuredDownloadBytes = bytes
		case direction == resource.Upload && bucket == 0:
			v.MeasuredUploadBytes = bytes
		case direction == resource.Download && bucket == 1:
			v.BoundaryDownloadBytes = bytes
		case direction == resource.Upload && bucket == 1:
			v.BoundaryUploadBytes = bytes
		case direction == resource.Download && bucket == 2:
			v.ReservedDownloadBytes = bytes
		case direction == resource.Upload && bucket == 2:
			v.ReservedUploadBytes = bytes
		default:
			return ResourceBudgetPeriodUsage{}, ErrInvalid
		}
	}
	if err = rows.Err(); err != nil {
		return ResourceBudgetPeriodUsage{}, err
	}
	return v, nil
}

// A grant ends at the lease deadline, local day boundary, next zone change,
// or current allowed-window end, whichever comes first. A late settlement
// still records facts and is charged conservatively across periods.
func budgetDeadline(now time.Time, day budgetPeriod, settings resource.Settings, keys resource.PeriodKeys, lease time.Time) (time.Time, error) {
	loc, err := time.LoadLocation(keys.Zone)
	if err != nil {
		return time.Time{}, ErrInvalid
	}
	local := now.In(loc)
	deadline := lease
	if day.end.Before(deadline) {
		deadline = day.end
	}
	_, zoneEnd := local.ZoneBounds()
	if !zoneEnd.IsZero() && zoneEnd.Before(deadline) {
		deadline = zoneEnd
	}
	if settings.Transfer.WindowEnabled {
		y, m, d := local.Date()
		minute := local.Hour()*60 + local.Minute()
		end := settings.Transfer.EndMinute
		wallEnd := time.Date(y, m, d, end/60, end%60, 0, 0, time.UTC)
		if settings.Transfer.StartMinute > end && minute >= settings.Transfer.StartMinute {
			wallEnd = wallEnd.AddDate(0, 0, 1)
		}
		_, offset := local.Zone()
		windowEnd := wallEnd.Add(-time.Duration(offset) * time.Second)
		if windowEnd.Before(deadline) {
			deadline = windowEnd
		}
	}
	deadline = time.UnixMilli(deadline.UnixMilli()).UTC()
	if !now.Before(deadline) {
		return time.Time{}, ErrConflict
	}
	return deadline, nil
}
