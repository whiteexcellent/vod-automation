package youtube

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestOwnedLibraryAndPlaylist(t *testing.T) {
	const channel = "UC1234567890123456789012"
	var inserts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/channels":
			w.Write([]byte(`{"items":[{"id":"` + channel + `","contentDetails":{"relatedPlaylists":{"uploads":"UU123"}}}]}`))
		case "/videos":
			w.Write([]byte(`{"items":[{"id":"abcdefghijk","snippet":{"channelId":"` + channel + `","title":"Fixture"},"status":{"privacyStatus":"private"}}]}`))
		case "/playlists":
			w.Write([]byte(`{"items":[{"id":"PL123","snippet":{"channelId":"` + channel + `","title":"Fixture playlist"},"status":{"privacyStatus":"private"}}]}`))
		case "/playlistItems":
			if r.Method == "POST" {
				inserts.Add(1)
				w.Write([]byte(`{"id":"item1","snippet":{"playlistId":"PL123","resourceId":{"videoId":"abcdefghijk"}}}`))
				return
			}
			if r.URL.Query().Get("playlistId") == "UU123" {
				w.Write([]byte(`{"items":[{"contentDetails":{"videoId":"abcdefghijk"}}],"nextPageToken":"next"}`))
				return
			}
			if inserts.Load() > 0 {
				w.Write([]byte(`{"items":[{"id":"item1","snippet":{"playlistId":"PL123","resourceId":{"kind":"youtube#video","videoId":"abcdefghijk"}},"contentDetails":{"videoId":"abcdefghijk"}}]}`))
			} else {
				w.Write([]byte(`{"items":[]}`))
			}
		default:
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	c, e := NewClient(Config{BaseURL: srv.URL, TokenSource: func(context.Context) (string, error) { return "synthetic", nil }})
	if e != nil {
		t.Fatal(e)
	}
	ctx := context.Background()
	v, e := c.OwnedVideos(ctx, channel, "")
	if e != nil || len(v.Items) != 1 || v.Next != "next" {
		t.Fatalf("videos %+v %v", v, e)
	}
	p, e := c.OwnedPlaylists(ctx, channel, "")
	if e != nil || len(p.Items) != 1 {
		t.Fatalf("playlists %+v %v", p, e)
	}
	if _, e = c.OwnedVideos(ctx, "wrong", ""); e == nil {
		t.Fatal("foreign account accepted")
	}
	if _, e = c.AddOwnedPlaylistItem(ctx, channel, "UU123", "abcdefghijk"); e == nil {
		t.Fatal("uploads playlist accepted")
	}
	already, e := c.AddOwnedPlaylistItem(ctx, channel, "PL123", "abcdefghijk")
	if e != nil || already {
		t.Fatalf("insert %v %v", already, e)
	}
	already, e = c.AddOwnedPlaylistItem(ctx, channel, "PL123", "abcdefghijk")
	if e != nil || !already || inserts.Load() != 1 {
		t.Fatalf("duplicate insert %v %v", already, e)
	}
}
