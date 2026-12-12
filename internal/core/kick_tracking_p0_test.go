package core

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/chat"
	"github.com/whiteexcellent/vod-automation/internal/jobs"
	"github.com/whiteexcellent/vod-automation/internal/kick"
)

func TestKickRenamesAcrossRestartPreserveIndependentStreams(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	base := time.Now().UTC().Add(-time.Minute).Truncate(time.Second)
	for epoch := 0; epoch < 2; epoch++ {
		func() {
			s, err := jobs.Open(ctx, filepath.Join(dir, "jobs.sqlite"))
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			ch, err := chat.Open(ctx, filepath.Join(dir, "chat.sqlite"))
			if err != nil {
				t.Fatal(err)
			}
			defer ch.Close()
			m := KickMonitor{Channels: s, Chat: ch, Bus: jobs.NewBus()}
			names := []string{"north", "south"}
			for i, name := range names {
				if epoch == 0 {
					if _, err = s.CreateChannel(ctx, "kick", name); err != nil {
						t.Fatal(err)
					}
				}
				reg, e := s.RegisteredChannel(ctx, "kick", name)
				if e != nil {
					t.Fatal(e)
				}
				id := kick.BroadcasterID(9007199254740993 + i)
				live := epoch == 0
				status := &live
				slug := name
				if epoch == 1 {
					slug = names[1-i]
					if i == 1 {
						status = nil
					}
				}
				at := base.Add(time.Duration(epoch+1) * time.Second)
				row := kick.Channel{BroadcasterID: id, Slug: slug, Stream: &kick.Stream{Live: status, Start: base}}
				if err = m.observe(ctx, reg, row, at, at.Add(time.Millisecond)); err != nil {
					t.Fatal(err)
				}
				bound, e := s.KickChannelByBroadcaster(ctx, id.String())
				if e != nil || bound.ID != reg.ID || bound.Slug != name || bound.ProviderSlug != slug {
					t.Fatal("archive identity changed", bound, e)
				}
			}
			for i, name := range names {
				streams, e := ch.Streams(ctx, name, 10)
				if e != nil || len(streams) != 1 || streams[0].BroadcasterID != kick.BroadcasterID(9007199254740993+i).String() || (streams[0].EndedAt != nil) != (epoch == 1 && i == 0) {
					t.Fatalf("%s epoch=%d streams=%+v err=%v", name, epoch, streams, e)
				}
			}
		}()
	}
}

func TestP0KickMonitorPinsIDAcrossRenameAndMissingStatus(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	s, err := jobs.Open(ctx, filepath.Join(root, "studio.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ch, err := chat.Open(ctx, filepath.Join(root, "chat.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer ch.Close()
	reg, err := s.CreateChannel(ctx, "kick", "original")
	if err != nil {
		t.Fatal(err)
	}
	phase := 0
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/oauth/token" {
			fmt.Fprint(w, `{"access_token":"synthetic","expires_in":3600}`)
			return
		}
		calls++
		q := r.URL.Query()
		if phase == 0 {
			if q.Get("slug") != "original" || q.Has("broadcaster_user_id") {
				t.Error("wrong first lookup")
			}
		} else if q.Get("broadcaster_user_id") != "9007199254740993" || q.Has("slug") {
			t.Error("not pinned to exact ID")
		}
		if phase == 2 {
			fmt.Fprint(w, `{"data":[]}`)
			return
		}
		slug := "original"
		if phase == 1 {
			slug = "renamed"
		}
		fmt.Fprintf(w, `{"data":[{"broadcaster_user_id":9007199254740993,"slug":%q,"stream_title":"test","stream":{"is_live":true,"start_time":"2026-01-01T00:00:00Z"}}]}`, slug)
	}))
	defer server.Close()
	c, err := kick.New(kick.Config{ClientID: "fixture", ClientSecret: "fixture", APIBase: server.URL, TokenURL: server.URL + "/oauth/token"})
	if err != nil {
		t.Fatal(err)
	}
	m := KickMonitor{Client: c, Channels: s, Chat: ch, Bus: jobs.NewBus()}
	for phase = 0; phase < 3; phase++ {
		if err = m.poll(ctx); err != nil {
			t.Fatal(err)
		}
	}
	got, err := s.RegisteredChannel(ctx, "kick", "original")
	if err != nil || got.ID != reg.ID || got.BroadcasterID != "9007199254740993" || got.ProviderSlug != "renamed" || got.LastChecked == nil {
		t.Fatalf("tracking: %+v %v", got, err)
	}
	streams, err := ch.Streams(ctx, "original", 10)
	if err != nil || len(streams) != 1 || streams[0].EndedAt != nil {
		t.Fatalf("missing status closed stream: %+v %v", streams, err)
	}
	if _, err = s.BindKickObservation(ctx, reg.ID, "2", "original", time.Now()); err == nil {
		t.Fatal("identity rebound")
	}
	if _, err = s.SetKickTracking(ctx, reg.ID, false, false); err != nil {
		t.Fatal(err)
	}
	if err = m.poll(ctx); err != nil || calls != 3 {
		t.Fatalf("disabled channel queried, calls=%d err=%v", calls, err)
	}
	encoded, _ := json.Marshal(got)
	var body map[string]any
	_ = json.Unmarshal(encoded, &body)
	if body["broadcaster_id"] != "9007199254740993" {
		t.Fatal("ID not encoded as exact string")
	}
}
