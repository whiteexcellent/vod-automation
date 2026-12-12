package kick

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const subscriptionFixtureApp = "fixture-app"
const subscriptionFixtureID BroadcasterID = 9007199254740993

func subscriptionFixtureBinding() SubscriptionBinding {
	return SubscriptionBinding{AppID: subscriptionFixtureApp, BroadcasterID: subscriptionFixtureID, Event: EventChatMessage, Version: 1}
}

func subscriptionFixtureRow(id, event string, version int) RemoteSubscription {
	b := subscriptionFixtureBinding()
	b.Event, b.Version = event, version
	return RemoteSubscription{SubscriptionBinding: b, ID: id, Method: "webhook"}
}

func subscriptionFixtureClient(t *testing.T, introspect string, api http.HandlerFunc) *Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth/token":
			if r.Method != http.MethodPost || r.ParseForm() != nil || r.Form.Get("grant_type") != "client_credentials" || r.Form.Get("scope") != "" || r.Form.Get("client_id") != "fixture-client" {
				t.Error("unexpected token request")
				w.WriteHeader(400)
				return
			}
			fmt.Fprint(w, `{"access_token":"fixture-token","expires_in":3600}`)
		case "/oauth/token/introspect":
			if r.Method != http.MethodPost || r.Header.Get("Authorization") != "Bearer fixture-token" {
				t.Error("unexpected introspection request")
				w.WriteHeader(400)
				return
			}
			if introspect == "" {
				fmt.Fprintf(w, `{"data":{"active":true,"client_id":"fixture-client","token_type":"app","exp":%d}}`, time.Now().Add(time.Hour).Unix())
			} else {
				fmt.Fprint(w, introspect)
			}
		case subscriptionPath:
			if r.Header.Get("Authorization") != "Bearer fixture-token" {
				t.Error("unexpected subscription token")
				w.WriteHeader(401)
				return
			}
			api(w, r)
		default:
			t.Errorf("unexpected request path %s", r.URL.Path)
			w.WriteHeader(400)
		}
	}))
	t.Cleanup(srv.Close)
	c, err := New(Config{ClientID: "fixture-client", ClientSecret: "fixture-secret", SubscriptionAppID: subscriptionFixtureApp, APIBase: srv.URL, TokenURL: srv.URL + "/oauth/token"})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestP0KickSubscriptionReadOnlyPlanAndExactMutation(t *testing.T) {
	ctx := context.Background()
	b := subscriptionFixtureBinding()
	rows := []RemoteSubscription{subscriptionFixtureRow("live-id", EventLivestreamStatus, 1)}
	writes := 0
	auths := 0
	authorizer := func(_ context.Context, a SubscriptionAction) error {
		auths++
		if a.Binding != b || (a.Kind != "create" && a.Kind != "delete") || (a.Kind == "delete" && a.SubscriptionID != "chat-id") {
			t.Fatalf("wrong authorized action %+v", a)
		}
		return nil
	}
	c := subscriptionFixtureClient(t, "", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			if r.URL.Query().Get("broadcaster_user_id") != subscriptionFixtureID.String() || len(r.URL.Query()) != 1 {
				t.Error("unsafe list filter")
			}
			json.NewEncoder(w).Encode(map[string]any{"data": rows})
		case http.MethodPost:
			writes++
			var body struct {
				ID     BroadcasterID `json:"broadcaster_user_id"`
				Events []struct {
					Name    string `json:"name"`
					Version int    `json:"version"`
				} `json:"events"`
				Method string `json:"method"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.ID != b.BroadcasterID || len(body.Events) != 1 || body.Events[0].Name != b.Event || body.Events[0].Version != 1 || body.Method != "webhook" || auths != writes {
				t.Error("unexpected mutation request")
			}
			rows = append(rows, subscriptionFixtureRow("chat-id", EventChatMessage, 1))
			fmt.Fprint(w, `{"data":[{"name":"chat.message.sent","version":1,"subscription_id":"chat-id"}]}`)
		case http.MethodDelete:
			writes++
			if r.URL.Query().Get("id") != "chat-id" || len(r.URL.Query()) != 1 || auths != writes {
				t.Error("unexpected delete")
			}
			rows = rows[:1]
			w.WriteHeader(204)
		default:
			t.Error("unexpected method")
			w.WriteHeader(400)
		}
	})
	p, err := c.PlanSubscription(ctx, b)
	if err != nil || p.State != SubscriptionMissing || writes != 0 || auths != 0 {
		t.Fatalf("read-only plan %+v %v", p, err)
	}
	if _, err := c.CreateSubscription(ctx, b, nil); !errors.Is(err, ErrSubscriptionAuthorization) || writes != 0 {
		t.Fatalf("unauthorized create %v", err)
	}
	if _, err := c.CreateSubscription(ctx, b, func(context.Context, SubscriptionAction) error { return errors.New("deny") }); !errors.Is(err, ErrSubscriptionAuthorization) || writes != 0 {
		t.Fatalf("denied create %v", err)
	}
	receipt, err := c.CreateSubscription(ctx, b, authorizer)
	if err != nil || receipt.SubscriptionID != "chat-id" || receipt.Action.Kind != "create" || writes != 1 {
		t.Fatalf("create receipt %+v %v", receipt, err)
	}
	p, err = c.PlanSubscription(ctx, b)
	if err != nil || p.State != SubscriptionPresent || len(p.Matches) != 1 || p.Matches[0].ID != receipt.SubscriptionID {
		t.Fatalf("reconciliation %+v %v", p, err)
	}
	if _, err := c.CreateSubscription(ctx, b, authorizer); !errors.Is(err, ErrSubscriptionConflict) || writes != 1 {
		t.Fatalf("duplicate create %v", err)
	}
	if _, err := c.DeleteSubscription(ctx, b, "live-id", authorizer); !errors.Is(err, ErrSubscriptionConflict) || writes != 1 {
		t.Fatalf("cross-event deletion %v", err)
	}
	if _, err := c.DeleteSubscription(ctx, b, "chat-id", nil); !errors.Is(err, ErrSubscriptionAuthorization) || writes != 1 {
		t.Fatalf("unauthorized delete %v", err)
	}
	receipt, err = c.DeleteSubscription(ctx, b, "chat-id", authorizer)
	if err != nil || receipt.SubscriptionID != "chat-id" || receipt.Action.Kind != "delete" || writes != 2 {
		t.Fatalf("delete receipt %+v %v", receipt, err)
	}
	p, err = c.PlanSubscription(ctx, b)
	if err != nil || p.State != SubscriptionMissing || auths != 2 || writes != 2 {
		t.Fatalf("post-delete plan %+v %v", p, err)
	}
	if _, err := c.DeleteSubscription(ctx, b, "chat-id", authorizer); !errors.Is(err, ErrSubscriptionConflict) || writes != 2 {
		t.Fatalf("absent deletion falsely acknowledged %v", err)
	}
}

func TestP0KickSubscriptionRejectsIncompleteAndConflictingLists(t *testing.T) {
	row := subscriptionFixtureRow("chat-id", EventChatMessage, 1)
	rowJSON, _ := json.Marshal(row)
	for _, tc := range []struct {
		name, body string
		status     int
	}{
		{"missing", `{}`, 200},
		{"null", `{"data":null}`, 200},
		{"partial status", `{"data":[]}`, 206},
		{"pagination", `{"data":[],"pagination":{"cursor":"next"}}`, 200},
		{"cursor", `{"data":[],"next_cursor":"next"}`, 200},
		{"trailing garbage", `{"data":[]}{}`, 200},
		{"wrong app", `{"data":[` + strings.Replace(string(rowJSON), subscriptionFixtureApp, "other-app", 1) + `]}`, 200},
		{"wrong channel", `{"data":[` + strings.Replace(string(rowJSON), subscriptionFixtureID.String(), "123", 1) + `]}`, 200},
		{"quoted channel", `{"data":[` + strings.Replace(string(rowJSON), subscriptionFixtureID.String(), `"`+subscriptionFixtureID.String()+`"`, 1) + `]}`, 200},
		{"duplicate id", `{"data":[` + string(rowJSON) + "," + string(rowJSON) + `]}`, 200},
		{"oversized", `{"data":[],"padding":"` + strings.Repeat("x", 2<<20) + `"}`, 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := subscriptionFixtureClient(t, "", func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet {
					t.Error("invalid observation reached mutation")
				}
				w.WriteHeader(tc.status)
				fmt.Fprint(w, tc.body)
			})
			if p, err := c.PlanSubscription(context.Background(), subscriptionFixtureBinding()); err == nil {
				t.Fatalf("invalid plan accepted %+v", p)
			}
		})
	}
	for _, rows := range [][]RemoteSubscription{
		{subscriptionFixtureRow("chat-id", EventChatMessage, 2)},
		{subscriptionFixtureRow("chat-id", EventChatMessage, 1), subscriptionFixtureRow("duplicate", EventChatMessage, 1)},
		{{SubscriptionBinding: subscriptionFixtureBinding(), ID: "chat-id", Method: "unknown"}},
	} {
		c := subscriptionFixtureClient(t, "", func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet {
				t.Error("conflicting plan reached mutation")
			}
			json.NewEncoder(w).Encode(map[string]any{"data": rows})
		})
		p, err := c.PlanSubscription(context.Background(), subscriptionFixtureBinding())
		if err != nil || p.State != SubscriptionConflict {
			t.Fatalf("expected conflict %+v %v", p, err)
		}
		if _, err := c.CreateSubscription(context.Background(), subscriptionFixtureBinding(), func(context.Context, SubscriptionAction) error {
			t.Fatal("conflicting plan reached authorization")
			return nil
		}); !errors.Is(err, ErrSubscriptionConflict) {
			t.Fatalf("conflict %v", err)
		}
	}
}

func TestP0KickSubscriptionAuthAndAmbiguousEffects(t *testing.T) {
	for _, introspect := range []string{
		`{"data":{"active":false}}`,
		fmt.Sprintf(`{"data":{"active":true,"client_id":"other","token_type":"app","exp":%d}}`, time.Now().Add(time.Hour).Unix()),
		fmt.Sprintf(`{"data":{"active":true,"client_id":"fixture-client","token_type":"user","scope":"events:subscribe","exp":%d}}`, time.Now().Add(time.Hour).Unix()),
		`{"data":{"active":true,"client_id":"fixture-client","token_type":"app","exp":1}}`,
	} {
		c := subscriptionFixtureClient(t, introspect, func(w http.ResponseWriter, r *http.Request) {
			t.Error("unverified token reached subscription endpoint")
		})
		if _, err := c.PlanSubscription(context.Background(), subscriptionFixtureBinding()); !errors.Is(err, ErrSubscriptionAuthorization) {
			t.Fatalf("auth mismatch accepted %v", err)
		}
	}
	for _, tc := range []struct {
		name, body string
		status     int
	}{
		{"partial", `{"data":[]}`, 200},
		{"per-event error", `{"data":[{"name":"chat.message.sent","version":1,"error":"secret-fixture"}]}`, 200},
		{"contradictory receipt", `{"data":[{"name":"chat.message.sent","version":1,"subscription_id":"new-id","error":"secret-fixture"}]}`, 200},
		{"unexpected event", `{"data":[{"name":"livestream.status.updated","version":1,"subscription_id":"new-id"}]}`, 200},
		{"unexpected version", `{"data":[{"name":"chat.message.sent","version":2,"subscription_id":"new-id"}]}`, 200},
		{"malformed", `{"data":[`, 200},
		{"unknown success", `{"data":[{"name":"chat.message.sent","version":1,"subscription_id":"new-id"}]}`, 202},
		{"denial", "secret-fixture", 403},
		{"rate limit", "secret-fixture", 429},
		{"unavailable", "secret-fixture", 503},
		{"connection dropped", "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var writeCount atomic.Int32
			c := subscriptionFixtureClient(t, "", func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet {
					fmt.Fprint(w, `{"data":[]}`)
					return
				}
				writeCount.Add(1)
				if tc.status == 0 {
					hijacked, _, err := w.(http.Hijacker).Hijack()
					if err != nil {
						t.Error(err)
						return
					}
					hijacked.Close()
					return
				}
				w.Header().Set("Retry-After", "73")
				w.WriteHeader(tc.status)
				fmt.Fprint(w, tc.body)
			})
			receipt, err := c.CreateSubscription(context.Background(), subscriptionFixtureBinding(), func(context.Context, SubscriptionAction) error { return nil })
			if writes := writeCount.Load(); !errors.Is(err, ErrSubscriptionOutcomeUnknown) || receipt.SubscriptionID != "" || writes != 1 || strings.Contains(err.Error(), "secret-fixture") {
				t.Fatalf("unsafe ambiguous result %+v %v writes=%d", receipt, err, writes)
			}
			if tc.status >= 400 {
				var he *HTTPError
				if !errors.As(err, &he) || he.Status != tc.status || he.RetryAfter != 73*time.Second {
					t.Fatalf("lost HTTP/retry metadata %v", err)
				}
			}
			p, err := c.PlanSubscription(context.Background(), subscriptionFixtureBinding())
			if writes := writeCount.Load(); err != nil || p.State != SubscriptionMissing || writes != 1 {
				t.Fatalf("read-only recovery %+v %v writes=%d", p, err, writes)
			}
		})
	}
}

func TestP0KickSubscriptionDeleteAmbiguousAndReadRateLimit(t *testing.T) {
	for _, status := range []int{200, 404, 503} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			writes := 0
			c := subscriptionFixtureClient(t, "", func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet {
					json.NewEncoder(w).Encode(map[string]any{"data": []RemoteSubscription{subscriptionFixtureRow("chat-id", EventChatMessage, 1)}})
					return
				}
				writes++
				w.WriteHeader(status)
			})
			if receipt, err := c.DeleteSubscription(context.Background(), subscriptionFixtureBinding(), "chat-id", func(context.Context, SubscriptionAction) error { return nil }); !errors.Is(err, ErrSubscriptionOutcomeUnknown) || receipt.SubscriptionID != "" || writes != 1 {
				t.Fatalf("ambiguous delete %+v %v %d", receipt, err, writes)
			}
		})
	}
	c := subscriptionFixtureClient(t, "", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", time.Now().Add(time.Minute).UTC().Format(http.TimeFormat))
		w.WriteHeader(429)
	})
	_, err := c.CreateSubscription(context.Background(), subscriptionFixtureBinding(), func(context.Context, SubscriptionAction) error {
		t.Fatal("rate-limited preflight reached authorization")
		return nil
	})
	var he *HTTPError
	if !errors.As(err, &he) || he.Status != 429 || he.RetryAfter < 55*time.Second || errors.Is(err, ErrSubscriptionOutcomeUnknown) {
		t.Fatalf("rate-limited preflight misclassified %v", err)
	}
}
