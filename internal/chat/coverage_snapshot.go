package chat

import (
	"context"
	"strings"
	"time"
)

// Coverage is deliberately independent of presentation filters. It
// streams only indexed timestamps and provenance, retaining at most 100
// interior gap intervals plus the two boundary intervals. Totals include
// omitted gaps; they describe lack of observations, not lost messages.
func (s archiveSnapshot) Coverage(ctx context.Context, channel string, start, end time.Time) (Coverage, error) {
	var c Coverage
	ctx, cancel, err := s.operationContext(ctx)
	if err != nil {
		return c, err
	}
	defer cancel()
	channel = strings.ToLower(channel)
	a, b := start.UnixMilli(), end.UnixMilli()
	if !slugPattern.MatchString(channel) || b <= a || start.IsZero() || end.IsZero() || end.Sub(start) > 31*24*time.Hour {
		return c, ErrInvalid
	}
	rows, err := s.tx.QueryContext(ctx, `SELECT ts_ms,source FROM messages WHERE channel=? AND ts_ms>=? AND ts_ms<? ORDER BY ts_ms,message_id`, channel, a, b)
	if err != nil {
		return c, err
	}
	defer rows.Close()
	c.Reason = "Observed messages only; silence and delivery gaps cannot be distinguished without independent coverage evidence."
	c.GapThresholdMS = 5 * 60 * 1000
	c.Unobserved = make([]UnobservedRange, 0, 102)
	add := func(x, y int64, reason string, retain bool) {
		if y <= x {
			return
		}
		c.UnobservedMS += y - x
		if retain {
			c.Unobserved = append(c.Unobserved, UnobservedRange{Start: time.UnixMilli(x).UTC(), End: time.UnixMilli(y).UTC(), Reason: reason})
		}
	}
	var prior int64
	for rows.Next() {
		if err = ctx.Err(); err != nil {
			return Coverage{}, err
		}
		var ms int64
		var source string
		if err = rows.Scan(&ms, &source); err != nil {
			return Coverage{}, err
		}
		if c.ObservedCount == 0 {
			t := time.UnixMilli(ms).UTC()
			c.First = &t
			add(a, ms, "before_first_observation", true)
		} else if ms-prior >= c.GapThresholdMS {
			c.InteriorGapCount++
			retain := c.InteriorGapCount <= 100
			if !retain {
				c.Truncated = true
				c.OmittedInteriorGaps++
			}
			add(prior, ms, "silence_or_delivery_gap", retain)
		}
		prior = ms
		c.ObservedCount++
		switch source {
		case "official_webhook":
			c.OfficialCount++
		case "imported":
			c.ImportedCount++
		default:
			c.OtherSourceCount++
		}
	}
	if err = rows.Err(); err != nil {
		return Coverage{}, err
	}
	if c.ObservedCount == 0 {
		add(a, b, "no_observations", true)
	} else {
		t := time.UnixMilli(prior).UTC()
		c.Last = &t
		add(prior, b, "after_last_observation", true)
	}
	return c, ctx.Err()
}
