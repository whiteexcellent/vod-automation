package download

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/jobs"
	"github.com/whiteexcellent/vod-automation/internal/resource"
	"github.com/whiteexcellent/vod-automation/internal/transferbudget"
)

// Only this isolated fixture explicitly starts coverage. All source traffic
// is injected, no other payload producers exist, and no global quota is set.
func budgetDownloadStore(t *testing.T, kind string) (*jobs.Store, jobs.Job) {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, "jobs.sqlite")
	s, err := jobs.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if err = s.SetPaused(ctx, true); err != nil {
		t.Fatal(err)
	}
	if _, err = s.MigrateResourceBudgetV1WithBackup(ctx, path, filepath.Join(dir, "before.sqlite"), filepath.Join(dir, "marker.json")); err != nil {
		t.Fatal(err)
	}
	if err = s.StartResourceBudgetCoverage(ctx); err != nil {
		t.Fatal(err)
	}
	if err = s.SetPaused(ctx, false); err != nil {
		t.Fatal(err)
	}
	created, fresh, err := s.Create(ctx, jobs.Request{Kind: kind, Key: "durable-budget-fixture"})
	if err != nil || !fresh {
		t.Fatalf("create %v %v", fresh, err)
	}
	j, err := s.Claim(ctx, time.Minute)
	if err != nil || j.ID != created.ID {
		t.Fatalf("claim %+v %v", j, err)
	}
	return s, j
}

// Capture operation IDs only for test inspection. The actual Store commits
// reservations and settlements; prove each grant exists before body I/O.
func observedBudgetHooks(t *testing.T, s *jobs.Store, j jobs.Job) (*transferbudget.Hooks, *[]string) {
	t.Helper()
	h, err := s.NewResourceBudgetHooks(context.Background(), j, resource.Download, 0)
	if err != nil || h == nil {
		t.Fatalf("durable authority unavailable: %v", err)
	}
	var ids []string
	reserve, settle := h.Reserve, h.Settle
	h.Reserve = func(c context.Context, r transferbudget.Request) (transferbudget.Grant, error) {
		g, e := reserve(c, r)
		if e == nil && g.Allowed {
			row, readErr := s.GetResourceBudgetChunk(c, j.ID, r.OperationID)
			if readErr != nil || row.ActualBytes != nil || row.Attempt != j.Attempts || row.Direction != resource.Download || row.GrantedBytes != g.Bytes || row.RequestedBytes != r.Bytes {
				t.Fatalf("body grant not durably recorded: %+v %v", row, readErr)
			}
			ids = append(ids, r.OperationID)
		}
		return g, e
	}
	h.Settle = func(c context.Context, id string, n int64) error {
		e := settle(c, id, n)
		if e == nil {
			row, readErr := s.GetResourceBudgetChunk(c, j.ID, id)
			if readErr != nil || row.ActualBytes == nil || *row.ActualBytes != n {
				t.Fatalf("settled bytes not durable: %+v %v", row, readErr)
			}
		}
		return e
	}
	return h, &ids
}

func requireBudgetPayload(t *testing.T, s *jobs.Store, measured, unresolved int64) {
	t.Helper()
	// Monthly covers the current fixture even across a local day boundary.
	v, err := s.ResourceBudgetUsage(context.Background())
	if err != nil || v.Monthly.MeasuredDownloadBytes+v.Monthly.BoundaryDownloadBytes != measured || v.Monthly.ReservedDownloadBytes != unresolved || v.Monthly.ChargeBytes != measured+unresolved {
		t.Fatalf("payload accounting got %+v err=%v want measured=%d unresolved=%d", v, err, measured, unresolved)
	}
}

func TestDurableBudgetDirectPolicyDenialAndNewLeaseResume(t *testing.T) {
	ctx := context.Background()
	s, j := budgetDownloadStore(t, "media_download")
	data := fixture(9000)
	req := durableRequest(t, int64(len(data)), false)
	req.CheckpointID = j.ID
	hooks, ids := observedBudgetHooks(t, s, j)
	req.Accounting = hooks
	r := bytes.NewReader(data)
	consumed, calls := 0, 0
	_, err := download(ctx, req, roundTripFunc(func(rq *http.Request) (*http.Response, error) {
		calls++
		return directFixtureResponse(rq, data, checkpointTag, accountingReadFunc(func(p []byte) (int, error) {
			if consumed >= 2048 {
				t.Fatal("policy denial allowed another payload read")
			}
			n, e := r.Read(p[:min(len(p), 2048-consumed)])
			consumed += n
			if consumed == 2048 {
				settings := resource.Default()
				settings.Transfer.BlockMetered = true // metered evidence is unknown
				if e := s.SetResources(ctx, settings); e != nil {
					t.Fatal(e)
				}
			}
			return n, e
		})), nil
	}))
	if !errors.Is(err, transferbudget.ErrDenied) || calls != 1 || consumed != 2048 || len(*ids) != 2 {
		t.Fatalf("policy denial %v calls=%d read=%d grants=%d", err, calls, consumed, len(*ids))
	}
	if _, retry := RetryDelay(err); retry {
		t.Fatal("policy denial classified as a transport retry")
	}
	requireBudgetPayload(t, s, 2048, 0)
	proof, err := InspectCheckpoint(ctx, req, false)
	if err != nil || proof.State != CheckpointPartial || proof.CommittedBytes != 2048 {
		t.Fatalf("lost prefix %+v %v", proof, err)
	}
	old := j
	if err = s.Finish(ctx, j.ID, j.LeaseToken, jobs.NeedsReview, nil, "fixture policy denial"); err != nil {
		t.Fatal(err)
	}
	if j, err = s.Get(ctx, j.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = s.ResumeDownload(ctx, j, jobs.DownloadResumeCheckpoint); err != nil {
		t.Fatal(err)
	}
	if err = s.SetResources(ctx, resource.Default()); err != nil {
		t.Fatal(err)
	}
	j, err = s.Claim(ctx, time.Minute)
	if err != nil || j.ID != old.ID || j.Attempts != old.Attempts+1 || j.LeaseToken == old.LeaseToken || !j.DownloadResumeRequired {
		t.Fatalf("invalid new lease %+v %v", j, err)
	}
	if _, err = oldHookBegin(ctx, hooks); !errors.Is(err, transferbudget.ErrUncertain) {
		t.Fatalf("old lease reserved again: %v", err)
	}
	req.Accounting, _ = observedBudgetHooks(t, s, j)
	req.RequireCheckpoint = true
	if _, err = resumeDirect(t, req, data, 2048); err != nil {
		t.Fatal(err)
	}
	requirePublished(t, req, false, data)
	requireBudgetPayload(t, s, int64(len(data)), 0)
	// Receipt inspection and terminal replay consume no new payload.
	if _, err = download(ctx, req, roundTripFunc(func(*http.Request) (*http.Response, error) {
		t.Fatal("terminal replay made a request")
		return nil, nil
	})); !errors.Is(err, ErrDestination) {
		t.Fatal(err)
	}
	requireBudgetPayload(t, s, int64(len(data)), 0)
}

func oldHookBegin(ctx context.Context, h *transferbudget.Hooks) (*transferbudget.Reservation, error) {
	r, err := h.Begin(ctx, resource.Download, 1)
	if r != nil {
		r.Cancel()
	}
	return r, err
}

func TestDurableBudgetSettlementFailurePreservesUncertainty(t *testing.T) {
	for _, lostCommitReply := range []bool{false, true} {
		t.Run(fmt.Sprintf("lost_commit_reply=%t", lostCommitReply), func(t *testing.T) {
			ctx := context.Background()
			s, j := budgetDownloadStore(t, "media_download")
			data := fixture(9000)
			req := durableRequest(t, int64(len(data)), false)
			req.CheckpointID = j.ID
			h, ids := observedBudgetHooks(t, s, j)
			req.Accounting = h
			settle := h.Settle
			failed := false
			h.Settle = func(c context.Context, id string, n int64) error {
				if len(*ids) == 2 {
					if lostCommitReply {
						if err := settle(c, id, n); err != nil {
							t.Fatal(err)
						}
					}
					failed = true
					return errors.New("fixture settlement reply unavailable")
				}
				return settle(c, id, n)
			}
			// The already committed reservation survives a concurrent disk
			// reserve failure while trying to flush the safe prefix.
			req.CheckSpace = func(context.Context, int64) error {
				if failed {
					return ErrSpace
				}
				return nil
			}
			calls := 0
			_, err := download(ctx, req, roundTripFunc(func(r *http.Request) (*http.Response, error) {
				calls++
				return directFixtureResponse(r, data, checkpointTag, bytes.NewReader(data)), nil
			}))
			if !errors.Is(err, transferbudget.ErrUncertain) || !errors.Is(err, ErrCheckpoint) || !errors.Is(err, ErrSpace) || calls != 1 || len(*ids) != 2 {
				t.Fatalf("uncertainty lost after reserve failure: %v calls=%d ids=%v", err, calls, *ids)
			}
			if _, retry := RetryDelay(err); retry {
				t.Fatal("uncertain accounting classified as retry")
			}
			row, e := s.GetResourceBudgetChunk(ctx, j.ID, (*ids)[1])
			if e != nil || (row.ActualBytes != nil) != lostCommitReply {
				t.Fatalf("settlement evidence %+v %v", row, e)
			}
			if lostCommitReply {
				requireBudgetPayload(t, s, int64(len(data)), 0)
			} else {
				requireBudgetPayload(t, s, 512, int64(len(data)-512))
			}
			if _, e = os.Stat(req.Destination); !errors.Is(e, os.ErrNotExist) {
				t.Fatal("uncertain payload published", e)
			}
			proof, e := InspectCheckpoint(ctx, req, false)
			if e != nil || proof.State != CheckpointPartial || proof.CommittedBytes != 0 {
				t.Fatalf("failed checkpoint flush falsely advanced prefix %+v %v", proof, e)
			}
		})
	}
}

func TestDurableBudgetHLSQualityAndRevalidationPayload(t *testing.T) {
	ctx := context.Background()
	s, j := budgetDownloadStore(t, "media_hls_download")
	a, b := tsFixture(2, 0x31), tsFixture(400, 0x32)
	data := append(bytes.Clone(a), b...)
	req := durableRequest(t, int64(len(data)), true)
	req.CheckpointID, req.QualityHeight = j.ID, 720
	req.Accounting, _ = observedBudgetHooks(t, s, j)
	master := "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1000,RESOLUTION=1280x720,FRAME-RATE=60\nselected.m3u8\n"
	original := master
	var paths []string
	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		paths = append(paths, r.URL.Path)
		switch r.URL.Path {
		case "/v/master.m3u8":
			return playlistResponse(r, master), nil
		case "/v/selected.m3u8":
			return playlistResponse(r, mediaVOD), nil
		case "/v/a.ts":
			return tsResponse(r, a), nil
		case "/v/b.ts":
			return tsResponse(r, b), nil
		default:
			return nil, fmt.Errorf("unexpected local fixture path")
		}
	})
	req.CheckSpace = func(_ context.Context, n int64) error {
		if n >= 65000 {
			return ErrSpace
		}
		return nil
	}
	if _, err := downloadHLS(ctx, req, transport); !errors.Is(err, ErrSpace) {
		t.Fatal(err)
	}
	initialBytes := int64(len(master) + len(mediaVOD) + len(a) + bufferSize/tsPacketSize*tsPacketSize)
	requireBudgetPayload(t, s, initialBytes, 0)
	proof, err := InspectCheckpoint(ctx, req, true)
	if err != nil || proof.State != CheckpointPartial || proof.CommittedBytes != int64(len(a)) {
		t.Fatalf("retained complete segment %+v %v", proof, err)
	}
	req.RequireCheckpoint, req.CheckSpace = true, nil
	master = strings.Replace(original, "FRAME-RATE=60", "FRAME-RATE=30", 1)
	paths = nil
	if _, err = downloadHLS(ctx, req, transport); !errors.Is(err, ErrSourceChanged) || len(paths) != 2 {
		t.Fatalf("quality identity mismatch %v paths=%v", err, paths)
	}
	requireBudgetPayload(t, s, initialBytes+int64(len(master)+len(mediaVOD)), 0)
	if after, e := InspectCheckpoint(ctx, req, true); e != nil || after != proof {
		t.Fatalf("changed quality altered checkpoint %+v %v", after, e)
	}
	master = original
	paths = nil
	got, err := downloadHLS(ctx, req, transport)
	if err != nil || got.FPS != 60 || got.Height != 720 || got.Segments != 2 || strings.Join(paths, ",") != "/v/master.m3u8,/v/selected.m3u8,/v/a.ts,/v/b.ts" {
		t.Fatalf("resume result %+v %v paths=%v", got, err, paths)
	}
	requirePublished(t, req, true, data)
	requireBudgetPayload(t, s, initialBytes+int64(2*(len(master)+len(mediaVOD))+len(a)+len(b)), 0)
}
