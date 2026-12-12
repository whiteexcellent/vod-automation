package diagnostics

import (
	"sync"
	"time"
)

// Metric identifies a previously measured value. Boolean observations use
// 1 for yes and 0 for no; absence is represented by a nil value.
type Metric string

const (
	CPUPercent       Metric = "core_cpu_percent"
	ResidentBytes    Metric = "core_resident_bytes"
	SQLiteIntegrity  Metric = "sqlite_integrity_ok"
	DiskTotalBytes   Metric = "disk_total_bytes"
	DiskBytesFree    Metric = "disk_free_bytes"
	DiskReserveBytes Metric = "disk_reserve_bytes"
	QueuePending     Metric = "queue_pending"
	FFmpegReady      Metric = "ffmpeg_ready"
	FFprobeReady     Metric = "ffprobe_ready"
	OAuthConnected   Metric = "oauth_connected"
	AgentsConnected  Metric = "agents_connected"
	BackupHealthy    Metric = "backup_healthy"
	UpdateHealthy    Metric = "update_healthy"
)

var metrics = [...]Metric{CPUPercent, ResidentBytes, SQLiteIntegrity, DiskTotalBytes, DiskBytesFree, DiskReserveBytes, QueuePending, FFmpegReady, FFprobeReady, OAuthConnected, AgentsConnected, BackupHealthy, UpdateHealthy}

type Measurement struct {
	Value *uint64    `json:"value"`
	At    *time.Time `json:"observed_at"`
	State string     `json:"state"`
}
type HealthStore struct {
	mu      sync.RWMutex
	samples map[Metric]Measurement
}

func (s *HealthStore) Observe(m Metric, value uint64, at time.Time, verified bool) error {
	switch m {
	case CPUPercent:
		if value > 100 {
			return ErrInvalid
		}
	case SQLiteIntegrity, FFmpegReady, FFprobeReady, OAuthConnected, BackupHealthy, UpdateHealthy:
		if verified && value > 1 {
			return ErrInvalid
		}
	case ResidentBytes, DiskTotalBytes, DiskBytesFree, DiskReserveBytes, QueuePending, AgentsConnected:
	default:
		return ErrInvalid
	}
	if at.IsZero() || at.After(time.Now()) {
		return ErrInvalid
	}
	at = at.UTC()
	x := Measurement{At: &at, State: "unverified"}
	if verified {
		x.State = "current"
		x.Value = &value
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.samples == nil {
		s.samples = make(map[Metric]Measurement)
	}
	if old := s.samples[m]; old.At != nil && at.Before(*old.At) {
		return nil
	}
	s.samples[m] = x
	return nil
}
func (s *HealthStore) Snapshot(now time.Time, maxAge time.Duration) map[Metric]Measurement {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make(map[Metric]Measurement, len(metrics))
	for _, m := range metrics {
		x := s.samples[m]
		if x.At == nil || x.At.After(now) {
			x = Measurement{State: "unknown"}
		} else {
			at := *x.At
			x.At = &at
			if x.Value != nil {
				v := *x.Value
				x.Value = &v
				if maxAge <= 0 || now.Sub(at) > maxAge {
					x.State = "stale"
				}
			}
		}
		out[m] = x
	}
	return out
}

// SupportView discloses categorical current observations only. Counts and
// exact timestamps stay in the local health panel.
func (s *HealthStore) SupportView(now time.Time, age time.Duration) SupportHealth {
	samples := s.Snapshot(now, age)
	status := func(m Metric, flag bool) SupportStatus {
		x := samples[m]
		if x.State != "current" || x.Value == nil {
			return SupportUnknown
		}
		if flag && *x.Value == 0 {
			return SupportUnavailable
		}
		return SupportReady
	}
	h := SupportHealth{Database: status(SQLiteIntegrity, true), CPU: status(CPUPercent, false), Memory: status(ResidentBytes, false), Queue: status(QueuePending, false), FFmpeg: status(FFmpegReady, true), FFprobe: status(FFprobeReady, true), YouTubeOAuth: status(OAuthConnected, true), RemoteAgents: status(AgentsConnected, false), Backup: status(BackupHealthy, true)}
	free, reserve := samples[DiskBytesFree], samples[DiskReserveBytes]
	if free.State == "current" && reserve.State == "current" {
		h.Disk = SupportReady
		if *free.Value < *reserve.Value {
			h.Disk = SupportDegraded
		}
	}
	for _, x := range samples {
		if x.State == "stale" {
			h.Freshness = SupportStale
			break
		}
		if x.State == "current" {
			h.Freshness = SupportCurrent
		}
	}
	return h
}
