package jobs

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
)

// The channel capture switch is a separate, existing tracking policy. Editing
// a VOD profile must never implicitly enable collection or change other channels.
func TestWorkflowProfilePreservesChannelTrackingPreference(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "studio.sqlite")
	s, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	a, err := s.CreateChannel(ctx, "kick", "first")
	if err != nil {
		t.Fatal(err)
	}
	b, err := s.CreateChannel(ctx, "kick", "second")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.SetKickTracking(ctx, a.ID, true, false); err != nil {
		t.Fatal(err)
	}
	p, err := s.SetWorkflowProfile(ctx, a.Slug, WorkflowProfile{Mode: "archive", QualityHeight: 1080})
	if err != nil || p.Revision != 1 {
		t.Fatalf("profile %+v: %v", p, err)
	}
	if _, err = s.SetWorkflowProfile(ctx, a.Slug, WorkflowProfile{Mode: "off"}); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale revision: %v", err)
	}
	if c, err := s.RegisteredKickChannelByID(ctx, a.ID); err != nil || !c.Enabled || c.CollectChat {
		t.Fatalf("profile changed tracking preference %+v: %v", c, err)
	}
	if _, err = s.SetKickTracking(ctx, a.ID, false, true); err != nil {
		t.Fatal(err)
	}
	if got, err := s.WorkflowProfile(ctx, a.Slug); err != nil || got != p {
		t.Fatalf("tracking changed profile %+v: %v", got, err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	if c, err := s.RegisteredKickChannelByID(ctx, a.ID); err != nil || c.Enabled || !c.CollectChat {
		t.Fatalf("first after restart %+v: %v", c, err)
	}
	if c, err := s.RegisteredKickChannelByID(ctx, b.ID); err != nil || !c.Enabled || !c.CollectChat {
		t.Fatalf("second after restart %+v: %v", c, err)
	}
	if got, err := s.WorkflowProfile(ctx, a.Slug); err != nil || got != p {
		t.Fatalf("first profile after restart %+v: %v", got, err)
	}
	if got, err := s.WorkflowProfile(ctx, b.Slug); err != nil || got.Mode != "off" || got.Revision != 0 {
		t.Fatalf("second profile after restart %+v: %v", got, err)
	}
}
