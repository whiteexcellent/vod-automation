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
var ErrQualityUnavailable = errors.New("requested HLS quality is not advertised by this playlist")

type HLSQuality struct {
	Width     int     `json:"width"`
	Height    int     `json:"height"`
	FPS       float64 `json:"fps"`
	Bandwidth int64   `json:"bandwidth"`
}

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
	if ctx == nil || req.MaxBytes <= 0 || req.BytesPerSecond < 0 || req.Destination == "" || req.AllowQuery || req.QualityHeight < 0 || req.QualityHeight > 16384 || req.RequireCheckpoint && req.CheckpointID == "" {
		return zero, ErrInvalidRequest
	}
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	if err := req.Accounting.Validate(); err != nil {
		return zero, err
	}
	transport = accountTransport(req, transport)
	source, err := validateHLSURL(req.URL)
	if err != nil {
		return zero, err
	}
	if req.CheckpointID != "" {
		return downloadHLSDurable(ctx, req, source, transport)
	}
	destination := filepath.Clean(req.Destination)
	if _, err := os.Lstat(destination); !errors.Is(err, os.ErrNotExist) {
		return zero, ErrDestination
	}

	client := hlsClient(source, transport)
	first, err := fetchPlaylist(ctx, client, source, source)
	if err != nil {
		return zero, err
	}
	var selected hlsVariant
	media := first
	if len(first.variants) != 0 {
		selected, err = selectHeight(first.variants, req.QualityHeight)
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
	} else if req.QualityHeight != 0 {
		return zero, ErrQualityUnavailable
	}
	if len(media.segments) == 0 {
		return zero, ErrUnsupportedHLS
	}
	if int64(len(media.segments)) > req.MaxBytes/tsPacketSize {
		return zero, ErrTooLarge
	}
	if err := checkWriteSpace(ctx, req.CheckSpace, 0); err != nil {
		return zero, err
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
		max: req.MaxBytes, rate: downloadRate(req), buf: make([]byte, bufferSize),
		checkSpace: req.CheckSpace,
	}
	seenFinal := make(map[string]bool, len(media.segments))
	for _, segment := range media.segments {
		if err := fetchTSSegment(ctx, client, segment, source, stream, seenFinal); err != nil {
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
	if err := checkWriteSpace(ctx, req.CheckSpace, 0); err != nil {
		return zero, err
	}
	if err := checkPublishEffect(ctx, req); err != nil {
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

// Query-free HLS has one effective HTTPS port. Treat aliases with the same
// decoded path as ambiguous rather than appending a possible repeated segment.
func hlsResourceKey(u *url.URL) string {
	return originHost(u) + "\x00" + u.Path
}

func hlsClient(source *url.URL, transport http.RoundTripper) *http.Client {
	return &http.Client{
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
}

// InspectHLS returns the root playlist's advertised qualities without requesting variants or media.
func InspectHLS(ctx context.Context, raw string) ([]HLSQuality, error) {
	if ctx == nil {
		return nil, ErrInvalidRequest
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	transport := newTransport(false)
	defer transport.CloseIdleConnections()
	return inspectHLS(ctx, raw, transport)
}

func inspectHLS(ctx context.Context, raw string, transport http.RoundTripper) ([]HLSQuality, error) {
	source, err := validateHLSURL(raw)
	if err != nil {
		return nil, err
	}
	playlist, err := fetchPlaylist(ctx, hlsClient(source, transport), source, source)
	if err != nil {
		return nil, err
	}
	qualities := make([]HLSQuality, 0, len(playlist.variants))
	for _, v := range playlist.variants {
		qualities = append(qualities, HLSQuality{Width: v.width, Height: v.height, FPS: v.fps, Bandwidth: v.bandwidth})
	}
	return qualities, nil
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
	if blocked := budgetFailure(client); blocked != nil {
		return zero, blocked
	}
	if ctx.Err() != nil {
		return zero, ctx.Err()
	}
	if len(body) > maxPlaylistBytes || (resp.ContentLength >= 0 && int64(len(body)) > resp.ContentLength) {
		return zero, ErrUnsupportedHLS
	}
	if err != nil || (resp.ContentLength >= 0 && int64(len(body)) < resp.ContentLength) {
		return zero, interruptedTransfer()
	}
	base := uri
	if resp.Request != nil && resp.Request.URL != nil {
		base = resp.Request.URL
	}
	if _, err := validateHLSResource(base.String(), origin); err != nil {
		return zero, err
	}
	p, err := parsePlaylist(body, base, origin)
	if err != nil {
		return zero, err
	}
	p.fingerprint = digestStrings(base.String(), digestBytes(body))
	return p, nil
}

type hlsVariant struct {
	uri           *url.URL
	width, height int
	fps           float64
	bandwidth     int64
}
type hlsPlaylist struct {
	variants    []hlsVariant
	segments    []*url.URL
	duration    time.Duration
	fingerprint string
}

func parsePlaylist(body []byte, base, origin *url.URL) (hlsPlaylist, error) {
	var p hlsPlaylist
	if len(body) > maxPlaylistBytes || !utf8.Valid(body) {
		return p, ErrUnsupportedHLS
	}
	for i, b := range body {
		if b == '\r' && (i+1 == len(body) || body[i+1] != '\n') {
			return p, ErrUnsupportedHLS
		}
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
	version := int64(1)
	fractionalDuration := false
	seen := map[string]bool{}
	seenResources := map[string]bool{}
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
			key := hlsResourceKey(uri)
			if seenResources[key] {
				return hlsPlaylist{}, ErrUnsupportedHLS
			}
			seenResources[key] = true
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
			if !comma || err != nil || d < time.Millisecond || d > 24*time.Hour {
				return hlsPlaylist{}, ErrUnsupportedHLS
			}
			fractionalDuration = fractionalDuration || strings.Contains(duration, ".")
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
			version = n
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
	} else if !media || !end || target == 0 || len(p.segments) == 0 || maxRoundedDuration > target || (fractionalDuration && version < 3) {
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
	var averageBandwidth int64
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
			} else {
				averageBandwidth = n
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
			_, fraction, hasFraction := strings.Cut(a.value, ".")
			if a.quoted || err != nil || n > 1000*time.Second || (hasFraction && len(fraction) > 3) {
				return v, ErrUnsupportedHLS
			}
			v.fps = n.Seconds()
		case "CODECS":
			if !a.quoted || !validCodecList(a.value) {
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
	if v.bandwidth == 0 || averageBandwidth > v.bandwidth {
		return v, ErrUnsupportedHLS
	}
	return v, nil
}

// Accept only nonempty, bounded RFC 6381-style identifiers. These are source
// declarations, not proof of the encoded streams; the local probe is independent.
func validCodecList(raw string) bool {
	if len(raw) > 1024 {
		return false
	}
	seen := map[string]bool{}
	for _, codec := range strings.Split(raw, ",") {
		if codec == "" || seen[codec] || len(seen) >= 32 {
			return false
		}
		seen[codec] = true
		for _, part := range strings.Split(codec, ".") {
			if part == "" {
				return false
			}
			for _, c := range part {
				if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
					return false
				}
			}
		}
	}
	return true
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
		if found && (v.width != best.width || v.height != best.height) {
			return hlsVariant{}, ErrUnsupportedHLS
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

func selectHeight(variants []hlsVariant, height int) (hlsVariant, error) {
	if height == 0 {
		return selectVariant(variants)
	}
	var matches []hlsVariant
	for _, v := range variants {
		if v.height == height {
			matches = append(matches, v)
		}
	}
	if len(matches) == 0 {
		return hlsVariant{}, ErrQualityUnavailable
	}
	return selectVariant(matches)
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

func fetchTSSegment(ctx context.Context, client *http.Client, uri, origin *url.URL, t *transfer, seenFinal map[string]bool) error {
	return fetchTSSegmentEvidence(ctx, client, uri, origin, t, seenFinal, nil, nil)
}

// When verifying a completed segment, a matching strong validator and known
// length permit reusing its already verified local bytes. Without this proof,
// read and hash the entire segment into a discard writer instead.
func fetchTSSegmentEvidence(ctx context.Context, client *http.Client, uri, origin *url.URL, t *transfer, seenFinal map[string]bool, evidence, expected *segmentEvidence) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if seenFinal[digestStrings(hlsResourceKey(uri))] {
		return ErrUnsupportedHLS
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
	finalURI := uri
	if resp.Request != nil && resp.Request.URL != nil {
		finalURI = resp.Request.URL
	}
	if _, err := validateHLSResource(finalURI.String(), origin); err != nil {
		return err
	}
	key := digestStrings(hlsResourceKey(finalURI))
	if seenFinal[key] {
		return ErrUnsupportedHLS
	}
	seenFinal[key] = true
	proof := segmentEvidence{URI: digestStrings(uri.String()), Final: digestStrings(finalURI.String()), FinalKey: key}
	if validator := strongETag(resp.Header); validator != "" {
		proof.Validator = digestStrings(validator)
	}
	if expected != nil {
		if proof.URI != expected.URI || proof.Final != expected.Final || proof.FinalKey != expected.FinalKey || (expected.Validator != "" && proof.Validator != expected.Validator) || (resp.ContentLength >= 0 && resp.ContentLength != expected.Bytes) {
			return ErrSourceChanged
		}
		if proof.Validator != "" && proof.Validator == expected.Validator && resp.ContentLength == expected.Bytes {
			return nil
		}
	}
	if resp.ContentLength > t.max-t.total {
		return ErrTooLarge
	}
	if resp.ContentLength == 0 || (resp.ContentLength > 0 && resp.ContentLength%tsPacketSize != 0) {
		return ErrUnsupportedHLS
	}
	start := t.total
	segmentHash := sha256.New()
	originalWriter := t.writer
	if evidence != nil || expected != nil {
		t.writer = io.MultiWriter(originalWriter, segmentHash)
		defer func() { t.writer = originalWriter }()
	}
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
		if blocked := budgetFailure(client); blocked != nil {
			return blocked
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if int64(n) > remaining {
			return ErrTooLarge
		}
		if readErr != nil && readErr != io.EOF {
			return interruptedTransfer()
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
				return interruptedTransfer()
			}
			proof.Bytes = t.total - start
			proof.SHA256 = hex.EncodeToString(segmentHash.Sum(nil))
			if expected != nil && (proof.Bytes != expected.Bytes || proof.SHA256 != expected.SHA256) {
				return ErrSourceChanged
			}
			if evidence != nil {
				*evidence = proof
			}
			return nil
		}
	}
}

// Verify packet framing and reject transport-error or scrambled packets.
// This is not a codec decoder or a substitute for ffprobe.
func validTSHeader(p []byte) bool {
	return len(p) >= 4 && p[0] == 0x47 && p[1]&0x80 == 0 && p[3]&0xc0 == 0 && p[3]&0x30 != 0
}

// Validate the lengths of declared adaptation fields without interpreting
// PCR as decoded frame timestamps. A flag cannot refer beyond its own packet.
func validTSAdaptation(p []byte) bool {
	length := int(p[4])
	if length == 0 {
		return true
	}
	fields := p[5 : 5+length]
	flags := fields[0]
	fields = fields[1:]
	for _, field := range []struct {
		flag byte
		size int
	}{{0x10, 6}, {0x08, 6}, {0x04, 1}} {
		if flags&field.flag != 0 {
			if len(fields) < field.size {
				return false
			}
			fields = fields[field.size:]
		}
	}
	for _, flag := range []byte{0x02, 0x01} {
		if flags&flag != 0 {
			if len(fields) == 0 || int(fields[0]) > len(fields)-1 {
				return false
			}
			fields = fields[1+int(fields[0]):]
		}
	}
	return true
}

func validTSPackets(b []byte) bool {
	if len(b) == 0 || len(b)%tsPacketSize != 0 {
		return false
	}
	for len(b) > 0 {
		p := b[:tsPacketSize]
		if !validTSHeader(p) {
			return false
		}
		control := (p[3] >> 4) & 3
		switch control {
		case 0:
			return false
		case 2:
			if p[4] != 183 || !validTSAdaptation(p) {
				return false
			}
		case 3:
			if p[4] > 182 || !validTSAdaptation(p) {
				return false
			}
		}
		b = b[tsPacketSize:]
	}
	return true
}
