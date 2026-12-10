package composition

import (
	"context"
	"encoding/json"
	"fmt"
	"image"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/whiteexcellent/vod-automation/internal/media"
)

const videoFormats = "mov,matroska,webm,mpegts,avi,flv"
const audioFormats = "mov,matroska,webm,mp3,wav"
const maxImageBytes = 16 << 20
const maxPixels = 3840 * 2160

// Each timeline clip is a separate decoder input, including repeated assets.
// Bound aggregate source geometry and use one decoder thread per input.
const maxTimelineVideoPixels = 4 * maxPixels

// Resolver is a trusted adapter, never a user path or URL callback. It must
// verify the registered asset digest and ensure the path remains immutable
// throughout the job. Hold the library's disk-operation lease while rendering.
type Resolver func(ctx context.Context, assetID string) (verifiedLocalPath string, err error)

type InputReport struct {
	AssetID string          `json:"assetId"`
	Kind    string          `json:"kind"`
	Info    media.MediaInfo `json:"info"`
}

type Report struct {
	Version            int             `json:"version"`
	Reencoded          bool            `json:"reencoded"`
	ExpectedDurationMS int64           `json:"expectedDurationMS"`
	Inputs             []InputReport   `json:"inputs"`
	Output             media.MediaInfo `json:"output"`
	Warnings           []string        `json:"warnings"`
}

type resolvedAsset struct {
	path   string
	format string
	info   media.MediaInfo
}

type preparedClip struct {
	clip        Clip
	video       resolvedAsset
	videoStream media.Stream
	audioStream media.Stream
	hasAudio    bool
}

type prepared struct {
	doc           Document
	clips         []preparedClip
	hasAudio      bool
	images        map[string]resolvedAsset
	soundtrack    *resolvedAsset
	width, height int
}

func localPath(p string) (string, error) {
	if !filepath.IsAbs(p) || strings.ContainsAny(p, "\x00\r\n") || strings.HasPrefix(p, "\\\\") || strings.HasPrefix(p, "//") {
		return "", invalid("resolver returned nonlocal path")
	}
	st, err := os.Lstat(p)
	if err != nil {
		return "", err
	}
	if !st.Mode().IsRegular() || st.Size() <= 0 {
		return "", invalid("asset is not a nonempty regular file")
	}
	p, err = filepath.EvalSymlinks(p)
	if err != nil {
		return "", err
	}
	if strings.HasPrefix(p, "\\\\") || strings.HasPrefix(p, "//") {
		return "", invalid("network path")
	}
	return p, nil
}

func cleanInfo(m media.MediaInfo) media.MediaInfo { m.Path = ""; return m }

func (s *Service) prepare(ctx context.Context, d Document, resolve Resolver, report *Report) (prepared, error) {
	p := prepared{doc: d, images: make(map[string]resolvedAsset)}
	paths := make(map[string]string)
	get := func(id string) (string, error) {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if path, ok := paths[id]; ok {
			return path, nil
		}
		path, err := resolve(ctx, id)
		if err != nil {
			return "", fmt.Errorf("resolve asset %s: %w", id, err)
		}
		path, err = localPath(path)
		if err == nil {
			paths[id] = path
		}
		return path, err
	}
	videos := make(map[string]preparedClip)
	var decodedVideoPixels int64
	for i, clip := range d.TimelineClips() {
		c, ok := videos[clip.AssetID]
		if !ok {
			path, err := get(clip.AssetID)
			if err != nil {
				return p, err
			}
			c, err = s.inspectVideo(ctx, path)
			if err != nil {
				return p, fmt.Errorf("clip %d: %w", i+1, err)
			}
			videos[clip.AssetID] = c
			report.Inputs = append(report.Inputs, InputReport{AssetID: clip.AssetID, Kind: "video", Info: cleanInfo(c.video.info)})
		}
		v := c.videoStream
		length := v.DurationSeconds
		if length <= 0 {
			length = c.video.info.DurationSeconds
		}
		if length <= 0 || float64(clip.EndMS)/1000 > length+0.001 {
			return p, invalid(fmt.Sprintf("clip %d exceeds source duration", i+1))
		}
		if float64(clip.EndMS-clip.StartMS)/1000 < 1/v.FPS() {
			return p, invalid(fmt.Sprintf("clip %d shorter than a nominal video frame", i+1))
		}
		decodedVideoPixels += int64(v.Width) * int64(v.Height)
		if decodedVideoPixels > maxTimelineVideoPixels {
			return p, invalid("combined video decoder area")
		}
		c.clip = clip
		p.clips = append(p.clips, c)
		p.hasAudio = p.hasAudio || c.hasAudio
	}
	p.width, p.height = p.clips[0].videoStream.Width, p.clips[0].videoStream.Height
	if d.Canvas != nil {
		p.width, p.height = d.Canvas.Width, d.Canvas.Height
	}
	if err := d.validateLayers(p.width, p.height); err != nil {
		return p, err
	}
	var decodedImagePixels int64
	for _, l := range d.Layers {
		if l.Kind != "image" {
			continue
		}
		a, ok := p.images[l.AssetID]
		if !ok {
			path, err := get(l.AssetID)
			if err != nil {
				return p, err
			}
			a, err = inspectImage(path)
			if err != nil {
				return p, err
			}
			p.images[l.AssetID] = a
			report.Inputs = append(report.Inputs, InputReport{AssetID: l.AssetID, Kind: "image", Info: cleanInfo(a.info)})
		}
		img, _ := a.info.Video()
		decodedImagePixels += int64(img.Width) * int64(img.Height)
		if decodedImagePixels > 2*maxPixels {
			return p, invalid("combined decoded image area")
		}
	}
	if d.Soundtrack != nil {
		path, err := get(d.Soundtrack.AssetID)
		if err != nil {
			return p, err
		}
		a, err := s.inspectAudio(ctx, path)
		if err != nil {
			return p, err
		}
		if float64(d.Soundtrack.SourceStartMS+d.Soundtrack.EndMS-d.Soundtrack.StartMS)/1000 > a.info.DurationSeconds+0.001 {
			return p, invalid("soundtrack exceeds source duration")
		}
		p.soundtrack = &a
		report.Inputs = append(report.Inputs, InputReport{AssetID: d.Soundtrack.AssetID, Kind: "audio", Info: cleanInfo(a.info)})
	}
	return p, nil
}

func (s *Service) inspectVideo(ctx context.Context, path string) (preparedClip, error) {
	var c preparedClip
	info, err := s.media.Probe(ctx, path)
	if err != nil {
		return c, fmt.Errorf("probe source video: %w", err)
	}
	v, ok := info.Video()
	if !ok || !validCanvas(v.Width, v.Height) || v.FPS() < 5 || v.FPS() > 120 ||
		(v.SampleAspectRatio != "" && v.SampleAspectRatio != "1:1" && v.SampleAspectRatio != "0:1") {
		return c, invalid("source video geometry, sample aspect ratio or frame rate")
	}
	// Do not silently tone-map HDR, rotate, or reduce bit depth.
	switch v.PixelFormat {
	case "yuv420p", "yuvj420p", "yuv422p", "yuvj422p", "yuv444p", "yuvj444p", "nv12", "rgb24", "bgr24", "rgba", "bgra":
	default:
		return c, invalid("unsupported source pixel format")
	}
	if v.ColorTransfer == "smpte2084" || v.ColorTransfer == "arib-std-b67" || v.ColorPrimaries == "bt2020" || v.ColorSpace == "bt2020nc" || v.ColorSpace == "bt2020c" {
		return c, invalid("HDR/wide-gamut source is unsupported")
	}
	// The media probe does not expose display-matrix rotation.
	if err = s.checkRotation(ctx, path); err != nil {
		return c, err
	}
	c.video = resolvedAsset{path: path, info: info}
	c.videoStream = v
	c.audioStream, c.hasAudio = info.Audio()
	if c.hasAudio && (c.audioStream.Channels < 1 || c.audioStream.Channels > 2 || c.audioStream.SampleRate < 8000 || c.audioStream.SampleRate > 192000) {
		return c, invalid("unsupported source audio layout")
	}
	return c, nil
}

func inspectImage(path string) (resolvedAsset, error) {
	f, err := os.Open(path)
	if err != nil {
		return resolvedAsset{}, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return resolvedAsset{}, err
	}
	if st.Size() > maxImageBytes {
		return resolvedAsset{}, invalid("image size")
	}
	c, format, err := image.DecodeConfig(io.LimitReader(f, maxImageBytes))
	if err != nil || c.Width < 1 || c.Height < 1 || c.Width > 4096 || c.Height > 4096 || int64(c.Width)*int64(c.Height) > maxPixels {
		return resolvedAsset{}, invalid("PNG/JPEG image dimensions or encoding")
	}
	codec := "png"
	switch format {
	case "png":
	case "jpeg":
		codec = "mjpeg"
	default:
		return resolvedAsset{}, invalid("image format")
	}
	return resolvedAsset{path: path, format: codec, info: media.MediaInfo{Format: format, SizeBytes: st.Size(), Streams: []media.Stream{{Type: "video", Codec: codec, Width: c.Width, Height: c.Height}}}}, nil
}

func inputFlags(formats string, threads int) []string {
	return []string{"-protocol_whitelist", "file", "-format_whitelist", formats, "-threads", strconv.Itoa(threads)}
}

func (s *Service) checkRotation(ctx context.Context, path string) error {
	args := []string{"-v", "error", "-protocol_whitelist", "file", "-format_whitelist", videoFormats, "-select_streams", "v",
		"-show_entries", "stream_side_data=rotation:stream_tags=rotate", "-of", "json", "-i", path}
	raw, err := s.probe(ctx, args...)
	if err != nil {
		return err
	}
	var data struct {
		Streams []struct {
			Side []struct {
				Rotation float64 `json:"rotation"`
			} `json:"side_data_list"`
			Tags struct {
				Rotate string `json:"rotate"`
			} `json:"tags"`
		} `json:"streams"`
	}
	if err = json.Unmarshal(raw, &data); err != nil {
		return err
	}
	for _, st := range data.Streams {
		for _, side := range st.Side {
			if math.Mod(side.Rotation, 360) != 0 {
				return invalid("rotated video is unsupported")
			}
		}
		if st.Tags.Rotate != "" {
			v, e := strconv.ParseFloat(st.Tags.Rotate, 64)
			if e != nil || math.Mod(v, 360) != 0 {
				return invalid("rotated video is unsupported")
			}
		}
	}
	return nil
}

func (s *Service) inspectAudio(ctx context.Context, path string) (resolvedAsset, error) {
	args := []string{"-v", "error", "-protocol_whitelist", "file", "-format_whitelist", audioFormats, "-select_streams", "a:0", "-show_entries", "format=format_name,duration:stream=index,codec_name,channels,sample_rate,duration", "-of", "json", "-i", path}
	raw, err := s.probe(ctx, args...)
	if err != nil {
		return resolvedAsset{}, err
	}
	var data struct {
		Format struct {
			Name     string `json:"format_name"`
			Duration string `json:"duration"`
		} `json:"format"`
		Streams []struct {
			Index    int    `json:"index"`
			Codec    string `json:"codec_name"`
			Channels int    `json:"channels"`
			Rate     string `json:"sample_rate"`
			Duration string `json:"duration"`
		} `json:"streams"`
	}
	if err = json.Unmarshal(raw, &data); err != nil {
		return resolvedAsset{}, err
	}
	if len(data.Streams) != 1 {
		return resolvedAsset{}, invalid("soundtrack must contain audio")
	}
	a := data.Streams[0]
	rate, _ := strconv.Atoi(a.Rate)
	dur, _ := strconv.ParseFloat(a.Duration, 64)
	if dur <= 0 {
		dur, _ = strconv.ParseFloat(data.Format.Duration, 64)
	}
	if rate < 8000 || rate > 192000 || a.Channels < 1 || a.Channels > 2 || dur <= 0 || math.IsInf(dur, 0) || math.IsNaN(dur) {
		return resolvedAsset{}, invalid("soundtrack audio layout or duration")
	}
	st, err := os.Stat(path)
	if err != nil {
		return resolvedAsset{}, err
	}
	info := media.MediaInfo{Format: data.Format.Name, SizeBytes: st.Size(), DurationSeconds: dur, Streams: []media.Stream{{Index: a.Index, Type: "audio", Codec: a.Codec, Channels: a.Channels, SampleRate: rate, DurationSeconds: dur}}}
	return resolvedAsset{path: path, info: info}, nil
}

func seconds(ms int64) string { return fmt.Sprintf("%d.%03d", ms/1000, ms%1000) }
func gain(n int) string       { return fmt.Sprintf("%d.%03d", n/1000, n%1000) }
func enable(l Layer) string {
	return fmt.Sprintf("enable='gte(t,%s)*lt(t,%s)'", seconds(l.StartMS), seconds(l.EndMS))
}

// graph creates only generated filenames and numeric/filter literals. User
// text is in an isolated UTF-8 text file with drawtext expansion disabled.
func (p prepared) graph(work string, threads int) ([]string, string, bool, error) {
	d := p.doc
	duration := seconds(d.DurationMS())
	var args, graph, videoLabels, originalLabels []string
	audioBase := "aresample=48000:async=1:first_pts=0,aformat=sample_fmts=fltp:channel_layouts=stereo"
	var offsetMS int64
	multi := len(p.clips) > 1
	decodeThreads := threads
	if multi {
		decodeThreads = 1
	}
	for i, c := range p.clips {
		clipDuration := seconds(c.clip.EndMS - c.clip.StartMS)
		args = append(args, inputFlags(videoFormats, decodeThreads)...)
		args = append(args, "-max_pixels", strconv.Itoa(maxPixels), "-noautorotate", "-ss", seconds(c.clip.StartMS), "-t", clipDuration, "-i", c.video.path)
		// Accurate input seeking rebases both streams to the selected start.
		// Keep their relative PTS; resetting audio and video independently
		// would erase a real leading audio delay or fractional frame offset.
		video := fmt.Sprintf("[%d:%d]trim=start=0:end=%s", i, c.videoStream.Index, clipDuration)
		if p.width != c.videoStream.Width || p.height != c.videoStream.Height {
			video += fmt.Sprintf(",scale=%d:%d:force_original_aspect_ratio=decrease:force_divisible_by=2:flags=lanczos,pad=%d:%d:(ow-iw)/2:(oh-ih)/2:color=black", p.width, p.height, p.width, p.height)
		}
		video += ",setsar=1"
		label := "v0"
		if multi {
			label = fmt.Sprintf("clipv%d", i)
			// Shift each source onto the exact requested timeline. Interleave
			// preserves frame timestamps without forcing one rate or allowing
			// rounded segment durations to accumulate between cuts.
			video += fmt.Sprintf(",format=yuv420p,settb=AVTB,setpts=PTS+%d", offsetMS*1000)
			// A sparse VFR source can pass duration checks yet decode no
			// frames in a selected range. Write a bounded marker from the
			// first real frame of each input before allowing publication.
			video += fmt.Sprintf(",metadata=mode=delete:key=vod.timeline.present,metadata=mode=add:key=vod.timeline.present:value=1:enable='eq(n,0)',metadata=mode=print:key=vod.timeline.present:file=clip%02d.audit:enable='eq(n,0)',metadata=mode=delete:key=vod.timeline.present", i)
		}
		graph = append(graph, video+"["+label+"]")
		videoLabels = append(videoLabels, "["+label+"]")
		if p.hasAudio {
			audioLabel := "aorig"
			if multi {
				audioLabel = fmt.Sprintf("clipa%d", i)
			}
			if c.hasAudio {
				// A source may have an audio stream but the selected cut
				// may contain no samples. A finite silent bed fixes the
				// audio timeline even when an input ends before the cut.
				rawLabel, silentLabel := fmt.Sprintf("rawa%d", i), fmt.Sprintf("silenta%d", i)
				graph = append(graph, fmt.Sprintf("[%d:%d]atrim=start=0:end=%s,%s,volume=%s[%s]",
					i, c.audioStream.Index, clipDuration, audioBase, gain(d.OriginalGain()), rawLabel))
				graph = append(graph, fmt.Sprintf("anullsrc=r=48000:cl=stereo:d=%s,aformat=sample_fmts=fltp:channel_layouts=stereo[%s]", clipDuration, silentLabel))
				graph = append(graph, fmt.Sprintf("[%s][%s]amix=inputs=2:duration=first:normalize=0:dropout_transition=0,atrim=duration=%s[%s]", silentLabel, rawLabel, clipDuration, audioLabel))
			} else {
				graph = append(graph, fmt.Sprintf("anullsrc=r=48000:cl=stereo:d=%s,aformat=sample_fmts=fltp:channel_layouts=stereo[%s]", clipDuration, audioLabel))
			}
			originalLabels = append(originalLabels, "["+audioLabel+"]")
		}
		offsetMS += c.clip.EndMS - c.clip.StartMS
	}
	if multi {
		graph = append(graph, strings.Join(videoLabels, "")+fmt.Sprintf("interleave=n=%d:duration=longest[v0]", len(p.clips)))
		if p.hasAudio {
			graph = append(graph, strings.Join(originalLabels, "")+fmt.Sprintf("concat=n=%d:v=0:a=1[aorig]", len(p.clips)))
		}
	}
	current := "v0"
	inputIndex := len(p.clips)
	for i, l := range d.Layers {
		next := fmt.Sprintf("v%d", i+1)
		switch l.Kind {
		case "text":
			name := fmt.Sprintf("text%02d.txt", i)
			if err := os.WriteFile(filepath.Join(work, name), []byte(l.Text), 0600); err != nil {
				return nil, "", false, err
			}
			graph = append(graph, fmt.Sprintf("[%s]drawtext=fontfile=font.ttf:textfile=%s:expansion=none:fontcolor=0x%s:fontsize=%d:x=%d:y=%d:%s[%s]",
				current, name, l.Color[1:], l.FontSize, l.X, l.Y, enable(l), next))
		case "image":
			a := p.images[l.AssetID]
			args = append(args, "-protocol_whitelist", "file", "-format_whitelist", "image2", "-f", "image2", "-pattern_type", "none", "-threads", "1", "-max_pixels", strconv.Itoa(maxPixels), "-c:v", a.format, "-i", a.path)
			img := fmt.Sprintf("img%d", i)
			graph = append(graph, fmt.Sprintf("[%d:v:0]scale=%d:%d:force_original_aspect_ratio=decrease:flags=lanczos,format=rgba,setsar=1[%s]", inputIndex, l.Width, l.Height, img))
			graph = append(graph, fmt.Sprintf("[%s][%s]overlay=x=%d:y=%d:eof_action=repeat:repeatlast=1:shortest=0:%s[%s]", current, img, l.X, l.Y, enable(l), next))
			inputIndex++
		}
		current = next
	}
	videoFade := fmt.Sprintf("[%s]null", current)
	if d.FadeInMS > 0 {
		videoFade += ",fade=t=in:st=0:d=" + seconds(d.FadeInMS)
	}
	if d.FadeOutMS > 0 {
		videoFade += ",fade=t=out:st=" + seconds(d.DurationMS()-d.FadeOutMS) + ":d=" + seconds(d.FadeOutMS)
	}
	graph = append(graph, videoFade+",format=yuv420p[vout]")
	audioLabels := []string{}
	if p.hasAudio {
		audioLabels = append(audioLabels, "[aorig]")
	}
	if st := d.Soundtrack; st != nil {
		trackDuration := seconds(st.EndMS - st.StartMS)
		args = append(args, inputFlags(audioFormats, 1)...)
		args = append(args, "-ss", seconds(st.SourceStartMS), "-t", trackDuration, "-i", p.soundtrack.path)
		a, _ := p.soundtrack.info.Audio()
		graph = append(graph, fmt.Sprintf("[%d:%d]atrim=start=0:end=%s,%s,volume=%s,adelay=%d:all=1,apad=whole_dur=%s,atrim=duration=%s[atrack]",
			inputIndex, a.Index, trackDuration, audioBase, gain(st.VolumePermille), st.StartMS, duration, duration))
		audioLabels = append(audioLabels, "[atrack]")
	}
	hasAudio := len(audioLabels) > 0
	if hasAudio {
		audio := strings.Join(audioLabels, "")
		if len(audioLabels) == 2 {
			audio += "amix=inputs=2:duration=longest:normalize=0"
		} else {
			audio += "anull"
		}
		if d.FadeInMS > 0 {
			audio += ",afade=t=in:st=0:d=" + seconds(d.FadeInMS)
		}
		if d.FadeOutMS > 0 {
			audio += ",afade=t=out:st=" + seconds(d.DurationMS()-d.FadeOutMS) + ":d=" + seconds(d.FadeOutMS)
		}
		graph = append(graph, audio+",atrim=duration="+duration+"[aout]")
	}
	return args, strings.Join(graph, ";\n"), hasAudio, nil
}
