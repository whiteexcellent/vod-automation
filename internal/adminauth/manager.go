package adminauth

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"fmt"
	"net/http"
	"sync"
	"time"
)

const (
	MinSessionTTL      = time.Minute
	MaxSessionTTL      = 12 * time.Hour
	MinIdleTTL         = time.Minute
	MaxIdleTTL         = 30 * time.Minute
	MaxSessions        = 64
	MaxLeaseWatchers   = 128
	LeaseCheckInterval = time.Second
)

// Config is explicit; a missing setting cannot enable authentication with
// permissive defaults. Origin is the one direct loopback browser/CLI origin.
type Config struct {
	Origin      string
	SessionTTL  time.Duration
	IdleTTL     time.Duration
	MaxSessions int
}

// Grant's Secret fields redact formatting and JSON. Reveal each explicitly
// for the one authenticated response, with no-store and no response logging.
type Grant struct {
	Session       Secret    `json:"session"`
	CSRF          Secret    `json:"csrf"`
	ExpiresAt     time.Time `json:"expires_at"`
	IdleExpiresAt time.Time `json:"idle_expires_at"`
}

func (Grant) Format(f fmt.State, _ rune) { _, _ = f.Write([]byte("[ADMIN GRANT REDACTED]")) }

type session struct {
	occupied       int
	token, csrf    [sha256.Size]byte
	absolute, idle time.Time
	done           chan struct{}
}

// Lease is opaque and manager-bound. It allows the trusted integration to
// recheck an already authorized stream; it is never an HTTP credential.
type Lease struct {
	owner      *Manager
	token      [sha256.Size]byte
	generation uint64
	done       <-chan struct{}
}

func (Lease) Format(f fmt.State, _ rune) { _, _ = f.Write([]byte("[ADMIN LEASE REDACTED]")) }

var invalidLeaseDone = func() <-chan struct{} {
	ch := make(chan struct{})
	close(ch)
	return ch
}()

// Done closes on explicit revocation/rotation/manager close or when expiry
// is observed. Use Watch for active expiry checks even without new requests.
func (l Lease) Done() <-chan struct{} {
	if l.done == nil {
		return invalidLeaseDone
	}
	return l.done
}

// Manager holds bounded in-memory session verifiers only. Do not copy a
// Manager or expose its methods as unauthenticated management endpoints.
// Closing or restarting destroys every session.
type Manager struct {
	mu                   sync.Mutex
	self                 *Manager
	closed               bool
	boundary             boundary
	credential           [sha256.Size]byte
	generation           uint64
	sessionTTL, idleTTL  time.Duration
	maxSessions          int
	sessions             [MaxSessions]session
	loginLimit, apiLimit limiter
	clock                func() time.Time
	lastNow              time.Time
	watchers             int
}

func (*Manager) Format(f fmt.State, _ rune) { _, _ = f.Write([]byte("[ADMIN MANAGER REDACTED]")) }

func New(record CredentialRecord, cfg Config) (*Manager, error) {
	return newManager(record, cfg, time.Now)
}

func newManager(record CredentialRecord, cfg Config, clock func() time.Time) (*Manager, error) {
	digest, err := verifier(record)
	if err != nil {
		return nil, err
	}
	b, err := newBoundary(cfg.Origin)
	if err != nil || cfg.SessionTTL < MinSessionTTL || cfg.SessionTTL > MaxSessionTTL ||
		cfg.IdleTTL < MinIdleTTL || cfg.IdleTTL > MaxIdleTTL || cfg.IdleTTL > cfg.SessionTTL ||
		cfg.MaxSessions < 1 || cfg.MaxSessions > MaxSessions || clock == nil {
		return nil, ErrInvalid
	}
	m := &Manager{boundary: b, credential: digest, generation: record.Generation,
		sessionTTL: cfg.SessionTTL, idleTTL: cfg.IdleTTL, maxSessions: cfg.MaxSessions, clock: clock}
	m.self = m
	return m, nil
}

func (m *Manager) valid() bool { return m != nil && m.self == m }

func (m *Manager) clearSlotLocked(i int) {
	if s := &m.sessions[i]; s.done != nil {
		close(s.done)
	}
	m.sessions[i] = session{}
}

func (m *Manager) closeLocked() {
	m.closed = true
	for i := 0; i < m.maxSessions; i++ {
		m.clearSlotLocked(i)
	}
	m.credential = [sha256.Size]byte{}
}

// time.Time.Before normally prefers the monotonic component. Check BOTH:
// wall-only expiry catches sleep/suspend on systems where monotonic time
// stops; monotonic expiry prevents a wall-clock adjustment extending a TTL.
func clockRegressed(now, prior time.Time) bool {
	return now.Before(prior) || now.Round(0).Before(prior.Round(0))
}
func deadlineReached(now, deadline time.Time) bool {
	return !now.Before(deadline) || !now.Round(0).Before(deadline.Round(0))
}

// Call under mu. Any observed backwards clock jump invalidates all sessions
// and disables this manager rather than extending their lifetime.
func (m *Manager) nowLocked() (time.Time, error) {
	if m.closed {
		return time.Time{}, ErrUnavailable
	}
	now := m.clock()
	if now.IsZero() || (!m.lastNow.IsZero() && clockRegressed(now, m.lastNow)) {
		m.closeLocked()
		return time.Time{}, ErrUnavailable
	}
	m.lastNow = now
	for i := 0; i < m.maxSessions; i++ {
		s := &m.sessions[i]
		if s.occupied == 1 && (deadlineReached(now, s.absolute) || deadlineReached(now, s.idle)) {
			m.clearSlotLocked(i)
		}
	}
	return now, nil
}

func (m *Manager) requestPeer(r *http.Request) (int, error) {
	if !m.valid() {
		return 0, ErrUnavailable
	}
	peer, err := m.boundary.check(r)
	if err != nil {
		return 0, err
	}
	if err := r.Context().Err(); err != nil {
		return 0, err
	}
	return peer, nil
}

func (m *Manager) admitLogin(r *http.Request) error {
	peer, err := m.requestPeer(r)
	if err != nil {
		return err
	}
	if !loginRequest(r) {
		return ErrBoundary
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	now, err := m.nowLocked()
	if err != nil {
		return err
	}
	if !m.loginLimit.allow(now, peer, LoginGlobalRate, LoginPeerRate) {
		return ErrRateLimited
	}
	return r.Context().Err()
}

// Login accepts a credential already parsed by a trusted caller. Prefer
// LoginJSON for HTTP integration to rate-limit before reading the body.
func (m *Manager) Login(r *http.Request, credential string) (Grant, error) {
	if err := m.admitLogin(r); err != nil {
		return Grant{}, err
	}
	return m.loginAdmitted(r, credential)
}

func (m *Manager) loginAdmitted(r *http.Request, credential string) (Grant, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now, err := m.nowLocked()
	if err != nil {
		return Grant{}, err
	}
	digest, valid := tokenDigest(credential)
	if !equalDigest(digest, m.credential) || !valid {
		return Grant{}, ErrUnauthorized
	}
	slot := -1
	for i := 0; i < m.maxSessions; i++ {
		if m.sessions[i].occupied == 0 {
			slot = i
			break
		}
	}
	if slot < 0 {
		return Grant{}, ErrCapacity
	}
	return m.issueLocked(r, slot, now, now.Add(m.sessionTTL))
}

// Compare all configured slots, rather than early-exiting on a secret match.
// Malformed public token syntax is rejected separately.
func (m *Manager) findLocked(digest [sha256.Size]byte) int {
	index := -1
	for i := 0; i < m.maxSessions; i++ {
		s := &m.sessions[i]
		match := subtle.ConstantTimeCompare(digest[:], s.token[:]) & s.occupied
		index = subtle.ConstantTimeSelect(match, i, index)
	}
	return index
}

func (m *Manager) collidesLocked(digest [sha256.Size]byte) bool {
	match := subtle.ConstantTimeCompare(digest[:], m.credential[:])
	for i := 0; i < m.maxSessions; i++ {
		s := &m.sessions[i]
		match |= subtle.ConstantTimeCompare(digest[:], s.token[:]) & s.occupied
		match |= subtle.ConstantTimeCompare(digest[:], s.csrf[:]) & s.occupied
	}
	return match == 1
}

func (m *Manager) issueLocked(r *http.Request, slot int, now, absolute time.Time) (Grant, error) {
	if err := r.Context().Err(); err != nil {
		return Grant{}, err
	}
	token, err := newSecret()
	if err != nil {
		return Grant{}, err
	}
	csrf, err := newSecret()
	if err != nil {
		return Grant{}, err
	}
	td, cd := token.digest(), csrf.digest()
	if m.collidesLocked(td) || m.collidesLocked(cd) || equalDigest(td, cd) {
		return Grant{}, ErrUnavailable
	}
	if err := r.Context().Err(); err != nil {
		return Grant{}, err
	}
	idle := now.Add(m.idleTTL)
	shownIdle := idle
	if absolute.Round(0).Before(shownIdle.Round(0)) {
		shownIdle = absolute
	}
	m.clearSlotLocked(slot)
	m.sessions[slot] = session{occupied: 1, token: td, csrf: cd, absolute: absolute, idle: idle, done: make(chan struct{})}
	return Grant{Session: token, CSRF: csrf, ExpiresAt: absolute, IdleExpiresAt: shownIdle}, nil
}

// Authenticate and consume the fixed API rate budget under the same lock
// used for revoke/rotate. No unsuccessful authentication extends idle TTL.
func (m *Manager) authorizeLocked(r *http.Request, peer int, revoke bool) (int, time.Time, error) {
	now, err := m.nowLocked()
	if err != nil {
		return -1, time.Time{}, err
	}
	admitted := m.apiLimit.allow(now, peer, APIGlobalRate, APIPeerRate)
	if !admitted && !revoke {
		return -1, time.Time{}, ErrRateLimited
	}
	td, valid := bearer(r)
	slot := m.findLocked(td)
	if !valid || slot < 0 {
		if !admitted {
			return -1, time.Time{}, ErrRateLimited
		}
		return -1, time.Time{}, ErrUnauthorized
	}
	if !safeMethod(r.Method) {
		raw, present, single := singleHeader(r.Header, CSRFHeader)
		cd, valid := tokenDigest(raw)
		if !equalDigest(cd, m.sessions[slot].csrf) || !present || !single || !valid {
			if !admitted {
				return -1, time.Time{}, ErrRateLimited
			}
			return -1, time.Time{}, ErrCSRF
		}
	}
	if err := r.Context().Err(); err != nil {
		return -1, time.Time{}, err
	}
	return slot, now, nil
}

// Authorize validates the direct local request, rate, session and mutation
// CSRF proof. GET and HEAD must be side-effect-free in the integration.
func (m *Manager) Authorize(r *http.Request) (Lease, error) {
	peer, err := m.requestPeer(r)
	if err != nil {
		return Lease{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	slot, now, err := m.authorizeLocked(r, peer, false)
	if err != nil {
		return Lease{}, err
	}
	s := &m.sessions[slot]
	s.idle = now.Add(m.idleTTL)
	return Lease{owner: m, token: s.token, generation: m.generation, done: s.done}, nil
}

// Recheck is for a trusted handler which previously called Authorize. It
// never grants a new lease or extends idle/absolute lifetime. Long-lived
// SSE/media handlers must periodically recheck and stop on any error.
func (m *Manager) Recheck(lease Lease) error {
	if !m.valid() {
		return ErrUnavailable
	}
	if lease.owner != m || lease.generation != m.generation {
		return ErrUnauthorized
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.recheckLocked(lease)
}

func (m *Manager) recheckLocked(lease Lease) error {
	if _, err := m.nowLocked(); err != nil {
		return err
	}
	slot := m.findLocked(lease.token)
	if lease.owner != m || lease.generation != m.generation || slot < 0 ||
		lease.done == nil || lease.done != m.sessions[slot].done {
		return ErrUnauthorized
	}
	return nil
}

// Watch supplies a bounded cancellation context for an already authorized
// operation. It never refreshes idle TTL. The caller must cancel on return
// and recheck immediately before sensitive effects; the context cannot
// retroactively undo a committed effect. Limit applies across all sessions.
func (m *Manager) Watch(parent context.Context, lease Lease) (context.Context, context.CancelFunc, error) {
	if parent == nil || !m.valid() {
		return nil, nil, ErrUnavailable
	}
	if err := parent.Err(); err != nil {
		return nil, nil, err
	}
	m.mu.Lock()
	if err := m.recheckLocked(lease); err != nil {
		m.mu.Unlock()
		return nil, nil, err
	}
	if m.watchers >= MaxLeaseWatchers {
		m.mu.Unlock()
		return nil, nil, ErrCapacity
	}
	m.watchers++
	m.mu.Unlock()
	ctx, cancel := context.WithCancel(parent)
	go func() {
		tick := time.NewTicker(LeaseCheckInterval)
		defer tick.Stop()
		defer func() {
			m.mu.Lock()
			m.watchers--
			m.mu.Unlock()
			cancel()
		}()
		for {
			select {
			case <-ctx.Done():
				return
			case <-lease.Done():
				return
			case <-tick.C:
				if m.Recheck(lease) != nil {
					return
				}
			}
		}
	}()
	return ctx, cancel, nil
}

// Revoke requires the session and its CSRF proof in a direct POST. A revoked
// session and every lease derived from it fail subsequent authorization.
func (m *Manager) Revoke(r *http.Request) error {
	peer, err := m.requestPeer(r)
	if err != nil {
		return err
	}
	if r.Method != http.MethodPost {
		return ErrBoundary
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	// A valid revoke can consume only one existing session. Even if a
	// malicious local peer has exhausted the shared budget, check this
	// constant-bounded token/CSRF proof; invalid attempts remain rate limited.
	slot, _, err := m.authorizeLocked(r, peer, true)
	if err != nil {
		return err
	}
	m.clearSlotLocked(slot)
	return nil
}

// Rotate atomically replaces the session and CSRF token. It does not reset
// the absolute expiry, and the old token/lease is invalidated immediately.
func (m *Manager) Rotate(r *http.Request) (Grant, error) {
	peer, err := m.requestPeer(r)
	if err != nil {
		return Grant{}, err
	}
	if r.Method != http.MethodPost {
		return Grant{}, ErrBoundary
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	slot, now, err := m.authorizeLocked(r, peer, false)
	if err != nil {
		return Grant{}, err
	}
	return m.issueLocked(r, slot, now, m.sessions[slot].absolute)
}

// Close permanently disables this manager and clears all session verifiers.
// Integrations must use a fresh manager after a committed credential change.
func (m *Manager) Close() {
	if !m.valid() {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.closeLocked()
}
