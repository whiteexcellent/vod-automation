package core

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"

	"github.com/whiteexcellent/vod-automation/internal/jobs"
	"github.com/whiteexcellent/vod-automation/internal/media"
)

func TestProxyRegistrationOriginalClaim(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		mode string
		want error
	}{
		{"changed live payload", jobs.ErrConflict},
		{"missing digest", jobs.ErrConflict},
		{"mutated caller payload", jobs.ErrConflict},
		{"canceled", jobs.ErrCancelRequested},
		{"unchanged", nil},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			lib, store := proxyLibrary(t)
			source := proxyImport(t, lib, []byte("original video"))
			m := ProxyJobs{Library: lib}
			j := claimProxy(t, store, source.ID, tc.mode)
			body := []byte("verified derivative")
			filename := j.ID + ".mp4"
			if err := lib.Root.WriteFile(filename, body, 0600); err != nil {
				t.Fatal(err)
			}
			report := media.ProxyReport{OutputSHA256: coreFixtureDigest(body), Output: media.MediaInfo{SizeBytes: int64(len(body))}}
			switch tc.mode {
			case "changed live payload", "mutated caller payload":
				var p map[string]any
				if err := json.Unmarshal(j.Payload, &p); err != nil {
					t.Fatal(err)
				}
				p["height"] = 540
				raw, err := json.Marshal(p)
				if err != nil {
					t.Fatal(err)
				}
				if tc.mode == "mutated caller payload" {
					j.Payload = raw
				} else {
					db, err := sql.Open("sqlite", filepath.Join(filepath.Dir(lib.Path), "jobs.sqlite"))
					if err != nil {
						t.Fatal(err)
					}
					defer db.Close()
					if _, err = db.ExecContext(ctx, "UPDATE jobs SET payload=? WHERE id=?", string(raw), j.ID); err != nil {
						t.Fatal(err)
					}
					if err = store.CheckLease(ctx, j.ID, j.LeaseToken); err != nil {
						t.Fatal(err)
					}
				}
			case "missing digest":
				j.PayloadSHA256 = ""
			case "canceled":
				if _, err := store.Cancel(ctx, j.ID); err != nil {
					t.Fatal(err)
				}
			}
			a, err := m.register(ctx, j, report)
			if !errors.Is(err, tc.want) {
				t.Fatalf("registration error=%v want=%v", err, tc.want)
			}
			if tc.want == nil {
				if a.ID != j.ID || a.SHA256 != report.OutputSHA256 || a.Bytes != int64(len(body)) {
					t.Fatalf("registration=%+v", a)
				}
				if err = lib.VerifyIntegrity(ctx, a.ID); err != nil {
					t.Fatal(err)
				}
			} else if _, err := store.Asset(ctx, j.ID); !errors.Is(err, jobs.ErrNotFound) {
				t.Fatalf("blocked publication created row: %v", err)
			}
			if got, err := lib.Root.ReadFile(filename); err != nil || !bytes.Equal(got, body) {
				t.Fatalf("review artifact changed: %v", err)
			}
			if err = lib.VerifyIntegrity(ctx, source.ID); err != nil {
				t.Fatal(err)
			}
		})
	}
}
