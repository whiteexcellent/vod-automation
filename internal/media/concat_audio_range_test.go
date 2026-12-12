package media

import "testing"

func TestConcatAudioRangePreservesOffsetsAndExplicitTrims(t *testing.T) {
	zero, delay := 0.0, 0.1
	video := Stream{StartSeconds: &zero, DurationSeconds: 2}
	audio := Stream{StartSeconds: &zero, DurationSeconds: 2, Codec: "aac", SampleRate: 48000}
	info := MediaInfo{DurationSeconds: 2}
	const base = "start=0"
	if got := concatAudioRange(base, Segment{}, info, video, audio); got != "start=0:end=2.000000000" {
		t.Fatal(got)
	}
	for _, alter := range []func(*Stream){
		func(s *Stream) { s.StartSeconds = nil }, func(s *Stream) { s.StartSeconds = &delay },
		func(s *Stream) { s.DurationSeconds = 2.1 }, func(s *Stream) { s.Codec = "opus" },
	} {
		a := audio
		alter(&a)
		if got := concatAudioRange(base, Segment{}, info, video, a); got != base {
			t.Fatal(got)
		}
	}
	if got := concatAudioRange("start=0:end=1", Segment{End: 1}, info, video, audio); got != "start=0:end=1" {
		t.Fatal(got)
	}
	if got := concatAudioRange(base, Segment{}, MediaInfo{}, video, audio); got != base {
		t.Fatal(got)
	}
}
