package core

import (
	"context"
	"os"
	"path/filepath"

	"github.com/whiteexcellent/vod-automation/internal/chat"
	"github.com/whiteexcellent/vod-automation/internal/chatrender"
)

const MaxPreparedChatWindowsBytes int64 = 256 << 20
const MaxPreparedChatWindows = 2048

type PreparedChatWindow struct {
	Window   chatrender.Window      `json:"window"`
	Path     string                 `json:"-"`
	Filename string                 `json:"-"`
	Bytes    int64                  `json:"bytes"`
	Stats    chatrender.WindowStats `json:"stats"`
}

type PreparedChatWindows struct {
	Windows  []PreparedChatWindow `json:"windows"`
	Bytes    int64                `json:"bytes"`
	Coverage chat.Coverage        `json:"coverage"`
}

// Cleanup removes only files created by this preparation. Caller owns
// the private scratch directory and may remove each consumed file sooner.
func (p PreparedChatWindows) Cleanup() {
	for _, w := range p.Windows {
		if w.Path != "" {
			_ = os.Remove(w.Path)
		}
	}
}

// PrepareChatWindows stages contiguous, window-local ASS files from a
// single archive snapshot, including unfiltered coverage for the selected
// source interval. All files are removed on failure. No transaction is
// held through encoding. Callers must supply a trusted private absolute
// scratch directory and a byte budget derived from their disk reserve.
func PrepareChatWindows(ctx context.Context, store *chat.Store, dir string, req ChatLayerRequest, windows []chatrender.Window, maxTotalBytes int64) (PreparedChatWindows, error) {
	return prepareChatWindows(ctx, store, dir, req, windows, maxTotalBytes, MaxChatRenderScanCount, false)
}

// PrepareChatWindowPreview independently prepares one arbitrary window.
// Replay the exact prefix in bounded windows without emitting ASS, under the
// same snapshot and limits; never guess initial slot state from a short
// lookback or persist prefix ASS files. A failed replay produces no preview.
func PrepareChatWindowPreview(ctx context.Context, store *chat.Store, dir string, req ChatLayerRequest, window chatrender.Window, maxTotalBytes int64) (PreparedChatWindows, error) {
	return prepareChatWindows(ctx, store, dir, req, []chatrender.Window{window}, maxTotalBytes, MaxChatRenderScanCount, true)
}

func prepareChatWindows(ctx context.Context, store *chat.Store, dir string, req ChatLayerRequest, windows []chatrender.Window, maxTotalBytes, maxScan int64, preview bool) (PreparedChatWindows, error) {
	var out PreparedChatWindows
	if store == nil || !filepath.IsAbs(dir) || req.Mapping.Validate() != nil || req.Template.Validate() != nil || req.Filter.Validate() != nil || req.Graphics != nil ||
		len(windows) == 0 || len(windows) > MaxPreparedChatWindows || maxTotalBytes <= 0 || maxTotalBytes > MaxPreparedChatWindowsBytes ||
		maxScan <= 0 || maxScan > MaxChatRenderScanCount {
		return out, chatrender.ErrInvalid
	}
	var next int64
	if preview {
		if len(windows) != 1 {
			return out, chatrender.ErrInvalid
		}
		next = windows[0].StartMS
	}
	for _, w := range windows {
		if w.StartMS != next || w.Validate(req.Mapping.TimelineDurationMS) != nil {
			return out, chatrender.ErrInvalid
		}
		next = w.EndMS
	}
	if !preview && next != req.Mapping.TimelineDurationMS {
		return out, chatrender.ErrInvalid
	}
	if err := ctx.Err(); err != nil {
		return out, err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return out, err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return out, chatrender.ErrInvalid
	}
	ok := false
	defer func() {
		if !ok {
			out.Cleanup()
		}
	}()
	err = store.WithArchiveSnapshot(ctx, func(reader chat.ArchiveReader) error {
		r, e := chatrender.NewWindowRenderer(&chatRenderScanReader{ArchiveReader: reader, remaining: maxScan}, req.Channel, req.Mapping, req.Template, req.Filter)
		if e != nil {
			return e
		}
		out.Coverage, e = reader.Coverage(ctx, req.Channel, req.Mapping.ArchiveStart, req.Mapping.ArchiveEnd)
		if e != nil {
			return e
		}
		if preview {
			if e = replayChatPrefix(ctx, r, windows[0].StartMS); e != nil {
				return e
			}
		}
		for _, window := range windows {
			if e = ctx.Err(); e != nil {
				return e
			}
			budget := min(MaxPreparedChatLayerBytes, maxTotalBytes-out.Bytes)
			if budget <= 0 {
				return ErrChatLayerLimit
			}
			f, e := os.CreateTemp(dir, "chat-*.ass")
			if e != nil {
				return e
			}
			path := f.Name()
			// Record the path before any write to guarantee cleanup.
			out.Windows = append(out.Windows, PreparedChatWindow{Window: window, Path: path, Filename: filepath.Base(path)})
			last := &out.Windows[len(out.Windows)-1]
			w := boundedChatWriter{w: f, remaining: budget}
			last.Stats, e = r.RenderWindow(ctx, &w, window)
			closeErr := f.Close()
			if e != nil {
				return e
			}
			if closeErr != nil {
				return closeErr
			}
			last.Bytes = budget - w.remaining
			out.Bytes += last.Bytes
		}
		return nil
	})
	if err != nil {
		return PreparedChatWindows{}, err
	}
	if err = ctx.Err(); err != nil {
		return PreparedChatWindows{}, err
	}
	ok = true
	return out, nil
}

// AdvanceWindow commits the same slot state as rendering a discarded prefix
// but avoids generating ASS and redundant lookahead for that prefix.
// Its observations still count against the shared reader budget.
func replayChatPrefix(ctx context.Context, r *chatrender.WindowRenderer, endMS int64) error {
	for start := int64(0); start < endMS; {
		end := min(start+chatrender.MaxWindowMS, endMS)
		if _, err := r.AdvanceWindow(ctx, chatrender.Window{StartMS: start, EndMS: end}); err != nil {
			return err
		}
		start = end
	}
	return nil
}
