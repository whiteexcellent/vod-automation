package core

import (
	"context"
	"encoding/json"
	"github.com/whiteexcellent/vod-automation/internal/jobs"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

func TestP0ChannelProfilesIsolationAndOptimisticRevision(t *testing.T) {
	ctx := context.Background()
	db := filepath.Join(t.TempDir(), "studio.sqlite")
	store, err := jobs.Open(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	a, err := store.CreateChannel(ctx, "kick", "first")
	if err != nil {
		t.Fatal(err)
	}
	b, err := store.CreateChannel(ctx, "kick", "second")
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{Store: store, Bus: jobs.NewBus(), AllowedHosts: map[string]bool{"127.0.0.1:8765": true}}
	h := s.Handler()
	request := func(method, id, body string, expected int) jobs.WorkflowProfile {
		t.Helper()
		r := httptest.NewRequest(method, "http://127.0.0.1:8765/api/v1/channels/"+id+"/profile", strings.NewReader(body))
		r.RemoteAddr = "127.0.0.1:12345"
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != expected {
			t.Fatalf("%d expected %d: %s", w.Code, expected, w.Body.String())
		}
		var p jobs.WorkflowProfile
		if expected == 200 {
			if err = json.Unmarshal(w.Body.Bytes(), &p); err != nil {
				t.Fatal(err)
			}
		}
		return p
	}
	if p := request("GET", a.ID, "", 200); p.Mode != "off" || p.Revision != 0 {
		t.Fatalf("default %+v", p)
	}
	for _, body := range []string{
		`{"mode":"archive","revision":0,"quality_height":-1}`,
		`{"mode":"archive","revision":0,"quality_height":16385}`,
		`{"mode":"archive","revision":0,"quality_height":720.5}`,
		`{"mode":"archive","revision":0,"quality_height":"720"}`,
		`{"mode":"off","revision":0,"quality_height":720}`,
	} {
		request("PUT", a.ID, body, 400)
	}
	if p := request("PUT", a.ID, `{"mode":"archive","revision":0,"quality_height":1080}`, 200); p.Mode != "archive" || p.Revision != 1 || p.QualityHeight != 1080 {
		t.Fatalf("saved %+v", p)
	}
	request("PUT", a.ID, `{"mode":"off","revision":0}`, 409)
	request("PUT", a.ID, `{"mode":"private_upload","revision":1}`, 400)
	if p := request("GET", b.ID, "", 200); p.Mode != "off" || p.Revision != 0 || p.QualityHeight != 0 {
		t.Fatalf("cross-channel %+v", p)
	}
	if err = store.Close(); err != nil {
		t.Fatal(err)
	}
	store2, err := jobs.Open(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	defer store2.Close()
	if p, e := store2.WorkflowProfile(ctx, "first"); e != nil || p.Revision != 1 || p.Mode != "archive" || p.QualityHeight != 1080 {
		t.Fatalf("restart %+v %v", p, e)
	}
}
