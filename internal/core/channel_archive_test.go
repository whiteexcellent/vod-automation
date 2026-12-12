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
	"strings"
	"testing"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/assets"
	"github.com/whiteexcellent/vod-automation/internal/jobs"
	"github.com/whiteexcellent/vod-automation/internal/media"
)

type channelArchiveFixture struct {
	ctx       context.Context
	root      string
	storePath string
	store     *jobs.Store
	library   *assets.Library
	manager   ChannelArchiveJobs
	channel   jobs.Channel
	sourceJob jobs.Job
	asset     jobs.Asset
	data      []byte
}

func newChannelArchiveFixture(t *testing.T, quota, reserve int64) *channelArchiveFixture {
	t.Helper()
	ctx := context.Background()
	root := t.TempDir()
	storePath := filepath.Join(root, "studio.sqlite")
	store, err := jobs.Open(ctx, storePath)
	if err != nil {
		t.Fatal(err)
	}
	channel, err := store.CreateChannel(ctx, "kick", "archive-test")
	if err != nil {
		t.Fatal(err)
	}
	library, err := assets.Open(filepath.Join(root, "media"), store, reserve, 8<<20)
	if err != nil {
		t.Fatal(err)
	}
	fixture := &channelArchiveFixture{
		ctx: ctx, root: root, storePath: storePath, store: store, library: library,
		manager: ChannelArchiveJobs{Library: library, QuotaBytes: quota}, channel: channel,
		data: bytes.Repeat([]byte("verified-video-payload-"), 8192),
	}
	fixture.createSuccessfulSource(t)
	t.Cleanup(func() {
		_ = library.Close()
		_ = store.Close()
	})
	return fixture
}

func (f *channelArchiveFixture) createSuccessfulSource(t *testing.T) {
	t.Helper()
	payload, _ := json.Marshal(map[string]any{"url": "https://cdn.example.test/source.mp4", "name": "source.mp4"})
	created, isNew, err := f.store.Create(f.ctx, jobs.Request{
		Kind: "media_download", Key: "fixture-source:" + f.channel.ID,
		ChannelID: f.channel.ID, Payload: payload,
	})
	if err != nil || !isNew {
		t.Fatalf("create source: %+v %v %v", created, isNew, err)
	}
	f.sourceJob, err = f.store.Claim(f.ctx, 30*time.Second)
	if err != nil || f.sourceJob.ID != created.ID {
		t.Fatalf("claim source: %+v %v", f.sourceJob, err)
	}
	file, err := f.library.Root.OpenFile(f.sourceJob.ID+".mp4", os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = file.Write(f.data); err != nil {
		file.Close()
		t.Fatal(err)
	}
	if err = file.Sync(); err != nil {
		file.Close()
		t.Fatal(err)
	}
	if err = file.Close(); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(f.data)
	f.asset, err = f.store.AddAssetForJob(f.ctx, f.sourceJob.ID, f.sourceJob.LeaseToken, jobs.Asset{
		ID: f.sourceJob.ID, Name: "source.mp4", Filename: f.sourceJob.ID + ".mp4",
		Bytes: int64(len(f.data)), SHA256: hex.EncodeToString(sum[:]),
	})
	if err != nil {
		t.Fatal(err)
	}
	result, err := json.Marshal(map[string]any{
		"asset": f.asset,
		"source": media.MediaInfo{Path: "", Format: "mov,mp4", DurationSeconds: 60,
			SizeBytes: int64(len(f.data)), Streams: []media.Stream{{Type: "video", Codec: "h264", Width: 1280, Height: 720}}},
		"reencoded": false, "content_type": "video/mp4",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err = f.store.Finish(f.ctx, f.sourceJob.ID, f.sourceJob.LeaseToken, jobs.Succeeded, result, ""); err != nil {
		t.Fatal(err)
	}
	f.sourceJob, err = f.store.Get(f.ctx, f.sourceJob.ID)
	if err != nil {
		t.Fatal(err)
	}
}

func (f *channelArchiveFixture) queue(t *testing.T) jobs.Job {
	t.Helper()
	job, created, err := f.manager.Queue(f.ctx, f.channel.ID, f.sourceJob.ID)
	if err != nil || !created {
		t.Fatalf("queue channel archive: %+v created=%v err=%v", job, created, err)
	}
	return job
}

func (f *channelArchiveFixture) runArchive(t *testing.T, job jobs.Job) (jobs.Job, jobs.Outcome) {
	t.Helper()
	claimed, err := f.store.Claim(f.ctx, 30*time.Second)
	if err != nil || claimed.ID != job.ID {
		t.Fatalf("claim archive: %+v %v", claimed, err)
	}
	out := f.manager.Handlers()[jobs.ChannelArchiveKind](f.ctx, claimed, func(progress int) error {
		return f.store.Progress(f.ctx, claimed.ID, claimed.LeaseToken, progress)
	})
	return claimed, out
}

func TestChannelArchiveQueueCopiesExactSourceAndPersistsReceipt(t *testing.T) {
	f := newChannelArchiveFixture(t, 64<<20, 0)
	job := f.queue(t)
	again, created, err := f.manager.Queue(f.ctx, f.channel.ID, f.sourceJob.ID)
	if err != nil || created || again.ID != job.ID {
		t.Fatalf("idempotent queue: %+v created=%v err=%v", again, created, err)
	}
	request := jobs.Request{Kind: jobs.ChannelArchiveKind, Key: jobs.ChannelArchiveIdempotencyKey(f.channel.ID, f.sourceJob.ID),
		ChannelID: f.channel.ID, DependsOn: []string{f.sourceJob.ID}, Payload: job.Payload}
	if err = f.manager.Validate(f.ctx, request); err != nil {
		t.Fatalf("validate exact queue request: %v", err)
	}
	if err = f.manager.Validate(f.ctx, jobs.Request{Kind: request.Kind, Key: "client-controlled-key", ChannelID: request.ChannelID,
		DependsOn: request.DependsOn, Payload: request.Payload}); !errors.Is(err, jobs.ErrConflict) {
		t.Fatalf("client-controlled key accepted: %v", err)
	}
	claimed, outcome := f.runArchive(t, job)
	if outcome.State != jobs.Succeeded || len(outcome.Result) == 0 {
		t.Fatalf("archive outcome: %+v", outcome)
	}
	if err = f.store.Finish(f.ctx, claimed.ID, claimed.LeaseToken, outcome.State, outcome.Result, outcome.Message); err != nil {
		t.Fatal(err)
	}
	completed, err := f.store.Get(f.ctx, job.ID)
	if err != nil || completed.State != jobs.Succeeded {
		t.Fatalf("completed job: %+v %v", completed, err)
	}
	payload, err := jobs.ParseChannelArchivePayload(completed.Payload)
	if err != nil {
		t.Fatal(err)
	}
	receipt, err := jobs.ReadChannelArchiveReceipt(completed.Result, payload)
	if err != nil {
		t.Fatal(err)
	}
	if receipt.ChannelID != f.channel.ID || receipt.SourceJobID != f.sourceJob.ID ||
		receipt.AssetID != f.asset.ID || receipt.SHA256 != f.asset.SHA256 ||
		receipt.Bytes != f.asset.Bytes || receipt.Status != "complete" {
		t.Fatalf("receipt mismatch: %+v", receipt)
	}
	archivePath := filepath.Join(f.library.Path, filepath.FromSlash(receipt.Path))
	archived, err := os.ReadFile(archivePath)
	if err != nil || !bytes.Equal(archived, f.data) {
		t.Fatalf("archive bytes differ: size=%d err=%v", len(archived), err)
	}
	sourceInfo, err := os.Stat(filepath.Join(f.library.Path, f.asset.Filename))
	if err != nil {
		t.Fatal(err)
	}
	archiveInfo, err := os.Stat(archivePath)
	if err != nil || os.SameFile(sourceInfo, archiveInfo) {
		t.Fatalf("archive must be an independent copy: same=%v err=%v", err == nil && os.SameFile(sourceInfo, archiveInfo), err)
	}
	if err = f.library.VerifyIntegrity(f.ctx, f.asset.ID); err != nil {
		t.Fatalf("primary source was modified: %v", err)
	}
}

func TestChannelArchiveResumeReconcilesPublishedCopyAfterRestart(t *testing.T) {
	f := newChannelArchiveFixture(t, 64<<20, 0)
	job := f.queue(t)
	claimed, outcome := f.runArchive(t, job)
	if outcome.State != jobs.Succeeded || len(outcome.Result) == 0 {
		t.Fatalf("pre-commit copy outcome: %+v", outcome)
	}
	// Simulate a process interruption after atomic publication but before the
	// successful receipt reaches SQLite.
	if err := f.store.Finish(f.ctx, claimed.ID, claimed.LeaseToken, jobs.NeedsReview, nil, "interrupted before result commit"); err != nil {
		t.Fatal(err)
	}
	snapshot, err := f.store.Get(f.ctx, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err = f.library.Close(); err != nil {
		t.Fatal(err)
	}
	archivePath := filepath.Join(f.library.Path, "channel-archives", f.channel.ID, f.asset.ID+"-"+f.asset.SHA256+".mp4")
	before, err := os.Stat(archivePath)
	if err != nil {
		t.Fatal(err)
	}
	if err = f.store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err := jobs.Open(f.ctx, f.storePath)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	library, err := assets.Open(filepath.Join(f.root, "media"), store, 0, 8<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer library.Close()
	manager := ChannelArchiveJobs{Library: library, QuotaBytes: 64 << 20}
	completed, err := manager.Resume(f.ctx, snapshot)
	if err != nil || completed.State != jobs.Succeeded {
		t.Fatalf("resume published archive: %+v %v", completed, err)
	}
	after, err := os.Stat(archivePath)
	if err != nil || !os.SameFile(before, after) || !before.ModTime().Equal(after.ModTime()) {
		t.Fatalf("receipt replay replaced or rewrote the existing archive: %v", err)
	}
	payload, _ := jobs.ParseChannelArchivePayload(completed.Payload)
	if _, err = jobs.ReadChannelArchiveReceipt(completed.Result, payload); err != nil {
		t.Fatalf("durable receipt missing after restart: %v", err)
	}
	if _, err = manager.Resume(f.ctx, snapshot); !errors.Is(err, jobs.ErrConflict) {
		t.Fatalf("stale snapshot resumed twice: %v", err)
	}
}

func TestChannelArchiveResumeContinuesOnlyVerifiedPartialPrefix(t *testing.T) {
	f := newChannelArchiveFixture(t, 64<<20, 0)
	job := f.queue(t)
	claimed, err := f.store.Claim(f.ctx, 30*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	payload, _ := jobs.ParseChannelArchivePayload(claimed.Payload)
	_, partialName, err := channelArchiveName(payload)
	if err != nil {
		t.Fatal(err)
	}
	root, err := openChannelArchiveRoot(f.library, f.channel.ID)
	if err != nil {
		t.Fatal(err)
	}
	partial, err := root.OpenFile(partialName, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		root.Close()
		t.Fatal(err)
	}
	if _, err = partial.Write(f.data[:len(f.data)/2]); err != nil {
		partial.Close()
		root.Close()
		t.Fatal(err)
	}
	partial.Close()
	root.Close()
	if err = f.store.Finish(f.ctx, claimed.ID, claimed.LeaseToken, jobs.NeedsReview, nil, "simulated interrupted copy"); err != nil {
		t.Fatal(err)
	}
	snapshot, err := f.store.Get(f.ctx, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	requeued, err := f.manager.Resume(f.ctx, snapshot)
	if err != nil || requeued.State != jobs.Queued {
		t.Fatalf("resume valid partial: %+v %v", requeued, err)
	}
	claimed, outcome := f.runArchive(t, requeued)
	if outcome.State != jobs.Succeeded {
		t.Fatalf("resumed archive: %+v", outcome)
	}
	if err = f.store.Finish(f.ctx, claimed.ID, claimed.LeaseToken, outcome.State, outcome.Result, outcome.Message); err != nil {
		t.Fatal(err)
	}
	completed, _ := f.store.Get(f.ctx, job.ID)
	resultPayload, _ := jobs.ParseChannelArchivePayload(completed.Payload)
	receipt, err := jobs.ReadChannelArchiveReceipt(completed.Result, resultPayload)
	if err != nil {
		t.Fatal(err)
	}
	archived, err := os.ReadFile(filepath.Join(f.library.Path, filepath.FromSlash(receipt.Path)))
	if err != nil || !bytes.Equal(archived, f.data) {
		t.Fatalf("resumed copy mismatch: %v", err)
	}
}

func TestChannelArchiveRejectsConflictingFinalAndInvalidPartialWithoutOverwrite(t *testing.T) {
	t.Run("final collision", func(t *testing.T) {
		f := newChannelArchiveFixture(t, 64<<20, 0)
		job := f.queue(t)
		payload, _ := jobs.ParseChannelArchivePayload(job.Payload)
		finalName, _, _ := channelArchiveName(payload)
		root, err := openChannelArchiveRoot(f.library, f.channel.ID)
		if err != nil {
			t.Fatal(err)
		}
		wrong := []byte("pre-existing unrelated bytes")
		if err = root.WriteFile(finalName, wrong, 0600); err != nil {
			root.Close()
			t.Fatal(err)
		}
		root.Close()
		claimed, outcome := f.runArchive(t, job)
		if outcome.State != jobs.NeedsReview {
			t.Fatalf("collision outcome: %+v", outcome)
		}
		if err = f.store.Finish(f.ctx, claimed.ID, claimed.LeaseToken, outcome.State, outcome.Result, outcome.Message); err != nil {
			t.Fatal(err)
		}
		got, err := os.ReadFile(filepath.Join(f.library.Path, "channel-archives", f.channel.ID, finalName))
		if err != nil || !bytes.Equal(got, wrong) {
			t.Fatalf("existing file was overwritten: %q %v", got, err)
		}
	})
	t.Run("invalid partial", func(t *testing.T) {
		f := newChannelArchiveFixture(t, 64<<20, 0)
		job := f.queue(t)
		claimed, err := f.store.Claim(f.ctx, 30*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		payload, _ := jobs.ParseChannelArchivePayload(claimed.Payload)
		_, partialName, _ := channelArchiveName(payload)
		root, err := openChannelArchiveRoot(f.library, f.channel.ID)
		if err != nil {
			t.Fatal(err)
		}
		if err = root.WriteFile(partialName, []byte("wrong prefix"), 0600); err != nil {
			root.Close()
			t.Fatal(err)
		}
		root.Close()
		if err = f.store.Finish(f.ctx, claimed.ID, claimed.LeaseToken, jobs.NeedsReview, nil, "interrupted"); err != nil {
			t.Fatal(err)
		}
		snapshot, _ := f.store.Get(f.ctx, job.ID)
		if _, err = f.manager.Resume(f.ctx, snapshot); !errors.Is(err, jobs.ErrConflict) {
			t.Fatalf("invalid partial was resumed: %v", err)
		}
	})
}

func TestChannelArchiveEnforcesPerChannelQuotaAndRetainedPartialLimit(t *testing.T) {
	t.Run("quota", func(t *testing.T) {
		f := newChannelArchiveFixture(t, int64(1), 0)
		job := f.queue(t)
		claimed, outcome := f.runArchive(t, job)
		if outcome.State != jobs.WaitingSpace {
			t.Fatalf("quota outcome: %+v", outcome)
		}
		if err := f.store.Finish(f.ctx, claimed.ID, claimed.LeaseToken, outcome.State, nil, outcome.Message); err != nil {
			t.Fatal(err)
		}
		snapshot, _ := f.store.Get(f.ctx, job.ID)
		if _, err := f.manager.Resume(f.ctx, snapshot); !errors.Is(err, ErrChannelArchiveSpace) {
			t.Fatalf("quota resume was allowed: %v", err)
		}
	})
	t.Run("retained partial cap", func(t *testing.T) {
		f := newChannelArchiveFixture(t, 64<<20, 0)
		job := f.queue(t)
		root, err := openChannelArchiveRoot(f.library, f.channel.ID)
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; i < MaxChannelArchiveRetainedPartials; i++ {
			name := ".partial-" + hex.EncodeToString(bytes.Repeat([]byte{byte(i + 1)}, 16))
			if err = root.WriteFile(name, []byte("retained"), 0600); err != nil {
				root.Close()
				t.Fatal(err)
			}
		}
		root.Close()
		claimed, outcome := f.runArchive(t, job)
		if outcome.State != jobs.WaitingSpace {
			t.Fatalf("partial cap outcome: %+v", outcome)
		}
		if err = f.store.Finish(f.ctx, claimed.ID, claimed.LeaseToken, outcome.State, nil, outcome.Message); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("aggregate quota", func(t *testing.T) {
		f := newChannelArchiveFixture(t, 64<<20, 0)
		other, err := f.store.CreateChannel(f.ctx, "kick", "other-aggregate")
		if err != nil {
			t.Fatal(err)
		}
		job := f.queue(t)
		payload, _ := jobs.ParseChannelArchivePayload(job.Payload)
		payload.ChannelID = other.ID
		finalName, _, err := channelArchiveName(payload)
		if err != nil {
			t.Fatal(err)
		}
		archives, err := openChannelArchivesRoot(f.library)
		if err != nil {
			t.Fatal(err)
		}
		otherRoot, err := ensureArchiveDirectory(archives, other.ID)
		archives.Close()
		if err != nil {
			t.Fatal(err)
		}
		if err = otherRoot.WriteFile(finalName, []byte("existing-copy"), 0600); err != nil {
			otherRoot.Close()
			t.Fatal(err)
		}
		otherRoot.Close()
		f.manager.AggregateQuotaBytes = int64(len(f.data) + len("existing-copy") - 1)
		claimed, outcome := f.runArchive(t, job)
		if outcome.State != jobs.WaitingSpace {
			t.Fatalf("aggregate quota outcome: %+v", outcome)
		}
		if err = f.store.Finish(f.ctx, claimed.ID, claimed.LeaseToken, outcome.State, nil, outcome.Message); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("aggregate retained partial cap", func(t *testing.T) {
		f := newChannelArchiveFixture(t, 64<<20, 0)
		other, err := f.store.CreateChannel(f.ctx, "kick", "other-partials")
		if err != nil {
			t.Fatal(err)
		}
		job := f.queue(t)
		archives, err := openChannelArchivesRoot(f.library)
		if err != nil {
			t.Fatal(err)
		}
		otherRoot, err := ensureArchiveDirectory(archives, other.ID)
		archives.Close()
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; i < MaxChannelArchiveAggregateRetainedPartials; i++ {
			name := ".partial-" + hex.EncodeToString(bytes.Repeat([]byte{byte(i + 1)}, 16))
			if err = otherRoot.WriteFile(name, []byte("retained"), 0600); err != nil {
				otherRoot.Close()
				t.Fatal(err)
			}
		}
		otherRoot.Close()
		claimed, outcome := f.runArchive(t, job)
		if outcome.State != jobs.WaitingSpace {
			t.Fatalf("aggregate partial cap outcome: %+v", outcome)
		}
		if err = f.store.Finish(f.ctx, claimed.ID, claimed.LeaseToken, outcome.State, nil, outcome.Message); err != nil {
			t.Fatal(err)
		}
	})
}

func TestChannelArchiveRejectsChangedSourceFileAndWrongChannel(t *testing.T) {
	f := newChannelArchiveFixture(t, 64<<20, 0)
	if _, _, err := f.manager.Queue(f.ctx, "00000000000000000000000000000000", f.sourceJob.ID); !errors.Is(err, jobs.ErrNotFound) {
		t.Fatalf("wrong channel accepted: %v", err)
	}
	job := f.queue(t)
	if _, err := f.store.Get(f.ctx, job.ID); err != nil {
		t.Fatal(err)
	}
	// Tampering the source catalog after queue creation invalidates both the
	// handler and explicit resume; no destination is published.
	if err := f.library.Root.WriteFile(f.asset.Filename, []byte("tampered source"), 0600); err != nil {
		t.Fatal(err)
	}
	claimed, outcome := f.runArchive(t, job)
	if outcome.State != jobs.NeedsReview {
		t.Fatalf("tampered source outcome: %+v", outcome)
	}
	if err := f.store.Finish(f.ctx, claimed.ID, claimed.LeaseToken, outcome.State, outcome.Result, outcome.Message); err != nil {
		t.Fatal(err)
	}
	snapshot, err := f.store.Get(f.ctx, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.manager.Resume(f.ctx, snapshot); !errors.Is(err, jobs.ErrConflict) {
		t.Fatalf("tampered source was allowed to resume: %v", err)
	}
	if _, err := os.Stat(filepath.Join(f.library.Path, "channel-archives", f.channel.ID, f.asset.ID+"-"+f.asset.SHA256+".mp4")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("tampered source published destination: %v", err)
	}
}

func TestChannelArchiveHTTPRouteIsExplicitIdempotentAndResumeGuarded(t *testing.T) {
	f := newChannelArchiveFixture(t, 64<<20, 0)
	other, err := f.store.CreateChannel(f.ctx, "kick", "other-archive-channel")
	if err != nil {
		t.Fatal(err)
	}
	server := &Server{
		Store: f.store, Library: f.library, Bus: jobs.NewBus(), Mode: "pc",
		InstanceID: "channel-archive-http-test", AllowedHosts: map[string]bool{"127.0.0.1:8765": true},
		Capabilities: map[string]Capability{"channel_archive": {Available: true}},
		ValidateJob:  f.manager.Validate, ChannelArchive: &f.manager,
	}
	handler := server.Handler()
	request := func(method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "http://127.0.0.1:8765"+path, strings.NewReader(body))
		req.Host = "127.0.0.1:8765"
		req.RemoteAddr = "127.0.0.1:1234"
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, req)
		return response
	}
	channelPath := "/api/v1/channels/" + f.channel.ID + "/archive"
	generic := request(http.MethodPost, "/api/v1/jobs", `{"kind":"channel_archive","idempotency_key":"untrusted","channel_id":"`+f.channel.ID+`","depends_on":["`+f.sourceJob.ID+`"],"payload":{}}`)
	if generic.Code != http.StatusBadRequest {
		t.Fatalf("generic job route accepted archive: %d %s", generic.Code, generic.Body.String())
	}
	first := request(http.MethodPost, channelPath, `{"source_job_id":"`+f.sourceJob.ID+`"}`)
	if first.Code != http.StatusCreated {
		t.Fatalf("explicit archive route: %d %s", first.Code, first.Body.String())
	}
	var created jobs.Job
	if err = json.Unmarshal(first.Body.Bytes(), &created); err != nil || created.Kind != jobs.ChannelArchiveKind || created.ChannelID != f.channel.ID {
		t.Fatalf("archive job response: %+v %v", created, err)
	}
	second := request(http.MethodPost, channelPath, `{"source_job_id":"`+f.sourceJob.ID+`"}`)
	var replay jobs.Job
	if second.Code != http.StatusOK || json.Unmarshal(second.Body.Bytes(), &replay) != nil || replay.ID != created.ID {
		t.Fatalf("idempotent archive response: %d %s", second.Code, second.Body.String())
	}
	wrongChannel := request(http.MethodPost, "/api/v1/channels/"+other.ID+"/archive", `{"source_job_id":"`+f.sourceJob.ID+`"}`)
	if wrongChannel.Code != http.StatusConflict {
		t.Fatalf("wrong channel accepted: %d %s", wrongChannel.Code, wrongChannel.Body.String())
	}
	queuedResume := request(http.MethodPost, "/api/v1/jobs/"+created.ID+"/resume", "")
	if queuedResume.Code != http.StatusConflict {
		t.Fatalf("queued job resume was not guarded: %d %s", queuedResume.Code, queuedResume.Body.String())
	}
	claimed, err := f.store.Claim(f.ctx, 30*time.Second)
	if err != nil || claimed.ID != created.ID {
		t.Fatalf("claim archive for interruption: %+v %v", claimed, err)
	}
	if err = f.store.Finish(f.ctx, claimed.ID, claimed.LeaseToken, jobs.NeedsReview, nil, "simulated worker restart"); err != nil {
		t.Fatal(err)
	}
	resumed := request(http.MethodPost, "/api/v1/jobs/"+created.ID+"/resume", "")
	var afterResume jobs.Job
	if resumed.Code != http.StatusOK || json.Unmarshal(resumed.Body.Bytes(), &afterResume) != nil || afterResume.State != jobs.Queued {
		t.Fatalf("explicit safe resume: %d %s", resumed.Code, resumed.Body.String())
	}
}

func TestChannelArchiveRejectsHardlinkedFinalAndPartial(t *testing.T) {
	for _, mode := range []string{"final alias", "partial alias"} {
		t.Run(mode, func(t *testing.T) {
			f := newChannelArchiveFixture(t, 64<<20, 0)
			job := f.queue(t)
			payload, err := jobs.ParseChannelArchivePayload(job.Payload)
			if err != nil {
				t.Fatal(err)
			}
			finalName, partialName, err := channelArchiveName(payload)
			if err != nil {
				t.Fatal(err)
			}
			root, err := openChannelArchiveRoot(f.library, f.channel.ID)
			if err != nil {
				t.Fatal(err)
			}
			root.Close()
			aliasTarget := filepath.Join(f.library.Path, f.asset.Filename)
			aliasName := finalName
			want := f.data
			if mode == "partial alias" {
				aliasName = partialName
				aliasTarget = filepath.Join(f.root, "mutable-prefix.bin")
				want = f.data[:4096]
				if err = os.WriteFile(aliasTarget, want, 0600); err != nil {
					t.Fatal(err)
				}
			}
			aliasPath := filepath.Join(f.library.Path, "channel-archives", f.channel.ID, aliasName)
			if err = os.Link(aliasTarget, aliasPath); err != nil {
				t.Skipf("hardlinks unavailable: %v", err)
			}
			claimed, outcome := f.runArchive(t, job)
			if outcome.State != jobs.NeedsReview {
				t.Fatalf("accepted a mutable alias: %+v", outcome)
			}
			if err = f.store.Finish(f.ctx, claimed.ID, claimed.LeaseToken, outcome.State, nil, outcome.Message); err != nil {
				t.Fatal(err)
			}
			snapshot, err := f.store.Get(f.ctx, claimed.ID)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = f.manager.Resume(f.ctx, snapshot); !errors.Is(err, jobs.ErrConflict) {
				t.Fatalf("resume accepted a mutable alias: %v", err)
			}
			got, err := os.ReadFile(aliasTarget)
			if err != nil || !bytes.Equal(got, want) {
				t.Fatalf("linked file changed: %v", err)
			}
			if _, err = os.Stat(aliasPath); err != nil {
				t.Fatalf("linked path removed: %v", err)
			}
		})
	}
}

func TestChannelArchivePublishNoReplace(t *testing.T) {
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if err = root.WriteFile("partial", []byte("independent copy"), 0600); err != nil {
		t.Fatal(err)
	}
	if err = root.WriteFile("final", []byte("existing destination"), 0600); err != nil {
		t.Fatal(err)
	}
	if err = publishChannelArchive(root, "partial", "final"); err == nil {
		t.Fatal("publication replaced an existing file")
	}
	final, err := root.ReadFile("final")
	if err != nil || string(final) != "existing destination" {
		t.Fatalf("existing final changed: %q %v", final, err)
	}
	partial, err := root.ReadFile("partial")
	if err != nil || string(partial) != "independent copy" {
		t.Fatalf("staged copy changed: %q %v", partial, err)
	}
}
