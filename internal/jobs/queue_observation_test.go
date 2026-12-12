package jobs

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
)

func TestPendingCountIsExactBeyondFirstQueuePageAndReadOnly(t *testing.T) {
	ctx := context.Background()
	s := testStore(t)
	for i := 0; i < 205; i++ {
		_, _, err := s.Create(ctx, Request{Kind: "media_probe", Key: fmt.Sprintf("pending-observation-%03d", i), Payload: json.RawMessage("{}")})
		if err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.db.ExecContext(ctx, "UPDATE jobs SET state='waiting_space' WHERE id=(SELECT id FROM jobs ORDER BY id LIMIT 1)"); err != nil {
		t.Fatal(err)
	}
	got, err := s.PendingCount(ctx)
	if err != nil || got != 205 {
		t.Fatalf("pending=%d err=%v", got, err)
	}
	var queued, waiting int
	if err = s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM jobs WHERE state='queued'").Scan(&queued); err != nil {
		t.Fatal(err)
	}
	if err = s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM jobs WHERE state='waiting_space'").Scan(&waiting); err != nil {
		t.Fatal(err)
	}
	if queued+waiting != int(got) || waiting != 1 {
		t.Fatalf("observation changed queue: queued=%d waiting=%d total=%d", queued, waiting, got)
	}
}
