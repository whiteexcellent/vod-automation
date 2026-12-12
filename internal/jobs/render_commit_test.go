package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
)

func finalCommitFixture(t *testing.T, s *Store, key string) (Job, RenderCheckpoint, json.RawMessage) {
	t.Helper()
	ctx := context.Background()
	j := fullRenderClaim(t, s, key)
	cp := fullRenderStart(t, s, j, 1)
	cp = fullRenderAppend(t, s, j, cp, 0, 0, 2000)
	final := fullRenderFinalProof(t, j)
	cp, e := s.SaveRenderFinalProof(ctx, j, cp, final)
	if e != nil {
		t.Fatal(e)
	}
	a := Asset{ID: j.ID, Name: "immutable full render fixture.mp4", Bytes: final.Bytes, SHA256: final.SHA256}
	result, e := json.Marshal(map[string]any{"asset": a, "quality": final.Report})
	if e != nil {
		t.Fatal(e)
	}
	return j, cp, result
}

func TestRenderAtomicFinalCommit(t *testing.T) {
	ctx := context.Background()
	for _, mode := range []string{"success", "revision changed", "canceled", "wrong report", "rollback"} {
		t.Run(mode, func(t *testing.T) {
			s := testStore(t)
			j, cp, result := finalCommitFixture(t, s, "atomic-"+mode)
			switch mode {
			case "revision changed":
				var p struct {
					ID string `json:"project_id"`
				}
				if e := json.Unmarshal(j.Payload, &p); e != nil {
					t.Fatal(e)
				}
				project, e := s.Project(ctx, p.ID)
				if e != nil {
					t.Fatal(e)
				}
				if _, e = s.UpdateProject(ctx, p.ID, project.Name, project.Document, project.Revision); e != nil {
					t.Fatal(e)
				}
			case "canceled":
				if _, e := s.Cancel(ctx, j.ID); e != nil {
					t.Fatal(e)
				}
			case "wrong report":
				var f map[string]json.RawMessage
				if e := json.Unmarshal(result, &f); e != nil {
					t.Fatal(e)
				}
				f["quality"] = json.RawMessage(`{"tampered":true}`)
				result, _ = json.Marshal(f)
			case "rollback":
				if _, e := s.db.ExecContext(ctx, `CREATE TRIGGER render_test_fail BEFORE UPDATE OF state ON jobs WHEN NEW.state='succeeded' BEGIN SELECT RAISE(ABORT,'injected terminal commit failure'); END;`); e != nil {
					t.Fatal(e)
				}
			}
			// Early registration is no longer permitted for this job kind.
			if _, e := s.AddAssetForJob(ctx, j.ID, j.LeaseToken, Asset{ID: j.ID, Name: "early.mp4", Filename: j.ID + ".mp4", Bytes: cp.Final.Bytes, SHA256: cp.Final.SHA256}); !errors.Is(e, ErrConflict) && !errors.Is(e, ErrCancelRequested) {
				t.Fatalf("early asset: %v", e)
			}
			state, e := s.finish(ctx, j.ID, j.LeaseToken, Succeeded, result, "", false)
			if mode == "success" {
				if e != nil || state != Succeeded {
					t.Fatalf("commit %s %v", state, e)
				}
				a, e := s.Asset(ctx, j.ID)
				if e != nil || a.Bytes != cp.Final.Bytes || a.SHA256 != cp.Final.SHA256 || a.CreatedAt.IsZero() {
					t.Fatalf("asset %+v %v", a, e)
				}
				got, e := s.Get(ctx, j.ID)
				if e != nil || got.State != Succeeded || got.Progress != 100 {
					t.Fatalf("job %+v %v", got, e)
				}
				var r struct{ Asset Asset }
				if json.Unmarshal(got.Result, &r) != nil || !r.Asset.CreatedAt.Equal(a.CreatedAt) {
					t.Fatal("result did not normalize asset identity")
				}
				return
			}
			if mode == "rollback" {
				if e == nil {
					t.Fatal("injected DB failure accepted")
				}
			} else if e != nil || state != NeedsReview {
				t.Fatalf("unsafe commit %s %v", state, e)
			}
			if _, e = s.Asset(ctx, j.ID); !errors.Is(e, ErrNotFound) {
				t.Fatalf("premature asset after %s: %v", mode, e)
			}
			retained, e := s.GetRenderCheckpoint(ctx, j.ID)
			if e != nil || retained.Final == nil || retained.Final.SHA256 != cp.Final.SHA256 {
				t.Fatalf("lost final evidence %+v %v", retained, e)
			}
		})
	}
}
