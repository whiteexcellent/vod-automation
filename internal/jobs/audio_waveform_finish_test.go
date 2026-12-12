package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestAudioWaveformTerminalResultFence(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name, kind          string
		report              State
		cancel, interrupted bool
		raw                 json.RawMessage
		want                State
		wantResult          bool
	}{
		{"success", "media_waveform", Succeeded, false, false, json.RawMessage(`{"analysis":"fixture"}`), Succeeded, true},
		{"late_cancel", "media_waveform", Succeeded, true, false, json.RawMessage(`{"analysis":"fixture"}`), Canceled, false},
		{"failed_result", "media_waveform", Failed, false, false, json.RawMessage(`{"analysis":"fixture"}`), Failed, false},
		{"review_result", "media_waveform", NeedsReview, false, false, json.RawMessage(`{"analysis":"fixture"}`), NeedsReview, false},
		{"waiting_result", "media_waveform", WaitingSpace, false, false, json.RawMessage(`{"analysis":"fixture"}`), WaitingSpace, false},
		{"interrupted_success", "media_waveform", Succeeded, false, true, json.RawMessage(`{"analysis":"fixture"}`), NeedsReview, false},
		{"empty_success", "media_waveform", Succeeded, false, false, nil, NeedsReview, false},
		{"oversized_success", "media_waveform", Succeeded, false, false, json.RawMessage(`{"a":"` + strings.Repeat("x", 256<<10) + `"}`), NeedsReview, false},
		// Guard the existing irreversible-effect policy: only waveform
		// changes; an ordinary probe still retains reported success.
		{"other_kind_unchanged", "media_probe", Succeeded, true, false, json.RawMessage(`{"fixture":true}`), Succeeded, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := testStore(t)
			created, _, err := s.Create(ctx, Request{Kind: tc.kind, Key: tc.name, Payload: json.RawMessage(`{}`)})
			if err != nil {
				t.Fatal(err)
			}
			j, err := s.Claim(ctx, time.Minute)
			if err != nil || j.ID != created.ID {
				t.Fatalf("claim %v", err)
			}
			if tc.cancel {
				if _, err = s.Cancel(ctx, j.ID); err != nil {
					t.Fatal(err)
				}
			}
			state, err := s.finishWithRecovery(ctx, j.ID, j.LeaseToken, tc.report, tc.raw, "fixture", tc.interrupted, false, 0)
			if err != nil || state != tc.want {
				t.Fatalf("finish %s: %v", state, err)
			}
			got, err := s.Get(ctx, j.ID)
			if err != nil || got.State != tc.want || (len(got.Result) > 0) != tc.wantResult || got.CancelRequested != tc.cancel {
				t.Fatalf("terminal state=%s, result bytes=%d, cancel=%v, err=%v", got.State, len(got.Result), got.CancelRequested, err)
			}
			if tc.kind == "media_waveform" && (state == NeedsReview || state == WaitingSpace) {
				if _, err = s.Requeue(ctx, j.ID, state); !errors.Is(err, ErrConflict) {
					t.Fatalf("old analysis run requeued: %v", err)
				}
			}
		})
	}
}

func TestAudioWaveformRunnerTimeout(t *testing.T) {
	r := Runner{}
	if got := r.jobTimeout("media_waveform"); got != 2*time.Minute {
		t.Fatalf("deadline %s", got)
	}
	r.Timeouts = map[string]time.Duration{"media_waveform": time.Hour}
	if got := r.jobTimeout("media_waveform"); got != 2*time.Minute {
		t.Fatalf("unbounded override %s", got)
	}
	r.Timeouts["media_waveform"] = time.Second
	if got := r.jobTimeout("media_waveform"); got != time.Second {
		t.Fatalf("short override %s", got)
	}
}
