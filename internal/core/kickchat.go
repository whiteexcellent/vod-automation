package core

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/chat"
	"github.com/whiteexcellent/vod-automation/internal/jobs"
	"github.com/whiteexcellent/vod-automation/internal/kick"
)

type KickMonitor struct {
	Client   *kick.Client
	Channels *jobs.Store
	Chat     *chat.Store
	Bus      *jobs.Bus
	Logger   *slog.Logger
}

func (m *KickMonitor) Run(ctx context.Context) {
	logger := m.Logger
	if logger == nil {
		logger = slog.Default()
	}
	delay := time.Duration(0)
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
		err := m.poll(ctx)
		delay = 60 * time.Second
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			logger.Warn("Kick status poll failed", "error", err)
			var he *kick.HTTPError
			if errors.As(err, &he) {
				if he.RetryAfter > delay {
					delay = he.RetryAfter
				}
				if he.Status == 401 || he.Status == 403 {
					if delay < 5*time.Minute {
						delay = 5 * time.Minute
					}
				}
			}
		}
	}
}
func (m *KickMonitor) poll(ctx context.Context) error {
	channels, err := m.Channels.Channels(ctx)
	if err != nil {
		return err
	}
	for start := 0; start < len(channels); start += 50 {
		end := min(start+50, len(channels))
		slugs := make([]string, 0, end-start)
		allowed := map[string]bool{}
		for _, c := range channels[start:end] {
			if c.Platform == "kick" {
				slugs = append(slugs, c.Slug)
				allowed[c.Slug] = true
			}
		}
		if len(slugs) == 0 {
			continue
		}
		result, err := m.Client.Channels(ctx, slugs)
		if err != nil {
			return err
		}
		observed := time.Now().UTC()
		for _, c := range result {
			// Missing channel rows or missing stream flags are unknown, not offline.
			if !allowed[strings.ToLower(c.Slug)] || c.Stream == nil || c.Stream.Live == nil {
				continue
			}
			item := chat.Stream{Channel: strings.ToLower(c.Slug), BroadcasterID: c.BroadcasterID.String(), Title: c.Title, StartedAt: c.Stream.Start, LastObserved: observed}
			if err = m.Chat.ObserveStream(ctx, item, *c.Stream.Live, ""); err != nil {
				return err
			}
		}
		m.Bus.Publish(jobs.Event{Type: "refresh"})
	}
	return nil
}

// WebhookHandler is served only on a separately configured listener. The
// management API is never exposed by the webhook server.
func WebhookHandler(verifier *kick.Verifier, store *chat.Store, channels *jobs.Store, bus *jobs.Bus) http.Handler {
	mux := http.NewServeMux()
	slots := make(chan struct{}, 8)
	mux.HandleFunc("POST /webhooks/kick", func(w http.ResponseWriter, r *http.Request) {
		select {
		case slots <- struct{}{}:
			defer func() { <-slots }()
		default:
			http.Error(w, "Busy", 503)
			return
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 256<<10))
		if err != nil {
			http.Error(w, "Invalid body", 400)
			return
		}
		e, err := verifier.Verify(r.Context(), r.Header, body, time.Now())
		if err != nil {
			http.Error(w, "Invalid webhook", 403)
			return
		}
		list, err := channels.Channels(r.Context())
		if err != nil {
			http.Error(w, "Storage unavailable", 503)
			return
		}
		allowed := false
		for _, c := range list {
			if c.Platform == "kick" && c.Slug == strings.ToLower(e.Subscription.Channel) {
				allowed = true
				break
			}
		}
		if !allowed {
			http.Error(w, "Channel is not configured", 403)
			return
		}
		err = applyEvent(r.Context(), store, e)
		if err != nil {
			if errors.Is(err, chat.ErrInvalid) || errors.Is(err, chat.ErrConflict) {
				http.Error(w, "Invalid or conflicting event", 400)
			} else {
				http.Error(w, "Storage unavailable", 503)
			}
			return
		}
		bus.Publish(jobs.Event{Type: "refresh"})
		w.WriteHeader(204)
	})
	return mux
}
func applyEvent(ctx context.Context, store *chat.Store, e kick.Event) error {
	switch e.Type {
	case "chat.message.sent":
		var payload struct {
			ID     string `json:"message_id"`
			Sender struct {
				ID       json.Number `json:"user_id"`
				Username string      `json:"username"`
				Identity struct {
					Color  string          `json:"username_color"`
					Badges json.RawMessage `json:"badges"`
				} `json:"identity"`
			} `json:"sender"`
			Content   string          `json:"content"`
			Emotes    json.RawMessage `json:"emotes"`
			CreatedAt time.Time       `json:"created_at"`
		}
		if err := json.Unmarshal(e.Body, &payload); err != nil {
			return chat.ErrInvalid
		}
		if payload.CreatedAt.After(e.Timestamp.Add(2 * time.Minute)) {
			return chat.ErrInvalid
		}
		_, err := store.Append(ctx, chat.Message{Channel: e.Subscription.Channel, ID: payload.ID, EventID: e.ID, UserID: payload.Sender.ID.String(), Username: payload.Sender.Username, Content: payload.Content, Timestamp: payload.CreatedAt, Color: payload.Sender.Identity.Color, Badges: payload.Sender.Identity.Badges, Emotes: payload.Emotes, Source: "official_webhook"})
		return err
	case "livestream.status.updated":
		var payload struct {
			Live      *bool      `json:"is_live"`
			Title     string     `json:"title"`
			StartedAt time.Time  `json:"started_at"`
			EndedAt   *time.Time `json:"ended_at"`
		}
		if err := json.Unmarshal(e.Body, &payload); err != nil || payload.Live == nil || payload.StartedAt.IsZero() || (*payload.Live && payload.EndedAt != nil) || (!*payload.Live && payload.EndedAt == nil) {
			return chat.ErrInvalid
		}
		return store.ObserveStream(ctx, chat.Stream{Channel: e.Subscription.Channel, BroadcasterID: e.Subscription.BroadcasterID, Title: payload.Title, StartedAt: payload.StartedAt, EndedAt: payload.EndedAt, EndSource: "signed_webhook", LastObserved: e.Timestamp}, *payload.Live, e.ID)
	default:
		return chat.ErrInvalid
	}
}

func chatRange(r *http.Request) (string, time.Time, time.Time, error) {
	q := r.URL.Query()
	channel := strings.ToLower(q.Get("channel"))
	start, e1 := time.Parse(time.RFC3339Nano, q.Get("start"))
	end, e2 := time.Parse(time.RFC3339Nano, q.Get("end"))
	if channel == "" || e1 != nil || e2 != nil || !end.After(start) || end.Sub(start) > 31*24*time.Hour {
		return "", time.Time{}, time.Time{}, jobs.ErrInvalid
	}
	return channel, start, end, nil
}
func (s *Server) chatMessages(w http.ResponseWriter, r *http.Request) {
	channel, start, end, err := chatRange(r)
	if err != nil {
		s.failure(w, err)
		return
	}
	var after chat.Cursor
	after.ID = r.URL.Query().Get("after_id")
	if raw := r.URL.Query().Get("after_ms"); raw != "" {
		after.TimestampMS, err = strconv.ParseInt(raw, 10, 64)
		if err != nil {
			s.failure(w, jobs.ErrInvalid)
			return
		}
	}
	_, limit, err := pagination(r, 100, 500)
	if err != nil {
		s.failure(w, err)
		return
	}
	items, next, err := s.Chat.Range(r.Context(), channel, start, end, after, limit)
	if err != nil {
		s.failure(w, chatError(err))
		return
	}
	jsonResponse(w, 200, map[string]any{"items": items, "next_cursor": next})
}
func (s *Server) chatCoverage(w http.ResponseWriter, r *http.Request) {
	channel, start, end, err := chatRange(r)
	if err != nil {
		s.failure(w, err)
		return
	}
	c, err := s.Chat.Coverage(r.Context(), channel, start, end)
	if err != nil {
		s.failure(w, chatError(err))
		return
	}
	jsonResponse(w, 200, c)
}
func (s *Server) chatImport(w http.ResponseWriter, r *http.Request) {
	kind := r.Header.Get("Content-Type")
	if kind != "application/x-ndjson" && kind != "application/jsonl" {
		s.failure(w, jobs.ErrInvalid)
		return
	}
	body := http.MaxBytesReader(w, r.Body, 128<<20)
	controller := http.NewResponseController(w)
	result, err := s.Chat.ImportJSONL(r.Context(), &deadlineReader{reader: body, controller: controller})
	_ = controller.SetReadDeadline(time.Time{})
	if err != nil {
		jsonResponse(w, 400, map[string]any{"error": "Import stopped; earlier accepted lines remain saved. Retry safely after fixing the reported line.", "result": result})
		return
	}
	jsonResponse(w, 200, result)
}
func (s *Server) chatExport(w http.ResponseWriter, r *http.Request) {
	channel, start, end, err := chatRange(r)
	if err != nil {
		s.failure(w, err)
		return
	}
	// Validate range before committing response headers.
	if _, _, err = s.Chat.Range(r.Context(), channel, start, end, chat.Cursor{}, 1); err != nil {
		s.failure(w, chatError(err))
		return
	}
	w.Header().Set("Content-Type", "application/x-ndjson")
	w.Header().Set("Content-Disposition", "attachment; filename=chat.jsonl")
	if err = s.Chat.ExportJSONL(r.Context(), w, channel, start, end); err != nil {
		s.Logger.Warn("chat export interrupted", "error", err)
		// Abort so clients cannot mistake a partial successful response for a complete export.
		panic(http.ErrAbortHandler)
	}
}
func (s *Server) streams(w http.ResponseWriter, r *http.Request) {
	_, limit, err := pagination(r, 50, 200)
	if err != nil {
		s.failure(w, err)
		return
	}
	rows, err := s.Chat.Streams(r.Context(), strings.ToLower(r.URL.Query().Get("channel")), limit)
	if err != nil {
		s.failure(w, chatError(err))
		return
	}
	jsonResponse(w, 200, map[string]any{"items": rows})
}
func chatError(err error) error {
	if errors.Is(err, chat.ErrInvalid) {
		return jobs.ErrInvalid
	}
	if errors.Is(err, chat.ErrConflict) {
		return jobs.ErrConflict
	}
	return err
}
