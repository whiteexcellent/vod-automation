package composition

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func waveformTestPCM(frames int, sample func(int) []float32) []byte {
	var b bytes.Buffer
	for i := 0; i < frames; i++ {
		for _, v := range sample(i) {
			_ = binary.Write(&b, binary.LittleEndian, v)
		}
	}
	return b.Bytes()
}

func TestAudioWaveformRequestBounds(t *testing.T) {
	for _, r := range []AudioWaveformRequest{{0, 100, 512}, {MaxDurationMS - 60000, MaxDurationMS, 1}} {
		if err := r.Validate(); err != nil {
			t.Fatal(err)
		}
	}
	for _, r := range []AudioWaveformRequest{{-1, 100, 1}, {0, 99, 1}, {0, 60001, 1}, {0, 100, 0}, {0, 100, 513}, {MaxDurationMS, MaxDurationMS + 100, 1}, {200, 100, 1}} {
		if r.Validate() == nil {
			t.Fatalf("accepted invalid interval %+v", r)
		}
	}
}

func TestAudioWaveformPCMFragmentationAndBins(t *testing.T) {
	r := AudioWaveformRequest{StartMS: 137, EndMS: 237, Bins: 7}
	ctx, stop := context.WithCancelCause(context.Background())
	defer stop(nil)
	w := newWaveformPCMWriter(ctx, stop, r, 2)
	raw := waveformTestPCM(4800, func(i int) []float32 {
		if i%2 == 0 {
			return []float32{-1.25, .25}
		}
		return []float32{1, -.25}
	})
	for i := 0; i < len(raw); {
		n := min(len(raw)-i, 1+i%41)
		if got, e := w.Write(raw[i : i+n]); e != nil || got != n {
			t.Fatalf("fragment: %d %v", got, e)
		}
		i += n
	}
	a, err := w.result(4, strings.Repeat("a", 64))
	if err != nil {
		t.Fatal(err)
	}
	if a.Status != "ok" || *a.StartSample != 6576 || *a.EndSample != 11376 || a.SampleCount != 4800 || *a.StreamIndex != 4 || len(a.Bins) != 7 {
		t.Fatalf("sample identity %+v", a)
	}
	x, y := a.ChannelStats[0], a.ChannelStats[1]
	if x.Min != -1.25 || x.Max != 1 || x.Peak != 1.25 || math.Abs(x.RMS-math.Sqrt((1.25*1.25+1)/2)) > 1e-12 || x.FullScaleSamples != 4800 || x.OverloadSamples != 2400 ||
		y.Min != -.25 || y.Max != .25 || y.Peak != .25 || y.RMS != .25 || y.FullScaleSamples != 0 || y.OverloadSamples != 0 {
		t.Fatalf("per-channel stats %+v %+v", x, y)
	}
	var frames, over int64
	for i, b := range a.Bins {
		lo := int64(4800*i/7) + 6576
		hi := int64(4800*(i+1)/7) + 6576
		if b.StartSample != lo || b.EndSample != hi || len(b.ChannelStats) != 2 || b.ChannelStats[0].FullScaleSamples != hi-lo {
			t.Fatalf("bin %d %+v", i, b)
		}
		frames += hi - lo
		over += b.ChannelStats[0].OverloadSamples
	}
	if frames != 4800 || over != 2400 {
		t.Fatal("bin count drift")
	}
}

func TestAudioWaveformRejectsBadSamples(t *testing.T) {
	r := AudioWaveformRequest{EndMS: 100, Bins: 1}
	for _, name := range []string{"nan", "infinite", "extra", "short", "partial", "cancel"} {
		t.Run(name, func(t *testing.T) {
			ctx, stop := context.WithCancelCause(context.Background())
			defer stop(nil)
			w := newWaveformPCMWriter(ctx, stop, r, 1)
			raw := make([]byte, 4800*4)
			switch name {
			case "nan":
				binary.LittleEndian.PutUint32(raw, math.Float32bits(float32(math.NaN())))
			case "infinite":
				binary.LittleEndian.PutUint32(raw, math.Float32bits(float32(math.Inf(1))))
			case "extra":
				raw = append(raw, 0, 0, 0, 0)
			case "short":
				raw = raw[:len(raw)-4]
			case "partial":
				raw = raw[:len(raw)-1]
			case "cancel":
				stop(context.Canceled)
			}
			_, err := w.Write(raw)
			if err == nil {
				_, err = w.result(0, strings.Repeat("a", 64))
			}
			if name == "cancel" {
				if !errors.Is(err, context.Canceled) {
					t.Fatal(err)
				}
			} else if !errors.Is(err, ErrAudioWaveformSamples) {
				t.Fatalf("bad PCM accepted: %v", err)
			}
		})
	}
}

func waveformAuditLine(n, pts, count int64, rate, channels int, layout string) string {
	return fmt.Sprintf("[Parsed_ashowinfo_2 @ 00000001] n:%d pts:%d pts_time:0 pos:12 fmt:flt channels:%d chlayout:%s rate:%d nb_samples:%d checksum:12345678 plane_checksums: [ 12345678 ]\r\n", n, pts, channels, layout, rate, count)
}

func TestAudioWaveformAuditContinuity(t *testing.T) {
	for _, name := range []string{"exact", "gap", "overlap", "wrong-start", "wrong-rate", "wrong-channels", "wrong-layout", "wrong-number", "short", "malformed", "fake-prefix", "oversized-line"} {
		t.Run(name, func(t *testing.T) {
			ctx, stop := context.WithCancelCause(context.Background())
			defer stop(nil)
			w := &waveformAuditWriter{ctx: ctx, stop: stop, next: 4800, end: 9600, channels: 2}
			a, b := waveformAuditLine(0, 4800, 2400, 48000, 2, "stereo"), waveformAuditLine(1, 7200, 2400, 48000, 2, "stereo")
			switch name {
			case "gap":
				b = waveformAuditLine(1, 7201, 2399, 48000, 2, "stereo")
			case "overlap":
				b = waveformAuditLine(1, 7199, 2401, 48000, 2, "stereo")
			case "wrong-start":
				a = waveformAuditLine(0, 4799, 2401, 48000, 2, "stereo")
			case "wrong-rate":
				b = waveformAuditLine(1, 7200, 2400, 44100, 2, "stereo")
			case "wrong-channels":
				b = waveformAuditLine(1, 7200, 2400, 48000, 1, "mono")
			case "wrong-layout":
				b = waveformAuditLine(1, 7200, 2400, 48000, 2, "2.0")
			case "wrong-number":
				b = waveformAuditLine(2, 7200, 2400, 48000, 2, "stereo")
			case "short":
				b = ""
			case "malformed":
				b = "[Parsed_ashowinfo_2 @ 00000001] invalid\n"
			case "fake-prefix":
				b = "metadata: " + b
			case "oversized-line":
				b = strings.Repeat("x", 8193) + "\n"
			}
			raw := []byte("Input #0, wav\n" + a + b)
			var err error
			for i := 0; i < len(raw) && err == nil; {
				n := min(13, len(raw)-i)
				_, err = w.Write(raw[i : i+n])
				i += n
			}
			if err == nil {
				err = w.finish()
			}
			if name == "exact" {
				if err != nil {
					t.Fatal(err)
				}
			} else if !errors.Is(err, ErrAudioWaveformTiming) {
				t.Fatalf("invalid timing accepted: %v", err)
			}
		})
	}
}

func TestAudioWaveformProbeAdmission(t *testing.T) {
	r := AudioWaveformRequest{EndMS: 100, Bins: 1}
	var p waveformProbe
	p.Format.Name = "wav"
	p.Format.Duration = "1"
	a := waveformProbeStream{Index: 0, Type: "audio", Codec: "pcm_f32le", Rate: "48000", Channels: 1, TimeBase: "1/48000", Duration: "1"}
	p.Streams = []waveformProbeStream{a}
	if _, yes, e := p.audio(r); e != nil || !yes {
		t.Fatalf("implicit PCM origin: %v", e)
	}
	for _, name := range []string{"rate", "channels", "timebase", "nonzero-origin", "unknown-non-wav", "duration", "layout", "duplicate"} {
		t.Run(name, func(t *testing.T) {
			x := p
			x.Streams = []waveformProbeStream{a}
			switch name {
			case "rate":
				x.Streams[0].Rate = "44100"
			case "channels":
				x.Streams[0].Channels = 6
			case "timebase":
				x.Streams[0].TimeBase = "1/1000"
			case "nonzero-origin":
				x.Streams[0].StartTime = ".001"
			case "unknown-non-wav":
				x.Format.Name = "mov"
			case "duration":
				x.Streams[0].Duration = ".05"
			case "layout":
				x.Streams[0].Layout = "stereo"
			case "duplicate":
				x.Streams = append(x.Streams, a)
			}
			if _, _, e := x.audio(r); !errors.Is(e, ErrAudioWaveformUnsupported) {
				t.Fatalf("unsafe probe accepted: %v", e)
			}
		})
	}
	p.Streams = []waveformProbeStream{{Index: 0, Type: "video"}}
	p.Format.Name = "mov"
	p.Format.StartTime = "0.000000"
	if _, yes, e := p.audio(r); e != nil || yes {
		t.Fatalf("no audio: %v", e)
	}
}

// A real 1s native IEEE float WAV, constructed directly in Go. No external
// fixture download, no encoded output and no disk PCM scratch.
func TestAudioWaveformRealFloatWAV(t *testing.T) {
	if os.Getenv("VOD_COMPOSITION_FFMPEG_TEST") != "1" {
		t.Skip("set VOD_COMPOSITION_FFMPEG_TEST=1")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	s, err := New(Config{Threads: 1, Timeout: 45 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	raw := waveformTestPCM(48000, func(i int) []float32 {
		// Three distinct regions make an incorrect range shift visible.
		switch {
		case i < 12000:
			return []float32{.5, -.5}
		case i < 36000:
			if i%2 == 0 {
				return []float32{-1.25, .25}
			}
			return []float32{1, -.25}
		default:
			return []float32{-.75, .75}
		}
	})
	var wav bytes.Buffer
	wav.WriteString("RIFF")
	_ = binary.Write(&wav, binary.LittleEndian, uint32(36+len(raw)))
	wav.WriteString("WAVEfmt ")
	_ = binary.Write(&wav, binary.LittleEndian, uint32(16))
	for _, x := range []uint16{3, 2} {
		_ = binary.Write(&wav, binary.LittleEndian, x)
	}
	for _, x := range []uint32{48000, 48000 * 8} {
		_ = binary.Write(&wav, binary.LittleEndian, x)
	}
	for _, x := range []uint16{8, 32} {
		_ = binary.Write(&wav, binary.LittleEndian, x)
	}
	wav.WriteString("data")
	_ = binary.Write(&wav, binary.LittleEndian, uint32(len(raw)))
	wav.Write(raw)
	dir := t.TempDir()
	path := filepath.Join(dir, "known.wav")
	if err = os.WriteFile(path, wav.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	before := digest(t, path)
	start := time.Now()
	a, err := s.AnalyzeAudioWaveform(ctx, path, AudioWaveformRequest{StartMS: 250, EndMS: 750, Bins: 7})
	if err != nil {
		t.Fatal(err)
	}
	if a.Status != "ok" || a.SampleRate != 48000 || a.Channels != 2 || *a.StartSample != 12000 || *a.EndSample != 36000 || a.SampleCount != 24000 || len(a.Bins) != 7 || len(a.DecoderSHA256) != 64 {
		t.Fatalf("real waveform identity %+v", a)
	}
	x, y := a.ChannelStats[0], a.ChannelStats[1]
	if x.Min != -1.25 || x.Max != 1 || x.Peak != 1.25 || math.Abs(x.RMS-math.Sqrt((1.25*1.25+1)/2)) > 1e-12 || x.FullScaleSamples != 24000 || x.OverloadSamples != 12000 ||
		y.Min != -.25 || y.Max != .25 || y.Peak != .25 || y.RMS != .25 || y.FullScaleSamples != 0 || y.OverloadSamples != 0 {
		t.Fatalf("decoded stats %+v %+v", x, y)
	}
	if before != digest(t, path) {
		t.Fatal("source bytes changed")
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 || entries[0].Name() != "known.wav" {
		t.Fatalf("unexpected scratch: %v %v", entries, err)
	}
	t.Logf("1s float WAV %d B, analyzed 250..750ms: %d native stereo sample frames / %d streamed PCM bytes, overload %d, exact range and source SHA unchanged, elapsed %s", wav.Len(), a.SampleCount, a.SampleCount*8, x.OverloadSamples, time.Since(start))
}
