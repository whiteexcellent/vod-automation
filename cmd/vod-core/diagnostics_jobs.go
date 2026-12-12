package main

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/diagnostics"
	"github.com/whiteexcellent/vod-automation/internal/jobs"
)

func (d *diagnosticsRuntime) RecordCorrelated(op diagnostics.Operation, code diagnostics.Code, correlation diagnostics.Correlation) {
	if d == nil || correlation == (diagnostics.Correlation{}) {
		return
	}
	d.mu.RLock()
	defer d.mu.RUnlock()
	if !d.trustedLocked() {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer cancel()
	if err := d.History.Record(ctx, op, code, correlation); err != nil {
		return
	}
	_ = d.Log.Record(op, code, correlation)
}

// guardHandler keeps the private history database alive for the full bounded
// support-report request. Close takes the write lock and therefore cannot race
// an in-flight handler after HTTP shutdown times out.
func (d *diagnosticsRuntime) guardHandler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if d == nil || next == nil {
			http.Error(w, "diagnostics unavailable", http.StatusServiceUnavailable)
			return
		}
		d.mu.RLock()
		defer d.mu.RUnlock()
		if !d.trustedLocked() {
			http.Error(w, "diagnostics unavailable", http.StatusServiceUnavailable)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func diagnosticOperationForJob(kind string) diagnostics.Operation {
	switch {
	case strings.HasPrefix(kind, "youtube_"):
		return diagnostics.Provider
	case kind == jobs.ChannelArchiveKind:
		return diagnostics.Archive
	case strings.HasPrefix(kind, "workflow_") || kind == "vod_workflows":
		return diagnostics.Workflow
	case strings.HasPrefix(kind, "media_") || strings.HasPrefix(kind, "multitrack_") ||
		kind == "composition_export" || kind == "chat_overlay" || kind == "audio_waveform":
		return diagnostics.Media
	default:
		return diagnostics.Queue
	}
}

func diagnosticCodeForOutcome(out jobs.Outcome) diagnostics.Code {
	switch out.State {
	case jobs.Succeeded:
		return diagnostics.Completed
	case jobs.Canceled:
		return diagnostics.Interrupted
	case jobs.NeedsReview:
		return diagnostics.NeedsReview
	case jobs.WaitingSpace:
		return diagnostics.QuotaExceeded
	case jobs.Failed:
		return diagnostics.Failed
	default:
		return diagnostics.Rejected
	}
}

func wrapDiagnosticsHandler(d *diagnosticsRuntime, kind string, handler jobs.Handler) jobs.Handler {
	if d == nil || !d.Trusted() || handler == nil {
		return handler
	}
	op := diagnosticOperationForJob(kind)
	return func(ctx context.Context, job jobs.Job, progress func(int) error) (out jobs.Outcome) {
		correlation, err := diagnostics.NewCorrelation()
		if err != nil {
			return handler(ctx, job, progress)
		}
		d.RecordCorrelated(op, diagnostics.Started, correlation)
		completed := false
		defer func() {
			if !completed {
				d.RecordCorrelated(op, diagnostics.NeedsReview, correlation)
			}
		}()
		out = handler(ctx, job, progress)
		completed = true
		d.RecordCorrelated(op, diagnosticCodeForOutcome(out), correlation)
		return out
	}
}
