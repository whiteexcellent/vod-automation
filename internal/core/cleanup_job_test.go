package core

import (
	"bytes"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/jobs"
)

func TestCleanupJobFencedAndRepeatable(t *testing.T) {
	for _, mode := range []string{"media_download", "media_hls_download"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			f, data, out := completedCleanupFixture(t, mode)
			f.finish(t, jobs.Succeeded, out.Result)
			a, err := f.store.Asset(ctx, f.job.ID)
			if err != nil {
				t.Fatal(err)
			}
			m := MediaJobs{Library: f.library}
			req := jobs.Request{Kind: CleanupKind, Key: "checkpoint-one"}
			for _, bad := range []string{`{"path":"unexpected"}`, `{"asset_id":"x","asset_id":"x"}`} {
				req.Payload = json.RawMessage(bad)
				if m.ValidateCleanup(ctx, req) == nil {
					t.Fatal("invalid target accepted")
				}
			}
			req.Payload, _ = json.Marshal(exportSourceProof{a.ID, a.SHA256, a.Bytes + 1})
			if m.ValidateCleanup(ctx, req) == nil {
				t.Fatal("stale size accepted")
			}
			req.Payload, _ = json.Marshal(exportSourceProof{a.ID, a.SHA256, a.Bytes})
			if err = m.ValidateCleanup(ctx, req); err != nil {
				t.Fatal(err)
			}
			const host = "127.0.0.1:8765"
			h := (&Server{Store: f.store, Library: f.library, Bus: jobs.NewBus(), InstanceID: "fixture", AllowedHosts: map[string]bool{host: true}, Capabilities: map[string]Capability{CleanupKind: {Available: true}}, ValidateJob: m.ValidateCleanup}).Handler()
			dataID, e := f.store.DataID(ctx)
			if e != nil {
				t.Fatal(e)
			}
			create := func(instance string, want int) jobs.Job {
				t.Helper()
				body, _ := json.Marshal(req)
				r := httptest.NewRequest("POST", "http://"+host+"/api/v1/jobs", bytes.NewReader(body))
				r.RemoteAddr = "127.0.0.1:7654"
				r.Header.Set("Content-Type", "application/json")
				r.Header.Set("Origin", "http://"+host)
				if instance != "" {
					r.Header.Set("X-VOD-Data-ID", dataID)
					r.Header.Set("X-VOD-Instance-ID", instance)
				}
				w := httptest.NewRecorder()
				h.ServeHTTP(w, r)
				var j jobs.Job
				if w.Code != want || (want < 300 && json.Unmarshal(w.Body.Bytes(), &j) != nil) {
					t.Fatalf("%d %s", w.Code, w.Body)
				}
				return j
			}
			create("", 409)
			create("old", 409)
			for i, key := range []string{"cancel", "cleanup", "recheck"} {
				req.Key = key
				task := create("fixture", 201)
				if task.ID == "" || create("fixture", 200).ID != task.ID {
					t.Fatal("lost retry identity")
				}
				j, e := f.store.Claim(ctx, time.Minute)
				if e != nil || task.ID != j.ID {
					t.Fatal(e)
				}
				if i == 0 {
					if _, err = f.store.Cancel(ctx, j.ID); err != nil {
						t.Fatal(err)
					}
					if m.Cleanup(ctx, j, nil).State == jobs.Succeeded {
						t.Fatal("canceled lease accepted")
					}
					cleanupSidecars(t, f, true)
					if e = f.store.Finish(ctx, j.ID, j.LeaseToken, jobs.Canceled, nil, ""); e != nil {
						t.Fatal(e)
					}
					continue
				}
				result := m.Cleanup(ctx, j, nil)
				var report struct {
					AssetID string `json:"asset_id"`
					Cleaned *bool  `json:"cleaned"`
				}
				if result.State != jobs.Succeeded || json.Unmarshal(result.Result, &report) != nil || report.AssetID != a.ID || report.Cleaned == nil || *report.Cleaned != (i == 1) {
					t.Fatalf("%+v %s", result, result.Result)
				}
				if e = f.store.Finish(ctx, j.ID, j.LeaseToken, result.State, result.Result, ""); e != nil {
					t.Fatal(e)
				}
				cleanupSidecars(t, f, false)
				if got, e := os.ReadFile(filepath.Join(f.library.Path, a.Filename)); e != nil || !bytes.Equal(got, data) {
					t.Fatal("source changed", e)
				}
			}
		})
	}
}
