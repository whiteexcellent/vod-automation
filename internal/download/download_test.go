package download

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type brokenReader struct{}

func (brokenReader) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }

func fixture(size int) []byte {
	b := bytes.Repeat([]byte{0x42}, size)
	copy(b, []byte{0, 0, 0, 24, 'f', 't', 'y', 'p', 'i', 's', 'o', 'm'})
	return b
}
func response(r *http.Request, status int, length int64, body io.Reader) *http.Response {
	resp := &http.Response{
		StatusCode: status, ContentLength: length, Request: r,
		Header: http.Header{"Content-Type": []string{"video/mp4"}},
		Body:   io.NopCloser(body),
	}
	if length < 0 {
		resp.TransferEncoding = []string{"chunked"}
	}
	return resp
}
func testRequest(t *testing.T, max int64) Request {
	t.Helper()
	return Request{URL: "https://media.example.test/video.mp4", Destination: filepath.Join(t.TempDir(), "video.mp4"), MaxBytes: max}
}
func assertClean(t *testing.T, req Request, published bool) {
	t.Helper()
	files, err := os.ReadDir(filepath.Dir(req.Destination))
	if err != nil {
		t.Fatal(err)
	}
	if published {
		if len(files) != 1 || files[0].Name() != filepath.Base(req.Destination) {
			t.Fatalf("unexpected directory after publish: %v", files)
		}
	} else if len(files) != 0 {
		t.Fatalf("partial output leaked: %v", files)
	}
}

func TestDownloadExactBytes(t *testing.T) {
	data := fixture(256*1024 + 17)
	req := testRequest(t, int64(len(data)))
	result, err := download(context.Background(), req, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("Accept-Encoding") != "identity" || r.Header.Get("Range") != "" {
			t.Fatalf("unexpected headers: %v", r.Header)
		}
		return response(r, 200, int64(len(data)), bytes.NewReader(data)), nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(data)
	if result.Bytes != int64(len(data)) || result.SHA256 != hex.EncodeToString(digest[:]) || result.ContentType != "video/mp4" {
		t.Fatalf("bad result: %+v", result)
	}
	actual, err := os.ReadFile(req.Destination)
	if err != nil || !bytes.Equal(actual, data) {
		t.Fatalf("output not exact: %v", err)
	}
	assertClean(t, req, true)
}

func TestUnknownLength(t *testing.T) {
	for _, tc := range []struct {
		name        string
		data        []byte
		cap         int64
		interrupted bool
		want        error
	}{
		{"short clean", fixture(24), 24, false, nil},
		{"short truncated framing", fixture(24), 100, false, nil},
		{"cap exceeded", fixture(8192), 1024, false, ErrTooLarge},
		{"unknown truncated", fixture(4096), 8192, true, ErrInterrupted},
		{"unknown truncated short", fixture(24), 8192, true, ErrInterrupted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := testRequest(t, tc.cap)
			_, err := download(context.Background(), req, roundTripFunc(func(r *http.Request) (*http.Response, error) {
				var body io.Reader = bytes.NewReader(tc.data)
				if tc.interrupted {
					body = io.MultiReader(body, brokenReader{})
				}
				return response(r, 200, -1, body), nil
			}))
			if !errors.Is(err, tc.want) {
				t.Fatalf("got %v want %v", err, tc.want)
			}
			assertClean(t, req, tc.want == nil)
		})
	}
}

func TestRejectResponseAndNoClobber(t *testing.T) {
	tests := []struct {
		name           string
		status         int
		length         int64
		mime, encoding string
		body           []byte
		want           error
	}{
		{"oversize", 200, 20000, "video/mp4", "", fixture(100), ErrTooLarge},
		{"html", 200, 100, "text/html", "", []byte("<html>bad</html>"), ErrUnsupportedMedia},
		{"mislabeled playlist", 200, 20, "video/mp4", "", []byte("#EXTM3U\n#EXTINF"), ErrUnsupportedMedia},
		{"playlist mime", 200, 100, "application/vnd.apple.mpegurl", "", fixture(100), ErrUnsupportedMedia},
		{"encoded", 200, 100, "video/mp4", "gzip", fixture(100), ErrResponse},
		{"unsolicited partial", 206, 100, "video/mp4", "", fixture(100), ErrResponse},
		{"short known length", 200, 5000, "video/mp4", "", fixture(1024), ErrInterrupted},
		{"overreported body", 200, 24, "video/mp4", "", fixture(100), ErrResponse},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := testRequest(t, 10000)
			_, err := download(context.Background(), req, roundTripFunc(func(r *http.Request) (*http.Response, error) {
				resp := response(r, tc.status, tc.length, bytes.NewReader(tc.body))
				resp.Header.Set("Content-Type", tc.mime)
				if tc.encoding != "" {
					resp.Header.Set("Content-Encoding", tc.encoding)
				}
				return resp, nil
			}))
			if !errors.Is(err, tc.want) {
				t.Fatalf("got %v want %v", err, tc.want)
			}
			assertClean(t, req, false)
		})
	}
	t.Run("existing destination", func(t *testing.T) {
		req := testRequest(t, 1000)
		if err := os.WriteFile(req.Destination, []byte("existing"), 0600); err != nil {
			t.Fatal(err)
		}
		_, err := download(context.Background(), req, roundTripFunc(func(*http.Request) (*http.Response, error) {
			t.Fatal("requested network despite existing destination")
			return nil, nil
		}))
		if !errors.Is(err, ErrDestination) {
			t.Fatal(err)
		}
		actual, _ := os.ReadFile(req.Destination)
		if string(actual) != "existing" {
			t.Fatalf("existing file modified: %q", actual)
		}
		assertClean(t, req, true)
	})
	t.Run("destination appears before publication", func(t *testing.T) {
		req := testRequest(t, 1000)
		_, err := download(context.Background(), req, roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if err := os.WriteFile(req.Destination, []byte("other worker"), 0600); err != nil {
				t.Fatal(err)
			}
			return response(r, 200, 100, bytes.NewReader(fixture(100))), nil
		}))
		if !errors.Is(err, ErrDestination) {
			t.Fatal(err)
		}
		actual, _ := os.ReadFile(req.Destination)
		if string(actual) != "other worker" {
			t.Fatalf("racing file modified: %q", actual)
		}
		assertClean(t, req, true)
	})
}

func TestResumeStrongValidator(t *testing.T) {
	data := fixture(9000)
	for _, tc := range []struct {
		name, initialTag, resumeTag, contentRange string
		status, expectedCalls                     int
		length                                    int64
		secondBroken                              bool
		want                                      error
	}{
		{"valid", "\"v1\"", "\"v1\"", "bytes 2048-8999/9000", 206, 2, 6952, false, nil},
		{"weak", "W/\"v1\"", "\"v1\"", "bytes 2048-8999/9000", 206, 1, 6952, false, ErrInterrupted},
		{"no validator", "", "", "bytes 2048-8999/9000", 206, 1, 6952, false, ErrInterrupted},
		{"changed", "\"v1\"", "\"v2\"", "bytes 2048-8999/9000", 206, 2, 6952, false, ErrInterrupted},
		{"wrong range", "\"v1\"", "\"v1\"", "bytes 2047-8999/9000", 206, 2, 6952, false, ErrInterrupted},
		{"wrong total", "\"v1\"", "\"v1\"", "bytes 2048-8999/9001", 206, 2, 6952, false, ErrInterrupted},
		{"wrong length", "\"v1\"", "\"v1\"", "bytes 2048-8999/9000", 206, 2, 6951, false, ErrInterrupted},
		{"ignored range", "\"v1\"", "\"v1\"", "", 200, 2, 9000, false, ErrInterrupted},
		{"second interruption", "\"v1\"", "\"v1\"", "bytes 2048-8999/9000", 206, 2, 6952, true, ErrInterrupted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := testRequest(t, 9000)
			calls := 0
			result, err := download(context.Background(), req, roundTripFunc(func(r *http.Request) (*http.Response, error) {
				calls++
				if calls == 1 {
					resp := response(r, 200, 9000, io.MultiReader(bytes.NewReader(data[:2048]), brokenReader{}))
					if tc.initialTag != "" {
						resp.Header.Set("ETag", tc.initialTag)
					}
					return resp, nil
				}
				if calls > 2 {
					t.Fatal("too many retries")
				}
				if r.Header.Get("Range") != "bytes=2048-" || r.Header.Get("If-Range") != tc.initialTag {
					t.Fatalf("invalid resume request: %v", r.Header)
				}
				var body io.Reader = bytes.NewReader(data[2048:])
				if tc.secondBroken {
					body = io.MultiReader(bytes.NewReader(data[2048:4000]), brokenReader{})
				}
				resp := response(r, tc.status, tc.length, body)
				resp.Header.Set("ETag", tc.resumeTag)
				if tc.contentRange != "" {
					resp.Header.Set("Content-Range", tc.contentRange)
				}
				return resp, nil
			}))
			if !errors.Is(err, tc.want) || calls != tc.expectedCalls {
				t.Fatalf("err=%v calls=%d, expected %v/%d", err, calls, tc.want, tc.expectedCalls)
			}
			if tc.want == nil {
				actual, err := os.ReadFile(req.Destination)
				sum := sha256.Sum256(data)
				if err != nil || !bytes.Equal(actual, data) || result.SHA256 != hex.EncodeToString(sum[:]) {
					t.Fatalf("resume corrupted file: %v", err)
				}
			}
			assertClean(t, req, tc.want == nil)
		})
	}
}

func TestValidateURL(t *testing.T) {
	for _, raw := range []string{
		"http://media.example.com/video.mp4", "https://user:secret@media.example.com/video.mp4",
		"https://media.example.com:444/video.mp4", "https://media.example.com/video.mp4?token=secret",
		"https://media.example.com/video.mp4?", "https://media.example.com/video.mp4#fragment",
		"https://media.example.com/video.m3u8", "https://media.example.com/video.MPD",
		"https://127.0.0.1/v", "https://[::1]/v", "https://[::ffff:10.0.0.1]/v",
		"https://169.254.169.254/v", "https://168.63.129.16/v", "https://localhost/v",
		"https://media..example.com/v", "https://[fe80::1%25eth0]/v",
	} {
		if err := ValidateURL(raw, false); err == nil {
			t.Errorf("accepted %q", raw)
		}
	}
	for _, raw := range []string{"https://media.example.com/video.mp4", "https://8.8.8.8/video.mp4", "https://[2606:4700:4700::1111]/v", "https://media.example.com.:443/v"} {
		if err := ValidateURL(raw, false); err != nil {
			t.Errorf("rejected %q: %v", raw, err)
		}
	}
	if err := ValidateURL("https://media.example.com/v?token=x", true); err != nil {
		t.Fatal(err)
	}
}

func TestPublicIPPolicyAndPinnedDial(t *testing.T) {
	for _, s := range []string{"0.0.0.0", "10.0.0.1", "100.64.0.1", "127.1.2.3", "169.254.169.254", "168.63.129.16", "172.31.0.1", "192.0.0.1", "192.0.2.1", "192.168.1.1", "198.18.0.1", "198.51.100.1", "203.0.113.1", "224.0.0.1", "240.1.1.1", "::", "::1", "::ffff:10.0.0.1", "64:ff9b::a00:1", "fc00::1", "fe80::1", "2001:db8::1", "2002:a00:1::1", "3fff::1"} {
		if publicIP(netip.MustParseAddr(s)) {
			t.Errorf("accepted reserved address %s", s)
		}
	}
	for _, s := range []string{"8.8.8.8", "1.1.1.1", "2606:4700:4700::1111"} {
		if !publicIP(netip.MustParseAddr(s)) {
			t.Errorf("rejected public address %s", s)
		}
	}
	public := netip.MustParseAddr("8.8.8.8")
	private := netip.MustParseAddr("127.0.0.1")
	for _, tc := range []struct {
		name string
		ips  []netip.Addr
		want error
	}{
		{"mixed", []netip.Addr{public, private}, ErrAddress},
		{"only public", []netip.Addr{public}, nil},
		{"empty", nil, ErrAddress},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			dialer := newPublicDialer(func(_ context.Context, network, host string) ([]netip.Addr, error) {
				if network != "ip" || host != "media.example.com." {
					t.Fatalf("unexpected lookup: %s %s", network, host)
				}
				return tc.ips, nil
			}, func(_ context.Context, network, address string) (net.Conn, error) {
				calls++
				if network != "tcp" || address != "8.8.8.8:443" {
					t.Fatalf("not pinned: %s %s", network, address)
				}
				a, b := net.Pipe()
				t.Cleanup(func() { a.Close(); b.Close() })
				return a, nil
			})
			c, err := dialer(context.Background(), "tcp", "media.example.com:443")
			if !errors.Is(err, tc.want) {
				t.Fatalf("got %v want %v", err, tc.want)
			}
			if c != nil {
				c.Close()
			}
			if tc.want != nil && calls != 0 || tc.want == nil && calls != 1 {
				t.Fatalf("dial calls %d", calls)
			}
		})
	}
}

func TestRedirectAndRedaction(t *testing.T) {
	for _, target := range []string{"http://media.example.com/v", "https://127.0.0.1/v", "https://media.example.com/v?secret=abc", "https://user:secret@media.example.com/v", "https://media.example.com/v.m3u8"} {
		t.Run(target, func(t *testing.T) {
			req := testRequest(t, 1000)
			calls := 0
			_, err := download(context.Background(), req, roundTripFunc(func(r *http.Request) (*http.Response, error) {
				calls++
				if calls > 1 {
					t.Fatal("unsafe redirect sent")
				}
				res := response(r, 302, 0, bytes.NewReader(nil))
				res.Header.Set("Location", target)
				return res, nil
			}))
			if err == nil || strings.Contains(err.Error(), "secret") {
				t.Fatalf("unexpected error %v", err)
			}
			assertClean(t, req, false)
		})
	}
	t.Run("allowed query and redirect without referer", func(t *testing.T) {
		req := testRequest(t, 1000)
		req.AllowQuery = true
		req.URL += "?token=secret"
		calls := 0
		_, err := download(context.Background(), req, roundTripFunc(func(r *http.Request) (*http.Response, error) {
			calls++
			if calls == 1 {
				res := response(r, 302, 0, bytes.NewReader(nil))
				res.Header.Set("Location", "https://other.example.com/video.mp4")
				return res, nil
			}
			if r.Header.Get("Referer") != "" {
				t.Fatal("referer leaked")
			}
			return response(r, 200, 100, bytes.NewReader(fixture(100))), nil
		}))
		if err != nil || calls != 2 {
			t.Fatalf("%v calls=%d", err, calls)
		}
		assertClean(t, req, true)
	})
	t.Run("network error scrubbed", func(t *testing.T) {
		req := testRequest(t, 1000)
		req.AllowQuery = true
		req.URL += "?secret=abc"
		_, err := download(context.Background(), req, roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return nil, fmt.Errorf("failed at %s", r.URL)
		}))
		if !errors.Is(err, ErrNetwork) || strings.Contains(err.Error(), "secret") {
			t.Fatalf("unsafe error: %v", err)
		}
		assertClean(t, req, false)
	})
}

func TestCancellationDuringPacing(t *testing.T) {
	req := testRequest(t, 10000)
	req.BytesPerSecond = 1
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_, err := download(ctx, req, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		time.AfterFunc(10*time.Millisecond, cancel)
		return response(r, 200, 1000, bytes.NewReader(fixture(1000))), nil
	}))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v", err)
	}
	assertClean(t, req, false)
}

func TestCloseDelimitedBodyFailsClosed(t *testing.T) {
	req := testRequest(t, 1000)
	_, err := download(context.Background(), req, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		res := response(r, 200, -1, bytes.NewReader(fixture(100)))
		res.TransferEncoding = nil
		res.Close = true
		res.ProtoMajor = 1
		res.ProtoMinor = 1
		return res, nil
	}))
	if !errors.Is(err, ErrResponse) {
		t.Fatalf("unexpected result %v", err)
	}
	assertClean(t, req, false)
}

func TestResumeCannotRedirectValidator(t *testing.T) {
	req := testRequest(t, 10000)
	calls := 0
	_, err := download(context.Background(), req, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		switch calls {
		case 1:
			res := response(r, 200, 5000, io.MultiReader(bytes.NewReader(fixture(1000)), brokenReader{}))
			res.Header.Set("ETag", "\"original\"")
			return res, nil
		case 2:
			if r.Header.Get("If-Range") != "\"original\"" {
				t.Fatal("missing validator")
			}
			res := response(r, 302, 0, bytes.NewReader(nil))
			res.Header.Set("Location", "https://media.example.test/other.mp4")
			return res, nil
		default:
			t.Fatal("redirected range request")
			return nil, nil
		}
	}))
	if !errors.Is(err, ErrResponse) || calls != 2 {
		t.Fatalf("unexpected result %v, calls=%d", err, calls)
	}
	assertClean(t, req, false)
}

func TestDNSRebindingRejectedOnNewConnection(t *testing.T) {
	lookups, dials := 0, 0
	dialer := newPublicDialer(func(_ context.Context, _, _ string) ([]netip.Addr, error) {
		lookups++
		if lookups == 1 {
			return []netip.Addr{netip.MustParseAddr("8.8.8.8")}, nil
		}
		return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
	}, func(_ context.Context, _, address string) (net.Conn, error) {
		dials++
		if address != "8.8.8.8:443" {
			t.Fatalf("unvalidated dial: %s", address)
		}
		a, b := net.Pipe()
		t.Cleanup(func() { a.Close(); b.Close() })
		return a, nil
	})
	conn, err := dialer(context.Background(), "tcp", "media.example.test:443")
	if err != nil {
		t.Fatal(err)
	}
	conn.Close()
	if conn, err = dialer(context.Background(), "tcp", "media.example.test:443"); !errors.Is(err, ErrAddress) || conn != nil || lookups != 2 || dials != 1 {
		t.Fatalf("rebinding not rejected: %v, lookups=%d, dials=%d", err, lookups, dials)
	}
}
