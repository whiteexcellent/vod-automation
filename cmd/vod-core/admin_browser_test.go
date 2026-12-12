package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/adminauth"
	"github.com/whiteexcellent/vod-automation/internal/assets"
	"github.com/whiteexcellent/vod-automation/internal/core"
	"github.com/whiteexcellent/vod-automation/internal/jobs"
)

// Production Studio and authenticated HTTP gate, with an ephemeral verifier.
// The browser receives the synthetic credential only on an anonymous pipe.
func TestAdminSupportBrowser(t *testing.T) {
	if os.Getenv("VOD_ADMIN_BROWSER_TEST") != "1" {
		t.Skip("requires built Studio, Node and local Chromium")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	web, err := filepath.Abs("../../web/dist")
	if err != nil {
		t.Fatal(err)
	}
	h := sha256.New()
	err = filepath.WalkDir(web, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		if !d.Type().IsRegular() {
			return fs.ErrInvalid
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(web, p)
		if err != nil {
			return err
		}
		fmt.Fprintf(h, "%x  %s\n", sha256.Sum256(b), filepath.ToSlash(rel))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	studio, err := prepareAdminStudioSnapshot(web, fmt.Sprintf("%x", h.Sum(nil)))
	if err != nil {
		t.Fatal(err)
	}
	dir := privateDiagnosticsDir(t)
	store, err := jobs.Open(ctx, filepath.Join(dir, "studio.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	id, err := store.DataID(ctx)
	if err != nil {
		t.Fatal(err)
	}
	lib, err := assets.Open(filepath.Join(dir, "media"), store, 0, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer lib.Close()
	diag := openDiagnosticsRuntime(ctx, dir)
	defer diag.Close()
	if !diag.Trusted() {
		t.Fatal("trusted history unavailable")
	}
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	host := ln.Addr().String()
	origin := "http://" + host
	record, secret, err := adminauth.Enroll()
	if err != nil {
		t.Fatal(err)
	}
	manager, err := adminauth.New(record, adminauth.Config{Origin: origin, SessionTTL: 5 * time.Minute, IdleTTL: time.Minute, MaxSessions: 2})
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()
	gate, err := core.NewAdminStartupGate(core.AdminStartupPolicy{Mode: "pc", Origin: origin, AuthRequired: true, Manager: manager, PublicShell: studio.handler, PublicPaths: studio.paths})
	if err != nil {
		t.Fatal(err)
	}
	const instance = "diagnostics-browser"
	api := &core.Server{Mode: "pc", Store: store, Library: lib, Bus: jobs.NewBus(), InstanceID: instance,
		AllowedHosts: map[string]bool{host: true}, Capabilities: map[string]core.Capability{"support_report": {Available: true}},
		DiagnosticsHealth: diag.Health, DiagnosticsEnabled: true,
		SupportReport: diag.guardHandler(boundSupportReportHandler(gate, origin, instance, id, store, diag))}
	srv := &http.Server{Handler: gate.WrapManagement(api.Handler()), ReadHeaderTimeout: 5 * time.Second}
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ln) }()
	defer func() {
		_ = srv.Close()
		if err := <-done; err != http.ErrServerClosed {
			t.Error(err)
		}
	}()
	payload, _ := json.Marshal([]string{origin, secret.Reveal(), dir})
	cmd := exec.CommandContext(ctx, "node", "../../web/tests/admin-browser.mjs")
	cmd.Stdin = strings.NewReader(string(payload))
	if result, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("browser: %v %s", err, strings.ReplaceAll(string(result), secret.Reveal(), "[redacted]"))
	}
}
