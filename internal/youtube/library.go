package youtube

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strings"
)

var videoIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{11}$`)
var playlistIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

type VideoPage struct {
	Items []Video `json:"items"`
	Next  string  `json:"next_cursor,omitempty"`
}
type Playlist struct {
	ID        string  `json:"id"`
	Title     string  `json:"title"`
	ChannelID string  `json:"channel_id"`
	Privacy   Privacy `json:"privacy"`
}
type PlaylistPage struct {
	Items []Playlist `json:"items"`
	Next  string     `json:"next_cursor,omitempty"`
}

func validPage(s string) bool { return len(s) <= 1024 && !strings.ContainsAny(s, "\r\n\x00") }
func (c *Client) getJSON(ctx context.Context, path string, q url.Values, out any) error {
	r, e := c.request(ctx, http.MethodGet, endpoint(c.base, path, q), nil, 0, nil)
	if e != nil {
		return e
	}
	if r.StatusCode != http.StatusOK {
		return apiError(r, "read "+path)
	}
	return decode(r, out)
}

// OwnedVideos verifies the authenticated channel and resolves its uploads list.
// Missing/deleted videos are not synthesized.
func (c *Client) OwnedVideos(ctx context.Context, channel, cursor string) (VideoPage, error) {
	out := VideoPage{Items: []Video{}}
	if !validPage(cursor) {
		return out, ErrProtocol
	}
	ch, e := c.MyChannel(ctx)
	if e != nil {
		return out, e
	}
	if ch.ID != channel || !playlistIDPattern.MatchString(ch.UploadsPlaylist) {
		return out, ErrProtocol
	}
	q := url.Values{"part": {"contentDetails"}, "playlistId": {ch.UploadsPlaylist}, "maxResults": {"50"}}
	if cursor != "" {
		q.Set("pageToken", cursor)
	}
	var page struct {
		Next  string `json:"nextPageToken"`
		Items []struct {
			Content struct {
				VideoID string `json:"videoId"`
			} `json:"contentDetails"`
		} `json:"items"`
	}
	if e = c.getJSON(ctx, "/playlistItems", q, &page); e != nil {
		return out, e
	}
	if len(page.Items) > 50 || !validPage(page.Next) || page.Next != "" && page.Next == cursor {
		return out, ErrProtocol
	}
	ids := []string{}
	seen := map[string]bool{}
	for _, v := range page.Items {
		id := v.Content.VideoID
		if !videoIDPattern.MatchString(id) {
			return out, ErrProtocol
		}
		if !seen[id] {
			ids = append(ids, id)
			seen[id] = true
		}
	}
	out.Next = page.Next
	if len(ids) == 0 {
		return out, nil
	}
	var vids struct {
		Items []Video `json:"items"`
	}
	if e = c.getJSON(ctx, "/videos", url.Values{"part": {"snippet,status"}, "id": {strings.Join(ids, ",")}}, &vids); e != nil {
		return VideoPage{}, e
	}
	byID := map[string]Video{}
	for _, v := range vids.Items {
		if !seen[v.ID] || v.Snippet.ChannelID != channel || byID[v.ID].ID != "" {
			return VideoPage{}, ErrProtocol
		}
		byID[v.ID] = v
	}
	for _, id := range ids {
		if v, ok := byID[id]; ok {
			out.Items = append(out.Items, v)
		}
	}
	return out, nil
}

type playlistResource struct {
	ID      string `json:"id"`
	Snippet struct {
		Title     string `json:"title"`
		ChannelID string `json:"channelId"`
	} `json:"snippet"`
	Status struct {
		Privacy Privacy `json:"privacyStatus"`
	} `json:"status"`
}

func (p playlistResource) public() Playlist {
	return Playlist{ID: p.ID, Title: p.Snippet.Title, ChannelID: p.Snippet.ChannelID, Privacy: p.Status.Privacy}
}
func (c *Client) OwnedPlaylists(ctx context.Context, channel, cursor string) (PlaylistPage, error) {
	out := PlaylistPage{Items: []Playlist{}}
	if !validPage(cursor) {
		return out, ErrProtocol
	}
	ch, e := c.MyChannel(ctx)
	if e != nil {
		return out, e
	}
	if ch.ID != channel {
		return out, ErrProtocol
	}
	q := url.Values{"part": {"snippet,status"}, "mine": {"true"}, "maxResults": {"50"}}
	if cursor != "" {
		q.Set("pageToken", cursor)
	}
	var page struct {
		Items []playlistResource `json:"items"`
		Next  string             `json:"nextPageToken"`
	}
	if e = c.getJSON(ctx, "/playlists", q, &page); e != nil {
		return out, e
	}
	if len(page.Items) > 50 || !validPage(page.Next) || page.Next != "" && page.Next == cursor {
		return out, ErrProtocol
	}
	out.Next = page.Next
	for _, p := range page.Items {
		if p.Snippet.ChannelID != channel || !playlistIDPattern.MatchString(p.ID) {
			return PlaylistPage{}, ErrProtocol
		}
		out.Items = append(out.Items, p.public())
	}
	return out, nil
}

// CheckOwnedPlaylistItem performs only reads. A positive result proves the
// requested membership exists now; absence does not establish that an
// earlier ambiguous insert never committed or can safely be repeated.
func (c *Client) CheckOwnedPlaylistItem(ctx context.Context, channel, playlist, video string) (bool, error) {
	if !playlistIDPattern.MatchString(playlist) || !videoIDPattern.MatchString(video) {
		return false, ErrProtocol
	}
	ch, e := c.MyChannel(ctx)
	if e != nil {
		return false, e
	}
	if ch.ID != channel || playlist == ch.UploadsPlaylist {
		return false, ErrProtocol
	}
	v, e := c.GetVideo(ctx, video)
	if e != nil {
		return false, e
	}
	if v.Snippet.ChannelID != channel {
		return false, ErrProtocol
	}
	var lists struct {
		Items []playlistResource `json:"items"`
	}
	if e = c.getJSON(ctx, "/playlists", url.Values{"part": {"snippet,status"}, "id": {playlist}}, &lists); e != nil {
		return false, e
	}
	if len(lists.Items) != 1 || lists.Items[0].ID != playlist || lists.Items[0].Snippet.ChannelID != channel {
		return false, ErrProtocol
	}
	var found struct {
		Items []struct {
			ID      string `json:"id"`
			Snippet struct {
				PlaylistID string `json:"playlistId"`
				ResourceID struct {
					Kind    string `json:"kind"`
					VideoID string `json:"videoId"`
				} `json:"resourceId"`
			} `json:"snippet"`
			Content struct {
				VideoID string `json:"videoId"`
			} `json:"contentDetails"`
		} `json:"items"`
		Next string `json:"nextPageToken"`
	}
	if e = c.getJSON(ctx, "/playlistItems", url.Values{"part": {"snippet,contentDetails"}, "playlistId": {playlist}, "videoId": {video}, "maxResults": {"1"}}, &found); e != nil {
		return false, e
	}
	if len(found.Items) > 0 {
		if len(found.Items) != 1 || !playlistIDPattern.MatchString(found.Items[0].ID) ||
			found.Items[0].Content.VideoID != video || found.Items[0].Snippet.PlaylistID != playlist ||
			found.Items[0].Snippet.ResourceID.Kind != "youtube#video" || found.Items[0].Snippet.ResourceID.VideoID != video ||
			!validPage(found.Next) {
			return false, ErrProtocol
		}
		return true, nil
	}
	if found.Next != "" {
		return false, ErrProtocol
	}
	return false, nil
}

// AddOwnedPlaylistItem verifies both resources, then checks membership before
// one POST. Ambiguous write failures are returned, never retried.
func (c *Client) AddOwnedPlaylistItem(ctx context.Context, channel, playlist, video string) (already bool, err error) {
	already, e := c.CheckOwnedPlaylistItem(ctx, channel, playlist, video)
	if e != nil || already {
		return already, e
	}
	body, _ := json.Marshal(map[string]any{"snippet": map[string]any{"playlistId": playlist, "resourceId": map[string]string{"kind": "youtube#video", "videoId": video}}})
	r, e := c.request(ctx, http.MethodPost, endpoint(c.base, "/playlistItems", url.Values{"part": {"snippet"}}), bytes.NewReader(body), int64(len(body)), map[string]string{"Content-Type": "application/json"})
	if e != nil {
		return false, e
	}
	if r.StatusCode != http.StatusOK && r.StatusCode != http.StatusCreated {
		return false, apiError(r, "add playlist item")
	}
	var created struct {
		ID      string `json:"id"`
		Snippet struct {
			Playlist string `json:"playlistId"`
			Resource struct {
				Video string `json:"videoId"`
			} `json:"resourceId"`
		} `json:"snippet"`
	}
	if e = decode(r, &created); e != nil || created.ID == "" || created.Snippet.Playlist != playlist || created.Snippet.Resource.Video != video {
		return false, errors.Join(ErrMutationUnconfirmed, ErrProtocol)
	}
	return false, nil
}
