package core

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/whiteexcellent/vod-automation/internal/assets"
	"github.com/whiteexcellent/vod-automation/internal/jobs"
)

func TestScopedVerificationChecksActualBytes(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	store, err := jobs.Open(ctx, filepath.Join(dir, "studio.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	data, err := store.DataID(ctx)
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(dir, "media")
	lib, err := assets.Open(root, store, 0, assets.MiB)
	if err != nil {
		t.Fatal(err)
	}
	defer lib.Close()
	a, err := lib.Import(ctx, "source.mp4", 4, strings.NewReader("test"))
	if err != nil {
		t.Fatal(err)
	}
	const host = "127.0.0.1:8765"
	m := MediaJobs{Library: lib}
	server := (&Server{Store: store, Library: lib, Bus: jobs.NewBus(), InstanceID: "fixture", AllowedHosts: map[string]bool{host: true}, Capabilities: map[string]Capability{VerifyMediaKind: {Available: true}}, ValidateJob: m.ValidateVerification}).Handler()
	payload, _ := json.Marshal(exportSourceProof{a.ID, a.SHA256, a.Bytes})
	body, _ := json.Marshal(jobs.Request{Kind: VerifyMediaKind, Key: "verify-this-once", Payload: payload})
	create := func(instance string, want int) jobs.Job {
		t.Helper()
		r := httptest.NewRequest(http.MethodPost, "http://"+host+"/api/v1/jobs", strings.NewReader(string(body)))
		r.Host = host
		r.RemoteAddr = "127.0.0.1:34567"
		r.Header.Set("Origin", "http://"+host)
		r.Header.Set("Content-Type", "application/json")
		if instance != "" {
			r.Header.Set("X-VOD-Instance-ID", instance)
			r.Header.Set("X-VOD-Data-ID", data)
		}
		w := httptest.NewRecorder()
		server.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("creation: got %d, want %d, %s", w.Code, want, w.Body)
		}
		var j jobs.Job
		if want < 300 && json.Unmarshal(w.Body.Bytes(), &j) != nil {
			t.Fatal("invalid job response")
		}
		return j
	}
	create("", 409)
	create("old", 409)
	j := create("fixture", 201)
	if j.ID == "" || create("fixture", 200).ID != j.ID {
		t.Fatal("lost idempotency")
	}
	out := m.VerifyMedia(ctx, j, nil)
	if out.State != jobs.Succeeded || string(out.Result) != string(payload) {
		t.Fatalf("verification %+v", out)
	}
	path := filepath.Join(root, a.Filename)
	if err = os.WriteFile(path, []byte("edit"), 0600); err != nil {
		t.Fatal(err)
	}
	if out = m.VerifyMedia(ctx, j, nil); out.State != jobs.Failed || len(out.Result) != 0 || strings.Contains(out.Message, dir) {
		t.Fatal("same-length modification accepted or path leaked")
	}
}
