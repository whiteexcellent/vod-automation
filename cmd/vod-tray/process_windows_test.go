//go:build windows

package main

import (
	"golang.org/x/sys/windows"
	"path/filepath"
	"strings"
	"testing"
)

func TestStartupCommandRoundTripDoesNotTouchRegistry(t *testing.T) {
	t.Setenv("LOCALAPPDATA", `C:\Users\Test User\AppData\Local`)
	data, err := defaultDataDir()
	if err != nil {
		t.Fatal(err)
	}
	exe := `C:\Users\Test User\AppData\Local\Programs\VOD Automation Studio\vod-tray.exe`
	cfg := configuration{exe: exe, data: data, web: filepath.Join(filepath.Dir(exe), "web", "dist"), mode: "pc"}
	command := autoStartCommand(cfg)
	args, err := windows.DecomposeCommandLine(command)
	if err != nil || len(args) != 2 || args[0] != exe || args[1] != "--background" || !strings.HasPrefix(command, "\"") {
		t.Fatalf("default args: %q, %v", args, err)
	}
	cfg.data = `D:\VOD data\project`
	cfg.mode = "hybrid"
	args, err = windows.DecomposeCommandLine(autoStartCommand(cfg))
	if err != nil || argValue(args, "--data-dir") != cfg.data || argValue(args, "--mode") != "hybrid" {
		t.Fatalf("custom args: %q, %v", args, err)
	}
	if !ownsAutoStart(command, exe) || ownsAutoStart(command, `C:\Other\vod-tray.exe`) || ownsAutoStart("\""+exe+"\" --quit", exe) {
		t.Fatal("wrong ownership check")
	}
}

func TestWebViewRuntimeVersionValidation(t *testing.T) {
	for _, v := range []string{"", "0.0.0.0", "1.2.3", "1.2.3.bad", "-1.2.3.4"} {
		if validWebViewVersion(v) {
			t.Errorf("accepted %q", v)
		}
	}
	if !validWebViewVersion("143.0.1234.1") {
		t.Fatal("valid runtime version rejected")
	}
}
