package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/whiteexcellent/vod-automation/internal/backup"
	"github.com/whiteexcellent/vod-automation/internal/jobs"
	"github.com/whiteexcellent/vod-automation/internal/update"
)

func TestCLIOfflineRoundTrip(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	data := filepath.Join(root, "data")
	if err := os.Mkdir(data, 0700); err != nil {
		t.Fatal(err)
	}
	store, err := jobs.Open(ctx, filepath.Join(data, "studio.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	if err = store.Close(); err != nil {
		t.Fatal(err)
	}
	archive := filepath.Join(root, "backup.zip")
	dest := filepath.Join(root, "restored")
	for _, args := range [][]string{
		{"backup", "--data-dir", data, "--archive", archive},
		{"verify", "--archive", archive},
		{"restore", "--archive", archive, "--data-dir", dest},
	} {
		var out, stderr bytes.Buffer
		if err = run(ctx, args, &out, &stderr); err != nil {
			t.Fatalf("%s: %v %s", args[0], err, stderr.String())
		}
		var m backup.Manifest
		if err = json.Unmarshal(out.Bytes(), &m); err != nil || m.Version != 1 || len(m.Files) != 1 {
			t.Fatalf("invalid report %v %s", err, out.String())
		}
	}
	if _, err = os.Stat(filepath.Join(dest, "studio.sqlite")); err != nil {
		t.Fatal(err)
	}
	var summary bytes.Buffer
	err = run(ctx, []string{"backup", "--metadata-only", "--archive", filepath.Join(root, "catalog.zip"), "--data-dir", data}, &summary, &bytes.Buffer{})
	var catalog backup.Manifest
	if err != nil || json.Unmarshal(summary.Bytes(), &catalog) != nil || catalog.Policy != "offline-catalog-v2" {
		t.Fatalf("metadata-only CLI: %s, %v", summary.String(), err)
	}
	for _, args := range [][]string{
		{}, {"backup", "--data-dir", data}, {"verify", "--archive", "relative.zip"},
		{"restore", "--archive", archive, "--data-dir", dest}, {"verify", "--archive", archive, "extra"},
	} {
		if err = run(ctx, args, &bytes.Buffer{}, &bytes.Buffer{}); err == nil {
			t.Fatalf("accepted invalid args %v", args)
		}
	}
}

func TestCLIVerifySignedUpdate(t *testing.T) {
	if runtime.GOARCH != "amd64" || runtime.GOOS != "windows" && runtime.GOOS != "linux" {
		t.Skip("supported update targets only")
	}
	ctx := context.Background()
	root := t.TempDir()
	version := "999999.0.0"
	name := "vod-automation-studio-" + version + "-" + runtime.GOOS + "-amd64"
	if runtime.GOOS == "windows" {
		name += ".zip"
	} else {
		name += ".tar.gz"
	}
	payload := []byte("local synthetic package; verification must not execute it")
	digest := sha256.Sum256(payload)
	manifest := update.Manifest{Schema: 1, Version: version, OS: runtime.GOOS, Arch: "amd64", File: name, Bytes: int64(len(payload)), SHA256: hex.EncodeToString(digest[:])}
	raw, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	key := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{0x77}, ed25519.SeedSize))
	manifestPath, signaturePath, keyPath, packagePath := filepath.Join(root, "manifest.json"), filepath.Join(root, "manifest.sig"), filepath.Join(root, "trusted.pub"), filepath.Join(root, name)
	for path, data := range map[string][]byte{
		manifestPath: raw, signaturePath: ed25519.Sign(key, raw), keyPath: key.Public().(ed25519.PublicKey), packagePath: payload,
	} {
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	args := []string{"verify-update", "--manifest", manifestPath, "--signature", signaturePath, "--public-key", keyPath, "--package", packagePath}
	var out, stderr bytes.Buffer
	if err := run(ctx, args, &out, &stderr); err != nil {
		t.Fatalf("verify-update: %v %s", err, stderr.String())
	}
	var got update.Manifest
	if err := json.Unmarshal(out.Bytes(), &got); err != nil || got != manifest {
		t.Fatalf("incorrect verification report: %v %+v", err, got)
	}
	// A corrupted detached signature must fail without a success report.
	signature := ed25519.Sign(key, raw)
	signature[0] ^= 1
	if err := os.WriteFile(signaturePath, signature, 0600); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	stderr.Reset()
	if err := run(ctx, args, &out, &stderr); !errors.Is(err, update.ErrSignature) || out.Len() != 0 {
		t.Fatalf("tampered signature: %v, output=%q", err, out.String())
	}
}
