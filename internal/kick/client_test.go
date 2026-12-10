package kick

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestAppTokenAndRateLimit(t *testing.T) {
	tokens := 0
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/oauth/token" {
			tokens++
			if r.Method != "POST" || r.ParseForm() != nil || r.Form.Get("grant_type") != "client_credentials" {
				t.Error("bad token request")
			}
			fmt.Fprint(w, `{"access_token":"synthetic","expires_in":3600}`)
			return
		}
		if r.URL.Path != "/public/v1/channels" || r.Header.Get("Authorization") != "Bearer synthetic" || r.URL.Query().Get("slug") != "example" {
			t.Error("bad channel request")
			w.WriteHeader(400)
			return
		}
		calls++
		if calls == 2 {
			w.Header().Set("Retry-After", "75")
			w.WriteHeader(429)
			return
		}
		fmt.Fprint(w, `{"data":[{"broadcaster_user_id":9007199254740993,"slug":"example","stream_title":"Test","stream":{"is_live":true,"start_time":"2026-01-01T00:00:00Z"}}]}`)
	}))
	defer srv.Close()
	c, e := New(Config{ClientID: "client", ClientSecret: "synthetic", APIBase: srv.URL, TokenURL: srv.URL + "/oauth/token"})
	if e != nil {
		t.Fatal(e)
	}
	rows, e := c.Channels(context.Background(), []string{"example"})
	if e != nil || len(rows) != 1 || rows[0].BroadcasterID.String() != "9007199254740993" || rows[0].Stream.Live == nil || !*rows[0].Stream.Live {
		t.Fatalf("channel %v %v", rows, e)
	}
	_, e = c.Channels(context.Background(), []string{"example"})
	var he *HTTPError
	if !errors.As(e, &he) || he.Status != 429 || he.RetryAfter != 75*time.Second || tokens != 1 {
		t.Fatalf("rate limit %v tokens=%d", e, tokens)
	}
}

func TestChannelsObservationBoundary(t *testing.T) {
	tests := []struct {
		name    string
		body    string
		wantErr bool
		check   func(*testing.T, []Channel)
	}{
		{
			name: "explicit offline with empty timestamp",
			body: `{"data":[{"broadcaster_user_id":9007199254740993,"slug":"EXAMPLE","stream":{"is_live":false,"start_time":"","key":"secret-fixture","url":"rtmp://secret-fixture"}}]}`,
			check: func(t *testing.T, rows []Channel) {
				if len(rows) != 1 || rows[0].Slug != "example" || rows[0].BroadcasterID.String() != "9007199254740993" || rows[0].Stream == nil || rows[0].Stream.Live == nil || *rows[0].Stream.Live || !rows[0].Stream.Start.IsZero() {
					t.Fatalf("offline observation: %+v", rows)
				}
				b, err := json.Marshal(rows)
				if err != nil || strings.Contains(string(b), "secret-fixture") {
					t.Fatal("channel observation leaked private stream data")
				}
			},
		},
		{
			name: "missing status is unknown",
			body: `{"data":[{"broadcaster_user_id":1,"slug":"example","stream":{"start_time":""}},{"broadcaster_user_id":2,"slug":"second"}]}`,
			check: func(t *testing.T, rows []Channel) {
				if len(rows) != 2 || rows[0].Stream == nil || rows[0].Stream.Live != nil || rows[1].Stream != nil {
					t.Fatalf("unknown observation: %+v", rows)
				}
			},
		},
		{
			name: "empty successful list does not infer offline",
			body: `{"data":[]}`,
			check: func(t *testing.T, rows []Channel) {
				if rows == nil || len(rows) != 0 {
					t.Fatalf("unexpected rows: %+v", rows)
				}
			},
		},
		{name: "missing list", body: `{}`, wantErr: true},
		{name: "unexpected channel", body: `{"data":[{"broadcaster_user_id":1,"slug":"other","stream":{"is_live":false}}]}`, wantErr: true},
		{name: "duplicate conflicting slug", body: `{"data":[{"broadcaster_user_id":1,"slug":"example","stream":{"is_live":false}},{"broadcaster_user_id":2,"slug":"EXAMPLE","stream":{"is_live":true,"start_time":"2026-01-01T00:00:00Z"}}]}`, wantErr: true},
		{name: "duplicate broadcaster", body: `{"data":[{"broadcaster_user_id":1,"slug":"example"},{"broadcaster_user_id":1,"slug":"second"}]}`, wantErr: true},
		{name: "missing broadcaster", body: `{"data":[{"slug":"example","stream":{"is_live":false}}]}`, wantErr: true},
		{name: "quoted broadcaster invalidates entire batch", body: `{"data":[{"broadcaster_user_id":1,"slug":"example"},{"broadcaster_user_id":"2","slug":"second"}]}`, wantErr: true},
		{name: "zero broadcaster", body: `{"data":[{"broadcaster_user_id":0,"slug":"example"}]}`, wantErr: true},
		{name: "negative broadcaster", body: `{"data":[{"broadcaster_user_id":-1,"slug":"example"}]}`, wantErr: true},
		{name: "fractional broadcaster", body: `{"data":[{"broadcaster_user_id":1.5,"slug":"example"}]}`, wantErr: true},
		{name: "overflowing broadcaster", body: `{"data":[{"broadcaster_user_id":9223372036854775808,"slug":"example"}]}`, wantErr: true},
		{name: "live without start", body: `{"data":[{"broadcaster_user_id":1,"slug":"example","stream":{"is_live":true}}]}`, wantErr: true},
		{name: "live malformed start", body: `{"data":[{"broadcaster_user_id":1,"slug":"example","stream":{"is_live":true,"start_time":""}}]}`, wantErr: true},
		{name: "live future start", body: `{"data":[{"broadcaster_user_id":1,"slug":"example","stream":{"is_live":true,"start_time":"9999-01-01T00:00:00Z"}}]}`, wantErr: true},
		{name: "malformed status", body: `{"data":[{"broadcaster_user_id":1,"slug":"example","stream":{"is_live":"false"}}]}`, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/oauth/token" {
					fmt.Fprint(w, `{"access_token":"synthetic","expires_in":3600}`)
					return
				}
				if r.URL.Path != "/public/v1/channels" || r.Header.Get("Authorization") != "Bearer synthetic" || strings.Join(r.URL.Query()["slug"], ",") != "example,second" {
					t.Error("unexpected official request")
					w.WriteHeader(400)
					return
				}
				fmt.Fprint(w, tt.body)
			}))
			defer srv.Close()
			c, err := New(Config{ClientID: "client", ClientSecret: "synthetic", APIBase: srv.URL, TokenURL: srv.URL + "/oauth/token"})
			if err != nil {
				t.Fatal(err)
			}
			rows, err := c.Channels(context.Background(), []string{"Example", "second"})
			if tt.wantErr {
				if err == nil || rows != nil {
					t.Fatalf("malformed response accepted: %+v, %v", rows, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			tt.check(t, rows)
		})
	}
}

func TestChannelsRejectInvalidInputBeforeNetwork(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("invalid input reached the network")
		w.WriteHeader(400)
	}))
	defer srv.Close()
	c, err := New(Config{ClientID: "client", ClientSecret: "synthetic", APIBase: srv.URL, TokenURL: srv.URL + "/oauth/token"})
	if err != nil {
		t.Fatal(err)
	}
	for _, slugs := range [][]string{nil, {""}, {"bad/slash"}, {"example", "EXAMPLE"}, {strings.Repeat("x", 26)}, {" e"}} {
		if rows, err := c.Channels(context.Background(), slugs); err == nil || rows != nil {
			t.Fatalf("invalid input accepted: %v", slugs)
		}
	}
}
