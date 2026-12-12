package youtube

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestRetryAfterRejectsInvalidOrUnrepresentableValues(t *testing.T) {
	for _, value := range []string{
		"-1",
		"+1",
		"one second",
		"999999999999999999999999999999999999999999999999999999",
		"121",
	} {
		t.Run(value, func(t *testing.T) {
			if _, err := retryDelay(value, 0); !errors.Is(err, ErrRetryExhausted) {
				t.Fatalf("unsafe Retry-After %q accepted: %v", value, err)
			}
		})
	}
}

func TestRetryAfterUsesLongestDuplicateAndServerClock(t *testing.T) {
	serverDate := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	date := serverDate.Add(90 * time.Second).Format(http.TimeFormat)
	delay, err := retryDelayHeaders([]string{"0", "45", date}, serverDate.Format(http.TimeFormat), 0)
	if err != nil || delay != 90*time.Second {
		t.Fatalf("provider delay=%v err=%v; want 90s", delay, err)
	}
	// The absolute date is in the past relative to this test machine. Using the
	// provider's Date header must still preserve the full server-relative wait.
	if time.Until(serverDate.Add(90*time.Second)) >= 0 {
		t.Fatal("test date unexpectedly lies in the future")
	}
	if _, err = retryDelayHeaders([]string{date}, "", 0); !errors.Is(err, ErrRetryExhausted) {
		t.Fatalf("HTTP-date without a trusted server clock accepted: %v", err)
	}
}

func TestRetryAfterWithoutProviderHeaderUsesBoundedBackoff(t *testing.T) {
	for attempt, want := range []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second} {
		got, err := retryDelayHeaders(nil, "", attempt)
		if err != nil || got != want {
			t.Fatalf("attempt %d: got %v err=%v want %v", attempt, got, err, want)
		}
	}
}

func TestUploadDoesNotRetryBeforeUnrepresentableRetryAfter(t *testing.T) {
	path, _ := fixture(t, 37)
	store := &memoryStore{data: map[string]Checkpoint{}}
	posts, puts, probes := 0, 0, 0
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			posts++
			w.Header().Set("Location", server.URL+"/upload/youtube/v3/videos?upload_id=synthetic")
			w.WriteHeader(http.StatusOK)
			return
		}
		if strings.HasPrefix(r.Header.Get("Content-Range"), "bytes */") {
			probes++
			ack(w, 0)
			return
		}
		puts++
		w.Header().Add("Retry-After", "0")
		w.Header().Add("Retry-After", "999999999999999999999999999999999999")
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()
	req := UploadRequest{Key: "job", Path: path, Metadata: Metadata{Title: "Synthetic"}}
	_, err := testClient(t, server, 2).Upload(context.Background(), req, store)
	if !errors.Is(err, ErrRetryExhausted) || posts != 1 || puts != 1 || probes != 0 || len(store.data) != 1 {
		t.Fatalf("unrepresentable Retry-After was retried: posts=%d puts=%d probes=%d checkpoints=%d err=%v", posts, puts, probes, len(store.data), err)
	}
	if cp := store.data["job"]; !cp.RetryAfterUnverified || cp.SessionURL == "" {
		t.Fatal("unknown provider deadline was not preserved")
	}
	if _, err = testClient(t, server, 2).Upload(context.Background(), req, store); !errors.Is(err, ErrRetryExhausted) || posts != 1 || puts != 1 || probes != 0 {
		t.Fatalf("new client cleared unknown provider deadline: %v", err)
	}
}
