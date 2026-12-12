package composition

import (
	"context"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
)

// The same hard per-section ceiling as the trusted Core graphics preparer.
const MaxMultitrackGraphicsBytes int64 = 32 << 20

func (s *Service) validateMultitrackGraphics(ctx context.Context, d MultitrackDocument, path string) (string, error) {
	path, err := localPath(path)
	if err != nil {
		return "", err
	}
	if !strings.EqualFold(filepath.Ext(path), ".mov") || len(path) > 4096 {
		return "", invalid("multitrack graphics must be a local MOV")
	}
	st, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if st.Size() <= 0 || st.Size() > MaxMultitrackGraphicsBytes {
		return "", invalid("multitrack graphics size limit")
	}
	info, err := s.media.Probe(ctx, path)
	if err != nil {
		return "", err
	}
	v, ok := info.Video()
	frames := multitrackFrames(d.DurationMS, d.FPS)
	expected := float64(d.DurationMS) / 1000
	if !ok || len(info.Streams) != 1 || v.Index != 0 || v.Codec != "png" || v.PixelFormat != "rgba" ||
		!strings.Contains(","+info.Format+",", ",mov,") || info.SizeBytes != st.Size() ||
		v.Width != d.Canvas.Width || v.Height != d.Canvas.Height || v.RotationDegrees != 0 ||
		v.TimeBase != "1/90000" || v.StartSeconds == nil || *v.StartSeconds != 0 ||
		v.FrameCount != frames || math.Abs(v.FPS()-float64(d.FPS)) > .001 ||
		math.Abs(v.DurationSeconds-expected) > .000002 || math.Abs(info.DurationSeconds-expected) > .000002 {
		return "", invalid("multitrack graphics format, geometry, duration, or frame clock")
	}
	// Metadata alone cannot exclude a missing/duplicated presentation frame.
	// The Core adapter retains the immutable file and rechecks its SHA; the
	// same bounded record decoder checks the actual PTS and frame duration.
	step := int64(90000 / d.FPS)
	var n int64
	if err = s.auditFrames(ctx, path, "v:0", func(m map[string]string) error {
		pts, e := mtFrameInt(m, "pts")
		best, e2 := mtFrameInt(m, "best_effort_timestamp")
		dur, e3 := mtFrameDuration(m)
		if e != nil || e2 != nil || e3 != nil || n >= frames || pts != n*step || best != pts || dur != step {
			return fmt.Errorf("multitrack graphics frame %d has wrong decoded PTS or duration", n)
		}
		n++
		return nil
	}); err != nil {
		return "", err
	}
	if n != frames {
		return "", invalid("multitrack graphics incomplete decoded frame coverage")
	}
	return path, nil
}
