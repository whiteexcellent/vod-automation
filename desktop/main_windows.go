//go:build windows

package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/wailsapp/wails/v3/pkg/application"
	"github.com/wailsapp/wails/v3/pkg/events"
)

const coreURL = "http://127.0.0.1:18765"

func checkCore(ctx context.Context, instance string) error {
	return checkCoreAt(ctx, coreURL, instance)
}
func checkCoreAt(ctx context.Context, baseURL, instance string) error {
	if len(instance) != 64 || strings.IndexFunc(instance, func(r rune) bool {
		return !(r >= '0' && r <= '9' || r >= 'a' && r <= 'f')
	}) >= 0 {
		return errors.New("start Studio using the tray launcher")
	}
	client := &http.Client{Timeout: 3 * time.Second, Transport: &http.Transport{Proxy: nil}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	defer client.CloseIdleConnections()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/api/v1/health", nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return errors.New("local Core is unavailable")
	}
	defer resp.Body.Close()
	var health struct {
		Status     string `json:"status"`
		InstanceID string `json:"instance_id"`
		Mode       string `json:"mode"`
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 65537))
	// The Windows tray currently owns only explicitly configured PC legacy
	// mode. Authenticated Core refuses this unauthenticated health request;
	// never adopt a server/hybrid instance or fall back to another listener.
	if err != nil || len(body) > 65536 || resp.StatusCode != 200 || json.Unmarshal(body, &health) != nil || health.Status != "ok" || health.Mode != "pc" || health.InstanceID != instance {
		return errors.New("local Core instance could not be verified")
	}
	return nil
}

func validateWebviewDataDir(data string) error {
	if data == "" || !filepath.IsAbs(data) {
		return errors.New("Studio requires an absolute WebView2 data directory")
	}
	data = filepath.Clean(data)
	for _, part := range strings.Split(strings.ToLower(filepath.ToSlash(data)), "/") {
		if part == ".legacy-local" {
			return errors.New("legacy data paths are not permitted")
		}
	}
	// WebView creates its profile if absent; verify the nearest existing
	// ancestor so it cannot follow a pre-existing junction or file alias.
	for probe := data; ; probe = filepath.Dir(probe) {
		st, err := os.Lstat(probe)
		if err == nil {
			resolved, e := filepath.EvalSymlinks(probe)
			if e != nil || !st.IsDir() || st.Mode()&os.ModeSymlink != 0 || !strings.EqualFold(filepath.Clean(resolved), probe) {
				return errors.New("invalid or indirect WebView2 data directory")
			}
			return nil
		}
		if !errors.Is(err, os.ErrNotExist) || filepath.Dir(probe) == probe {
			return errors.New("could not validate WebView2 data directory")
		}
	}
}

func run() error {
	instance := flag.String("instance-id", "", "expected local Core instance, supplied by Tray")
	parentPipe := flag.Bool("shutdown-stdin", false, "quit when the owning Tray closes stdin")
	data := flag.String("data-dir", "", "isolated WebView2 user data directory")
	flag.Parse()
	if flag.NArg() != 0 || !*parentPipe {
		return errors.New("start Studio using the owning tray launcher")
	}
	if err := validateWebviewDataDir(*data); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	if err := checkCore(ctx, *instance); err != nil {
		return err
	}
	app := application.New(application.Options{
		Name:        "VOD Automation Studio",
		Description: "Local video editing studio",
		Windows:     application.WindowsOptions{WebviewUserDataPath: *data},
		// No bound Go services: all application operations go to the same
		// loopback Core API as the browser UI.
	})
	menu := app.NewMenu()
	studioMenu := menu.AddSubmenu("Studio")
	studioMenu.Add("Open in system browser (OAuth)").OnClick(func(*application.Context) {
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
		defer cancel()
		if err := checkCore(ctx, *instance); err != nil {
			app.Dialog.Error().SetTitle("Core unavailable").SetMessage(err.Error()).Show()
			return
		}
		if err := app.Browser.OpenURL(coreURL + "/"); err != nil {
			app.Dialog.Error().SetTitle("Browser unavailable").SetMessage("Open the local Studio through the tray's browser option.").Show()
		}
	})
	app.Menu.Set(menu)
	win := app.Window.NewWithOptions(application.WebviewWindowOptions{
		Name:               "studio",
		Title:              "VOD Automation Studio",
		URL:                coreURL + "/",
		Width:              1280,
		Height:             850,
		MinWidth:           850,
		MinHeight:          600,
		UseApplicationMenu: true,
		Permissions: map[application.PermissionType]application.Permission{
			application.PermissionMicrophone:    application.PermissionDeny,
			application.PermissionCamera:        application.PermissionDeny,
			application.PermissionGeolocation:   application.PermissionDeny,
			application.PermissionNotifications: application.PermissionDeny,
			application.PermissionClipboardRead: application.PermissionDeny,
		},
	})
	_ = win
	if *parentPipe {
		started := make(chan struct{})
		var once sync.Once
		app.Event.OnApplicationEvent(events.Common.ApplicationStarted, func(*application.ApplicationEvent) {
			once.Do(func() { close(started) })
		})
		go func() {
			_, _ = io.Copy(io.Discard, os.Stdin)
			// Quit before App.Run has built the platform object is a no-op.
			// Observe startup before acting on even an immediate parent EOF.
			<-started
			app.Quit()
		}()
	}
	return app.Run()
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
