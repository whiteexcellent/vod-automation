package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"strings"
	"testing"
)

func TestAdminNativeDispatchRemainsClosed(t *testing.T) {
	cfg := syntheticAdminConfig(t)
	for _, dir := range []string{cfg.Root, cfg.DataDir} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	for _, cmd := range []string{"admin-enroll", "admin-rotate"} {
		var out, stderr bytes.Buffer
		args := append([]string{cmd}, adminTestArgs(cfg)...)
		if cmd == "admin-rotate" {
			args = append(args, "--expected-generation", "1")
		}
		if err := runWithInput(context.Background(), args, strings.NewReader("synthetic"), &out, &stderr); !errors.Is(err, errAdminNativeGate) || out.Len() != 0 || stderr.Len() != 0 {
			t.Fatal("native dispatch did not fail closed", err)
		}
	}
	for _, dir := range []string{cfg.Root, cfg.DataDir} {
		if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
			t.Fatal("disabled command touched installation", err)
		}
	}
}
