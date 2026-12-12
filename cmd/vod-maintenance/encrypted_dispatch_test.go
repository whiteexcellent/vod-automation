package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/whiteexcellent/vod-automation/internal/backup"
)

func TestCLIEncryptedDispatch(t *testing.T) {
	ctx := context.Background()
	root, data, _, _ := encryptedCLIFixture(t)
	archive := filepath.Join(root, "dispatcher.vodenc")
	dest := filepath.Join(root, "dispatcher-restore")
	var expected backup.Manifest
	for i, args := range [][]string{
		{"backup-encrypted", "--data-dir", data, "--archive", archive, "--key-stdin"},
		{"verify-encrypted", "--archive", archive, "--key-stdin"},
		{"restore-encrypted", "--archive", archive, "--data-dir", dest, "--key-stdin"},
	} {
		in := encryptedCLIPipe(t, []byte(fixtureCLIKey))
		var out, stderr bytes.Buffer
		err := runWithInput(ctx, args, in, &out, &stderr)
		in.Close()
		if err != nil || stderr.Len() != 0 || bytes.Contains(out.Bytes(), []byte(fixtureCLIKey)) {
			t.Fatalf("encrypted command dispatch failed: %s: %v", args[0], err)
		}
		var m backup.Manifest
		if err = json.Unmarshal(out.Bytes(), &m); err != nil || m.Version != 1 {
			t.Fatal("invalid encrypted command manifest", err)
		}
		if i == 0 {
			expected = m
		} else if !reflect.DeepEqual(expected, m) {
			t.Fatal("dispatcher returned different manifest")
		}
	}
	in := &failReadCLIKey{}
	var out, stderr bytes.Buffer
	err := runWithInput(ctx, []string{"verify-encrypted", "--archive", archive, "--key-stdin=" + fixtureCLIKey}, in, &out, &stderr)
	if !errors.Is(err, errEncryptedArgs) || in.reads != 0 || out.Len() != 0 || stderr.Len() != 0 || strings.Contains(err.Error(), fixtureCLIKey) {
		t.Fatal("dispatcher echoed or accepted malformed key argument")
	}
	if err = runWithInput(ctx, []string{"help"}, in, &out, &stderr); err != nil ||
		in.reads != 0 || !strings.Contains(out.String(), "backup-encrypted") || !strings.Contains(out.String(), "vod-maintenance backup  ") {
		t.Fatal("dispatcher help missing legacy or encrypted command")
	}
	if err = runWithInput(ctx, []string{"verify", "--archive", archive}, in, io.Discard, io.Discard); err == nil || in.reads != 0 {
		t.Fatal("legacy command consumed key or decoded encrypted archive")
	}
}
