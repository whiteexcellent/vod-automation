package media

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func hardwareExportFixture(t *testing.T) (ExportRequest, outputOptions, []string, Report) {
	t.Helper()
	dir := t.TempDir()
	output := filepath.Join(dir, "output.mp4")
	info := MediaInfo{Path: filepath.Join(dir, "source.mp4"), DurationSeconds: 2, Streams: []Stream{{Type: "video", Index: 0, Width: 320, Height: 192, PixelFormat: "yuv420p", FrameRate: "60/1"}, {Type: "audio", Index: 1, Channels: 2, ChannelLayout: "stereo", SampleRate: 48000}}}
	req := ExportRequest{Mode: ModeEncode, Segments: []Segment{{Input: info.Path}}, Output: output, HardwareEncoder: EncoderNVENC}
	report := Report{Inputs: []MediaInfo{info}, ExpectedDurationSeconds: 2}
	args, err := encodeArgs(req.Segments, report.Inputs, output, &report, 2, false)
	if err != nil {
		t.Fatal(err)
	}
	return req, outputOptions{path: output, limit: 1024, dir: dir, expected: 2}, args, report
}

func TestHardwareExportFixedArguments(t *testing.T) {
	_, opts, cpu, _ := hardwareExportFixture(t)
	original := slices.Clone(cpu)
	for _, candidate := range []HardwareEncoder{EncoderNVENC, EncoderQSV, EncoderAMF, EncoderVAAPI} {
		t.Run(string(candidate), func(t *testing.T) {
			args, params, err := hardwareExportArgs(cpu, candidate)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Contains(args, string(candidate)) || slices.Contains(args, "libx264") || slices.Contains(args, "-crf") || !slices.Contains(params, string(candidate)) || args[len(args)-1] != opts.path {
				t.Fatalf("wrong encoder options: %q, %q", args, params)
			}
			for _, pair := range [][2]string{{"-fps_mode:v", "passthrough"}, {"-enc_time_base:v", "filter"}, {"-c:a", "aac"}, {"-b:a", "192k"}, {"-threads:v", "2"}} {
				i := slices.Index(args, pair[0])
				if i < 0 || args[i+1] != pair[1] {
					t.Fatalf("lost %q in %q", pair, args)
				}
			}
			for _, flag := range []string{"-r", "-s", "-b:v", "-vf"} {
				if slices.Contains(args, flag) {
					t.Fatalf("unexpected conversion option %s", flag)
				}
			}
			if candidate == EncoderVAAPI {
				i := slices.Index(args, "-filter_complex")
				if i < 0 || !strings.Contains(args[i+1], "[v0]format=nv12,hwupload[vhardware]") || !slices.Contains(args, "[vhardware]") {
					t.Fatalf("VAAPI final upload mapping: %q", args)
				}
			}
			if !reflect.DeepEqual(cpu, original) {
				t.Fatal("hardware mutated the CPU fallback arguments")
			}
		})
	}
	if _, _, err := hardwareExportArgs(cpu, "libx264;bad"); err == nil {
		t.Fatal("accepted arbitrary encoder")
	}
}

func TestHardwareExportFreshProbeAndFallback(t *testing.T) {
	for _, tc := range []struct {
		name, probeReason, action, fallback, used string
		state                                     HardwareProbeState
		calls                                     int
		fail                                      bool
	}{
		{"verified", "decoded_sample_matches", "success", "", "h264_nvenc", HardwareProbeSampleVerified, 1, false},
		{"clean retry", "decoded_sample_matches", "exit", "hardware_encode_failed", "libx264", HardwareProbeSampleVerified, 2, false},
		{"probe unavailable", "encode_failed", "success", "probe_encode_failed", "libx264", HardwareProbeUnavailable, 1, false},
		{"platform", "platform_not_probed", "success", "probe_platform_not_probed", "libx264", HardwareProbeUnknown, 1, false},
		{"probe timeout", "timeout", "success", "", "", HardwareProbeUnknown, 0, true},
		{"probe unknown runner", "encode_runner_failed", "success", "", "", HardwareProbeUnknown, 0, true},
		{"probe capture limit", "encode_output_limit", "success", "", "", HardwareProbeUnknown, 0, true},
		{"probe invalid verification", "invalid_probe_response", "success", "", "", HardwareProbeUnknown, 0, true},
		{"cancelled", "decoded_sample_matches", "cancel", "", "", HardwareProbeSampleVerified, 1, true},
		{"byte limit", "decoded_sample_matches", "limit", "", "", HardwareProbeSampleVerified, 1, true},
		{"partial exceeds limit", "decoded_sample_matches", "partial limit", "", "", HardwareProbeSampleVerified, 1, true},
		{"uncertain runner", "decoded_sample_matches", "uncertain", "", "", HardwareProbeSampleVerified, 1, true},
		{"uncertain cleanup", "decoded_sample_matches", "directory", "", "", HardwareProbeSampleVerified, 1, true},
		{"retry fails", "decoded_sample_matches", "retry fails", "hardware_encode_failed", "", HardwareProbeSampleVerified, 2, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, opts, cpu, report := hardwareExportFixture(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			cleanExit := errors.New("mock observed reaped exit")
			uncertain := errors.New("mock containment failure")
			probes, calls := 0, 0
			probe := func(_ context.Context, candidate HardwareEncoder) HardwareProbeResult {
				probes++
				return HardwareProbeResult{Encoder: candidate, State: tc.state, Reason: tc.probeReason}
			}
			run := func(_ context.Context, got outputOptions, args ...string) error {
				calls++
				if probes != 1 || got.path != opts.path || got.limit != opts.limit {
					t.Fatal("render did not use fresh probe and original budget")
				}
				if slices.Contains(args, "libx264") {
					if _, err := os.Lstat(got.path); !os.IsNotExist(err) {
						t.Fatalf("CPU started with residual partial: %v", err)
					}
					if !reflect.DeepEqual(args, cpu) {
						t.Fatal("fallback changed software quality or timeline")
					}
					if tc.action == "retry fails" {
						return cleanExit
					}
					return os.WriteFile(got.path, []byte("cpu result"), 0600)
				}
				if !slices.Contains(args, string(req.HardwareEncoder)) {
					t.Fatal("hardware candidate not actually selected")
				}
				switch tc.action {
				case "cancel":
					cancel()
					return cleanExit
				case "limit":
					return ErrOutputLimit
				case "partial limit":
					if err := os.WriteFile(got.path, make([]byte, opts.limit), 0600); err != nil {
						t.Fatal(err)
					}
					return cleanExit
				case "directory":
					if err := os.Mkdir(got.path, 0700); err != nil {
						t.Fatal(err)
					}
					return cleanExit
				case "uncertain":
					return uncertain
				case "exit", "retry fails":
					if err := os.WriteFile(got.path, []byte("hardware partial"), 0600); err != nil {
						t.Fatal(err)
					}
					return cleanExit
				default:
					return os.WriteFile(got.path, []byte("gpu result"), 0600)
				}
			}
			err := runExportEncode(ctx, req, opts, cpu, &report, probe, run, func(e error) bool { return e == cleanExit })
			if (err != nil) != tc.fail || probes != 1 || calls != tc.calls || report.FallbackReason != tc.fallback || report.UsedEncoder != tc.used || report.RequestedEncoder != string(req.HardwareEncoder) || report.HardwareProbe == nil {
				t.Fatalf("result=%+v err=%v calls=%d probes=%d", report, err, calls, probes)
			}
			if tc.action == "partial limit" && !errors.Is(err, ErrOutputLimit) {
				t.Fatalf("partial limit not propagated: %v", err)
			}
		})
	}
}

func TestHardwareExportSoftwareDefaultAndUnsupportedSource(t *testing.T) {
	for _, candidate := range []HardwareEncoder{"", EncoderNVENC} {
		req, opts, cpu, report := hardwareExportFixture(t)
		req.HardwareEncoder = candidate
		report.Inputs[0].Streams[0].PixelFormat = "yuv420p10le"
		calls := 0
		err := runExportEncode(context.Background(), req, opts, cpu, &report, func(context.Context, HardwareEncoder) HardwareProbeResult {
			t.Fatal("software or incompatible source must not start a probe")
			return HardwareProbeResult{}
		}, func(_ context.Context, _ outputOptions, args ...string) error {
			calls++
			if !reflect.DeepEqual(cpu, args) {
				t.Fatal("software path changed")
			}
			return nil
		}, hardwareExitRetryable)
		if err != nil || calls != 1 || report.UsedEncoder != "libx264" || (report.FallbackReason != "") != (candidate != "") {
			t.Fatalf("software result: %+v %v", report, err)
		}
	}
}

func TestHardwareExportExitHelper(t *testing.T) {
	if os.Getenv("VOD_HARDWARE_EXPORT_EXIT_TEST") == "1" {
		os.Exit(7)
	}
}

func TestHardwareExportOnlyOrdinaryChildExitRetries(t *testing.T) {
	// A tiny Go test subprocess, no FFmpeg or actual hardware.
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, "-test.run=^TestHardwareExportExitHelper$")
	cmd.Env = append(os.Environ(), "VOD_HARDWARE_EXPORT_EXIT_TEST=1")
	childErr := cmd.Run()
	if !hardwareExitRetryable(wrapHardwareTestExit(childErr)) {
		t.Fatalf("ordinary child exit rejected: %v", childErr)
	}
	for _, err := range []error{nil, context.Canceled, context.DeadlineExceeded, ErrOutputLimit, childErr, wrapHardwareTestExit(errors.Join(childErr, errors.New("containment uncertain"))), wrapHardwareTestExit(errors.New("start failed"))} {
		if hardwareExitRetryable(err) {
			t.Fatalf("unsafe retry: %v", err)
		}
	}
}

type wrappedHardwareTestExit struct{ err error }

func (e wrappedHardwareTestExit) Error() string { return "media command failed: " + e.err.Error() }
func (e wrappedHardwareTestExit) Unwrap() error { return e.err }
func wrapHardwareTestExit(e error) error {
	if e == nil {
		return nil
	}
	return wrappedHardwareTestExit{e}
}

func TestHardwareExportOutputDigest(t *testing.T) {
	path := filepath.Join(t.TempDir(), "output.mp4")
	data := []byte("mock final output")
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	got, err := hashExportFile(context.Background(), path, int64(len(data)))
	if err != nil || got != hex.EncodeToString(sum[:]) {
		t.Fatalf("digest %q %v", got, err)
	}
	if _, err = hashExportFile(context.Background(), path, int64(len(data)-1)); err == nil {
		t.Fatal("wrong size accepted")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err = hashExportFile(ctx, path, int64(len(data))); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled digest: %v", err)
	}
}
