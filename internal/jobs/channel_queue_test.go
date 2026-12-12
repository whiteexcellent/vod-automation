package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func queueChannel(t *testing.T, s *Store, slug string) Channel {
	t.Helper()
	c, err := s.CreateChannel(context.Background(), "kick", slug)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func channelJob(t *testing.T, s *Store, channelID, key string, priority int) Job {
	t.Helper()
	r := request(key)
	r.ChannelID = channelID
	r.Priority = priority
	j, created, err := s.Create(context.Background(), r)
	if err != nil || !created || j.ChannelID != channelID {
		t.Fatalf("create %+v %v %v", j, created, err)
	}
	return j
}

func TestChannelQueuePauseIsolationAndRestart(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "channels.sqlite")
	s, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	a := queueChannel(t, s, "alpha")
	b := queueChannel(t, s, "bravo")
	active := channelJob(t, s, a.ID, "active", 1)
	later := channelJob(t, s, a.ID, "later", -1)
	other := channelJob(t, s, b.ID, "other", 0)
	j, err := s.Claim(ctx, time.Minute)
	if err != nil || j.ID != active.ID {
		t.Fatalf("claim %+v %v", j, err)
	}
	controller, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer controller.Close()
	state, err := controller.SetChannelQueuePaused(ctx, a.ID, true)
	if err != nil || !state.Paused || state.Counts[Running] != 1 || state.Counts[Queued] != 1 {
		t.Fatalf("pause %+v %v", state, err)
	}
	if _, err := controller.Claim(ctx, time.Minute); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second global runner was allowed: %v", err)
	}
	if requested, err := s.Heartbeat(ctx, active.ID, j.LeaseToken, time.Minute); err != nil || requested {
		t.Fatalf("channel pause canceled the active lease: %v %v", requested, err)
	}
	if err := s.Finish(ctx, active.ID, j.LeaseToken, Succeeded, nil, ""); err != nil {
		t.Fatal(err)
	}
	// Even a higher-priority paused job must not prevent a lower-priority
	// unpaused job from being selected.
	if _, err := s.SetSchedule(ctx, later.ID, Schedule{Priority: 1}, nil); err != nil {
		t.Fatal(err)
	}
	finishDependencyJob(t, controller, other, Succeeded)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := controller.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	state, err = s.ChannelQueue(ctx, a.ID)
	if err != nil || !state.Paused || state.Counts[Queued] != 1 || state.Counts[Succeeded] != 1 {
		t.Fatalf("restart %+v %v", state, err)
	}
	persisted, err := s.Get(ctx, later.ID)
	if err != nil || !persisted.ChannelPaused || persisted.ChannelID != a.ID {
		t.Fatalf("persisted %+v %v", persisted, err)
	}
	manual := channelJob(t, s, "", "manual", 0)
	finishDependencyJob(t, s, manual, Succeeded)
	if _, err := s.Claim(ctx, time.Minute); !errors.Is(err, ErrNotFound) {
		t.Fatalf("paused channel dispatched after restart: %v", err)
	}
	if err := s.SetPaused(ctx, true); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetChannelQueuePaused(ctx, a.ID, false); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Claim(ctx, time.Minute); !errors.Is(err, ErrNotFound) {
		t.Fatalf("channel resume bypassed global pause: %v", err)
	}
	if err := s.SetPaused(ctx, false); err != nil {
		t.Fatal(err)
	}
	finishDependencyJob(t, s, later, Succeeded)
}

func TestChannelQueueValidationAndPagination(t *testing.T) {
	ctx := context.Background()
	s := testStore(t)
	a := queueChannel(t, s, "alpha")
	b := queueChannel(t, s, "bravo")
	one := channelJob(t, s, a.ID, "one", 0)
	two := channelJob(t, s, a.ID, "two", 0)
	other := channelJob(t, s, b.ID, "other", 0)
	_ = channelJob(t, s, "", "manual", 0)
	for _, tc := range []struct {
		id   string
		want error
	}{{"bad", ErrInvalid}, {strings.Repeat("0", 32), ErrNotFound}} {
		r := request("invalid-channel")
		r.ChannelID = tc.id
		if _, _, err := s.Create(ctx, r); !errors.Is(err, tc.want) {
			t.Fatalf("invalid job channel: %v", err)
		}
		if _, err := s.SetChannelQueuePaused(ctx, tc.id, true); !errors.Is(err, tc.want) {
			t.Fatalf("invalid pause: %v", err)
		}
		if _, _, err := s.ListChannelJobs(ctx, tc.id, "", 10); !errors.Is(err, tc.want) {
			t.Fatalf("invalid list: %v", err)
		}
	}
	r := request("one")
	r.ChannelID = b.ID
	if _, _, err := s.Create(ctx, r); !errors.Is(err, ErrConflict) {
		t.Fatalf("reassigned idempotent job: %v", err)
	}
	r.ChannelID = a.ID
	if got, created, err := s.Create(ctx, r); err != nil || created || got.ID != one.ID {
		t.Fatalf("idempotent channel replay %+v %v %v", got, created, err)
	}
	first, cursor, err := s.ListChannelJobs(ctx, a.ID, "", 1)
	if err != nil || len(first) != 1 || cursor != first[0].ID || first[0].ChannelID != a.ID {
		t.Fatalf("first page %+v %q %v", first, cursor, err)
	}
	second, next, err := s.ListChannelJobs(ctx, a.ID, cursor, 1)
	if err != nil || len(second) != 1 || next != "" || first[0].ID == second[0].ID || second[0].ChannelID != a.ID {
		t.Fatalf("second page %+v %q %v", second, next, err)
	}
	if (first[0].ID != one.ID && first[0].ID != two.ID) || (second[0].ID != one.ID && second[0].ID != two.ID) {
		t.Fatal("wrong channel jobs returned")
	}
	if _, _, err := s.ListChannelJobs(ctx, a.ID, other.ID, 1); !errors.Is(err, ErrInvalid) {
		t.Fatalf("foreign cursor accepted: %v", err)
	}
}

func TestChannelQueueWorkflowAdvanceAndProviderRename(t *testing.T) {
	ctx := context.Background()
	s := testStore(t)
	a := queueChannel(t, s, "alpha")
	b := queueChannel(t, s, "bravo")
	spec := workflowFixture()
	if err := s.AddYouTubeAccount(ctx, YouTubeAccount{ID: spec.AccountID, Label: "test", ChannelID: "UCsynthetic"}); err != nil {
		t.Fatal(err)
	}
	create := func(c Channel) Workflow {
		t.Helper()
		input := spec
		input.Channel = c.Slug
		// Independent channels have independent source bytes, not aliases of
		// one completed VOD.
		input.URL = "https://media.example.test/" + c.Slug + ".mp4"
		w, fresh, err := s.CreateWorkflow(ctx, input)
		if err != nil || !fresh || w.ChannelID != c.ID {
			t.Fatalf("workflow %+v %v %v", w, fresh, err)
		}
		return w
	}
	wa, wb := create(a), create(b)
	for i := 0; i < 2; i++ {
		j, err := s.Claim(ctx, time.Minute)
		if err != nil || (j.ID != wa.DownloadJobID && j.ID != wb.DownloadJobID) || j.ChannelID == "" {
			t.Fatalf("download claim %+v %v", j, err)
		}
		digest := strings.Repeat("a", 64)
		if j.ID == wb.DownloadJobID {
			digest = strings.Repeat("b", 64)
		}
		asset, err := s.AddAsset(ctx, Asset{ID: j.ID, Name: "example.mp4", Filename: j.ID + ".mp4", Bytes: 123, SHA256: digest})
		if err != nil {
			t.Fatal(err)
		}
		result, _ := json.Marshal(map[string]any{"asset": asset})
		if err := s.Finish(ctx, j.ID, j.LeaseToken, Succeeded, result, ""); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.SetChannelQueuePaused(ctx, a.ID, true); err != nil {
		t.Fatal(err)
	}
	if _, err := s.BindKickObservation(ctx, a.ID, "12345", "alpha", time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.BindKickObservation(ctx, a.ID, "12345", "renamed_alpha", time.Now()); err != nil {
		t.Fatal(err)
	}
	if n, err := s.AdvanceWorkflows(ctx, true); err != nil || n != 1 {
		t.Fatalf("unpaused workflow advance: %d %v", n, err)
	}
	wa, err := s.Workflow(ctx, wa.ID)
	if err != nil || wa.ChannelID != a.ID || wa.UploadJobID != "" {
		t.Fatalf("paused workflow changed %+v %v", wa, err)
	}
	wb, err = s.Workflow(ctx, wb.ID)
	if err != nil || wb.ChannelID != b.ID || wb.UploadJobID == "" {
		t.Fatalf("other workflow did not advance %+v %v", wb, err)
	}
	u, err := s.Get(ctx, wb.UploadJobID)
	if err != nil || u.ChannelID != b.ID || u.Kind != "youtube_upload" {
		t.Fatalf("upload %+v %v", u, err)
	}
	if _, err := s.SetChannelQueuePaused(ctx, a.ID, false); err != nil {
		t.Fatal(err)
	}
	if n, err := s.AdvanceWorkflows(ctx, true); err != nil || n != 1 {
		t.Fatalf("resumed workflow advance %d %v", n, err)
	}
	wa, err = s.Workflow(ctx, wa.ID)
	if err != nil || wa.ChannelID != a.ID || wa.UploadJobID == "" {
		t.Fatalf("resumed workflow %+v %v", wa, err)
	}
	u, err = s.Get(ctx, wa.UploadJobID)
	if err != nil || u.ChannelID != a.ID || u.ChannelPaused || len(u.DependsOn) != 1 || u.DependsOn[0] != wa.DownloadJobID {
		t.Fatalf("resumed upload lost stable registration or dependency %+v %v", u, err)
	}
	if n, err := s.AdvanceWorkflows(ctx, true); err != nil || n != 0 {
		t.Fatalf("duplicate advancement %d %v", n, err)
	}
}
