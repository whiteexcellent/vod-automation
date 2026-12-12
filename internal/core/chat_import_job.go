package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/chat"
	"github.com/whiteexcellent/vod-automation/internal/jobs"
)

func (s *Server) queueChatImport(w http.ResponseWriter, r *http.Request) {
	if !s.Capabilities[jobs.ChatImportKind].Available || !s.Capabilities["chat_import"].Available {
		jsonResponse(w, 422, map[string]string{"error": "Queued chat import is unavailable"})
		return
	}
	if !waveformRequestScope(r) || r.Header.Get("X-VOD-Instance-ID") != s.InstanceID {
		s.failure(w, jobs.ErrConflict)
		return
	}
	nonce := r.PathValue("nonce")
	if !localID.MatchString(nonce) || r.Header.Get("Content-Type") != "application/x-ndjson" || r.ContentLength > jobs.MaxChatArchive {
		s.failure(w, jobs.ErrInvalid)
		return
	}
	controller := http.NewResponseController(w)
	defer controller.SetReadDeadline(time.Time{})
	raw, err := io.ReadAll(&deadlineReader{reader: http.MaxBytesReader(w, r.Body, jobs.MaxChatArchive), controller: controller})
	if err != nil || chat.ValidateQueuedJSONL(r.Context(), bytes.NewReader(raw)) != nil {
		s.failure(w, jobs.ErrInvalid)
		return
	}
	j, created, err := s.Store.CreateChatImport(r.Context(), r.Header.Get("X-VOD-Data-ID"), nonce, raw)
	if err != nil {
		s.failure(w, err)
		return
	}
	if created {
		s.Bus.Publish(jobs.Event{Type: "job", ID: j.ID, State: j.State})
		jsonResponse(w, 201, j)
		return
	}
	jsonResponse(w, 200, j)
}

func (m MediaJobs) ImportChat(ctx context.Context, j jobs.Job, _ func(int) error) jobs.Outcome {
	if m.Library == nil || m.Chat == nil || j.Kind != jobs.ChatImportKind {
		return fail(jobs.ErrInvalid)
	}
	store := m.Library.Store
	raw, err := store.ReadChatImport(ctx, j)
	if err != nil || chat.ValidateQueuedJSONL(ctx, bytes.NewReader(raw)) != nil {
		return fail(jobs.ErrConflict)
	}
	result, err := m.Chat.ImportQueuedJSONL(ctx, bytes.NewReader(raw), func() error { return store.CheckLeaseChecked(ctx, j) })
	receipt, _ := json.Marshal(result)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, jobs.ErrCancelRequested) {
			return fail(context.Canceled)
		}
		return jobs.Outcome{State: jobs.NeedsReview, Result: receipt, Message: "Import interrupted. Previously accepted messages may remain. Check the archive before resubmitting."}
	}
	return jobs.Outcome{State: jobs.Succeeded, Result: receipt}
}
