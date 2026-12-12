package media

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// Restrict auto-detection to self-contained video containers. In particular,
// a local file named .mp4 must not be allowed to act as a concat/HLS playlist.
const inputFormats = "mov,matroska,webm,mpegts,avi,flv"

func inputRestrictions() []string {
	return []string{"-protocol_whitelist", "file", "-format_whitelist", inputFormats}
}

type Stream struct {
	Index              int      `json:"index"`
	Type               string   `json:"type"`
	Codec              string   `json:"codec"`
	Profile            string   `json:"profile,omitempty"`
	Width              int      `json:"width,omitempty"`
	Height             int      `json:"height,omitempty"`
	PixelFormat        string   `json:"pixelFormat,omitempty"`
	SampleAspectRatio  string   `json:"sampleAspectRatio,omitempty"`
	DisplayAspectRatio string   `json:"displayAspectRatio,omitempty"`
	RotationDegrees    float64  `json:"rotationDegrees,omitempty"`
	FrameRate          string   `json:"frameRate,omitempty"`
	AverageFrameRate   string   `json:"averageFrameRate,omitempty"`
	FrameCount         int64    `json:"frameCount,omitempty"`
	ColorSpace         string   `json:"colorSpace,omitempty"`
	ColorTransfer      string   `json:"colorTransfer,omitempty"`
	ColorPrimaries     string   `json:"colorPrimaries,omitempty"`
	ColorRange         string   `json:"colorRange,omitempty"`
	TimeBase           string   `json:"timeBase,omitempty"`
	SampleRate         int      `json:"sampleRate,omitempty"`
	Channels           int      `json:"channels,omitempty"`
	ChannelLayout      string   `json:"channelLayout,omitempty"`
	StartSeconds       *float64 `json:"startSeconds,omitempty"`
	DurationSeconds    float64  `json:"durationSeconds,omitempty"`
	BitRate            int64    `json:"bitRate,omitempty"`
	ExtradataHash      string   `json:"extradataHash,omitempty"`
	AttachedPicture    bool     `json:"attachedPicture,omitempty"`
}

type MediaInfo struct {
	Path            string   `json:"path"`
	Format          string   `json:"format"`
	DurationSeconds float64  `json:"durationSeconds"`
	SizeBytes       int64    `json:"sizeBytes"`
	BitRate         int64    `json:"bitRate,omitempty"`
	Streams         []Stream `json:"streams"`
}

// AVTiming reports primary audio timestamps relative to primary video. Unknown
// stream times stay absent. These are container measurements, not lip-sync tests.
type AVTiming struct {
	StartOffsetSeconds float64  `json:"startOffsetSeconds"`
	EndOffsetSeconds   *float64 `json:"endOffsetSeconds,omitempty"`
}

func (m MediaInfo) AudioVideoTiming() *AVTiming {
	video, hasVideo := m.Video()
	audio, hasAudio := m.Audio()
	if !hasVideo || !hasAudio || video.StartSeconds == nil || audio.StartSeconds == nil {
		return nil
	}
	timing := &AVTiming{StartOffsetSeconds: *audio.StartSeconds - *video.StartSeconds}
	if video.DurationSeconds > 0 && audio.DurationSeconds > 0 {
		end := timing.StartOffsetSeconds + audio.DurationSeconds - video.DurationSeconds
		timing.EndOffsetSeconds = &end
	}
	return timing
}

func (s Stream) HDRorWideGamut() bool {
	return s.ColorTransfer == "smpte2084" || s.ColorTransfer == "arib-std-b67" ||
		s.ColorPrimaries == "bt2020" || s.ColorSpace == "bt2020nc" || s.ColorSpace == "bt2020c"
}

func (m MediaInfo) Video() (Stream, bool) {
	for _, s := range m.Streams {
		if s.Type == "video" && !s.AttachedPicture {
			return s, true
		}
	}
	return Stream{}, false
}
func (m MediaInfo) Audio() (Stream, bool) {
	for _, s := range m.Streams {
		if s.Type == "audio" {
			return s, true
		}
	}
	return Stream{}, false
}

func localInput(path string) (string, error) {
	if strings.TrimSpace(path) == "" || strings.ContainsAny(path, "\x00\r\n") {
		return "", errors.New("invalid local media input path")
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	abs, err = filepath.EvalSymlinks(abs)
	if err != nil {
		return "", fmt.Errorf("resolve input: %w", err)
	}
	info, err := os.Stat(abs)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() || info.Size() == 0 {
		return "", errors.New("media input must be a nonempty regular local file")
	}
	return abs, nil
}

func positiveFloat(s string) float64 {
	v, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsInf(v, 0) || math.IsNaN(v) || v < 0 {
		return 0
	}
	return v
}
func positiveInt(s string) int64 {
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil || v < 0 {
		return 0
	}
	return v
}

func rationalRate(rate string) float64 {
	n, d, ok := strings.Cut(rate, "/")
	if !ok {
		return positiveFloat(rate)
	}
	den := positiveFloat(d)
	if den == 0 {
		return 0
	}
	return positiveFloat(n) / den
}

// FPS returns the reported average frame rate, falling back to the nominal rate.
func (s Stream) FPS() float64 {
	if v := rationalRate(s.AverageFrameRate); v > 0 {
		return v
	}
	return rationalRate(s.FrameRate)
}

func (s *Service) Probe(ctx context.Context, path string) (MediaInfo, error) {
	abs, err := localInput(path)
	if err != nil {
		return MediaInfo{}, err
	}
	args := append([]string{"-v", "error"}, inputRestrictions()...)
	args = append(args, "-show_streams", "-show_format", "-show_data_hash", "sha256", "-of", "json", "-i", abs)
	out, err := s.run(ctx, s.probeTimeout, s.ffprobe, true, args...)
	if err != nil {
		return MediaInfo{}, err
	}
	var raw struct {
		Format struct {
			Name     string `json:"format_name"`
			Duration string `json:"duration"`
			Size     string `json:"size"`
			BitRate  string `json:"bit_rate"`
		} `json:"format"`
		Streams []struct {
			Index              int    `json:"index"`
			Type               string `json:"codec_type"`
			Codec              string `json:"codec_name"`
			Profile            string `json:"profile"`
			Width              int    `json:"width"`
			Height             int    `json:"height"`
			PixelFormat        string `json:"pix_fmt"`
			SampleAspectRatio  string `json:"sample_aspect_ratio"`
			DisplayAspectRatio string `json:"display_aspect_ratio"`
			SideData           []struct {
				Rotation *float64 `json:"rotation"`
			} `json:"side_data_list"`
			Tags struct {
				Rotate string `json:"rotate"`
			} `json:"tags"`
			FrameRate        string `json:"r_frame_rate"`
			AverageFrameRate string `json:"avg_frame_rate"`
			FrameCount       string `json:"nb_frames"`
			ColorSpace       string `json:"color_space"`
			ColorTransfer    string `json:"color_transfer"`
			ColorPrimaries   string `json:"color_primaries"`
			ColorRange       string `json:"color_range"`
			TimeBase         string `json:"time_base"`
			SampleRate       string `json:"sample_rate"`
			Channels         int    `json:"channels"`
			ChannelLayout    string `json:"channel_layout"`
			Start            string `json:"start_time"`
			Duration         string `json:"duration"`
			BitRate          string `json:"bit_rate"`
			ExtradataHash    string `json:"extradata_hash"`
			Disposition      struct {
				AttachedPicture int `json:"attached_pic"`
			} `json:"disposition"`
		} `json:"streams"`
	}
	if err := json.Unmarshal(out, &raw); err != nil {
		return MediaInfo{}, fmt.Errorf("decode ffprobe output: %w", err)
	}
	if len(raw.Streams) == 0 {
		return MediaInfo{}, errors.New("media contains no streams")
	}
	st, err := os.Stat(abs)
	if err != nil {
		return MediaInfo{}, err
	}
	info := MediaInfo{Path: abs, Format: raw.Format.Name, DurationSeconds: positiveFloat(raw.Format.Duration), SizeBytes: st.Size(), BitRate: positiveInt(raw.Format.BitRate)}
	var maxDuration float64
	for _, r := range raw.Streams {
		v := Stream{Index: r.Index, Type: r.Type, Codec: r.Codec, Profile: r.Profile, Width: r.Width, Height: r.Height, PixelFormat: r.PixelFormat, SampleAspectRatio: r.SampleAspectRatio, FrameRate: r.FrameRate, AverageFrameRate: r.AverageFrameRate, TimeBase: r.TimeBase, SampleRate: int(positiveInt(r.SampleRate)), Channels: r.Channels, ChannelLayout: r.ChannelLayout, DurationSeconds: positiveFloat(r.Duration), BitRate: positiveInt(r.BitRate), ExtradataHash: r.ExtradataHash, AttachedPicture: r.Disposition.AttachedPicture != 0}
		v.FrameCount = positiveInt(r.FrameCount)
		v.DisplayAspectRatio = r.DisplayAspectRatio
		if start, err := strconv.ParseFloat(r.Start, 64); err == nil && !math.IsNaN(start) && !math.IsInf(start, 0) {
			v.StartSeconds = &start
		}
		if r.Tags.Rotate != "" {
			degrees, err := strconv.ParseFloat(r.Tags.Rotate, 64)
			if err != nil || math.IsNaN(degrees) || math.IsInf(degrees, 0) {
				return MediaInfo{}, errors.New("invalid stream rotation metadata")
			}
			v.RotationDegrees = math.Mod(degrees, 360)
		}
		for _, side := range r.SideData {
			if side.Rotation != nil {
				v.RotationDegrees = math.Mod(*side.Rotation, 360)
				break
			}
		}
		v.ColorSpace, v.ColorTransfer, v.ColorPrimaries, v.ColorRange = r.ColorSpace, r.ColorTransfer, r.ColorPrimaries, r.ColorRange
		info.Streams = append(info.Streams, v)
		if v.DurationSeconds > maxDuration {
			maxDuration = v.DurationSeconds
		}
	}
	if info.DurationSeconds == 0 {
		info.DurationSeconds = maxDuration
	}
	return info, nil
}
