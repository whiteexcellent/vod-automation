package youtube

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
)

func TestParseDesktopClientJSON(t *testing.T) {
	const id = "1234567890-example.apps.googleusercontent.com"
	const secret = "test-only-client-secret"
	data := `{"installed":{"client_id":"` + id + `","client_secret":"` + secret + `","project_id":"fake-project","redirect_uris":["http://localhost"],"auth_uri":"https://accounts.google.com/o/oauth2/auth","token_uri":"https://oauth2.googleapis.com/token"}}`
	c, err := ParseDesktopClientJSON([]byte(data))
	if err != nil || c.ClientID != id || c.ClientSecret != secret {
		t.Fatal("official installed envelope was not imported")
	}
	// Imported URLs do not determine the authorization or token endpoint.
	withForeignURL := strings.ReplaceAll(data, "https://oauth2.googleapis.com/token", "https://example.invalid/token")
	other, err := ParseDesktopClientJSON([]byte(withForeignURL))
	if err != nil || other != c {
		t.Fatal("non-credential fields changed the imported client")
	}
	encoded, err := json.Marshal(c)
	if err != nil || string(encoded) != "{}" || strings.Contains(fmt.Sprintf("%+v %#v", c, c), secret) {
		t.Fatal("credentials should not be serialized or printed")
	}
	for name, invalid := range map[string]string{
		"web":                  strings.Replace(data, `"installed"`, `"web"`, 1),
		"mixed":                strings.TrimSuffix(data, "}") + `,"web":{}}`,
		"service account":      `{"type":"service_account","private_key":"test-only"}`,
		"token":                `{"access_token":"test-only"}`,
		"wrong ID":             strings.Replace(data, id, "invalid", 1),
		"missing secret":       `{"installed":{"client_id":"` + id + `"}}`,
		"wrong secret type":    `{"installed":{"client_id":"` + id + `","client_secret":7}}`,
		"duplicate installed":  strings.TrimSuffix(data, "}") + `,"installed":{}}`,
		"duplicate client ID":  strings.Replace(data, `"client_id":`, `"client_id":"ambiguous", "client_id":`, 1),
		"duplicate secret":     strings.Replace(data, `"client_secret":`, `"client_secret":"ambiguous", "client_secret":`, 1),
		"wrong case":           strings.Replace(data, `"client_id":`, `"Client_ID":`, 1),
		"whitespace in secret": strings.Replace(data, secret, `abc\nxyz`, 1),
		"empty":                "",
		"null":                 `null`,
		"malformed":            data + `{}`,
		"oversized":            data + strings.Repeat(" ", MaxDesktopClientJSON),
	} {
		t.Run(name, func(t *testing.T) {
			if got, e := ParseDesktopClientJSON([]byte(invalid)); !errors.Is(e, ErrInvalidDesktopClient) || got != (DesktopClient{}) {
				t.Fatal("invalid desktop credential file accepted")
			}
		})
	}
}

func TestValidateManualDesktopClient(t *testing.T) {
	id, secret := "1234567890-example.apps.googleusercontent.com", "test-only-secret"
	got, err := ValidateDesktopClient(id, secret)
	if err != nil || got.ClientID != id || got.ClientSecret != secret {
		t.Fatal("valid manual client rejected")
	}
	for _, pair := range [][2]string{{"invalid", secret}, {id, ""}, {id, "x\ny"}, {id, "x y"}, {id, strings.Repeat("x", 513)}, {" " + id, secret}, {id, "密"}} {
		if got, err := ValidateDesktopClient(pair[0], pair[1]); !errors.Is(err, ErrInvalidDesktopClient) || got != (DesktopClient{}) {
			t.Fatal("invalid manual credential accepted")
		}
	}
}
