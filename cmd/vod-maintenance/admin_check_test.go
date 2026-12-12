package main

import (
	"bytes"
	"context"
	"reflect"
	"strings"
	"testing"
)

func TestAdminCheckNoSideEffectsOrPrivateOutput(t *testing.T) {
	cfg := syntheticAdminConfig(t)
	args := adminTestArgs(cfg)[:6]
	for _, failAt := range []string{"", "instance-open", "identity-check", "instance-close"} {
		f := &fakeAdminEnrollment{cfg: cfg, failAt: failAt}
		var out bytes.Buffer
		err := runAdminCheck(t.Context(), args, &out, f.deps().installation)
		if failAt == "" {
			if err != nil || out.String() != "{\"scope\":\"offline_paths_and_database_identity\",\"verified\":true,\"enrollment_checked\":false}\n" {
				t.Fatalf("unexpected success report %s %v", &out, err)
			}
		} else if err == nil || out.Len() != 0 || strings.Contains(err.Error(), "synthetic-private") {
			t.Fatalf("untrusted result %q %v", out.String(), err)
		}
		want := []string{"instance-open", "identity-check", "instance-close"}
		if failAt == "instance-open" {
			want = want[:1]
		}
		if !reflect.DeepEqual(f.events, want) {
			t.Fatalf("unexpected operations %v", f.events)
		}
	}
	for _, extra := range [][]string{{"--confirm"}, {"--auth-root", cfg.Root}, {"--unknown", "synthetic-secret"}} {
		var out, stderr bytes.Buffer
		if err := run(t.Context(), append(append([]string{"admin-check"}, args...), extra...), &out, &stderr); err != errAdminArgs || out.Len()+stderr.Len() != 0 {
			t.Fatal("accepted invalid input", err)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	f := &fakeAdminEnrollment{cfg: cfg}
	if err := runAdminCheck(ctx, args, &bytes.Buffer{}, f.deps().installation); err != context.Canceled || len(f.events) > 0 {
		t.Fatal("cancelled verification opened storage", err)
	}
}
