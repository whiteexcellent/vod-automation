package media

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
	"time"
)

const hardwareProbeMockSample = "mock-fragmented-mp4"
const hardwareProbeMockJSON = `{"streams":[{"codec_name":"h264","codec_type":"video","width":320,"height":192,"pix_fmt":"yuv420p","r_frame_rate":"60/1","avg_frame_rate":"120/2","nb_read_frames":"12"}]}`

func TestHardwareProbeCandidateCommands(t *testing.T) {
	for _, tc := range []struct {
		name     string
		platform string
		encoder  HardwareEncoder
	}{
		{"NVENC", "windows", EncoderNVENC},
		{"QSV", "linux", EncoderQSV},
		{"AMF", "windows", EncoderAMF},
		{"VAAPI", "linux", EncoderVAAPI},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			var deadline time.Time
			result := probeHardwareEncoder(context.Background(), tc.encoder, tc.platform, time.Second,
				func(ctx context.Context, tool HardwareProbeTool, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
					calls++
					gotDeadline, hasDeadline := ctx.Deadline()
					if !hasDeadline {
						t.Fatal("missing deadline")
					}
					if calls == 1 {
						deadline = gotDeadline
						if tool != HardwareProbeFFmpeg || stdin != nil || args[len(args)-1] != "pipe:1" {
							t.Fatalf("unsafe encode invocation: %s %v", tool, args)
						}
						for flag, want := range map[string]string{
							"-f": "lavfi", "-i": "testsrc2=size=320x192:rate=60:duration=0.2",
							"-frames:v": "12", "-c:v": string(tc.encoder), "-fs": "1048576",
							"-protocol_whitelist": "pipe", "-filter_threads": "1", "-threads:v": "1",
						} {
							if hardwareTestArg(args, flag) != want {
								t.Fatalf("encode %s = %q, want %q", flag, hardwareTestArg(args, flag), want)
							}
						}
						if tc.encoder == EncoderVAAPI {
							if hardwareTestArg(args, "-vaapi_device") != "/dev/dri/renderD128" ||
								hardwareTestArg(args, "-vf") != "format=nv12,hwupload" {
								t.Fatalf("unexpected VAAPI arguments: %v", args)
							}
						} else if hardwareTestArg(args, "-vaapi_device") != "" ||
							hardwareTestArg(args, "-pix_fmt") != "nv12" {
							t.Fatalf("unexpected non-VAAPI arguments: %v", args)
						}
						_, err := io.WriteString(stdout, hardwareProbeMockSample)
						return err
					}
					if calls != 2 || tool != HardwareProbeFFprobe || stdin == nil || !gotDeadline.Equal(deadline) {
						t.Fatalf("unexpected verification call or renewed deadline: %d %s", calls, tool)
					}
					in, err := io.ReadAll(stdin)
					if err != nil || string(in) != hardwareProbeMockSample {
						t.Fatalf("did not verify the actual encoded bytes: %q %v", in, err)
					}
					if hardwareTestArg(args, "-i") != "pipe:0" ||
						hardwareTestArg(args, "-protocol_whitelist") != "pipe" ||
						hardwareTestArg(args, "-format_whitelist") != "mov" ||
						hardwareTestArg(args, "-err_detect") != "explode" ||
						!strings.Contains(strings.Join(args, " "), "-count_frames") {
						t.Fatalf("unexpected verification arguments: %v", args)
					}
					_, err = io.WriteString(stdout, hardwareProbeMockJSON)
					return err
				})
			if calls != 2 || result != (HardwareProbeResult{Encoder: tc.encoder, State: HardwareProbeSampleVerified, Reason: "decoded_sample_matches"}) {
				t.Fatalf("unexpected result after %d calls: %+v", calls, result)
			}
		})
	}
}

func hardwareTestArg(args []string, flag string) string {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == flag {
			return args[i+1]
		}
	}
	return ""
}

func TestHardwareProbeRejectsBeforeRunning(t *testing.T) {
	for _, tc := range []struct {
		encoder  HardwareEncoder
		platform string
		reason   string
	}{
		{"", "windows", "invalid_candidate"},
		{"libx264", "windows", "invalid_candidate"},
		{"h264_nvenc -i private-token", "windows", "invalid_candidate"},
		{"h264_nvenc\n-url", "windows", "invalid_candidate"},
		{EncoderVAAPI, "windows", "platform_not_probed"},
		{EncoderAMF, "linux", "platform_not_probed"},
		{EncoderNVENC, "darwin", "platform_not_probed"},
		{EncoderQSV, "darwin", "platform_not_probed"},
	} {
		t.Run(string(tc.encoder)+"/"+tc.platform, func(t *testing.T) {
			result := probeHardwareEncoder(context.Background(), tc.encoder, tc.platform, time.Second,
				func(context.Context, HardwareProbeTool, []string, io.Reader, io.Writer, io.Writer) error {
					t.Fatal("unexpected command")
					return nil
				})
			if result.State != HardwareProbeUnknown || result.Reason != tc.reason {
				t.Fatalf("unexpected result: %+v", result)
			}
			if tc.reason == "invalid_candidate" && result.Encoder != "" {
				t.Fatalf("untrusted encoder echoed: %+v", result)
			}
		})
	}
	result := probeHardwareEncoder(context.Background(), EncoderNVENC, "windows", time.Second, nil)
	if result.State != HardwareProbeUnknown || result.Reason != "runner_unavailable" {
		t.Fatalf("nil runner was not handled: %+v", result)
	}
}

func TestHardwareProbeFailureStates(t *testing.T) {
	type stage struct {
		output string
		log    string
		err    error
	}
	validEncode := stage{output: hardwareProbeMockSample}
	validProbe := stage{output: hardwareProbeMockJSON}
	for _, tc := range []struct {
		name   string
		encode stage
		probe  stage
		state  HardwareProbeState
		reason string
		calls  int
	}{
		{"nonzero encode", stage{err: ErrHardwareProbeProcessExit}, validProbe, HardwareProbeUnavailable, "encode_failed", 1},
		{"runner failed", stage{err: errors.New("private-path-or-token")}, validProbe, HardwareProbeUnknown, "encode_runner_failed", 1},
		{"encode error log", stage{output: hardwareProbeMockSample, log: "private-path-or-token"}, validProbe, HardwareProbeUnavailable, "encode_reported_error", 1},
		{"empty encode", stage{}, validProbe, HardwareProbeUnavailable, "empty_sample", 1},
		{"oversize encode", stage{output: strings.Repeat("x", hardwareProbeBytes+1)}, validProbe, HardwareProbeUnknown, "encode_output_limit", 1},
		{"oversize encode log", stage{output: hardwareProbeMockSample, log: strings.Repeat("x", hardwareProbeLogs+1)}, validProbe, HardwareProbeUnknown, "encode_output_limit", 1},
		{"probe error", validEncode, stage{err: ErrHardwareProbeProcessExit}, HardwareProbeUnknown, "probe_failed", 2},
		{"probe log", validEncode, stage{output: hardwareProbeMockJSON, log: "private-path-or-token"}, HardwareProbeUnavailable, "decode_reported_error", 2},
		{"oversize probe", validEncode, stage{output: strings.Repeat("x", hardwareProbeJSON+1)}, HardwareProbeUnknown, "probe_output_limit", 2},
		{"oversize probe log", validEncode, stage{output: hardwareProbeMockJSON, log: strings.Repeat("x", hardwareProbeLogs+1)}, HardwareProbeUnknown, "probe_output_limit", 2},
		{"malformed json", validEncode, stage{output: "{"}, HardwareProbeUnknown, "invalid_probe_response", 2},
		{"missing streams", validEncode, stage{output: "{}"}, HardwareProbeUnknown, "invalid_probe_response", 2},
		{"empty streams", validEncode, stage{output: `{"streams":[]}`}, HardwareProbeUnavailable, "sample_mismatch", 2},
		{"wrong codec", validEncode, stage{output: strings.Replace(hardwareProbeMockJSON, "h264", "hevc", 1)}, HardwareProbeUnavailable, "sample_mismatch", 2},
		{"wrong stream type", validEncode, stage{output: strings.Replace(hardwareProbeMockJSON, "video", "audio", 1)}, HardwareProbeUnavailable, "sample_mismatch", 2},
		{"wrong width", validEncode, stage{output: strings.Replace(hardwareProbeMockJSON, "320", "160", 1)}, HardwareProbeUnavailable, "sample_mismatch", 2},
		{"wrong height", validEncode, stage{output: strings.Replace(hardwareProbeMockJSON, "192", "96", 1)}, HardwareProbeUnavailable, "sample_mismatch", 2},
		{"wrong pixel format", validEncode, stage{output: strings.Replace(hardwareProbeMockJSON, "yuv420p", "yuv420p10le", 1)}, HardwareProbeUnavailable, "sample_mismatch", 2},
		{"wrong nominal rate", validEncode, stage{output: strings.Replace(hardwareProbeMockJSON, "60/1", "30/1", 1)}, HardwareProbeUnavailable, "sample_mismatch", 2},
		{"wrong avg rate", validEncode, stage{output: strings.Replace(hardwareProbeMockJSON, "120/2", "60000/1001", 1)}, HardwareProbeUnavailable, "sample_mismatch", 2},
		{"missing decoded count", validEncode, stage{output: strings.Replace(hardwareProbeMockJSON, "nb_read_frames", "nb_frames", 1)}, HardwareProbeUnavailable, "sample_mismatch", 2},
		{"short sample", validEncode, stage{output: strings.Replace(hardwareProbeMockJSON, `"12"`, `"11"`, 1)}, HardwareProbeUnavailable, "sample_mismatch", 2},
		{"zero denominator", validEncode, stage{output: strings.Replace(hardwareProbeMockJSON, "60/1", "60/0", 1)}, HardwareProbeUnavailable, "sample_mismatch", 2},
		{"extra stream", validEncode, stage{output: strings.Replace(hardwareProbeMockJSON, "]}", ",{}]}", 1)}, HardwareProbeUnavailable, "sample_mismatch", 2},
		{"probe error object", validEncode, stage{output: strings.Replace(hardwareProbeMockJSON, `{"streams"`, `{"error":{"code":-1},"streams"`, 1)}, HardwareProbeUnavailable, "sample_mismatch", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			result := probeHardwareEncoder(context.Background(), EncoderNVENC, "windows", time.Second,
				func(_ context.Context, tool HardwareProbeTool, _ []string, _ io.Reader, stdout, stderr io.Writer) error {
					calls++
					v := tc.probe
					if tool == HardwareProbeFFmpeg {
						v = tc.encode
					}
					_, _ = io.WriteString(stdout, v.output)
					_, _ = io.WriteString(stderr, v.log)
					return v.err
				})
			if calls != tc.calls || result.State != tc.state || result.Reason != tc.reason {
				t.Fatalf("after %d calls got %+v; want %d calls, %s/%s", calls, result, tc.calls, tc.state, tc.reason)
			}
			data, err := json.Marshal(result)
			if err != nil || bytes.Contains(data, []byte("private-path-or-token")) {
				t.Fatalf("unsafe diagnostic result: %s, %v", data, err)
			}
		})
	}
}

func TestHardwareProbeCancellation(t *testing.T) {
	t.Run("already cancelled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		result := probeHardwareEncoder(ctx, EncoderNVENC, "windows", time.Second,
			func(context.Context, HardwareProbeTool, []string, io.Reader, io.Writer, io.Writer) error {
				t.Fatal("ran after cancellation")
				return nil
			})
		if result.State != HardwareProbeUnknown || result.Reason != "cancelled" {
			t.Fatalf("unexpected result: %+v", result)
		}
	})
	for _, tc := range []struct {
		name       string
		cancelTool HardwareProbeTool
		calls      int
	}{
		{"cancel encode", HardwareProbeFFmpeg, 1},
		{"cancel verification", HardwareProbeFFprobe, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			calls := 0
			result := probeHardwareEncoder(ctx, EncoderNVENC, "windows", time.Second,
				func(_ context.Context, tool HardwareProbeTool, _ []string, _ io.Reader, stdout, _ io.Writer) error {
					calls++
					if tool == tc.cancelTool {
						cancel()
					}
					if tool == HardwareProbeFFmpeg {
						_, _ = io.WriteString(stdout, hardwareProbeMockSample)
					} else {
						_, _ = io.WriteString(stdout, hardwareProbeMockJSON)
					}
					return nil // even a successful runner return cannot erase cancellation
				})
			if calls != tc.calls || result.State != HardwareProbeUnknown || result.Reason != "cancelled" {
				t.Fatalf("after %d calls got %+v", calls, result)
			}
		})
	}
	t.Run("deadline during verification", func(t *testing.T) {
		result := probeHardwareEncoder(context.Background(), EncoderNVENC, "windows", 30*time.Millisecond,
			func(ctx context.Context, tool HardwareProbeTool, _ []string, _ io.Reader, stdout, _ io.Writer) error {
				if tool == HardwareProbeFFmpeg {
					_, _ = io.WriteString(stdout, hardwareProbeMockSample)
					return nil
				}
				<-ctx.Done()
				_, _ = io.WriteString(stdout, hardwareProbeMockJSON)
				return nil
			})
		if result.State != HardwareProbeUnknown || result.Reason != "timeout" {
			t.Fatalf("unexpected result: %+v", result)
		}
	})
	t.Run("deadline while waiting for service slot", func(t *testing.T) {
		// Occupy the only slot. The fake path must never be launched.
		s := &Service{ffmpeg: "never-launch", ffprobe: "never-launch", slots: make(chan struct{}, 1)}
		s.slots <- struct{}{}
		result := probeHardwareEncoder(context.Background(), EncoderNVENC, "windows", 30*time.Millisecond, s.runHardwareProbe)
		if result.State != HardwareProbeUnknown || result.Reason != "timeout" || len(s.slots) != 1 {
			t.Fatalf("unexpected result or slot accounting: %+v, %d", result, len(s.slots))
		}
	})
}
