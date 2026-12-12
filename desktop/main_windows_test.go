//go:build windows

package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestNativeStudioRequiresMatchingCore(t *testing.T) {
	id := strings.Repeat("a", 64)
	var mode atomic.Int32
	var calls atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path != "/api/v1/health" {
			t.Error("unexpected path")
		}
		switch mode.Load() {
		case 0:
			fmt.Fprintf(w, `{"status":"ok","mode":"pc","instance_id":%q}`, id)
		case 1:
			io.WriteString(w, `{"status":"ok","instance_id":"foreign"}`)
		case 2:
			w.WriteHeader(503)
		case 3:
			io.WriteString(w, strings.Repeat("x", 65537))
		case 4:
			fmt.Fprintf(w, `{"status":"ok","mode":"server","instance_id":%q}`, id)
		case 5:
			fmt.Fprintf(w, `{"status":"ok","mode":"hybrid","instance_id":%q}`, id)
		case 6:
			fmt.Fprintf(w, `{"status":"ok","instance_id":%q}`, id)
		case 7:
			w.WriteHeader(http.StatusUnauthorized)
			fmt.Fprintf(w, `{"status":"ok","mode":"pc","instance_id":%q}`, id)
		}
	}))
	defer s.Close()
	ctx := context.Background()
	if err := checkCoreAt(ctx, s.URL, id); err != nil {
		t.Fatal(err)
	}
	for _, m := range []int32{1, 2, 3, 4, 5, 6, 7} {
		mode.Store(m)
		if err := checkCoreAt(ctx, s.URL, id); err == nil {
			t.Errorf("accepted unhealthy or foreign core: %d", m)
		}
	}
	before := calls.Load()
	if err := checkCoreAt(ctx, s.URL, "wrong"); err == nil || calls.Load() != before {
		t.Fatal("invalid launcher identity used")
	}
}

func TestNativeStudioDoesNotFollowHealthRedirect(t *testing.T) {
	var calls atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls.Add(1) }))
	defer other.Close()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, other.URL, 307) }))
	defer s.Close()
	if err := checkCoreAt(context.Background(), s.URL, strings.Repeat("b", 64)); err == nil || calls.Load() != 0 {
		t.Fatal("health redirect accepted")
	}
}

func TestNativeWebViewProfilePathValidation(t *testing.T) {
	root := t.TempDir()
	if err := validateWebviewDataDir(filepath.Join(root, "new", "profile")); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(root, "not-directory")
	if err := os.WriteFile(file, []byte("retain"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"relative", filepath.Join(root, ".legacy-local", "profile"), file, filepath.Join(file, "profile")} {
		if err := validateWebviewDataDir(p); err == nil {
			t.Fatalf("accepted invalid path %q", p)
		}
	}
}
