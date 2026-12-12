package adminauth

import "time"

const (
	RateWindow      = time.Minute
	LoginGlobalRate = 12
	LoginPeerRate   = 8
	APIGlobalRate   = 1200
	APIPeerRate     = 600
)

// Fixed-window rate limiting, with constant memory and no attacker-controlled
// key creation. Both budgets must admit a request. The peer key comes only
// from the validated loopback socket family.
type limiter struct {
	start time.Time
	count [3]int
}

func (l *limiter) allow(now time.Time, peer, globalLimit, peerLimit int) bool {
	if peer != 1 && peer != 2 {
		return false
	}
	if l.start.IsZero() || now.Sub(l.start) >= RateWindow {
		l.start = now
		l.count = [3]int{}
	}
	if l.count[0] >= globalLimit || l.count[peer] >= peerLimit {
		return false
	}
	l.count[0]++
	l.count[peer]++
	return true
}
