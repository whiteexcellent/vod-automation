package download

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func hlsRequest(t *testing.T, max int64) Request {
	t.Helper()
	return Request{URL: "https://media.example.test/v/master.m3u8", Destination: filepath.Join(t.TempDir(), "video.ts"), MaxBytes: max}
}

func playlistResponse(r *http.Request, body string) *http.Response {
	res := response(r, 200, int64(len(body)), strings.NewReader(body))
	res.Header.Set("Content-Type", "application/vnd.apple.mpegurl")
	return res
}

func tsResponse(r *http.Request, body []byte) *http.Response {
	res := response(r, 200, int64(len(body)), bytes.NewReader(body))
	res.Header.Set("Content-Type", "video/mp2t")
	return res
}

// Synthetic TS transport packets test framing and byte integrity, not
// decoder validity; core's ffprobe independently validates real media.
func tsFixture(count int, fill byte) []byte {
	b := bytes.Repeat([]byte{fill}, count*tsPacketSize)
	for i := 0; i < len(b); i += tsPacketSize {
		b[i], b[i+1], b[i+2], b[i+3] = 0x47, 0x01, 0x00, 0x10
	}
	return b
}

const mediaVOD = "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:6\n#EXT-X-PLAYLIST-TYPE:VOD\n#EXTINF:5.125,\na.ts\n#EXTINF:5.875,\nb.ts\n#EXT-X-ENDLIST\n"

func TestHLSSelectAndConcatenateExactBytes(t *testing.T) {
	master := "#EXTM3U\n#EXT-X-INDEPENDENT-SEGMENTS\n" +
		"#EXT-X-STREAM-INF:BANDWIDTH=9000000,RESOLUTION=1280x720,FRAME-RATE=120.000,CODECS=\"avc1.640028,mp4a.40.2\"\nlow.m3u8\n" +
		"#EXT-X-STREAM-INF:BANDWIDTH=9000000,RESOLUTION=1920x1080,FRAME-RATE=30.000\n30.m3u8\n" +
		"#EXT-X-STREAM-INF:BANDWIDTH=7000000,RESOLUTION=1920x1080,FRAME-RATE=60.000\n60-low.m3u8\n" +
		"#EXT-X-STREAM-INF:BANDWIDTH=8000000,RESOLUTION=1920x1080,FRAME-RATE=60.000\nhigh/60.m3u8\n"
	a, b := tsFixture(400, 0x11), tsFixture(390, 0x22)
	expected := append(append([]byte{}, a...), b...)
	req := hlsRequest(t, int64(len(expected)))
	var paths []string
	result, err := downloadHLS(context.Background(), req, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		paths = append(paths, r.URL.Path)
		if r.Header.Get("Accept-Encoding") != "identity" || r.Header.Get("Referer") != "" || r.Header.Get("Range") != "" {
			t.Fatalf("unexpected headers %v", r.Header)
		}
		switch r.URL.Path {
		case "/v/master.m3u8":
			return playlistResponse(r, master), nil
		case "/v/high/60.m3u8":
			return playlistResponse(r, mediaVOD), nil
		case "/v/high/a.ts":
			return tsResponse(r, a), nil
		case "/v/high/b.ts":
			return tsResponse(r, b), nil
		default:
			t.Fatalf("unexpected request: %s", r.URL.Path)
			return nil, nil
		}
	}))
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(expected)
	if result.Width != 1920 || result.Height != 1080 || result.FPS != 60 || result.Bandwidth != 8000000 ||
		result.DurationMS != 11000 || result.Segments != 2 || result.Bytes != int64(len(expected)) ||
		result.ContentType != "video/mp2t" || result.SHA256 != hex.EncodeToString(sum[:]) {
		t.Fatalf("bad result %+v", result)
	}
	if got := strings.Join(paths, ","); got != "/v/master.m3u8,/v/high/60.m3u8,/v/high/a.ts,/v/high/b.ts" {
		t.Fatalf("wrong requests %s", got)
	}
	data, err := os.ReadFile(req.Destination)
	if err != nil || !bytes.Equal(data, expected) {
		t.Fatalf("not exact %v", err)
	}
	assertClean(t, req, true)
}

func TestHLSRejectUnsupportedPlaylistBeforeSegmentFetch(t *testing.T) {
	validPrefix := "#EXTM3U\n#EXT-X-TARGETDURATION:6\n"
	for _, tc := range []struct{ name, body string }{
		{"live", strings.ReplaceAll(mediaVOD, "#EXT-X-ENDLIST\n", "")},
		{"encryption", validPrefix + "#EXT-X-KEY:METHOD=AES-128,URI=\"key\"\n#EXTINF:4,\na.ts\n#EXT-X-ENDLIST\n"},
		{"drm", validPrefix + "#EXT-X-KEY:METHOD=SAMPLE-AES,URI=\"skd://abc\"\n#EXTINF:4,\na.ts\n#EXT-X-ENDLIST\n"},
		{"key none", validPrefix + "#EXT-X-KEY:METHOD=NONE\n#EXTINF:4,\na.ts\n#EXT-X-ENDLIST\n"},
		{"byte range", validPrefix + "#EXT-X-BYTERANGE:188@0\n#EXTINF:4,\na.ts\n#EXT-X-ENDLIST\n"},
		{"map", validPrefix + "#EXT-X-MAP:URI=\"init.mp4\"\n#EXTINF:4,\na.ts\n#EXT-X-ENDLIST\n"},
		{"discontinuity", validPrefix + "#EXTINF:4,\na.ts\n#EXT-X-DISCONTINUITY\n#EXTINF:4,\nb.ts\n#EXT-X-ENDLIST\n"},
		{"low latency", validPrefix + "#EXT-X-PART:DURATION=1,URI=\"a.ts\"\n#EXTINF:4,\na.ts\n#EXT-X-ENDLIST\n"},
		{"event", strings.ReplaceAll(mediaVOD, "PLAYLIST-TYPE:VOD", "PLAYLIST-TYPE:EVENT")},
		{"target violation", strings.ReplaceAll(mediaVOD, "TARGETDURATION:6", "TARGETDURATION:4")},
		{"missing comma", strings.ReplaceAll(mediaVOD, "5.125,", "5.125")},
		{"negative duration", strings.ReplaceAll(mediaVOD, "5.125,", "-5,")},
		{"unbounded duration", strings.ReplaceAll(mediaVOD, "5.125,", "99999999,")},
		{"missing segment URI", strings.ReplaceAll(mediaVOD, "a.ts\n", "")},
		{"after endlist", mediaVOD + "#EXTINF:4,\nc.ts\n"},
		{"cross origin", strings.ReplaceAll(mediaVOD, "b.ts", "https://other.example.test/b.ts")},
		{"private IP", strings.ReplaceAll(mediaVOD, "b.ts", "https://127.0.0.1/b.ts")},
		{"query", strings.ReplaceAll(mediaVOD, "b.ts", "b.ts?secret=abc")},
		{"userinfo", strings.ReplaceAll(mediaVOD, "b.ts", "https://user:secret@media.example.test/b.ts")},
		{"fragment", strings.ReplaceAll(mediaVOD, "b.ts", "b.ts#x")},
		{"insecure", strings.ReplaceAll(mediaVOD, "b.ts", "http://media.example.test/b.ts")},
		{"nested segment playlist", strings.ReplaceAll(mediaVOD, "b.ts", "b.m3u8")},
		{"duplicate segment", strings.ReplaceAll(mediaVOD, "b.ts", "a.ts")},
		{"duplicate segment alias", strings.ReplaceAll(mediaVOD, "b.ts", "https://MEDIA.EXAMPLE.TEST:443/v/%61.ts")},
		{"duplicate variant", "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=2000,RESOLUTION=1280x720\na.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=3000,RESOLUTION=1920x1080\na.m3u8\n"},
		{"external audio", "#EXTM3U\n#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"a\",URI=\"a.m3u8\"\n#EXT-X-STREAM-INF:BANDWIDTH=2000,AUDIO=\"a\"\nv.m3u8\n"},
		{"audio reference", "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=2000,AUDIO=\"a\"\nv.m3u8\n"},
		{"duplicate attribute", "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=2000,BANDWIDTH=1000\nv.m3u8\n"},
		{"missing bandwidth", "#EXTM3U\n#EXT-X-STREAM-INF:RESOLUTION=1280x720\nv.m3u8\n"},
		{"missing resolution", "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=2000\na.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=3000,RESOLUTION=1920x1080\nb.m3u8\n"},
		{"ambiguous FPS", "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=2000,RESOLUTION=1920x1080\na.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=3000,RESOLUTION=1920x1080,FRAME-RATE=60\nb.m3u8\n"},
		{"oversized line", validPrefix + "#" + strings.Repeat("x", maxPlaylistLine) + "\n" + mediaVOD},
		{"oversized playlist", strings.Repeat("x", maxPlaylistBytes+1)},
		{"BOM", "\ufeff" + mediaVOD},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := hlsRequest(t, 10000)
			calls := 0
			_, err := downloadHLS(context.Background(), req, roundTripFunc(func(r *http.Request) (*http.Response, error) {
				calls++
				if calls != 1 {
					t.Fatalf("unsafe resource request: %s", r.URL.Path)
				}
				return playlistResponse(r, tc.body), nil
			}))
			if err == nil || calls != 1 || strings.Contains(err.Error(), "secret") {
				t.Fatalf("err=%v calls=%d", err, calls)
			}
			assertClean(t, req, false)
		})
	}
}

func TestHLSBoundedAndAtomicOnSegmentFailure(t *testing.T) {
	one, two := tsFixture(2, 0x11), tsFixture(3, 0x22)
	corrupt := append([]byte{}, two...)
	corrupt[tsPacketSize] = 0
	scrambled := append([]byte{}, two...)
	scrambled[3] |= 0x80
	transportError := append([]byte{}, two...)
	transportError[1] |= 0x80
	for _, tc := range []struct {
		name            string
		cap             int64
		second          []byte
		unknown, broken bool
		want            error
	}{
		{"known size cap", int64(len(one) + len(two) - 1), two, false, false, ErrTooLarge},
		{"unknown size cap", int64(len(one) + len(two) - 1), two, true, false, ErrTooLarge},
		{"bad packet", 10000, corrupt, false, false, ErrUnsupportedHLS},
		{"scrambled", 10000, scrambled, false, false, ErrUnsupportedHLS},
		{"transport error", 10000, transportError, false, false, ErrUnsupportedHLS},
		{"partial packet", 10000, two[:len(two)-1], false, false, ErrUnsupportedHLS},
		{"partial unknown packet", 10000, two[:len(two)-1], true, false, ErrUnsupportedHLS},
		{"interrupted", 10000, two, true, true, ErrInterrupted},
		{"empty segment", 10000, nil, false, false, ErrUnsupportedHLS},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := hlsRequest(t, tc.cap)
			_, err := downloadHLS(context.Background(), req, roundTripFunc(func(r *http.Request) (*http.Response, error) {
				switch r.URL.Path {
				case "/v/master.m3u8":
					return playlistResponse(r, mediaVOD), nil
				case "/v/a.ts":
					return tsResponse(r, one), nil
				case "/v/b.ts":
					length := int64(len(tc.second))
					if tc.unknown {
						length = -1
					}
					var body io.Reader = bytes.NewReader(tc.second)
					if tc.broken {
						body = io.MultiReader(body, brokenReader{})
					}
					res := response(r, 200, length, body)
					res.Header.Set("Content-Type", "video/mp2t")
					return res, nil
				default:
					return nil, fmt.Errorf("unexpected resource")
				}
			}))
			if !errors.Is(err, tc.want) {
				t.Fatalf("got %v want %v", err, tc.want)
			}
			assertClean(t, req, false)
		})
	}
}

func TestHLSRedirectAndDirectPlaylist(t *testing.T) {
	req := hlsRequest(t, 10000)
	a, b := tsFixture(2, 0x11), tsFixture(3, 0x22)
	result, err := downloadHLS(context.Background(), req, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/v/master.m3u8":
			res := response(r, 302, 0, bytes.NewReader(nil))
			res.Header.Set("Location", "/other/list.m3u8")
			return res, nil
		case "/other/list.m3u8":
			return playlistResponse(r, mediaVOD), nil
		case "/other/a.ts":
			return tsResponse(r, a), nil
		case "/other/b.ts":
			return tsResponse(r, b), nil
		default:
			return nil, fmt.Errorf("unexpected path")
		}
	}))
	if err != nil || result.Width != 0 || result.Height != 0 || result.FPS != 0 || result.Bandwidth != 0 || result.Segments != 2 || result.DurationMS != 11000 {
		t.Fatalf("%+v %v", result, err)
	}
	assertClean(t, req, true)
	for _, target := range []string{"https://other.example.test/a.ts", "https://media.example.test/a.ts?secret=abc", "http://media.example.test/a.ts", "https://127.0.0.1/a.ts"} {
		t.Run(target, func(t *testing.T) {
			req := hlsRequest(t, 10000)
			calls := 0
			_, err := downloadHLS(context.Background(), req, roundTripFunc(func(r *http.Request) (*http.Response, error) {
				calls++
				if calls == 1 {
					return playlistResponse(r, mediaVOD), nil
				}
				if calls > 2 {
					t.Fatal("unsafe redirect fetched")
				}
				res := response(r, 302, 0, bytes.NewReader(nil))
				res.Header.Set("Location", target)
				return res, nil
			}))
			if err == nil || calls != 2 || strings.Contains(err.Error(), "secret") {
				t.Fatalf("%v calls=%d", err, calls)
			}
			assertClean(t, req, false)
		})
	}
}

func TestHLSParserResourceBounds(t *testing.T) {
	base, _ := url.Parse("https://media.example.test/list.m3u8")
	var segments, variants strings.Builder
	for i := 0; i <= maxSegments; i++ {
		fmt.Fprintf(&segments, "#EXTINF:1,\ns%d.ts\n", i)
	}
	for i := 0; i <= maxVariants; i++ {
		fmt.Fprintf(&variants, "#EXT-X-STREAM-INF:BANDWIDTH=1000,RESOLUTION=1x1\nv%d.m3u8\n", i)
	}
	for _, tc := range []struct{ name, body string }{
		{"segments", "#EXTM3U\n#EXT-X-TARGETDURATION:1\n" + segments.String() + "#EXT-X-ENDLIST\n"},
		{"variants", "#EXTM3U\n" + variants.String()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := parsePlaylist([]byte(tc.body), base, base); !errors.Is(err, ErrUnsupportedHLS) {
				t.Fatalf("got %v", err)
			}
		})
	}
}

func TestHLSValidation(t *testing.T) {
	for _, raw := range []string{"https://media.example.test/video.mp4", "https://media.example.test/v.m3u8?token=x", "http://media.example.test/v.m3u8", "https://127.0.0.1/v.m3u8"} {
		if err := ValidateHLSURL(raw); err == nil {
			t.Fatalf("accepted %s", raw)
		}
	}
	if err := ValidateHLSURL("https://media.example.test/v.m3u8"); err != nil {
		t.Fatal(err)
	}
}
