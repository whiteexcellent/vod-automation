package media

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func evidenceFixture(path string, index int, base string) MediaInfo {
	return MediaInfo{Path: path, DurationSeconds: 1, SizeBytes: 1024, Streams: []Stream{{
		Index: index, Type: "video", Width: 160, Height: 90, AverageFrameRate: "60/1", TimeBase: base, StartSeconds: validationTime(0),
	}}}
}

func evidencePackets(index int, pts, dts []int64, hashOffset int) string {
	var s strings.Builder
	for i, p := range pts {
		fmt.Fprintf(&s, "packets.packet.%d.stream_index=%d\npackets.packet.%d.pts=%d\npackets.packet.%d.dts=%d\npackets.packet.%d.duration=1\npackets.packet.%d.data_hash=\"SHA256:%064x\"\n",
			i, index, i, p, i, dts[i], i, i, i+hashOffset+1)
	}
	return s.String()
}

func evidenceFrames(index int, pts ...int64) string {
	var s strings.Builder
	for i, p := range pts {
		fmt.Fprintf(&s, "frames.frame.%d.stream_index=%d\nframes.frame.%d.best_effort_timestamp=%d\n", i, index, i, p)
	}
	return s.String()
}

type evidencePacketFixture struct {
	stream             int
	pts, dts, duration int64
	hash               uint64
	skip, discard      int64
}

func evidencePacketRows(rows []evidencePacketFixture) string {
	var s strings.Builder
	for i, p := range rows {
		fmt.Fprintf(&s, "packets.packet.%d.stream_index=%d\npackets.packet.%d.pts=%d\npackets.packet.%d.dts=%d\npackets.packet.%d.duration=%d\npackets.packet.%d.data_hash=\"SHA256:%064x\"\n",
			i, p.stream, i, p.pts, i, p.dts, i, p.duration, i, p.hash)
		if p.skip != 0 {
			fmt.Fprintf(&s, "packets.packet.%d.side_data_list.side_data.0.skip_samples=%d\n", i, p.skip)
		}
		if p.discard != 0 {
			fmt.Fprintf(&s, "packets.packet.%d.side_data_list.side_data.0.discard_padding=%d\n", i, p.discard)
		}
	}
	return s.String()
}

func evidenceRunner(t *testing.T, packets, frames map[string]string) qualityEvidenceRunner {
	t.Helper()
	return func(_ context.Context, args []string, stdout, stderr io.Writer) error {
		t.Helper()
		data := packets
		if slices.Contains(args, "-show_frames") {
			data = frames
		}
		path := args[len(args)-1]
		body, ok := data[path]
		if !ok {
			t.Fatalf("unexpected evidence invocation %q", args)
		}
		// Deliberately split fields and records across writer calls.
		for len(body) > 0 {
			n := min(len(body), 13)
			if _, err := io.WriteString(stdout, body[:n]); err != nil {
				return err
			}
			body = body[n:]
		}
		return nil
	}
}

func longCopyEvidenceFixture(path string, duration float64, second bool) MediaInfo {
	info := MediaInfo{Path: path, DurationSeconds: duration, SizeBytes: 17 << 20, Streams: []Stream{
		{Index: 0, Type: "video", Codec: "h264", Profile: "High", Width: 160, Height: 90, PixelFormat: "yuv420p",
			SampleAspectRatio: "1:1", DisplayAspectRatio: "16:9", FrameRate: "60/1", AverageFrameRate: "60/1",
			FrameCount: 2400, TimeBase: "1/1000", StartSeconds: validationTime(0), DurationSeconds: duration, ExtradataHash: "SHA256:video"},
		{Index: 1, Type: "audio", Codec: "alac", SampleRate: 48000, Channels: 2, ChannelLayout: "stereo",
			TimeBase: "1/48000", StartSeconds: validationTime(0), DurationSeconds: duration, ExtradataHash: "SHA256:audio"},
		{Index: 2, Type: "subtitle", Codec: "mov_text", TimeBase: "1/1000", StartSeconds: validationTime(0),
			DurationSeconds: duration, ExtradataHash: "SHA256:subtitle"},
	}}
	if second {
		info.Streams[0].AverageFrameRate = "30/1"
		info.Streams[0].FrameCount = 1200
	}
	return info
}

func longCopyEvidenceRows(second bool, offsetVideo, offsetAudio int64, hashBase uint64, outputIndexes [3]int) []evidencePacketFixture {
	videoPTS := []int64{0, 10000, 20000, 30000}
	videoDur := []int64{10000, 10000, 10000, 10000}
	if second {
		videoPTS = []int64{0, 5000, 20000, 30000}
		videoDur = []int64{5000, 15000, 10000, 10000}
	}
	var rows []evidencePacketFixture
	for i := 0; i < 4; i++ {
		rows = append(rows, evidencePacketFixture{stream: outputIndexes[0], pts: videoPTS[i] + offsetVideo, dts: videoPTS[i] + offsetVideo, duration: videoDur[i], hash: hashBase + uint64(i+1)})
		rows = append(rows, evidencePacketFixture{stream: outputIndexes[1], pts: int64(i*480000) + offsetAudio, dts: int64(i*480000) + offsetAudio, duration: 480000, hash: hashBase + uint64(101+i)})
		if i == 0 || i == 2 {
			rows = append(rows, evidencePacketFixture{stream: outputIndexes[2], pts: int64(5000+i*10000) + offsetVideo, dts: int64(5000+i*10000) + offsetVideo, duration: 5000, hash: hashBase + uint64(201+i)})
		}
	}
	return rows
}

func longCopyFrameRows(second bool, offset int64, index, startRow int) string {
	pts := []int64{0, 1000, 2000, 3000}
	if second {
		pts = []int64{0, 500, 2000, 3000}
	}
	var s strings.Builder
	for i := range pts {
		pts[i] += offset
		fmt.Fprintf(&s, "frames.frame.%d.stream_index=%d\nframes.frame.%d.best_effort_timestamp=%d\n", startRow+i, index, startRow+i, pts[i])
	}
	return s.String()
}

func TestExportEvidenceCopyAndBFrames(t *testing.T) {
	a := evidenceFixture("in.mp4", 0, "1/60000")
	b := evidenceFixture("out.mp4", 7, "2/120000")
	packets := map[string]string{
		a.Path: evidencePackets(0, []int64{0, 2000, 1000}, []int64{-2000, -1000, 0}, 0),
		b.Path: evidencePackets(7, []int64{5000, 7000, 6000}, []int64{3000, 4000, 5000}, 0),
	}
	frames := map[string]string{a.Path: evidenceFrames(0, 0, 1000, 2000), b.Path: evidenceFrames(7, 5000, 6000, 7000)}
	r := QualityReport{Status: QualityPreserved, MetadataOnly: true}
	err := collectExportEvidence(context.Background(), &r, []MediaInfo{a}, b, []Segment{{}}, ModeCopy, evidenceRunner(t, packets, frames))
	if err != nil || r.Blocking || r.MetadataOnly || !r.PacketPTSVerified || r.Status != QualityPreserved {
		t.Fatalf("matching copy evidence: %+v %v", r, err)
	}
	validationCheck(t, r, "evidence.video[0].packet.pts", QualityPreserved, false)
	validationCheck(t, r, "evidence.video[0].packet.dts", QualityPreserved, false)
	validationCheck(t, r, "evidence.video.decodedFramePTS", QualityPreserved, false)
	// A different compressed sequence is not proof of damage (repacketization).
	packets[b.Path] = evidencePackets(7, []int64{5000, 7000, 6000}, []int64{3000, 4000, 5000}, 1)
	r = QualityReport{Status: QualityPreserved, MetadataOnly: true}
	err = collectExportEvidence(context.Background(), &r, []MediaInfo{a}, b, []Segment{{}}, ModeCopy, evidenceRunner(t, packets, frames))
	if err != nil || r.PacketPTSVerified || r.Status != QualityUnknown {
		t.Fatalf("changed payload incorrectly verified: %+v %v", r, err)
	}
	validationCheck(t, r, "evidence.video[0].packet.payload", QualityUnknown, false)
	// Matching payload with altered PTS is a proven presentation regression.
	packets[b.Path] = evidencePackets(7, []int64{5000, 8000, 6000}, []int64{3000, 4000, 5000}, 0)
	r = QualityReport{Status: QualityPreserved, MetadataOnly: true}
	err = collectExportEvidence(context.Background(), &r, []MediaInfo{a}, b, []Segment{{}}, ModeCopy, evidenceRunner(t, packets, frames))
	if !errors.Is(err, ErrExportQuality) || r.PacketPTSVerified {
		t.Fatalf("changed packet timestamps accepted: %+v %v", r, err)
	}
	validationCheck(t, r, "evidence.video[0].packet.pts", QualityRegression, true)
}

func TestExportEvidenceVFRAndTrim(t *testing.T) {
	a := evidenceFixture("in.mp4", 0, "1/1000")
	b := evidenceFixture("out.mp4", 0, "1/1000")
	packets := map[string]string{b.Path: evidencePackets(0, []int64{0, 20, 40}, []int64{0, 20, 40}, 0)}
	for _, tc := range []struct {
		name           string
		seg            Segment
		source, output []int64
		want           QualityStatus
		field          string
	}{
		{"VFR preserved", Segment{}, []int64{0, 10, 40, 50}, []int64{0, 10, 40, 50}, QualityPreserved, "evidence.video.decodedCadence"},
		{"VFR flattened same count", Segment{}, []int64{0, 10, 40, 60}, []int64{0, 20, 40, 60}, QualityRegression, "evidence.video.decodedFramePTS"},
		{"decoded loss", Segment{}, []int64{0, 10, 40, 60}, []int64{0, 40, 60}, QualityRegression, "evidence.video.decodedFrameCount"},
		{"trim selected frames", Segment{Start: 5 * time.Millisecond, End: 65 * time.Millisecond}, []int64{0, 10, 20, 40, 60, 80}, []int64{0, 10, 30, 50}, QualityPreserved, "evidence.video.decodedFramePTS"},
		{"trim dropped frame", Segment{Start: 5 * time.Millisecond, End: 65 * time.Millisecond}, []int64{0, 10, 20, 40, 60, 80}, []int64{0, 30, 50}, QualityRegression, "evidence.video.decodedFrameCount"},
		{"trim boundary ambiguous", Segment{Start: 10 * time.Millisecond, End: 65 * time.Millisecond}, []int64{0, 10, 20, 40, 60, 80}, []int64{0, 30, 50}, QualityUnknown, "evidence.video.decodedFramePTS"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := QualityReport{Status: QualityPreserved, MetadataOnly: true}
			frames := map[string]string{a.Path: evidenceFrames(0, tc.source...), b.Path: evidenceFrames(0, tc.output...)}
			err := collectExportEvidence(context.Background(), &r, []MediaInfo{a}, b, []Segment{tc.seg}, ModeEncode, evidenceRunner(t, packets, frames))
			block := tc.want == QualityRegression
			if errors.Is(err, ErrExportQuality) != block || r.Blocking != block || r.PacketPTSVerified || r.MetadataOnly {
				t.Fatalf("unexpected evidence: %+v %v", r, err)
			}
			validationCheck(t, r, tc.field, tc.want, block)
		})
	}
}

func TestExportEvidenceCopyRelativeAudioOrigin(t *testing.T) {
	a := evidenceFixture("in.mp4", 0, "1/1000")
	b := evidenceFixture("out.mp4", 4, "1/1000")
	a.Streams = append(a.Streams, Stream{Index: 1, Type: "audio", TimeBase: "1/1000"})
	b.Streams = append(b.Streams, Stream{Index: 5, Type: "audio", TimeBase: "1/1000"})
	for _, shifted := range []bool{false, true} {
		before := newQualityFlatWriter(a.Streams, false, true, nil)
		after := newQualityFlatWriter(b.Streams, false, true, nil)
		audioStart := 110
		if shifted {
			audioStart += 10
		}
		for i, w := range []*qualityFlatWriter{before, after} {
			vi, ai, vStart, aStart := 0, 1, 0, 10
			if i == 1 {
				vi, ai, vStart, aStart = 4, 5, 100, audioStart
			}
			_, _ = fmt.Fprintf(w, "packets.packet.0.stream_index=%d\npackets.packet.0.pts=%d\npackets.packet.0.dts=%d\npackets.packet.0.data_hash=\"SHA256:%064x\"\n", vi, vStart, vStart, 1)
			_, _ = fmt.Fprintf(w, "packets.packet.1.stream_index=%d\npackets.packet.1.pts=%d\npackets.packet.1.dts=%d\npackets.packet.1.data_hash=\"SHA256:%064x\"\n", ai, aStart, aStart, 2)
		}
		r := QualityReport{Status: QualityPreserved}
		qualityComparePacketScans(&r, a, b, before.finish(), after.finish())
		if r.PacketPTSVerified == shifted || r.Blocking {
			t.Fatalf("relative offset certification incorrect: shifted=%t %+v", shifted, r)
		}
	}
}

func TestExportEvidenceCopyAudioTrim(t *testing.T) {
	a := evidenceFixture("in.mp4", 0, "1/48000")
	b := evidenceFixture("out.mp4", 0, "1/48000")
	a.Streams[0].Type, b.Streams[0].Type = "audio", "audio"
	for _, skip := range []int{1024, 512} {
		before := newQualityFlatWriter(a.Streams, false, true, nil)
		after := newQualityFlatWriter(b.Streams, false, true, nil)
		_, _ = fmt.Fprint(before, evidencePackets(0, []int64{-1024}, []int64{-1024}, 0))
		_, _ = fmt.Fprint(after, evidencePackets(0, []int64{-1024}, []int64{-1024}, 0))
		_, _ = fmt.Fprint(before, "packets.packet.0.side_data_list.side_data.0.skip_samples=1024\n")
		_, _ = fmt.Fprintf(after, "packets.packet.0.side_data_list.side_data.0.skip_samples=%d\n", skip)
		r := QualityReport{Status: QualityPreserved}
		qualityComparePacketScans(&r, a, b, before.finish(), after.finish())
		if r.PacketPTSVerified != (skip == 1024) {
			t.Fatalf("audio trim evidence: skip=%d %+v", skip, r)
		}
	}
}

func TestExportEvidenceBoundedConcat(t *testing.T) {
	a := evidenceFixture("first.mp4", 0, "1/1000")
	b := evidenceFixture("second.mp4", 0, "1/1000")
	out := evidenceFixture("out.mp4", 0, "1/1000")
	out.DurationSeconds = 2
	packets := map[string]string{out.Path: evidencePackets(0, []int64{0, 10, 40}, []int64{0, 10, 40}, 0)}
	for _, tc := range []struct {
		name  string
		pts   []int64
		field string
		block bool
	}{
		{"segment timing", []int64{0, 10, 40, 100, 130, 140}, "evidence.video.internalJoins", false},
		{"second segment flattened", []int64{0, 10, 40, 100, 120, 140}, "evidence.video.segment[1].decodedFramePTS", true},
		{"missing frame", []int64{0, 10, 40, 100, 130}, "evidence.video.decodedFrameCount", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := QualityReport{Status: QualityPreserved, MetadataOnly: true}
			frames := map[string]string{a.Path: evidenceFrames(0, 0, 10, 40), b.Path: evidenceFrames(0, 0, 30, 40), out.Path: evidenceFrames(0, tc.pts...)}
			err := collectExportEvidence(context.Background(), &r, []MediaInfo{a, b}, out, []Segment{{}, {}}, ModeEncode, evidenceRunner(t, packets, frames))
			if errors.Is(err, ErrExportQuality) != tc.block || r.Blocking != tc.block || r.PacketPTSVerified || r.MetadataOnly {
				t.Fatalf("concat evidence: %+v %v", r, err)
			}
			status := QualityUnknown
			if tc.block {
				status = QualityRegression
			}
			validationCheck(t, r, tc.field, status, tc.block)
		})
	}
}

func TestExportEvidenceBoundedUnknownAndDTS(t *testing.T) {
	a := evidenceFixture("long.mp4", 0, "1/1000")
	b := evidenceFixture("out.mp4", 0, "1/1000")
	a.DurationSeconds, b.DurationSeconds = 7200, 7200
	a.SizeBytes, b.SizeBytes = 2<<30, 2<<30
	for _, tc := range []struct {
		name  string
		dts   []int64
		block bool
	}{
		{"bounded prefix", []int64{0, 10, 20}, false},
		{"backward DTS", []int64{0, 20, 10}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			r := QualityReport{Status: QualityPreserved, MetadataOnly: true}
			err := collectExportEvidence(context.Background(), &r, []MediaInfo{a}, b, []Segment{{}}, ModeCopy, func(_ context.Context, args []string, stdout, stderr io.Writer) error {
				calls++
				if !slices.Contains(args, "%+#4096") || slices.Contains(args, "-show_frames") || slices.Contains(args, "-show_data_hash") {
					t.Fatalf("long scan is not bounded demux: %q", args)
				}
				_, err := io.WriteString(stdout, evidencePackets(0, []int64{0, 10, 20}, tc.dts, 0))
				return err
			})
			if calls != 1 || r.PacketPTSVerified || r.MetadataOnly || errors.Is(err, ErrExportQuality) != tc.block {
				t.Fatalf("prefix evidence: calls=%d %+v %v", calls, r, err)
			}
			if !tc.block {
				validationCheck(t, r, "evidence.packetTiming", QualityUnknown, false)
			} else {
				validationCheck(t, r, "evidence.output.stream[0].dtsOrder", QualityRegression, true)
			}
		})
	}
}

func TestExportEvidenceParserLimits(t *testing.T) {
	info := evidenceFixture("in.mp4", 0, "1/1000")
	for _, tc := range []struct{ name, body, reason string }{
		{"truncated", "packets.packet.0.stream_index=0", "incomplete_record"},
		{"unknown stream", "packets.packet.0.stream_index=999\n", "unknown_record_stream"},
		{"duplicate field", "packets.packet.0.stream_index=0\npackets.packet.0.stream_index=0\n", "duplicate_record_field"},
		{"line budget", strings.Repeat("x", qualityScanMaxLine+1), "line_budget"},
		{"record budget", fmt.Sprintf("packets.packet.%d.stream_index=0\n", qualityScanMaxRecords), "invalid_or_over_budget_record"},
		{"byte budget", strings.Repeat("x", qualityScanMaxBytes+1), "byte_budget"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			w := newQualityFlatWriter(info.Streams, false, false, cancel)
			_, _ = io.WriteString(w, tc.body)
			got := w.finish()
			if got.complete || got.reason != tc.reason || ctx.Err() == nil {
				t.Fatalf("bad parser limit result: %+v %v", got, ctx.Err())
			}
		})
	}
	r := QualityReport{Status: QualityPreserved, MetadataOnly: true}
	err := collectExportEvidence(context.Background(), &r, []MediaInfo{info}, info, []Segment{{}}, ModeCopy, func(context.Context, []string, io.Writer, io.Writer) error {
		return errors.New("uncertain child containment")
	})
	if err == nil || !r.Blocking || r.Status != QualityUnknown || r.PacketPTSVerified {
		t.Fatalf("uncertain runner accepted: %+v %v", r, err)
	}
}

func TestExportVFRRateEvidenceGate(t *testing.T) {
	a := evidenceFixture("in.mp4", 0, "1/1000")
	b := evidenceFixture("out.mp4", 0, "1/1000")
	for _, info := range []*MediaInfo{&a, &b} {
		info.Streams[0].AverageFrameRate = "42/1"
		info.Streams[0].FrameRate = "120/1"
		info.Streams[0].FrameCount = 3
	}
	for _, tc := range []struct {
		name       string
		hashOffset int
		frames     []int64
		want       bool
	}{
		{"matching variable cadence", 0, []int64{0, 10, 40}, true},
		{"changed compressed payload", 1, []int64{0, 10, 40}, false},
		{"missing decoded frame", 0, []int64{0, 40}, false},
		{"flattened decoded cadence", 0, []int64{0, 20, 40}, false},
		{"missing decoded evidence", 0, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := QualityReport{Status: QualityPreserved, MetadataOnly: true}
			r.add(fullCopyVFRRateField, QualityRegression, "42", "41", "rate differs", true)
			if !deferFullCopyVFRRateCheck(&r, []MediaInfo{a}, b, []Segment{{}}, ModeCopy) || r.Blocking {
				t.Fatal("narrow VFR check not deferred")
			}
			packets := map[string]string{a.Path: evidencePackets(0, []int64{0, 10, 40}, []int64{0, 10, 40}, 0), b.Path: evidencePackets(0, []int64{0, 10, 40}, []int64{0, 10, 40}, tc.hashOffset)}
			frames := map[string]string{a.Path: evidenceFrames(0, 0, 10, 40), b.Path: evidenceFrames(0, tc.frames...)}
			err := collectExportEvidence(context.Background(), &r, []MediaInfo{a}, b, []Segment{{}}, ModeCopy, evidenceRunner(t, packets, frames))
			if err == nil {
				err = requireFullCopyVFRRateEvidence(&r, b)
			}
			if (err == nil) != tc.want || r.Blocking == tc.want {
				t.Fatalf("unexpected adjudication: %+v %v", r, err)
			}
			if tc.want {
				validationCheck(t, r, fullCopyVFRRateField, QualityTransformed, false)
			}
		})
	}
	r := QualityReport{Status: QualityPreserved, MetadataOnly: true}
	r.add(fullCopyVFRRateField, QualityRegression, "42", "41", "rate differs", true)
	r.add("video[0].frameCount", QualityRegression, "3", "2", "frame loss", true)
	if deferFullCopyVFRRateCheck(&r, []MediaInfo{a}, b, []Segment{{}}, ModeCopy) || !r.Blocking {
		t.Fatal("unrelated blocking metadata was deferred")
	}
	r = QualityReport{Status: QualityPreserved, MetadataOnly: true}
	r.add(fullCopyVFRRateField, QualityRegression, "42", "41", "rate differs", true)
	a.Streams[0].FrameRate = a.Streams[0].AverageFrameRate
	if deferFullCopyVFRRateCheck(&r, []MediaInfo{a}, b, []Segment{{}}, ModeCopy) || !r.Blocking {
		t.Fatal("CFR metadata disagreement was deferred")
	}
}

func TestExportCopyConcatEvidenceFailsClosed(t *testing.T) {
	a := evidenceFixture("a.mp4", 0, "1/1000")
	b := evidenceFixture("b.mp4", 0, "1/1000")
	out := evidenceFixture("out.mp4", 0, "1/1000")
	a.DurationSeconds, b.DurationSeconds, out.DurationSeconds = .003, .003, .006
	inputs, segs := []MediaInfo{a, b}, []Segment{{}, {}}
	packets := map[string]string{
		a.Path: evidencePackets(0, []int64{0, 1, 2}, []int64{0, 1, 2}, 0),
		b.Path: evidencePackets(0, []int64{0, 1, 2}, []int64{0, 1, 2}, 3),
	}
	proof, err := prepareCopyConcatEvidence(context.Background(), inputs, segs, evidenceRunner(t, packets, nil))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name       string
		pts        []int64
		hashOffset int
		want       bool
	}{
		{"exact join", []int64{0, 1, 2, 3, 4, 5}, 0, true},
		{"extra tick at join", []int64{0, 1, 2, 4, 5, 6}, 0, false},
		{"backward DTS", []int64{0, 1, 2, 1, 2, 3}, 0, false},
		{"changed ordered payload", []int64{0, 1, 2, 3, 4, 5}, 1, false},
		{"dropped packet", []int64{0, 1, 2, 3, 4}, 0, false},
		{"incomplete evidence", nil, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			packets[out.Path] = evidencePackets(0, tc.pts, tc.pts, tc.hashOffset)
			scan, err := qualityRunScan(context.Background(), out, false, true, false, evidenceRunner(t, packets, nil))
			if err != nil {
				t.Fatal(err)
			}
			r := QualityReport{Status: QualityPreserved}
			err = proof.verify(&r, out, scan)
			if (err == nil) != tc.want || r.PacketPTSVerified != tc.want || r.Blocking == tc.want {
				t.Fatalf("concat proof: %+v %v", r, err)
			}
		})
	}
	inputs[0].DurationSeconds = 1e-3 // shorter than actual measured packet end
	if _, err := prepareCopyConcatEvidence(context.Background(), inputs, segs, evidenceRunner(t, packets, nil)); !errors.Is(err, ErrCopyConcatUnsafe) {
		t.Fatalf("overlapping source seam accepted: %v", err)
	}
	inputs[0].DurationSeconds = 7200
	if _, err := prepareCopyConcatEvidence(context.Background(), inputs, segs, func(context.Context, []string, io.Writer, io.Writer) error {
		t.Fatal("long input should not launch a full packet scan")
		return nil
	}); !errors.Is(err, ErrCopyConcatUnsafe) {
		t.Fatalf("unbounded source accepted: %v", err)
	}
}

func TestExportCopyConcatAACDecisionEvidence(t *testing.T) {
	fixture := func(path, codec string) MediaInfo {
		m := evidenceFixture(path, 0, "1/1000")
		m.DurationSeconds = .002
		m.Streams[0].Type, m.Streams[0].Codec = "audio", codec
		return m
	}
	a, b, c := fixture("a.mp4", "aac"), fixture("b.mp4", "aac"), fixture("c.mp4", "aac")
	packets := map[string]string{
		a.Path: evidencePackets(0, []int64{-1, 0, 1}, []int64{-1, 0, 1}, 0),
		b.Path: evidencePackets(0, []int64{-1, 0, 1}, []int64{-1, 0, 1}, 3),
		c.Path: "",
	}
	_, err := prepareCopyConcatEvidence(context.Background(), []MediaInfo{a, b}, []Segment{{}, {}}, evidenceRunner(t, packets, nil))
	if !errors.Is(err, ErrCopyConcatUnsafe) || !errors.Is(err, errCopyConcatAACSeam) {
		t.Fatalf("measured AAC seam not classified: %v", err)
	}
	_, err = prepareCopyConcatEvidence(context.Background(), []MediaInfo{a, b, c}, []Segment{{}, {}, {}}, evidenceRunner(t, packets, nil))
	if !errors.Is(err, ErrCopyConcatUnsafe) || errors.Is(err, errCopyConcatAACSeam) {
		t.Fatalf("missing third input evidence must not authorize Auto: %v", err)
	}
	c.DurationSeconds = 7200
	_, err = prepareCopyConcatEvidence(context.Background(), []MediaInfo{a, b, c}, []Segment{{}, {}, {}}, func(context.Context, []string, io.Writer, io.Writer) error {
		t.Fatal("over-budget selection must be rejected before scanning")
		return nil
	})
	if !errors.Is(err, ErrCopyConcatUnsafe) || errors.Is(err, errCopyConcatAACSeam) {
		t.Fatalf("over-budget selection must not authorize Auto: %v", err)
	}
	a.Streams[0].Codec, b.Streams[0].Codec = "alac", "alac"
	_, err = prepareCopyConcatEvidence(context.Background(), []MediaInfo{a, b}, []Segment{{}, {}}, evidenceRunner(t, packets, nil))
	if !errors.Is(err, ErrCopyConcatUnsafe) || errors.Is(err, errCopyConcatAACSeam) {
		t.Fatalf("non-AAC seam must not authorize Auto: %v", err)
	}
}

func TestExportStreamingPacketParserRetainsNoPacketArrays(t *testing.T) {
	const records = 17000
	info := evidenceFixture("streaming.mp4", 0, "1/1000")
	rows := make([]evidencePacketFixture, records)
	for i := range rows {
		rows[i] = evidencePacketFixture{stream: 0, pts: int64(i), dts: int64(i), duration: 1, hash: uint64(i + 1)}
	}
	body := evidencePacketRows(rows)
	sinkCount := 0
	writer := newQualityFlatWriterWithConfig(info.Streams, false, true, nil, qualityScanConfig{
		maxBytes: qualityLongScanMaxBytes, maxRecords: qualityLongScanMaxRecords,
		recordSink: func(record qualityEvidenceRecord) error {
			if !record.hasPayload || !record.hasPTS || !record.hasDTS {
				return errors.New("streamed packet evidence incomplete")
			}
			sinkCount++
			return nil
		},
	})
	for len(body) > 0 {
		n := min(len(body), 4093)
		if _, err := io.WriteString(writer, body[:n]); err != nil {
			t.Fatal(err)
		}
		body = body[n:]
	}
	scan := writer.finish()
	track := scan.tracks[0]
	if !scan.complete || sinkCount != records || track.recordCount != records || !track.allHashes ||
		!track.allDTS || track.dtsDecreasing || len(track.times) != 0 ||
		len(track.packetHashes) != 0 || len(track.packetTrim) != 0 || len(track.hash.Sum(nil)) != 32 {
		t.Fatalf("streaming parser retained arrays or lost records: scan=%+v track=%+v sink=%d", scan, track, sinkCount)
	}
	for _, tc := range []struct {
		name   string
		cfg    qualityScanConfig
		body   string
		reason string
	}{
		{"record cap", qualityScanConfig{maxBytes: 4096, maxRecords: 1}, evidencePacketRows(rows[:2]), "invalid_or_over_budget_record"},
		{"byte cap", qualityScanConfig{maxBytes: 64, maxRecords: 10}, evidencePacketRows(rows[:1]), "byte_budget"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newQualityFlatWriterWithConfig(info.Streams, false, true, nil, tc.cfg)
			_, _ = io.WriteString(w, tc.body)
			got := w.finish()
			if got.complete || got.reason != tc.reason {
				t.Fatalf("long streaming parser ignored %s: %+v", tc.name, got)
			}
		})
	}
}

func TestExportStreamingCopyConcatBudgetsFailClosed(t *testing.T) {
	a := longCopyEvidenceFixture("budget-a.mp4", 40, false)
	b := longCopyEvidenceFixture("budget-b.mp4", 40, true)
	segments := []Segment{{}, {}}
	run := func(context.Context, []string, io.Writer, io.Writer) error {
		t.Fatal("budget rejection must happen before launching FFprobe")
		return nil
	}
	b.SizeBytes = qualityLongPacketMaxBytes + 1
	if _, err := prepareCopyConcatEvidence(context.Background(), []MediaInfo{a, b}, segments, run); !errors.Is(err, ErrCopyConcatUnsafe) {
		t.Fatalf("per-input byte budget was not enforced: %v", err)
	}
	b.SizeBytes = 17 << 20
	b.DurationSeconds = 141
	if _, err := prepareCopyConcatEvidence(context.Background(), []MediaInfo{a, b}, segments, run); !errors.Is(err, ErrCopyConcatUnsafe) {
		t.Fatalf("aggregate duration budget was not enforced: %v", err)
	}
	b.DurationSeconds = 40
	b.SizeBytes = 17 << 20
	b.Streams[2].Codec = "different-subtitle-codec"
	if _, err := prepareCopyConcatEvidence(context.Background(), []MediaInfo{a, b}, segments, run); !errors.Is(err, ErrCopyConcatUnsafe) {
		t.Fatalf("incompatible subtitle stream was not rejected: %v", err)
	}
}

func TestExportStreamingAACAutoDecisionRetainsFrameProof(t *testing.T) {
	a := longCopyEvidenceFixture("aac-a.mp4", 40, false)
	b := longCopyEvidenceFixture("aac-b.mp4", 40, true)
	a.Streams[1].Codec, b.Streams[1].Codec = "aac", "aac"
	segments := []Segment{{}, {}}
	first := longCopyEvidenceRows(false, 0, 0, 0, [3]int{0, 1, 2})
	second := longCopyEvidenceRows(true, 0, 0, 1000, [3]int{0, 1, 2})
	first[9].pts, first[9].dts = 1920000, 1920000
	second[1].pts, second[1].dts = -1024, -1024
	packets := map[string]string{a.Path: evidencePacketRows(first), b.Path: evidencePacketRows(second)}
	proof, err := prepareCopyConcatEvidence(context.Background(), []MediaInfo{a, b}, segments, evidenceRunner(t, packets, nil))
	if !errors.Is(err, ErrCopyConcatUnsafe) || !errors.Is(err, errCopyConcatAACSeam) || proof == nil || proof.streaming == nil {
		t.Fatalf("measured long AAC seam did not retain source frame evidence: proof=%+v err=%v", proof, err)
	}
	out := longCopyEvidenceFixture("aac-auto-encode.mp4", 80, false)
	out.SizeBytes = 34 << 20
	out.Streams[0].Index, out.Streams[1].Index, out.Streams[2].Index = 7, 8, 9
	out.Streams[0].FrameCount = 4800
	outputRows := append(
		longCopyEvidenceRows(false, 0, 0, 0, [3]int{7, 8, 9}),
		longCopyEvidenceRows(true, 40000, 1920000, 1000, [3]int{7, 8, 9})...,
	)
	packets[out.Path] = evidencePacketRows(outputRows)
	frames := map[string]string{
		a.Path:   longCopyFrameRows(false, 0, 0, 0),
		b.Path:   longCopyFrameRows(true, 0, 0, 0),
		out.Path: longCopyFrameRows(false, 0, 7, 0) + longCopyFrameRows(true, 40000, 7, 4),
	}
	r := QualityReport{Status: QualityPreserved, MetadataOnly: true}
	if err := collectExportEvidenceWithConcat(context.Background(), &r, []MediaInfo{a, b}, out, segments, ModeEncode, proof, evidenceRunner(t, packets, frames)); err != nil {
		t.Fatalf("Auto-selected encode frame proof: %+v %v", r, err)
	}
	if r.Blocking || r.MetadataOnly || r.PacketPTSVerified {
		t.Fatalf("Auto encode claimed copy packet proof or lost frame proof: %+v", r)
	}
	validationCheck(t, r, "evidence.video.decodedFrameCount", QualityPreserved, false)
	validationCheck(t, r, "evidence.video.decodedFramePTS", QualityPreserved, false)
	validationCheck(t, r, "evidence.video.decodedCadence", QualityPreserved, false)
}

func TestExportStreamingCopyConcatPacketAndFrameProof(t *testing.T) {
	a := longCopyEvidenceFixture("long-cfr.mp4", 40, false)
	b := longCopyEvidenceFixture("long-vfr.mp4", 40, true)
	inputs, segments := []MediaInfo{a, b}, []Segment{{}, {}}
	packets := map[string]string{
		a.Path: evidencePacketRows(longCopyEvidenceRows(false, 0, 0, 0, [3]int{0, 1, 2})),
		b.Path: evidencePacketRows(longCopyEvidenceRows(true, 0, 0, 1000, [3]int{0, 1, 2})),
	}
	frames := map[string]string{
		a.Path: longCopyFrameRows(false, 0, 0, 0),
		b.Path: longCopyFrameRows(true, 0, 0, 0),
	}
	proof, err := prepareCopyConcatEvidence(context.Background(), inputs, segments, evidenceRunner(t, packets, frames))
	if err != nil || proof == nil || proof.streaming == nil || proof.streaming.totalRecords != 20 {
		t.Fatalf("long streaming source proof: proof=%+v err=%v", proof, err)
	}
	for _, index := range proof.streaming.streamOrder {
		track := proof.streaming.streams[index]
		if len(track.segments) != 2 {
			t.Fatalf("stream %d did not retain bounded per-segment summaries: %+v", index, track)
		}
	}
	out := longCopyEvidenceFixture("long-concat.mp4", 80, false)
	out.SizeBytes = 34 << 20
	out.Streams[0].Index, out.Streams[1].Index, out.Streams[2].Index = 7, 8, 9
	out.Streams[0].FrameCount = 4800
	packets[out.Path] = evidencePacketRows(append(
		longCopyEvidenceRows(false, 0, 0, 0, [3]int{7, 8, 9}),
		longCopyEvidenceRows(true, 40000, 1920000, 1000, [3]int{7, 8, 9})...,
	))
	frames[out.Path] = longCopyFrameRows(false, 0, 7, 0) + longCopyFrameRows(true, 40000, 7, 4)
	runner := evidenceRunner(t, packets, frames)
	scan, err := qualityRunCopyConcatStreamingOutput(context.Background(), out, proof.streaming, runner)
	if err != nil || !scan.complete {
		t.Fatalf("long output packet proof: %+v %v", scan, err)
	}
	r := QualityReport{Status: QualityPreserved}
	qualityOrderedDTS(&r, out, scan)
	if r.Blocking {
		t.Fatalf("long output DTS regression: %+v", r)
	}
	if err := verifyCopyConcatStreamingReport(&r, proof.streaming); err != nil || !r.PacketPTSVerified {
		t.Fatalf("long output packet sequence: %+v %v", r, err)
	}
	if err := qualityCollectConcatFramesStreaming(context.Background(), &r, inputs, segments, out, proof.streaming, runner); err != nil {
		t.Fatalf("long output frame cadence proof: %+v %v", r, err)
	}
	if r.Blocking || r.MetadataOnly || !r.PacketPTSVerified {
		t.Fatalf("long copy evidence not complete: %+v", r)
	}
	for _, field := range []string{
		"evidence.concat.stream[0].packetSequence", "evidence.concat.stream[1].packetSequence",
		"evidence.concat.stream[2].packetSequence", "evidence.concat.packetSeams",
		"evidence.video.decodedFrameCount", "evidence.video.decodedFrameOrder",
		"evidence.video.decodedFramePTS", "evidence.video.decodedCadence", "evidence.video.internalJoins",
	} {
		found := false
		for _, check := range r.Checks {
			if check.Field == field && check.Status == QualityPreserved && !check.Blocking {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("missing long proof field %s: %+v", field, r.Checks)
		}
	}
	// A single changed interior packet PTS, payload digest or audio trim field
	// must invalidate the ordered sequence even though every source stays small.
	for _, tc := range []struct {
		name   string
		mutate func([]evidencePacketFixture) []evidencePacketFixture
	}{
		{"payload", func(rows []evidencePacketFixture) []evidencePacketFixture { rows[8].hash++; return rows }},
		{"interior PTS", func(rows []evidencePacketFixture) []evidencePacketFixture { rows[8].pts++; return rows }},
		{"backward DTS", func(rows []evidencePacketFixture) []evidencePacketFixture { rows[8].dts = 59999; return rows }},
		{"audio skip samples", func(rows []evidencePacketFixture) []evidencePacketFixture { rows[9].skip = 128; return rows }},
		{"subtitle packet removed", func(rows []evidencePacketFixture) []evidencePacketFixture { return append(rows[:7], rows[8:]...) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rows := longCopyEvidenceRows(true, 40000, 1920000, 1000, [3]int{7, 8, 9})
			rows = tc.mutate(rows)
			packets[out.Path] = evidencePacketRows(append(longCopyEvidenceRows(false, 0, 0, 0, [3]int{7, 8, 9}), rows...))
			got, err := qualityRunCopyConcatStreamingOutput(context.Background(), out, proof.streaming, evidenceRunner(t, packets, frames))
			if err != nil || got.complete {
				t.Fatalf("changed %s was accepted: %+v %v", tc.name, got, err)
			}
		})
	}
	frames[out.Path] = longCopyFrameRows(false, 0, 7, 0) + longCopyFrameRows(true, 40000, 7, 4)
	frameRows := []int64{40000, 40500, 42000, 43000}
	frameRows[2]++
	var changedFrames strings.Builder
	for i, pts := range append([]int64{0, 1000, 2000, 3000}, frameRows...) {
		fmt.Fprintf(&changedFrames, "frames.frame.%d.stream_index=7\nframes.frame.%d.best_effort_timestamp=%d\n", i, i, pts)
	}
	frames[out.Path] = changedFrames.String()
	frameReport := QualityReport{Status: QualityPreserved}
	if err := qualityCollectConcatFramesStreaming(context.Background(), &frameReport, inputs, segments, out, proof.streaming, evidenceRunner(t, packets, frames)); !errors.Is(err, ErrExportQuality) || !frameReport.Blocking {
		t.Fatalf("changed VFR decoded cadence was accepted: %+v %v", frameReport, err)
	}
}

func TestExportMultiAudio(t *testing.T) {
	a, b := validationFixture(), validationFixture()
	for _, info := range []*MediaInfo{&a, &b} {
		info.Streams = append(info.Streams, Stream{Index: 3, Type: "audio", Channels: 6, ChannelLayout: "5.1", SampleRate: 44100})
	}
	b.Streams[0].SampleAspectRatio = "2:2"
	args, err := encodeArgs([]Segment{{}, {}}, []MediaInfo{a, b}, "out.mp4", &Report{}, 2, false)
	if err != nil {
		t.Fatal(err)
	}
	graph := args[slices.Index(args, "-filter_complex")+1]
	for _, want := range []string{"[0:3]atrim=", "[1:3]atrim=", "concat=n=2:v=1:a=2[vout][aout0][aout1]"} {
		if !strings.Contains(graph, want) {
			t.Fatalf("missing %s in %s", want, graph)
		}
	}
	for _, want := range []string{"[aout0]", "[aout1]", "-b:a:0", "-b:a:1", "192k", "384k", "-ar:a:0", "-ar:a:1", "48000", "44100"} {
		if !slices.Contains(args, want) {
			t.Fatalf("missing %s in %q", want, args)
		}
	}
	b.Streams[2].SampleRate = 48000
	if _, err := encodeArgs([]Segment{{}, {}}, []MediaInfo{a, b}, "out.mp4", &Report{}, 2, false); err == nil {
		t.Fatal("secondary audio mismatch accepted")
	}
	a.Streams = append(a.Streams, Stream{Index: 4, Type: "subtitle"})
	if _, err := encodeArgs([]Segment{{}}, []MediaInfo{a}, "out.mp4", &Report{}, 2, false); err == nil {
		t.Fatal("unsupported track dropped")
	}
}

func TestExportSourcePinAndFallbackFence(t *testing.T) {
	p := filepath.Join(t.TempDir(), "source.mp4")
	if err := os.WriteFile(p, []byte("abc"), 0600); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	pin, err := pinExportSource(ctx, p, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := verifyPinnedExportSources(ctx, []pinnedExportSource{pin}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("xyz"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := verifyPinnedExportSources(ctx, []pinnedExportSource{pin}); !errors.Is(err, ErrExportSourceChanged) {
		t.Fatalf("same-size source mutation: %v", err)
	}
	req, opts, cpu, report := hardwareExportFixture(t)
	fences, runs := 0, 0
	req.CheckEffect = func(context.Context) error {
		fences++
		if fences > 1 {
			return ErrOutputLimit
		}
		return nil
	}
	err = runExportEncode(ctx, req, opts, cpu, &report, func(context.Context, HardwareEncoder) HardwareProbeResult {
		return HardwareProbeResult{Encoder: req.HardwareEncoder, State: HardwareProbeSampleVerified, Reason: "decoded_sample_matches"}
	}, func(context.Context, outputOptions, ...string) error {
		runs++
		return errors.New("clean hardware exit")
	}, func(error) bool { return true })
	if !errors.Is(err, ErrOutputLimit) || runs != 1 || fences != 2 || report.UsedEncoder != "" {
		t.Fatalf("resource denied fallback: fences=%d runs=%d report=%+v err=%v", fences, runs, report, err)
	}
}
