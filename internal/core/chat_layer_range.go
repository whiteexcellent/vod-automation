package core

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/chat"
	"github.com/whiteexcellent/vod-automation/internal/chatrender"
)

// ChatRangeResult describes only the requested window's ASS output. The
// coverage report concerns the complete mapped archive interval, without
// applying the display filter or implying complete historical delivery.
type ChatRangeResult struct {
	Window       chatrender.Window      `json:"window"`
	FPS          int                    `json:"fps"`
	Bytes        int64                  `json:"bytes"`
	SHA256       string                 `json:"sha256"`
	Stats        chatrender.WindowStats `json:"stats"`
	ArchiveStart time.Time              `json:"archive_start"`
	ArchiveEnd   time.Time              `json:"archive_end"`
	Coverage     chat.Coverage          `json:"coverage"`
	// Internal publication fence. The public result shape is unchanged.
	archiveFingerprint chat.ArchiveFingerprint
}

var ErrChatRenderScanLimit = errors.New("chat render exceeds cumulative observation limit; select a shorter mapped interval")

// Count observations delivered to the renderer across prefix, selected
// windows and repeated lookahead, regardless of the display filter. Coverage
// remains a separate unfiltered query. A final one-row probe distinguishes
// an exactly exhausted budget from additional observations.
type chatRenderScanReader struct {
	chat.ArchiveReader
	remaining int64
}

func (r *chatRenderScanReader) Range(ctx context.Context, channel string, start, end time.Time, after chat.Cursor, limit int) ([]chat.Positioned, *chat.Cursor, error) {
	return r.RangeFiltered(ctx, channel, start, end, after, limit, chat.Filter{})
}

func (r *chatRenderScanReader) RangeFiltered(ctx context.Context, channel string, start, end time.Time, after chat.Cursor, limit int, filter chat.Filter) ([]chat.Positioned, *chat.Cursor, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if r.remaining < 0 || limit <= 0 {
		return nil, nil, chatrender.ErrInvalid
	}
	page, next, err := r.ArchiveReader.RangeFiltered(ctx, channel, start, end, after, min(limit, int(r.remaining+1)), filter)
	if err != nil {
		return nil, nil, err
	}
	if int64(len(page)) > r.remaining {
		return nil, nil, ErrChatRenderScanLimit
	}
	r.remaining -= int64(len(page))
	return page, next, nil
}

// WriteChatRenderRange is a trusted engine writer adapter, not a provider
// operation. It validates both time grids before reading or writing,
// restores exact row/eviction/fade state by replaying bounded prefix
// windows without emitting discarded ASS, and emits only the requested range, relative
// to window.StartMS. The caller supplies the actual engine FPS, validates
// the output canvas, and owns the writer and scratch lifecycle.
//
// Coverage, replay and final render use a single archive snapshot. The
// snapshot is released before returning; no transaction is held through
// video encoding. On any error discard the entire writer output; the
// returned result is zero. No rounded, approximate, or partial success.
func WriteChatRenderRange(ctx context.Context, store *chat.Store, w io.Writer, req ChatLayerRequest, window chatrender.Window, fps int, maxBytes int64) (ChatRangeResult, error) {
	return writeChatRenderRange(ctx, store, w, req, window, fps, maxBytes, MaxChatRenderScanCount)
}

func writeChatRenderRange(ctx context.Context, store *chat.Store, w io.Writer, req ChatLayerRequest, window chatrender.Window, fps int, maxBytes, maxScan int64) (ChatRangeResult, error) {
	var result ChatRangeResult
	if store == nil || w == nil || req.Graphics != nil || maxBytes <= 0 || maxBytes > MaxPreparedChatLayerBytes ||
		maxScan <= 0 || maxScan > MaxChatRenderScanCount ||
		req.Mapping.Validate() != nil || req.Template.Validate() != nil || req.Filter.Validate() != nil ||
		chatrender.ValidateFrameWindow(window, req.Mapping.TimelineDurationMS, fps) != nil {
		return result, chatrender.ErrInvalid
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	h := sha256.New()
	bw := &boundedChatWriter{w: io.MultiWriter(w, h), remaining: maxBytes}
	err := store.WithArchiveSnapshot(ctx, func(reader chat.ArchiveReader) error {
		r, err := chatrender.NewWindowRenderer(&chatRenderScanReader{ArchiveReader: reader, remaining: maxScan}, req.Channel, req.Mapping, req.Template, req.Filter)
		if err != nil {
			return err
		}
		result.archiveFingerprint, err = reader.Fingerprint(ctx, req.Channel, req.Mapping.ArchiveStart, req.Mapping.ArchiveEnd)
		if err != nil {
			return err
		}
		result.Coverage, err = reader.Coverage(ctx, req.Channel, req.Mapping.ArchiveStart, req.Mapping.ArchiveEnd)
		if err != nil {
			return err
		}
		if result.Coverage.Complete || result.Coverage.ObservedCount != result.archiveFingerprint.MessageCount {
			return ErrChatSnapshotChanged
		}
		if err = replayChatPrefix(ctx, r, window.StartMS); err != nil {
			return err
		}
		result.Stats, err = r.RenderWindow(ctx, bw, window)
		return err
	})
	if err != nil {
		return ChatRangeResult{}, err
	}
	if err = ctx.Err(); err != nil {
		return ChatRangeResult{}, err
	}
	result.Window, result.FPS = window, fps
	result.ArchiveStart, result.ArchiveEnd = req.Mapping.ArchiveStart.UTC(), req.Mapping.ArchiveEnd.UTC()
	result.Bytes = maxBytes - bw.remaining
	result.SHA256 = hex.EncodeToString(h.Sum(nil))
	return result, nil
}

// Legacy V2 retains its original ASS quantization and result shape. Pin the
// exact unfiltered archive, including signed lifecycle evidence, in the same
// read transaction that produces the ASS bytes.
func writeMappedChatWithFingerprint(ctx context.Context, store *chat.Store, w io.Writer, req ChatLayerRequest) (chatrender.Stats, string, chat.ArchiveFingerprint, error) {
	var stats chatrender.Stats
	var fingerprint chat.ArchiveFingerprint
	if store == nil || w == nil || req.Graphics != nil {
		return stats, "", fingerprint, chatrender.ErrInvalid
	}
	h := sha256.New()
	bw := &boundedChatWriter{w: io.MultiWriter(w, h), remaining: MaxPreparedChatLayerBytes}
	err := store.WithArchiveSnapshot(ctx, func(reader chat.ArchiveReader) error {
		var e error
		fingerprint, e = reader.Fingerprint(ctx, req.Channel, req.Mapping.ArchiveStart, req.Mapping.ArchiveEnd)
		if e != nil {
			return e
		}
		stats, e = chatrender.RenderMapped(ctx, bw, reader, req.Channel, req.Mapping, req.Template, req.Filter)
		return e
	})
	if err == nil {
		err = ctx.Err()
	}
	if err != nil {
		return chatrender.Stats{}, "", chat.ArchiveFingerprint{}, err
	}
	return stats, hex.EncodeToString(h.Sum(nil)), fingerprint, nil
}

// Recheck the actual archive used by ASS before publication. A changed
// display-filtered-out message or signed lifecycle event also invalidates
// the snapshot, since coverage is unfiltered. This is a fresh read fence,
// not a transaction held through encoding or a completeness guarantee.
func verifyMappedChatFingerprint(ctx context.Context, store *chat.Store, req ChatLayerRequest, expected chat.ArchiveFingerprint) error {
	if store == nil || req.Mapping.Validate() != nil || !chatSHA256Pattern.MatchString(expected.SHA256) {
		return chatrender.ErrInvalid
	}
	current, err := store.Fingerprint(ctx, req.Channel, req.Mapping.ArchiveStart, req.Mapping.ArchiveEnd)
	if err != nil {
		return err
	}
	if current != expected {
		return ErrChatSnapshotChanged
	}
	return ctx.Err()
}
