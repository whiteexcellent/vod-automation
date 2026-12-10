package youtube

import (
	"context"
	"net/http"
	"net/url"
	"regexp"
)

var channelIDPattern = regexp.MustCompile(`^UC[A-Za-z0-9_-]{22}$`)

type Channel struct {
	ID              string `json:"id"`
	Title           string `json:"title"`
	UploadsPlaylist string `json:"uploads_playlist"`
}

// MyChannel verifies the authenticated identity, never the display name.
func (c *Client) MyChannel(ctx context.Context) (Channel, error) {
	resp, err := c.request(ctx, http.MethodGet, endpoint(c.base, "/channels", url.Values{"part": {"id,snippet,contentDetails"}, "mine": {"true"}, "maxResults": {"2"}}), nil, 0, nil)
	if err != nil {
		return Channel{}, err
	}
	if resp.StatusCode != http.StatusOK {
		return Channel{}, apiError(resp, "verify channel")
	}
	var data struct {
		Next  string `json:"nextPageToken"`
		Items []struct {
			ID      string `json:"id"`
			Snippet struct {
				Title string `json:"title"`
			} `json:"snippet"`
			ContentDetails struct {
				RelatedPlaylists struct {
					Uploads string `json:"uploads"`
				} `json:"relatedPlaylists"`
			} `json:"contentDetails"`
		} `json:"items"`
	}
	if err = decode(resp, &data); err != nil {
		return Channel{}, err
	}
	if len(data.Items) != 1 || data.Next != "" || data.Items[0].ID == "" {
		return Channel{}, ErrProtocol
	}
	i := data.Items[0]
	if c.channelID != "" && i.ID != c.channelID {
		return Channel{}, ErrOwnershipMismatch
	}
	return Channel{ID: i.ID, Title: i.Snippet.Title, UploadsPlaylist: i.ContentDetails.RelatedPlaylists.Uploads}, nil
}
