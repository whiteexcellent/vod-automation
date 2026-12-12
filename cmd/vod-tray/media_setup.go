package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

type mediaSetup struct {
	ffmpeg, ffprobe string
	source          string
	bundled, path   string
}

func (m mediaSetup) ready() bool { return m.ffmpeg != "" && m.ffprobe != "" && m.source != "" }

func (m mediaSetup) args() []string {
	if !m.ready() {
		return []string{"--disable-media"}
	}
	return []string{"--ffmpeg", m.ffmpeg, "--ffprobe", m.ffprobe}
}

func (m mediaSetup) summary() string {
	if m.ready() {
		return "Media tools: version checks passed (" + m.source + "). Codec/filter support is reported separately by Core."
	}
	return "Media tools: unavailable. Tray startup with these tools uses setup-only mode; existing local jobs are retained without execution."
}

func (m mediaSetup) diagnostics() string {
	status := m.summary() + "\nBundled pair: " + m.bundled + "\nPATH pair: " + m.path
	if m.ready() {
		return status + "\nFFmpeg: " + m.ffmpeg + "\nFFprobe: " + m.ffprobe + "\n\nExit the tray and reopen it after changing the tools."
	}
	return status + "\n\nObtain trusted FFmpeg and FFprobe for Windows from the FFmpeg project download page (ffmpeg.org/download.html). Place both EXEs in the ffmpeg folder beside vod-core.exe, or add their bin folder to Windows PATH. Check ffmpeg -version and ffprobe -version. Exit the tray and reopen it after setup."
}

// Query only an existing local directory. A fresh data path need not be
// created to check its volume; reject a file or an indirect/network path.
func dataDiskReadiness(path string, query func(string) (uint64, error)) (uint64, error) {
	if !localMediaPath(path) {
		return 0, errors.New("not an absolute local data path")
	}
	resolved, err := validatePath(path)
	if err != nil {
		return 0, err
	}
	for dir := resolved; ; dir = filepath.Dir(dir) {
		st, err := os.Stat(dir)
		if err == nil {
			if !st.IsDir() {
				return 0, errors.New("data path or ancestor is not a directory")
			}
			return query(dir)
		}
		if !errors.Is(err, os.ErrNotExist) || filepath.Dir(dir) == dir {
			return 0, errors.New("could not inspect data volume")
		}
	}
}

func diskBytesText(n uint64) string {
	return fmt.Sprintf("%.2f GiB (%d bytes)", float64(n)/(1<<30), n)
}

type mediaVersionCheck func(context.Context, string, string) error

func inspectLocalMedia(core string) mediaSetup {
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	return inspectMedia(ctx, core, os.Getenv("PATH"), checkMediaVersion)
}

// Use one complete pair. Never mix a partial bundled installation with PATH,
// or pass an unverified executable name for Core to resolve again.
func inspectMedia(ctx context.Context, core, path string, check mediaVersionCheck) mediaSetup {
	base := filepath.Join(filepath.Dir(core), "ffmpeg")
	a, aIssue := localMediaExecutable(filepath.Join(base, "ffmpeg.exe"))
	b, bIssue := localMediaExecutable(filepath.Join(base, "ffprobe.exe"))
	m := mediaSetup{path: "not needed"}
	m.bundled = verifyMediaPair(ctx, a, b, aIssue, bIssue, check)
	if m.bundled == "version checks passed" {
		m.ffmpeg, m.ffprobe, m.source = a, b, "bundled"
		return m
	}
	a, aIssue = findMediaOnPath(path, "ffmpeg.exe")
	b, bIssue = findMediaOnPath(path, "ffprobe.exe")
	m.path = verifyMediaPair(ctx, a, b, aIssue, bIssue, check)
	if m.path == "version checks passed" {
		m.ffmpeg, m.ffprobe, m.source = a, b, "PATH"
	}
	return m
}

func localMediaExecutable(path string) (string, string) {
	if !localMediaPath(path) {
		return "", "not an absolute local path"
	}
	st, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", "missing"
	}
	if err != nil || !st.Mode().IsRegular() || st.Size() == 0 {
		return "", "not a nonempty regular EXE"
	}
	// Reject indirect application paths, including junctions and links.
	resolved, err := validatePath(path)
	if err != nil || !localMediaPath(resolved) {
		return "", "indirect or invalid path"
	}
	return resolved, ""
}

func findMediaOnPath(rawPath, name string) (string, string) {
	for _, dir := range filepath.SplitList(rawPath) {
		if !localMediaPath(dir) {
			continue // no current-directory, relative, UNC or remote-drive lookup
		}
		path, issue := localMediaExecutable(filepath.Join(dir, name))
		if issue != "missing" {
			return path, issue
		}
	}
	return "", "missing from absolute local PATH entries"
}

func verifyMediaPair(ctx context.Context, a, b, aIssue, bIssue string, check mediaVersionCheck) string {
	if aIssue != "" || bIssue != "" {
		if aIssue == "" {
			aIssue = "present, not checked (pair incomplete)"
		}
		if bIssue == "" {
			bIssue = "present, not checked (pair incomplete)"
		}
		return "ffmpeg: " + aIssue + "; ffprobe: " + bIssue
	}
	if err := check(ctx, a, "ffmpeg"); err != nil {
		return "ffmpeg: " + err.Error() + "; ffprobe: not checked"
	}
	if err := check(ctx, b, "ffprobe"); err != nil {
		return "ffmpeg: version check passed; ffprobe: " + err.Error()
	}
	return "version checks passed"
}

type mediaVersionOutput struct {
	data      []byte
	truncated bool
}

func (b *mediaVersionOutput) Write(p []byte) (int, error) {
	n := len(p)
	if remaining := 16*1024 - len(b.data); n > remaining {
		b.truncated = true
		p = p[:remaining]
	}
	b.data = append(b.data, p...)
	return n, nil
}

func checkMediaVersion(parent context.Context, path, tool string) error {
	ctx, cancel := context.WithTimeout(parent, 3*time.Second)
	defer cancel()
	var output mediaVersionOutput
	cmd := exec.CommandContext(ctx, path, "-version")
	cmd.Dir = filepath.Dir(path)
	cmd.Stdout, cmd.Stderr = &output, &output
	cmd.WaitDelay = 500 * time.Millisecond
	configureMediaVersionProcess(cmd)
	err := cmd.Run()
	if ctx.Err() != nil {
		return errors.New("version check timed out")
	}
	if err != nil {
		return errors.New("could not execute -version successfully")
	}
	first, _, _ := strings.Cut(strings.TrimSpace(string(output.data)), "\n")
	prefix := tool + " version "
	if output.truncated || !strings.HasPrefix(first, prefix) || strings.TrimSpace(strings.TrimPrefix(first, prefix)) == "" {
		return fmt.Errorf("unexpected %s version output", tool)
	}
	return nil
}
