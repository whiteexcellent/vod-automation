package youtube

import (
	"context"
	"crypto/sha256"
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
	token, err := c.accessToken(ctx)
	if err != nil {
		return Channel{}, err
	}
	return c.channelForBearer(ctx, token)
}

// The cached result is scoped to the exact bearer and this client. Never
// substitute a new token after checking the identity. Explicit MyChannel
// calls still force a fresh remote verification.
func (c *Client) verifyBearer(ctx context.Context, token string) error {
	digest := sha256.Sum256([]byte(token))
	c.identityMu.Lock()
	verified := c.verifiedIdentity && c.verifiedBearer == digest
	c.identityMu.Unlock()
	if verified {
		return nil
	}
	_, err := c.channelForBearer(ctx, token)
	return err
}

func (c *Client) channelForBearer(ctx context.Context, token string) (ch Channel, err error) {
	if c.channelID != "" {
		digest := sha256.Sum256([]byte(token))
		defer func() {
			c.identityMu.Lock()
			defer c.identityMu.Unlock()
			if err == nil {
				c.verifiedBearer = digest
				c.verifiedIdentity = true
			} else if c.verifiedBearer == digest {
				c.verifiedIdentity = false
			}
		}()
	}
	resp, err := c.requestWithToken(ctx, token, http.MethodGet, endpoint(c.base, "/channels", url.Values{"part": {"id,snippet,contentDetails"}, "mine": {"true"}, "maxResults": {"2"}}), nil, 0, nil)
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
