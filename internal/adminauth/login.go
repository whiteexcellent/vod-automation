package adminauth

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"unicode/utf8"
)

// LoginJSON admits the request against the boundary and rate budget before
// reading at most MaxLoginBodyBytes+1 bytes, with no manager lock held during
// I/O. The HTTP server must still enforce read timeouts and header limits.
// Only the exact single credential field is accepted. No parser errors or
// input bytes are propagated to logs or responses.
func (m *Manager) LoginJSON(r *http.Request) (Grant, error) {
	if err := m.admitLogin(r); err != nil {
		return Grant{}, err
	}
	if r.Body == nil {
		return Grant{}, ErrUnauthorized
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, MaxLoginBodyBytes+1))
	if ctxErr := r.Context().Err(); ctxErr != nil {
		return Grant{}, ctxErr
	}
	if err != nil || len(raw) == 0 || len(raw) > MaxLoginBodyBytes || !utf8.Valid(raw) {
		return Grant{}, ErrUnauthorized
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	start, err := d.Token()
	if err != nil || start != json.Delim('{') {
		return Grant{}, ErrUnauthorized
	}
	field, err := d.Token()
	if err != nil || field != "credential" {
		return Grant{}, ErrUnauthorized
	}
	value, err := d.Token()
	credential, ok := value.(string)
	if err != nil || !ok {
		return Grant{}, ErrUnauthorized
	}
	end, err := d.Token()
	if err != nil || end != json.Delim('}') || d.Decode(new(any)) != io.EOF {
		return Grant{}, ErrUnauthorized
	}
	return m.loginAdmitted(r, credential)
}
