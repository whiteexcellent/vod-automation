// Package download fetches explicitly authorized HTTPS video files and a
// deliberately restricted subset of public HLS VOD. It does not discover media
// or accept browser credentials.
package download

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const bufferSize = 64 * 1024
const maxRedirects = 5
const maxTransferDuration = 24 * time.Hour

var (
	ErrInvalidRequest   = errors.New("invalid download request")
	ErrInvalidURL       = errors.New("invalid or disallowed HTTPS media URL")
	ErrAddress          = errors.New("media host must resolve exclusively to public IP addresses")
	ErrNetwork          = errors.New("HTTPS media connection failed")
	ErrResponse         = errors.New("unexpected HTTPS media response")
	ErrUnsupportedMedia = errors.New("unsupported direct video format")
	ErrTooLarge         = errors.New("media exceeds download byte limit")
	ErrInterrupted      = errors.New("media transfer interrupted or incomplete")
	ErrDestination      = errors.New("cannot create download destination without replacing an existing file")
	ErrIO               = errors.New("local download file operation failed")
)

// Request specifies an explicit source and a caller-controlled, trusted local
// destination. The parent directory must exist. MaxBytes is the total hard
// limit (including resumed bytes). BytesPerSecond is optional (0 = unlimited).
// AllowQuery opts in to URL queries, which can contain secrets; leave it false
// by default. No credentials or cookies are accepted.
type Request struct {
	URL            string
	Destination    string
	MaxBytes       int64
	BytesPerSecond int64
	AllowQuery     bool
}

// Result describes the published file. SHA256 covers its exact original bytes.
type Result struct {
	Bytes       int64
	ContentType string
	SHA256      string
}

// Download streams an authorized direct file. On interruption it may make one
// in-process range request guarded by a strong ETag. It never resumes across
// calls and never publishes a partial file. A same-directory hard link provides
// atomic no-replace publication; filesystems without that capability fail closed.
func Download(ctx context.Context, req Request) (Result, error) {
	if ctx == nil {
		return Result{}, ErrInvalidRequest
	}
	ctx, cancel := context.WithTimeout(ctx, maxTransferDuration)
	defer cancel()
	transport := newTransport(false)
	defer transport.CloseIdleConnections()
	return download(ctx, req, transport)
}

func newTransport(reuseConnections bool) *http.Transport {
	return &http.Transport{
		Proxy:                  nil,
		DialContext:            newPublicDialer(net.DefaultResolver.LookupNetIP, (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: -1}).DialContext),
		TLSClientConfig:        &tls.Config{MinVersion: tls.VersionTLS12},
		TLSHandshakeTimeout:    10 * time.Second,
		ResponseHeaderTimeout:  20 * time.Second,
		DisableCompression:     true,
		DisableKeepAlives:      !reuseConnections,
		IdleConnTimeout:        30 * time.Second,
		MaxIdleConns:           2,
		MaxIdleConnsPerHost:    2,
		MaxResponseHeaderBytes: 64 * 1024,
	}
}

// This private injection point is for deterministic local fixtures only.
// Public callers cannot disable the pinned dialer or TLS verification.
func download(ctx context.Context, req Request, transport http.RoundTripper) (Result, error) {
	var zero Result
	if ctx == nil || req.MaxBytes <= 0 || req.BytesPerSecond < 0 || req.Destination == "" {
		return zero, ErrInvalidRequest
	}
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	source, err := validateURL(req.URL, req.AllowQuery)
	if err != nil {
		return zero, err
	}

	destination := filepath.Clean(req.Destination)
	if _, err := os.Lstat(destination); !errors.Is(err, os.ErrNotExist) {
		return zero, ErrDestination
	}
	file, err := os.CreateTemp(filepath.Dir(destination), ".vod-download-*.part")
	if err != nil {
		return zero, ErrDestination
	}
	defer os.Remove(file.Name())
	defer file.Close()

	client := &http.Client{
		Transport: transport,
		CheckRedirect: func(next *http.Request, via []*http.Request) error {
			// Never send a validator to a different URI, or a Referer that
			// could expose an explicitly allowed query string.
			next.Header.Del("Referer")
			if len(via) > maxRedirects || via[0].Header.Get("Range") != "" {
				return ErrResponse
			}
			_, err := validateURL(next.URL.String(), req.AllowQuery)
			return err
		},
	}
	resp, err := get(ctx, client, source, "", "")
	if err != nil {
		return zero, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || len(resp.Header.Values("Content-Range")) != 0 || !identityEncoding(resp) || !completeResponse(resp) {
		return zero, ErrResponse
	}
	if resp.ContentLength > req.MaxBytes {
		return zero, ErrTooLarge
	}
	contentType, err := videoContentType(resp)
	if err != nil {
		return zero, err
	}
	finalURL := source
	if resp.Request != nil && resp.Request.URL != nil {
		finalURL = resp.Request.URL
	}
	if _, err := validateURL(finalURL.String(), req.AllowQuery); err != nil {
		return zero, err
	}

	expected := resp.ContentLength
	etag := strongETag(resp.Header)
	hash := sha256.New()
	stream := &transfer{
		ctx: ctx, writer: io.MultiWriter(file, hash),
		max: req.MaxBytes, rate: req.BytesPerSecond,
		buf: make([]byte, bufferSize),
	}
	// Read enough of the initial body to reject playlists, HTML and unknown
	// payloads before committing any bytes. Preserve the bytes verbatim.
	probeSize := int64(512)
	if expected >= 0 && expected < probeSize {
		probeSize = expected
	}
	if req.MaxBytes < probeSize {
		probeSize = req.MaxBytes
	}
	n, probeErr := readProbe(resp.Body, stream.buf[:int(probeSize)])
	if !videoSignature(stream.buf[:n]) {
		if err := ctx.Err(); err != nil {
			return zero, err
		}
		return zero, ErrUnsupportedMedia
	}
	if err := stream.write(stream.buf[:n]); err != nil {
		return zero, err
	}

	var interrupted bool
	if probeErr == nil {
		interrupted, err = stream.copy(resp.Body, expected)
	} else if probeErr == io.EOF {
		interrupted = expected >= 0 && stream.total != expected
		// A clean EOF can be a valid complete short unknown-length file.
	} else {
		interrupted = true
	}
	if err != nil {
		return zero, err
	}
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	if interrupted {
		_ = resp.Body.Close()
		// A range response is useful only with a known total and a strong
		// validator. Never append bytes from a 200 or changed representation.
		if expected <= stream.total || stream.total <= 0 || etag == "" {
			return zero, ErrInterrupted
		}
		start := stream.total
		ranged, err := get(ctx, client, finalURL, fmt.Sprintf("bytes=%d-", start), etag)
		if err != nil {
			return zero, err
		}
		defer ranged.Body.Close()
		rangeType, typeErr := videoContentType(ranged)
		wantRange := fmt.Sprintf("bytes %d-%d/%d", start, expected-1, expected)
		if ranged.StatusCode != http.StatusPartialContent ||
			len(ranged.Header.Values("Content-Range")) != 1 ||
			ranged.Header.Get("Content-Range") != wantRange ||
			strongETag(ranged.Header) != etag ||
			ranged.ContentLength != expected-start ||
			!identityEncoding(ranged) || typeErr != nil || rangeType != contentType {
			return zero, ErrInterrupted
		}
		interrupted, err = stream.copy(ranged.Body, expected)
		if err != nil {
			return zero, err
		}
		if interrupted {
			return zero, ErrInterrupted
		}
	}
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	if expected >= 0 && stream.total != expected {
		return zero, ErrInterrupted
	}
	if err := file.Sync(); err != nil {
		return zero, ErrIO
	}
	if err := file.Close(); err != nil {
		return zero, ErrIO
	}
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	if err := os.Link(file.Name(), destination); err != nil {
		return zero, ErrDestination
	}
	return Result{Bytes: stream.total, ContentType: contentType, SHA256: hex.EncodeToString(hash.Sum(nil))}, nil
}

func get(ctx context.Context, client *http.Client, source *url.URL, rangeHeader, etag string) (*http.Response, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, source.String(), nil)
	if err != nil {
		return nil, ErrInvalidURL
	}
	request.Header.Set("Accept-Encoding", "identity")
	if rangeHeader != "" {
		request.Header.Set("Range", rangeHeader)
		request.Header.Set("If-Range", etag)
	}
	response, err := client.Do(request)
	if err != nil {
		// *url.Error and transport errors may embed the full URL or credentials.
		// Return only classified errors, never the transport's raw message.
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		for _, known := range []error{ErrInvalidURL, ErrAddress, ErrResponse, ErrUnsupportedMedia} {
			if errors.Is(err, known) {
				return nil, known
			}
		}
		return nil, ErrNetwork
	}
	return response, nil
}

func identityEncoding(resp *http.Response) bool {
	values := resp.Header.Values("Content-Encoding")
	return !resp.Uncompressed && (len(values) == 0 || (len(values) == 1 && strings.EqualFold(strings.TrimSpace(values[0]), "identity")))
}

func videoContentType(resp *http.Response) (string, error) {
	values := resp.Header.Values("Content-Type")
	if len(values) == 0 {
		return "application/octet-stream", nil
	}
	if len(values) != 1 {
		return "", ErrUnsupportedMedia
	}
	t, _, err := mime.ParseMediaType(values[0])
	if err != nil || strings.Contains(t, "mpegurl") || !(strings.HasPrefix(t, "video/") || t == "application/octet-stream") {
		return "", ErrUnsupportedMedia
	}
	return t, nil
}

func videoSignature(b []byte) bool {
	if len(b) >= 8 {
		switch string(b[4:8]) {
		case "ftyp", "moov", "mdat", "wide", "free":
			// ISO BMFF / QuickTime. A container header is a format check,
			// not proof of decodability or duration.
			return b[0] != 0 || b[1] != 0 || b[2] != 0 || b[3] >= 8 || b[3] == 1
		}
	}
	if len(b) >= 4 {
		if string(b[:4]) == "\x1a\x45\xdf\xa3" || string(b[:4]) == "\x00\x00\x01\xba" {
			return true // EBML (WebM/Matroska), MPEG program stream
		}
	}
	if len(b) >= 9 && string(b[:3]) == "FLV" {
		return true
	}
	if len(b) >= 12 && string(b[:4]) == "RIFF" && string(b[8:12]) == "AVI " {
		return true
	}
	if len(b) >= 377 && b[0] == 0x47 && b[188] == 0x47 && b[376] == 0x47 {
		return true
	}
	if len(b) >= 389 && b[4] == 0x47 && b[196] == 0x47 && b[388] == 0x47 {
		return true
	}
	return false
}

func strongETag(h http.Header) string {
	v := h.Values("ETag")
	if len(v) != 1 {
		return ""
	}
	tag := strings.TrimSpace(v[0])
	if len(tag) < 2 || tag[0] != '"' || tag[len(tag)-1] != '"' {
		return ""
	}
	for i := 1; i < len(tag)-1; i++ {
		if tag[i] < 0x21 || tag[i] == '"' || tag[i] > 0x7e {
			return ""
		}
	}
	return tag
}

// Unlike io.ReadFull, preserve a body read error even when it accompanies
// the last requested byte, and distinguish clean EOF from truncated framing.
func readProbe(body io.Reader, buf []byte) (int, error) {
	n, empty := 0, 0
	for n < len(buf) {
		k, err := body.Read(buf[n:])
		n += k
		if err != nil {
			return n, err
		}
		if k == 0 {
			empty++
			if empty >= 100 {
				return n, io.ErrNoProgress
			}
		} else {
			empty = 0
		}
	}
	return n, nil
}

type transfer struct {
	ctx              context.Context
	writer           io.Writer
	max, rate, total int64
	buf              []byte
}

func (t *transfer) write(data []byte) error {
	if err := t.ctx.Err(); err != nil {
		return err
	}
	if int64(len(data)) > t.max-t.total {
		return ErrTooLarge
	}
	if t.rate > 0 && len(data) > 0 {
		// At most one 64 KiB buffer; pacing is cancellation-aware and never
		// converts an arbitrarily large file size into a time.Duration.
		delay := time.Duration(float64(len(data)) / float64(t.rate) * float64(time.Second))
		timer := time.NewTimer(delay)
		defer timer.Stop()
		select {
		case <-t.ctx.Done():
			return t.ctx.Err()
		case <-timer.C:
		}
	}
	n, err := t.writer.Write(data)
	if err != nil || n != len(data) {
		return ErrIO
	}
	t.total += int64(n)
	return nil
}

// copy distinguishes a remote read interruption from a local I/O or limit
// failure. expected is the entire representation length, or -1 if unknown.
func (t *transfer) copy(body io.Reader, expected int64) (bool, error) {
	emptyReads := 0
	for {
		if err := t.ctx.Err(); err != nil {
			return false, err
		}
		limit := len(t.buf)
		remaining := t.max - t.total
		if remaining < int64(limit) {
			limit = int(remaining) + 1
		}
		n, err := body.Read(t.buf[:limit])
		if n > 0 {
			emptyReads = 0
			if expected >= 0 && int64(n) > expected-t.total {
				return false, ErrResponse
			}
			if e := t.write(t.buf[:n]); e != nil {
				return false, e
			}
		} else {
			emptyReads++
			if emptyReads >= 100 {
				return true, nil
			}
		}
		if err != nil {
			if e := t.ctx.Err(); e != nil {
				return false, e
			}
			if err == io.EOF {
				return expected >= 0 && t.total != expected, nil
			}
			return true, nil
		}
	}
}

// ValidateURL checks syntax, scheme, port, query policy, manifest extension
// and literal IP restrictions without network access. DNS and redirects are
// checked again at connection time by Download.
func ValidateURL(raw string, allowQuery bool) error {
	_, err := validateURL(raw, allowQuery)
	return err
}

func validateURL(raw string, allowQuery bool) (*url.URL, error) {
	u, err := validateHTTPSURL(raw, allowQuery)
	if err != nil {
		return nil, err
	}
	path := strings.ToLower(u.Path)
	for _, ext := range []string{".m3u8", ".m3u", ".mpd"} {
		if strings.HasSuffix(path, ext) {
			return nil, ErrUnsupportedMedia
		}
	}
	return u, nil
}

func validateHTTPSURL(raw string, allowQuery bool) (*url.URL, error) {
	if len(raw) > 8192 {
		return nil, ErrInvalidURL
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.Opaque != "" || u.User != nil ||
		u.Fragment != "" || strings.Contains(raw, "#") || (!allowQuery && (u.RawQuery != "" || u.ForceQuery)) ||
		(u.Port() != "" && u.Port() != "443") || strings.HasSuffix(u.Host, ":") ||
		strings.Contains(u.Path, "\\") {
		return nil, ErrInvalidURL
	}
	host := u.Hostname()
	if host == "" || strings.Contains(host, "%") {
		return nil, ErrInvalidURL
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		if !publicIP(addr) {
			return nil, ErrAddress
		}
	} else if !validHostname(host) {
		return nil, ErrInvalidURL
	}
	return u, nil
}

func validHostname(host string) bool {
	host = strings.TrimSuffix(host, ".")
	if len(host) == 0 || len(host) > 253 || !strings.Contains(host, ".") {
		return false
	}
	for _, label := range strings.Split(host, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for i := range label {
			c := label[i]
			if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-') {
				return false
			}
		}
	}
	return true
}

var blockedPrefixes = func() []netip.Prefix {
	ranges := []string{
		"0.0.0.0/8", "10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8",
		"169.254.0.0/16", "168.63.129.16/32", "172.16.0.0/12", "192.0.0.0/24",
		"192.0.2.0/24", "192.88.99.0/24", "192.168.0.0/16",
		"198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24",
		"224.0.0.0/4", "240.0.0.0/4",
		"2001::/23", "2001:db8::/32", "2002::/16", "3fff::/20",
	}
	out := make([]netip.Prefix, 0, len(ranges))
	for _, s := range ranges {
		out = append(out, netip.MustParsePrefix(s))
	}
	return out
}()

var globalV6 = netip.MustParsePrefix("2000::/3")

func publicIP(addr netip.Addr) bool {
	if !addr.IsValid() || addr.Zone() != "" {
		return false
	}
	addr = addr.Unmap()
	if !addr.IsGlobalUnicast() || addr.IsPrivate() {
		return false
	}
	if addr.Is6() && !globalV6.Contains(addr) {
		return false
	}
	for _, prefix := range blockedPrefixes {
		if prefix.Contains(addr) {
			return false
		}
	}
	return true
}

type lookupFunc func(context.Context, string, string) ([]netip.Addr, error)
type dialFunc func(context.Context, string, string) (net.Conn, error)

func newPublicDialer(lookup lookupFunc, dial dialFunc) dialFunc {
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		host, port, err := net.SplitHostPort(address)
		if err != nil || port != "443" || (network != "tcp" && network != "tcp4" && network != "tcp6") {
			return nil, ErrAddress
		}
		var ips []netip.Addr
		if ip, e := netip.ParseAddr(host); e == nil {
			ips = []netip.Addr{ip}
		} else {
			if !validHostname(host) {
				return nil, ErrAddress
			}
			// A trailing dot avoids local DNS search suffix expansion.
			ips, err = lookup(ctx, "ip", strings.TrimSuffix(host, ".")+".")
			if err != nil {
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				return nil, ErrNetwork
			}
		}
		if len(ips) == 0 {
			return nil, ErrAddress
		}
		// Reject mixed public/private DNS answers before making ANY connection.
		for _, ip := range ips {
			if !publicIP(ip) {
				return nil, ErrAddress
			}
		}
		for _, ip := range ips {
			ip = ip.Unmap()
			conn, e := dial(ctx, network, net.JoinHostPort(ip.String(), port))
			if e == nil {
				return &idleConn{Conn: conn}, nil
			}
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
		}
		return nil, ErrNetwork
	}
}

// Bound a stalled socket read without imposing a total duration limit on
// large files. The request context also interrupts transport operations.
type idleConn struct{ net.Conn }

func (c *idleConn) Read(p []byte) (int, error) {
	if err := c.SetReadDeadline(time.Now().Add(30 * time.Second)); err != nil {
		return 0, err
	}
	return c.Conn.Read(p)
}
