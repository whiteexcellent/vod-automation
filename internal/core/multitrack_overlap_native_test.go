package core

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/assets"
	"github.com/whiteexcellent/vod-automation/internal/chat"
	"github.com/whiteexcellent/vod-automation/internal/chatrender"
	"github.com/whiteexcellent/vod-automation/internal/composition"
	"github.com/whiteexcellent/vod-automation/internal/jobs"
)

// Distinct bounded V3 fixture: two overlapping moving-picture layers, two
// mixed audio layers, an independent source clock, fade/keyframe, mapped chat,
// durable revision reopen, and actual decoded preview/export evidence.
func TestP1MultitrackOverlapNativeParity(t *testing.T) {
	if os.Getenv("VOD_COMPOSITION_FFMPEG_TEST") != "1" {
		t.Skip("set VOD_COMPOSITION_FFMPEG_TEST=1")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	dir := t.TempDir()
	db := filepath.Join(dir, "jobs.sqlite")
	store, err := jobs.Open(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	mediaDir := filepath.Join(dir, "media")
	lib, err := assets.Open(mediaDir, store, 0, 8*assets.MiB)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lib.Close() }()
	if _, err = store.SetResourceProfile(ctx, "eco"); err != nil {
		t.Fatal(err)
	}
	archive, err := chat.Open(ctx, filepath.Join(dir, "chat.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer archive.Close()
	run := func(tool string, args ...string) []byte {
		t.Helper()
		out, e := exec.CommandContext(ctx, tool, args...).CombinedOutput()
		if e != nil {
			t.Fatalf("%s: %v %s", tool, e, out)
		}
		return out
	}
	encode := func(v any) json.RawMessage {
		t.Helper()
		raw, e := json.Marshal(v)
		if e != nil {
			t.Fatal(e)
		}
		return raw
	}
	type original struct {
		asset jobs.Asset
		path  string
		sum   [32]byte
	}
	var originals []original
	importFixture := func(name string, args ...string) jobs.Asset {
		t.Helper()
		path := filepath.Join(dir, name)
		run("ffmpeg", append(append([]string{"-hide_banner", "-loglevel", "error", "-n"}, args...), "-fs", "2097152", path)...)
		raw, e := os.ReadFile(path)
		if e != nil || len(raw) == 0 || len(raw) >= 2<<20 {
			t.Fatalf("fixture %s: %d bytes %v", name, len(raw), e)
		}
		sum := sha256.Sum256(raw)
		a, e := lib.Import(ctx, name, int64(len(raw)), bytes.NewReader(raw))
		if e != nil || a.SHA256 != hex.EncodeToString(sum[:]) {
			t.Fatalf("import %s: %+v %v", name, a, e)
		}
		originals = append(originals, original{a, path, sum})
		return a
	}
	blue := importFixture("blue.mp4", "-f", "lavfi", "-i", "color=blue:s=160x90:r=30:d=3.4", "-an", "-c:v", "libx264", "-threads:v", "1", "-pix_fmt", "yuv420p")
	red := importFixture("red.mp4", "-f", "lavfi", "-i", "color=red:s=160x90:r=30:d=2", "-an", "-c:v", "libx264", "-threads:v", "1", "-pix_fmt", "yuv420p")
	bed := importFixture("bed.wav", "-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=3.4", "-c:a", "pcm_s16le", "-threads:a", "1")
	tone := importFixture("tone.wav", "-f", "lavfi", "-i", "sine=frequency=660:sample_rate=48000:duration=0.4",
		"-f", "lavfi", "-i", "sine=frequency=880:sample_rate=48000:duration=1.2",
		"-filter_complex_threads", "1", "-filter_complex", "[0:a][1:a]concat=n=2:v=0:a=1[a]", "-map", "[a]", "-c:a", "pcm_s16le", "-threads:a", "1")
	d := composition.MultitrackDocument{Version: 3, Canvas: composition.Canvas{Width: 160, Height: 90}, FPS: 30, DurationMS: 3200, Tracks: []composition.MultitrackTrack{
		{ID: "base", Kind: "video", Layers: []composition.MultitrackLayer{{ID: "blue", AssetID: blue.ID, SourceStartMS: 100, DurationMS: 3200, Width: 160, Height: 90}}},
		{ID: "top", Kind: "video", Layers: []composition.MultitrackLayer{{ID: "red", AssetID: red.ID, SourceStartMS: 100, StartMS: 600, DurationMS: 1600, Width: 160, Height: 90, FadeInMS: 600, FadeOutMS: 400,
			Keyframes: composition.MultitrackKeyframes{Opacity: []composition.MultitrackKeyframe{{TimeMS: 600, Value: 1}, {TimeMS: 1200, Value: .5}}}}}},
		{ID: "bed", Kind: "audio", Layers: []composition.MultitrackLayer{{ID: "baseaudio", AssetID: bed.ID, SourceStartMS: 100, DurationMS: 3200}}},
		{ID: "soundtrack", Kind: "audio", Layers: []composition.MultitrackLayer{{ID: "mixedaudio", AssetID: tone.ID, SourceStartMS: 100, StartMS: 1000, DurationMS: 1100, FadeInMS: 100, FadeOutMS: 100,
			Keyframes: composition.MultitrackKeyframes{Gain: []composition.MultitrackKeyframe{{TimeMS: 500, Value: .5}, {TimeMS: 1100, Value: .5}}}}}},
	}}
	utc := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	if _, err = archive.Append(ctx, chat.Message{Channel: "fixture", ID: "visible", EventID: "local-chat-delivery", Username: "viewer", Content: "carry", Timestamp: utc.Add(100 * time.Millisecond), Source: "official_webhook"}); err != nil {
		t.Fatal(err)
	}
	template := chatrender.DefaultTemplate(160, 90)
	template.MessageDurationMS, template.FadeMS = 2000, 200
	ch := ChatLayerRequest{Channel: "fixture", Mapping: chatrender.TimelineMapping{ArchiveStart: utc, ArchiveEnd: utc.Add(2 * time.Second), TimelineStartMS: 400, TimelineDurationMS: d.DurationMS}, Template: template}
	wrapped := encode(multitrackProject{Kind: multitrackLongProjectKind, Document: encode(d), Chat: &ch})
	if err = validateVersionedProject(wrapped); err != nil {
		t.Fatal(err)
	}
	project, err := store.CreateProject(ctx, "Overlap fixture", wrapped)
	if err != nil {
		t.Fatal(err)
	}
	project, err = store.UpdateProject(ctx, project.ID, "Overlap edited", wrapped, project.Revision)
	if err != nil || project.Revision != 2 {
		t.Fatalf("save revision: %+v %v", project, err)
	}
	if err = lib.Close(); err != nil {
		t.Fatal(err)
	}
	if err = store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = jobs.Open(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	lib, err = assets.Open(mediaDir, store, 0, 8*assets.MiB)
	if err != nil {
		t.Fatal(err)
	}
	reopened, err := store.Project(ctx, project.ID)
	if err != nil || reopened.Name != project.Name || reopened.Revision != project.Revision || !bytes.Equal(reopened.Document, project.Document) {
		t.Fatalf("reopen: %+v %v", reopened, err)
	}
	var saved multitrackProject
	if err = json.Unmarshal(reopened.Document, &saved); err != nil {
		t.Fatal(err)
	}
	m := MultitrackJobs{Library: lib, Chat: archive, ChatAvailable: true}
	start, end := int64(800), int64(2400)
	p := multitrackPayload{Document: saved.Document, Name: reopened.Name, Chat: saved.Chat, RangeStartMS: &start, RangeEndMS: &end}

	// Real catalog producer role, deliberately identical source bytes. It is
	// a synthetic proxy identity, NOT an actual proxy encode or quality proof.
	proxyRequest := jobs.Request{Kind: "media_proxy", Key: "same-bytes-proxy", Payload: encode(proxyPayload{AssetID: blue.ID, Height: 360, EndMS: 2000, SourceSHA256: blue.SHA256, SourceBytes: blue.Bytes, RangeVersion: ProxyRangeVersion, ProfileVersion: ProxyProfileVersion})}
	if err = (ProxyJobs{Library: lib}).Validate(ctx, proxyRequest); err != nil {
		t.Fatal(err)
	}
	created, _, err := store.Create(ctx, proxyRequest)
	if err != nil {
		t.Fatal(err)
	}
	j, err := store.Claim(ctx, 2*time.Minute)
	if err != nil || j.ID != created.ID {
		t.Fatalf("proxy claim: %+v %v", j, err)
	}
	proxy := blue
	proxy.ID, proxy.Filename = j.ID, j.ID+".mp4"
	sourceBytes, err := os.ReadFile(originals[0].path)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(lib.Path, proxy.Filename), sourceBytes, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = store.AddAssetForJob(ctx, j.ID, j.LeaseToken, proxy); err != nil {
		t.Fatal(err)
	}
	if err = store.Finish(ctx, j.ID, j.LeaseToken, jobs.Succeeded, nil, "synthetic proxy identity"); err != nil {
		t.Fatal(err)
	}
	role, err := store.CatalogAsset(ctx, proxy.ID)
	if err != nil || role.Role != "proxy" || role.SHA256 != blue.SHA256 {
		t.Fatalf("proxy identity: %+v %v", role, err)
	}
	badDoc, err := composition.DecodeMultitrack(bytes.NewReader(saved.Document))
	if err != nil {
		t.Fatal(err)
	}
	badDoc.Tracks[0].Layers[0].AssetID = proxy.ID
	bad := p
	bad.Document = encode(badDoc)
	if err = m.Validate(ctx, jobs.Request{Kind: "multitrack_preview", Payload: encode(bad)}); err == nil {
		t.Fatal("proxy accepted as original source")
	}
	type result struct {
		Asset   jobs.Asset
		Quality composition.Report
		Chat    ChatRangeResult `json:"chat_range"`
		Preview bool            `json:"preview"`
	}
	render := func(kind, key string, payload multitrackPayload, duration int64) result {
		t.Helper()
		request := jobs.Request{Kind: kind, Key: key, Payload: encode(payload)}
		if e := m.Validate(ctx, request); e != nil {
			t.Fatal(e)
		}
		created, fresh, e := store.Create(ctx, request)
		if e != nil || !fresh {
			t.Fatalf("create: %v %v", fresh, e)
		}
		claim, e := store.Claim(ctx, 2*time.Minute)
		if e != nil || claim.ID != created.ID {
			t.Fatalf("claim: %+v %v", claim, e)
		}
		out := m.Render(ctx, claim, func(int) error { return nil })
		if out.State != jobs.Succeeded {
			t.Fatalf("%s: %s %s", key, out.State, out.Message)
		}
		if e = store.Finish(ctx, claim.ID, claim.LeaseToken, out.State, out.Result, out.Message); e != nil {
			t.Fatal(e)
		}
		var r result
		if e = json.Unmarshal(out.Result, &r); e != nil {
			t.Fatal(e)
		}
		video, vok := r.Quality.Output.Video()
		audio, aok := r.Quality.Output.Audio()
		if r.Asset.ID != claim.ID || r.Asset.Bytes > 8*assets.MiB || !r.Quality.Reencoded || r.Quality.ExpectedDurationMS != duration ||
			!vok || !aok || video.FrameCount != duration*30/1000 || audio.SampleRate != 48000 || audio.Channels != 2 ||
			r.Chat.Coverage.Complete || r.Chat.Coverage.OfficialCount != 1 || r.Chat.SHA256 == "" ||
			r.Preview != (kind == "multitrack_preview") || len(r.Quality.Inputs) != 4 {
			t.Fatalf("invalid result: %+v", r)
		}
		if e = lib.VerifyIntegrity(ctx, r.Asset.ID); e != nil {
			t.Fatal(e)
		}
		catalog, e := store.CatalogAsset(ctx, r.Asset.ID)
		wantRole := "render"
		if r.Preview {
			wantRole = "preview"
		}
		if e != nil || catalog.Role != wantRole {
			t.Fatalf("output role: %+v %v", catalog, e)
		}
		return r
	}
	preview := render("multitrack_preview", "selected-preview", p, 1600)
	selected := render("multitrack_export", "selected-export", p, 1600)
	full := p
	full.RangeStartMS, full.RangeEndMS = nil, nil
	final := render("multitrack_export", "whole-export", full, 3200)
	if preview.Chat.SHA256 != selected.Chat.SHA256 || preview.Chat.Stats.CarriedFragments == 0 || preview.Chat.Window != (chatrender.Window{StartMS: start, EndMS: end}) {
		t.Fatal("selected archive clock or ASS identity differs")
	}
	type decoded struct{ rgb, pcm []byte }
	decode := func(a jobs.Asset, frameCount, samples int) decoded {
		t.Helper()
		path, e := lib.LocalPath(ctx, a.ID)
		if e != nil {
			t.Fatal(e)
		}
		rgb := run("ffmpeg", "-v", "error", "-threads", "1", "-i", path, "-map", "0:v:0", "-threads", "1", "-pix_fmt", "rgb24", "-f", "rawvideo", "-")
		pcm := run("ffmpeg", "-v", "error", "-threads", "1", "-i", path, "-map", "0:a:0", "-ac", "2", "-ar", "48000", "-c:a", "pcm_s16le", "-f", "s16le", "-")
		if len(rgb) != frameCount*160*90*3 || len(pcm) != samples*4 {
			t.Fatalf("decoded frames/samples: %d/%d expected %d/%d", len(rgb)/(160*90*3), len(pcm)/4, frameCount, samples)
		}
		var probe struct {
			Frames []struct {
				PTS string `json:"best_effort_timestamp_time"`
			} `json:"frames"`
		}
		raw := run("ffprobe", "-v", "error", "-select_streams", "v:0", "-show_frames", "-show_entries", "frame=best_effort_timestamp_time", "-of", "json", path)
		if e = json.Unmarshal(raw, &probe); e != nil || len(probe.Frames) != frameCount {
			t.Fatalf("decoded PTS count: %d %v", len(probe.Frames), e)
		}
		for i, f := range probe.Frames {
			pts, e := strconv.ParseFloat(f.PTS, 64)
			if e != nil || math.Abs(pts-float64(i)/30) > .000001 {
				t.Fatalf("frame %d PTS %q: %v", i, f.PTS, e)
			}
		}
		return decoded{rgb, pcm}
	}
	a, b, c := decode(preview.Asset, 48, 76800), decode(selected.Asset, 48, 76800), decode(final.Asset, 96, 153600)
	if !bytes.Equal(a.rgb, b.rgb) || !bytes.Equal(a.pcm, b.pcm) {
		t.Fatal("same selected range decoded preview/export differ")
	}
	const frameBytes = 160 * 90 * 3
	maxMAE := 0.
	for i := 0; i < 48; i++ {
		var sum float64
		for j, v := range a.rgb[i*frameBytes : (i+1)*frameBytes] {
			sum += math.Abs(float64(v) - float64(c.rgb[(i+24)*frameBytes+j]))
		}
		maxMAE = max(maxMAE, sum/frameBytes)
	}
	if maxMAE > 7 {
		t.Fatalf("whole timeline phase differs: max frame MAE %.3f", maxMAE)
	}
	// Sample away from the top-right chat panel. Assert actual color evolution,
	// not merely agreement between two executions of the same graph.
	pixel := func(frame int) (int, int) {
		at := frame*frameBytes + (60*160+40)*3
		return int(a.rgb[at]), int(a.rgb[at+2])
	}
	r0, b0 := pixel(0)
	r12, b12 := pixel(12)
	r30, b30 := pixel(30)
	r45, b45 := pixel(45)
	if r0 < 40 || b0 < 100 || r12 < 210 || b12 > 45 || r30 < 60 || b30 < 60 || r45 > 35 || b45 < 210 {
		t.Fatalf("fade/keyframe/half-open colors: %d/%d %d/%d %d/%d %d/%d", r0, b0, r12, b12, r30, b30, r45, b45)
	}
	sample := func(pcm []byte, i int) float64 { return float64(int16(binary.LittleEndian.Uint16(pcm[i*4:]))) / 32768 }
	var dot, aa, cc float64
	for i := 4800; i < 72000; i++ {
		x, y := sample(a.pcm, i), sample(c.pcm, i+38400)
		dot, aa, cc = dot+x*y, aa+x*x, cc+y*y
	}
	corr, energyRatio := dot/math.Sqrt(aa*cc), aa/cc
	if math.IsNaN(corr) || corr < .98 || energyRatio < .9 || energyRatio > 1.1 {
		t.Fatalf("whole audio sample phase: correlation %.5f energy ratio %.5f", corr, energyRatio)
	}
	// Measure the independent soundtrack source seek: 660 -> 880 Hz at
	// global 1300 ms (500 ms into the preview), on top of a 440 Hz bed.
	amplitude := func(from, to, hz int) float64 {
		var re, im float64
		for i := from; i < to; i++ {
			x, phase := sample(a.pcm, i), 2*math.Pi*float64(hz*i)/48000
			re, im = re+x*math.Cos(phase), im+x*math.Sin(phase)
		}
		return 2 * math.Hypot(re, im) / float64(to-from)
	}
	early, first, wrongFirst := amplitude(3840, 7200, 880), amplitude(16800, 21600, 660), amplitude(16800, 21600, 880)
	second, wrongSecond, late := amplitude(33600, 38400, 880), amplitude(33600, 38400, 660), amplitude(67200, 72000, 880)
	base := amplitude(33600, 38400, 440)
	if early > .01 || late > .01 || first < .02 || second < .02 || wrongFirst > .01 || wrongSecond > .01 || base < .06 {
		t.Fatalf("soundtrack offset/mix: early %.4f first %.4f/%.4f second %.4f/%.4f late %.4f bed %.4f", early, first, wrongFirst, second, wrongSecond, late, base)
	}
	for _, o := range originals {
		raw, e := os.ReadFile(o.path)
		if e != nil || sha256.Sum256(raw) != o.sum || lib.VerifyIntegrity(ctx, o.asset.ID) != nil {
			t.Fatalf("source modified: %s %v", o.asset.ID, e)
		}
	}
	current, err := store.Project(ctx, project.ID)
	if err != nil || current.Revision != project.Revision || !bytes.Equal(current.Document, project.Document) {
		t.Fatalf("render changed saved project: %v", err)
	}
	t.Logf("160x90/30fps, selected 48 frames and 76800 stereo samples/channel, full 96 frames and 153600 samples/channel; all decoded video PTS exact to 1us; selected RGB/PCM identical; full crop max MAE %.3f, audio correlation %.5f energy ratio %.5f; tone %.4f/%.4f bed %.4f; original SHA and reopened revision preserved", maxMAE, corr, energyRatio, first, second, base)
	t.Logf("output SHA256 preview=%s selected=%s full=%s; original inputs=%s", preview.Asset.SHA256, selected.Asset.SHA256, final.Asset.SHA256, fmt.Sprintf("%s,%s,%s,%s", blue.SHA256, red.SHA256, bed.SHA256, tone.SHA256))
}
