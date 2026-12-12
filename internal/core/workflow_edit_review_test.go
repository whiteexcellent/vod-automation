package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/assets"
	"github.com/whiteexcellent/vod-automation/internal/chat"
	"github.com/whiteexcellent/vod-automation/internal/composition"
	"github.com/whiteexcellent/vod-automation/internal/jobs"
	"github.com/whiteexcellent/vod-automation/internal/media"
)

func TestWorkflowEditReviewPhysicalReceiptAndExplicitLink(t *testing.T) {
	for _, mode := range []string{"link", "signed-conflict", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			ctx, stop := context.WithTimeout(context.Background(), 30*time.Second)
			defer stop()
			root := t.TempDir()
			store, err := jobs.Open(ctx, filepath.Join(root, "jobs.sqlite"))
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			library, err := assets.Open(filepath.Join(root, "media"), store, 0, assets.MiB)
			if err != nil {
				t.Fatal(err)
			}
			defer library.Close()
			archive, err := chat.Open(ctx, filepath.Join(root, "chat.sqlite"))
			if err != nil {
				t.Fatal(err)
			}
			defer archive.Close()
			reg, err := store.CreateChannel(ctx, "kick", "reviewfixture")
			if err != nil {
				t.Fatal(err)
			}
			manager := ChannelArchiveJobs{Library: library, QuotaBytes: 2 * assets.MiB}
			server := &Server{Store: store, Library: library, Chat: archive, Bus: jobs.NewBus(), ChannelArchive: &manager, InstanceID: "fixture-instance", AllowedHosts: map[string]bool{"example.com": true}, Capabilities: map[string]Capability{
				"vod_workflows": {Available: true}, "media_verify_import": {Available: true}, jobs.ChannelArchiveKind: {Available: true},
			}}
			signed := p0E2ESignedEnd(t, ctx, server, reg.Slug)
			profile, err := store.SetWorkflowProfile(ctx, reg.Slug, jobs.WorkflowProfile{Mode: "archive", ArchiveCopy: true, PostArchive: jobs.PostArchiveEditReview})
			if err != nil {
				t.Fatal(err)
			}
			data := bytes.Repeat([]byte("synthetic video fixture"), 1024)
			a, err := library.Import(ctx, "fixture.mp4", int64(len(data)), bytes.NewReader(data))
			if err != nil {
				t.Fatal(err)
			}
			spec := jobs.WorkflowSpec{Channel: reg.Slug, SourceID: "review-source", SourceTitle: "Fixture", Start: signed.StartedAt, End: *signed.EndedAt,
				LocalAssetID: a.ID, Name: a.Name, ArchiveCopy: true, PostArchive: jobs.PostArchiveEditReview, ProfileRevision: profile.Revision, StreamBroadcasterID: signed.BroadcasterID}
			create := func(spec jobs.WorkflowSpec, status int) jobs.Workflow {
				t.Helper()
				body, _ := json.Marshal(workflowInput{WorkflowSpec: spec, Authorized: true})
				req := httptest.NewRequest("POST", "/api/v1/workflows", bytes.NewReader(body)).WithContext(ctx)
				req.Header.Set("Content-Type", "application/json")
				rec := httptest.NewRecorder()
				server.createWorkflow(rec, req)
				if rec.Code != status {
					t.Fatalf("create %d want %d: %s", rec.Code, status, rec.Body.String())
				}
				var w jobs.Workflow
				if status < 300 && json.Unmarshal(rec.Body.Bytes(), &w) != nil {
					t.Fatal("invalid response")
				}
				return w
			}
			unsigned := spec
			unsigned.StreamBroadcasterID = ""
			create(unsigned, 400)
			omitted := spec
			omitted.PostArchive = ""
			create(omitted, 409)
			w := create(spec, 201)
			if w.EditReview == nil || w.EditReview.State != "waiting_archive" {
				t.Fatalf("premature stage %+v", w.EditReview)
			}
			projectDoc := func(version int, asset string, duration int64) json.RawMessage {
				t.Helper()
				d := composition.MultitrackDocument{Version: version, Canvas: composition.Canvas{Width: 64, Height: 64}, FPS: 30, DurationMS: duration,
					Tracks: []composition.MultitrackTrack{{ID: "video", Kind: "video", Layers: []composition.MultitrackLayer{{ID: "clip", AssetID: asset, Width: 64, Height: 64, DurationMS: duration}}}}}
				kind := "multitrack-v3"
				if version == 2 {
					kind = "multitrack-v2"
				}
				doc, _ := json.Marshal(d)
				raw, _ := json.Marshal(multitrackProject{Kind: kind, Document: doc})
				if validateVersionedProject(raw) != nil {
					t.Fatalf("invalid fixture %s", raw)
				}
				return raw
			}
			project, err := store.CreateProject(ctx, "Exact saved V3", projectDoc(3, a.ID, 1000))
			if err != nil {
				t.Fatal(err)
			}
			dataID, err := store.DataID(ctx)
			if err != nil {
				t.Fatal(err)
			}
			handler := server.Handler()
			linkWith := func(input workflowEditReviewLinkInput, status int, change func(*http.Request)) jobs.Workflow {
				t.Helper()
				body, _ := json.Marshal(input)
				req := httptest.NewRequest("POST", "/api/v1/workflows/"+w.ID+"/edit-review/link", bytes.NewReader(body)).WithContext(ctx)
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("X-VOD-Data-ID", dataID)
				req.Header.Set("X-VOD-Instance-ID", server.InstanceID)
				req.RemoteAddr = "127.0.0.1:1234"
				if change != nil {
					change(req)
				}
				rec := httptest.NewRecorder()
				handler.ServeHTTP(rec, req)
				if rec.Code != status {
					t.Fatalf("link %d want %d: %s", rec.Code, status, rec.Body.String())
				}
				var result jobs.Workflow
				if status < 300 && json.Unmarshal(rec.Body.Bytes(), &result) != nil {
					t.Fatal("invalid link response")
				}
				return result
			}
			link := func(input workflowEditReviewLinkInput, status int) jobs.Workflow {
				return linkWith(input, status, nil)
			}
			input := workflowEditReviewLinkInput{Revision: 1, ProjectID: project.ID, ProjectRevision: project.Revision, Confirmed: true}
			link(input, 409)
			j, err := store.Claim(ctx, time.Minute)
			if err != nil || j.ID != w.DownloadJobID {
				t.Fatalf("claim source %+v %v", j, err)
			}
			source := verifyLocalVideo(ctx, library, j, func(n int) error { return store.Progress(ctx, j.ID, j.LeaseToken, n) }, func(context.Context, string) (media.MediaInfo, error) {
				return media.MediaInfo{SizeBytes: a.Bytes, DurationSeconds: 1, Streams: []media.Stream{{Type: "video", Width: 64, Height: 64}}}, nil
			})
			if source.State != jobs.Succeeded {
				t.Fatalf("verify %+v", source)
			}
			if err = store.Finish(ctx, j.ID, j.LeaseToken, source.State, source.Result, source.Message); err != nil {
				t.Fatal(err)
			}
			if n, e := store.AdvanceWorkflowArchives(ctx, true); e != nil || n != 1 {
				t.Fatalf("advance %d %v", n, e)
			}
			link(input, 409)
			j, err = store.Claim(ctx, time.Minute)
			if err != nil || j.Kind != jobs.ChannelArchiveKind {
				t.Fatalf("claim archive %+v %v", j, err)
			}
			out := GuardWorkflowStream(store, archive, manager.Handlers()[jobs.ChannelArchiveKind])(ctx, j, func(n int) error { return store.Progress(ctx, j.ID, j.LeaseToken, n) })
			if out.State != jobs.Succeeded {
				t.Fatalf("copy %+v", out)
			}
			if err = store.Finish(ctx, j.ID, j.LeaseToken, out.State, out.Result, out.Message); err != nil {
				t.Fatal(err)
			}
			w, err = store.Workflow(ctx, w.ID)
			if err != nil || w.EditReview == nil || w.EditReview.State != "awaiting_edit" || w.EditReview.Revision != 1 || w.EditReview.SourceAssetID != a.ID {
				t.Fatalf("awaiting %+v %v", w, err)
			}
			if mode == "cancel" {
				if _, err = store.CancelWorkflow(ctx, w.ID); err != nil {
					t.Fatal(err)
				}
				link(input, 409)
				return
			}
			if mode == "signed-conflict" {
				differentEnd := spec.End.Add(time.Second)
				drift := chat.Stream{Channel: spec.Channel, BroadcasterID: spec.StreamBroadcasterID, Title: spec.SourceTitle, StartedAt: spec.Start, EndedAt: &differentEnd, EndSource: "signed_webhook", LastObserved: time.Now().UTC()}
				if err = archive.ObserveStream(ctx, drift, false, "conflicting-end"); !errors.Is(err, chat.ErrConflict) {
					t.Fatalf("signed conflict: %v", err)
				}
				link(input, 409)
				server.checkWorkflowEditReviewStream(ctx, &w)
				if w.EditReview.State != "needs_review" {
					t.Fatalf("stale signed state %+v", w.EditReview)
				}
				return
			}
			linkWith(input, 400, func(r *http.Request) { r.Header.Del("X-VOD-Data-ID") })
			linkWith(input, 400, func(r *http.Request) { r.Header.Del("X-VOD-Instance-ID") })
			linkWith(input, 400, func(r *http.Request) { r.Header.Add("X-VOD-Data-ID", dataID) })
			linkWith(input, 400, func(r *http.Request) { r.Header.Add("X-VOD-Instance-ID", server.InstanceID) })
			linkWith(input, 409, func(r *http.Request) { r.Header.Set("X-VOD-Instance-ID", "other-instance") })
			other, err := jobs.Open(ctx, filepath.Join(t.TempDir(), "other.sqlite"))
			if err != nil {
				t.Fatal(err)
			}
			otherID, err := other.DataID(ctx)
			other.Close()
			if err != nil || otherID == dataID {
				t.Fatalf("cross-directory identity not distinct: %v", err)
			}
			linkWith(input, 409, func(r *http.Request) { r.Header.Set("X-VOD-Data-ID", otherID) })
			// A later profile revision must not mutate the frozen source policy.
			if _, err = store.SetWorkflowProfile(ctx, reg.Slug, jobs.WorkflowProfile{Mode: "off", Revision: profile.Revision}); err != nil {
				t.Fatal(err)
			}
			invalid := input
			invalid.Confirmed = false
			link(invalid, 400)
			invalid = input
			invalid.Revision = 2
			link(invalid, 400)
			invalid = input
			invalid.ProjectRevision++
			link(invalid, 409)
			for _, raw := range []json.RawMessage{projectDoc(2, a.ID, 1000), projectDoc(3, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", 1000), projectDoc(3, a.ID, 2000)} {
				bad, e := store.CreateProject(ctx, "Wrong project", raw)
				if e != nil {
					t.Fatal(e)
				}
				invalid = input
				invalid.ProjectID = bad.ID
				invalid.ProjectRevision = bad.Revision
				link(invalid, 409)
			}
			if err = store.SetPaused(ctx, true); err != nil {
				t.Fatal(err)
			}
			link(input, 409)
			if err = store.SetPaused(ctx, false); err != nil {
				t.Fatal(err)
			}
			if _, err = store.SetChannelQueuePaused(ctx, reg.ID, true); err != nil {
				t.Fatal(err)
			}
			link(input, 409)
			if _, err = store.SetChannelQueuePaused(ctx, reg.ID, false); err != nil {
				t.Fatal(err)
			}
			payload, err := jobs.ParseChannelArchivePayload(j.Payload)
			if err != nil {
				t.Fatal(err)
			}
			receipt, err := jobs.ReadChannelArchiveReceipt(out.Result, payload)
			if err != nil {
				t.Fatal(err)
			}
			// Tamper only synthetic files in this isolated test directory.
			if err = library.Root.WriteFile(receipt.Path, bytes.Repeat([]byte{1}, len(data)), 0600); err != nil {
				t.Fatal(err)
			}
			link(input, 409)
			if err = library.Root.WriteFile(receipt.Path, data, 0600); err != nil {
				t.Fatal(err)
			}
			if err = library.Root.WriteFile(a.Filename, bytes.Repeat([]byte{2}, len(data)), 0600); err != nil {
				t.Fatal(err)
			}
			link(input, 409)
			if err = library.Root.WriteFile(a.Filename, data, 0600); err != nil {
				t.Fatal(err)
			}
			linked := link(input, 200)
			if linked.EditReview == nil || linked.EditReview.State != "linked" || linked.EditReview.Revision != 2 || linked.EditReview.ProjectID != project.ID || linked.EditReview.ProjectRevision != project.Revision || len(linked.EditReview.ProjectSHA256) != 64 {
				t.Fatalf("link %+v", linked.EditReview)
			}
			if _, err = store.UpdateProject(ctx, project.ID, "Later revision", projectDoc(3, a.ID, 500), project.Revision); err != nil {
				t.Fatal(err)
			}
			replay := link(input, 200)
			if *replay.EditReview != *linked.EditReview {
				t.Fatalf("replay mutated link %+v", replay.EditReview)
			}
			linkWith(input, 409, func(r *http.Request) { r.Header.Set("X-VOD-Data-ID", otherID) })
			invalid = input
			invalid.ProjectRevision++
			link(invalid, 409)
			if got := create(spec, 200); got.EditReview == nil || *got.EditReview != *linked.EditReview {
				t.Fatalf("create replay lost link %+v", got.EditReview)
			}
			if n, e := store.AdvanceWorkflows(ctx, true); e != nil || n != 0 {
				t.Fatalf("unexpected upload %d %v", n, e)
			}
			all, _, err := store.List(ctx, "", 100)
			if err != nil || len(all) != 2 {
				t.Fatalf("unexpected jobs %d %v", len(all), err)
			}
		})
	}
}
