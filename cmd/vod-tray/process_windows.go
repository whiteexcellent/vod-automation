//go:build windows

package main

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

const (
	runKey   = "Software\\Microsoft\\Windows\\CurrentVersion\\Run"
	runValue = "VODAutomationStudio"
)

type boundedLog struct {
	mu        sync.Mutex
	f         *os.File
	remaining int64
}

func (b *boundedLog) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := int64(len(p))
	if n > b.remaining {
		n = b.remaining
	}
	if n > 0 {
		written, err := b.f.Write(p[:int(n)])
		b.remaining -= int64(written)
		if err != nil {
			return len(p), nil
		} // a full log must not stop the Core
	}
	return len(p), nil
}

func launchWindows(exe string, args []string, workDir, logPath string) (*managedChild, error) {
	if _, err := validatePath(exe); err != nil {
		return nil, err
	}
	if _, err := validatePath(logPath); err != nil {
		return nil, err
	}
	log, err := os.OpenFile(logPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
	if err != nil {
		return nil, errors.New("could not open application process log")
	}
	b := &boundedLog{f: log, remaining: 2 << 20}
	cmd := exec.Command(exe, args...)
	cmd.Dir = workDir
	if strings.EqualFold(filepath.Base(exe), "vod-core.exe") {
		cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000} // CREATE_NO_WINDOW
	}
	cmd.Stdout = b
	cmd.Stderr = b
	cmd.WaitDelay = 2 * time.Second
	stdin, err := cmd.StdinPipe()
	if err != nil {
		log.Close()
		return nil, err
	}
	if err = cmd.Start(); err != nil {
		stdin.Close()
		log.Close()
		return nil, err
	}
	p := &managedChild{input: stdin, done: make(chan struct{}), pid: uint32(cmd.Process.Pid)}
	go func() { p.err = cmd.Wait(); log.Close(); close(p.done) }()
	return p, nil
}

var (
	user32              = windows.NewLazySystemDLL("user32.dll")
	shell32             = windows.NewLazySystemDLL("shell32.dll")
	kernel32            = windows.NewLazySystemDLL("kernel32.dll")
	enumWindows         = user32.NewProc("EnumWindows")
	windowPID           = user32.NewProc("GetWindowThreadProcessId")
	isWindowVisible     = user32.NewProc("IsWindowVisible")
	showWindow          = user32.NewProc("ShowWindow")
	setForegroundWindow = user32.NewProc("SetForegroundWindow")
	shellExecute        = shell32.NewProc("ShellExecuteW")
)
var focusCallback = syscall.NewCallback(func(hwnd, target uintptr) uintptr {
	var pid uint32
	windowPID.Call(hwnd, uintptr(unsafe.Pointer(&pid)))
	if pid != uint32(target) {
		return 1
	}
	visible, _, _ := isWindowVisible.Call(hwnd)
	if visible == 0 {
		return 1
	}
	showWindow.Call(hwnd, 9) // SW_RESTORE
	setForegroundWindow.Call(hwnd)
	return 0
})

func focusStudioWindow(p *managedChild) bool {
	if !p.alive() {
		return false
	}
	r, _, _ := enumWindows.Call(focusCallback, uintptr(p.pid))
	return r == 0
}

func openBrowser(raw string) error {
	// Never pass arbitrary URLs or paths to ShellExecute.
	if raw != coreURL+"/" {
		return errors.New("unexpected Studio URL")
	}
	op, _ := windows.UTF16PtrFromString("open")
	u, _ := windows.UTF16PtrFromString(raw)
	result, _, _ := shellExecute.Call(0, uintptr(unsafe.Pointer(op)), uintptr(unsafe.Pointer(u)), 0, 0, 1)
	if result <= 32 {
		return errors.New("could not open the default browser")
	}
	return nil
}

func autoStartCommand(cfg configuration) string {
	args := []string{cfg.exe, "--background"}
	defaultData, err := defaultDataDir()
	if err != nil || !strings.EqualFold(filepath.Clean(defaultData), filepath.Clean(cfg.data)) {
		args = append(args, "--data-dir", cfg.data)
	}
	if !strings.EqualFold(filepath.Join(filepath.Dir(cfg.exe), "web", "dist"), filepath.Clean(cfg.web)) {
		args = append(args, "--web-dir", cfg.web)
	}
	if cfg.mode != "pc" {
		args = append(args, "--mode", cfg.mode)
	}
	if cfg.backupBinding != "" && cfg.backupInstallation != "" {
		args = append(args, "--backup-binding-dir", cfg.backupBinding, "--backup-installation-id", cfg.backupInstallation)
	}
	for i := range args {
		args[i] = windows.EscapeArg(args[i])
	}
	// Quote the executable unconditionally, including paths without spaces.
	if !strings.HasPrefix(args[0], "\"") {
		args[0] = "\"" + args[0] + "\""
	}
	return strings.Join(args, " ")
}
func ownsAutoStart(value, exe string) bool {
	args, err := windows.DecomposeCommandLine(value)
	return err == nil && len(args) > 1 && strings.EqualFold(filepath.Clean(args[0]), filepath.Clean(exe)) && args[1] == "--background"
}
func autoStartEnabled(cfg configuration) (bool, error) {
	key, err := registry.OpenKey(registry.CURRENT_USER, runKey, registry.QUERY_VALUE)
	if errors.Is(err, registry.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer key.Close()
	value, _, err := key.GetStringValue(runValue)
	if errors.Is(err, registry.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !ownsAutoStart(value, cfg.exe) {
		return false, errors.New("a different installation owns the startup registration")
	}
	return true, nil
}
func setAutoStart(cfg configuration, enable bool) error {
	// Invoked only by an explicit user menu action, never at startup.
	if enable {
		command := autoStartCommand(cfg)
		units, err := windows.UTF16FromString(command)
		if err != nil || len(units) > 260 {
			return errors.New("startup command is too long; use the default application paths")
		}
		key, _, err := registry.CreateKey(registry.CURRENT_USER, runKey, registry.SET_VALUE|registry.QUERY_VALUE)
		if err != nil {
			return err
		}
		defer key.Close()
		value, _, err := key.GetStringValue(runValue)
		if err == nil && !ownsAutoStart(value, cfg.exe) {
			return errors.New("a different installation owns the startup registration")
		}
		if err != nil && !errors.Is(err, registry.ErrNotExist) {
			return err
		}
		return key.SetStringValue(runValue, command)
	}
	key, err := registry.OpenKey(registry.CURRENT_USER, runKey, registry.SET_VALUE|registry.QUERY_VALUE)
	if errors.Is(err, registry.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer key.Close()
	value, _, err := key.GetStringValue(runValue)
	if errors.Is(err, registry.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	// Do not remove a different installation's startup registration.
	if !ownsAutoStart(value, cfg.exe) {
		return nil // unrelated registration remains untouched
	}
	err = key.DeleteValue(runValue)
	if errors.Is(err, registry.ErrNotExist) {
		return nil
	}
	return err
}
func defaultDataDir() (string, error) {
	base := os.Getenv("LOCALAPPDATA")
	if base == "" {
		var err error
		base, err = os.UserConfigDir()
		if err != nil {
			return "", err
		}
	}
	return filepath.Join(base, "VODAutomationStudio", "data"), nil
}

func validWebViewVersion(version string) bool {
	parts := strings.Split(version, ".")
	if len(parts) != 4 {
		return false
	}
	var positive bool
	for _, part := range parts {
		n, err := strconv.ParseUint(part, 10, 32)
		if err != nil {
			return false
		}
		positive = positive || n > 0
	}
	return positive
}

// Read-only detection as documented by Microsoft. Never install/download
// WebView2 automatically; absent runtime uses the ordinary browser.
func webviewRuntimeAvailable() bool {
	const key = `Software\Microsoft\EdgeUpdate\Clients\{F3017226-FE2A-4295-8BDF-00C3A9A7E4C5}`
	for _, root := range []struct {
		hive   registry.Key
		access uint32
	}{{registry.LOCAL_MACHINE, registry.QUERY_VALUE | registry.WOW64_32KEY}, {registry.CURRENT_USER, registry.QUERY_VALUE}} {
		k, err := registry.OpenKey(root.hive, key, root.access)
		if err != nil {
			continue
		}
		v, _, err := k.GetStringValue("pv")
		k.Close()
		if err == nil && validWebViewVersion(v) {
			return true
		}
	}
	return false
}

var _ io.Writer = (*boundedLog)(nil)

func localMediaPath(path string) bool {
	volume := filepath.VolumeName(path)
	if !filepath.IsAbs(path) || len(volume) != 2 || volume[1] != ':' {
		return false
	}
	root, err := windows.UTF16PtrFromString(volume + `\`)
	if err != nil {
		return false
	}
	switch windows.GetDriveType(root) {
	case windows.DRIVE_FIXED, windows.DRIVE_REMOVABLE, windows.DRIVE_RAMDISK:
		return true
	default:
		return false
	}
}

func configureMediaVersionProcess(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000}
}
