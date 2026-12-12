package core

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/chat"
	"github.com/whiteexcellent/vod-automation/internal/composition"
	"github.com/whiteexcellent/vod-automation/internal/jobs"
	"github.com/whiteexcellent/vod-automation/internal/youtube"
)

// Create catalog identities through real producer state, not a mock role hint.
// All bodies are tiny synthetic data; these tests never invoke an encoder or
// provider. The same name/bytes/hash deliberately cannot distinguish roles.
func TestP0FinalMediaRoleFence(t *testing.T) {
	for _, tc := range []struct {
		role, producer string
		state          jobs.State
		allowed        bool
	}{
		{"source", "", "", true},
		{"render", "media_export", jobs.Succeeded, true},
		{"proxy", "media_proxy", jobs.Succeeded, false},
		{"preview", "multitrack_preview", jobs.Succeeded, false},
		{"review", "media_export", jobs.NeedsReview, false},
	} {
		t.Run(tc.role, func(t *testing.T) {
			ctx := context.Background()
			ym := newYouTubeTestManager(t)
			s, lib := ym.store, ym.library
			account := addTestYouTubeAccount(t, ym, ctx)
			body := []byte("synthetic video bytes")
			var a jobs.Asset
			var err error
			if tc.producer == "" {
				a, err = lib.Import(ctx, "fixture.mp4", int64(len(body)), bytes.NewReader(body))
				if err != nil {
					t.Fatal(err)
				}
			} else {
				payload := json.RawMessage(`{}`)
				if tc.producer == "media_proxy" {
					// The real publication fence requires a valid source even
					// for a synthetic, stage-less historical proxy producer.
					source := proxyImport(t, lib, body)
					var e error
					payload, e = json.Marshal(proxyPayload{AssetID: source.ID, Height: 360, EndMS: 2000, SourceSHA256: source.SHA256, SourceBytes: source.Bytes, RangeVersion: ProxyRangeVersion, ProfileVersion: ProxyProfileVersion})
					if e != nil {
						t.Fatal(e)
					}
					if e = (ProxyJobs{Library: lib}).Validate(ctx, jobs.Request{Kind: tc.producer, Payload: payload}); e != nil {
						t.Fatalf("invalid proxy fixture source pin: %v", e)
					}
				}
				created, _, e := s.Create(ctx, jobs.Request{Kind: tc.producer, Key: "producer", Payload: payload})
				if e != nil {
					t.Fatal(e)
				}
				j, e := s.Claim(ctx, time.Minute)
				if e != nil || j.ID != created.ID {
					t.Fatalf("claim producer: %v", e)
				}
				sum := sha256.Sum256(body)
				output := jobs.Asset{ID: j.ID, Name: "fixture.mp4", Filename: j.ID + ".mp4", Bytes: int64(len(body)), SHA256: hex.EncodeToString(sum[:])}
				if e = os.WriteFile(filepath.Join(lib.Path, output.Filename), body, 0600); e != nil {
					t.Fatal(e)
				}
				a, e = s.AddAssetForJob(ctx, j.ID, j.LeaseToken, output)
				if e != nil {
					t.Fatal(e)
				}
				if e = s.Finish(ctx, j.ID, j.LeaseToken, tc.state, nil, "fixture"); e != nil {
					t.Fatal(e)
				}
			}
			role, err := s.CatalogAsset(ctx, a.ID)
			if err != nil || role.Role != tc.role {
				t.Fatalf("fixture role: %s %v", role.Role, err)
			}
			encode := func(v any) json.RawMessage {
				t.Helper()
				b, e := json.Marshal(v)
				if e != nil {
					t.Fatal(e)
				}
				return b
			}
			m := MediaJobs{Library: lib, Chat: &chat.Store{}}
			c := CompositionJobs{Library: lib}
			mt := MultitrackJobs{Library: lib}
			legacy := composition.Document{Version: composition.Version, Clip: composition.Clip{AssetID: a.ID, EndMS: 2000}}
			d := composition.MultitrackDocument{Version: composition.MultitrackVersion, Canvas: composition.Canvas{Width: 320, Height: 180}, FPS: 30, DurationMS: 2000, Tracks: []composition.MultitrackTrack{{ID: "video", Kind: "video", Layers: []composition.MultitrackLayer{{ID: "clip", AssetID: a.ID, Width: 320, Height: 180, DurationMS: 2000}}}}}
			multi := encode(multitrackPayload{Document: encode(d)})
			d.Version = composition.MultitrackLongVersion
			long := encode(d)
			p, err := s.CreateProject(ctx, "Role fence", encode(multitrackProject{Kind: multitrackLongProjectKind, Document: long}))
			if err != nil {
				t.Fatal(err)
			}
			full := encode(fullRenderPayload{Document: long, Name: p.Name, ProjectID: p.ID, ProjectRevision: p.Revision, Sources: []fullRenderSourcePin{{AssetID: a.ID, SHA256: a.SHA256, Bytes: a.Bytes}}})
			start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
			kids := false
			upload := encode(uploadPayload{AccountID: account.ID, AssetID: a.ID, Title: "Fixture", MadeForKids: &kids})
			checks := []struct {
				kind     string
				body     json.RawMessage
				validate func(context.Context, jobs.Request) error
				run      jobs.Handler
			}{
				{"media_export", encode(exportPayload{Segments: []segmentPayload{{AssetID: a.ID}}}), m.Validate, m.export},
				{"chat_overlay", encode(overlayPayload{AssetID: a.ID, Channel: "fixture", Start: start, End: start.Add(time.Second)}), m.Validate, m.Overlay},
				{"composition_export", encode(compositionPayload{Document: encode(legacy)}), c.Validate, c.Render},
				{"multitrack_preview", multi, mt.Validate, mt.Render},
				{"multitrack_export", multi, mt.Validate, mt.Render},
				{FullRenderKind, full, mt.ValidateFullRender, mt.RenderFull},
				{"youtube_upload", upload, ym.Validate, nil},
			}
			for _, check := range checks {
				t.Run(check.kind, func(t *testing.T) {
					r := jobs.Request{Kind: check.kind, Payload: check.body}
					err := check.validate(ctx, r)
					if tc.allowed && err != nil || !tc.allowed && !errors.Is(err, jobs.ErrInvalid) {
						t.Fatalf("validation, allowed=%v: %v", tc.allowed, err)
					}
					if tc.allowed || check.run == nil {
						return
					}
					// Bypass submission validation, as a persisted legacy job could.
					const id = "0123456789abcdef0123456789abcdef"
					out := check.run(ctx, jobs.Job{ID: id, Kind: check.kind, Payload: check.body}, func(int) error {
						t.Error("ineligible media reached processing")
						return nil
					})
					want := jobs.Failed
					if check.kind == FullRenderKind {
						want = jobs.NeedsReview
					}
					if out.State != want || len(out.Result) != 0 {
						t.Fatalf("runtime role fence: %+v", out)
					}
					if _, e := os.Stat(filepath.Join(lib.Path, id+".mp4")); !os.IsNotExist(e) {
						t.Fatalf("unexpected output: %v", e)
					}
				})
			}
			// Probing is observational and must remain available for proxy playback.
			if err = m.Validate(ctx, jobs.Request{Kind: "media_probe", Payload: encode(probePayload{AssetID: a.ID})}); err != nil {
				t.Fatalf("probe role regression: %v", err)
			}
			created, _, err := s.Create(ctx, jobs.Request{Kind: "youtube_upload", Key: "upload", Payload: upload})
			if err != nil {
				t.Fatal(err)
			}
			j, err := s.Claim(ctx, time.Minute)
			if err != nil || j.ID != created.ID {
				t.Fatalf("claim upload: %v", err)
			}
			clientReached := false
			out := ym.runUpload(ctx, j, func(int) error { return nil }, func(context.Context, string) (jobs.YouTubeAccount, *youtube.Client, error) {
				clientReached = true
				return account, nil, errors.New("synthetic stop before any provider call")
			})
			if out.State != jobs.Failed || clientReached != tc.allowed {
				t.Fatalf("upload preflight: reached=%v allowed=%v outcome=%+v", clientReached, tc.allowed, out)
			}
			if err := lib.VerifyIntegrity(ctx, a.ID); err != nil {
				t.Fatalf("source bytes changed: %v", err)
			}
		})
	}
}
