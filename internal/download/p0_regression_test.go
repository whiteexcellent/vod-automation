package download

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
)

func TestRetryAfterDoesNotRetryEarly(t *testing.T) {
	serverDate := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		raw   string
		want  time.Duration
		retry bool
	}{
		{"31", 31 * time.Second, true},
		{"86400", 24 * time.Hour, true},
		{"99999999999999999999999999999", 0, false},
		{" 0000000000000000000000000031 ", 31 * time.Second, true},
		{serverDate.Add(time.Hour).Format(http.TimeFormat), time.Hour, true},
		{"malformed", 0, false},
	} {
		t.Run(tc.raw, func(t *testing.T) {
			req := testRequest(t, 1000)
			calls := 0
			_, err := download(context.Background(), req, roundTripFunc(func(r *http.Request) (*http.Response, error) {
				calls++
				res := response(r, http.StatusTooManyRequests, 0, bytes.NewReader(nil))
				res.Header.Add("Retry-After", "0")
				res.Header.Add("Retry-After", tc.raw)
				res.Header.Set("Date", serverDate.Format(http.TimeFormat))
				return res, nil
			}))
			if !errors.Is(err, ErrUnavailable) || calls != 1 {
				t.Fatalf("must stop without premature retry: calls=%d err=%v", calls, err)
			}
			if delay, ok := RetryDelay(err); delay != tc.want || ok != tc.retry {
				t.Fatalf("durable retry floor: got %v/%t want %v/%t", delay, ok, tc.want, tc.retry)
			}
			assertClean(t, req, false)
		})
	}
}

func TestTransientRequestRetryBound(t *testing.T) {
	for _, success := range []bool{false, true} {
		req := testRequest(t, 1000)
		calls := 0
		_, err := download(context.Background(), req, roundTripFunc(func(r *http.Request) (*http.Response, error) {
			calls++
			if success && calls == 3 {
				return response(r, 200, 100, bytes.NewReader(fixture(100))), nil
			}
			return response(r, http.StatusServiceUnavailable, 0, bytes.NewReader(nil)), nil
		}))
		if calls != 3 || (success && err != nil) || (!success && !errors.Is(err, ErrUnavailable)) {
			t.Fatalf("success=%t calls=%d err=%v", success, calls, err)
		}
		if delay, ok := RetryDelay(err); ok == success || (!success && delay < time.Second) {
			t.Fatalf("retry classification delay=%v ok=%t", delay, ok)
		}
		assertClean(t, req, success)
	}
}

func TestLastModifiedRangeResume(t *testing.T) {
	data := fixture(9000)
	modified := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name          string
		age           time.Duration
		changed, weak bool
		calls         int
	}{
		{"valid", time.Minute, false, false, 2},
		{"too recent", 59 * time.Second, false, false, 1},
		{"changed", time.Minute, true, false, 2},
		{"weak ETag cannot fall back", time.Minute, false, true, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := testRequest(t, int64(len(data)))
			calls := 0
			_, err := download(context.Background(), req, roundTripFunc(func(r *http.Request) (*http.Response, error) {
				calls++
				var res *http.Response
				stamp := modified
				if calls == 1 {
					res = response(r, 200, 9000, io.MultiReader(bytes.NewReader(data[:2048]), brokenReader{}))
					if tc.weak {
						res.Header.Set("ETag", `W/"weak"`)
					}
				} else {
					if r.Header.Get("Range") != "bytes=2048-" || r.Header.Get("If-Range") != modified.Format(http.TimeFormat) {
						t.Fatalf("wrong range validator: %v", r.Header)
					}
					res = response(r, 206, 6952, bytes.NewReader(data[2048:]))
					res.Header.Set("Content-Range", "bytes 2048-8999/9000")
					if tc.changed {
						stamp = stamp.Add(time.Second)
					}
				}
				res.Header.Set("Last-Modified", stamp.Format(http.TimeFormat))
				res.Header.Set("Date", stamp.Add(tc.age).Format(http.TimeFormat))
				return res, nil
			}))
			ok := tc.name == "valid"
			if calls != tc.calls || (ok && err != nil) || (!ok && !errors.Is(err, ErrInterrupted)) {
				t.Fatalf("calls=%d err=%v", calls, err)
			}
			if _, retry := RetryDelay(err); retry != (!ok && !tc.changed) {
				t.Fatalf("unexpected retry classification %t for %s", retry, tc.name)
			}
			if ok {
				got, err := os.ReadFile(req.Destination)
				if err != nil || !bytes.Equal(got, data) {
					t.Fatal("resume corrupted bytes", err)
				}
			}
			assertClean(t, req, ok)
		})
	}
}

func TestHLSQualityInspectionAndExactSelection(t *testing.T) {
	master := "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1000,RESOLUTION=1280x720,FRAME-RATE=60\nlow.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=2000,RESOLUTION=1920x1080,FRAME-RATE=30\nhi.m3u8\n"
	root := "https://media.example.test/v/master.m3u8"
	calls := 0
	qualities, err := inspectHLS(context.Background(), root, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.URL.String() != root {
			t.Fatal("inspection fetched media")
		}
		return playlistResponse(r, master), nil
	}))
	if err != nil || calls != 1 || len(qualities) != 2 || qualities[0] != (HLSQuality{Width: 1280, Height: 720, FPS: 60, Bandwidth: 1000}) || qualities[1].Height != 1080 {
		t.Fatalf("quality inspection: %+v calls=%d err=%v", qualities, calls, err)
	}
	for _, height := range []int{720, 480} {
		req := hlsRequest(t, 10000)
		req.QualityHeight = height
		calls := 0
		result, err := downloadHLS(context.Background(), req, roundTripFunc(func(r *http.Request) (*http.Response, error) {
			calls++
			switch r.URL.Path {
			case "/v/master.m3u8":
				return playlistResponse(r, master), nil
			case "/v/low.m3u8":
				return playlistResponse(r, mediaVOD), nil
			case "/v/a.ts", "/v/b.ts":
				return tsResponse(r, tsFixture(1, 0x42)), nil
			default:
				t.Fatalf("quality fallback: %s", r.URL.Path)
				return nil, nil
			}
		}))
		if height == 720 {
			if err != nil || calls != 4 || result.Height != 720 || result.FPS != 60 {
				t.Fatalf("bad explicit quality %+v calls=%d err=%v", result, calls, err)
			}
		} else if !errors.Is(err, ErrQualityUnavailable) || calls != 1 {
			t.Fatalf("unexpected fallback: calls=%d err=%v", calls, err)
		}
		assertClean(t, req, height == 720)
	}
	// Media-only playlists have no advertised resolution; a manual height must
	// not silently select one or fetch segments.
	req := hlsRequest(t, 10000)
	req.QualityHeight = 720
	_, err = downloadHLS(context.Background(), req, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if !strings.HasSuffix(r.URL.Path, ".m3u8") {
			t.Fatal("unexpected media fetch")
		}
		return playlistResponse(r, mediaVOD), nil
	}))
	if !errors.Is(err, ErrQualityUnavailable) {
		t.Fatal(err)
	}
	assertClean(t, req, false)
}

func TestHLSRejectDuplicateRedirectTarget(t *testing.T) {
	req := hlsRequest(t, 10000)
	_, err := downloadHLS(context.Background(), req, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/v/master.m3u8":
			return playlistResponse(r, mediaVOD), nil
		case "/v/a.ts", "/v/b.ts":
			res := response(r, 302, 0, bytes.NewReader(nil))
			res.Header.Set("Location", "/v/shared.ts")
			return res, nil
		case "/v/shared.ts":
			return tsResponse(r, tsFixture(1, 0x42)), nil
		default:
			t.Fatalf("unexpected request %s", r.URL.Path)
			return nil, nil
		}
	}))
	if !errors.Is(err, ErrUnsupportedHLS) {
		t.Fatal(err)
	}
	assertClean(t, req, false)
}

func TestRetryDelayFailsClosedOnIntegrityErrors(t *testing.T) {
	for _, err := range []error{ErrInterrupted, ErrUnavailable, ErrNetwork, ErrResponse, ErrTooLarge, ErrIO, ErrUnsupportedHLS, ErrQualityUnavailable, ErrDestination, context.Canceled, context.DeadlineExceeded} {
		if _, ok := RetryDelay(err); ok {
			t.Fatalf("bare error incorrectly permits retry: %v", err)
		}
	}
	req := hlsRequest(t, 10000)
	_, err := downloadHLS(context.Background(), req, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		res := playlistResponse(r, mediaVOD)
		res.Body = io.NopCloser(io.MultiReader(strings.NewReader(mediaVOD[:20]), brokenReader{}))
		return res, nil
	}))
	if delay, ok := RetryDelay(err); !errors.Is(err, ErrInterrupted) || !ok || delay != time.Second {
		t.Fatalf("incomplete playlist: %v/%v/%t", err, delay, ok)
	}
	assertClean(t, req, false)
}
