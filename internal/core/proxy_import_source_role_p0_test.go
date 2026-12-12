package core

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/assets"
	"github.com/whiteexcellent/vod-automation/internal/jobs"
	"github.com/whiteexcellent/vod-automation/internal/media"
)

func TestP0ProxyAndImportSourceRoles(t *testing.T) {
	for _, tc := range []struct {
		name, producer, role string
		state                jobs.State
		proxyOK, importOK    bool
	}{
		{"imported-original", "", "source", "", true, true},
		{"downloaded-original", "media_download", "source", jobs.Succeeded, true, true},
		{"completed-render", "media_export", "render", jobs.Succeeded, true, false},
		{"proxy", "media_proxy", "proxy", jobs.Succeeded, false, false},
		{"preview", "multitrack_preview", "preview", jobs.Succeeded, false, false},
		{"unsettled-render", "media_export", "review", jobs.NeedsReview, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			lib, store := proxyLibrary(t)
			m := ProxyJobs{Library: lib}
			body := []byte("identical synthetic video bytes")
			var a jobs.Asset
			if tc.producer == "" {
				a = proxyImport(t, lib, body)
			} else {
				payload := json.RawMessage(`{}`)
				if tc.producer == "media_proxy" {
					// Even synthetic proxy producers must have an eligible source
					// when using the real registration and terminal transactions.
					original := proxyImport(t, lib, body)
					var err error
					payload, err = json.Marshal(proxyPayload{AssetID: original.ID, Height: 360, StartMS: 0, EndMS: 2000})
					if err != nil {
						t.Fatal(err)
					}
				}
				created, _, err := store.Create(ctx, jobs.Request{Kind: tc.producer, Key: "role-producer", Payload: payload})
				if err != nil {
					t.Fatal(err)
				}
				j, err := store.Claim(ctx, time.Minute)
				if err != nil || j.ID != created.ID {
					t.Fatalf("claim producer: %v", err)
				}
				if err = lib.Root.WriteFile(j.ID+".mp4", body, 0600); err != nil {
					t.Fatal(err)
				}
				a, err = store.AddAssetForJob(ctx, j.ID, j.LeaseToken, jobs.Asset{ID: j.ID, Name: "source.mp4", Filename: j.ID + ".mp4", Bytes: int64(len(body)), SHA256: coreFixtureDigest(body)})
				if err != nil {
					t.Fatal(err)
				}
				if err = store.Finish(ctx, j.ID, j.LeaseToken, tc.state, nil, "fixture"); err != nil {
					t.Fatal(err)
				}
			}
			role, err := store.CatalogAsset(ctx, a.ID)
			if err != nil || role.Role != tc.role {
				t.Fatalf("catalog role=%s expected=%s err=%v", role.Role, tc.role, err)
			}
			p := proxyPayload{AssetID: a.ID, Height: 360, StartMS: 1000, EndMS: 2500}
			raw, _ := json.Marshal(p)
			// Historical cache entries must not make an ineligible source valid.
			// Model an old cache made while the exact source was an eligible
			// render, then inject provenance-only drift in this temporary DB.
			// Do not bypass the production registration/terminal fences to
			// manufacture a new successful proxy from an ineligible source.
			if !tc.proxyOK {
				roleRecheckChangeProducer(t, lib, a, jobs.Succeeded, "media_export", "render")
			}
			producer, cached := proxyProducerFixture(t, m, a, p, "historical-cache", nil, jobs.Succeeded, false)
			if producer.State != jobs.Succeeded || cached.SourceAssetID != a.ID || cached.SourceSHA256 != a.SHA256 {
				t.Fatalf("historical cache fixture not committed: %+v", producer)
			}
			if !tc.proxyOK {
				roleRecheckChangeProducer(t, lib, a, tc.state, tc.producer, tc.role)
			}
			t.Run("proxy-validation", func(t *testing.T) {
				err := m.Validate(ctx, jobs.Request{Kind: "media_proxy", Payload: raw})
				if tc.proxyOK && err != nil || !tc.proxyOK && !errors.Is(err, jobs.ErrInvalid) {
					t.Fatalf("allowed=%t err=%v", tc.proxyOK, err)
				}
			})
			t.Run("proxy-cache-lookup", func(t *testing.T) {
				result, err := m.FindReusableProxy(ctx, a.ID, p.Height, p.StartMS, p.EndMS)
				if !tc.proxyOK {
					if !errors.Is(err, jobs.ErrInvalid) || result != nil {
						t.Fatalf("ineligible cache: %s %v", result, err)
					}
					return
				}
				if err != nil || result == nil {
					t.Fatalf("eligible cache: %s %v", result, err)
				}
				hit := readProxyResult(t, result)
				if !hit.Reused || hit.Asset.ID != producer.ID || hit.Asset.SHA256 != cached.Asset.SHA256 {
					t.Fatalf("wrong cache hit: %+v", hit)
				}
			})
			t.Run("proxy-range-planning", func(t *testing.T) {
				probed := false
				plan, err := m.planProxyRanges(ctx, ProxyRangeRequest{AssetID: a.ID, Height: 360, StartMS: 0, EndMS: 8000}, func(_ context.Context, _ string) (media.MediaInfo, error) {
					probed = true
					return rangeFixtureInfo(a, 8), nil
				})
				if !tc.proxyOK {
					if !errors.Is(err, jobs.ErrInvalid) || probed || plan.SourceVerified || len(plan.Segments) != 0 {
						t.Fatalf("ineligible plan: %+v probe=%t %v", plan, probed, err)
					}
					return
				}
				if err != nil || !probed || !plan.SourceVerified || plan.SourceSHA256 != a.SHA256 {
					t.Fatalf("eligible plan: %+v probe=%t %v", plan, probed, err)
				}
			})
			t.Run("proxy-runtime", func(t *testing.T) {
				j := claimRangeProxy(t, store, p, "role-runtime")
				// Nil encoder + full quota/reserve: a valid cache can still be used;
				// an invalid input must fail even before recording a stage.
				m.QuotaBytes = cached.Asset.Bytes
				free, err := lib.FreeBytes()
				if err != nil || free > 1<<62 {
					t.Fatal(err)
				}
				lib.Reserve = int64(free) + assets.MiB
				progressed := false
				out := m.Render(ctx, j, func(n int) error { progressed = true; return store.Progress(ctx, j.ID, j.LeaseToken, n) })
				if tc.proxyOK {
					if out.State != jobs.Succeeded || !progressed || readProxyResult(t, out.Result).Asset.ID != producer.ID {
						t.Fatalf("eligible runtime: %+v", out)
					}
				} else {
					if out.State != jobs.Failed || progressed || len(out.Result) != 0 {
						t.Fatalf("ineligible runtime: %+v progress=%t", out, progressed)
					}
					if _, _, err = store.ProxyStage(ctx, j.ID); !errors.Is(err, jobs.ErrNotFound) {
						t.Fatalf("unexpected stage: %v", err)
					}
				}
				if _, err = lib.Root.Lstat(j.ID + ".mp4"); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("unexpected new output: %v", err)
				}
				if err = store.Finish(ctx, j.ID, j.LeaseToken, out.State, out.Result, out.Message); err != nil {
					t.Fatal(err)
				}
				lib.Reserve = 0
			})
			t.Run("legacy-proxy-resume", func(t *testing.T) {
				j := claimRangeProxy(t, store, p, "legacy-wait")
				if err := store.Finish(ctx, j.ID, j.LeaseToken, jobs.WaitingSpace, nil, "legacy wait"); err != nil {
					t.Fatal(err)
				}
				snapshot, err := store.Get(ctx, j.ID)
				if err != nil {
					t.Fatal(err)
				}
				resumed, err := m.Resume(ctx, snapshot)
				if tc.proxyOK {
					if err != nil || resumed.ID != j.ID || resumed.State != jobs.Queued {
						t.Fatalf("eligible resume %+v %v", resumed, err)
					}
				} else {
					if !errors.Is(err, jobs.ErrConflict) {
						t.Fatalf("ineligible resume %+v %v", resumed, err)
					}
					current, e := store.Get(ctx, j.ID)
					if e != nil || current.State != jobs.WaitingSpace || current.Attempts != j.Attempts {
						t.Fatalf("legacy wait changed %+v %v", current, e)
					}
				}
			})
			t.Run("import-runtime", func(t *testing.T) {
				payload, _ := json.Marshal(probePayload{AssetID: a.ID})
				progressed, probed := false, false
				out := verifyLocalVideo(ctx, lib, jobs.Job{Kind: "media_verify_import", Payload: payload}, func(int) error { progressed = true; return nil }, func(context.Context, string) (media.MediaInfo, error) {
					probed = true
					return rangeFixtureInfo(a, 8), nil
				})
				if tc.importOK {
					if out.State != jobs.Succeeded || !progressed || !probed {
						t.Fatalf("original verification %+v", out)
					}
					var result struct {
						Asset       jobs.Asset
						LocalImport bool `json:"local_import"`
					}
					if err := json.Unmarshal(out.Result, &result); err != nil || !result.LocalImport || result.Asset.ID != a.ID || result.Asset.SHA256 != a.SHA256 {
						t.Fatalf("wrong source evidence %+v %v", result, err)
					}
				} else if out.State != jobs.Failed || progressed || probed || len(out.Result) != 0 {
					t.Fatalf("ineligible source verified %+v progress=%t probe=%t", out, progressed, probed)
				}
			})
			if err := lib.VerifyIntegrity(ctx, a.ID); err != nil {
				t.Fatalf("input bytes changed: %v", err)
			}
			if err := lib.VerifyIntegrity(ctx, cached.Asset.ID); err != nil {
				t.Fatalf("historical cache changed: %v", err)
			}
		})
	}
}
