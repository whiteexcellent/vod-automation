package adminauth

import (
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
)

const (
	CSRFHeader        = "X-VOD-Admin-CSRF"
	MaxLoginBodyBytes = 1024
	MaxHeaderBytes    = 16 << 10
	maxHeaderFields   = 64
)

type boundary struct {
	origin, authority string
	tls               bool
}

// A single explicit origin is used; no wildcards, alternate ports, inferred
// origins, proxy headers, or DNS hostnames other than literal localhost.
func newBoundary(origin string) (boundary, error) {
	if len(origin) == 0 || len(origin) > 128 {
		return boundary{}, ErrInvalid
	}
	u, err := url.Parse(origin)
	if err != nil || u.User != nil || u.Opaque != "" ||
		(u.Scheme != "http" && u.Scheme != "https") ||
		u.Host == "" || origin != u.Scheme+"://"+u.Host {
		return boundary{}, ErrInvalid
	}
	host, port, err := net.SplitHostPort(u.Host)
	n, portErr := strconv.Atoi(port)
	if err != nil || portErr != nil || n < 1 || n > 65535 || strconv.Itoa(n) != port ||
		net.JoinHostPort(host, port) != u.Host {
		return boundary{}, ErrInvalid
	}
	if host != "localhost" {
		ip, e := netip.ParseAddr(host)
		if e != nil || !ip.IsLoopback() || ip.Is4In6() || ip.Zone() != "" || ip.String() != host {
			return boundary{}, ErrInvalid
		}
	}
	return boundary{origin: origin, authority: u.Host, tls: u.Scheme == "https"}, nil
}

// ValidateLocalOrigin and CheckLocalBoundary expose the same conservative
// direct-loopback boundary for the explicitly allowed public shell and
// verified never-enrolled PC legacy mode. Neither grants authentication.
func ValidateLocalOrigin(origin string) error {
	_, err := newBoundary(origin)
	return err
}

func CheckLocalBoundary(origin string, r *http.Request) error {
	b, err := newBoundary(origin)
	if err != nil {
		return err
	}
	_, err = b.check(r)
	return err
}

// singleHeader rejects ambiguous duplicates, including case aliases in a
// manually constructed request. Parsed HTTP headers are already canonical.
func singleHeader(h http.Header, name string) (string, bool, bool) {
	var value string
	present := false
	for k, values := range h {
		if !strings.EqualFold(k, name) {
			continue
		}
		if present || len(values) != 1 {
			return "", false, false
		}
		present, value = true, values[0]
	}
	return value, present, true
}

func safeMethod(method string) bool {
	return method == http.MethodGet || method == http.MethodHead
}

func allowedMethod(method string) bool {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
		return true
	default:
		return false
	}
}

// Return a fixed peer bucket: 1 for IPv4 loopback, 2 for IPv6 loopback. All
// loopback addresses of the same family share a budget; spoofed IP headers
// cannot create buckets. Bucket zero is the global combined budget.
func (b boundary) check(r *http.Request) (int, error) {
	if r == nil || r.URL == nil || r.Host != b.authority ||
		(r.TLS != nil) != b.tls || r.URL.IsAbs() || r.URL.Host != "" || r.URL.Opaque != "" ||
		!allowedMethod(r.Method) || len(r.Header) > maxHeaderFields {
		return 0, ErrBoundary
	}
	peer, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil || peer.Port() == 0 || peer.Addr().Zone() != "" || !peer.Addr().Unmap().IsLoopback() {
		return 0, ErrBoundary
	}
	total := 0
	for k, values := range r.Header {
		name := strings.ToLower(k)
		if name == "forwarded" || strings.HasPrefix(name, "x-forwarded-") ||
			name == "x-real-ip" || name == "host" {
			return 0, ErrBoundary
		}
		total += len(k)
		if total > MaxHeaderBytes || len(values) > maxHeaderFields {
			return 0, ErrBoundary
		}
		for _, v := range values {
			if len(v) > MaxHeaderBytes-total {
				return 0, ErrBoundary
			}
			total += len(v)
		}
	}
	origin, present, valid := singleHeader(r.Header, "Origin")
	if !valid || (present && origin != b.origin) || (!present && !safeMethod(r.Method)) {
		return 0, ErrBoundary
	}
	site, present, valid := singleHeader(r.Header, "Sec-Fetch-Site")
	if !valid || (present && site != "same-origin" && !(site == "none" && safeMethod(r.Method))) {
		return 0, ErrBoundary
	}
	if peer.Addr().Unmap().Is4() {
		return 1, nil
	}
	return 2, nil
}

// Login accepts no query credential, no authorization header and no encoded
// body. Actual byte-limited, strict JSON parsing is the caller's obligation.
func loginRequest(r *http.Request) bool {
	if r.Method != http.MethodPost || r.URL.RawQuery != "" || r.URL.ForceQuery ||
		r.ContentLength > MaxLoginBodyBytes || r.ContentLength < -1 {
		return false
	}
	for _, name := range []string{"Authorization", CSRFHeader, "Content-Encoding"} {
		_, present, valid := singleHeader(r.Header, name)
		if !valid || present {
			return false
		}
	}
	contentType, present, valid := singleHeader(r.Header, "Content-Type")
	if !valid || !present {
		return false
	}
	mediaType, params, err := mime.ParseMediaType(contentType)
	return err == nil && mediaType == "application/json" &&
		(len(params) == 0 || (len(params) == 1 && strings.EqualFold(params["charset"], "utf-8")))
}

func bearer(r *http.Request) ([32]byte, bool) {
	raw, present, valid := singleHeader(r.Header, "Authorization")
	if !present || !valid || len(raw) != len("Bearer ")+TokenLength || !strings.HasPrefix(raw, "Bearer ") {
		return [32]byte{}, false
	}
	return tokenDigest(raw[len("Bearer "):])
}
