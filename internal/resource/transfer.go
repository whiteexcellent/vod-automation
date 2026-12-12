package resource

import (
	"context"
	"time"
	_ "time/tzdata" // IANA zones on Windows even without a system tz database.
)

const (
	MaxQuotaBytes         int64 = 1 << 50 // exactly representable by JS clients
	MaxTransferChunkBytes int64 = 8 << 20
)

// TransferSettings governs aggregate payload bytes across upload and download.
// Zero quotas disable the corresponding limit; an empty zone means UTC.
// Windows are local wall-clock minutes, inclusive start and exclusive end.
type TransferSettings struct {
	DailyBytes         int64  `json:"daily_bytes,omitempty"`
	MonthlyBytes       int64  `json:"monthly_bytes,omitempty"`
	TimeZone           string `json:"time_zone,omitempty"`
	WindowEnabled      bool   `json:"window_enabled,omitempty"`
	StartMinute        int    `json:"start_minute,omitempty"`
	EndMinute          int    `json:"end_minute,omitempty"`
	BlockMetered       bool   `json:"block_metered,omitempty"`
	LiveBytesPerSecond int64  `json:"live_bytes_per_second,omitempty"`
}

func (s TransferSettings) location() (*time.Location, error) {
	if s.DailyBytes < 0 || s.DailyBytes > MaxQuotaBytes ||
		s.MonthlyBytes < 0 || s.MonthlyBytes > MaxQuotaBytes ||
		!ValidRate(s.LiveBytesPerSecond) ||
		s.StartMinute < 0 || s.StartMinute >= 1440 ||
		s.EndMinute < 0 || s.EndMinute >= 1440 ||
		(s.WindowEnabled && s.StartMinute == s.EndMinute) ||
		len(s.TimeZone) > 128 || s.TimeZone == "Local" {
		return nil, ErrInvalid
	}
	if s.TimeZone == "" || s.TimeZone == "UTC" {
		return time.UTC, nil
	}
	loc, err := time.LoadLocation(s.TimeZone)
	if err != nil {
		return nil, ErrInvalid
	}
	return loc, nil
}

type Direction string

const (
	Download Direction = "download"
	Upload   Direction = "upload"
)

// PeriodKeys identify the current calendar day and month in the configured
// zone. A durable ledger must classify UTC transfer records using this same
// zone (including after a configuration change), not the host's local zone.
type PeriodKeys struct {
	Zone  string `json:"zone"`
	Day   string `json:"day"`
	Month string `json:"month"`
}

// UsageSnapshot is supplied by the caller's durable ledger. Both totals must
// include measured payload bytes plus all outstanding reservations, including
// unresolved crash reservations. Known must never mean "assume zero".
type UsageSnapshot struct {
	Known bool
	PeriodKeys
	DailyBytes   int64
	MonthlyBytes int64
}

type TransferRequest struct {
	Direction             Direction
	Now                   time.Time
	Automatic             bool
	MeteredKnown          bool
	Metered               bool
	LiveKnown             bool
	Live                  bool
	ChannelBytesPerSecond int64
	JobBytesPerSecond     int64
	// RequestedBytes == 0 checks admission only. Unknown total sizes must
	// request bounded reservations before each actual payload chunk.
	RequestedBytes int64
	Usage          UsageSnapshot
}

type TransferReason string

const (
	TransferAllowed     TransferReason = "allowed"
	OutsideWindow       TransferReason = "outside_window"
	MeteredBlocked      TransferReason = "metered_blocked"
	MeteredUnknown      TransferReason = "metered_unknown"
	LiveUnknown         TransferReason = "live_unknown"
	UsageUnavailable    TransferReason = "usage_unavailable"
	DailyQuotaReached   TransferReason = "daily_quota_reached"
	MonthlyQuotaReached TransferReason = "monthly_quota_reached"
)

type TransferDecision struct {
	Allowed        bool           `json:"allowed"`
	Reason         TransferReason `json:"reason"`
	BytesPerSecond int64          `json:"bytes_per_second"`
	GrantBytes     int64          `json:"grant_bytes"`
	PeriodKeys
}

// TransferPolicy is an immutable compiled snapshot, safe for concurrent use.
// Planning is not an atomic reservation, transfer, or global rate limiter.
// A scheduler must evaluate it inside a durable reservation transaction and
// check policy again before each chunk; concurrent workers must share a ledger
// and a rate limiter. Active policy snapshots never imply retroactive charges.
type TransferPolicy struct {
	settings Settings
	loc      *time.Location
}

func (s Settings) CompileTransferPolicy() (TransferPolicy, error) {
	if err := s.validateBase(); err != nil {
		return TransferPolicy{}, err
	}
	loc, err := s.Transfer.location()
	if err != nil {
		return TransferPolicy{}, err
	}
	return TransferPolicy{settings: s, loc: loc}, nil
}

// PlanTransfer is the one-shot convenience API. For repeated planning use a
// compiled policy so loading the time zone is not repeated for every chunk.
func (s Settings) PlanTransfer(ctx context.Context, req TransferRequest) (TransferDecision, error) {
	if err := ctx.Err(); err != nil {
		return TransferDecision{}, err
	}
	p, err := s.CompileTransferPolicy()
	if err != nil {
		return TransferDecision{}, err
	}
	return p.Plan(ctx, req)
}

func (p TransferPolicy) Period(now time.Time) (PeriodKeys, error) {
	if p.loc == nil || now.IsZero() {
		return PeriodKeys{}, ErrInvalid
	}
	local := now.In(p.loc)
	if local.Year() < 1 || local.Year() > 9999 {
		return PeriodKeys{}, ErrInvalid
	}
	return PeriodKeys{Zone: p.loc.String(), Day: local.Format("2006-01-02"), Month: local.Format("2006-01")}, nil
}

func (p TransferPolicy) Plan(ctx context.Context, req TransferRequest) (TransferDecision, error) {
	if err := ctx.Err(); err != nil {
		return TransferDecision{}, err
	}
	if p.loc == nil || (req.Direction != Download && req.Direction != Upload) ||
		!ValidRate(req.ChannelBytesPerSecond) || !ValidRate(req.JobBytesPerSecond) ||
		req.RequestedBytes < 0 {
		return TransferDecision{}, ErrInvalid
	}
	keys, err := p.Period(req.Now)
	if err != nil {
		return TransferDecision{}, err
	}
	s := p.settings.Transfer
	deny := func(reason TransferReason) (TransferDecision, error) {
		return TransferDecision{Reason: reason, PeriodKeys: keys}, nil
	}
	if s.WindowEnabled {
		local := req.Now.In(p.loc)
		minute := local.Hour()*60 + local.Minute()
		start, end := s.StartMinute, s.EndMinute
		inWindow := minute >= start && minute < end
		if start > end {
			inWindow = minute >= start || minute < end
		}
		if !inWindow {
			return deny(OutsideWindow)
		}
	}
	if s.BlockMetered && req.Automatic {
		if !req.MeteredKnown {
			return deny(MeteredUnknown)
		}
		if req.Metered {
			return deny(MeteredBlocked)
		}
	}
	rate := p.settings.DownloadBytesPerSecond
	if req.Direction == Upload {
		rate = p.settings.UploadBytesPerSecond
	}
	rate = Limit(Limit(rate, req.ChannelBytesPerSecond), req.JobBytesPerSecond)
	if s.LiveBytesPerSecond > 0 {
		if !req.LiveKnown {
			return deny(LiveUnknown)
		}
		if req.Live {
			rate = Limit(rate, s.LiveBytesPerSecond)
		}
	}
	grant := min(req.RequestedBytes, MaxTransferChunkBytes)
	if s.DailyBytes > 0 || s.MonthlyBytes > 0 {
		u := req.Usage
		if !u.Known || u.Zone != keys.Zone || u.Month != keys.Month ||
			(s.DailyBytes > 0 && u.Day != keys.Day) ||
			u.DailyBytes < 0 || u.MonthlyBytes < 0 || u.DailyBytes > u.MonthlyBytes {
			return deny(UsageUnavailable)
		}
		if s.DailyBytes > 0 {
			if u.DailyBytes >= s.DailyBytes {
				return deny(DailyQuotaReached)
			}
			grant = min(grant, s.DailyBytes-u.DailyBytes)
		}
		if s.MonthlyBytes > 0 {
			if u.MonthlyBytes >= s.MonthlyBytes {
				return deny(MonthlyQuotaReached)
			}
			grant = min(grant, s.MonthlyBytes-u.MonthlyBytes)
		}
	}
	if err := ctx.Err(); err != nil {
		return TransferDecision{}, err
	}
	return TransferDecision{Allowed: true, Reason: TransferAllowed, BytesPerSecond: rate, GrantBytes: grant, PeriodKeys: keys}, nil
}
