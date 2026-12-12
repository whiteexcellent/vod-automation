package composition

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/childproc"
	"github.com/whiteexcellent/vod-automation/internal/media"
)

// Previously published section files do not consume the remaining output
// budget again. Bound their aggregate independently before decoding any.
const MaxMultitrackAssemblyInputBytes int64 = 128 << 30

var ErrMultitrackAssemblyInputLimit = errors.New("multitrack aggregate section input exceeds 128 GiB")

func mtAddSectionBytes(total, size int64) (int64, error) {
	if total < 0 || size <= 0 || size > MaxMultitrackAssemblyInputBytes || total > MaxMultitrackAssemblyInputBytes-size {
		return 0, ErrMultitrackAssemblyInputLimit
	}
	return total + size, nil
}

// Section files must be immutable, digest-pinned local files for the entire
// assembly operation. Their intervals are in the original document clock.
type MultitrackSectionInput struct {
	Path           string
	StartMS, EndMS int64
}

func (s *Service) fullRenderExtraCapabilities(ctx context.Context) (bool, error) {
	enc, err := capture(ctx, s.ffmpeg, "-hide_banner", "-encoders")
	if err != nil {
		return false, err
	}
	demux, err := capture(ctx, s.ffmpeg, "-hide_banner", "-demuxers")
	if err != nil {
		return false, err
	}
	dec, err := capture(ctx, s.ffmpeg, "-hide_banner", "-decoders")
	if err != nil {
		return false, err
	}
	return listed(enc, "alac") && listed(demux, "concat") && listed(dec, "alac"), nil
}

func (s *Service) FullRenderCapabilities(ctx context.Context) (bool, error) {
	ok, err := s.MultitrackCapabilities(ctx)
	if err != nil || !ok {
		return ok, err
	}
	return s.fullRenderExtraCapabilities(ctx)
}

// FullRenderProfileDigest pins the explicit section encoder contract, build
// version, configured thread count and selected text font bytes. ASS fallback
// fonts and OS-wide shaping configuration still require a stable environment.
func (s *Service) FullRenderProfileDigest(ctx context.Context) (string, error) {
	h := sha256.New()
	fmt.Fprintf(h, "multitrack-full-v1:h264-crf18-veryfast-bf0-g120-alac-s16p-48000-stereo-aac192k:threads=%d\n", s.cfg.Threads)
	for _, bin := range []string{s.ffmpeg, s.ffprobe} {
		v, err := capture(ctx, bin, "-version")
		if err != nil {
			return "", err
		}
		fmt.Fprintf(h, "%x\n", sha256.Sum256(v))
	}
	p, err := systemFont()
	if err != nil {
		return "", err
	}
	f, err := os.Open(p)
	if err != nil {
		return "", err
	}
	defer f.Close()
	fontHash := sha256.New()
	n, err := io.Copy(fontHash, io.LimitReader(f, maxFontBytes+1))
	if err != nil || n <= 0 || n > maxFontBytes {
		return "", errors.Join(err, errors.New("invalid full render font size"))
	}
	fmt.Fprintf(h, "%x\n", fontHash.Sum(nil))
	return hex.EncodeToString(h.Sum(nil)), nil
}

type mtFrameAudit struct {
	line    []byte
	err     error
	consume func(map[string]string) error
}

// FFprobe output is processed as bounded records, never a whole-video JSON
// allocation. A malformed or overlong record fails the audit.
func (a *mtFrameAudit) Write(p []byte) (int, error) {
	if a.err != nil {
		return 0, a.err
	}
	for i, b := range p {
		if b == '\n' {
			if a.err = a.record(); a.err != nil {
				return i + 1, a.err
			}
		} else {
			if len(a.line) >= 8192 {
				a.err = errors.New("multitrack frame audit record too large")
				return i, a.err
			}
			a.line = append(a.line, b)
		}
	}
	return len(p), nil
}

func (a *mtFrameAudit) record() error {
	line := strings.TrimSpace(string(a.line))
	a.line = a.line[:0]
	if line == "" {
		return nil
	}
	m := make(map[string]string, 8)
	for _, field := range strings.Split(line, "|") {
		k, v, ok := strings.Cut(field, "=")
		if !ok {
			continue
		}
		if _, dup := m[k]; dup {
			return errors.New("duplicate frame audit field")
		}
		m[k] = v
	}
	return a.consume(m)
}

func mtFrameInt(m map[string]string, field string) (int64, error) {
	n, err := strconv.ParseInt(m[field], 10, 64)
	if err != nil {
		return 0, fmt.Errorf("missing or invalid frame audit %s", field)
	}
	return n, nil
}

func (s *Service) auditFrames(ctx context.Context, path, selector string, consume func(map[string]string) error) error {
	a := &mtFrameAudit{consume: consume}
	stderr := &boundedBuffer{limit: diagnosticLimit}
	cmd := exec.CommandContext(ctx, s.ffprobe, "-v", "error", "-max_alloc", "134217728", "-threads", "1",
		"-protocol_whitelist", "file", "-format_whitelist", "mov", "-err_detect", "explode",
		"-select_streams", selector, "-show_frames", "-show_entries", "frame=pts,best_effort_timestamp,duration,pkt_duration,nb_samples,key_frame",
		"-of", "compact=p=0:nk=0", "-i", path)
	cmd.Stdout, cmd.Stderr = a, stderr
	cmd.WaitDelay = 5 * time.Second
	err := childproc.Run(cmd)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if a.err != nil {
		return a.err
	}
	if err != nil || stderr.Len() > 0 || stderr.truncated {
		return fmt.Errorf("multitrack decoded frame audit failed: %v: %s", err, stderr.String())
	}
	if len(a.line) > 0 {
		return a.record()
	}
	return nil
}

func mtFrameDuration(m map[string]string) (int64, error) {
	if _, ok := m["duration"]; ok {
		return mtFrameInt(m, "duration")
	}
	return mtFrameInt(m, "pkt_duration")
}

// Verify each decoded frame on the exact requested video and audio clock.
// AAC can decode an extra partial encoder frame at EOF: the MP4 presentation
// duration must still contain exactly the requested samples, and the only
// permitted excess is the last codec frame's trailing padding.
func (s *Service) auditMultitrackOutput(ctx context.Context, path string, d MultitrackDocument, info media.MediaInfo, final bool, seams []int64) error {
	v, vok := info.Video()
	a, aok := info.Audio()
	codec := "alac"
	if final {
		codec = "aac"
	}
	frames := multitrackFrames(d.DurationMS, d.FPS)
	samples := d.DurationMS * 48
	if !vok || !aok || len(info.Streams) != 2 || v.Index != 0 || a.Index != 1 ||
		v.Codec != "h264" || v.Width != d.Canvas.Width || v.Height != d.Canvas.Height ||
		v.PixelFormat != "yuv420p" || v.TimeBase != "1/90000" || v.FrameCount != frames ||
		math.Abs(v.FPS()-float64(d.FPS)) > .001 || v.StartSeconds == nil || *v.StartSeconds != 0 ||
		math.Abs(v.DurationSeconds-float64(d.DurationMS)/1000) > .000002 ||
		v.ExtradataHash == "" || a.ExtradataHash == "" ||
		a.Codec != codec || a.Channels != 2 || a.ChannelLayout != "stereo" || a.SampleRate != 48000 || a.TimeBase != "1/48000" ||
		a.StartSeconds == nil || *a.StartSeconds != 0 || int64(math.Round(a.DurationSeconds*48000)) != samples ||
		math.Abs(info.DurationSeconds-float64(d.DurationMS)/1000) > .000002 {
		return errors.New("multitrack section or final stream layout, exact duration or timebase mismatch")
	}
	if d.FPS <= 0 || 90000%d.FPS != 0 {
		return invalid("multitrack exact video timebase")
	}
	step := int64(90000 / d.FPS)
	var n int64
	seam := 0
	if err := s.auditFrames(ctx, path, "v:0", func(m map[string]string) error {
		pts, e := mtFrameInt(m, "pts")
		best, e2 := mtFrameInt(m, "best_effort_timestamp")
		dur, e3 := mtFrameDuration(m)
		if e != nil || e2 != nil || e3 != nil || n >= frames || pts != n*step || best != pts || dur != step {
			return fmt.Errorf("multitrack video frame %d has wrong decoded PTS or duration (pts=%d best=%d duration=%d)", n, pts, best, dur)
		}
		if seam < len(seams) && n == seams[seam] {
			if m["key_frame"] != "1" {
				return errors.New("multitrack seam lacks independently decodable keyframe")
			}
			seam++
		}
		n++
		return nil
	}); err != nil {
		return err
	}
	if n != frames || seam != len(seams) {
		return fmt.Errorf("multitrack decoded video coverage: got %d of %d frames, %d of %d seams", n, frames, seam, len(seams))
	}
	var count, presentation int64
	if err := s.auditFrames(ctx, path, "a:0", func(m map[string]string) error {
		pts, e := mtFrameInt(m, "pts")
		best, e2 := mtFrameInt(m, "best_effort_timestamp")
		ns, e3 := mtFrameInt(m, "nb_samples")
		dur, e4 := mtFrameDuration(m)
		remaining := samples - count
		if e != nil || e2 != nil || e3 != nil || e4 != nil || remaining <= 0 || pts != count || best != pts || ns <= 0 || ns > 4096 ||
			dur != min(ns, remaining) && !(final && ns > remaining && dur == ns) ||
			(!final && ns > remaining) || (final && ns > 1024) {
			return fmt.Errorf("multitrack audio at sample %d has wrong decoded PTS or sample count (pts=%d samples=%d duration=%d)", count, pts, ns, dur)
		}
		count += ns
		presentation += min(ns, remaining)
		return nil
	}); err != nil {
		return err
	}
	if presentation != samples || count < samples || (!final && count != samples) || (final && count-samples >= 1024) {
		return fmt.Errorf("multitrack decoded audio coverage: got %d decoded, %d presentation, expected %d samples", count, presentation, samples)
	}
	return nil
}

func mtSameVideo(a, b media.Stream) bool {
	return a.Codec == b.Codec && a.Profile == b.Profile && a.Width == b.Width && a.Height == b.Height &&
		a.PixelFormat == b.PixelFormat && a.TimeBase == b.TimeBase && a.FrameRate == b.FrameRate &&
		a.SampleAspectRatio == b.SampleAspectRatio && a.ColorSpace == b.ColorSpace && a.ColorRange == b.ColorRange &&
		a.ColorTransfer == b.ColorTransfer && a.ColorPrimaries == b.ColorPrimaries &&
		a.ExtradataHash != "" && a.ExtradataHash == b.ExtradataHash
}
func mtSameAudio(a, b media.Stream) bool {
	return a.Codec == b.Codec && a.Channels == b.Channels && a.ChannelLayout == b.ChannelLayout &&
		a.SampleRate == b.SampleRate && a.TimeBase == b.TimeBase && a.ExtradataHash != "" && a.ExtradataHash == b.ExtradataHash
}

// FFconcat's quoting syntax differs from shell quoting. The only entries are
// validated absolute local paths, explicitly file: URLs, and decimal durations.
func mtConcatFile(path string) string {
	return "file 'file:" + strings.ReplaceAll(filepath.ToSlash(path), "'", "'\\''") + "'\n"
}

func (s *Service) AssembleMultitrackSections(ctx context.Context, d MultitrackDocument, sections []MultitrackSectionInput, output string, opts MultitrackRenderOptions) (report Report, retErr error) {
	if err := d.Validate(); err != nil {
		return report, err
	}
	if d.Version != MultitrackLongVersion || len(sections) == 0 || len(sections) > MaxMultitrackChunks || opts.WriteASS != nil || opts.GraphicsPath != "" {
		return report, invalid("full render assembly options or section count")
	}
	var end int64
	for _, sec := range sections {
		if sec.StartMS != end || sec.EndMS-sec.StartMS > MaxMultitrackRangeMS {
			return report, invalid("full render sections must form ordered contiguous coverage")
		}
		if err := multitrackRangeBounds(d, sec.StartMS, sec.EndMS); err != nil {
			return report, err
		}
		end = sec.EndMS
	}
	if end != d.DurationMS {
		return report, invalid("full render section coverage incomplete")
	}
	ctx, cancel := context.WithTimeout(ctx, s.cfg.Timeout)
	defer cancel()
	select {
	case s.slot <- struct{}{}:
		defer func() { <-s.slot }()
	case <-ctx.Done():
		return report, ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return report, err
	}
	target, err := targetPath(output)
	if err != nil {
		return report, err
	}
	ok, err := s.FullRenderCapabilities(ctx)
	if err != nil {
		return report, err
	}
	if !ok {
		return report, errors.New("full render capabilities unavailable")
	}
	limit := s.cfg.MaxOutputBytes
	var listing strings.Builder
	listing.WriteString("ffconcat version 1.0\n")
	var video, audio media.Stream
	var totalBytes int64
	seen := map[string]bool{}
	paths := make([]string, 0, len(sections))
	seams := make([]int64, 0, len(sections))
	report.Version = d.Version
	report.ExpectedDurationMS = d.DurationMS
	report.Reencoded = true
	report.Warnings = []string{"Sections independently encoded as H.264; final video packets are copied without another video encode.", "Lossless ALAC section audio (16-bit PCM, 48 kHz stereo) assembled and encoded to AAC once. Final AAC may contain only trailing codec padding beyond its exact presentation duration."}
	expected := float64(d.DurationMS) / 1000
	for _, sec := range sections {
		if err = ctx.Err(); err != nil {
			return report, err
		}
		path, e := localPath(sec.Path)
		if e != nil {
			return report, e
		}
		if strings.ToLower(filepath.Ext(path)) != ".mp4" || seen[strings.ToLower(path)] || len(path) > 4096 {
			return report, invalid("invalid or repeated full render section path")
		}
		seen[strings.ToLower(path)] = true
		st, e := os.Stat(path)
		if e != nil {
			return report, e
		}
		totalBytes, e = mtAddSectionBytes(totalBytes, st.Size())
		if e != nil {
			return report, e
		}
		paths = append(paths, path)
	}
	for i, sec := range sections {
		if err = ctx.Err(); err != nil {
			return report, err
		}
		path := paths[i]
		info, e := s.media.Probe(ctx, path)
		if e != nil {
			return report, e
		}
		clip := d
		clip.DurationMS = sec.EndMS - sec.StartMS
		s.progress(Progress{Phase: "verifying", ExpectedSeconds: expected, ProcessedSeconds: float64(sec.StartMS) / 1000})
		if e = s.auditMultitrackOutput(ctx, path, clip, info, false, []int64{0}); e != nil {
			return report, fmt.Errorf("section %d: %w", i, e)
		}
		v, _ := info.Video()
		a, _ := info.Audio()
		if i == 0 {
			video, audio = v, a
		} else if !mtSameVideo(video, v) || !mtSameAudio(audio, a) {
			return report, fmt.Errorf("section %d: stream codec configuration or extradata differs", i)
		}
		seams = append(seams, multitrackFrames(sec.StartMS, d.FPS))
		listing.WriteString(mtConcatFile(path))
		fmt.Fprintf(&listing, "duration %s\n", seconds(clip.DurationMS))
		if listing.Len() > 20<<20 {
			return report, invalid("full render concat listing limit")
		}
	}
	work, err := os.MkdirTemp(filepath.Dir(target), ".vod-assembly-")
	if err != nil {
		return report, err
	}
	defer func() {
		if e := os.RemoveAll(work); e != nil {
			if retErr != nil {
				retErr = errors.Join(retErr, e)
			} else {
				report.Warnings = append(report.Warnings, "temporary assembly cleanup failed")
			}
		}
	}()
	if err = os.WriteFile(filepath.Join(work, "sections.ffconcat"), []byte(listing.String()), 0600); err != nil {
		return report, err
	}
	temp := filepath.Join(work, "output.mp4")
	s.progress(Progress{Phase: "encoding", ExpectedSeconds: expected})
	if err = s.encode(ctx, work, temp, d.DurationMS,
		"-protocol_whitelist", "file", "-format_whitelist", "concat,mov", "-f", "concat", "-safe", "0", "-auto_convert", "0", "-threads", "1", "-i", "sections.ffconcat",
		"-map", "0:v:0", "-map", "0:a:0", "-c:v", "copy", "-c:a", "aac", "-b:a", "192k", "-ar", "48000", "-ac", "2", "-threads:a", "1",
		"-video_track_timescale", "90000", "-movie_timescale", "1000", "-map_metadata", "-1", "-map_chapters", "-1",
		"-fs", strconv.FormatInt(limit, 10), "-f", "mp4", temp); err != nil {
		return report, err
	}
	s.progress(Progress{Phase: "verifying", ExpectedSeconds: expected})
	out, err := s.media.Probe(ctx, temp)
	if err != nil {
		return report, err
	}
	if out.SizeBytes <= 0 || out.SizeBytes >= limit {
		return report, ErrOutputLimit
	}
	v, _ := out.Video()
	if !mtSameVideo(video, v) {
		return report, errors.New("assembled video codec configuration changed")
	}
	if err = s.auditMultitrackOutput(ctx, temp, d, out, true, seams); err != nil {
		return report, err
	}
	f, err := os.OpenFile(temp, os.O_RDWR, 0)
	if err != nil {
		return report, err
	}
	if err = errors.Join(f.Sync(), f.Close()); err != nil {
		return report, err
	}
	if opts.BeforePublish != nil {
		if err = opts.BeforePublish(ctx); err != nil {
			return report, err
		}
	}
	if err = ctx.Err(); err != nil {
		return report, err
	}
	s.progress(Progress{Phase: "publishing", ExpectedSeconds: expected, Bytes: out.SizeBytes})
	if err = publish(temp, target); err != nil {
		return report, fmt.Errorf("publish assembled multitrack without overwrite: %w", err)
	}
	out.Path = target
	report.Output = out
	s.progress(Progress{Phase: "complete", ExpectedSeconds: expected, ProcessedSeconds: out.DurationSeconds, Bytes: out.SizeBytes})
	return report, nil
}
