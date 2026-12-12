package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/chat"
	"github.com/whiteexcellent/vod-automation/internal/chatrender"
)

// Inject a real local archive write after fingerprint capture but while
// the ASS writer still uses its pinned read transaction.
type chatPublicationDriftWriter struct {
	bytes.Buffer
	change func() error
}

func (w *chatPublicationDriftWriter) Write(p []byte) (int, error) {
	if w.change != nil {
		change := w.change
		w.change = nil
		if err := change(); err != nil {
			return 0, err
		}
	}
	return w.Buffer.Write(p)
}

func TestP1MappedChatPublicationFingerprint(t *testing.T) {
	for _, ranged := range []bool{false, true} {
		name := "legacy"
		if ranged {
			name = "range"
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			s, err := chat.Open(ctx, filepath.Join(t.TempDir(), "chat.sqlite"))
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
			end := start.Add(2 * time.Second)
			req := ChatLayerRequest{
				Channel: "fixture", Mapping: chatrender.TimelineMapping{ArchiveStart: start, ArchiveEnd: end, TimelineDurationMS: 2400},
				Template: chatrender.DefaultTemplate(160, 90), Filter: chat.Filter{Username: "viewer"},
			}
			appendMessage := func(id, username string, at time.Time) error {
				_, err := s.Append(ctx, chat.Message{Channel: req.Channel, ID: id, Username: username, Content: "fixture", Timestamp: at, Source: "imported"})
				return err
			}
			if err = appendMessage("initial", "viewer", start.Add(100*time.Millisecond)); err != nil {
				t.Fatal(err)
			}
			render := func(w *chatPublicationDriftWriter) (string, chat.ArchiveFingerprint) {
				t.Helper()
				if ranged {
					r, e := WriteChatRenderRange(ctx, s, w, req, chatrender.Window{StartMS: 400, EndMS: 2000}, 30, 1<<20)
					if e != nil || r.Coverage.Complete || r.Coverage.ObservedCount != r.archiveFingerprint.MessageCount {
						t.Fatalf("range: %+v %v", r, e)
					}
					raw, e := json.Marshal(r)
					if e != nil || bytes.Contains(raw, []byte(r.archiveFingerprint.SHA256)) {
						t.Fatal("internal fingerprint unexpectedly changed public result shape")
					}
					return r.SHA256, r.archiveFingerprint
				}
				_, digest, fp, e := writeMappedChatWithFingerprint(ctx, s, w, req)
				if e != nil {
					t.Fatal(e)
				}
				return digest, fp
			}
			// An out-of-range write is not part of the pinned interval.
			outside := &chatPublicationDriftWriter{change: func() error { return appendMessage("outside", "viewer", end) }}
			digest, fp := render(outside)
			if outside.change != nil || fp.MessageCount != 1 || !chatSHA256Pattern.MatchString(digest) || verifyMappedChatFingerprint(ctx, s, req, fp) != nil {
				t.Fatal("outside write invalidated the mapped archive")
			}
			// An in-range but filtered-out message changes coverage without
			// changing a single rendered dialogue or ASS byte.
			inside := &chatPublicationDriftWriter{change: func() error { return appendMessage("inside", "excluded", start.Add(200*time.Millisecond)) }}
			sameDigest, pinned := render(inside)
			if inside.change != nil || pinned != fp || sameDigest != digest || !bytes.Equal(inside.Bytes(), outside.Bytes()) {
				t.Fatal("writer failed to retain the original archive snapshot")
			}
			if e := verifyMappedChatFingerprint(ctx, s, req, pinned); !errors.Is(e, ErrChatSnapshotChanged) {
				t.Fatalf("publication fence missed filtered-out message: %v", e)
			}
			// Lifecycle evidence can change even when the entire message set
			// and coverage totals are unchanged.
			streamStart, streamEnd := start.Add(300*time.Millisecond), start.Add(1500*time.Millisecond)
			signed := &chatPublicationDriftWriter{change: func() error {
				return s.ObserveStream(ctx, chat.Stream{Channel: req.Channel, BroadcasterID: "9007199254740993", Title: "fixture", StartedAt: streamStart, EndedAt: &streamEnd, EndSource: "signed_webhook", LastObserved: streamEnd.Add(time.Second)}, false, "local-delivery")
			}}
			signedDigest, signedPin := render(signed)
			if signed.change != nil || signedPin.MessageCount != 2 || signedPin.SignedEventCount != 0 || signedDigest != digest {
				t.Fatal("unexpected lifecycle fixture snapshot")
			}
			if e := verifyMappedChatFingerprint(ctx, s, req, signedPin); !errors.Is(e, ErrChatSnapshotChanged) {
				t.Fatalf("publication fence missed lifecycle evidence: %v", e)
			}
			freshDigest, fresh := render(&chatPublicationDriftWriter{})
			if fresh.SignedEventCount != 1 || freshDigest != digest || verifyMappedChatFingerprint(ctx, s, req, fresh) != nil {
				t.Fatal("fresh unchanged archive rejected")
			}
			if e := verifyMappedChatFingerprint(ctx, s, req, chat.ArchiveFingerprint{}); e == nil {
				t.Fatal("missing snapshot identity accepted")
			}
		})
	}
}
