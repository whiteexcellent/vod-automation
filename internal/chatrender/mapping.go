package chatrender

import "time"

// Windowed rendering can cover a full multi-day project without putting
// multi-day timestamps into any individual ASS file.
const MaxTimelineMS = int64(7 * 24 * time.Hour / time.Millisecond)

// TimelineMapping maps [ArchiveStart, ArchiveEnd) at unit speed to an
// explicit interval on the final timeline. The archive stores millisecond
// timestamps. Reject sub-ms boundaries rather than silently round.
type TimelineMapping struct {
	ArchiveStart       time.Time `json:"archive_start"`
	ArchiveEnd         time.Time `json:"archive_end"`
	TimelineStartMS    int64     `json:"timeline_start_ms"`
	TimelineDurationMS int64     `json:"timeline_duration_ms"`
}

func (m TimelineMapping) Validate() error {
	a, b := m.ArchiveStart, m.ArchiveEnd
	if a.IsZero() || b.IsZero() || a.UTC().Year() < 2000 || a.UTC().Year() > 2100 ||
		b.UTC().Year() < 2000 || b.UTC().Year() > 2101 ||
		!a.Equal(time.UnixMilli(a.UnixMilli())) || !b.Equal(time.UnixMilli(b.UnixMilli())) ||
		m.TimelineDurationMS < 10 || m.TimelineDurationMS > MaxTimelineMS ||
		m.TimelineStartMS < 0 || m.TimelineStartMS >= m.TimelineDurationMS {
		return ErrInvalid
	}
	duration := b.UnixMilli() - a.UnixMilli()
	if duration < 10 || duration > m.TimelineDurationMS-m.TimelineStartMS {
		return ErrInvalid
	}
	// ASS centisecond quantization must admit at least one instant.
	if (m.TimelineStartMS+9)/10 >= (m.TimelineStartMS+duration)/10 {
		return ErrInvalid
	}
	return nil
}
