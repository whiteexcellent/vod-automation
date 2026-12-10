package youtube

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"strings"
)

const MaxDesktopClientJSON = 16 << 10

var ErrInvalidDesktopClient = errors.New("youtube: expected a Google Desktop OAuth client JSON file")

var googleDesktopClientID = regexp.MustCompile(`^[A-Za-z0-9_-]+\.apps\.googleusercontent\.com$`)

// DesktopClient contains only credentials used with the app's fixed Google
// endpoints. Never serialize it to a response or write it to ordinary storage.
type DesktopClient struct {
	ClientID     string `json:"-"`
	ClientSecret string `json:"-"`
}

func (DesktopClient) String() string   { return "youtube.DesktopClient{redacted}" }
func (DesktopClient) GoString() string { return "youtube.DesktopClient{redacted}" }

// ValidateDesktopClient validates the same credential shape for both manual
// entry and imported installed-client JSON. The ID alone cannot establish the
// Google client type: successful loopback authorization is still required.
func ValidateDesktopClient(clientID, clientSecret string) (DesktopClient, error) {
	if len(clientID) > 512 || !googleDesktopClientID.MatchString(clientID) || len(clientSecret) == 0 || len(clientSecret) > 512 || strings.IndexFunc(clientSecret, func(r rune) bool { return r <= ' ' || r > '~' }) >= 0 {
		return DesktopClient{}, ErrInvalidDesktopClient
	}
	return DesktopClient{ClientID: clientID, ClientSecret: clientSecret}, nil
}

// Reject duplicate object keys rather than silently choosing the last value of
// an ambiguous credentials file. Field names are exact, as exported by Google.
func desktopObject(data []byte) (map[string]json.RawMessage, error) {
	d := json.NewDecoder(bytes.NewReader(data))
	first, err := d.Token()
	if err != nil || first != json.Delim('{') {
		return nil, ErrInvalidDesktopClient
	}
	fields := make(map[string]json.RawMessage)
	for d.More() {
		token, e := d.Token()
		key, ok := token.(string)
		if e != nil || !ok || fields[key] != nil {
			return nil, ErrInvalidDesktopClient
		}
		var raw json.RawMessage
		if d.Decode(&raw) != nil {
			return nil, ErrInvalidDesktopClient
		}
		fields[key] = raw
	}
	last, err := d.Token()
	if err != nil || last != json.Delim('}') {
		return nil, ErrInvalidDesktopClient
	}
	if _, err = d.Token(); err != io.EOF {
		return nil, ErrInvalidDesktopClient
	}
	return fields, nil
}

// ParseDesktopClientJSON accepts Google's installed-client envelope. Web,
// service-account and token files are not desktop credentials. Other fields
// in the installed object (including all URLs) are intentionally ignored:
// our PKCE/loopback flow always uses the application's fixed Google endpoints.
func ParseDesktopClientJSON(data []byte) (DesktopClient, error) {
	if len(data) == 0 || len(data) > MaxDesktopClientJSON {
		return DesktopClient{}, ErrInvalidDesktopClient
	}
	envelope, err := desktopObject(data)
	if err != nil || len(envelope) != 1 || len(envelope["installed"]) == 0 {
		return DesktopClient{}, ErrInvalidDesktopClient
	}
	installed, err := desktopObject(envelope["installed"])
	if err != nil {
		return DesktopClient{}, ErrInvalidDesktopClient
	}
	var id, secret string
	if json.Unmarshal(installed["client_id"], &id) != nil || json.Unmarshal(installed["client_secret"], &secret) != nil {
		return DesktopClient{}, ErrInvalidDesktopClient
	}
	return ValidateDesktopClient(id, secret)
}
