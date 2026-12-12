package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func mediaFixture(t *testing.T, dir, name string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, name+".exe")
	if err := os.WriteFile(p, []byte("synthetic fixture"), 0700); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestMediaSetupNeverMixesPairsOrUsesRelativePath(t *testing.T) {
	root := t.TempDir()
	core := filepath.Join(root, "vod-core.exe")
	bundle := filepath.Join(root, "ffmpeg")
	bin := filepath.Join(root, "path bin")
	mediaFixture(t, bundle, "ffmpeg")
	probe := mediaFixture(t, bin, "ffprobe")
	var calls []string
	check := func(_ context.Context, p, name string) error {
		calls = append(calls, p)
		return nil
	}
	path := "." + string(os.PathListSeparator) + bin
	m := inspectMedia(context.Background(), core, path, check)
	if m.ready() || len(calls) != 0 || !reflect.DeepEqual(m.args(), []string{"--disable-media"}) {
		t.Fatalf("incomplete pair treated as ready: %+v, calls=%v", m, calls)
	}
	if !strings.Contains(m.bundled, "pair incomplete") || !strings.Contains(m.path, "missing") {
		t.Fatalf("missing diagnostic: %+v", m)
	}
	ffmpeg := mediaFixture(t, bin, "ffmpeg")
	m = inspectMedia(context.Background(), core, path, check)
	if !m.ready() || m.source != "PATH" || !reflect.DeepEqual(calls, []string{ffmpeg, probe}) || !reflect.DeepEqual(m.args(), []string{"--ffmpeg", ffmpeg, "--ffprobe", probe}) {
		t.Fatalf("incorrect PATH selection: %+v, calls=%v", m, calls)
	}
}

func TestMediaSetupFallsBackFromInvalidBundleAndPrefersValidBundle(t *testing.T) {
	root := t.TempDir()
	core := filepath.Join(root, "vod-core.exe")
	bundle := filepath.Join(root, "ffmpeg")
	bin := filepath.Join(root, "bin")
	bundledFFmpeg := mediaFixture(t, bundle, "ffmpeg")
	bundledProbe := mediaFixture(t, bundle, "ffprobe")
	pathFFmpeg := mediaFixture(t, bin, "ffmpeg")
	pathProbe := mediaFixture(t, bin, "ffprobe")
	var calls []string
	invalidBundle := true
	check := func(_ context.Context, p, name string) error {
		calls = append(calls, p)
		if invalidBundle && p == bundledProbe {
			return errors.New("unexpected ffprobe version output")
		}
		return nil
	}
	m := inspectMedia(context.Background(), core, bin, check)
	if !m.ready() || m.source != "PATH" || !reflect.DeepEqual(calls, []string{bundledFFmpeg, bundledProbe, pathFFmpeg, pathProbe}) || !strings.Contains(m.bundled, "unexpected ffprobe version output") {
		t.Fatalf("fallback not explained: %+v, calls=%v", m, calls)
	}
	invalidBundle = false
	calls = nil
	m = inspectMedia(context.Background(), core, bin, check)
	if !m.ready() || m.source != "bundled" || !reflect.DeepEqual(calls, []string{bundledFFmpeg, bundledProbe}) || m.path != "not needed" {
		t.Fatalf("unexpected bundled selection: %+v, calls=%v", m, calls)
	}
}

func TestSetupNoticeOnlyOnceAndBrowserFallbackActionable(t *testing.T) {
	c := newController(testConfig(t), nil, func(raw string) error { return nil })
	c.media = mediaSetup{bundled: "missing", path: "missing"}
	if err := c.browserFallback("Microsoft WebView2 Evergreen Runtime was not detected."); err != nil {
		t.Fatal(err)
	}
	message := c.takeSetupNotice()
	if !strings.Contains(message, "ffprobe -version") || !strings.Contains(message, "system browser") || !strings.Contains(message, "WebView2") || c.takeSetupNotice() != "" {
		t.Fatalf("wrong setup notice: %q", message)
	}
	if err := c.browserFallback("Microsoft WebView2 Evergreen Runtime was not detected."); err != nil || c.takeSetupNotice() != "" {
		t.Fatal("repeated fallback notification")
	}
}

// A copy of this test executable acts as a deterministic local process. No
// installed FFmpeg, registry, network, or media files are needed for the tests.
func TestMain(m *testing.M) {
	if mode := os.Getenv("VOD_TRAY_MEDIA_TEST_HELPER"); mode != "" && len(os.Args) == 2 && os.Args[1] == "-version" && filepath.Base(os.Args[0]) == "ffmpeg.exe" {
		switch mode {
		case "ok":
			fmt.Println("ffmpeg version test-1")
		case "wrong":
			fmt.Println("ffprobe version test-1")
		case "empty":
			fmt.Println("ffmpeg version ")
		case "nonzero":
			fmt.Println("ffmpeg version test-1")
			os.Exit(3)
		case "large":
			fmt.Println("ffmpeg version test-1")
			fmt.Print(strings.Repeat("x", 20*1024))
		case "slow":
			time.Sleep(5 * time.Second)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func TestMediaVersionChecksRealChildAndBoundsOutput(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	input, err := os.Open(self)
	if err != nil {
		t.Fatal(err)
	}
	defer input.Close()
	path := filepath.Join(t.TempDir(), "ffmpeg.exe")
	output, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0700)
	if err != nil {
		t.Fatal(err)
	}
	_, err = io.Copy(output, input)
	closeErr := output.Close()
	if err != nil || closeErr != nil {
		t.Fatalf("copy test helper: %v / %v", err, closeErr)
	}
	for _, mode := range []string{"ok", "wrong", "empty", "nonzero", "large", "slow"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("VOD_TRAY_MEDIA_TEST_HELPER", mode)
			err := checkMediaVersion(context.Background(), path, "ffmpeg")
			if (err == nil) != (mode == "ok") {
				t.Fatalf("unexpected version check: %v", err)
			}
			if mode == "slow" && !strings.Contains(err.Error(), "timed out") {
				t.Fatalf("timeout not reported: %v", err)
			}
		})
	}
	broken := mediaFixture(t, t.TempDir(), "ffprobe")
	if err := checkMediaVersion(context.Background(), broken, "ffprobe"); err == nil {
		t.Fatal("invalid executable accepted")
	}
}

func TestInstalledMediaVersionChecksOptional(t *testing.T) {
	if os.Getenv("VOD_TRAY_TEST_INSTALLED_MEDIA") != "1" {
		t.Skip("requires opt-in and a trusted local FFmpeg/FFprobe PATH pair")
	}
	m := inspectLocalMedia(filepath.Join(t.TempDir(), "vod-core.exe"))
	if !m.ready() || m.source != "PATH" {
		t.Fatalf("local PATH media tools failed checks: bundled=%s PATH=%s", m.bundled, m.path)
	}
}

func TestDataDiskReadinessDoesNotCreateDataDirectory(t *testing.T) {
	root := t.TempDir()
	data := filepath.Join(root, "new data", "media")
	var queried string
	free, err := dataDiskReadiness(data, func(dir string) (uint64, error) {
		queried = dir
		return 12345, nil
	})
	if err != nil || free != 12345 || queried != root {
		t.Fatalf("disk check: %d, %q, %v", free, queried, err)
	}
	if _, err := os.Stat(data); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("diagnostics created data: %v", err)
	}
	file := filepath.Join(root, "file")
	if err := os.WriteFile(file, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, invalid := range []string{"relative", file, filepath.Join(file, "child")} {
		if _, err := dataDiskReadiness(invalid, func(string) (uint64, error) { t.Fatal("invalid path queried"); return 0, nil }); err == nil {
			t.Fatalf("accepted invalid path: %q", invalid)
		}
	}
}

func TestOfflineSetupStatusReportsUnknownWithoutLaunchingOrCreatingData(t *testing.T) {
	cfg := testConfig(t)
	c := newController(cfg, func(string, []string, string, string) (*managedChild, error) {
		t.Fatal("unexpected launch")
		return nil, nil
	}, nil)
	c.inspectMedia = func(string) mediaSetup { return mediaSetup{bundled: "missing", path: "missing"} }
	c.inspectOS = func() string { return "synthetic OS" }
	c.inspectDisk = func(path string) (uint64, error) {
		if path != cfg.data {
			t.Fatal("incorrect disk path")
		}
		return 0, errors.New("unavailable")
	}
	summary := c.setupStatus()
	for _, expected := range []string{"synthetic OS", "Data volume: unknown", "setup-only", "Network and provider connections: not tested"} {
		if !strings.Contains(summary, expected) {
			t.Fatalf("missing %q in %q", expected, summary)
		}
	}
	if _, err := os.Stat(cfg.data); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("created data dir: %v", err)
	}
	c.inspectDisk = func(string) (uint64, error) { return 0, nil }
	if summary = c.setupStatus(); !strings.Contains(summary, "0.00 GiB (0 bytes) available") {
		t.Fatalf("zero is not unknown: %q", summary)
	}
}
