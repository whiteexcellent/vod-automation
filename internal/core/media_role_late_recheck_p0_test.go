package core

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/assets"
	"github.com/whiteexcellent/vod-automation/internal/composition"
	"github.com/whiteexcellent/vod-automation/internal/jobs"
	"github.com/whiteexcellent/vod-automation/internal/media"
)

func roleRecheckRenderFixture(t *testing.T, lib *assets.Library, store *jobs.Store) jobs.Asset {
	t.Helper()
	ctx := context.Background()
	created, _, err := store.Create(ctx, jobs.Request{Kind: "media_export", Key: "render-source", Payload: json.RawMessage(`{}`)})
	if err != nil {
		t.Fatal(err)
	}
	j, err := store.Claim(ctx, time.Minute)
	if err != nil || j.ID != created.ID {
		t.Fatalf("claim: %v", err)
	}
	body := []byte("synthetic completed render")
	if err = lib.Root.WriteFile(j.ID+".mp4", body, 0600); err != nil {
		t.Fatal(err)
	}
	a, err := store.AddAssetForJob(ctx, j.ID, j.LeaseToken, jobs.Asset{ID: j.ID, Name: "render.mp4", Filename: j.ID + ".mp4", Bytes: int64(len(body)), SHA256: coreFixtureDigest(body)})
	if err != nil {
		t.Fatal(err)
	}
	if err = store.Finish(ctx, j.ID, j.LeaseToken, jobs.Succeeded, nil, ""); err != nil {
		t.Fatal(err)
	}
	return a
}

// Test-only fault injection: change producer provenance while leaving the
// catalog identity and every file byte untouched. A separate SQLite handle
// models an out-of-band state transition at a precisely controlled boundary.
func roleRecheckChangeProducer(t *testing.T, lib *assets.Library, a jobs.Asset, state jobs.State, kind string, expectedRole string) {
	t.Helper()
	ctx := context.Background()
	db, err := sql.Open("sqlite", filepath.ToSlash(filepath.Join(filepath.Dir(lib.Path), "jobs.sqlite")))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	result, err := db.ExecContext(ctx, "UPDATE jobs SET state=?,kind=? WHERE id=?", state, kind, a.ID)
	if err != nil {
		t.Fatal(err)
	}
	if n, e := result.RowsAffected(); e != nil || n != 1 {
		t.Fatalf("fault update: %d %v", n, e)
	}
	current, err := lib.Store.CatalogAsset(ctx, a.ID)
	if err != nil || current.Role != expectedRole || !sameCommittedAsset(a, current.Asset) {
		t.Fatalf("fault must change role only: %+v %v", current, err)
	}
	if err = lib.VerifyIntegrity(ctx, a.ID); err != nil {
		t.Fatal(err)
	}
}

func TestP0LateMediaRoleRechecks(t *testing.T) {
	ctx := context.Background()
	t.Run("full-render-source-proof", func(t *testing.T) {
		lib, store := proxyLibrary(t)
		original := proxyImport(t, lib, []byte("original source"))
		render := roleRecheckRenderFixture(t, lib, store)
		m := MultitrackJobs{Library: lib}
		plan := fullRenderPlan{Catalog: map[string]jobs.Asset{original.ID: original, render.ID: render}}
		proof, err := m.verifyFullSources(ctx, plan)
		if err != nil || len(proof) != 2 {
			t.Fatalf("eligible proof %v %v", len(proof), err)
		}
		if err = m.checkFullSources(ctx, proof); err != nil {
			t.Fatal(err)
		}
		for _, fault := range []struct {
			state      jobs.State
			kind, role string
		}{
			{jobs.NeedsReview, "media_export", "review"},
			{jobs.Succeeded, "media_proxy", "proxy"},
			{jobs.Succeeded, "multitrack_preview", "preview"},
		} {
			t.Run(fault.role, func(t *testing.T) {
				roleRecheckChangeProducer(t, lib, render, fault.state, fault.kind, fault.role)
				if err = m.checkFullSources(ctx, proof); !errors.Is(err, jobs.ErrConflict) {
					t.Fatalf("stale publication proof accepted: %v", err)
				}
				if got, e := m.verifyFullSources(ctx, plan); !errors.Is(e, jobs.ErrConflict) || got != nil {
					t.Fatalf("ineligible hash proof accepted: %+v %v", got, e)
				}
				if e := m.checkFullSources(ctx, fullSourceProof{original.ID: proof[original.ID]}); e != nil {
					t.Fatalf("unrelated source invalidated: %v", e)
				}
			})
		}
		roleRecheckChangeProducer(t, lib, render, jobs.Succeeded, "media_export", "render")
		if err = m.checkFullSources(ctx, proof); err != nil {
			t.Fatalf("exact restored proof rejected: %v", err)
		}
	})
	t.Run("proxy-range-probe-boundary", func(t *testing.T) {
		lib, store := proxyLibrary(t)
		source := roleRecheckRenderFixture(t, lib, store)
		m := ProxyJobs{Library: lib}
		req := ProxyRangeRequest{AssetID: source.ID, Height: 360, StartMS: 0, EndMS: 8000}
		p, err := m.planProxyRanges(ctx, req, rangeFixtureProbe(source, 8))
		if err != nil || !p.SourceVerified || len(p.Segments) != 1 || p.Segments[0].State != "missing" {
			t.Fatalf("valid range %+v %v", p, err)
		}
		p, err = m.planProxyRanges(ctx, req, func(_ context.Context, _ string) (media.MediaInfo, error) {
			roleRecheckChangeProducer(t, lib, source, jobs.NeedsReview, "media_export", "review")
			return rangeFixtureInfo(source, 8), nil
		})
		if !errors.Is(err, jobs.ErrInvalid) || p.SourceVerified || len(p.Segments) != 0 {
			t.Fatalf("stale range authorization %+v %v", p, err)
		}
	})
	t.Run("cache-confirmation-boundary", func(t *testing.T) {
		lib, store := proxyLibrary(t)
		source := roleRecheckRenderFixture(t, lib, store)
		m := ProxyJobs{Library: lib}
		p := proxyPayload{AssetID: source.ID, Height: 360, StartMS: 1000, EndMS: 2500}
		_, cached := proxyProducerFixture(t, m, source, p, "eligible-cache", nil, jobs.Succeeded, false)
		catalog, err := m.scanProxyCatalog(ctx)
		if err != nil {
			t.Fatal(err)
		}
		hit, err := m.findProxy(ctx, catalog, p, source)
		if err != nil || hit == nil || hit.result.Asset.ID != cached.Asset.ID {
			t.Fatalf("missing hit: %+v %v", hit, err)
		}
		if err = m.confirmProxyReuse(ctx, *hit, source); err != nil {
			t.Fatal(err)
		}
		roleRecheckChangeProducer(t, lib, source, jobs.NeedsReview, "media_export", "review")
		if err = m.confirmProxyReuse(ctx, *hit, source); !errors.Is(err, jobs.ErrInvalid) {
			t.Fatalf("stale cache source accepted: %v", err)
		}
		// The derivative itself remains a legitimate proxy output; its raw
		// digest check must never be replaced by the source-role allowlist.
		if err = m.verifyExactProxyAsset(ctx, hit.result.Asset); err != nil {
			t.Fatalf("cache output proof broken: %v", err)
		}
		roleRecheckChangeProducer(t, lib, source, jobs.Succeeded, "media_export", "render")
		roleRecheckChangeProducer(t, lib, hit.result.Asset, jobs.Succeeded, "media_export", "render")
		if err = m.confirmProxyReuse(ctx, *hit, source); !errors.Is(err, jobs.ErrConflict) {
			t.Fatalf("stale cache producer kind accepted: %v", err)
		}
	})
	t.Run("import-admission-probe-preserved", func(t *testing.T) {
		lib, store := proxyLibrary(t)
		m := MediaJobs{Library: lib}
		original := proxyImport(t, lib, []byte("original"))
		render := roleRecheckRenderFixture(t, lib, store)
		_, proxy := proxyProducerFixture(t, ProxyJobs{Library: lib}, original, proxyPayload{AssetID: original.ID, Height: 360, EndMS: 2000}, "valid-proxy", nil, jobs.Succeeded, false)
		for _, a := range []jobs.Asset{original, render, proxy.Asset} {
			raw, _ := json.Marshal(probePayload{AssetID: a.ID})
			err := m.Validate(ctx, jobs.Request{Kind: "media_verify_import", Payload: raw})
			if a.ID == original.ID && err != nil || a.ID != original.ID && !errors.Is(err, jobs.ErrInvalid) {
				t.Fatalf("import %s: %v", a.ID, err)
			}
			if err = m.Validate(ctx, jobs.Request{Kind: "media_probe", Payload: raw}); err != nil {
				t.Fatalf("observational probe rejected: %v", err)
			}
		}
	})
}

// Real checkpoint and filesystem publication boundaries; synthetic bytes and
// report metadata only. No ffmpeg, provider, or renderer is configured.
func TestP0FullRenderFinalRecoveryRoleAndDigest(t *testing.T) {
	ctx := context.Background()
	lib, store := proxyLibrary(t)
	source := roleRecheckRenderFixture(t, lib, store)
	m := MultitrackJobs{Library: lib}
	d := composition.MultitrackDocument{Version: composition.MultitrackLongVersion, Canvas: composition.Canvas{Width: 320, Height: 180}, FPS: 30, DurationMS: 2000, Tracks: []composition.MultitrackTrack{{ID: "video", Kind: "video", Layers: []composition.MultitrackLayer{{ID: "clip", AssetID: source.ID, Width: 320, Height: 180, DurationMS: 2000}}}}}
	raw, _ := json.Marshal(d)
	wrapped, _ := json.Marshal(multitrackProject{Kind: multitrackLongProjectKind, Document: raw})
	project, err := store.CreateProject(ctx, "Exact final recovery", wrapped)
	if err != nil {
		t.Fatal(err)
	}
	p := fullRenderPayload{Document: raw, Name: project.Name, ProjectID: project.ID, ProjectRevision: project.Revision, Sources: []fullRenderSourcePin{{AssetID: source.ID, SHA256: source.SHA256, Bytes: source.Bytes}}}
	payload, _ := json.Marshal(p)
	request := jobs.Request{Kind: FullRenderKind, Key: "synthetic-final", Payload: payload}
	plan, err := m.fullPlan(ctx, request)
	if err != nil {
		t.Fatal(err)
	}
	base, err := fullRenderIdentity(plan, "synthetic historical profile", "")
	if err != nil {
		t.Fatal(err)
	}
	created, _, err := store.Create(ctx, request)
	if err != nil {
		t.Fatal(err)
	}
	j, err := store.Claim(ctx, time.Minute)
	if err != nil || j.ID != created.ID {
		t.Fatalf("claim: %v", err)
	}
	dataID, err := store.DataID(ctx)
	if err != nil {
		t.Fatal(err)
	}
	cp, err := store.InitRenderCheckpoint(ctx, j, jobs.RenderCheckpoint{Version: jobs.RenderCheckpointVersion, DataID: dataID, JobID: j.ID, PlanSHA256: base, PinsSHA256: base, EndMS: 2000, SectionCount: 1})
	if err != nil {
		t.Fatal(err)
	}
	w, err := openFullRenderWorkspace(lib, j.ID, base, true)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	section := []byte("synthetic receipted section")
	sectionName := jobs.RenderSectionFilename(0, j.LeaseToken, "mp4")
	if err = w.root.WriteFile(sectionName, section, 0600); err != nil {
		t.Fatal(err)
	}
	cp, err = store.AppendRenderSection(ctx, j, cp, jobs.RenderSectionReceipt{Index: 0, StartMS: 0, EndMS: 2000, Filename: sectionName, Bytes: int64(len(section)), SHA256: coreFixtureDigest(section)})
	if err != nil {
		t.Fatal(err)
	}
	finalBytes := []byte("synthetic exact final bytes")
	finalName := jobs.RenderFinalFilename(j.LeaseToken)
	if err = w.root.WriteFile(finalName, finalBytes, 0600); err != nil {
		t.Fatal(err)
	}
	report := json.RawMessage(`{"duration_ms":2000,"output":{"size_bytes":27}}`)
	cp, err = store.SaveRenderFinalProof(ctx, j, cp, jobs.RenderFinalProof{Filename: finalName, OutputFilename: j.ID + ".mp4", Bytes: int64(len(finalBytes)), SHA256: coreFixtureDigest(finalBytes), ReportSHA256: coreFixtureDigest(report), Report: report})
	if err != nil {
		t.Fatal(err)
	}
	if err = store.Finish(ctx, j.ID, j.LeaseToken, jobs.NeedsReview, nil, "synthetic crash"); err != nil {
		t.Fatal(err)
	}
	snapshot, err := store.Get(ctx, j.ID)
	if err != nil {
		t.Fatal(err)
	}
	stage, err := w.root.Stat(finalName)
	if err != nil {
		t.Fatal(err)
	}
	roleRecheckChangeProducer(t, lib, source, jobs.NeedsReview, "media_export", "review")
	if _, err = m.ResumeFullRender(ctx, snapshot); !errors.Is(err, jobs.ErrInvalid) {
		t.Fatalf("ineligible final reconciled: %v", err)
	}
	if _, err = lib.Root.Lstat(j.ID + ".mp4"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("published invalid final: %v", err)
	}
	if _, err = store.Asset(ctx, j.ID); !errors.Is(err, jobs.ErrNotFound) {
		t.Fatalf("registered invalid final: %v", err)
	}
	roleRecheckChangeProducer(t, lib, source, jobs.Succeeded, "media_export", "render")
	bad := bytes.Clone(finalBytes)
	bad[0] ^= 1
	if err = w.root.WriteFile(finalName, bad, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = m.ResumeFullRender(ctx, snapshot); !errors.Is(err, jobs.ErrConflict) {
		t.Fatalf("corrupted stage accepted: %v", err)
	}
	if err = w.root.WriteFile(finalName, finalBytes, 0600); err != nil {
		t.Fatal(err)
	}
	recovered, err := m.ResumeFullRender(ctx, snapshot)
	if err != nil || recovered.State != jobs.Succeeded || recovered.Attempts != snapshot.Attempts || recovered.ID != j.ID {
		t.Fatalf("exact recovery: %+v %v", recovered, err)
	}
	got, err := lib.Root.Stat(j.ID + ".mp4")
	if err != nil || !os.SameFile(stage, got) {
		t.Fatalf("stage was not linked: %v", err)
	}
	var evidence struct {
		Asset   jobs.Asset
		Quality json.RawMessage
		Full    fullRenderResultInfo `json:"full_render"`
	}
	if err = json.Unmarshal(recovered.Result, &evidence); err != nil || evidence.Asset.SHA256 != cp.Final.SHA256 || !bytes.Equal(evidence.Quality, report) || evidence.Full.ReusedSections != 1 {
		t.Fatalf("final proof mismatch: %+v %v", evidence, err)
	}
	for _, id := range []string{source.ID, j.ID} {
		if err = lib.VerifyIntegrity(ctx, id); err != nil {
			t.Fatal(err)
		}
	}
}

func TestP0ProxySealedRecoveryRoleAndDigest(t *testing.T) {
	ctx := context.Background()
	lib, store := proxyLibrary(t)
	source := roleRecheckRenderFixture(t, lib, store)
	m := ProxyJobs{Library: lib}
	p := proxyPayload{AssetID: source.ID, Height: 360, StartMS: 0, EndMS: 2000}
	j := claimRangeProxy(t, store, p, "synthetic-sealed-proxy")
	pin, err := proxyRecoveryPin(j, source)
	if err != nil {
		t.Fatal(err)
	}
	if err = store.PrepareProxyStage(ctx, j.ID, j.LeaseToken, pin); err != nil {
		t.Fatal(err)
	}
	if err = store.BeginProxyStage(ctx, j.ID, j.LeaseToken, pin); err != nil {
		t.Fatal(err)
	}
	body := []byte("synthetic complete proxy")
	if err = lib.Root.WriteFile(j.ID+".mp4", body, 0600); err != nil {
		t.Fatal(err)
	}
	report := media.ProxyReport{ProfileHeight: 360, StartMS: 0, EndMS: 2000, ExpectedDurationSeconds: 2, Input: rangeFixtureInfo(source, 8), Output: rangeFixtureInfo(jobs.Asset{Bytes: int64(len(body))}, 2), OutputSHA256: coreFixtureDigest(body), Reencoded: true, CadenceMode: "passthrough", Threads: 1}
	sealed, _ := json.Marshal(report)
	if err = store.SealProxyStage(ctx, j.ID, j.LeaseToken, pin, sealed); err != nil {
		t.Fatal(err)
	}
	if err = store.Finish(ctx, j.ID, j.LeaseToken, jobs.NeedsReview, nil, "synthetic crash before registration"); err != nil {
		t.Fatal(err)
	}
	snapshot, err := store.Get(ctx, j.ID)
	if err != nil {
		t.Fatal(err)
	}
	before, err := lib.Root.Stat(j.ID + ".mp4")
	if err != nil {
		t.Fatal(err)
	}
	roleRecheckChangeProducer(t, lib, source, jobs.NeedsReview, "media_export", "review")
	if _, err = m.Resume(ctx, snapshot); !errors.Is(err, jobs.ErrConflict) {
		t.Fatalf("ineligible sealed recovery accepted: %v", err)
	}
	if _, err = store.Asset(ctx, j.ID); !errors.Is(err, jobs.ErrNotFound) {
		t.Fatalf("ineligible proxy registered: %v", err)
	}
	roleRecheckChangeProducer(t, lib, source, jobs.Succeeded, "media_export", "render")
	bad := bytes.Clone(body)
	bad[0] ^= 1
	if err = lib.Root.WriteFile(j.ID+".mp4", bad, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = m.Resume(ctx, snapshot); err == nil {
		t.Fatal("corrupted proxy accepted")
	}
	if err = lib.Root.WriteFile(j.ID+".mp4", body, 0600); err != nil {
		t.Fatal(err)
	}
	resumed, err := m.Resume(ctx, snapshot)
	if err != nil || resumed.State != jobs.Succeeded || resumed.ID != j.ID || resumed.Attempts != snapshot.Attempts {
		t.Fatalf("sealed recovery %+v %v", resumed, err)
	}
	after, err := lib.Root.Stat(j.ID + ".mp4")
	if err != nil || !os.SameFile(before, after) {
		t.Fatalf("proxy replaced: %v", err)
	}
	got := readProxyResult(t, resumed.Result)
	if got.Reused || got.Asset.SHA256 != report.OutputSHA256 || got.SourceSHA256 != source.SHA256 {
		t.Fatalf("wrong sealed proof: %+v", got)
	}
	for _, id := range []string{source.ID, j.ID} {
		if err = lib.VerifyIntegrity(ctx, id); err != nil {
			t.Fatal(err)
		}
	}
}
