package composition

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/childproc"
)

const (
	AudioWaveformProfile             = "waveform-native-f32-48k-v1"
	AudioWaveformSampleRate          = 48000
	MaxAudioWaveformRangeMS    int64 = 60000
	MaxAudioWaveformBins             = 512
	audioWaveformFormats             = "mov,matroska,webm,mpegts,avi,flv,mp3,wav"
	audioWaveformDecodeTimeout       = 45 * time.Second
	audioWaveformAuditBytes          = 16 << 20
	audioWaveformAuditFrames         = 100000
)

var (
	ErrAudioWaveformUnsupported = errors.New("waveform requires a supported local native 48 kHz mono/stereo source with a verified zero-origin sample clock")
	ErrAudioWaveformTiming      = errors.New("decoded audio does not prove the requested contiguous sample interval")
	ErrAudioWaveformSamples     = errors.New("invalid, nonfinite, truncated or excess decoded audio samples")
)

// Source milliseconds, not timeline or proxy time. Every integer ms maps
// to exactly 48 native sample frames. No resampling or downmix is allowed.
type AudioWaveformRequest struct {
	StartMS int64 `json:"start_ms"`
	EndMS   int64 `json:"end_ms"`
	Bins    int   `json:"bins"`
}

func (r AudioWaveformRequest) Validate() error {
	if r.StartMS < 0 || r.EndMS > MaxDurationMS || r.EndMS <= r.StartMS ||
		r.EndMS-r.StartMS < 100 || r.EndMS-r.StartMS > MaxAudioWaveformRangeMS ||
		r.Bins < 1 || r.Bins > MaxAudioWaveformBins {
		return invalid("audio waveform range or bins")
	}
	return nil
}

// Counts are per channel, not across interleaved samples. FullScaleSamples
// includes exact +/-1; OverloadSamples counts strictly outside that interval.
// Neither proves that a recording was previously clipped or measures true peak.
type AudioWaveformChannelStats struct {
	Min              float64 `json:"min"`
	Max              float64 `json:"max"`
	Peak             float64 `json:"peak"`
	RMS              float64 `json:"rms"`
	FullScaleSamples int64   `json:"full_scale_samples"`
	OverloadSamples  int64   `json:"overload_samples"`
}

type AudioWaveformBin struct {
	StartSample  int64                       `json:"start_sample"`
	EndSample    int64                       `json:"end_sample"`
	ChannelStats []AudioWaveformChannelStats `json:"channel_stats"`
}

type AudioWaveformAnalysis struct {
	Status        string                      `json:"status"`
	DecoderSHA256 string                      `json:"-"`
	SampleRate    int                         `json:"sample_rate,omitempty"`
	Channels      int                         `json:"channels,omitempty"`
	StreamIndex   *int                        `json:"stream_index,omitempty"`
	StartSample   *int64                      `json:"start_sample,omitempty"`
	EndSample     *int64                      `json:"end_sample,omitempty"`
	SampleCount   int64                       `json:"sample_count,omitempty"`
	ChannelStats  []AudioWaveformChannelStats `json:"channel_stats,omitempty"`
	Bins          []AudioWaveformBin          `json:"bins,omitempty"`
}

type waveformAccumulator struct {
	stats      AudioWaveformChannelStats
	sumSquares float64
	count      int64
}

func (a *waveformAccumulator) add(v float64) {
	if a.count == 0 {
		a.stats.Min, a.stats.Max = v, v
	} else {
		a.stats.Min = min(a.stats.Min, v)
		a.stats.Max = max(a.stats.Max, v)
	}
	absolute := math.Abs(v)
	a.stats.Peak = max(a.stats.Peak, absolute)
	a.sumSquares += v * v
	a.count++
	if absolute >= 1 {
		a.stats.FullScaleSamples++
	}
	if absolute > 1 {
		a.stats.OverloadSamples++
	}
}

func (a waveformAccumulator) finish() AudioWaveformChannelStats {
	if a.count > 0 {
		a.stats.RMS = math.Sqrt(a.sumSquares / float64(a.count))
	}
	return a.stats
}

// Two fixed-channel accumulators per bin, and at most one incomplete PCM
// frame. No decoded-media-sized allocation. exec's pipe copies are bounded.
type waveformPCMWriter struct {
	ctx                context.Context
	stop               context.CancelCauseFunc
	start, end, frames int64
	channels, bin      int
	carry              [8]byte
	pending            int
	total              [2]waveformAccumulator
	bins               [][2]waveformAccumulator
}

func newWaveformPCMWriter(ctx context.Context, stop context.CancelCauseFunc, r AudioWaveformRequest, channels int) *waveformPCMWriter {
	return &waveformPCMWriter{ctx: ctx, stop: stop, start: r.StartMS * 48, end: r.EndMS * 48, channels: channels, bins: make([][2]waveformAccumulator, r.Bins)}
}

func (w *waveformPCMWriter) boundary(i int) int64 {
	return w.start + int64(i)*(w.end-w.start)/int64(len(w.bins))
}

func (w *waveformPCMWriter) frame(p []byte) error {
	if w.frames >= w.end-w.start {
		return ErrAudioWaveformSamples
	}
	for w.bin+1 < len(w.bins) && w.start+w.frames >= w.boundary(w.bin+1) {
		w.bin++
	}
	for c := 0; c < w.channels; c++ {
		v := float64(math.Float32frombits(binary.LittleEndian.Uint32(p[c*4:])))
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return ErrAudioWaveformSamples
		}
		w.total[c].add(v)
		w.bins[w.bin][c].add(v)
	}
	w.frames++
	return nil
}

func (w *waveformPCMWriter) Write(p []byte) (int, error) {
	if err := w.ctx.Err(); err != nil {
		return 0, err
	}
	n := len(p)
	frameBytes := 4 * w.channels
	if int64(n) > (w.end-w.start-w.frames)*int64(frameBytes)-int64(w.pending) {
		w.stop(ErrAudioWaveformSamples)
		return 0, ErrAudioWaveformSamples
	}
	if w.pending > 0 {
		k := copy(w.carry[w.pending:frameBytes], p)
		w.pending += k
		p = p[k:]
		if w.pending == frameBytes {
			if err := w.frame(w.carry[:frameBytes]); err != nil {
				w.stop(err)
				return 0, err
			}
			w.pending = 0
		}
	}
	for len(p) >= frameBytes {
		if w.frames%4096 == 0 && w.ctx.Err() != nil {
			return 0, w.ctx.Err()
		}
		if err := w.frame(p[:frameBytes]); err != nil {
			w.stop(err)
			return 0, err
		}
		p = p[frameBytes:]
	}
	if len(p) > 0 {
		w.pending = copy(w.carry[:], p)
	}
	return n, nil
}

func (w *waveformPCMWriter) result(index int, decoder string) (AudioWaveformAnalysis, error) {
	if w.pending != 0 || w.frames != w.end-w.start {
		return AudioWaveformAnalysis{}, ErrAudioWaveformSamples
	}
	start, end := w.start, w.end
	out := AudioWaveformAnalysis{Status: "ok", DecoderSHA256: decoder, SampleRate: AudioWaveformSampleRate, Channels: w.channels,
		StreamIndex: &index, StartSample: &start, EndSample: &end, SampleCount: w.frames,
		ChannelStats: make([]AudioWaveformChannelStats, w.channels), Bins: make([]AudioWaveformBin, len(w.bins))}
	for c := 0; c < w.channels; c++ {
		out.ChannelStats[c] = w.total[c].finish()
	}
	for i, bin := range w.bins {
		b := AudioWaveformBin{StartSample: w.boundary(i), EndSample: w.boundary(i + 1), ChannelStats: make([]AudioWaveformChannelStats, w.channels)}
		for c := 0; c < w.channels; c++ {
			if bin[c].count != b.EndSample-b.StartSample {
				return AudioWaveformAnalysis{}, ErrAudioWaveformSamples
			}
			b.ChannelStats[c] = bin[c].finish()
		}
		out.Bins[i] = b
	}
	return out, nil
}

// Parse only ashowinfo records from our own fixed filter graph. Never
// accumulate the complete log. The audio stream and the independent
// diagnostic stream must both prove the exact requested frame count.
var waveformFrameLine = regexp.MustCompile(`\bn:\s*([0-9]+)\s+pts:\s*(-?[0-9]+)\s+pts_time:\s*\S+.*?\bchannels:\s*([0-9]+)\s+chlayout:\s*(.*?)\s+rate:\s*([0-9]+)\s+nb_samples:\s*([0-9]+)(?:\s|$)`)

type waveformAuditWriter struct {
	ctx                       context.Context
	stop                      context.CancelCauseFunc
	next, end, records, bytes int64
	channels                  int
	line                      []byte
}

func (w *waveformAuditWriter) record(line []byte) error {
	// FFmpeg's input metadata is untrusted; only a genuine, anchored
	// filter log prefix is allowed to contribute a record.
	if !bytes.HasPrefix(line, []byte("[Parsed_ashowinfo_")) {
		return nil
	}
	close := bytes.Index(line, []byte("] "))
	if close < 0 {
		return ErrAudioWaveformTiming
	}
	fields := waveformFrameLine.FindSubmatch(line[close+2:])
	if len(fields) != 7 {
		return ErrAudioWaveformTiming
	}
	values := make([]int64, 5)
	for i, k := range []int{1, 2, 3, 5, 6} {
		v, e := strconv.ParseInt(string(fields[k]), 10, 64)
		if e != nil {
			return ErrAudioWaveformTiming
		}
		values[i] = v
	}
	n, pts, channels, rate, count := values[0], values[1], values[2], values[3], values[4]
	layout := string(fields[4])
	if n != w.records || w.records >= audioWaveformAuditFrames || pts != w.next || channels != int64(w.channels) ||
		rate != AudioWaveformSampleRate || count <= 0 || count > w.end-w.next ||
		(w.channels == 1 && layout != "mono") || (w.channels == 2 && layout != "stereo") {
		return ErrAudioWaveformTiming
	}
	w.records++
	w.next += count
	return nil
}

func (w *waveformAuditWriter) Write(p []byte) (int, error) {
	if err := w.ctx.Err(); err != nil {
		return 0, err
	}
	n := len(p)
	w.bytes += int64(n)
	if w.bytes > audioWaveformAuditBytes {
		w.stop(ErrAudioWaveformTiming)
		return 0, ErrAudioWaveformTiming
	}
	for len(p) > 0 {
		i := bytes.IndexByte(p, '\n')
		size := len(p)
		if i >= 0 {
			size = i
		}
		if len(w.line)+size > 8192 {
			w.stop(ErrAudioWaveformTiming)
			return 0, ErrAudioWaveformTiming
		}
		w.line = append(w.line, p[:size]...)
		if i < 0 {
			break
		}
		if err := w.record(bytes.TrimSuffix(w.line, []byte("\r"))); err != nil {
			w.stop(err)
			return 0, err
		}
		w.line = w.line[:0]
		p = p[i+1:]
	}
	return n, nil
}

func (w *waveformAuditWriter) finish() error {
	if len(w.line) > 0 {
		if err := w.record(bytes.TrimSuffix(w.line, []byte("\r"))); err != nil {
			return err
		}
	}
	if w.records == 0 || w.next != w.end {
		return ErrAudioWaveformTiming
	}
	return nil
}

type waveformProbeStream struct {
	Index       int    `json:"index"`
	Type        string `json:"codec_type"`
	Codec       string `json:"codec_name"`
	Rate        string `json:"sample_rate"`
	Channels    int    `json:"channels"`
	Layout      string `json:"channel_layout"`
	TimeBase    string `json:"time_base"`
	StartPTS    *int64 `json:"start_pts"`
	StartTime   string `json:"start_time"`
	Duration    string `json:"duration"`
	Disposition struct {
		AttachedPicture int `json:"attached_pic"`
	} `json:"disposition"`
}

type waveformProbe struct {
	Streams []waveformProbeStream `json:"streams"`
	Format  struct {
		Name      string `json:"format_name"`
		StartTime string `json:"start_time"`
		Duration  string `json:"duration"`
	} `json:"format"`
}

func waveformZero(s string, implicit bool) bool {
	if s == "" || s == "N/A" {
		return implicit
	}
	v, e := strconv.ParseFloat(s, 64)
	return e == nil && v == 0
}

func (p waveformProbe) audio(r AudioWaveformRequest) (waveformProbeStream, bool, error) {
	if len(p.Streams) < 1 || len(p.Streams) > 64 {
		return waveformProbeStream{}, false, ErrAudioWaveformUnsupported
	}
	seen := map[int]bool{}
	hasVideo := false
	var first *waveformProbeStream
	for i := range p.Streams {
		s := &p.Streams[i]
		if s.Index < 0 || s.Index > 1023 || seen[s.Index] {
			return waveformProbeStream{}, false, ErrAudioWaveformUnsupported
		}
		seen[s.Index] = true
		if s.Type == "video" && s.Disposition.AttachedPicture == 0 {
			hasVideo = true
		}
		if s.Type == "audio" && first == nil {
			first = s
		}
	}
	if first == nil {
		d, e := strconv.ParseFloat(p.Format.Duration, 64)
		if hasVideo && waveformZero(p.Format.StartTime, false) && e == nil && !math.IsNaN(d) && !math.IsInf(d, 0) && d >= float64(r.EndMS)/1000 {
			return waveformProbeStream{}, false, nil
		}
		return waveformProbeStream{}, false, ErrAudioWaveformUnsupported
	}
	a := *first
	// PCM WAV has an implicit sample-zero origin and often omits start
	// timestamps/layout in ffprobe. Its decoded PTS/layout is still audited.
	wav := p.Format.Name == "wav" && strings.HasPrefix(a.Codec, "pcm_")
	if a.Rate != "48000" || a.Channels < 1 || a.Channels > 2 || a.TimeBase != "1/48000" ||
		(a.StartPTS == nil && !wav) || (a.StartPTS != nil && *a.StartPTS != 0) ||
		!waveformZero(a.StartTime, wav) || !waveformZero(p.Format.StartTime, wav) ||
		(a.Channels == 1 && a.Layout != "mono" && !(wav && a.Layout == "")) ||
		(a.Channels == 2 && a.Layout != "stereo" && !(wav && a.Layout == "")) {
		return waveformProbeStream{}, false, ErrAudioWaveformUnsupported
	}
	duration := a.Duration
	if duration == "" || duration == "N/A" {
		duration = p.Format.Duration
	}
	d, e := strconv.ParseFloat(duration, 64)
	if e != nil || math.IsNaN(d) || math.IsInf(d, 0) || d <= 0 || float64(r.EndMS)/1000 > d+.000001 {
		return waveformProbeStream{}, false, ErrAudioWaveformUnsupported
	}
	return a, true, nil
}

// A capability is a tool-feature check, not a promise to accept all codecs.
func (s *Service) AudioWaveformCapabilities(ctx context.Context) (bool, error) {
	if s == nil {
		return false, ErrAudioWaveformUnsupported
	}
	filters, err := capture(ctx, s.ffmpeg, "-hide_banner", "-filters")
	if err != nil {
		return false, err
	}
	encoders, err := capture(ctx, s.ffmpeg, "-hide_banner", "-encoders")
	if err != nil {
		return false, err
	}
	muxers, err := capture(ctx, s.ffmpeg, "-hide_banner", "-muxers")
	if err != nil {
		return false, err
	}
	return listed(filters, "asettb") && listed(filters, "atrim") && listed(filters, "ashowinfo") && listed(encoders, "pcm_f32le") && listed(muxers, "f32le"), nil
}

func (s *Service) waveformDecoderDigest(ctx context.Context) (string, error) {
	h := sha256.New()
	for _, bin := range []string{s.ffmpeg, s.ffprobe} {
		v, e := capture(ctx, bin, "-hide_banner", "-version")
		if e != nil {
			return "", e
		}
		if len(v) == 0 || len(v) > 64<<10 {
			return "", ErrAudioWaveformUnsupported
		}
		fmt.Fprintf(h, "%d:", len(v))
		_, _ = h.Write(v)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// AnalyzeAudioWaveform is a trusted local adapter, never an HTTP path API.
// The caller must verify source identity before and after this read-only work.
func (s *Service) AnalyzeAudioWaveform(ctx context.Context, path string, r AudioWaveformRequest) (AudioWaveformAnalysis, error) {
	var zero AudioWaveformAnalysis
	if s == nil {
		return zero, ErrAudioWaveformUnsupported
	}
	if err := r.Validate(); err != nil {
		return zero, err
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	select {
	case s.slot <- struct{}{}:
		defer func() { <-s.slot }()
	case <-ctx.Done():
		return zero, ctx.Err()
	}
	local, err := localPath(path)
	if err != nil {
		return zero, err
	}
	raw, err := s.probe(ctx, "-v", "error", "-max_alloc", "67108864", "-threads", "1", "-protocol_whitelist", "file", "-format_whitelist", audioWaveformFormats,
		"-show_entries", "format=format_name,start_time,duration:stream=index,codec_type,codec_name,sample_rate,channels,channel_layout,time_base,start_pts,start_time,duration:stream_disposition=attached_pic", "-of", "json", "-i", local)
	if err != nil {
		return zero, err
	}
	var info waveformProbe
	if json.Unmarshal(raw, &info) != nil {
		return zero, ErrAudioWaveformUnsupported
	}
	a, hasAudio, err := info.audio(r)
	if err != nil {
		return zero, err
	}
	decoder, err := s.waveformDecoderDigest(ctx)
	if err != nil {
		return zero, err
	}
	if !hasAudio {
		return AudioWaveformAnalysis{Status: "no_audio", DecoderSHA256: decoder}, nil
	}
	ctx, deadline := context.WithTimeout(ctx, audioWaveformDecodeTimeout)
	defer deadline()
	ctx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	pcm := newWaveformPCMWriter(ctx, stop, r, a.Channels)
	audit := &waveformAuditWriter{ctx: ctx, stop: stop, next: r.StartMS * 48, end: r.EndMS * 48, channels: a.Channels}
	seek := max(int64(0), r.StartMS-1000)
	args := []string{"-hide_banner", "-nostdin", "-nostats", "-loglevel", "info", "-xerror", "-max_alloc", "67108864", "-copyts",
		"-threads", "1", "-filter_threads", "1", "-protocol_whitelist", "file", "-format_whitelist", audioWaveformFormats}
	if seek > 0 {
		args = append(args, "-ss", seconds(seek))
	}
	// Read at most the requested range + bounded decoder preroll/tail.
	// No asetpts, async resample, silence padding or inferred origin before
	// the PTS audit. Native audio is converted to f32 only at the muxer.
	args = append(args, "-t", seconds(r.EndMS-seek+1000), "-i", local, "-map", fmt.Sprintf("0:%d", a.Index), "-vn", "-sn", "-dn",
		"-af", fmt.Sprintf("asettb=1/48000,atrim=start_pts=%d:end_pts=%d,ashowinfo", r.StartMS*48, r.EndMS*48),
		"-map_metadata", "-1", "-map_chapters", "-1", "-c:a", "pcm_f32le", "-threads:a", "1", "-f", "f32le", "pipe:1")
	cmd := exec.CommandContext(ctx, s.ffmpeg, args...)
	cmd.Stdout, cmd.Stderr = pcm, audit
	cmd.WaitDelay = 5 * time.Second
	err = childproc.Run(cmd)
	if ctx.Err() != nil {
		return zero, context.Cause(ctx)
	}
	if err != nil {
		return zero, fmt.Errorf("waveform decoder failed: %w", ErrAudioWaveformUnsupported)
	}
	if err = audit.finish(); err != nil {
		return zero, err
	}
	out, err := pcm.result(a.Index, decoder)
	if err != nil {
		return zero, err
	}
	return out, nil
}
