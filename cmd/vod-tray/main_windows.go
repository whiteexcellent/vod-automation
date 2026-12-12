//go:build windows

package main

import (
	"errors"
	"flag"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	appName           = "VOD Automation Studio"
	windowClass       = "VODAutomationStudio.Tray.Window.v1"
	mutexName         = "Local\\VODAutomationStudio.Tray.v1"
	wmDestroy         = 0x0002
	wmClose           = 0x0010
	wmQueryEndSession = 0x0011
	wmEndSession      = 0x0016
	wmLButtonDblClk   = 0x0203
	wmRButtonUp       = 0x0205
	wmContextMenu     = 0x007B
	wmApp             = 0x8000
	wmTray            = wmApp + 1
	wmActivate        = wmApp + 2
	wmQuitTray        = wmApp + 3
	wmResult          = wmApp + 4
	idStudio          = 101
	idBrowser         = 102
	idStart           = 103
	idPause           = 104
	idResume          = 105
	idStatus          = 106
	idStop            = 107
	idAutostart       = 108
	idExit            = 109
	idEco             = 110
	idBalanced        = 111
	idPerformance     = 112
	idSetup           = 113
	idStartBackground = 114
	idAlertToggle     = 115
	idAlertPoll       = 116
)

var (
	getModuleHandle       = kernel32.NewProc("GetModuleHandleW")
	registerClass         = user32.NewProc("RegisterClassExW")
	createWindow          = user32.NewProc("CreateWindowExW")
	defWindowProc         = user32.NewProc("DefWindowProcW")
	destroyWindow         = user32.NewProc("DestroyWindow")
	postQuit              = user32.NewProc("PostQuitMessage")
	postMessage           = user32.NewProc("PostMessageW")
	findWindow            = user32.NewProc("FindWindowW")
	getMessage            = user32.NewProc("GetMessageW")
	translateMessage      = user32.NewProc("TranslateMessage")
	dispatchMessage       = user32.NewProc("DispatchMessageW")
	registerWindowMessage = user32.NewProc("RegisterWindowMessageW")
	loadIcon              = user32.NewProc("LoadIconW")
	createPopupMenu       = user32.NewProc("CreatePopupMenu")
	appendMenu            = user32.NewProc("AppendMenuW")
	destroyMenu           = user32.NewProc("DestroyMenu")
	getCursorPos          = user32.NewProc("GetCursorPos")
	trackPopupMenu        = user32.NewProc("TrackPopupMenu")
	messageBoxProc        = user32.NewProc("MessageBoxW")
	shellNotify           = shell32.NewProc("Shell_NotifyIconW")
)

type point struct{ X, Y int32 }
type msg struct {
	hwnd           uintptr
	message        uint32
	wParam, lParam uintptr
	time           uint32
	pt             point
	private        uint32
}
type wndClassEx struct {
	size, style                        uint32
	wndProc                            uintptr
	clsExtra, wndExtra                 int32
	instance, icon, cursor, background uintptr
	menuName, className                *uint16
	iconSmall                          uintptr
}
type notifyIconData struct {
	size                uint32
	hwnd                uintptr
	id, flags, callback uint32
	icon                uintptr
	tip                 [128]uint16
	state, stateMask    uint32
	info                [256]uint16
	version             uint32
	infoTitle           [64]uint16
	infoFlags           uint32
	guid                windows.GUID
	balloonIcon         uintptr
}
type result struct {
	text       string
	failure    bool
	exit       bool
	balloon    bool
	alertEpoch uint64
}
type tray struct {
	cfg            configuration
	hwnd, icon     uintptr
	taskbarCreated uint32
	actions        chan int
	exitRequests   chan struct{}
	results        chan result
	alertEpoch     atomic.Uint64 // odd = enabled; every toggle invalidates queued notices
}

var activeTray *tray
var wndCallback = syscall.NewCallback(windowProc)

func ptr(s string) *uint16 {
	p, _ := windows.UTF16PtrFromString(s)
	return p
}
func messageBox(hwnd uintptr, message string, failure bool) {
	flags := uintptr(0x40) // MB_ICONINFORMATION
	if failure {
		flags = 0x10
	}
	m, t := ptr(message), ptr(appName)
	messageBoxProc.Call(hwnd, uintptr(unsafe.Pointer(m)), uintptr(unsafe.Pointer(t)), flags)
}

func confirmStop(hwnd uintptr) bool {
	// Manual menu action only; installer --quit and session shutdown retain
	// their existing non-interactive, owned-child shutdown protocol.
	m := ptr("Stopping Core or exiting the tray may interrupt active jobs. Check Core and job status first. Continue with graceful shutdown?")
	title := ptr(appName)
	answer, _, _ := messageBoxProc.Call(hwnd, uintptr(unsafe.Pointer(m)), uintptr(unsafe.Pointer(title)), 0x4|0x30|0x100) // Yes/No, warning, default No
	return answer == 6
}

func platformDiskFree(dir string) (uint64, error) {
	p, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		return 0, err
	}
	var free uint64
	err = windows.GetDiskFreeSpaceEx(p, &free, nil, nil)
	return free, err
}

func platformOSVersion() string {
	v := windows.RtlGetVersion()
	return fmt.Sprintf("Windows %d.%d build %d (%s)", v.MajorVersion, v.MinorVersion, v.BuildNumber, runtime.GOARCH)
}

func (t *tray) iconData() notifyIconData {
	d := notifyIconData{hwnd: t.hwnd, id: 1, flags: 1 | 2 | 4, callback: wmTray, icon: t.icon}
	d.size = uint32(unsafe.Sizeof(d))
	tip, _ := windows.UTF16FromString(appName)
	copy(d.tip[:], tip)
	return d
}
func (t *tray) addIcon() bool {
	d := t.iconData()
	ret, _, _ := shellNotify.Call(0, uintptr(unsafe.Pointer(&d)))
	return ret != 0
}
func (t *tray) removeIcon() {
	d := t.iconData()
	shellNotify.Call(2, uintptr(unsafe.Pointer(&d)))
}
func (t *tray) showAlert(message string, warning bool) {
	d := t.iconData()
	d.flags = 0x10  // NIF_INFO; best-effort Windows notification
	d.infoFlags = 1 // NIIF_INFO
	if warning {
		d.infoFlags = 2 // NIIF_WARNING
	}
	title, _ := windows.UTF16FromString(appName)
	info, _ := windows.UTF16FromString(message)
	copy(d.infoTitle[:], title)
	copy(d.info[:len(d.info)-1], info)
	shellNotify.Call(1, uintptr(unsafe.Pointer(&d))) // NIM_MODIFY
}
func (t *tray) enqueue(a int) {
	if a == idExit {
		// A full menu queue must never discard an installer/user exit.
		select {
		case t.exitRequests <- struct{}{}:
		default:
		}
		return
	}
	select {
	case t.actions <- a:
	default:
	}
}
func (t *tray) menu() {
	menu, _, _ := createPopupMenu.Call()
	if menu == 0 {
		return
	}
	defer destroyMenu.Call(menu)
	appendItem := func(id int, label string, flags uintptr) {
		s := ptr(label)
		appendMenu.Call(menu, flags, uintptr(id), uintptr(unsafe.Pointer(s)))
	}
	sep := func() { appendMenu.Call(menu, 0x800, 0, 0) }
	appendItem(idStudio, "Open Studio", 0)
	appendItem(idBrowser, "Open Studio in browser", 0)
	sep()
	appendItem(idStart, "Start Core", 0)
	appendItem(idPause, "Pause automation", 0)
	appendItem(idResume, "Resume automation", 0)
	appendItem(idStatus, "Core and job status", 0)
	appendItem(idSetup, "Local setup diagnostics", 0)
	alertFlags := uintptr(0)
	if t.alertEpoch.Load()%2 != 0 {
		alertFlags = 8
	}
	appendItem(idAlertToggle, "Local job/disk alerts (this session)", alertFlags)
	sep()
	appendItem(idEco, "Resource profile: Eco", 0)
	appendItem(idBalanced, "Resource profile: Balanced", 0)
	appendItem(idPerformance, "Resource profile: Performance", 0)
	appendItem(idStop, "Stop Core", 0)
	sep()
	enabled, err := autoStartEnabled(t.cfg)
	flags := uintptr(0)
	if enabled {
		flags |= 8
	}
	if err != nil {
		flags |= 1
	}
	appendItem(idAutostart, "Start at Windows login", flags)
	appendItem(idExit, "Exit tray and Core", 0)
	var pt point
	getCursorPos.Call(uintptr(unsafe.Pointer(&pt)))
	setForegroundWindow.Call(t.hwnd)
	cmd, _, _ := trackPopupMenu.Call(menu, 0x100|0x80|0x2, uintptr(pt.X), uintptr(pt.Y), 0, t.hwnd, 0)
	postMessage.Call(t.hwnd, 0, 0, 0)
	if cmd != 0 {
		if (int(cmd) == idStop || int(cmd) == idExit) && !confirmStop(t.hwnd) {
			return
		}
		t.enqueue(int(cmd))
	}
}
func (t *tray) worker() {
	c := newController(t.cfg, launchWindows, openBrowser)
	var alerts trayAlertState
	var ticker *time.Ticker
	var ticks <-chan time.Time
	defer func() {
		if ticker != nil {
			ticker.Stop()
		}
	}()
	for {
		a := t.nextActionOrTick(ticks)
		var r result
		var err error
		switch a {
		case idStudio:
			err = c.openStudio(false)
		case idBrowser:
			err = c.openStudio(true)
		case idStart, idStartBackground:
			err = c.start()
		case idPause:
			err = c.setPaused(true)
		case idResume:
			err = c.setPaused(false)
		case idStatus:
			r.text, err = c.status()
		case idSetup:
			r.text = c.setupStatus()
		case idAlertToggle:
			if ticker != nil {
				ticker.Stop()
				ticker, ticks = nil, nil
				alerts = trayAlertState{}
				t.alertEpoch.Add(1)
			} else {
				ticker = time.NewTicker(trayAlertInterval)
				ticks = ticker.C
				t.alertEpoch.Add(1)
			}
		case idAlertPoll:
			if ticker != nil {
				alert := c.pollTrayAlerts(&alerts)
				r.text, r.failure, r.balloon = alert.text, alert.warning, true
				r.alertEpoch = t.alertEpoch.Load()
			}
		case idEco:
			err = c.setProfile("eco")
			if err == nil {
				r.text = "Eco profile selected for future jobs."
			}
		case idBalanced:
			err = c.setProfile("balanced")
			if err == nil {
				r.text = "Balanced profile selected for future jobs."
			}
		case idPerformance:
			err = c.setProfile("performance")
			if err == nil {
				r.text = "Performance profile selected for future jobs."
			}
		case idStop:
			err = c.stop()
		case idAutostart:
			var enabled bool
			enabled, err = autoStartEnabled(t.cfg)
			if err == nil {
				err = setAutoStart(t.cfg, !enabled)
			}
		case idExit:
			err = c.stop()
			// Any failed child shutdown requires explicit review/retry before
			// the installer receives proof that the tray exited normally.
			r.exit = err == nil && !c.core.alive() && !c.studio.alive()
		}
		if err == nil && (a == idStudio || a == idBrowser || a == idStart) {
			r.text = c.takeSetupNotice()
		}
		if err != nil {
			r.failure = true
			r.text = err.Error()
		}
		if r.balloon {
			// Background notifications must not block an exit request if
			// Windows is busy showing a modal dialog.
			if r.text != "" {
				select {
				case t.results <- r:
					postMessage.Call(t.hwnd, wmResult, 0, 0)
				default:
				}
			}
		} else if r.text != "" || r.exit {
			t.results <- r
			postMessage.Call(t.hwnd, wmResult, 0, 0)
		}
		if r.exit {
			return
		}
	}
}
func (t *tray) nextAction() int {
	return t.nextActionOrTick(nil)
}
func (t *tray) nextActionOrTick(ticks <-chan time.Time) int {
	select {
	case <-t.exitRequests:
		return idExit
	default:
	}
	select {
	case <-t.exitRequests:
		return idExit
	case a := <-t.actions:
		return a
	case <-ticks:
		return idAlertPoll
	}
}
func windowProc(hwnd uintptr, message uint32, wParam, lParam uintptr) uintptr {
	t := activeTray
	if t != nil {
		switch message {
		case wmTray:
			switch lParam {
			case wmLButtonDblClk:
				t.enqueue(idStudio)
			case wmRButtonUp, wmContextMenu:
				t.menu()
			}
			return 0
		case wmActivate:
			t.enqueue(idStudio)
			return 0
		case wmQuitTray, wmClose:
			t.enqueue(idExit)
			return 0
		case wmResult:
			select {
			case r := <-t.results:
				if r.exit {
					destroyWindow.Call(hwnd)
					return 0
				}
				if r.balloon {
					if r.alertEpoch%2 != 0 && r.alertEpoch == t.alertEpoch.Load() {
						t.showAlert(r.text, r.failure)
					}
				} else if r.text != "" {
					messageBox(hwnd, r.text, r.failure)
				}
			default:
			}
			return 0
		case wmQueryEndSession:
			return 1
		case wmEndSession:
			// Windows will close the tray's inherited-pipe handles at
			// process exit; both managed children detect EOF.
			if wParam != 0 {
				destroyWindow.Call(hwnd)
			}
			return 0
		case wmDestroy:
			t.removeIcon()
			postQuit.Call(0)
			return 0
		default:
			if message == t.taskbarCreated && message != 0 {
				t.addIcon()
				return 0
			}
		}
	}
	r, _, _ := defWindowProc.Call(hwnd, uintptr(message), wParam, lParam)
	return r
}

func existingWindow(timeout time.Duration) uintptr {
	deadline := time.Now().Add(timeout)
	class := ptr(windowClass)
	for time.Now().Before(deadline) {
		hwnd, _, _ := findWindow.Call(uintptr(unsafe.Pointer(class)), 0)
		if hwnd != 0 {
			return hwnd
		}
		time.Sleep(100 * time.Millisecond)
	}
	return 0
}
func sameTrayExecutable(hwnd uintptr, exe string) bool {
	var pid uint32
	windowPID.Call(hwnd, uintptr(unsafe.Pointer(&pid)))
	if pid == 0 {
		return false
	}
	handle, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return false
	}
	defer windows.CloseHandle(handle)
	buf := make([]uint16, 32768)
	size := uint32(len(buf))
	if windows.QueryFullProcessImageName(handle, 0, &buf[0], &size) != nil {
		return false
	}
	return strings.EqualFold(filepath.Clean(windows.UTF16ToString(buf[:size])), filepath.Clean(exe))
}
func run() error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	background := flag.Bool("background", false, "start Core in the notification area without opening Studio")
	quit := flag.Bool("quit", false, "ask the existing tray to shut down its own children and exit")
	removeAutostart := flag.Bool("remove-autostart", false, "remove only this installation's opt-in startup entry")
	preflight := flag.Bool("preflight", false, "print read-only local setup diagnostics without starting Core or Studio")
	data := flag.String("data-dir", "", "application data directory")
	web := flag.String("web-dir", "", "built Studio web directory")
	backupBinding := flag.String("backup-binding-dir", "", "explicit installed backup binding (read-only status)")
	backupInstallation := flag.String("backup-installation-id", "", "stable backup installation ID (read-only status)")
	mode := flag.String("mode", "pc", "pc only; server/hybrid require a pre-enrolled verifier store and authenticated tray client, which are not available")
	flag.Parse()
	if flag.NArg() != 0 {
		return errors.New("unexpected launcher arguments")
	}
	if *mode != "pc" && *mode != "server" && *mode != "hybrid" {
		return errors.New("invalid Core mode")
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	exe, err = validatePath(exe)
	if err != nil {
		return err
	}
	if *preflight {
		if *background || *quit || *removeAutostart {
			return errors.New("preflight cannot be combined with startup, quit or autostart removal")
		}
		cfg, err := resolveConfiguration(exe, *data, *web, *mode)
		if err != nil {
			return err
		}
		if err = cfg.configureBackupStatus(*backupBinding, *backupInstallation); err != nil {
			return err
		}
		fmt.Println(newController(cfg, nil, nil).setupStatus())
		return nil
	}
	if *removeAutostart {
		return setAutoStart(configuration{exe: exe}, false)
	}
	// A named mutex is owned by the UI OS thread for the whole lifecycle.
	h, err := windows.CreateMutex(nil, true, ptr(mutexName))
	if h == 0 {
		return fmt.Errorf("could not acquire tray instance lock: %w", err)
	}
	defer windows.CloseHandle(h)
	if errors.Is(err, windows.ERROR_ALREADY_EXISTS) {
		hwnd := existingWindow(4 * time.Second)
		if hwnd == 0 {
			return errors.New("another tray is starting; try again")
		}
		if !sameTrayExecutable(hwnd, exe) {
			return errors.New("another installation of the tray is running; close it manually")
		}
		if *background && !*quit {
			return nil
		}
		message := uintptr(wmActivate)
		if *quit {
			message = wmQuitTray
		}
		r, _, _ := postMessage.Call(hwnd, message, 0, 0)
		if r == 0 {
			return errors.New("could not contact existing tray")
		}
		if *quit {
			event, err := windows.WaitForSingleObject(h, 55000)
			if err != nil {
				return err
			}
			if event == windows.WAIT_OBJECT_0 {
				_ = windows.ReleaseMutex(h)
				return nil
			}
			if event == windows.WAIT_ABANDONED {
				_ = windows.ReleaseMutex(h)
				return errors.New("tray exited unexpectedly; verify Core has stopped before retrying")
			}
			return errors.New("tray did not complete graceful shutdown; close it before updating")
		}
		return nil
	}
	if err != nil {
		return err
	}
	defer windows.ReleaseMutex(h)
	if *quit {
		if conn, err := net.DialTimeout("tcp", coreAddress, 500*time.Millisecond); err == nil {
			conn.Close()
			return errors.New("an independently running Core or service occupies the port; close it manually before updating")
		}
		return nil
	}
	cfg, err := resolveConfiguration(exe, *data, *web, *mode)
	if err != nil {
		return err
	}
	if err = cfg.configureBackupStatus(*backupBinding, *backupInstallation); err != nil {
		return err
	}
	t := &tray{cfg: cfg, actions: make(chan int, 16), exitRequests: make(chan struct{}, 1), results: make(chan result, 16)}
	activeTray = t
	defer func() { activeTray = nil }()
	instance, _, _ := getModuleHandle.Call(0)
	t.icon, _, _ = loadIcon.Call(0, 32512) // standard application icon; no extra resource DLL
	name := ptr(windowClass)
	class := wndClassEx{wndProc: wndCallback, instance: instance, className: name, icon: t.icon, iconSmall: t.icon}
	class.size = uint32(unsafe.Sizeof(class))
	r, _, e := registerClass.Call(uintptr(unsafe.Pointer(&class)))
	if r == 0 {
		return fmt.Errorf("could not register tray window: %w", e)
	}
	title := ptr(appName)
	t.hwnd, _, e = createWindow.Call(0, uintptr(unsafe.Pointer(name)), uintptr(unsafe.Pointer(title)), 0, 0, 0, 0, 0, 0, 0, instance, 0)
	if t.hwnd == 0 {
		return fmt.Errorf("could not create tray window: %w", e)
	}
	taskbar := ptr("TaskbarCreated")
	v, _, _ := registerWindowMessage.Call(uintptr(unsafe.Pointer(taskbar)))
	t.taskbarCreated = uint32(v)
	if !t.addIcon() {
		destroyWindow.Call(t.hwnd)
		return errors.New("could not add the Windows notification-area icon")
	}
	go t.worker()
	if *background {
		t.enqueue(idStartBackground)
	} else {
		t.enqueue(idStudio)
	}
	var m msg
	for {
		v, _, e := getMessage.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0)
		if int32(v) == -1 {
			return fmt.Errorf("tray message loop failed: %w", e)
		}
		if v == 0 {
			break
		}
		translateMessage.Call(uintptr(unsafe.Pointer(&m)))
		dispatchMessage.Call(uintptr(unsafe.Pointer(&m)))
	}
	return nil
}

func resolveConfiguration(exe, data, web, mode string) (configuration, error) {
	dir := filepath.Dir(exe)
	var err error
	if data == "" {
		data, err = defaultDataDir()
		if err != nil {
			return configuration{}, err
		}
	}
	if web == "" {
		web = filepath.Join(dir, "web", "dist")
	}
	data, err = validatePath(data)
	if err != nil {
		return configuration{}, err
	}
	web, err = validatePath(web)
	if err != nil {
		return configuration{}, err
	}
	if err := validateLayout(data, web); err != nil {
		return configuration{}, err
	}
	return configuration{exe: exe, core: filepath.Join(dir, "vod-core.exe"), studio: filepath.Join(dir, "vod-studio.exe"), data: data, web: web, mode: mode}, nil
}
func main() {
	if err := run(); err != nil {
		// Silent installer shutdown callers use the exit status.
		silent := false
		for _, a := range os.Args[1:] {
			if a == "--quit" || a == "-quit" || a == "--remove-autostart" || a == "-remove-autostart" {
				silent = true
			}
		}
		if !silent {
			messageBox(0, err.Error(), true)
		}
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
