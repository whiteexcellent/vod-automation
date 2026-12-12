package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/jobs"
)

func TestFullRenderFirstIntentRequiresOriginalClaimPayload(t *testing.T) {
	ctx := context.Background()
	for _, drift := range []bool{false, true} {
		name := "unchanged claim"
		if drift {
			name = "changed payload with same live lease"
		}
		t.Run(name, func(t *testing.T) {
			lib, store := proxyLibrary(t)
			created, _, err := store.Create(ctx, jobs.Request{Kind: FullRenderKind, Key: name, Payload: json.RawMessage(`{"name":"original"}`)})
			if err != nil {
				t.Fatal(err)
			}
			claimed, err := store.Claim(ctx, time.Minute)
			if err != nil || claimed.ID != created.ID || claimed.PayloadSHA256 == "" {
				t.Fatalf("claim: %+v %v", claimed, err)
			}
			identity := strings.Repeat("a", 64)
			w, err := openFullRenderWorkspace(lib, claimed.ID, identity, true)
			if err != nil {
				t.Fatal(err)
			}
			defer w.Close()
			checkpoint := jobs.RenderCheckpoint{Version: jobs.RenderCheckpointVersion, DataID: strings.Repeat("b", 32), JobID: claimed.ID,
				PlanSHA256: strings.Repeat("c", 64), PinsSHA256: identity, EndMS: 1000, SectionCount: 1}
			if drift {
				db, e := sql.Open("sqlite", filepath.ToSlash(filepath.Join(filepath.Dir(lib.Path), "jobs.sqlite")))
				if e != nil {
					t.Fatal(e)
				}
				defer db.Close()
				if _, e = db.ExecContext(ctx, "UPDATE jobs SET payload=? WHERE id=?", `{"name":"changed"}`, claimed.ID); e != nil {
					t.Fatal(e)
				}
				// Prove this is payload drift, not an expired or replaced lease.
				if e = store.CheckLease(ctx, claimed.ID, claimed.LeaseToken); e != nil {
					t.Fatal(e)
				}
			}
			err = w.writeFirstIntent(ctx, claimed, checkpoint)
			if drift {
				if !errors.Is(err, jobs.ErrConflict) {
					t.Fatalf("stale full-render claim authorized first effect: %v", err)
				}
				if _, e := w.root.Lstat(fullRenderFirstIntent); !errors.Is(e, os.ErrNotExist) {
					t.Fatalf("stale claim created first-section intent: %v", e)
				}
			} else {
				if err != nil {
					t.Fatalf("unchanged claim rejected: %v", err)
				}
				if _, e := w.root.Lstat(fullRenderFirstIntent); e != nil {
					t.Fatalf("valid claim did not create first-section intent: %v", e)
				}
			}
		})
	}
}
