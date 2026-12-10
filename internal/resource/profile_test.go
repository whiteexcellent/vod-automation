package resource

import (
	"bytes"
	"context"
	"errors"
	"io"
	"testing"
	"time"
)

func TestProfilesAndCaps(t *testing.T) {
	for _, id := range []string{"eco", "balanced", "performance"} {
		s := Settings{Profile: id}
		if err := s.Validate(); err != nil {
			t.Fatal(err)
		}
		if p := s.Plan(); p.Threads < 1 || p.Threads > 8 {
			t.Fatalf("threads: %d", p.Threads)
		}
	}
	if Default().Profile != "balanced" || (Settings{Profile: "unknown"}).Validate() == nil || (Settings{Profile: "eco", UploadBytesPerSecond: 1}).Validate() == nil {
		t.Fatal("invalid settings accepted")
	}
	for _, c := range []struct{ a, b, w int64 }{{0, 0, 0}, {0, 7, 7}, {7, 0, 7}, {7, 8, 7}, {8, 7, 7}} {
		if got := Limit(c.a, c.b); got != c.w {
			t.Fatalf("cap %v: %d", c, got)
		}
	}
}
func TestPacedReader(t *testing.T) {
	data := bytes.Repeat([]byte{42}, int(MinRate/4))
	start := time.Now()
	got, err := io.ReadAll(Reader(context.Background(), bytes.NewReader(data), MinRate))
	if err != nil || !bytes.Equal(got, data) || time.Since(start) < 200*time.Millisecond {
		t.Fatalf("pace or content: %s %v", time.Since(start), err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err = Reader(ctx, bytes.NewReader(data), MinRate).Read(make([]byte, 1024)); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel: %v", err)
	}
}
