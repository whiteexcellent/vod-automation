package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestTrayAlertsOwnedCoreTransitionsAndDiskEpisodes(t *testing.T) {
	c := newController(testConfig(t), nil, nil)
	c.core = testChild(nil)
	c.instance = "owned"
	c.stopWait = time.Second
	t.Cleanup(func() { _ = c.stop() })
	var stage atomic.Int32
	var healthReads atomic.Int32
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Method != http.MethodGet || r.Header.Get("X-VOD-Instance-ID") != "" {
			t.Error("unexpected effect or identity disclosure")
			w.WriteHeader(500)
			return
		}
		n := stage.Load()
		switch r.URL.Path {
		case "/api/v1/health":
			read := healthReads.Add(1)
			id := "owned"
			if n == 5 && read%2 == 0 {
				id = "replacement"
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"status": "ok", "version": "test", "mode": "pc", "instance_id": id, "paused": false})
		case "/api/v1/jobs":
			if r.URL.Query().Get("limit") != "50" {
				t.Error("unbounded job request")
			}
			if n == 3 {
				w.WriteHeader(503)
				return
			}
			items := []trayAlertJob{{"historical", "succeeded"}, {"one", "running"}, {"two", "queued"}, {"three", "waiting_space"}}
			if n >= 1 {
				items = []trayAlertJob{{"historical", "succeeded"}, {"one", "succeeded"}, {"two", "failed"}, {"three", "needs_review"}, {"new", "canceled"}, {"four", "running"}}
			}
			if n >= 4 {
				items[len(items)-1].State = "canceled"
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"items": items, "next_cursor": "older"})
		case "/api/v1/storage":
			if n == 2 {
				w.WriteHeader(503)
				return
			}
			free := uint64(100)
			if n == 1 || n == 3 || n == 5 || n == 6 {
				free = 10
			}
			_ = json.NewEncoder(w).Encode(map[string]uint64{"free_bytes": free, "reserve_bytes": 10})
		default:
			t.Errorf("unexpected local request: %s", r.URL.Path)
			w.WriteHeader(500)
		}
	}))
	defer server.Close()
	c.baseURL = server.URL
	var alerts trayAlertState
	poll := func(n int32) trayAlert {
		stage.Store(n)
		healthReads.Store(0)
		return c.pollTrayAlerts(&alerts)
	}
	if got := poll(0); got.text != "" {
		t.Fatalf("historical jobs notified: %q", got.text)
	}
	got := poll(1)
	if !got.warning || !strings.Contains(got.text, "1 succeeded, 1 failed, 1 need review, 0 canceled") || !strings.Contains(got.text, "at or below") {
		t.Fatalf("missing observed transitions or disk crossing: %+v", got)
	}
	for _, n := range []int32{1, 2, 3, 4, 5} {
		if got := poll(n); got.text != "" {
			t.Fatalf("duplicate, missing-observation or unowned event at stage %d: %q", n, got.text)
		}
	}
	if got := poll(6); !got.warning || !strings.Contains(got.text, "at or below") || strings.Contains(got.text, "Observed recent jobs") {
		t.Fatalf("expected new low-space episode only: %+v", got)
	}
	if err := c.stop(); err != nil {
		t.Fatal(err)
	}
	before := requests.Load()
	if got := poll(6); got.text != "" || requests.Load() != before {
		t.Fatal("poll contacted Core after owned child stopped")
	}
}

func TestTrayAlertsResetBaselineForNewInstanceAndMalformedPage(t *testing.T) {
	var state trayAlertState
	low, reserve := uint64(0), uint64(10)
	state.bind("first")
	if got := state.observe([]trayAlertJob{{"a", "running"}}, &low, &reserve); !got.warning {
		t.Fatal("initial low reserve was not reported")
	}
	state.bind("second")
	if got := state.observe([]trayAlertJob{{"a", "succeeded"}}, nil, nil); got.text != "" {
		t.Fatal("prior instance's job transition was reported")
	}
	state.observe([]trayAlertJob{{"b", "running"}}, nil, nil)
	if got := state.observe([]trayAlertJob{{"b", "succeeded"}, {"b", "running"}}, nil, nil); got.text != "" {
		t.Fatal("malformed duplicate page produced an alert")
	}
	if got := state.observe([]trayAlertJob{{"b", "succeeded"}}, nil, nil); got.text != "" {
		t.Fatal("invalid observation did not invalidate the job baseline")
	}
	state.observe([]trayAlertJob{{"c", "running"}}, nil, nil)
	state.observe([]trayAlertJob{}, nil, nil)
	if got := state.observe([]trayAlertJob{{"c", "succeeded"}}, nil, nil); got.text != "" {
		t.Fatal("disappeared job was treated as continuously observed")
	}
	state.observe([]trayAlertJob{{"d", "running"}}, nil, nil)
	if got := state.observe([]trayAlertJob{{"d", "succeeded"}}, nil, nil); got.warning || !strings.Contains(got.text, "1 succeeded") {
		t.Fatalf("successful observed job missing: %+v", got)
	}
}
