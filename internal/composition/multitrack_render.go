package composition

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/media"
)

const MaxMultitrackOutputBytes int64 = 1 << 30
const maxMultitrackASSBytes int64 = 32 << 20

// Options are trusted Core adapters, never document fields. BeforePublish
// rechecks source integrity and the current job lease after output verification.
// GraphicsPath is an immutable, verified, section-relative PNG/RGBA MOV with
// exactly the canvas and frame clock. It is composited after the ASS overlay.
type MultitrackRenderOptions struct {
	BeforePublish func(context.Context) error
	WriteASS      func(context.Context, io.Writer) error
	GraphicsPath  string
}

type multitrackPreparedLayer struct {
	kind         string
	layer        MultitrackLayer
	asset        resolvedAsset
	video, audio media.Stream
	hasAudio     bool
	// Nonzero only for an explicitly planned range; source timestamps are
	// audited before cadence conversion.
	rangeSourceRate int
	rangePrerollMS  int64
}

func (s *Service) prepareMultitrack(ctx context.Context, d MultitrackDocument, resolve Resolver, report *Report) ([]multitrackPreparedLayer, error) {
	var out []multitrackPreparedLayer
	cache := map[MultitrackReference]multitrackPreparedLayer{}
	paths := map[string]string{}
	var sourcePixels int64
	for _, track := range d.Tracks {
		for _, l := range track.Layers {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			p := multitrackPreparedLayer{kind: track.Kind, layer: l}
			if track.Kind == "text" {
				out = append(out, p)
				continue
			}
			ref := MultitrackReference{AssetID: l.AssetID, Kind: track.Kind}
			if cached, ok := cache[ref]; ok {
				p = cached
				p.layer = l
			} else {
				path, ok := paths[l.AssetID]
				var err error
				if !ok {
					path, err = resolve(ctx, l.AssetID)
					if err != nil {
						return nil, fmt.Errorf("resolve asset %s: %w", l.AssetID, err)
					}
					path, err = localPath(path)
					if err != nil {
						return nil, err
					}
					paths[l.AssetID] = path
				}
				switch track.Kind {
				case "video":
					c, e := s.inspectVideo(ctx, path)
					if e != nil {
						return nil, e
					}
					p.asset, p.video, p.audio, p.hasAudio = c.video, c.videoStream, c.audioStream, c.hasAudio
				case "image":
					a, e := inspectImage(path)
					if e != nil {
						return nil, e
					}
					p.asset = a
					p.video, _ = a.info.Video()
				case "audio":
					a, e := s.inspectAudio(ctx, path)
					if e != nil {
						return nil, e
					}
					p.asset = a
					p.audio, p.hasAudio = a.info.Audio()
				}
				cache[ref] = p
				report.Inputs = append(report.Inputs, InputReport{AssetID: l.AssetID, Kind: track.Kind, Info: cleanInfo(p.asset.info)})
			}
			if track.Kind == "video" || track.Kind == "audio" {
				length := p.video.DurationSeconds
				if track.Kind == "audio" {
					length = p.audio.DurationSeconds
				}
				if length <= 0 {
					length = p.asset.info.DurationSeconds
				}
				if length <= 0 || float64(l.SourceStartMS+l.DurationMS)/1000 > length+.001 {
					return nil, invalid("multitrack layer exceeds source duration")
				}
			}
			if multitrackVisual(track.Kind) {
				sourcePixels += int64(p.video.Width) * int64(p.video.Height)
				if sourcePixels > maxTimelineVideoPixels {
					return nil, invalid("multitrack combined decoded source area")
				}
			}
			out = append(out, p)
		}
	}
	return out, nil
}

func multitrackNumber(v float64) string {
	// All values come from finite, bounded validation or computed constants.
	return strconv.FormatFloat(v, 'f', 9, 64)
}

// Generate the same piecewise-linear function as multitrackAt. t is an
// internal, generated expression in milliseconds (never document text).
func multitrackExpression(base float64, keys []MultitrackKeyframe, t string) string {
	points := multitrackKeys(base, keys)
	expr := multitrackNumber(points[len(points)-1].Value)
	for i := len(points) - 1; i > 0; i-- {
		a, b := points[i-1], points[i]
		segment := fmt.Sprintf("(%s+(%s)*clip(((%s)-%d)/%d,0,1))",
			multitrackNumber(a.Value), multitrackNumber(b.Value-a.Value), t, a.TimeMS, b.TimeMS-a.TimeMS)
		expr = fmt.Sprintf("if(lt((%s),%d),%s,%s)", t, b.TimeMS, segment, expr)
	}
	return expr
}

func multitrackFadeExpression(l MultitrackLayer, t string) string {
	expr := "1"
	if l.FadeInMS > 0 {
		expr = fmt.Sprintf("min(%s,(%s)/%d)", expr, t, l.FadeInMS)
	}
	if l.FadeOutMS > 0 {
		expr = fmt.Sprintf("min(%s,(%d-(%s))/%d)", expr, l.DurationMS, t, l.FadeOutMS)
	}
	return "max(0," + expr + ")"
}

func multitrackEnvelope(base float64, keys []MultitrackKeyframe, l MultitrackLayer, t string) string {
	return "(" + multitrackExpression(base, keys, t) + ")*(" + multitrackFadeExpression(l, t) + ")"
}

func multitrackDynamic(keys []MultitrackKeyframe, l MultitrackLayer) bool {
	return len(keys) > 0 || l.FadeInMS > 0 || l.FadeOutMS > 0
}

func multitrackFrames(ms int64, fps int) int64 { return ms * int64(fps) / 1000 }

func multitrackGraph(work string, d MultitrackDocument, layers []multitrackPreparedLayer, ass bool) ([]string, string, bool, error) {
	return multitrackGraphRange(work, d, layers, ass, nil, "")
}

func multitrackGraphRange(work string, d MultitrackDocument, layers []multitrackPreparedLayer, ass bool, phases map[string]multitrackLayerPhase, graphicsPath string) ([]string, string, bool, error) {
	duration := seconds(d.DurationMS)
	fps := strconv.Itoa(d.FPS)
	bg := d.Background
	if bg == "" {
		bg = "#000000"
	}
	graph := []string{fmt.Sprintf("color=c=0x%s:s=%dx%d:r=%s:d=%s,format=rgba,settb=expr=1/%s,setpts=N[vbase]", bg[1:], d.Canvas.Width, d.Canvas.Height, fps, duration, fps)}
	var args, audioLabels []string
	current := "vbase"
	inputIndex := 0
	for i, p := range layers {
		l, k := p.layer, p.layer.Keyframes
		original := l
		phase := phases[l.ID]
		if phases != nil {
			original.DurationMS = phase.originalDurationMS
		}
		localClock := func(t string) string {
			if phase.localStartMS == 0 {
				return t
			}
			return fmt.Sprintf("(%s+%d)", t, phase.localStartMS)
		}
		idx := -1
		layerDuration := seconds(l.DurationMS)
		seek := seconds(l.SourceStartMS - p.rangePrerollMS)
		inputDuration := seconds(l.DurationMS + p.rangePrerollMS)
		frames := multitrackFrames(l.DurationMS, d.FPS)
		switch p.kind {
		case "video":
			idx = inputIndex
			inputIndex++
			args = append(args, inputFlags(videoFormats, 1)...)
			args = append(args, "-max_pixels", strconv.Itoa(maxPixels), "-noautorotate", "-ss", seek, "-t", inputDuration, "-i", p.asset.path)
		case "image":
			idx = inputIndex
			inputIndex++
			args = append(args, "-protocol_whitelist", "file", "-format_whitelist", "image2", "-f", "image2", "-pattern_type", "none", "-threads", "1", "-max_pixels", strconv.Itoa(maxPixels), "-c:v", p.asset.format, "-i", p.asset.path)
		case "audio":
			idx = inputIndex
			inputIndex++
			args = append(args, inputFlags(audioFormats, 1)...)
			args = append(args, "-ss", seek, "-t", inputDuration, "-i", p.asset.path)
		}
		if multitrackVisual(p.kind) {
			w, h, sw, sh := multitrackSurface(l)
			maxW, maxH := w, h
			animatedScale := len(k.Scale) > 0
			if animatedScale {
				// Fit the unscaled source first. After frame timestamps have
				// been normalized, resize the complete alpha-preserving box
				// and center it within a fixed, bounded overlay surface.
				w, h = l.Width, l.Height
			}
			var visual string
			if p.kind == "text" {
				name := fmt.Sprintf("mttext%02d.txt", i)
				if err := os.WriteFile(filepath.Join(work, name), []byte(l.Text), 0600); err != nil {
					return nil, "", false, err
				}
				// The text is data read from a fixed generated filename. It
				// is never interpolated into a filter graph.
				visual = fmt.Sprintf("color=c=black@0.0:s=%dx%d:r=%s:d=%s,format=rgba,drawtext=fontfile=font.ttf:textfile=%s:expansion=none:fontcolor=0x%s:fontsize=%d:x=(w-text_w)/2:y=(h-text_h)/2",
					l.Width, l.Height, fps, layerDuration, name, l.Color[1:], l.FontSize)
				if w != l.Width || h != l.Height {
					visual += fmt.Sprintf(",scale=%d:%d:flags=lanczos", w, h)
				}
			} else {
				visual = fmt.Sprintf("[%d:%d]", idx, p.video.Index)
				if p.kind == "video" {
					// Normalize to the explicitly requested output cadence.
					// Preserve the selected seek origin, then trim to exact
					// frame count; the audit marker below catches no/short input.
					if phases != nil {
						// Seek with bounded decoder preroll, then subtract the
						// intended offset, never the first actual frame PTS.
						// Audit actual decoded timestamps before fps can conceal
						// a seek shift, variable cadence or missing raw frame.
						rate := p.rangeSourceRate
						rawFrames := (l.DurationMS*int64(rate) + 999) / 1000
						visual += fmt.Sprintf("trim=start=%s:duration=%s,setpts=PTS-%s/TB,", seconds(p.rangePrerollMS), layerDuration, seconds(p.rangePrerollMS))
						visual += fmt.Sprintf("metadata=mode=delete:key=vod.multitrack.phase,metadata=mode=add:key=vod.multitrack.phase:value=1:enable='gt(abs(t-n/%d),0.001)',metadata=mode=print:key=vod.multitrack.phase:file=mt%02d.phase,metadata=mode=delete:key=vod.multitrack.phase,", rate, i)
						visual += fmt.Sprintf("metadata=mode=delete:key=vod.multitrack.raw,metadata=mode=add:key=vod.multitrack.raw:value=1:enable='eq(n,%d)',metadata=mode=print:key=vod.multitrack.raw:file=mt%02d.raw,metadata=mode=delete:key=vod.multitrack.raw,", rawFrames-1, i)
					} else {
						visual += fmt.Sprintf("trim=duration=%s,", layerDuration)
					}
					visual += fmt.Sprintf("fps=fps=%s:start_time=0:round=near:eof_action=round,", fps)
				}
				visual += fmt.Sprintf("format=rgba,scale=%d:%d:force_original_aspect_ratio=decrease:force_divisible_by=2:flags=lanczos,pad=%d:%d:(ow-iw)/2:(oh-ih)/2:color=black@0.0", w, h, w, h)
				if p.kind == "image" {
					visual += ",loop=loop=-1:size=1:start=0"
				}
			}
			visual += fmt.Sprintf(",setsar=1,trim=end_frame=%d,settb=expr=1/%s,setpts=N", frames, fps)
			if animatedScale {
				scale := multitrackExpression(multitrackValue(l.Scale, 1), k.Scale, localClock("t*1000"))
				visual += fmt.Sprintf(",scale=w='max(2,2*floor(%d*(%s)/2+0.5))':h='max(2,2*floor(%d*(%s)/2+0.5))':eval=frame:flags=lanczos,pad=%d:%d:(ow-iw)/2:(oh-ih)/2:color=black@0.0:eval=frame,setsar=1", l.Width, scale, l.Height, scale, maxW, maxH)
			}
			if multitrackRotated(l) {
				angle := multitrackExpression(multitrackValue(l.Rotation, 0), k.Rotation, localClock("t*1000"))
				visual += fmt.Sprintf(",rotate=angle='(%s)*PI/180':ow=%d:oh=%d:c=black@0.0", angle, sw, sh)
			}
			opacity := multitrackValue(l.Opacity, 1)
			if multitrackDynamic(k.Opacity, l) {
				// Multiply the existing alpha (including transparent pixels)
				// by the evaluator's envelope, without altering RGB channels.
				e := multitrackEnvelope(opacity, k.Opacity, original, localClock("T*1000"))
				visual += ",format=gbrap,geq=r='r(X,Y)':g='g(X,Y)':b='b(X,Y)':a='alpha(X,Y)*(" + e + ")',format=rgba"
			} else if opacity != 1 {
				visual += ",colorchannelmixer=aa=" + multitrackNumber(opacity)
			}
			if p.kind == "video" {
				visual += fmt.Sprintf(",metadata=mode=delete:key=vod.multitrack.present,metadata=mode=add:key=vod.multitrack.present:value=1:enable='eq(n,%d)',metadata=mode=print:key=vod.multitrack.present:file=mt%02d.audit:enable='eq(n,%d)',metadata=mode=delete:key=vod.multitrack.present", frames-1, i, frames-1)
			}
			label := fmt.Sprintf("layer%d", i)
			visual += fmt.Sprintf(",settb=expr=1/%s,setpts=PTS+%d[%s]", fps, multitrackFrames(l.StartMS, d.FPS), label)
			graph = append(graph, visual)
			x := multitrackExpression(multitrackValue(l.X, float64(d.Canvas.Width)/2), k.X, localClock(fmt.Sprintf("t*1000-%d", l.StartMS)))
			y := multitrackExpression(multitrackValue(l.Y, float64(d.Canvas.Height)/2), k.Y, localClock(fmt.Sprintf("t*1000-%d", l.StartMS)))
			// Half-frame tolerance is strictly less than the next canvas frame
			// and avoids float rounding at exact half-open interval boundaries.
			start := float64(l.StartMS)/1000 - .5/float64(d.FPS)
			end := float64(l.StartMS+l.DurationMS)/1000 - .5/float64(d.FPS)
			next := fmt.Sprintf("v%d", i)
			graph = append(graph, fmt.Sprintf("[%s][%s]overlay=x='floor((%s)-overlay_w/2+0.5)':y='floor((%s)-overlay_h/2+0.5)':eval=frame:format=rgb:alpha=straight:eof_action=pass:repeatlast=0:shortest=0:enable='gte(t,%s)*lt(t,%s)'[%s]",
				current, label, x, y, multitrackNumber(start), multitrackNumber(end), next))
			current = next
		}
		if p.hasAudio && multitrackAudio(p.kind) {
			raw, silent, local, label := fmt.Sprintf("raw%d", i), fmt.Sprintf("sil%d", i), fmt.Sprintf("loc%d", i), fmt.Sprintf("aud%d", i)
			audioTrim := fmt.Sprintf("atrim=duration=%s", layerDuration)
			if phases != nil {
				audioTrim = fmt.Sprintf("atrim=start=%s:duration=%s,asetpts=PTS-%s/TB", seconds(p.rangePrerollMS), layerDuration, seconds(p.rangePrerollMS))
			}
			graph = append(graph, fmt.Sprintf("[%d:%d]%s,aresample=48000:async=1:first_pts=0,aformat=sample_fmts=fltp:channel_layouts=stereo[%s]", idx, p.audio.Index, audioTrim, raw))
			graph = append(graph, fmt.Sprintf("anullsrc=r=48000:cl=stereo:d=%s,aformat=sample_fmts=fltp:channel_layouts=stereo[%s]", layerDuration, silent))
			a := fmt.Sprintf("[%s][%s]amix=inputs=2:duration=first:normalize=0:dropout_transition=0,atrim=duration=%s,asetpts=N/SR/TB", silent, raw, layerDuration)
			g := multitrackValue(l.Gain, 1)
			if multitrackDynamic(k.Gain, l) {
				expr := multitrackEnvelope(g, k.Gain, original, localClock("t*1000"))
				a += fmt.Sprintf(",aeval=exprs='val(0)*(%s)|val(1)*(%s)':channel_layout=stereo,aformat=sample_fmts=fltp:channel_layouts=stereo", expr, expr)
			} else {
				a += ",volume=" + multitrackNumber(g)
			}
			graph = append(graph, a+"["+local+"]")
			// Explicit leading PCM silence keeps the layer's time origin even
			// when a later amix negotiates different packet sizes. adelay's
			// timestamp/padding behavior can lose the common delay in that graph.
			shifted := "[" + local + "]"
			if l.StartMS > 0 {
				lead, placed := fmt.Sprintf("lead%d", i), fmt.Sprintf("placed%d", i)
				graph = append(graph, fmt.Sprintf("anullsrc=r=48000:cl=stereo:d=%s,aformat=sample_fmts=fltp:channel_layouts=stereo[%s]", seconds(l.StartMS), lead))
				graph = append(graph, fmt.Sprintf("[%s][%s]concat=n=2:v=0:a=1[%s]", lead, local, placed))
				shifted = "[" + placed + "]"
			}
			graph = append(graph, fmt.Sprintf("%sasetpts=N/SR/TB,apad=whole_dur=%s,atrim=duration=%s,asetpts=N/SR/TB[%s]", shifted, duration, duration, label))
			audioLabels = append(audioLabels, "["+label+"]")
		}
	}
	v := fmt.Sprintf("[%s]format=yuv420p", current)
	if ass {
		v += ",ass=filename=chat.ass"
	}
	if graphicsPath != "" {
		args = append(args, inputFlags("mov", 1)...)
		args = append(args, "-max_pixels", strconv.Itoa(maxMultitrackPixels), "-noautorotate", "-c:v", "png", "-i", graphicsPath)
		graph = append(graph, v+",format=rgba[mtgraphicsbase]",
			fmt.Sprintf("[%d:v:0]format=rgba,setsar=1,settb=expr=1/%s,setpts=N[mtgraphicsasset]", inputIndex, fps),
			"[mtgraphicsbase][mtgraphicsasset]overlay=x=0:y=0:format=rgb:alpha=straight:shortest=1:repeatlast=0,format=yuv420p[vout]")
	} else {
		graph = append(graph, v+",format=yuv420p[vout]")
	}
	hasAudio := len(audioLabels) > 0
	if hasAudio {
		a := strings.Join(audioLabels, "")
		if len(audioLabels) > 1 {
			a += fmt.Sprintf("amix=inputs=%d:duration=longest:normalize=0:dropout_transition=0", len(audioLabels))
		} else {
			a += "anull"
		}
		// Gain is not auto-normalized; cap the mix only at the digital
		// clipping boundary to keep a bounded PCM range.
		a += ",aeval=exprs='clip(val(0),-1,1)|clip(val(1),-1,1)':channel_layout=stereo,aformat=sample_fmts=fltp:channel_layouts=stereo,atrim=duration=" + duration + "[aout]"
		graph = append(graph, a)
	}
	return args, strings.Join(graph, ";\n"), hasAudio, nil
}

func (s *Service) MultitrackCapabilities(ctx context.Context) (bool, error) {
	caps, err := s.Capabilities(ctx)
	if err != nil {
		return false, err
	}
	if !caps.H264 || !caps.AAC || !caps.Text || !caps.Image || !caps.Soundtrack {
		return false, nil
	}
	filters, err := capture(ctx, s.ffmpeg, "-hide_banner", "-filters")
	if err != nil {
		return false, err
	}
	for _, name := range []string{"color", "scale", "pad", "setsar", "format", "fps", "trim", "settb", "setpts", "overlay", "rotate", "geq", "colorchannelmixer", "drawtext", "metadata", "loop", "anullsrc", "atrim", "aresample", "aformat", "asetpts", "aeval", "concat", "apad", "amix", "volume"} {
		if !listed(filters, name) {
			return false, nil
		}
	}
	return true, nil
}

type multitrackLimitedWriter struct {
	w         io.Writer
	remaining int64
}

func (w *multitrackLimitedWriter) Write(p []byte) (int, error) {
	if int64(len(p)) > w.remaining {
		return 0, errors.New("multitrack ASS overlay exceeds byte limit")
	}
	n, err := w.w.Write(p)
	w.remaining -= int64(n)
	return n, err
}

func (s *Service) RenderMultitrack(ctx context.Context, d MultitrackDocument, resolve Resolver, output string) (Report, error) {
	return s.RenderMultitrackWithOptions(ctx, d, resolve, output, MultitrackRenderOptions{})
}

func (s *Service) RenderMultitrackWithOptions(ctx context.Context, d MultitrackDocument, resolve Resolver, output string, opts MultitrackRenderOptions) (report Report, retErr error) {
	if err := d.Validate(); err != nil {
		return report, err
	}
	if d.Version == MultitrackLongVersion {
		return s.RenderMultitrackRangeWithOptions(ctx, d, 0, d.DurationMS, resolve, output, opts)
	}
	return s.renderMultitrack(ctx, d, resolve, output, opts, nil, false)
}

func (s *Service) renderMultitrack(ctx context.Context, d MultitrackDocument, resolve Resolver, output string, opts MultitrackRenderOptions, phases map[string]multitrackLayerPhase, section bool) (report Report, retErr error) {
	if resolve == nil && len(d.References()) > 0 {
		return report, invalid("nil multitrack resolver")
	}
	ctx, cancel := context.WithTimeout(ctx, min(s.cfg.Timeout, 30*time.Minute))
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
	report.Version = d.Version
	report.Reencoded = true
	report.ExpectedDurationMS = d.DurationMS
	report.Warnings = []string{
		"V2 deliberately samples the timeline at its explicit fixed output frame rate. Source cadence may be resampled.",
		"Software H.264 CRF 18, 8-bit yuv420p; audio, when present, uses stereo 48 kHz AAC. Overlapping gains mix without normalization and clip at the digital limit.",
		"Visual source aspect ratio is fitted within the selected box; text uses a local system font. Animated scale is not supported.",
	}
	if phases != nil {
		report.Warnings[0] = "Range output is independently encoded at the document frame rate, with zero-based PTS and original layer effect clocks. Only verified source cadence and seek phase are accepted."
		if d.Version == MultitrackLongVersion {
			report.Warnings[2] = "Visual sources fit within the selected box; text uses a local system font. Animated scale uses a bounded fixed overlay surface."
		}
	}
	expected := float64(d.DurationMS) / 1000
	s.progress(Progress{Phase: "validating", ExpectedSeconds: expected})
	layers, err := s.prepareMultitrack(ctx, d, resolve, &report)
	if err != nil {
		return report, err
	}
	if phases != nil {
		if err = prepareMultitrackRangeSources(layers, phases); err != nil {
			return report, err
		}
	}
	ok, err := s.MultitrackCapabilities(ctx)
	if err != nil {
		return report, err
	}
	if !ok {
		return report, errors.New("required multitrack FFmpeg filters, font or software encoders unavailable")
	}
	if section {
		if ok, err = s.fullRenderExtraCapabilities(ctx); err != nil || !ok {
			if err != nil {
				return report, err
			}
			return report, errors.New("required lossless section encoder or concat demuxer unavailable")
		}
		report.Warnings[1] = "Independent H.264 section with lossless ALAC (16-bit PCM, 48 kHz stereo), including silence; final audio is encoded once."
	}
	work, err := os.MkdirTemp(filepath.Dir(target), ".vod-multitrack-")
	if err != nil {
		return report, err
	}
	defer func() {
		if e := os.RemoveAll(work); e != nil {
			if retErr != nil {
				retErr = errors.Join(retErr, e)
			} else {
				report.Warnings = append(report.Warnings, "temporary directory cleanup failed")
			}
		}
	}()
	for _, p := range layers {
		if p.kind == "text" {
			if err = stageFont(work); err != nil {
				return report, err
			}
			break
		}
	}
	if opts.WriteASS != nil {
		filters, e := capture(ctx, s.ffmpeg, "-hide_banner", "-filters")
		if e != nil {
			return report, e
		}
		if !listed(filters, "ass") {
			return report, errors.New("FFmpeg ASS overlay unavailable")
		}
		f, e := os.OpenFile(filepath.Join(work, "chat.ass"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if e != nil {
			return report, e
		}
		w := &multitrackLimitedWriter{w: f, remaining: maxMultitrackASSBytes}
		e = opts.WriteASS(ctx, w)
		if e = errors.Join(e, f.Close()); e != nil {
			return report, e
		}
		if w.remaining == maxMultitrackASSBytes {
			return report, invalid("empty ASS overlay")
		}
	}
	graphicsPath := ""
	if opts.GraphicsPath != "" {
		graphicsPath, err = s.validateMultitrackGraphics(ctx, d, opts.GraphicsPath)
		if err != nil {
			return report, err
		}
	}
	args, graph, hasAudio, err := multitrackGraphRange(work, d, layers, opts.WriteASS != nil, phases, graphicsPath)
	if err != nil {
		return report, err
	}
	if section && !hasAudio {
		graph += ";\nanullsrc=r=48000:cl=stereo:d=" + seconds(d.DurationMS) + ",aformat=sample_fmts=s16:channel_layouts=stereo[aout]"
		hasAudio = true
	}
	if len(graph) > 256<<10 {
		return report, invalid("multitrack generated graph limit")
	}
	if err = os.WriteFile(filepath.Join(work, "graph.txt"), []byte(graph), 0600); err != nil {
		return report, err
	}
	temp := filepath.Join(work, "output.mp4")
	limit := min(s.cfg.MaxOutputBytes, MaxMultitrackOutputBytes)
	args = append(args, "-/filter_complex", "graph.txt", "-map", "[vout]", "-c:v", "libx264", "-preset", "veryfast", "-crf", "18",
		"-threads:v", strconv.Itoa(s.cfg.Threads), "-fps_mode:v", "passthrough", "-enc_time_base:v", "filter", "-pix_fmt", "yuv420p")
	if section {
		// Every section starts with an independent IDR. No B-frame reorder
		// delay at section boundaries; common exact MP4 video timescale.
		args = append(args, "-bf", "0", "-g", "120", "-keyint_min", "120", "-sc_threshold", "0", "-video_track_timescale", "90000", "-movie_timescale", "1000",
			"-map", "[aout]", "-c:a", "alac", "-sample_fmt:a", "s16p", "-ar", "48000", "-ac", "2", "-threads:a", "1")
	} else if hasAudio {
		args = append(args, "-map", "[aout]", "-c:a", "aac", "-b:a", "192k", "-threads:a", "1")
	}
	args = append(args, "-map_metadata", "-1", "-map_chapters", "-1", "-t", seconds(d.DurationMS), "-fs", strconv.FormatInt(limit, 10), "-f", "mp4", temp)
	encoder := *s
	encoder.cfg.MaxOutputBytes = limit
	s.progress(Progress{Phase: "encoding", ExpectedSeconds: expected})
	if err = encoder.encode(ctx, work, temp, d.DurationMS, args...); err != nil {
		return report, err
	}
	for i, p := range layers {
		if p.kind != "video" {
			continue
		}
		marker, e := os.ReadFile(filepath.Join(work, fmt.Sprintf("mt%02d.audit", i)))
		if e != nil || len(marker) > 4096 || !bytes.Contains(marker, []byte("vod.multitrack.present=1")) {
			return report, invalid("multitrack video interval did not produce all requested frames")
		}
		if phases != nil {
			// Stat instead of reading a potentially large failure log.
			bad, e := os.Stat(filepath.Join(work, fmt.Sprintf("mt%02d.phase", i)))
			if e != nil || bad.Size() != 0 {
				return report, invalid("multitrack source seek phase or decoded cadence differs from fixed grid")
			}
			raw, e := os.ReadFile(filepath.Join(work, fmt.Sprintf("mt%02d.raw", i)))
			if e != nil || len(raw) > 4096 || !bytes.Contains(raw, []byte("vod.multitrack.raw=1")) {
				return report, invalid("multitrack source interval lacks decoded frame coverage")
			}
		}
	}
	s.progress(Progress{Phase: "verifying", ExpectedSeconds: expected})
	out, err := s.media.Probe(ctx, temp)
	if err != nil {
		return report, err
	}
	if out.SizeBytes <= 0 || out.SizeBytes >= limit {
		return report, ErrOutputLimit
	}
	v, ok := out.Video()
	frameCount := multitrackFrames(d.DurationMS, d.FPS)
	if !ok || v.Width != d.Canvas.Width || v.Height != d.Canvas.Height || v.Codec != "h264" || v.PixelFormat != "yuv420p" ||
		math.Abs(v.FPS()-float64(d.FPS)) > .001 || v.FrameCount != frameCount ||
		math.Abs(v.DurationSeconds-expected) > .002 || math.Abs(out.DurationSeconds-expected) > .025 {
		return report, errors.New("multitrack output geometry, cadence or duration differs from requested timeline")
	}
	a, audioPresent := out.Audio()
	audioCodec := "aac"
	if section {
		audioCodec = "alac"
	}
	if audioPresent != hasAudio || audioPresent && (a.Codec != audioCodec || a.Channels != 2 || a.SampleRate != 48000 || math.Abs(a.DurationSeconds-expected) > .025) {
		return report, errors.New("multitrack audio duration or layout differs from requested timeline")
	}
	if section {
		if err = s.auditMultitrackOutput(ctx, temp, d, out, false, []int64{0}); err != nil {
			return report, err
		}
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
		return report, fmt.Errorf("publish multitrack without overwrite: %w", err)
	}
	out.Path = target
	report.Output = out
	s.progress(Progress{Phase: "complete", ExpectedSeconds: expected, ProcessedSeconds: out.DurationSeconds, Bytes: out.SizeBytes})
	return report, nil
}
