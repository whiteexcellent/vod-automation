package assets

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/jobs"
)

func TestLibraryPublicationOriginalClaim(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		kind string
		mode string
		want error
	}{
		{"media_download", "changed after hash", jobs.ErrConflict},
		{"media_hls_download", "changed after hash", jobs.ErrConflict},
		{"media_download", "missing digest", jobs.ErrConflict},
		{"media_download", "unchanged", nil},
		{"media_download", "canceled after hash", jobs.ErrCancelRequested},
		{"composition_export", "changed before hash", jobs.ErrConflict},
		{"multitrack_export", "missing digest", jobs.ErrConflict},
		{"media_export", "unchanged", nil},
		{"chat_overlay", "canceled before hash", jobs.ErrCancelRequested},
	} {
		t.Run(tc.kind+"/"+tc.mode, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "jobs.sqlite")
			s, err := jobs.Open(ctx, path)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			l, err := Open(filepath.Join(dir, "media"), s, 0, 1<<20)
			if err != nil {
				t.Fatal(err)
			}
			defer l.Close()
			// Independent connection simulates an actual persisted payload change
			// without changing the worker's live token or cancel flag.
			db, err := sql.Open("sqlite", path)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			created, _, err := s.Create(ctx, jobs.Request{Kind: tc.kind, Key: "publication", Payload: json.RawMessage(`{"name":"original.mp4"}`)})
			if err != nil {
				t.Fatal(err)
			}
			j, err := s.Claim(ctx, time.Minute)
			if err != nil || j.ID != created.ID || j.PayloadSHA256 == "" {
				t.Fatalf("claim: %v", err)
			}
			body := []byte("verified synthetic artifact")
			filename := filepath.Join(l.Path, j.ID+".mp4")
			if err = os.WriteFile(filename, body, 0600); err != nil {
				t.Fatal(err)
			}
			sum := sha256.Sum256(body)
			digest := hex.EncodeToString(sum[:])
			change := func(c context.Context) error {
				if _, e := db.ExecContext(c, "UPDATE jobs SET payload=? WHERE id=?", `{"name":"changed.mp4"}`, j.ID); e != nil {
					return e
				}
				return s.CheckLease(c, j.ID, j.LeaseToken)
			}
			var checks []func(context.Context) error
			called := false
			switch tc.mode {
			case "changed after hash":
				checks = append(checks, func(c context.Context) error { called = true; return change(c) })
			case "canceled after hash":
				checks = append(checks, func(c context.Context) error { called = true; _, e := s.Cancel(c, j.ID); return e })
			case "changed before hash":
				if err = change(ctx); err != nil {
					t.Fatal(err)
				}
			case "canceled before hash":
				if _, err = s.Cancel(ctx, j.ID); err != nil {
					t.Fatal(err)
				}
			case "missing digest":
				j.PayloadSHA256 = ""
			}
			var a jobs.Asset
			if tc.kind == "media_download" || tc.kind == "media_hls_download" {
				a, err = l.RegisterGeneratedForJob(ctx, j, "original.mp4", ".mp4", digest, checks...)
			} else {
				a, err = l.RegisterRenderedForJob(ctx, j, "original.mp4", digest)
			}
			if len(checks) != 0 && !called {
				t.Fatal("fault injection did not run after verification")
			}
			if !errors.Is(err, tc.want) {
				t.Fatalf("publication error=%v want=%v", err, tc.want)
			}
			if tc.want == nil {
				if a.ID != j.ID || a.SHA256 != digest || a.Bytes != int64(len(body)) {
					t.Fatalf("publication=%+v", a)
				}
				if err := l.VerifyIntegrity(ctx, a.ID); err != nil {
					t.Fatal(err)
				}
			} else if _, err := s.Asset(ctx, j.ID); !errors.Is(err, jobs.ErrNotFound) {
				t.Fatalf("blocked publication created row: %v", err)
			}
			got, err := os.ReadFile(filename)
			if err != nil || !bytes.Equal(got, body) {
				t.Fatalf("review artifact changed: %v", err)
			}
		})
	}
}
