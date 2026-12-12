package core

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/assets"
	"github.com/whiteexcellent/vod-automation/internal/chat"
	"github.com/whiteexcellent/vod-automation/internal/jobs"
	"github.com/whiteexcellent/vod-automation/internal/media"
)

func TestWorkflowArchiveSignedAuthorizedSourceAndLocalImport(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		signed, drift, cancel bool
	}{
		{name: "signed-completed-source", signed: true},
		{name: "local-import"},
		{name: "signed-conflict-blocks-execution-and-resume", signed: true, drift: true},
		{name: "canceled-local-review-blocks-resume", cancel: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			signed := tc.signed
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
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
			reg, err := store.CreateChannel(ctx, "kick", "archivefixture")
			if err != nil {
				t.Fatal(err)
			}
			manager := ChannelArchiveJobs{Library: library, QuotaBytes: 2 * assets.MiB}
			server := &Server{Store: store, Library: library, Chat: archive, Bus: jobs.NewBus(), ChannelArchive: &manager, Capabilities: map[string]Capability{
				"media_download": {Available: true}, "media_verify_import": {Available: true}, jobs.ChannelArchiveKind: {Available: true},
			}}
			p, err := store.SetWorkflowProfile(ctx, reg.Slug, jobs.WorkflowProfile{Mode: "archive", ArchiveCopy: true})
			if err != nil {
				t.Fatal(err)
			}
			data := bytes.Repeat([]byte("synthetic verified source fixture"), 1024)
			now := time.Now().UTC()
			spec := jobs.WorkflowSpec{Channel: reg.Slug, SourceID: tc.name, SourceTitle: "Fixture", Name: "fixture.mp4", Start: now.Add(-time.Hour), End: now.Add(-time.Minute), ProfileRevision: p.Revision, ArchiveCopy: true}
			var a jobs.Asset
			if signed {
				observed := p0E2ESignedEnd(t, ctx, server, reg.Slug)
				spec.Start, spec.End, spec.StreamBroadcasterID = observed.StartedAt, *observed.EndedAt, observed.BroadcasterID
				spec.URL = "https://media.example.test/explicit.mp4"
				if _, err = store.Claim(ctx, time.Minute); !errors.Is(err, jobs.ErrNotFound) {
					t.Fatalf("signed event created work: %v", err)
				}
			} else {
				a, err = library.Import(ctx, spec.Name, int64(len(data)), bytes.NewReader(data))
				if err != nil {
					t.Fatal(err)
				}
				spec.LocalAssetID = a.ID
			}
			create := func(authorized bool, status int) jobs.Workflow {
				t.Helper()
				body, _ := json.Marshal(workflowInput{WorkflowSpec: spec, Authorized: authorized})
				req := httptest.NewRequest("POST", "/api/v1/workflows", bytes.NewReader(body)).WithContext(ctx)
				req.Header.Set("Content-Type", "application/json")
				rec := httptest.NewRecorder()
				server.createWorkflow(rec, req)
				if rec.Code != status {
					t.Fatalf("create status %d expected %d: %s", rec.Code, status, rec.Body.String())
				}
				var w jobs.Workflow
				if status < 300 && json.Unmarshal(rec.Body.Bytes(), &w) != nil {
					t.Fatal("invalid workflow response")
				}
				return w
			}
			create(false, 400)
			w := create(true, 201)
			if replay := create(true, 200); replay.ID != w.ID {
				t.Fatal("changed workflow identity")
			}
			j, err := store.Claim(ctx, time.Minute)
			if err != nil || j.ID != w.DownloadJobID {
				t.Fatalf("claim source %+v %v", j, err)
			}
			if n, e := store.AdvanceWorkflowArchives(ctx, true); e != nil || n != 0 {
				t.Fatalf("premature archive %d %v", n, e)
			}
			// No actual provider access: the direct-source branch seeds the
			// verified outcome; the imported branch runs Core's real verification
			// and a deterministic media probe fixture.
			info := media.MediaInfo{SizeBytes: int64(len(data)), DurationSeconds: 1, Streams: []media.Stream{{Type: "video", Width: 1280, Height: 720}}}
			var outcome jobs.Outcome
			progress := func(n int) error { return store.Progress(ctx, j.ID, j.LeaseToken, n) }
			if signed {
				source := func(context.Context, jobs.Job, func(int) error) jobs.Outcome {
					t.Helper()
					file, e := library.Root.OpenFile(j.ID+".mp4", os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
					if e != nil {
						t.Fatal(e)
					}
					if _, e = file.Write(data); e != nil {
						t.Fatal(e)
					}
					if e = file.Close(); e != nil {
						t.Fatal(e)
					}
					sum := sha256.Sum256(data)
					a, e = store.AddAssetForJob(ctx, j.ID, j.LeaseToken, jobs.Asset{ID: j.ID, Name: spec.Name, Filename: j.ID + ".mp4", Bytes: int64(len(data)), SHA256: hex.EncodeToString(sum[:])})
					if e != nil {
						t.Fatal(e)
					}
					result, _ := json.Marshal(map[string]any{"asset": a, "source": info, "reencoded": false, "content_type": "video/mp4"})
					return jobs.Outcome{State: jobs.Succeeded, Result: result}
				}
				outcome = GuardWorkflowStream(store, archive, source)(ctx, j, progress)
			} else {
				outcome = verifyLocalVideo(ctx, library, j, progress, func(_ context.Context, path string) (media.MediaInfo, error) {
					if filepath.Base(path) != a.Filename {
						t.Fatal("wrong source")
					}
					return info, nil
				})
			}
			if outcome.State != jobs.Succeeded {
				t.Fatalf("verification %+v", outcome)
			}
			if err = store.Finish(ctx, j.ID, j.LeaseToken, outcome.State, outcome.Result, outcome.Message); err != nil {
				t.Fatal(err)
			}
			other, err := store.CreateChannel(ctx, "kick", "otherfixture")
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err = manager.Queue(ctx, other.ID, j.ID); !errors.Is(err, jobs.ErrConflict) {
				t.Fatalf("cross-channel source accepted: %v", err)
			}
			if n, e := store.AdvanceWorkflowArchives(ctx, true); e != nil || n != 1 {
				t.Fatalf("advance %d %v", n, e)
			}
			w, err = store.Workflow(ctx, w.ID)
			if err != nil || w.ArchiveJobID == "" || w.UploadJobID != "" {
				t.Fatalf("archive linkage %+v %v", w, err)
			}
			again, created, err := manager.Queue(ctx, reg.ID, j.ID)
			if err != nil || created || again.ID != w.ArchiveJobID {
				t.Fatalf("manual duplicate %+v %v %v", again, created, err)
			}
			claimed, err := store.Claim(ctx, time.Minute)
			if err != nil || claimed.ID != w.ArchiveJobID {
				t.Fatalf("claim archive %+v %v", claimed, err)
			}
			resume := func(expected int) {
				t.Helper()
				req := httptest.NewRequest(http.MethodPost, "/api/v1/jobs/"+claimed.ID+"/resume", nil).WithContext(ctx)
				req.SetPathValue("id", claimed.ID)
				rec := httptest.NewRecorder()
				server.resumeJob(rec, req)
				if rec.Code != expected {
					t.Fatalf("archive resume %d expected %d: %s", rec.Code, expected, rec.Body.String())
				}
			}
			if err = store.Finish(ctx, claimed.ID, claimed.LeaseToken, jobs.NeedsReview, nil, "simulated interrupted copy"); err != nil {
				t.Fatal(err)
			}
			if tc.cancel {
				if _, err = store.CancelWorkflow(ctx, w.ID); err != nil {
					t.Fatal(err)
				}
				resume(http.StatusConflict)
				if got, err := store.Get(ctx, claimed.ID); err != nil || got.State != jobs.NeedsReview || !got.CancelRequested {
					t.Fatalf("canceled archive changed %+v %v", got, err)
				}
				return
			}
			resume(http.StatusOK)
			claimed, err = store.Claim(ctx, time.Minute)
			if err != nil || claimed.ID != w.ArchiveJobID {
				t.Fatalf("claim resumed archive %+v %v", claimed, err)
			}
			if tc.drift {
				differentEnd := spec.End.Add(time.Second)
				conflict := chat.Stream{Channel: spec.Channel, BroadcasterID: spec.StreamBroadcasterID, Title: spec.SourceTitle, StartedAt: spec.Start, EndedAt: &differentEnd, EndSource: "signed_webhook", LastObserved: time.Now().UTC()}
				if err = archive.ObserveStream(ctx, conflict, false, "fixture-conflicting-end"); !errors.Is(err, chat.ErrConflict) {
					t.Fatalf("expected conflicting evidence: %v", err)
				}
				called := false
				guarded := GuardWorkflowStream(store, archive, func(context.Context, jobs.Job, func(int) error) jobs.Outcome {
					called = true
					return jobs.Outcome{State: jobs.Succeeded}
				})
				outcome = guarded(ctx, claimed, func(int) error { return nil })
				if called || outcome.State != jobs.NeedsReview {
					t.Fatalf("conflict did not prevent archive handler: %+v called=%v", outcome, called)
				}
				if err = store.Finish(ctx, claimed.ID, claimed.LeaseToken, outcome.State, outcome.Result, outcome.Message); err != nil {
					t.Fatal(err)
				}
				resume(http.StatusConflict)
				if got, err := store.Get(ctx, claimed.ID); err != nil || got.State != jobs.NeedsReview || got.Attempts != claimed.Attempts {
					t.Fatalf("conflicting archive resumed %+v %v", got, err)
				}
				return
			}
			outcome = GuardWorkflowStream(store, archive, manager.Handlers()[jobs.ChannelArchiveKind])(ctx, claimed, func(n int) error { return store.Progress(ctx, claimed.ID, claimed.LeaseToken, n) })
			if outcome.State != jobs.Succeeded {
				t.Fatalf("archive copy %+v", outcome)
			}
			if err = store.Finish(ctx, claimed.ID, claimed.LeaseToken, outcome.State, outcome.Result, outcome.Message); err != nil {
				t.Fatal(err)
			}
			payload, err := jobs.ParseChannelArchivePayload(claimed.Payload)
			if err != nil || payload.AssetID != a.ID {
				t.Fatalf("archive payload %+v %v", payload, err)
			}
			receipt, err := jobs.ReadChannelArchiveReceipt(outcome.Result, payload)
			if err != nil {
				t.Fatal(err)
			}
			for _, path := range []string{a.Filename, receipt.Path} {
				got, err := library.Root.ReadFile(path)
				if err != nil || !bytes.Equal(got, data) {
					t.Fatalf("source or archive changed %s: %v", path, err)
				}
			}
			if n, e := store.AdvanceWorkflowArchives(ctx, true); e != nil || n != 0 {
				t.Fatalf("duplicate archive %d %v", n, e)
			}
			if got, err := store.Workflow(ctx, w.ID); err != nil || got.ArchiveState != jobs.Succeeded {
				t.Fatalf("archive state %+v %v", got, err)
			}
		})
	}
}
