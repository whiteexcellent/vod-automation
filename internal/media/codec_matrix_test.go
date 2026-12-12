package media

import (
	"context"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// Real tiny codec fixtures: verify software-only decode/encode and remux
// against decoded cadence and compressed packet identity. Missing encoders
// are reported individually, not presented as tested compatibility.
func TestLocalCodecMatrix(t *testing.T) {
	s := testService(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	encoders := string(qualityCommand(t, ctx, s.ffmpeg, "-hide_banner", "-encoders"))
	for _, tc := range []struct {
		encoder, codec, rate string
		options              []string
	}{
		{"libx264", "h264", "60", []string{"-preset", "ultrafast", "-crf", "20"}},
		{"libx265", "hevc", "30", []string{"-preset", "ultrafast", "-x265-params", "pools=1:frame-threads=1:log-level=error"}},
		{"libaom-av1", "av1", "30", []string{"-cpu-used", "8", "-row-mt", "0", "-crf", "30", "-b:v", "0"}},
	} {
		t.Run(tc.codec, func(t *testing.T) {
			if !strings.Contains(encoders, " "+tc.encoder+" ") {
				t.Skip("encoder unavailable: " + tc.encoder)
			}
			dir := t.TempDir()
			source := filepath.Join(dir, "source.mp4")
			args := []string{"-hide_banner", "-nostdin", "-loglevel", "error", "-n", "-f", "lavfi", "-i", fmt.Sprintf("testsrc2=size=160x90:rate=%s:duration=1", tc.rate), "-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=1", "-c:v", tc.encoder, "-threads:v", "1", "-pix_fmt", "yuv420p"}
			args = append(args, tc.options...)
			args = append(args, "-c:a", "aac", "-ac", "2", "-threads:a", "1", "-t", "1", source)
			qualityCommand(t, ctx, s.ffmpeg, args...)
			digest := qualityDigest(t, source)
			info, err := s.Probe(ctx, source)
			if err != nil {
				t.Fatal(err)
			}
			v, ok := info.Video()
			if !ok || v.Codec != tc.codec || v.Width != 160 || v.Height != 90 {
				t.Fatalf("source %+v", v)
			}
			out := filepath.Join(dir, "copy.mp4")
			copyReport, err := s.Remux(ctx, source, out)
			if err != nil || copyReport.Reencoded {
				t.Fatalf("remux %v %+v", err, copyReport)
			}
			if !reflect.DeepEqual(qualityPacketHashes(t, ctx, s, source), qualityPacketHashes(t, ctx, s, out)) {
				t.Fatal("copy packet hashes differ")
			}
			qualityCadence(t, qualityFrameTimes(t, ctx, s, out), qualityFrameTimes(t, ctx, s, source), tc.codec+" copy")
			proxy := filepath.Join(dir, "proxy.mp4")
			p, err := s.Proxy(ctx, ProxyRequest{Input: source, Output: proxy, Height: 360, Threads: 1, MaxOutputBytes: qualityFixtureLimit})
			if err != nil {
				t.Fatal(err)
			}
			pv, ok := p.Output.Video()
			if !ok || pv.Codec != "h264" || !p.Reencoded || pv.Width != 160 || pv.Height != 90 {
				t.Fatalf("software proxy %+v", p)
			}
			qualityCadence(t, qualityFrameTimes(t, ctx, s, proxy), qualityFrameTimes(t, ctx, s, source), tc.codec+" CPU proxy")
			qualityAudio(t, ctx, s, p.Output, 1)
			if qualityDigest(t, source) != digest {
				t.Fatal("source modified")
			}
			t.Logf("%s source %.2f fps, copied packet hashes equal, CPU H264/AAC proxy, unchanged source", v.Codec, v.FPS())
		})
	}
}
