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
	Client    *kick.Client
	Channels  *jobs.Store
	Chat      *chat.Store
	Bus       *jobs.Bus
	Logger    *slog.Logger
	AfterPoll func(context.Context) error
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
		if err == nil && m.AfterPoll != nil {
			if e := m.AfterPoll(ctx); e != nil && !errors.Is(e, jobs.ErrConflict) {
				logger.Warn("Kick binding refresh failed", "error", e)
			}
		}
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
	for cursor := ""; ; {
		channels, err := m.Channels.ActiveKickChannels(ctx, cursor)
		if err != nil {
			return err
		}
		if len(channels) == 0 {
			return nil
		}
		slugs := make([]string, 0, len(channels))
		ids := make([]kick.BroadcasterID, 0, len(channels))
		bySlug := map[string]jobs.Channel{}
		byID := map[kick.BroadcasterID]jobs.Channel{}
		for _, c := range channels {
			if c.BroadcasterID == "" {
				slugs = append(slugs, c.Slug)
				bySlug[c.Slug] = c
				continue
			}
			id, e := strconv.ParseInt(c.BroadcasterID, 10, 64)
			if e != nil || id <= 0 {
				return jobs.ErrInvalid
			}
			ids = append(ids, kick.BroadcasterID(id))
			byID[kick.BroadcasterID(id)] = c
		}
		if len(slugs) > 0 {
			observed := time.Now().UTC()
			rows, e := m.Client.Channels(ctx, slugs)
			if e != nil {
				return e
			}
			received := time.Now().UTC()
			for _, row := range rows {
				if e = m.observe(ctx, bySlug[row.Slug], row, observed, received); e != nil {
					return e
				}
			}
		}
		if len(ids) > 0 {
			observed := time.Now().UTC()
			rows, e := m.Client.ChannelsByID(ctx, ids)
			if e != nil {
				return e
			}
			received := time.Now().UTC()
			for _, row := range rows {
				if e = m.observe(ctx, byID[row.BroadcasterID], row, observed, received); e != nil {
					return e
				}
			}
		}
		if m.Bus != nil {
			m.Bus.Publish(jobs.Event{Type: "refresh"})
		}
		if len(channels) < 50 {
			return nil
		}
		cursor = channels[len(channels)-1].ID
	}
}

func (m *KickMonitor) observe(ctx context.Context, registered jobs.Channel, row kick.Channel, observed, received time.Time) error {
	if registered.ID == "" {
		return jobs.ErrInvalid
	}
	if registered.BroadcasterID == "" {
		matches, err := m.Chat.StreamIdentityCompatible(ctx, registered.Slug, row.BroadcasterID.String())
		if err != nil {
			return err
		}
		if !matches {
			return nil
		}
	}
	c, err := m.Channels.BindKickObservation(ctx, registered.ID, row.BroadcasterID.String(), row.Slug, observed)
	if errors.Is(err, jobs.ErrConflict) || errors.Is(err, jobs.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	// A successful identity lookup is not necessarily an observed stream status.
	if row.Stream == nil || row.Stream.Live == nil {
		return nil
	}
	bound := observed
	if !*row.Stream.Live {
		bound = received
	}
	err = m.Chat.ObserveStream(ctx, chat.Stream{Channel: c.Slug, BroadcasterID: row.BroadcasterID.String(), Title: row.Title, StartedAt: row.Stream.Start, LastObserved: bound, ObservationStarted: observed}, *row.Stream.Live, "")
	if errors.Is(err, chat.ErrConflict) {
		return nil
	}
	return err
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
			if errors.Is(err, kick.ErrSigningKeyUnavailable) {
				var he *kick.HTTPError
				if errors.As(err, &he) && he.RetryAfter > 0 {
					w.Header().Set("Retry-After", strconv.FormatInt(int64(he.RetryAfter/time.Second)+1, 10))
				}
				http.Error(w, "Signing key temporarily unavailable", 503)
				return
			}
			http.Error(w, "Invalid webhook", 403)
			return
		}
		c, err := channels.KickChannelByBroadcaster(r.Context(), e.Subscription.BroadcasterID)
		if errors.Is(err, jobs.ErrNotFound) {
			c, err = channels.RegisteredChannel(r.Context(), "kick", strings.ToLower(e.Subscription.Channel))
		}
		if errors.Is(err, jobs.ErrNotFound) || errors.Is(err, jobs.ErrInvalid) || (err == nil && (!c.Enabled || (e.Type == "chat.message.sent" && !c.CollectChat))) {
			http.Error(w, "Channel is not configured", 403)
			return
		}
		if err != nil {
			http.Error(w, "Storage unavailable", 503)
			return
		}
		if c.BroadcasterID == "" {
			matches, checkErr := store.StreamIdentityCompatible(r.Context(), c.Slug, e.Subscription.BroadcasterID)
			if checkErr != nil {
				http.Error(w, "Storage unavailable", 503)
				return
			}
			if !matches {
				http.Error(w, "Channel identity conflict", 403)
				return
			}
		}
		c, err = channels.BindKickObservation(r.Context(), c.ID, e.Subscription.BroadcasterID, strings.ToLower(e.Subscription.Channel), e.Timestamp)
		if errors.Is(err, jobs.ErrConflict) || errors.Is(err, jobs.ErrNotFound) || errors.Is(err, jobs.ErrInvalid) {
			http.Error(w, "Channel identity conflict", 403)
			return
		}
		if err != nil {
			http.Error(w, "Storage unavailable", 503)
			return
		}
		if e.Type == "chat.message.sent" && !c.CollectChat {
			http.Error(w, "Chat collection disabled", 403)
			return
		}
		// The signature has already authenticated the configured provider slug;
		// store all historical deliveries under the original archive registration.
		e.Subscription.Channel = c.Slug
		err = applyEvent(r.Context(), store, e)
		if err != nil {
			if errors.Is(err, chat.ErrInvalid) || errors.Is(err, chat.ErrConflict) {
				http.Error(w, "Invalid or conflicting event", 400)
			} else {
				http.Error(w, "Storage unavailable", 503)
			}
			return
		}
		// The archive commit precedes candidate creation in a separate DB.
		// A duplicate signed delivery retries this idempotent local insert if
		// the jobs DB was unavailable. Polls and imports never enter here.
		if err = ensureSignedEndCandidate(r.Context(), store, channels, c, e); err != nil {
			http.Error(w, "Source candidate storage unavailable", 503)
			return
		}
		if bus != nil {
			bus.Publish(jobs.Event{Type: "refresh"})
		}
		w.WriteHeader(204)
	})
	return mux
}

func ensureSignedEndCandidate(ctx context.Context, archive *chat.Store, channels *jobs.Store, c jobs.Channel, e kick.Event) error {
	if e.Type != kick.EventLivestreamStatus {
		return nil
	}
	var payload struct {
		Live  *bool      `json:"is_live"`
		Start time.Time  `json:"started_at"`
		End   *time.Time `json:"ended_at"`
	}
	if err := json.Unmarshal(e.Body, &payload); err != nil || payload.Live == nil {
		return chat.ErrInvalid
	}
	if *payload.Live || payload.End == nil {
		return nil
	}
	matched, err := archive.MatchCompletedStream(ctx, c.Slug, c.BroadcasterID, payload.Start, *payload.End)
	if errors.Is(err, chat.ErrConflict) || errors.Is(err, chat.ErrInvalid) {
		// A valid signed observation may still be ambiguous. Keep the
		// observation without inventing an eligible source candidate.
		return nil
	}
	if err != nil {
		return err
	}
	_, _, err = channels.EnsureWorkflowCandidate(ctx, c.ID, c.BroadcasterID, matched.StartedAt, *matched.EndedAt)
	if errors.Is(err, jobs.ErrInvalid) {
		// The existing workflow policy bounds supported source intervals.
		// Do not discard a signed observation outside that eligibility bound.
		return nil
	}
	return err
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
	filter := chat.Filter{Username: r.URL.Query().Get("username"), Text: r.URL.Query().Get("text")}
	items, next, err := s.Chat.RangeFiltered(r.Context(), channel, start, end, after, limit, filter)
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
	// Validate range and filter before committing response headers.
	filter := chat.Filter{Username: r.URL.Query().Get("username"), Text: r.URL.Query().Get("text")}
	if _, _, err = s.Chat.RangeFiltered(r.Context(), channel, start, end, chat.Cursor{}, 1, filter); err != nil {
		s.failure(w, chatError(err))
		return
	}
	w.Header().Set("Content-Type", "application/x-ndjson")
	w.Header().Set("Content-Disposition", "attachment; filename=chat.jsonl")
	if err = s.Chat.ExportJSONLFiltered(r.Context(), w, channel, start, end, filter); err != nil {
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
	type observation struct {
		chat.Stream
		Candidate *jobs.WorkflowCandidate `json:"workflow_candidate,omitempty"`
	}
	items := make([]observation, 0, len(rows))
	registrations := map[string]jobs.Channel{}
	for _, row := range rows {
		item := observation{Stream: row}
		if row.EndedAt != nil && row.EndSource == "signed_webhook" && s.Store != nil {
			c, known := registrations[row.Channel]
			if !known {
				c, err = s.Store.RegisteredChannel(r.Context(), "kick", row.Channel)
				if err != nil && !errors.Is(err, jobs.ErrNotFound) {
					s.failure(w, err)
					return
				}
				registrations[row.Channel] = c
			}
			if c.ID != "" {
				candidate, e := s.Store.WorkflowCandidateByInterval(r.Context(), c.ID, row.BroadcasterID, row.StartedAt, *row.EndedAt)
				if e == nil {
					_, evidenceErr := s.Chat.MatchCompletedStream(r.Context(), row.Channel, row.BroadcasterID, row.StartedAt, *row.EndedAt)
					if evidenceErr != nil && !errors.Is(evidenceErr, chat.ErrConflict) && !errors.Is(evidenceErr, chat.ErrInvalid) {
						s.failure(w, evidenceErr)
						return
					}
					if evidenceErr != nil || c.BroadcasterID != row.BroadcasterID {
						candidate.State = jobs.WorkflowCandidateReview
					}
					item.Candidate = &candidate
				} else if !errors.Is(e, jobs.ErrNotFound) && !errors.Is(e, jobs.ErrInvalid) {
					s.failure(w, e)
					return
				}
			}
		}
		items = append(items, item)
	}
	jsonResponse(w, 200, map[string]any{"items": items})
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
