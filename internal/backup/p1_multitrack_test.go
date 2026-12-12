package backup

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/jobs"
)

func TestMultitrackProjectPortableRestore(t *testing.T) {
	ctx := context.Background()
	f := makeFixture(t)
	document := `{"kind":"multitrack-v2","document":{"version":2,"canvas":{"width":320,"height":180},"fps":30,"durationMS":1000,"tracks":[{"id":"main","kind":"video","layers":[{"id":"clip","assetId":"` + assetID + `","startMS":0,"durationMS":1000,"width":320,"height":180}]}]}}`
	const projectID = "1234567890abcdef1234567890abcdef"
	mustExec(t, f.db, "INSERT INTO projects(id,name,document,revision,created_ms,updated_ms) VALUES(?,'V2',?,4,0,0)", projectID, document)
	longDocument := `{"kind":"multitrack-v3","document":{"version":3,"canvas":{"width":320,"height":180},"fps":30,"durationMS":43200000,"tracks":[{"id":"main","kind":"video","layers":[{"id":"clip","assetId":"` + assetID + `","startMS":43199000,"durationMS":1000,"width":320,"height":180}]}]}}`
	const longProjectID = "1234567890abcdef1234567890abcdee"
	mustExec(t, f.db, "INSERT INTO projects(id,name,document,revision,created_ms,updated_ms) VALUES(?,'V3',?,7,0,0)", longProjectID, longDocument)
	mustExec(t, f.db, "UPDATE jobs SET kind='multitrack_preview' WHERE state='queued'")
	mustExec(t, f.db, "UPDATE jobs SET kind='multitrack_export' WHERE state='running'")
	if _, err := Backup(ctx, f.data, f.archive); err != nil {
		t.Fatal(err)
	}
	if _, err := Verify(ctx, f.archive); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(f.root, "p1-restored")
	if _, err := Restore(ctx, f.archive, dest); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(mustRead(t, filepath.Join(dest, "media", assetFile)), f.media) {
		t.Fatal("restored media differs")
	}
	db, err := openDB(ctx, filepath.Join(dest, "studio.sqlite"), true)
	if err != nil {
		t.Fatal(err)
	}
	var restored string
	var rev, count int
	if err = db.QueryRow("SELECT document,revision FROM projects WHERE id=?", projectID).Scan(&restored, &rev); err != nil || restored != document || rev != 4 {
		db.Close()
		t.Fatalf("project differs: revision=%d err=%v", rev, err)
	}
	if err = db.QueryRow("SELECT document,revision FROM projects WHERE id=?", longProjectID).Scan(&restored, &rev); err != nil || restored != longDocument || rev != 7 {
		db.Close()
		t.Fatalf("long project differs: revision=%d err=%v", rev, err)
	}
	if err = db.QueryRow("SELECT COUNT(*) FROM jobs WHERE kind IN ('multitrack_preview','multitrack_export') AND state='needs_review' AND payload='{}'").Scan(&count); err != nil || count != 2 {
		db.Close()
		t.Fatalf("unsafe restored jobs: count=%d err=%v", count, err)
	}
	db.Close()
	store, err := jobs.Open(ctx, filepath.Join(dest, "studio.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if _, err = store.Claim(ctx, time.Minute); !errors.Is(err, jobs.ErrNotFound) {
		t.Fatalf("restored queue claim: %v", err)
	}
}

func TestFullRenderCheckpointIsRedactedButJobKindSurvivesPortableBackup(t *testing.T) {
	ctx := context.Background()
	f := makeFixture(t)
	const jobID = "00000000000000000000000000000008"
	mustExec(t, f.db, `INSERT INTO jobs(id,kind,idem_key,payload,state,progress,attempts,error,result,created_ms,updated_ms,cancel_requested,lease_token,lease_until_ms)
		VALUES(?,?,?,?,?,35,1,'',NULL,123,456,0,'',0)`,
		jobID, "multitrack_full_export", "full-render-fixture", `{"plan":"sensitive operational checkpoint input"}`, "waiting_space")
	mustExec(t, f.db, "INSERT INTO settings(key,value) VALUES(?,?)",
		"render_checkpoint_v1:"+jobID, `{"version":1,"plan_sha256":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","pins_sha256":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","section_receipts":[{"filename":"private-section.mp4"}]}`)
	if err := f.db.Close(); err != nil {
		t.Fatal(err)
	}
	manifest, err := Backup(ctx, f.data, f.archive)
	if err != nil {
		t.Fatal(err)
	}
	if manifest.Redactions.Settings != 3 || manifest.Redactions.NeedsReview != 5 {
		t.Fatalf("checkpoint settings/job not counted as redacted: %+v", manifest.Redactions)
	}
	dest := filepath.Join(f.root, "full-render-restored")
	if _, err = Restore(ctx, f.archive, dest); err != nil {
		t.Fatal(err)
	}
	store, err := jobs.Open(ctx, filepath.Join(dest, "studio.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	restored, err := store.Get(ctx, jobID)
	if err != nil || restored.Kind != "multitrack_full_export" || restored.State != jobs.NeedsReview || string(restored.Payload) != "{}" || len(restored.Result) != 0 {
		store.Close()
		t.Fatalf("full render job not safely preserved: %+v %v", restored, err)
	}
	if _, err = store.GetRenderCheckpoint(ctx, jobID); err == nil {
		store.Close()
		t.Fatal("operational render checkpoint survived portable restore")
	}
	if err = store.Close(); err != nil {
		t.Fatal(err)
	}
}
