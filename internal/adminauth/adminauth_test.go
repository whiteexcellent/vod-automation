package adminauth

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

const testOrigin = "http://127.0.0.1:18765"
const testHost = "127.0.0.1:18765"

func testConfig() Config {
	return Config{Origin: testOrigin, SessionTTL: 5 * time.Minute, IdleTTL: 2 * time.Minute, MaxSessions: 4}
}

type testClock struct{ now time.Time }

func (c *testClock) advance(d time.Duration) { c.now = c.now.Add(d) }

func fixture(t *testing.T, cfg Config) (*Manager, CredentialRecord, Secret, *testClock) {
	t.Helper()
	record, credential, err := Enroll()
	if err != nil {
		t.Fatal(err)
	}
	clock := &testClock{now: time.Unix(1800000000, 0)}
	m, err := newManager(record, cfg, func() time.Time { return clock.now })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)
	return m, record, credential, clock
}

func request(method string) *http.Request {
	r := httptest.NewRequest(method, "/api/v1/admin", nil)
	r.Host = testHost
	r.RemoteAddr = "127.0.0.1:40000"
	if !safeMethod(method) {
		r.Header.Set("Origin", testOrigin)
	}
	return r
}

func loginReq() *http.Request {
	r := request(http.MethodPost)
	r.Header.Set("Content-Type", "application/json")
	return r
}

func authReq(method string, g Grant) *http.Request {
	r := request(method)
	r.Header.Set("Authorization", "Bearer "+g.Session.Reveal())
	if !safeMethod(method) {
		r.Header.Set(CSRFHeader, g.CSRF.Reveal())
	}
	return r
}

func login(t *testing.T, m *Manager, credential Secret) Grant {
	t.Helper()
	g, err := m.Login(loginReq(), credential.Reveal())
	if err != nil {
		t.Fatal(err)
	}
	if len(g.Session.Reveal()) != TokenLength || len(g.CSRF.Reveal()) != TokenLength ||
		g.Session.Reveal() == g.CSRF.Reveal() || g.Session.Reveal() == credential.Reveal() ||
		g.CSRF.Reveal() == credential.Reveal() {
		t.Fatal("invalid generated grant")
	}
	return g
}

func assertErr(t *testing.T, got, want error) {
	t.Helper()
	if !errors.Is(got, want) {
		t.Fatalf("want %v, got %v", want, got)
	}
}

func TestCredentialRecordAndRedaction(t *testing.T) {
	m, record, credential, _ := fixture(t, testConfig())
	raw, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := DecodeRecord(raw)
	if err != nil || parsed != record || record.Generation != 1 {
		t.Fatal("record round trip failed")
	}
	digest, valid := tokenDigest(credential.Reveal())
	if !valid || record.VerifierSHA256 != hex.EncodeToString(digest[:]) {
		t.Fatal("verifier is not exact token digest")
	}
	g := login(t, m, credential)
	grantJSON, err := json.Marshal(g)
	if err != nil {
		t.Fatal(err)
	}
	lease, err := m.Authorize(authReq(http.MethodGet, g))
	if err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logs, nil))
	logger.Info("synthetic", "credential", credential, "record", record, "grant", g, "lease", lease, "manager", m)
	for _, rendered := range []string{
		string(raw), string(grantJSON), logs.String(),
		fmt.Sprintf("%v %+v %#v %s %q %x %d", credential, credential, credential, credential, credential, credential, credential),
		fmt.Sprintf("%v %#v %x %d", g, g, g, g),
		fmt.Sprintf("%#v %x %d", record, record, record),
		fmt.Sprintf("%#v %x %d", lease, lease, lease),
		fmt.Sprintf("%#v %x %d", m, m, m),
	} {
		for _, s := range []string{credential.Reveal(), g.Session.Reveal(), g.CSRF.Reveal()} {
			if strings.Contains(rendered, s) {
				t.Fatal("secret escaped redaction")
			}
		}
	}
	if strings.Contains(logs.String(), record.VerifierSHA256) {
		t.Fatal("structured log exposed verifier")
	}
	next, nextSecret, err := RotateCredential(record)
	if err != nil || next.Generation != 2 || next.VerifierSHA256 == record.VerifierSHA256 ||
		nextSecret.Reveal() == credential.Reveal() {
		t.Fatal("credential rotation failed")
	}
	m.Close()
	assertErr(t, m.Recheck(lease), ErrUnavailable)
	fresh, err := New(next, testConfig())
	if err != nil {
		t.Fatal(err)
	}
	defer fresh.Close()
	_, err = fresh.Login(loginReq(), credential.Reveal())
	assertErr(t, err, ErrUnauthorized)
	_ = login(t, fresh, nextSecret)
	_, err = fresh.Authorize(authReq(http.MethodGet, g))
	assertErr(t, err, ErrUnauthorized)
	assertErr(t, fresh.Recheck(lease), ErrUnauthorized)
}

func TestRecordStrictSchema(t *testing.T) {
	_, record, _, _ := fixture(t, testConfig())
	raw, _ := json.Marshal(record)
	for _, tc := range []struct {
		name string
		raw  []byte
	}{
		{"duplicate", append([]byte("{\"schema\":1,"), raw[1:]...)},
		{"escaped_duplicate", append([]byte("{\"\\u0073chema\":1,"), raw[1:]...)},
		{"case_alias", bytes.Replace(raw, []byte("\"schema\""), []byte("\"Schema\""), 1)},
		{"unknown", append([]byte("{\"extra\":true,"), raw[1:]...)},
		{"missing", bytes.Replace(raw, []byte("\"schema\":1,"), nil, 1)},
		{"null", bytes.Replace(raw, []byte("\"schema\":1"), []byte("\"schema\":null"), 1)},
		{"wrong_type", bytes.Replace(raw, []byte("\"generation\":1"), []byte("\"generation\":\"1\""), 1)},
		{"zero_generation", bytes.Replace(raw, []byte("\"generation\":1"), []byte("\"generation\":0"), 1)},
		{"wrong_schema", bytes.Replace(raw, []byte("\"schema\":1"), []byte("\"schema\":2"), 1)},
		{"zero_digest", bytes.Replace(raw, []byte(record.VerifierSHA256), []byte(strings.Repeat("0", 64)), 1)},
		{"invalid_digest", bytes.Replace(raw, []byte(record.VerifierSHA256), []byte(strings.Repeat("g", 64)), 1)},
		{"upper_digest", bytes.Replace(raw, []byte(record.VerifierSHA256), []byte(strings.Repeat("A", 64)), 1)},
		{"oversized", append(bytes.Clone(raw), bytes.Repeat([]byte(" "), MaxRecordBytes)...)},
		{"invalid_utf8", append([]byte{0xff}, raw...)},
		{"trailing", append(bytes.Clone(raw), []byte("{}")...)},
		{"array", []byte("[]")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := DecodeRecord(tc.raw)
			assertErr(t, err, ErrInvalid)
		})
	}
	record.Generation = ^uint64(0)
	_, _, err := RotateCredential(record)
	assertErr(t, err, ErrInvalid)
	_, err = New(CredentialRecord{}, testConfig())
	assertErr(t, err, ErrInvalid)
}

func TestExplicitConfig(t *testing.T) {
	_, record, _, _ := fixture(t, testConfig())
	for _, tc := range []struct {
		name string
		edit func(*Config)
	}{
		{"empty_origin", func(c *Config) { c.Origin = "" }},
		{"remote_origin", func(c *Config) { c.Origin = "https://example.com:443" }},
		{"nonloopback", func(c *Config) { c.Origin = "http://192.168.0.1:18765" }},
		{"missing_port", func(c *Config) { c.Origin = "http://localhost" }},
		{"noncanonical_port", func(c *Config) { c.Origin = "http://localhost:018765" }},
		{"scheme", func(c *Config) { c.Origin = "ftp://localhost:18765" }},
		{"path", func(c *Config) { c.Origin += "/" }},
		{"query", func(c *Config) { c.Origin += "?x=y" }},
		{"userinfo", func(c *Config) { c.Origin = "http://user@127.0.0.1:18765" }},
		{"fragment", func(c *Config) { c.Origin += "#x" }},
		{"case_alias", func(c *Config) { c.Origin = "http://LOCALHOST:18765" }},
		{"ipv4_alias", func(c *Config) { c.Origin = "http://127.000.0.1:18765" }},
		{"mapped", func(c *Config) { c.Origin = "http://[::ffff:127.0.0.1]:18765" }},
		{"zone", func(c *Config) { c.Origin = "http://[::1%25eth0]:18765" }},
		{"session_zero", func(c *Config) { c.SessionTTL = 0 }},
		{"session_unbounded", func(c *Config) { c.SessionTTL = MaxSessionTTL + time.Second }},
		{"idle_zero", func(c *Config) { c.IdleTTL = 0 }},
		{"idle_unbounded", func(c *Config) { c.IdleTTL = MaxIdleTTL + time.Second }},
		{"idle_after_absolute", func(c *Config) { c.IdleTTL = c.SessionTTL + time.Second }},
		{"capacity_zero", func(c *Config) { c.MaxSessions = 0 }},
		{"capacity_unbounded", func(c *Config) { c.MaxSessions = MaxSessions + 1 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := testConfig()
			tc.edit(&cfg)
			_, err := New(record, cfg)
			assertErr(t, err, ErrInvalid)
		})
	}
	for _, origin := range []string{"http://localhost:18765", "https://127.0.0.1:18765", "http://[::1]:18765"} {
		cfg := testConfig()
		cfg.Origin = origin
		m, err := New(record, cfg)
		if err != nil {
			t.Fatal("valid loopback rejected", err)
		}
		m.Close()
	}
	var zero Manager
	_, err := zero.Login(loginReq(), "")
	assertErr(t, err, ErrUnavailable)
	_, err = (*Manager)(nil).Authorize(request(http.MethodGet))
	assertErr(t, err, ErrUnavailable)
}

func TestLoginRejectsBoundaryBeforeCredential(t *testing.T) {
	m, _, credential, _ := fixture(t, testConfig())
	for _, tc := range []struct {
		name string
		edit func(*http.Request)
	}{
		{"host_rebind", func(r *http.Request) { r.Host = "evil.example:18765" }},
		{"wrong_port", func(r *http.Request) { r.Host = "127.0.0.1:18766" }},
		{"remote_peer", func(r *http.Request) { r.RemoteAddr = "192.168.1.10:1" }},
		{"invalid_peer", func(r *http.Request) { r.RemoteAddr = "localhost:1" }},
		{"zero_peer_port", func(r *http.Request) { r.RemoteAddr = "127.0.0.1:0" }},
		{"tls_mismatch", func(r *http.Request) { r.TLS = &tls.ConnectionState{} }},
		{"origin_missing", func(r *http.Request) { r.Header.Del("Origin") }},
		{"origin_null", func(r *http.Request) { r.Header.Set("Origin", "null") }},
		{"origin_foreign", func(r *http.Request) { r.Header.Set("Origin", "https://evil.example") }},
		{"origin_other_port", func(r *http.Request) { r.Header.Set("Origin", "http://127.0.0.1:9999") }},
		{"origin_scheme", func(r *http.Request) { r.Header.Set("Origin", "https://127.0.0.1:18765") }},
		{"origin_duplicates", func(r *http.Request) { r.Header.Add("Origin", testOrigin) }},
		{"origin_case_alias", func(r *http.Request) { r.Header["origin"] = []string{testOrigin} }},
		{"origin_combined", func(r *http.Request) { r.Header.Set("Origin", testOrigin+", "+testOrigin) }},
		{"cross_site", func(r *http.Request) { r.Header.Set("Sec-Fetch-Site", "cross-site") }},
		{"same_site", func(r *http.Request) { r.Header.Set("Sec-Fetch-Site", "same-site") }},
		{"none_post", func(r *http.Request) { r.Header.Set("Sec-Fetch-Site", "none") }},
		{"duplicate_site", func(r *http.Request) { r.Header["Sec-Fetch-Site"] = []string{"same-origin", "same-origin"} }},
		{"forwarded", func(r *http.Request) { r.Header.Set("Forwarded", "for=127.0.0.1") }},
		{"forwarded_host", func(r *http.Request) { r.Header.Set("X-Forwarded-Host", testHost) }},
		{"real_ip", func(r *http.Request) { r.Header.Set("X-Real-IP", "127.0.0.1") }},
		{"host_header", func(r *http.Request) { r.Header.Set("Host", testHost) }},
		{"absolute_target", func(r *http.Request) { r.URL.Scheme = "http"; r.URL.Host = testHost }},
		{"query", func(r *http.Request) { r.URL.RawQuery = "credential=x" }},
		{"get", func(r *http.Request) { r.Method = http.MethodGet }},
		{"options", func(r *http.Request) { r.Method = http.MethodOptions }},
		{"content_type", func(r *http.Request) { r.Header.Set("Content-Type", "text/plain") }},
		{"missing_content_type", func(r *http.Request) { r.Header.Del("Content-Type") }},
		{"encoded_body", func(r *http.Request) { r.Header.Set("Content-Encoding", "gzip") }},
		{"oversized_body", func(r *http.Request) { r.ContentLength = MaxLoginBodyBytes + 1 }},
		{"auth_header", func(r *http.Request) { r.Header.Set("Authorization", "Bearer x") }},
		{"csrf_header", func(r *http.Request) { r.Header.Set(CSRFHeader, "x") }},
		{"oversized_header", func(r *http.Request) { r.Header.Set("X-Padding", strings.Repeat("x", MaxHeaderBytes)) }},
		{"many_headers", func(r *http.Request) {
			for i := 0; i < maxHeaderFields; i++ {
				r.Header.Set(fmt.Sprintf("X-%d", i), "x")
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := loginReq()
			tc.edit(r)
			_, err := m.Login(r, credential.Reveal())
			assertErr(t, err, ErrBoundary)
		})
	}
	// Rejected boundary traffic did not consume login budget.
	_ = login(t, m, credential)
}

func TestSessionAndCSRFPolicy(t *testing.T) {
	m, _, credential, _ := fixture(t, testConfig())
	g := login(t, m, credential)
	other := login(t, m, credential)
	for _, tc := range []struct {
		name, method string
		edit         func(*http.Request)
		want         error
	}{
		{"no_token", http.MethodGet, func(r *http.Request) { r.Header.Del("Authorization") }, ErrUnauthorized},
		{"cookie_only", http.MethodGet, func(r *http.Request) {
			r.Header.Del("Authorization")
			r.AddCookie(&http.Cookie{Name: "session", Value: g.Session.Reveal()})
		}, ErrUnauthorized},
		{"query_only", http.MethodGet, func(r *http.Request) { r.Header.Del("Authorization"); r.URL.RawQuery = "token=" + g.Session.Reveal() }, ErrUnauthorized},
		{"credential_as_token", http.MethodGet, func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+credential.Reveal()) }, ErrUnauthorized},
		{"csrf_as_token", http.MethodGet, func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+g.CSRF.Reveal()) }, ErrUnauthorized},
		{"duplicate_auth", http.MethodGet, func(r *http.Request) { r.Header.Add("Authorization", "Bearer "+g.Session.Reveal()) }, ErrUnauthorized},
		{"auth_case_alias", http.MethodGet, func(r *http.Request) { r.Header["authorization"] = []string{"Bearer " + g.Session.Reveal()} }, ErrUnauthorized},
		{"noncanonical_bearer", http.MethodGet, func(r *http.Request) { r.Header.Set("Authorization", "bearer "+g.Session.Reveal()) }, ErrUnauthorized},
		{"padded_token", http.MethodGet, func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+g.Session.Reveal()+"=") }, ErrUnauthorized},
		{"wrong_origin_read", http.MethodGet, func(r *http.Request) { r.Header.Set("Origin", "http://localhost:18765") }, ErrBoundary},
		{"cross_site_read", http.MethodGet, func(r *http.Request) { r.Header.Set("Sec-Fetch-Site", "cross-site") }, ErrBoundary},
		{"missing_origin_mutation", http.MethodPost, func(r *http.Request) { r.Header.Del("Origin") }, ErrBoundary},
		{"missing_csrf", http.MethodPost, func(r *http.Request) { r.Header.Del(CSRFHeader) }, ErrCSRF},
		{"other_session_csrf", http.MethodPut, func(r *http.Request) { r.Header.Set(CSRFHeader, other.CSRF.Reveal()) }, ErrCSRF},
		{"session_as_csrf", http.MethodPatch, func(r *http.Request) { r.Header.Set(CSRFHeader, g.Session.Reveal()) }, ErrCSRF},
		{"duplicate_csrf", http.MethodDelete, func(r *http.Request) { r.Header.Add(CSRFHeader, g.CSRF.Reveal()) }, ErrCSRF},
		{"trace", http.MethodTrace, func(_ *http.Request) {}, ErrBoundary},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := authReq(tc.method, g)
			tc.edit(r)
			_, err := m.Authorize(r)
			assertErr(t, err, tc.want)
		})
	}
	for _, method := range []string{http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
		r := authReq(method, g)
		r.Header.Set("Sec-Fetch-Site", "same-origin")
		lease, err := m.Authorize(r)
		if err != nil || m.Recheck(lease) != nil {
			t.Fatal("valid session rejected", method, err)
		}
	}
}

func TestSessionRotationRevocationAndRestart(t *testing.T) {
	m, record, credential, clock := fixture(t, testConfig())
	g := login(t, m, credential)
	lease, err := m.Authorize(authReq(http.MethodGet, g))
	if err != nil {
		t.Fatal(err)
	}
	clock.advance(time.Minute)
	next, err := m.Rotate(authReq(http.MethodPost, g))
	if err != nil || !next.ExpiresAt.Equal(g.ExpiresAt) || next.Session.Reveal() == g.Session.Reveal() ||
		next.CSRF.Reveal() == g.CSRF.Reveal() {
		t.Fatal("rotation failed or extended absolute expiry", err)
	}
	assertErr(t, m.Recheck(lease), ErrUnauthorized)
	_, err = m.Authorize(authReq(http.MethodGet, g))
	assertErr(t, err, ErrUnauthorized)
	r := authReq(http.MethodPost, next)
	r.Header.Set(CSRFHeader, g.CSRF.Reveal())
	_, err = m.Authorize(r)
	assertErr(t, err, ErrCSRF)
	lease, err = m.Authorize(authReq(http.MethodGet, next))
	if err != nil {
		t.Fatal(err)
	}
	bad := authReq(http.MethodPost, next)
	bad.Header.Del(CSRFHeader)
	assertErr(t, m.Revoke(bad), ErrCSRF)
	if err = m.Recheck(lease); err != nil {
		t.Fatal(err)
	}
	if err = m.Revoke(authReq(http.MethodPost, next)); err != nil {
		t.Fatal(err)
	}
	assertErr(t, m.Recheck(lease), ErrUnauthorized)
	_, err = m.Rotate(authReq(http.MethodPost, next))
	assertErr(t, err, ErrUnauthorized)
	last := login(t, m, credential)
	restarted, err := New(record, testConfig())
	if err != nil {
		t.Fatal(err)
	}
	defer restarted.Close()
	_, err = restarted.Authorize(authReq(http.MethodGet, last))
	assertErr(t, err, ErrUnauthorized)
}

func TestSessionTTLAndFailedTouch(t *testing.T) {
	t.Run("idle_and_recheck", func(t *testing.T) {
		m, _, credential, clock := fixture(t, testConfig())
		g := login(t, m, credential)
		lease, err := m.Authorize(authReq(http.MethodGet, g))
		if err != nil {
			t.Fatal(err)
		}
		clock.advance(time.Minute)
		if err = m.Recheck(lease); err != nil {
			t.Fatal(err)
		}
		r := authReq(http.MethodPost, g)
		r.Header.Del(CSRFHeader)
		_, err = m.Authorize(r)
		assertErr(t, err, ErrCSRF)
		clock.advance(time.Minute)
		assertErr(t, m.Recheck(lease), ErrUnauthorized)
		_, err = m.Authorize(authReq(http.MethodGet, g))
		assertErr(t, err, ErrUnauthorized)
	})
	t.Run("absolute_even_with_activity_and_rotation", func(t *testing.T) {
		m, _, credential, clock := fixture(t, testConfig())
		g := login(t, m, credential)
		for i := 0; i < 4; i++ {
			clock.advance(time.Minute)
			next, err := m.Rotate(authReq(http.MethodPost, g))
			if err != nil || !next.ExpiresAt.Equal(g.ExpiresAt) {
				t.Fatal("rotation", err)
			}
			g = next
		}
		clock.advance(time.Minute)
		_, err := m.Authorize(authReq(http.MethodGet, g))
		assertErr(t, err, ErrUnauthorized)
	})
	t.Run("clock_rollback", func(t *testing.T) {
		m, _, credential, clock := fixture(t, testConfig())
		g := login(t, m, credential)
		clock.advance(-time.Second)
		_, err := m.Authorize(authReq(http.MethodGet, g))
		assertErr(t, err, ErrUnavailable)
		clock.advance(time.Hour)
		_, err = m.Login(loginReq(), credential.Reveal())
		assertErr(t, err, ErrUnavailable)
	})
	t.Run("capacity_reclaims_only_expired", func(t *testing.T) {
		cfg := testConfig()
		cfg.MaxSessions = 1
		m, _, credential, clock := fixture(t, cfg)
		g := login(t, m, credential)
		_, err := m.Login(loginReq(), credential.Reveal())
		assertErr(t, err, ErrCapacity)
		if _, err = m.Authorize(authReq(http.MethodGet, g)); err != nil {
			t.Fatal(err)
		}
		clock.advance(cfg.IdleTTL)
		_ = login(t, m, credential)
		_, err = m.Authorize(authReq(http.MethodGet, g))
		assertErr(t, err, ErrUnauthorized)
	})
}

func TestBoundedRateLimits(t *testing.T) {
	m, _, credential, clock := fixture(t, testConfig())
	for i := 0; i < LoginPeerRate; i++ {
		r := loginReq()
		r.RemoteAddr = fmt.Sprintf("127.0.0.%d:1234", i+1)
		_, err := m.Login(r, strings.Repeat("A", TokenLength))
		assertErr(t, err, ErrUnauthorized)
	}
	_, err := m.Login(loginReq(), credential.Reveal())
	assertErr(t, err, ErrRateLimited)
	for i := 0; i < LoginGlobalRate-LoginPeerRate; i++ {
		r := loginReq()
		r.RemoteAddr = "[::1]:1234"
		_, err = m.Login(r, "wrong")
		assertErr(t, err, ErrUnauthorized)
	}
	r := loginReq()
	r.RemoteAddr = "[::1]:1234"
	_, err = m.Login(r, credential.Reveal())
	assertErr(t, err, ErrRateLimited)
	clock.advance(RateWindow)
	g := login(t, m, credential)
	for i := 0; i < APIPeerRate; i++ {
		_, err = m.Authorize(authReq(http.MethodGet, g))
		if err != nil {
			t.Fatal(err)
		}
	}
	_, err = m.Authorize(authReq(http.MethodGet, g))
	assertErr(t, err, ErrRateLimited)
	for i := 0; i < APIPeerRate; i++ {
		r := authReq(http.MethodGet, g)
		r.RemoteAddr = "[::1]:1234"
		_, err = m.Authorize(r)
		if err != nil {
			t.Fatal(err)
		}
	}
	r = authReq(http.MethodGet, g)
	r.RemoteAddr = "[::1]:1234"
	_, err = m.Authorize(r)
	assertErr(t, err, ErrRateLimited)
	clock.advance(RateWindow)
	if _, err = m.Authorize(authReq(http.MethodGet, g)); err != nil {
		t.Fatal(err)
	}
}

func TestConcurrentSessionRotation(t *testing.T) {
	m, _, credential, _ := fixture(t, testConfig())
	g := login(t, m, credential)
	const count = 16
	results := make(chan error, count)
	var wg sync.WaitGroup
	for i := 0; i < count; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := m.Rotate(authReq(http.MethodPost, g))
			results <- err
		}()
	}
	wg.Wait()
	close(results)
	success := 0
	for err := range results {
		if err == nil {
			success++
		} else {
			assertErr(t, err, ErrUnauthorized)
		}
	}
	if success != 1 {
		t.Fatalf("want one rotation winner; got %d", success)
	}
}

func TestCanceledAndTLSRequests(t *testing.T) {
	cfg := testConfig()
	cfg.Origin = "https://" + testHost
	m, _, credential, _ := fixture(t, cfg)
	r := loginReq()
	r.Header.Set("Origin", cfg.Origin)
	_, err := m.Login(r, credential.Reveal())
	assertErr(t, err, ErrBoundary)
	r.TLS = &tls.ConnectionState{}
	ctx, cancel := context.WithCancel(r.Context())
	cancel()
	_, err = m.Login(r.WithContext(ctx), credential.Reveal())
	assertErr(t, err, context.Canceled)
	g, err := m.Login(r, credential.Reveal())
	if err != nil {
		t.Fatal(err)
	}
	get := authReq(http.MethodGet, g)
	get.TLS = &tls.ConnectionState{}
	lease, err := m.Authorize(get)
	if err != nil {
		t.Fatal(err)
	}
	if err = m.Recheck(lease); err != nil {
		t.Fatal(err)
	}
}

func TestTokenSyntax(t *testing.T) {
	s, err := newSecret()
	if err != nil {
		t.Fatal(err)
	}
	raw := s.Reveal()
	// A canonical 32-byte base64url token has only four valid final low bits
	// patterns per high-bit group; flip a padding bit in the final character.
	alphabet := "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_"
	last := strings.IndexByte(alphabet, raw[len(raw)-1])
	alias := raw[:len(raw)-1] + string(alphabet[last+1])
	for _, v := range []string{raw + "=", alias, " " + raw, raw[:42], strings.Repeat("x", 10000), raw[:20] + "\n" + raw[21:]} {
		if _, ok := tokenDigest(v); ok {
			t.Fatal("noncanonical token accepted")
		}
	}
	got, ok := tokenDigest(raw)
	if !ok || got != s.digest() || got == ([sha256.Size]byte{}) {
		t.Fatal("valid token rejected")
	}
}

type countedBody struct {
	reader *strings.Reader
	bytes  int
}

func (b *countedBody) Read(p []byte) (int, error) {
	n, err := b.reader.Read(p)
	b.bytes += n
	return n, err
}
func (b *countedBody) Close() error { return nil }

func TestBoundedLoginJSON(t *testing.T) {
	m, _, credential, clock := fixture(t, testConfig())
	valid, err := json.Marshal(map[string]string{"credential": credential.Reveal()})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, body string
	}{
		{"empty", ""},
		{"duplicate", "{\"credential\":\"wrong\",\"credential\":\"wrong\"}"},
		{"unknown", "{\"credential\":\"wrong\",\"extra\":true}"},
		{"case_alias", "{\"Credential\":\"wrong\"}"},
		{"null", "{\"credential\":null}"},
		{"nonstring", "{\"credential\":[]}"},
		{"trailing", string(valid) + "{}"},
		{"oversized_unknown_length", strings.Repeat(" ", MaxLoginBodyBytes+200)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := &countedBody{reader: strings.NewReader(tc.body)}
			r := loginReq()
			r.Body = body
			r.ContentLength = -1
			_, err := m.LoginJSON(r)
			assertErr(t, err, ErrUnauthorized)
			if body.bytes > MaxLoginBodyBytes+1 {
				t.Fatal("unbounded read")
			}
		})
	}
	// The malformed attempts consume the same budget as valid login. A
	// blocked request must not read even one byte of its body.
	body := &countedBody{reader: strings.NewReader(string(valid))}
	r := loginReq()
	r.Body = body
	r.ContentLength = -1
	_, err = m.LoginJSON(r)
	assertErr(t, err, ErrRateLimited)
	if body.bytes != 0 {
		t.Fatal("rate-limited body read")
	}
	clock.advance(RateWindow)
	r = loginReq()
	r.Body = io.NopCloser(bytes.NewReader(valid))
	r.ContentLength = int64(len(valid))
	g, err := m.LoginJSON(r)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = m.Authorize(authReq(http.MethodGet, g)); err != nil {
		t.Fatal(err)
	}
}
