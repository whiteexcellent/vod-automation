package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strconv"
	"sync"
	"testing"

	"github.com/whiteexcellent/vod-automation/internal/resource"
)

func resourceTestPatch(t *testing.T, raw string) resource.Patch {
	t.Helper()
	p, err := resource.DecodePatch([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func resourceTestSnapshot(t *testing.T, s *Store) resource.Snapshot {
	t.Helper()
	v, err := s.ResourceSnapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func resourceTestFixture() resource.Settings {
	return resource.Settings{
		Profile: "custom", DownloadBytesPerSecond: 131072, UploadBytesPerSecond: 262144,
		Custom:   resource.CustomSettings{Threads: 4, ConcurrentJobs: 2, ProcessPriority: "idle", ProxyHeight: 720},
		Transfer: resource.TransferSettings{DailyBytes: 1234, MonthlyBytes: 5678, TimeZone: "UTC", WindowEnabled: true, StartMinute: 60, EndMinute: 120, BlockMetered: true, LiveBytesPerSecond: 65536},
	}
}

func TestResourceSettingsPatchLegacyCASAndABA(t *testing.T) {
	ctx := context.Background()
	s := testStore(t)
	initial := resourceTestSnapshot(t, s)
	if initial.Settings != resource.Default() || initial.Revision != 0 || !validChannelID(initial.DataID) {
		t.Fatalf("initial: %+v", initial)
	}
	configured := resourceTestFixture()
	// Existing installations have settings but no revision row.
	raw, err := json.Marshal(configured)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, "INSERT INTO settings(key,value) VALUES(?,?)", resourceKey, string(raw)); err != nil {
		t.Fatal(err)
	}
	base := resourceTestSnapshot(t, s)
	if base.Revision != 0 || base.Settings != configured {
		t.Fatalf("legacy: %+v", base)
	}
	got, err := s.PatchResources(ctx, "", resourceTestPatch(t, `{"profile":"eco","download_bytes_per_second":0}`))
	configured.Profile, configured.DownloadBytesPerSecond = "eco", 0
	if err != nil || got.Settings != configured || got.Revision != 1 || got.DataID != base.DataID {
		t.Fatalf("legacy patch: %+v %v", got, err)
	}
	// A stale request must conflict even if the resulting settings would
	// equal current settings. It must never advance or modify the row.
	if _, err = s.PatchResources(ctx, base.DataID, resourceTestPatch(t, `{"expected_revision":0,"profile":"eco"}`)); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale no-op: %v", err)
	}
	if _, err = s.PatchResources(ctx, "", resourceTestPatch(t, `{"expected_revision":1,"profile":"eco"}`)); !errors.Is(err, ErrInvalid) {
		t.Fatalf("missing data ID: %v", err)
	}
	if v := resourceTestSnapshot(t, s); v != got {
		t.Fatalf("conflict mutated settings: %+v", v)
	}
	noOp, err := s.PatchResources(ctx, base.DataID, resourceTestPatch(t, `{"expected_revision":1,"profile":"eco"}`))
	if err != nil || noOp != got {
		t.Fatalf("fresh no-op: %+v %v", noOp, err)
	}
	// The profile shortcut changes only the profile and advances revision.
	tray, err := s.SetResourceProfileSnapshot(ctx, "", "balanced")
	configured.Profile = "balanced"
	if err != nil || tray.Settings != configured || tray.Revision != 2 {
		t.Fatalf("tray: %+v %v", tray, err)
	}
	if _, err = s.SetResourceProfile(ctx, "eco"); err != nil {
		t.Fatal(err)
	}
	aba := resourceTestSnapshot(t, s)
	configured.Profile = "eco"
	if aba.Settings != configured || aba.Revision != 3 {
		t.Fatalf("ABA: %+v", aba)
	}
	if _, err = s.PatchResources(ctx, base.DataID, resourceTestPatch(t, `{"expected_revision":1,"profile":"eco"}`)); !errors.Is(err, ErrConflict) {
		t.Fatalf("ABA stale: %v", err)
	}
	reset, err := s.PatchResources(ctx, base.DataID, resourceTestPatch(t, `{"expected_revision":3,"custom":{"threads":0},"transfer":{"daily_bytes":0,"block_metered":false},"upload_bytes_per_second":0}`))
	configured.Custom.Threads, configured.Transfer.DailyBytes, configured.Transfer.BlockMetered, configured.UploadBytesPerSecond = 0, 0, false, 0
	if err != nil || reset.Settings != configured || reset.Revision != 4 {
		t.Fatalf("explicit reset: %+v %v", reset, err)
	}
	if _, err = s.PatchResources(ctx, base.DataID, resourceTestPatch(t, `{"expected_revision":4,"transfer":{"end_minute":60}}`)); !errors.Is(err, ErrInvalid) {
		t.Fatalf("invalid merged window: %v", err)
	}
	if v := resourceTestSnapshot(t, s); v != reset {
		t.Fatalf("invalid merge mutated row: %+v", v)
	}
}

func TestResourceSettingsPatchIndependentConnections(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "resource.sqlite")
	a, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	b, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	base := resourceTestSnapshot(t, a)
	if err := a.SetResources(ctx, resourceTestFixture()); err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	type outcome struct {
		snapshot resource.Snapshot
		err      error
	}
	var results [2]outcome
	var wg sync.WaitGroup
	modern := resourceTestPatch(t, `{"expected_revision":1,"custom":{"proxy_height":480}}`)
	legacy := resourceTestPatch(t, `{"upload_bytes_per_second":65536}`)
	for i, tc := range []struct {
		s     *Store
		id    string
		patch resource.Patch
	}{{a, base.DataID, modern}, {b, "", legacy}} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			results[i].snapshot, results[i].err = tc.s.PatchResources(ctx, tc.id, tc.patch)
		}()
	}
	close(start)
	wg.Wait()
	if results[1].err != nil {
		t.Fatalf("legacy writer: %v", results[1].err)
	}
	after := resourceTestSnapshot(t, b)
	want := resourceTestFixture()
	want.UploadBytesPerSecond = 65536
	switch {
	case results[0].err == nil:
		want.Custom.ProxyHeight = 480
		if after.Revision != 3 {
			t.Fatalf("two edits: %+v", after)
		}
	case errors.Is(results[0].err, ErrConflict):
		if after.Revision != 2 {
			t.Fatalf("legacy wins: %+v", after)
		}
	default:
		t.Fatalf("modern writer: %v", results[0].err)
	}
	if after.Settings != want || after.DataID != base.DataID {
		t.Fatalf("lost update: %+v want %+v", after, want)
	}
	// Two CAS writers based on the same revision cannot both succeed.
	p1 := resourceTestPatch(t, `{"expected_revision":`+strconv.FormatInt(after.Revision, 10)+`,"profile":"eco"}`)
	p2 := resourceTestPatch(t, `{"expected_revision":`+strconv.FormatInt(after.Revision, 10)+`,"profile":"performance"}`)
	start = make(chan struct{})
	for i, tc := range []struct {
		s     *Store
		patch resource.Patch
	}{{a, p1}, {b, p2}} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			results[i].snapshot, results[i].err = tc.s.PatchResources(ctx, base.DataID, tc.patch)
		}()
	}
	close(start)
	wg.Wait()
	success, conflicts := 0, 0
	var winner resource.Snapshot
	for _, r := range results {
		if r.err == nil {
			success++
			winner = r.snapshot
		} else if errors.Is(r.err, ErrConflict) {
			conflicts++
		} else {
			t.Fatal(r.err)
		}
	}
	if got := resourceTestSnapshot(t, a); success != 1 || conflicts != 1 || got != winner || got.Revision != after.Revision+1 {
		t.Fatalf("CAS: %d successes %d conflicts, %+v", success, conflicts, got)
	}
}

func TestResourceSettingsPatchRestoredIdentity(t *testing.T) {
	ctx := context.Background()
	original := testStore(t)
	before := resourceTestSnapshot(t, original)
	configured := resourceTestFixture()
	if err := original.SetResources(ctx, configured); err != nil {
		t.Fatal(err)
	}
	// Model the sanitized portable restore's explicitly copied settings
	// row. It omits data_id_v1 and resource_revision_v1; real backup/restore
	// archive integration is tested in the backup package.
	restored := testStore(t)
	raw, err := json.Marshal(configured)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := restored.db.ExecContext(ctx, "INSERT INTO settings(key,value) VALUES(?,?)", resourceKey, string(raw)); err != nil {
		t.Fatal(err)
	}
	current := resourceTestSnapshot(t, restored)
	if current.DataID == before.DataID || current.Revision != before.Revision || current.Settings != configured {
		t.Fatalf("restore fixture: %+v", current)
	}
	p := resourceTestPatch(t, `{"expected_revision":0,"profile":"eco"}`)
	if _, err := restored.PatchResources(ctx, before.DataID, p); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale database: %v", err)
	}
	if _, err := restored.SetResourceProfileSnapshot(ctx, before.DataID, "eco"); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale tray: %v", err)
	}
	if got := resourceTestSnapshot(t, restored); got != current {
		t.Fatalf("stale data ID mutated: %+v", got)
	}
	if got, err := restored.PatchResources(ctx, current.DataID, p); err != nil || got.Revision != 1 || got.Profile != "eco" {
		t.Fatalf("new data ID: %+v %v", got, err)
	}
}

func TestResourceSettingsPatchAtomicFailureAndCorruption(t *testing.T) {
	ctx := context.Background()
	s := testStore(t)
	if err := s.SetResources(ctx, resourceTestFixture()); err != nil {
		t.Fatal(err)
	}
	before := resourceTestSnapshot(t, s)
	// An injected SQLite error writing the revision must roll back the
	// earlier settings write in the same transaction.
	if _, err := s.db.ExecContext(ctx, `CREATE TRIGGER fail_resource_revision BEFORE UPDATE ON settings WHEN NEW.key='resource_revision_v1' BEGIN SELECT RAISE(ABORT,'injected failure'); END`); err != nil {
		t.Fatal(err)
	}
	p := resourceTestPatch(t, `{"expected_revision":1,"profile":"eco"}`)
	if _, err := s.PatchResources(ctx, before.DataID, p); err == nil {
		t.Fatal("expected write failure")
	}
	if got := resourceTestSnapshot(t, s); got != before {
		t.Fatalf("partial commit: %+v", got)
	}
	if _, err := s.db.ExecContext(ctx, "DROP TRIGGER fail_resource_revision"); err != nil {
		t.Fatal(err)
	}
	for _, corrupt := range []string{"0", "01", "-1", "1.0", "9007199254740992", "null"} {
		if _, err := s.db.ExecContext(ctx, "UPDATE settings SET value=? WHERE key=?", corrupt, resourceRevisionKey); err != nil {
			t.Fatal(err)
		}
		if _, err := s.ResourceSnapshot(ctx); err == nil {
			t.Fatalf("accepted corrupt revision %q", corrupt)
		}
		if _, err := s.SetResourceProfile(ctx, "eco"); err == nil {
			t.Fatalf("changed with corrupt revision %q", corrupt)
		}
	}
	if _, err := s.db.ExecContext(ctx, "UPDATE settings SET value=? WHERE key=?", strconv.FormatInt(resource.MaxRevision, 10), resourceRevisionKey); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetResourceProfile(ctx, "eco"); !errors.Is(err, ErrConflict) {
		t.Fatalf("revision overflow: %v", err)
	}
	noOp, err := s.SetResourceProfileSnapshot(ctx, "", before.Profile)
	if err != nil || noOp.Revision != resource.MaxRevision || noOp.Settings != before.Settings {
		t.Fatalf("max revision no-op: %+v %v", noOp, err)
	}
	if _, err := s.db.ExecContext(ctx, "UPDATE settings SET value=? WHERE key=?", `{"profile":"eco","profile":"custom"}`, resourceKey); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Resources(ctx); err == nil {
		t.Fatal("accepted corrupt persisted settings")
	}
	if _, err := s.SetResourceProfile(ctx, "eco"); err == nil {
		t.Fatal("changed corrupt persisted settings")
	}
}
