package backup

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/chat"
	"github.com/whiteexcellent/vod-automation/internal/instance"
	"github.com/whiteexcellent/vod-automation/internal/jobs"
)

const assetID = "0123456789abcdef0123456789abcdef"
const assetFile = assetID + ".mp4"
const orphanFile = "abcdef0123456789abcdef0123456789.ts"
const secret = "SYNTHETIC_PROVIDER_SECRET_NOT_FOR_BACKUP"

type fixture struct {
	root, data, archive string
	media               []byte
	db                  *sql.DB
}

func mustExec(t *testing.T, db *sql.DB, q string, args ...any) {
	t.Helper()
	if _, err := db.Exec(q, args...); err != nil {
		t.Fatalf("fixture SQL: %v", err)
	}
}
func mustWrite(t *testing.T, p string, b []byte) {
	t.Helper()
	if err := os.WriteFile(p, b, 0600); err != nil {
		t.Fatal(err)
	}
}
func mustMkdir(t *testing.T, p string) {
	t.Helper()
	if err := os.Mkdir(p, 0700); err != nil {
		t.Fatal(err)
	}
}
func mustRead(t *testing.T, p string) []byte {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
func makeFixture(t *testing.T) fixture {
	t.Helper()
	ctx := context.Background()
	root := t.TempDir()
	data := filepath.Join(root, "data")
	mustMkdir(t, data)
	mustMkdir(t, filepath.Join(data, "media"))
	mustMkdir(t, filepath.Join(data, "youtube"))
	studioPath := filepath.Join(data, "studio.sqlite")
	store, err := jobs.Open(ctx, studioPath)
	if err != nil {
		t.Fatal(err)
	}
	if err = store.Close(); err != nil {
		t.Fatal(err)
	}
	cs, err := chat.Open(ctx, filepath.Join(data, "chat.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = cs.Append(ctx, chat.Message{Channel: "synthetic", ID: "message-1", Username: "fixture", Content: "Preserve this chat text", Timestamp: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), Source: "imported"}); err != nil {
		t.Fatal(err)
	}
	if err = cs.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", filepath.ToSlash(studioPath))
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { db.Close() })
	mustExec(t, db, "PRAGMA journal_mode=WAL")
	mustExec(t, db, "PRAGMA wal_autocheckpoint=0")
	payload := `{"url":"https://media.example.test/file?token=` + secret + `","access_token":"` + secret + `"}`
	result := `{"session_url":"https://upload.example.test/resume/` + secret + `"}`
	for i, state := range []string{"queued", "running", "waiting_space", "needs_review", "succeeded", "failed", "canceled"} {
		id := fmt.Sprintf("%032x", i+1)
		mustExec(t, db, `INSERT INTO jobs(id,kind,idem_key,payload,state,progress,attempts,error,result,created_ms,updated_ms,cancel_requested,lease_token,lease_until_ms)
		 VALUES(?,?,?,?,?,20,2,?,?,123,456,1,?,99999)`, id, "youtube_upload", secret+id, payload, state, secret, result, secret)
	}
	mustExec(t, db, "INSERT INTO youtube_accounts VALUES(?,?,?,?)", "account-id", secret, "UCsynthetic", 123)
	mustExec(t, db, "INSERT INTO settings VALUES(?,?)", "operational_secret", secret)
	mustExec(t, db, "INSERT INTO settings VALUES(?,?)", "resource_profile_v1", `{"profile":"eco","download_bytes_per_second":65536,"upload_bytes_per_second":0}`)
	mustExec(t, db, "INSERT INTO projects VALUES(?,?,?,?,?,?)", "project-id", "Preserve project", `{"version":1,"segments":[{"asset_id":"`+assetID+`","start_ms":0,"end_ms":1000}]}`, 3, 123, 456)
	mustExec(t, db, "INSERT INTO channels VALUES(?,?,?,?)", "channel-id", "kick", "synthetic", 123)
	var version int
	if err = db.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		t.Fatal(err)
	}
	if version >= 3 {
		mustExec(t, db, "INSERT INTO workflows(id,channel,source_id,spec,download_job_id,error,created_ms,updated_ms) VALUES(?,?,?,?,?,?,?,?)", "workflow-id", "synthetic", "source-1", payload, fmt.Sprintf("%032x", 1), secret, 123, 456)
	}
	media := bytes.Repeat([]byte("synthetic media bytes "), 3500)
	sum := sha256.Sum256(media)
	mustWrite(t, filepath.Join(data, "media", assetFile), media)
	mustExec(t, db, "INSERT INTO assets VALUES(?,?,?,?,?,?)", assetID, "movie.mp4", assetFile, len(media), hex.EncodeToString(sum[:]), 123)
	mustWrite(t, filepath.Join(data, "media", orphanFile), []byte(secret))
	mustWrite(t, filepath.Join(data, "media", "unknown-"+secret+".log"), []byte(secret))
	mustWrite(t, filepath.Join(data, "youtube", "account.token.dpapi"), []byte(secret))
	mustWrite(t, filepath.Join(data, "server.log"), []byte(secret))
	return fixture{root, data, filepath.Join(root, "backup.zip"), media, db}
}

func legacyQueue(t *testing.T, path string, version int) *sql.DB {
	t.Helper()
	ctx := context.Background()
	db, err := openDB(ctx, path, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	// v1 predates the account table and the portable backup format.
	if err := createSchema(ctx, db, true, max(version, 2)); err != nil {
		t.Fatal(err)
	}
	if version == 1 {
		mustExec(t, db, "DROP TABLE youtube_accounts")
		mustExec(t, db, "PRAGMA user_version=1")
	}
	mustExec(t, db, "PRAGMA journal_mode=WAL")
	mustExec(t, db, "PRAGMA wal_autocheckpoint=0")
	mustExec(t, db, "INSERT INTO settings VALUES('paused','1')")
	mustExec(t, db, "INSERT INTO jobs(id,kind,idem_key,payload,state,created_ms,updated_ms) VALUES(?,'media_probe','old','{}','queued',123,123)", assetID)
	return db
}

func TestUpgradeKeepsVerifiedPreMigrationSnapshot(t *testing.T) {
	for _, version := range []int{1, 2, 3} {
		t.Run(fmt.Sprint(version), func(t *testing.T) {
			ctx := context.Background()
			dir := t.TempDir()
			path := filepath.Join(dir, "studio.sqlite")
			// Keep the writer open so committed WAL pages are present during the snapshot.
			legacyQueue(t, path, version)
			s, err := jobs.Open(ctx, path)
			if err != nil {
				t.Fatal(err)
			}
			j, err := s.Get(ctx, assetID)
			s.Close()
			if err != nil || j.Priority != 0 || j.NotBefore != nil || j.State != jobs.Queued {
				t.Fatalf("upgraded job: %+v, %v", j, err)
			}
			s, err = jobs.Open(ctx, path)
			if err != nil {
				t.Fatal(err)
			}
			s.Close()
			copies, err := filepath.Glob(filepath.Join(dir, "before-schema-*", "studio.sqlite"))
			if err != nil || len(copies) != 1 {
				t.Fatalf("snapshots %v, %v", copies, err)
			}
			copyDB, err := openDB(ctx, copies[0], true)
			if err != nil {
				t.Fatal(err)
			}
			defer copyDB.Close()
			var original, count int
			if err := copyDB.QueryRow("PRAGMA user_version").Scan(&original); err != nil || original != version {
				t.Fatalf("previous schema %d, %v", original, err)
			}
			if err := copyDB.QueryRow("SELECT count(*) FROM jobs WHERE id=? AND state='queued'", assetID).Scan(&count); err != nil || count != 1 {
				t.Fatalf("original job: %d, %v", count, err)
			}
		})
	}
}

func TestFailedScheduleMigrationRollsBack(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "studio.sqlite")
	db := legacyQueue(t, path, 3)
	// Fail index creation after both ALTER TABLE statements have run.
	mustExec(t, db, "CREATE INDEX jobs_dispatch ON jobs(state)")
	if store, err := jobs.Open(ctx, path); err == nil {
		store.Close()
		t.Fatal("expected schema migration to fail")
	}
	var version, added, count int
	if err := db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != 3 {
		t.Fatalf("version after rollback %d: %v", version, err)
	}
	if err := db.QueryRow("SELECT count(*) FROM pragma_table_info('jobs') WHERE name IN ('priority','not_before_ms')").Scan(&added); err != nil || added != 0 {
		t.Fatalf("partially migrated columns %d: %v", added, err)
	}
	if err := db.QueryRow("SELECT count(*) FROM jobs WHERE id=? AND state='queued' AND idem_key='old'", assetID).Scan(&count); err != nil || count != 1 {
		t.Fatalf("job after rollback %d: %v", count, err)
	}
	mustExec(t, db, "DROP INDEX jobs_dispatch")
	s, err := jobs.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if j, err := s.Get(ctx, assetID); err != nil || j.Priority != 0 || j.NotBefore != nil {
		t.Fatalf("retried migration: %+v, %v", j, err)
	}
}

func TestLegacyQueueArchiveRestoresIntoCurrentCore(t *testing.T) {
	for _, version := range []int{2, 3} {
		t.Run(fmt.Sprint(version), func(t *testing.T) {
			ctx := context.Background()
			root := t.TempDir()
			data := filepath.Join(root, "old")
			mustMkdir(t, data)
			mustMkdir(t, filepath.Join(data, "media"))
			db := legacyQueue(t, filepath.Join(data, "studio.sqlite"), version)
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			archive := filepath.Join(root, "old.zip")
			if _, err := Backup(ctx, data, archive); err != nil {
				t.Fatal(err)
			}
			dest := filepath.Join(root, "restored")
			if _, err := Restore(ctx, archive, dest); err != nil {
				t.Fatal(err)
			}
			s, err := jobs.Open(ctx, filepath.Join(dest, "studio.sqlite"))
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			j, err := s.Get(ctx, assetID)
			if err != nil || j.State != jobs.NeedsReview || j.Priority != 0 || j.NotBefore != nil {
				t.Fatalf("restored job %+v: %v", j, err)
			}
			if paused, err := s.Paused(ctx); err != nil || !paused {
				t.Fatalf("restored pause %t: %v", paused, err)
			}
		})
	}
}

func TestBackupVerifyRestoreWALAndRedaction(t *testing.T) {
	ctx := context.Background()
	f := makeFixture(t)
	mustExec(t, f.db, "UPDATE jobs SET priority=1,not_before_ms=1893456000000")
	studio := filepath.Join(f.data, "studio.sqlite")
	wal := studio + "-wal"
	baseBytes := mustRead(t, studio)
	walBytes := mustRead(t, wal)
	if len(walBytes) == 0 {
		t.Fatal("fixture missing WAL")
	}
	m, err := Backup(ctx, f.data, f.archive)
	if err != nil {
		t.Fatalf("backup: %v", err)
	}
	if len(m.Files) != 3 || m.Redactions.Jobs != 7 || m.Redactions.NeedsReview != 4 || m.Redactions.Accounts != 1 || m.Redactions.Settings != 2 ||
		!reflect.DeepEqual(m.Orphans.CanonicalNames, []string{orphanFile}) || m.Orphans.OtherEntries != 1 {
		t.Fatalf("wrong manifest %+v", m)
	}
	var version int
	if err = f.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		t.Fatal(err)
	}
	if version >= 3 && m.Redactions.Workflows != 1 {
		t.Fatalf("workflow omitted count %+v", m.Redactions)
	}
	if !bytes.Equal(baseBytes, mustRead(t, studio)) || !bytes.Equal(walBytes, mustRead(t, wal)) {
		t.Fatal("source database or WAL changed")
	}
	if bytes.Contains(mustRead(t, f.archive), []byte(secret)) {
		t.Fatal("provider secret leaked in archive")
	}
	got, err := Verify(ctx, f.archive)
	if err != nil || !reflect.DeepEqual(m, got) {
		t.Fatalf("verify: %v %+v", err, got)
	}
	dest := filepath.Join(f.root, "restored")
	got, err = Restore(ctx, f.archive, dest)
	if err != nil || !reflect.DeepEqual(m, got) {
		t.Fatalf("restore: %v %+v", err, got)
	}
	for _, e := range m.Files {
		data := mustRead(t, filepath.Join(dest, filepath.FromSlash(e.Path)))
		sum := sha256.Sum256(data)
		if int64(len(data)) != e.Bytes || hex.EncodeToString(sum[:]) != e.SHA256 {
			t.Fatalf("restore mismatch %s", e.Path)
		}
	}
	if !bytes.Equal(mustRead(t, filepath.Join(dest, "media", assetFile)), f.media) {
		t.Fatal("media changed")
	}
	for _, p := range []string{"youtube", "core.lock", "server.log", "studio.sqlite-wal", "studio.sqlite-shm", filepath.Join("media", orphanFile), filepath.Join("media", "unknown-"+secret+".log")} {
		if _, err = os.Lstat(filepath.Join(dest, p)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("unexpected restored file %s: %v", p, err)
		}
	}
	db, err := openDB(ctx, filepath.Join(dest, "studio.sqlite"), true)
	if err != nil {
		t.Fatal(err)
	}
	var state, payload, paused, profileJSON, project string
	var accounts int
	var priority int
	var notBefore int64
	if err = db.QueryRow("SELECT priority,not_before_ms FROM jobs WHERE id=?", fmt.Sprintf("%032x", 2)).Scan(&priority, &notBefore); err != nil || priority != 1 || notBefore != 1893456000000 {
		t.Fatalf("restored schedule %d %d: %v", priority, notBefore, err)
	}
	if err = db.QueryRow("SELECT state,payload FROM jobs WHERE id=?", fmt.Sprintf("%032x", 2)).Scan(&state, &payload); err != nil || state != "needs_review" || payload != "{}" {
		t.Fatalf("unsafe restored running job %q %q %v", state, payload, err)
	}
	if err = db.QueryRow("SELECT value FROM settings WHERE key='paused'").Scan(&paused); err != nil || paused != "1" {
		t.Fatalf("not paused %v", err)
	}
	if err = db.QueryRow("SELECT value FROM settings WHERE key='resource_profile_v1'").Scan(&profileJSON); err != nil || !strings.Contains(profileJSON, "\"profile\":\"eco\"") {
		t.Fatalf("resource settings lost %v", err)
	}
	if err = db.QueryRow("SELECT COUNT(*) FROM youtube_accounts").Scan(&accounts); err != nil || accounts != 0 {
		t.Fatalf("accounts restored %d %v", accounts, err)
	}
	if err = db.QueryRow("SELECT document FROM projects").Scan(&project); err != nil || !strings.Contains(project, assetID) {
		t.Fatalf("project not preserved %v", err)
	}
	db.Close()
	db, err = openDB(ctx, filepath.Join(dest, "chat.sqlite"), true)
	if err != nil {
		t.Fatal(err)
	}
	var text string
	if err = db.QueryRow("SELECT content FROM messages").Scan(&text); err != nil || text != "Preserve this chat text" {
		t.Fatalf("chat not preserved %q %v", text, err)
	}
	db.Close()
	// The real current Core storage layer accepts the restored databases.
	restored, err := jobs.Open(ctx, filepath.Join(dest, "studio.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer restored.Close()
	var sourceID string
	if err = f.db.QueryRow("SELECT value FROM settings WHERE key='data_id_v1'").Scan(&sourceID); err != nil {
		t.Fatal(err)
	}
	if restoredID, e := restored.DataID(ctx); e != nil || len(restoredID) != 32 || restoredID == sourceID {
		t.Fatalf("restored database identity: %q %v", restoredID, e)
	}
	if _, err = restored.Claim(ctx, time.Minute); !errors.Is(err, jobs.ErrNotFound) {
		t.Fatalf("restored queue was claimable: %v", err)
	}
	chatStore, err := chat.Open(ctx, filepath.Join(dest, "chat.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	chatStore.Close()
}

func TestSignedStreamEvidenceBackupRestore(t *testing.T) {
	ctx := context.Background()
	f := makeFixture(t)
	archive, err := chat.Open(ctx, filepath.Join(f.data, "chat.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	start := time.Date(2026, 1, 1, 10, 0, 0, 123456789, time.UTC)
	end := start.Add(time.Hour)
	s := chat.Stream{Channel: "synthetic", BroadcasterID: "12345", Title: "Fixture", StartedAt: start, EndedAt: &end, EndSource: "signed_webhook", LastObserved: end}
	if err = archive.ObserveStream(ctx, s, false, "exact-end-1"); err != nil {
		t.Fatal(err)
	}
	if _, err = archive.MatchCompletedStream(ctx, s.Channel, s.BroadcasterID, start, end); err != nil {
		t.Fatal(err)
	}
	if err = archive.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err = Backup(ctx, f.data, f.archive); err != nil {
		t.Fatal(err)
	}
	if _, err = Verify(ctx, f.archive); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(f.root, "restored-signed")
	if _, err = Restore(ctx, f.archive, dest); err != nil {
		t.Fatal(err)
	}
	restored, err := chat.Open(ctx, filepath.Join(dest, "chat.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer restored.Close()
	if _, err = restored.MatchCompletedStream(ctx, s.Channel, s.BroadcasterID, start, end); err != nil {
		t.Fatal(err)
	}
	if _, err = restored.MatchCompletedStream(ctx, s.Channel, s.BroadcasterID, start.Truncate(time.Millisecond), end); !errors.Is(err, chat.ErrConflict) {
		t.Fatalf("rounded interval accepted: %v", err)
	}
}

func TestCatalogBackupWithOfflineMedia(t *testing.T) {
	ctx := context.Background()
	f := makeFixture(t)
	// Simulate an archive volume being offline. A full backup still requires every asset.
	if err := os.Rename(filepath.Join(f.data, "media"), filepath.Join(f.root, "offline-media")); err != nil {
		t.Fatal(err)
	}
	if _, err := Backup(ctx, f.data, f.archive); !errors.Is(err, ErrIntegrity) {
		t.Fatalf("full backup with missing media: %v", err)
	}
	m, err := BackupCatalog(ctx, f.data, f.archive)
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(f.media)
	want := Entry{Path: "media/" + assetFile, Bytes: int64(len(f.media)), SHA256: hex.EncodeToString(digest[:])}
	if m.Policy != catalogPolicy || len(m.Files) != 2 || len(m.ExternalMedia) != 1 || m.ExternalMedia[0] != want {
		t.Fatalf("unexpected manifest: %+v", m)
	}
	dest := filepath.Join(f.root, "restore")
	restored, err := Restore(ctx, f.archive, dest)
	if err != nil || len(restored.ExternalMedia) != 1 || restored.ExternalMedia[0] != want {
		t.Fatalf("restore: %+v, %v", restored, err)
	}
	if files, err := os.ReadDir(filepath.Join(dest, "media")); err != nil || len(files) != 0 {
		t.Fatalf("unexpected restored media: %v, %v", files, err)
	}
	volume := filepath.Join(f.root, "offline-media")
	hydrated := filepath.Join(f.root, "with-media")
	if _, err := RestoreWithMedia(ctx, f.archive, hydrated, volume); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(mustRead(t, filepath.Join(hydrated, "media", assetFile)), f.media) {
		t.Fatal("external media bytes changed")
	}
	mustWrite(t, filepath.Join(volume, assetFile), bytes.Repeat([]byte{'x'}, len(f.media)))
	broken := filepath.Join(f.root, "wrong-media")
	if _, err := RestoreWithMedia(ctx, f.archive, broken, volume); !errors.Is(err, ErrIntegrity) {
		t.Fatalf("changed external media: %v", err)
	}
	if _, err := os.Stat(broken); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("incomplete restore published: %v", err)
	}
	items := readItems(t, f.archive)
	for i := range items {
		if items[i].name == "manifest.json" {
			m.ExternalMedia[0].Bytes++
			items[i].body, err = json.Marshal(m)
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	bad := filepath.Join(f.root, "altered.zip")
	writeItems(t, bad, items)
	if _, err := Verify(ctx, bad); !errors.Is(err, ErrIntegrity) {
		t.Fatalf("mismatched catalog entry: %v", err)
	}
}

func TestLockedSourceAndNoOverwrite(t *testing.T) {
	f := makeFixture(t)
	ctx := context.Background()
	lock, err := instance.Acquire(f.data)
	if err != nil {
		t.Fatal(err)
	}
	_, err = Backup(ctx, f.data, f.archive)
	if !errors.Is(err, instance.ErrLocked) {
		t.Fatalf("locked source: %v", err)
	}
	lock.Close()
	if _, err = os.Lstat(f.archive); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unexpected backup: %v", err)
	}
	mustWrite(t, f.archive, []byte("existing"))
	if _, err = Backup(ctx, f.data, f.archive); !errors.Is(err, ErrExists) {
		t.Fatalf("backup overwrite: %v", err)
	}
	if string(mustRead(t, f.archive)) != "existing" {
		t.Fatal("archive replaced")
	}
	dest := filepath.Join(f.root, "existing")
	mustMkdir(t, dest)
	mustWrite(t, filepath.Join(dest, "sentinel"), []byte("keep"))
	if _, err = Restore(ctx, f.archive, dest); !errors.Is(err, ErrExists) {
		t.Fatalf("restore overwrite: %v", err)
	}
	if string(mustRead(t, filepath.Join(dest, "sentinel"))) != "keep" {
		t.Fatal("restore modified existing directory")
	}
	stage := filepath.Join(f.root, "stage")
	mustMkdir(t, stage)
	if err = publishNoReplace(stage, dest); err == nil {
		t.Fatal("native publication replaced directory")
	}
	empty := filepath.Join(f.root, "empty")
	mustMkdir(t, empty)
	if err = publishNoReplace(stage, empty); err == nil {
		t.Fatal("native publication replaced empty directory")
	}
}

func TestMissingDatabaseAndOptionalChat(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	data := filepath.Join(root, "data")
	mustMkdir(t, data)
	archive := filepath.Join(root, "backup.zip")
	if _, err := Backup(ctx, data, archive); err == nil {
		t.Fatal("missing studio accepted")
	}
	if _, err := os.Stat(filepath.Join(data, "studio.sqlite")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("source studio created")
	}
	// A schema-v2 source remains supported, even after Core moves to v3.
	db, err := openDB(ctx, filepath.Join(data, "studio.sqlite"), false)
	if err != nil {
		t.Fatal(err)
	}
	if err = createSchema(ctx, db, true, 2); err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, "INSERT INTO settings VALUES('paused','0')")
	db.Close()
	m, err := Backup(ctx, data, archive)
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Files) != 1 || m.Files[0].Path != "studio.sqlite" {
		t.Fatalf("unexpected files %+v", m.Files)
	}
	if _, err = os.Stat(filepath.Join(data, "chat.sqlite")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("source chat created")
	}
	dest := filepath.Join(root, "restore")
	if _, err = Restore(ctx, archive, dest); err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(filepath.Join(dest, "chat.sqlite")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("restore invented absent chat DB")
	}
}

func TestTamperedMediaAndHardlinkFail(t *testing.T) {
	for _, name := range []string{"digest", "missing", "hardlink"} {
		t.Run(name, func(t *testing.T) {
			f := makeFixture(t)
			p := filepath.Join(f.data, "media", assetFile)
			switch name {
			case "digest":
				b := append([]byte{}, f.media...)
				b[0] ^= 1
				mustWrite(t, p, b)
			case "missing":
				if err := os.Remove(p); err != nil {
					t.Fatal(err)
				}
			case "hardlink":
				other := filepath.Join(f.root, "other.mp4")
				mustWrite(t, other, f.media)
				if err := os.Remove(p); err != nil {
					t.Fatal(err)
				}
				if err := os.Link(other, p); err != nil {
					t.Skipf("hardlinks unavailable: %v", err)
				}
			}
			if _, err := Backup(context.Background(), f.data, f.archive); err == nil {
				t.Fatal("invalid asset accepted")
			}
			if _, err := os.Stat(f.archive); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("bad archive published")
			}
		})
	}
}

func TestLegacyPathAndAliases(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	legacy := filepath.Join(root, ".legacy-local")
	mustMkdir(t, legacy)
	if _, err := Backup(ctx, legacy, filepath.Join(root, "backup.zip")); !errors.Is(err, ErrPath) {
		t.Fatalf("direct legacy: %v", err)
	}
	if _, err := Restore(ctx, filepath.Join(root, "not-present.zip"), filepath.Join(legacy, "new")); !errors.Is(err, ErrPath) {
		t.Fatalf("legacy restore: %v", err)
	}
	alias := filepath.Join(root, "safe-looking-alias")
	err := os.Symlink(legacy, alias)
	if err != nil && runtime.GOOS == "windows" {
		_, err = exec.Command("cmd.exe", "/d", "/c", "mklink", "/J", alias, legacy).CombinedOutput()
	}
	if err != nil {
		t.Skipf("filesystem alias unavailable: %v", err)
	}
	if _, err = Backup(ctx, alias, filepath.Join(root, "backup.zip")); !errors.Is(err, ErrPath) {
		t.Fatalf("legacy alias: %v", err)
	}
	if _, err = Restore(ctx, filepath.Join(root, "not-present.zip"), filepath.Join(alias, "new")); !errors.Is(err, ErrPath) {
		t.Fatalf("legacy alias restore: %v", err)
	}
	if _, err = os.Stat(filepath.Join(legacy, "core.lock")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("legacy directory was touched")
	}
}

type zipItem struct {
	name   string
	body   []byte
	mode   os.FileMode
	method uint16
}

func readItems(t *testing.T, p string) []zipItem {
	t.Helper()
	r, err := zip.OpenReader(p)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	out := []zipItem{}
	for _, z := range r.File {
		f, err := z.Open()
		if err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(f)
		f.Close()
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, zipItem{z.Name, b, z.Mode(), z.Method})
	}
	return out
}
func writeItems(t *testing.T, p string, items []zipItem) {
	t.Helper()
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	w := zip.NewWriter(f)
	for _, it := range items {
		h := &zip.FileHeader{Name: it.name, Method: it.method}
		h.SetMode(it.mode)
		z, err := w.CreateHeader(h)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = z.Write(it.body); err != nil {
			t.Fatal(err)
		}
	}
	if err = w.Close(); err != nil {
		t.Fatal(err)
	}
}
func TestRejectMaliciousAndCorruptZIP(t *testing.T) {
	f := makeFixture(t)
	ctx := context.Background()
	if _, err := Backup(ctx, f.data, f.archive); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"traversal", "symlink", "duplicate", "unexpected-secret-file", "compressed", "checksum", "manifest-duplicate", "huge", "truncated", "crc", "unsafe-db", "unsafe-db-checkpoint", "unsafe-db-account", "wrong-local-name"} {
		t.Run(name, func(t *testing.T) {
			p := filepath.Join(f.root, name+".zip")
			items := readItems(t, f.archive)
			switch name {
			case "traversal":
				items = append(items, zipItem{"../escape", []byte("bad"), 0600, zip.Store})
			case "symlink":
				for i := range items {
					if strings.HasPrefix(items[i].name, "media/") {
						items[i].mode = os.ModeSymlink | 0600
					}
				}
			case "duplicate":
				items = append(items, items[0])
			case "unexpected-secret-file":
				items = append(items, zipItem{"youtube/token", []byte(secret), 0600, zip.Store})
			case "compressed":
				items[0].method = zip.Deflate
			case "checksum":
				for i := range items {
					if strings.HasPrefix(items[i].name, "media/") {
						items[i].body[0] ^= 1
					}
				}
			case "manifest-duplicate":
				for i := range items {
					if items[i].name == "manifest.json" {
						items[i].body = append([]byte(`{"version":1,`), items[i].body[1:]...)
					}
				}
			case "unsafe-db", "unsafe-db-checkpoint", "unsafe-db-account":
				for i := range items {
					if items[i].name != "studio.sqlite" {
						continue
					}
					path := filepath.Join(f.root, "unsafe.sqlite")
					mustWrite(t, path, items[i].body)
					db, err := openDB(ctx, path, false)
					if err != nil {
						t.Fatal(err)
					}
					switch name {
					case "unsafe-db":
						mustExec(t, db, "UPDATE settings SET value='0' WHERE key='paused'")
					case "unsafe-db-checkpoint":
						mustExec(t, db, "UPDATE jobs SET result=? WHERE id=?", "{\"session_url\":\"https://synthetic.example.test/"+secret+"\"}", fmt.Sprintf("%032x", 2))
					case "unsafe-db-account":
						mustExec(t, db, "INSERT INTO youtube_accounts VALUES(?,?,?,?)", "synthetic-account", secret, "UCsynthetic", 123)
					}
					db.Close()
					items[i].body = mustRead(t, path)
					sum := sha256.Sum256(items[i].body)
					for j := range items {
						if items[j].name == "manifest.json" {
							var m Manifest
							if err = json.Unmarshal(items[j].body, &m); err != nil {
								t.Fatal(err)
							}
							for k := range m.Files {
								if m.Files[k].Path == "studio.sqlite" {
									m.Files[k].Bytes = int64(len(items[i].body))
									m.Files[k].SHA256 = hex.EncodeToString(sum[:])
								}
							}
							items[j].body, err = json.Marshal(m)
							if err != nil {
								t.Fatal(err)
							}
						}
					}
				}
			case "huge", "truncated", "crc", "wrong-local-name":
				b := mustRead(t, f.archive)
				switch name {
				case "huge":
					i := bytes.LastIndex(b, []byte{0x50, 0x4b, 0x01, 0x02})
					if i < 0 {
						t.Fatal("missing central directory")
					}
					for j := 20; j < 28; j++ {
						b[i+j] = 0xff
					}
				case "truncated":
					b = b[:len(b)-11]
				case "crc":
					i := bytes.Index(b, f.media[:100])
					if i < 0 {
						t.Fatal("missing media")
					}
					b[i] ^= 1
				case "wrong-local-name":
					i := bytes.Index(b, []byte("studio.sqlite"))
					if i < 0 {
						t.Fatal("missing local filename")
					}
					b[i] = 'X'
				}
				mustWrite(t, p, b)
			}
			if name != "huge" && name != "truncated" && name != "crc" && name != "wrong-local-name" {
				writeItems(t, p, items)
			}
			if _, err := Verify(ctx, p); err == nil {
				t.Fatal("invalid archive verified")
			}
			dest := filepath.Join(f.root, "restore-"+name)
			if _, err := Restore(ctx, p, dest); err == nil {
				t.Fatal("invalid archive restored")
			}
			if _, err := os.Stat(dest); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("failed restore published destination")
			}
		})
	}
}

func TestUnknownSchemaAndCancelledOperation(t *testing.T) {
	f := makeFixture(t)
	ctx := context.Background()
	mustExec(t, f.db, "CREATE TABLE unknown_secret(value TEXT)")
	mustExec(t, f.db, "INSERT INTO unknown_secret VALUES(?)", secret)
	if _, err := Backup(ctx, f.data, f.archive); !errors.Is(err, ErrDatabase) {
		t.Fatalf("unknown schema: %v", err)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := Backup(cancelled, f.data, f.archive); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled backup: %v", err)
	}
	if _, err := os.Stat(f.archive); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("bad archive published")
	}
}
