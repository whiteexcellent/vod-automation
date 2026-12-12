package youtube

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/png"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/whiteexcellent/vod-automation/internal/transferbudget"
)

func TestAccountingThumbnailPartialCancelAndIndivisibleGrant(t *testing.T) {
	var encoded bytes.Buffer
	if err := png.Encode(&encoded, image.NewRGBA(image.Rect(0, 0, 2, 2))); err != nil {
		t.Fatal(err)
	}
	data := encoded.Bytes()
	for _, mode := range []string{"short-grant", "partial", "cancel", "partial-success", "settlement-error", "complete"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			meter := newUploadMeter(t, int64(len(data)))
			if mode == "short-grant" {
				meter.limit--
			}
			if mode == "settlement-error" {
				meter.failSettlement = true
			}
			calls := 0
			var prior io.ReadCloser
			transport := accountingRoundTripper(func(r *http.Request) (*http.Response, error) {
				calls++
				if r.Method != http.MethodPost || r.URL.Path != "/upload/youtube/v3/thumbnails/set" || r.ContentLength != int64(len(data)) {
					t.Fatalf("unexpected request %s %s", r.Method, r.URL)
				}
				prior = r.Body
				n := len(data)
				if mode == "partial" || mode == "cancel" || mode == "partial-success" {
					n = 7
				}
				got, err := io.ReadAll(io.LimitReader(r.Body, int64(n)))
				if err != nil || !bytes.Equal(got, data[:n]) {
					t.Fatalf("incorrect body %d %v", len(got), err)
				}
				if mode == "cancel" {
					cancel()
				}
				if mode == "partial" || mode == "cancel" {
					return nil, errors.New("synthetic transport interruption")
				}
				return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("{}"))}, nil
			})
			const root = "http://127.0.0.1:12345"
			c, err := NewClient(Config{BaseURL: root + "/youtube/v3", UploadBaseURL: root + "/upload/youtube/v3", HTTPClient: &http.Client{Transport: transport}, TokenSource: func(context.Context) (string, error) { return "token", nil }})
			if err != nil {
				t.Fatal(err)
			}
			err = c.SetThumbnailBytesAccounted(ctx, "video-test", data, meter.hooks(), 0)
			switch mode {
			case "short-grant":
				if !errors.Is(err, transferbudget.ErrDenied) || calls != 0 || meter.actual != 0 || len(meter.pending) != 0 {
					t.Fatalf("indivisible grant: %v calls=%d actual=%d pending=%v", err, calls, meter.actual, meter.pending)
				}
			case "partial", "cancel", "partial-success":
				if err == nil || calls != 1 || meter.actual != 7 || len(meter.pending) != 0 {
					t.Fatalf("partial accounting: %v calls=%d actual=%d pending=%v", err, calls, meter.actual, meter.pending)
				}
				if mode == "partial-success" && !errors.Is(err, ErrMutationUnconfirmed) {
					t.Fatal(err)
				}
			case "settlement-error":
				if !errors.Is(err, transferbudget.ErrUncertain) || calls != 1 || meter.actual != 0 || len(meter.pending) != 1 {
					t.Fatalf("ambiguous settlement: %v calls=%d actual=%d pending=%v", err, calls, meter.actual, meter.pending)
				}
			case "complete":
				if err != nil || calls != 1 || meter.actual != int64(len(data)) || len(meter.pending) != 0 {
					t.Fatalf("complete accounting: %v calls=%d actual=%d pending=%v", err, calls, meter.actual, meter.pending)
				}
			}
			if prior != nil {
				if n, e := prior.Read(make([]byte, 1)); n != 0 || e == nil {
					t.Fatalf("late read: %d %v", n, e)
				}
				prior.Close()
			}
		})
	}
}
