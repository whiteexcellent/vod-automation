package core

import (
	"bytes"
	"encoding/json"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/whiteexcellent/vod-automation/internal/jobs"
)

func TestQueueCancellationHTTP(t *testing.T) {
	ctx := t.Context()
	store, err := jobs.Open(ctx, filepath.Join(t.TempDir(), "test.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	data, err := store.DataID(ctx)
	if err != nil {
		t.Fatal(err)
	}
	const host = "127.0.0.1:8765"
	handler := (&Server{Store: store, Bus: jobs.NewBus(), InstanceID: "fixture", AllowedHosts: map[string]bool{host: true}}).Handler()
	var items []jobs.QueuedSelection
	for _, key := range []string{"first", "second"} {
		j, _, e := store.Create(ctx, jobs.Request{Kind: "media_probe", Key: key, Payload: json.RawMessage(`{"asset_id":"a"}`)})
		if e != nil {
			t.Fatal(e)
		}
		items = append(items, jobs.QueuedSelection{ID: j.ID, Kind: j.Kind, Attempts: j.Attempts, UpdatedAt: j.UpdatedAt})
	}
	send := func(instance string, want int) {
		t.Helper()
		b, _ := json.Marshal(map[string]any{"items": items})
		r := httptest.NewRequest("POST", "http://"+host+"/api/v1/jobs/cancel-queued", bytes.NewReader(b))
		r.RemoteAddr = "127.0.0.1:12345"
		r.Header.Set("Origin", "http://"+host)
		r.Header.Set("Content-Type", "application/json")
		if instance != "" {
			r.Header.Set("X-VOD-Instance-ID", instance)
			r.Header.Set("X-VOD-Data-ID", data)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("got %d want %d %s", w.Code, want, w.Body)
		}
		if want == 200 {
			var response struct {
				IDs []string `json:"ids"`
			}
			if json.Unmarshal(w.Body.Bytes(), &response) != nil || len(response.IDs) != 2 || response.IDs[0] != items[0].ID || response.IDs[1] != items[1].ID {
				t.Fatalf("receipt %s", w.Body)
			}
		}
	}
	send("", 409)
	send("old", 409)
	items[1].Kind = AudioWaveformKind
	send("fixture", 400)
	items[1].Kind = "media_probe"
	items[1].Attempts++
	send("fixture", 409)
	items[1].Attempts--
	send("fixture", 200)
	send("fixture", 409)
}
