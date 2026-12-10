package download

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	maxPlaylistBytes = 2 * 1024 * 1024
	maxSegments      = 20000
	maxVariants      = 128
	maxPlaylistLine  = 8192
	tsPacketSize     = 188
)

var ErrUnsupportedHLS = errors.New("unsupported or invalid finite unencrypted MPEG-TS HLS VOD playlist")

// HLSResult contains the source's advertised variant quality (zero means not
// advertised), total declared duration, and number of concatenated TS segments.
// It does not claim that the media stream's actual resolution/FPS is verified.
type HLSResult struct {
	Result
	Width, Height int
	FPS           float64
	Bandwidth     int64
	DurationMS    int64
	Segments      int
}

// ValidateHLSURL is a network-free check for an explicitly supplied HTTPS
// playlist URL. Query parameters and credentials are never allowed.
func ValidateHLSURL(raw string) error {
	_, err := validateHLSURL(raw)
	return err
}

func validateHLSURL(raw string) (*url.URL, error) {
	u, err := validateHTTPSURL(raw, false)
	if err != nil {
		return nil, err
	}
	if !strings.HasSuffix(strings.ToLower(u.Path), ".m3u8") {
		return nil, ErrUnsupportedHLS
	}
	return u, nil
}

// DownloadHLS downloads a restricted, finite HLS VOD into a single unchanged
// concatenation of 188-byte TS packets. It supports no key, DRM, byte-range,
// discontinuity, init map, external rendition, live or nested master playlist.
// The caller must independently probe the published TS before registering it.
// MaxBytes limits output; at most two separately capped playlists are fetched.
func DownloadHLS(ctx context.Context, req Request) (HLSResult, error) {
	if ctx == nil {
		return HLSResult{}, ErrInvalidRequest
	}
	ctx, cancel := context.WithTimeout(ctx, maxTransferDuration)
	defer cancel()
	transport := newTransport(true)
	defer transport.CloseIdleConnections()
	return downloadHLS(ctx, req, transport)
}

func downloadHLS(ctx context.Context, req Request, transport http.RoundTripper) (HLSResult, error) {
	var zero HLSResult
	if ctx == nil || req.MaxBytes <= 0 || req.BytesPerSecond < 0 || req.Destination == "" || req.AllowQuery {
		return zero, ErrInvalidRequest
	}
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	source, err := validateHLSURL(req.URL)
	if err != nil {
		return zero, err
	}
	destination := filepath.Clean(req.Destination)
	if _, err := os.Lstat(destination); !errors.Is(err, os.ErrNotExist) {
		return zero, ErrDestination
	}

	client := &http.Client{
		Transport: transport,
		CheckRedirect: func(next *http.Request, via []*http.Request) error {
			next.Header.Del("Referer")
			if len(via) > maxRedirects {
				return ErrResponse
			}
			_, err := validateHLSResource(next.URL.String(), source)
			return err
		},
	}
	first, err := fetchPlaylist(ctx, client, source, source)
	if err != nil {
		return zero, err
	}
	var selected hlsVariant
	media := first
	if len(first.variants) != 0 {
		selected, err = selectVariant(first.variants)
		if err != nil {
			return zero, err
		}
		media, err = fetchPlaylist(ctx, client, selected.uri, source)
		if err != nil {
			return zero, err
		}
		if len(media.variants) != 0 {
			return zero, ErrUnsupportedHLS
		}
	}
	if len(media.segments) == 0 {
		return zero, ErrUnsupportedHLS
	}
	if int64(len(media.segments)) > req.MaxBytes/tsPacketSize {
		return zero, ErrTooLarge
	}
	file, err := os.CreateTemp(filepath.Dir(destination), ".vod-download-*.part")
	if err != nil {
		return zero, ErrDestination
	}
	defer os.Remove(file.Name())
	defer file.Close()
	hash := sha256.New()
	stream := &transfer{
		ctx: ctx, writer: io.MultiWriter(file, hash),
		max: req.MaxBytes, rate: req.BytesPerSecond, buf: make([]byte, bufferSize),
	}
	for _, segment := range media.segments {
		if err := fetchTSSegment(ctx, client, segment, source, stream); err != nil {
			return zero, err
		}
	}
	if err := ctx.Err(); err != nil {
		return zero, err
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
	return HLSResult{
		Result: Result{Bytes: stream.total, ContentType: "video/mp2t", SHA256: hex.EncodeToString(hash.Sum(nil))},
		Width:  selected.width, Height: selected.height, FPS: selected.fps, Bandwidth: selected.bandwidth,
		DurationMS: (media.duration.Nanoseconds() + int64(time.Millisecond)/2) / int64(time.Millisecond),
		Segments:   len(media.segments),
	}, nil
}

func originHost(u *url.URL) string {
	return strings.ToLower(u.Hostname())
}

func validateHLSResource(raw string, origin *url.URL) (*url.URL, error) {
	u, err := validateHTTPSURL(raw, false)
	if err != nil {
		return nil, err
	}
	// All accepted URLs have effective HTTPS port 443.
	if originHost(u) != originHost(origin) {
		return nil, ErrInvalidURL
	}
	return u, nil
}

func resolveHLSResource(raw string, base, origin *url.URL) (*url.URL, error) {
	if raw == "" || len(raw) > maxPlaylistLine || strings.TrimSpace(raw) != raw ||
		strings.ContainsAny(raw, "?#\\") {
		return nil, ErrUnsupportedHLS
	}
	ref, err := url.Parse(raw)
	if err != nil || ref.User != nil || ref.Opaque != "" {
		return nil, ErrUnsupportedHLS
	}
	return validateHLSResource(base.ResolveReference(ref).String(), origin)
}

func completeResponse(resp *http.Response) bool {
	// A connection-close-delimited body cannot prove whether it was truncated.
	// HTTP chunk framing and HTTP/2 end-of-stream supply a completion boundary.
	if resp.ContentLength >= 0 || resp.ProtoMajor >= 2 {
		return true
	}
	for _, coding := range resp.TransferEncoding {
		if strings.EqualFold(coding, "chunked") {
			return true
		}
	}
	return false
}

func hlsResponseType(resp *http.Response, allowed ...string) bool {
	v := resp.Header.Values("Content-Type")
	if len(v) == 0 {
		return true
	}
	if len(v) != 1 {
		return false
	}
	m, _, err := mime.ParseMediaType(v[0])
	if err != nil {
		return false
	}
	for _, a := range allowed {
		if m == a {
			return true
		}
	}
	return false
}

func fetchPlaylist(ctx context.Context, client *http.Client, uri, origin *url.URL) (hlsPlaylist, error) {
	var zero hlsPlaylist
	resp, err := get(ctx, client, uri, "", "")
	if err != nil {
		return zero, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 || !identityEncoding(resp) || len(resp.Header.Values("Content-Range")) != 0 ||
		!completeResponse(resp) ||
		!hlsResponseType(resp, "application/vnd.apple.mpegurl", "application/x-mpegurl", "audio/mpegurl", "audio/x-mpegurl", "application/octet-stream", "text/plain") {
		return zero, ErrUnsupportedHLS
	}
	if resp.ContentLength > maxPlaylistBytes {
		return zero, ErrUnsupportedHLS
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxPlaylistBytes+1))
	if ctx.Err() != nil {
		return zero, ctx.Err()
	}
	if err != nil || len(body) > maxPlaylistBytes || (resp.ContentLength >= 0 && int64(len(body)) != resp.ContentLength) {
		return zero, ErrUnsupportedHLS
	}
	base := uri
	if resp.Request != nil && resp.Request.URL != nil {
		base = resp.Request.URL
	}
	if _, err := validateHLSResource(base.String(), origin); err != nil {
		return zero, err
	}
	return parsePlaylist(body, base, origin)
}

type hlsVariant struct {
	uri           *url.URL
	width, height int
	fps           float64
	bandwidth     int64
}
type hlsPlaylist struct {
	variants []hlsVariant
	segments []*url.URL
	duration time.Duration
}

func parsePlaylist(body []byte, base, origin *url.URL) (hlsPlaylist, error) {
	var p hlsPlaylist
	if len(body) > maxPlaylistBytes || !utf8.Valid(body) {
		return p, ErrUnsupportedHLS
	}
	for _, r := range string(body) {
		if (r < 0x20 && r != '\n' && r != '\r') || (r >= 0x7f && r <= 0x9f) || r == 0xfeff {
			return p, ErrUnsupportedHLS
		}
	}
	scanner := bufio.NewScanner(bytes.NewReader(body))
	scanner.Buffer(make([]byte, 4096), maxPlaylistLine)
	if !scanner.Scan() || scanner.Text() != "#EXTM3U" {
		return p, ErrUnsupportedHLS
	}
	var pendingVariant *hlsVariant
	var pendingDuration time.Duration
	var maxRoundedDuration int64
	var target int64
	seen := map[string]bool{}
	end := false
	master, media := false, false
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			continue
		}
		if strings.TrimSpace(line) != line {
			return hlsPlaylist{}, ErrUnsupportedHLS
		}
		if end {
			// Only ordinary comments and blank lines may follow ENDLIST.
			if strings.HasPrefix(line, "#") && !strings.HasPrefix(line, "#EXT") {
				continue
			}
			return hlsPlaylist{}, ErrUnsupportedHLS
		}
		if pendingVariant != nil || pendingDuration != 0 {
			if strings.HasPrefix(line, "#") {
				return hlsPlaylist{}, ErrUnsupportedHLS
			}
			uri, err := resolveHLSResource(line, base, origin)
			if err != nil {
				return hlsPlaylist{}, err
			}
			if pendingVariant != nil {
				if len(p.variants) >= maxVariants {
					return hlsPlaylist{}, ErrUnsupportedHLS
				}
				pendingVariant.uri = uri
				p.variants = append(p.variants, *pendingVariant)
				pendingVariant = nil
			} else {
				if len(p.segments) >= maxSegments || p.duration > 7*24*time.Hour-pendingDuration {
					return hlsPlaylist{}, ErrUnsupportedHLS
				}
				if _, err := validateURL(uri.String(), false); err != nil {
					return hlsPlaylist{}, err
				}
				p.segments = append(p.segments, uri)
				p.duration += pendingDuration
				rounded := int64((pendingDuration + time.Second/2) / time.Second)
				if rounded > maxRoundedDuration {
					maxRoundedDuration = rounded
				}
				pendingDuration = 0
			}
			continue
		}
		if !strings.HasPrefix(line, "#") {
			return hlsPlaylist{}, ErrUnsupportedHLS
		}
		if !strings.HasPrefix(line, "#EXT") {
			continue
		}
		tag, value, hasValue := strings.Cut(line, ":")
		switch tag {
		case "#EXT-X-STREAM-INF":
			if media || !hasValue {
				return hlsPlaylist{}, ErrUnsupportedHLS
			}
			master = true
			v, err := parseVariant(value)
			if err != nil {
				return hlsPlaylist{}, err
			}
			pendingVariant = &v
		case "#EXTINF":
			if master || !hasValue {
				return hlsPlaylist{}, ErrUnsupportedHLS
			}
			media = true
			duration, _, comma := strings.Cut(value, ",")
			d, err := parseDecimalDuration(duration)
			if !comma || err != nil {
				return hlsPlaylist{}, ErrUnsupportedHLS
			}
			pendingDuration = d
		case "#EXT-X-TARGETDURATION":
			if master || seen[tag] || !hasValue {
				return hlsPlaylist{}, ErrUnsupportedHLS
			}
			media = true
			seen[tag] = true
			n, err := decimalInt(value, 86400)
			if err != nil || n == 0 {
				return hlsPlaylist{}, ErrUnsupportedHLS
			}
			target = n
		case "#EXT-X-MEDIA-SEQUENCE":
			if master || seen[tag] || !hasValue || len(p.segments) > 0 {
				return hlsPlaylist{}, ErrUnsupportedHLS
			}
			media = true
			seen[tag] = true
			if _, err := decimalInt(value, 1<<62); err != nil {
				return hlsPlaylist{}, ErrUnsupportedHLS
			}
		case "#EXT-X-PLAYLIST-TYPE":
			if master || seen[tag] || !hasValue || value != "VOD" {
				return hlsPlaylist{}, ErrUnsupportedHLS
			}
			media = true
			seen[tag] = true
		case "#EXT-X-ENDLIST":
			if master || hasValue || len(p.segments) == 0 {
				return hlsPlaylist{}, ErrUnsupportedHLS
			}
			media = true
			end = true
		case "#EXT-X-VERSION":
			if seen[tag] || !hasValue {
				return hlsPlaylist{}, ErrUnsupportedHLS
			}
			seen[tag] = true
			n, err := decimalInt(value, 20)
			if err != nil || n == 0 {
				return hlsPlaylist{}, ErrUnsupportedHLS
			}
		case "#EXT-X-INDEPENDENT-SEGMENTS":
			if seen[tag] || hasValue {
				return hlsPlaylist{}, ErrUnsupportedHLS
			}
			seen[tag] = true
		default:
			// Unsupported EXT tags are rejected, rather than ignored. In
			// particular keys, maps, byteranges, external renditions, live
			// extensions and discontinuities never cause resource fetches.
			return hlsPlaylist{}, ErrUnsupportedHLS
		}
	}
	if scanner.Err() != nil || pendingVariant != nil || pendingDuration != 0 {
		return hlsPlaylist{}, ErrUnsupportedHLS
	}
	if master {
		if media || len(p.variants) == 0 {
			return hlsPlaylist{}, ErrUnsupportedHLS
		}
	} else if !media || !end || target == 0 || len(p.segments) == 0 || maxRoundedDuration > target {
		return hlsPlaylist{}, ErrUnsupportedHLS
	}
	return p, nil
}

type attribute struct {
	value  string
	quoted bool
}

func parseAttributes(raw string) (map[string]attribute, error) {
	m := make(map[string]attribute)
	for len(raw) > 0 {
		key, rest, ok := strings.Cut(raw, "=")
		if !ok || key == "" {
			return nil, ErrUnsupportedHLS
		}
		for _, c := range key {
			if !(c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-') {
				return nil, ErrUnsupportedHLS
			}
		}
		if _, exists := m[key]; exists || len(m) >= 32 {
			return nil, ErrUnsupportedHLS
		}
		var a attribute
		if strings.HasPrefix(rest, "\"") {
			a.quoted = true
			i := strings.IndexByte(rest[1:], '"')
			if i < 0 {
				return nil, ErrUnsupportedHLS
			}
			a.value = rest[1 : i+1]
			rest = rest[i+2:]
		} else {
			i := strings.IndexByte(rest, ',')
			if i < 0 {
				i = len(rest)
			}
			a.value = rest[:i]
			rest = rest[i:]
			if strings.ContainsAny(a.value, "\" \t") {
				return nil, ErrUnsupportedHLS
			}
		}
		if a.value == "" {
			return nil, ErrUnsupportedHLS
		}
		m[key] = a
		if rest == "" {
			break
		}
		if rest[0] != ',' || len(rest) == 1 {
			return nil, ErrUnsupportedHLS
		}
		raw = rest[1:]
	}
	if len(m) == 0 {
		return nil, ErrUnsupportedHLS
	}
	return m, nil
}

func parseVariant(raw string) (hlsVariant, error) {
	var v hlsVariant
	attrs, err := parseAttributes(raw)
	if err != nil {
		return v, err
	}
	for key, a := range attrs {
		switch key {
		case "BANDWIDTH", "AVERAGE-BANDWIDTH":
			n, err := decimalInt(a.value, 1<<62)
			if a.quoted || err != nil || n == 0 {
				return v, ErrUnsupportedHLS
			}
			if key == "BANDWIDTH" {
				v.bandwidth = n
			}
		case "RESOLUTION":
			w, h, ok := strings.Cut(a.value, "x")
			width, e1 := decimalInt(w, 16384)
			height, e2 := decimalInt(h, 16384)
			if a.quoted || !ok || e1 != nil || e2 != nil || width == 0 || height == 0 {
				return v, ErrUnsupportedHLS
			}
			v.width, v.height = int(width), int(height)
		case "FRAME-RATE":
			n, err := parseDecimalDuration(a.value)
			if a.quoted || err != nil || n > 1000*time.Second {
				return v, ErrUnsupportedHLS
			}
			v.fps = n.Seconds()
		case "CODECS":
			if !a.quoted {
				return v, ErrUnsupportedHLS
			}
		case "VIDEO-RANGE":
			if a.quoted || (a.value != "SDR" && a.value != "PQ" && a.value != "HLG") {
				return v, ErrUnsupportedHLS
			}
		case "HDCP-LEVEL", "CLOSED-CAPTIONS":
			if a.quoted || a.value != "NONE" {
				return v, ErrUnsupportedHLS
			}
		default:
			return v, ErrUnsupportedHLS
		}
	}
	if v.bandwidth == 0 {
		return v, ErrUnsupportedHLS
	}
	return v, nil
}

// Use the greatest advertised pixel count, then FPS, then peak bandwidth.
// Ambiguous missing resolution or mixed FPS metadata at the top resolution is
// rejected rather than silently choosing a possibly lower-quality source.
func selectVariant(vs []hlsVariant) (hlsVariant, error) {
	if len(vs) == 0 {
		return hlsVariant{}, ErrUnsupportedHLS
	}
	if len(vs) == 1 {
		return vs[0], nil
	}
	best := vs[0]
	area := 0
	for _, v := range vs {
		if v.width == 0 || v.height == 0 {
			return hlsVariant{}, ErrUnsupportedHLS
		}
		if n := v.width * v.height; n > area {
			area = n
		}
	}
	found := false
	hasFPS, missingFPS := false, false
	for _, v := range vs {
		if v.width*v.height != area {
			continue
		}
		if v.fps == 0 {
			missingFPS = true
		} else {
			hasFPS = true
		}
		if !found || v.fps > best.fps || (v.fps == best.fps && v.bandwidth > best.bandwidth) {
			best = v
			found = true
		}
	}
	if hasFPS && missingFPS {
		return hlsVariant{}, ErrUnsupportedHLS
	}
	return best, nil
}

func decimalInt(s string, max int64) (int64, error) {
	if s == "" || len(s) > 19 {
		return 0, ErrUnsupportedHLS
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return 0, ErrUnsupportedHLS
		}
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n > max {
		return 0, ErrUnsupportedHLS
	}
	return n, nil
}

func parseDecimalDuration(s string) (time.Duration, error) {
	whole, fraction, hasFraction := strings.Cut(s, ".")
	n, err := decimalInt(whole, 86400)
	if err != nil {
		return 0, err
	}
	d := time.Duration(n) * time.Second
	if hasFraction {
		if fraction == "" || len(fraction) > 9 {
			return 0, ErrUnsupportedHLS
		}
		f, err := decimalInt(fraction, 999999999)
		if err != nil {
			return 0, err
		}
		for i := len(fraction); i < 9; i++ {
			f *= 10
		}
		d += time.Duration(f)
	}
	if d <= 0 {
		return 0, ErrUnsupportedHLS
	}
	return d, nil
}

func fetchTSSegment(ctx context.Context, client *http.Client, uri, origin *url.URL, t *transfer) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	resp, err := get(ctx, client, uri, "", "")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 || !identityEncoding(resp) || len(resp.Header.Values("Content-Range")) != 0 ||
		!completeResponse(resp) ||
		!hlsResponseType(resp, "video/mp2t", "video/mpeg", "application/mp2t", "application/octet-stream") {
		return ErrUnsupportedHLS
	}
	if resp.Request != nil && resp.Request.URL != nil {
		if _, err := validateHLSResource(resp.Request.URL.String(), origin); err != nil {
			return err
		}
	}
	if resp.ContentLength > t.max-t.total {
		return ErrTooLarge
	}
	if resp.ContentLength == 0 || (resp.ContentLength > 0 && resp.ContentLength%tsPacketSize != 0) {
		return ErrUnsupportedHLS
	}
	start := t.total
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		limit := len(t.buf) / tsPacketSize * tsPacketSize
		remaining := t.max - t.total
		if remaining < int64(limit) {
			limit = int(remaining) + 1
		}
		n, readErr := readProbe(resp.Body, t.buf[:limit])
		if err := ctx.Err(); err != nil {
			return err
		}
		if int64(n) > remaining {
			return ErrTooLarge
		}
		if readErr != nil && readErr != io.EOF {
			return ErrInterrupted
		}
		if resp.ContentLength >= 0 && int64(n) > resp.ContentLength-(t.total-start) {
			return ErrResponse
		}
		if n > 0 {
			if !validTSPackets(t.buf[:n]) {
				return ErrUnsupportedHLS
			}
			if err := t.write(t.buf[:n]); err != nil {
				return err
			}
		}
		if readErr == io.EOF {
			if t.total == start || (resp.ContentLength >= 0 && t.total-start != resp.ContentLength) {
				return ErrInterrupted
			}
			return nil
		}
	}
}

// Verify packet framing and reject transport-error or scrambled packets.
// This is not a codec decoder or a substitute for ffprobe.
func validTSPackets(b []byte) bool {
	if len(b) == 0 || len(b)%tsPacketSize != 0 {
		return false
	}
	for len(b) > 0 {
		p := b[:tsPacketSize]
		if p[0] != 0x47 || p[1]&0x80 != 0 || p[3]&0xc0 != 0 {
			return false
		}
		control := (p[3] >> 4) & 3
		switch control {
		case 0:
			return false
		case 2:
			if p[4] != 183 {
				return false
			}
		case 3:
			if p[4] > 182 {
				return false
			}
		}
		b = b[tsPacketSize:]
	}
	return true
}
