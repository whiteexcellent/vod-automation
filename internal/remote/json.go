package remote

import (
	"bytes"
	"encoding/json"
	"io"
	"unicode/utf8"
)

// validateJSON accepts a single JSON object, rejects duplicate keys, bounds
// nesting, and optionally enforces the exact top-level field names.
func validateJSON(raw []byte, fields map[string]bool) error {
	if len(raw) == 0 || !utf8.Valid(raw) {
		return ErrInvalid
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	t, err := d.Token()
	if err != nil || t != json.Delim('{') {
		return ErrInvalid
	}
	if err = object(d, 0, fields); err != nil {
		return err
	}
	if _, err = d.Token(); err != io.EOF {
		return ErrInvalid
	}
	return nil
}
func object(d *json.Decoder, depth int, fields map[string]bool) error {
	if depth > 32 {
		return ErrInvalid
	}
	seen := map[string]bool{}
	for d.More() {
		t, e := d.Token()
		if e != nil {
			return ErrInvalid
		}
		k, ok := t.(string)
		if !ok || seen[k] || (fields != nil && !fields[k]) {
			return ErrInvalid
		}
		seen[k] = true
		if e = value(d, depth+1); e != nil {
			return e
		}
	}
	t, e := d.Token()
	if e != nil || t != json.Delim('}') {
		return ErrInvalid
	}
	return nil
}
func value(d *json.Decoder, depth int) error {
	if depth > 32 {
		return ErrInvalid
	}
	t, e := d.Token()
	if e != nil {
		return ErrInvalid
	}
	switch t {
	case json.Delim('{'):
		return object(d, depth, nil)
	case json.Delim('['):
		for d.More() {
			if e = value(d, depth+1); e != nil {
				return e
			}
		}
		t, e = d.Token()
		if e != nil || t != json.Delim(']') {
			return ErrInvalid
		}
	}
	return nil
}

func decode(raw []byte, dst any, keys ...string) error {
	fields := make(map[string]bool, len(keys))
	for _, k := range keys {
		fields[k] = true
	}
	if err := validateJSON(raw, fields); err != nil {
		return err
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		return ErrInvalid
	}
	return nil
}
