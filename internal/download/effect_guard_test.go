package download

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
)

func TestDownloadEffectGuardRedirect(t *testing.T) {
	req := testRequest(t, 4096)
	checks, requests := 0, 0
	req.BeforeRequest = func(context.Context) error {
		checks++
		if checks > 1 {
			return errors.New("association changed")
		}
		return nil
	}
	_, err := download(context.Background(), req, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		requests++
		resp := response(r, http.StatusFound, 0, strings.NewReader(""))
		resp.Header.Set("Location", "https://media.example.test/next.mp4")
		return resp, nil
	}))
	if !errors.Is(err, ErrEffectDenied) || checks != 2 || requests != 1 {
		t.Fatalf("redirect authorization err=%v checks=%d requests=%d", err, checks, requests)
	}
	if _, retry := RetryDelay(err); retry {
		t.Fatal("effect denial was automatically retryable")
	}
	assertClean(t, req, false)
}

func TestDownloadEffectGuardPublish(t *testing.T) {
	req := testRequest(t, 4096)
	data := fixture(2048)
	checks := 0
	req.BeforePublish = func(context.Context) error {
		checks++
		return errors.New("publication authorization changed")
	}
	_, err := download(context.Background(), req, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return response(r, http.StatusOK, int64(len(data)), bytes.NewReader(data)), nil
	}))
	if !errors.Is(err, ErrEffectDenied) || checks != 1 {
		t.Fatalf("publication authorization err=%v checks=%d", err, checks)
	}
	assertClean(t, req, false)
}
