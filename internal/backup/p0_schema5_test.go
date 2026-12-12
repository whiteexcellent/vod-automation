package backup

import (
	"context"
	"database/sql"
	"github.com/whiteexcellent/vod-automation/internal/jobs"
	"path/filepath"
	"testing"
)

func TestP0Schema5SanitizedBackupPreservesAuditNotAutomation(t *testing.T) {
	f := makeFixture(t)
	ctx := context.Background()
	mustExec(t, f.db, "INSERT INTO job_dependencies(job_id,prerequisite_id) VALUES(?,?)", "00000000000000000000000000000002", "00000000000000000000000000000001")
	mustExec(t, f.db, "INSERT INTO kick_channel_tracking(channel_id,broadcaster_id,provider_slug,checked_ms) VALUES('channel-id',9007199254740993,'synthetic',123)")
	mustExec(t, f.db, "UPDATE jobs SET retry_not_before_ms=12345 WHERE id='00000000000000000000000000000001'")
	mustExec(t, f.db, "UPDATE jobs SET channel_id='channel-id' WHERE id='00000000000000000000000000000001'")
	mustExec(t, f.db, "INSERT INTO settings(key,value) VALUES('channel_queue_pause_v1:channel-id','1')")
	if err := f.db.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := Backup(ctx, f.data, f.archive); err != nil {
		t.Fatal(err)
	}
	if _, err := Verify(ctx, f.archive); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(f.root, "restored-p0")
	if _, err := Restore(ctx, f.archive, dest); err != nil {
		t.Fatal(err)
	}
	s, err := jobs.Open(ctx, filepath.Join(dest, "studio.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	j, err := s.Get(ctx, "00000000000000000000000000000001")
	if err != nil || j.State != jobs.NeedsReview || j.RetryNotBefore == nil || j.RetryNotBefore.UnixMilli() != 12345 || j.ChannelID != "" || j.ChannelPaused {
		s.Close()
		t.Fatalf("restored job %+v %v", j, err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", filepath.ToSlash(filepath.Join(dest, "studio.sqlite")))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var pauseMarkers int
	if err := db.QueryRow("SELECT COUNT(*) FROM settings WHERE key LIKE 'channel_queue_pause_v1:%'").Scan(&pauseMarkers); err != nil || pauseMarkers != 0 {
		t.Fatalf("restored pause markers %d %v", pauseMarkers, err)
	}
	for _, table := range []string{"job_dependencies", "kick_channel_tracking", "workflows", "youtube_accounts"} {
		var n int
		if err = db.QueryRow("SELECT COUNT(*) FROM " + table).Scan(&n); err != nil || n != 0 {
			t.Fatalf("restored operational %s: %d %v", table, n, err)
		}
	}
}
