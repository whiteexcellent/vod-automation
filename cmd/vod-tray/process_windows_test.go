//go:build windows

package main

import (
	"golang.org/x/sys/windows"
	"os"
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
	cfg.backupBinding = `D:\VOD private\binding`
	cfg.backupInstallation = "fixture-installation"
	args, err = windows.DecomposeCommandLine(autoStartCommand(cfg))
	if err != nil || argValue(args, "--backup-binding-dir") != cfg.backupBinding || argValue(args, "--backup-installation-id") != cfg.backupInstallation {
		t.Fatalf("explicit backup status args lost: %q, %v", args, err)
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

func TestExitRequestHasPriorityOverFullMenuQueue(t *testing.T) {
	tray := &tray{actions: make(chan int, 1), exitRequests: make(chan struct{}, 1)}
	tray.enqueue(idStart)
	tray.enqueue(idExit)
	tray.enqueue(idExit)
	if got := tray.nextAction(); got != idExit {
		t.Fatalf("shutdown lost behind queued action: %d", got)
	}
	if got := tray.nextAction(); got != idStart {
		t.Fatalf("duplicate shutdown was not coalesced: %d", got)
	}
}

func TestSetupWriteProbeRejectsRunningImage(t *testing.T) {
	probe := func(path string) error {
		p, err := windows.UTF16PtrFromString(path)
		if err != nil {
			return err
		}
		h, err := windows.CreateFile(p, windows.GENERIC_WRITE, 0, nil, windows.OPEN_EXISTING,
			windows.FILE_ATTRIBUTE_NORMAL|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
		if err != nil {
			return err
		}
		return windows.CloseHandle(h)
	}
	// The test image itself is running: no real tray/Core is launched.
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if err := probe(self); err == nil {
		t.Fatal("setup's writable/no-share preflight accepted a mapped executable")
	}
	fixture := filepath.Join(t.TempDir(), "idle.exe")
	if err := os.WriteFile(fixture, []byte("unchanged"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := probe(fixture); err != nil {
		t.Fatalf("idle fixture rejected: %v", err)
	}
	if data, err := os.ReadFile(fixture); err != nil || string(data) != "unchanged" {
		t.Fatalf("probe mutated fixture: %q, %v", data, err)
	}
}
