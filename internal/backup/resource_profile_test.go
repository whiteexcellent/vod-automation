package backup

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/whiteexcellent/vod-automation/internal/jobs"
	"github.com/whiteexcellent/vod-automation/internal/resource"
)

const legacyPortableProfile = `{"profile":"eco","download_bytes_per_second":65536,"upload_bytes_per_second":0}`
const completePortableProfile = `{"profile":"custom","download_bytes_per_second":131072,"upload_bytes_per_second":262144,"custom":{"threads":4,"concurrent_jobs":3,"process_priority":"below_normal","proxy_height":720},"transfer":{"daily_bytes":1234567,"monthly_bytes":7654321,"time_zone":"Europe/Istanbul","window_enabled":true,"start_minute":1320,"end_minute":360,"block_metered":true,"live_bytes_per_second":65536}}`

func TestBackupResourceProfileStrictCanonical(t *testing.T) {
	for _, raw := range []string{legacyPortableProfile, completePortableProfile} {
		if got, err := cleanProfile(raw); err != nil || got != raw {
			t.Fatalf("portable profile changed: %v", err)
		}
	}
	for _, tc := range []struct{ name, raw string }{
		{"duplicate", `{"profile":"eco","profile":"balanced"}`},
		{"escaped duplicate", `{"profile":"eco","pro\u0066ile":"balanced"}`},
		{"case alias", `{"Profile":"eco"}`},
		{"null", `{"profile":"eco","custom":null}`},
		{"nested null", `{"profile":"custom","custom":{"threads":null}}`},
		{"nested duplicate", `{"profile":"custom","custom":{"threads":1,"threads":2}}`},
		{"nested unknown", `{"profile":"custom","transfer":{"private_token":"synthetic"}}`},
		{"unknown revision", `{"profile":"eco","revision":1}`},
		{"unknown identity", `{"profile":"eco","data_id":"synthetic"}`},
		{"patch revision", `{"profile":"eco","expected_revision":1}`},
		{"invalid custom", `{"profile":"custom","custom":{"threads":9}}`},
		{"invalid quota", `{"profile":"eco","transfer":{"daily_bytes":-1}}`},
		{"invalid zone", `{"profile":"eco","transfer":{"time_zone":"Local"}}`},
		{"trailing", legacyPortableProfile + ` {}`},
		{"oversize", legacyPortableProfile + strings.Repeat(" ", resource.MaxSettingsJSONBytes)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got, err := cleanProfile(tc.raw); !errors.Is(err, ErrDatabase) || got != "" {
				t.Fatalf("invalid settings accepted: %v", err)
			}
		})
	}
}

func TestBackupResourceProfileRoundTrip(t *testing.T) {
	ctx := context.Background()
	f := makeFixture(t)
	// The source is allowed to be valid noncanonical JSON; the portable
	// archive must contain the exact canonical settings and no local metadata.
	mustExec(t, f.db, "UPDATE settings SET value=? WHERE key='resource_profile_v1'", " \n"+completePortableProfile+"\n")
	mustExec(t, f.db, "INSERT INTO settings(key,value) VALUES('resource_revision_v1','173')")
	var sourceID string
	if err := f.db.QueryRow("SELECT value FROM settings WHERE key='data_id_v1'").Scan(&sourceID); err != nil || len(sourceID) != 32 {
		t.Fatalf("source identity: %v", err)
	}
	want, err := resource.DecodeSettings([]byte(completePortableProfile))
	if err != nil {
		t.Fatal(err)
	}
	key := syntheticBackupKey()
	for _, tc := range []struct {
		name               string
		encrypted, catalog bool
	}{
		{"zip_full", false, false}, {"zip_catalog", false, true},
		{"encrypted_full", true, false}, {"encrypted_catalog", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			archive := filepath.Join(f.root, tc.name+".archive")
			dest := filepath.Join(f.root, tc.name+"-restored")
			var manifest, verified, restored Manifest
			var err error
			switch {
			case tc.encrypted && tc.catalog:
				manifest, err = BackupCatalogEncrypted(ctx, f.data, archive, key)
			case tc.encrypted:
				manifest, err = BackupEncrypted(ctx, f.data, archive, key)
			case tc.catalog:
				manifest, err = BackupCatalog(ctx, f.data, archive)
			default:
				manifest, err = Backup(ctx, f.data, archive)
			}
			if err != nil {
				t.Fatal(err)
			}
			if manifest.Redactions.Settings != 3 {
				t.Fatalf("identity/revision redaction count: %d", manifest.Redactions.Settings)
			}
			if tc.encrypted {
				verified, err = VerifyEncrypted(ctx, archive, key)
			} else {
				verified, err = Verify(ctx, archive)
			}
			if err != nil || !reflect.DeepEqual(verified, manifest) {
				t.Fatalf("verify: %v", err)
			}
			if tc.encrypted {
				restored, err = RestoreEncrypted(ctx, archive, dest, key)
			} else {
				restored, err = Restore(ctx, archive, dest)
			}
			if err != nil || !reflect.DeepEqual(restored, manifest) {
				t.Fatalf("restore: %v", err)
			}
			path := filepath.Join(dest, "studio.sqlite")
			if bytes.Contains(mustRead(t, path), []byte(sourceID)) {
				t.Fatal("source data identity leaked into portable database")
			}
			db, err := openDB(ctx, path, true)
			if err != nil {
				t.Fatal(err)
			}
			var raw string
			var count int
			if err = db.QueryRow("SELECT value FROM settings WHERE key='resource_profile_v1'").Scan(&raw); err != nil || raw != completePortableProfile {
				db.Close()
				t.Fatalf("canonical settings mismatch: %v", err)
			}
			if err = db.QueryRow("SELECT COUNT(*) FROM settings WHERE key NOT IN ('paused','resource_profile_v1')").Scan(&count); err != nil || count != 0 {
				db.Close()
				t.Fatalf("local revision/identity leaked: %d %v", count, err)
			}
			if err = db.Close(); err != nil {
				t.Fatal(err)
			}
			// Opening the restored store creates a new identity with revision zero.
			store, err := jobs.Open(ctx, path)
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			snapshot, err := store.ResourceSnapshot(ctx)
			if err != nil || snapshot.Settings != want || snapshot.Revision != 0 || len(snapshot.DataID) != 32 || snapshot.DataID == sourceID {
				t.Fatalf("resource snapshot after restore: %v", err)
			}
		})
	}
	var sourceRaw, sourceRev string
	if err := f.db.QueryRow("SELECT value FROM settings WHERE key='resource_profile_v1'").Scan(&sourceRaw); err != nil || sourceRaw != " \n"+completePortableProfile+"\n" {
		t.Fatal("source settings changed", err)
	}
	if err := f.db.QueryRow("SELECT value FROM settings WHERE key='resource_revision_v1'").Scan(&sourceRev); err != nil || sourceRev != "173" {
		t.Fatal("source revision changed", err)
	}
}

func TestBackupResourceProfileInvalidSourceAndNoncanonicalRestore(t *testing.T) {
	ctx := context.Background()
	f := makeFixture(t)
	mustExec(t, f.db, "UPDATE settings SET value=? WHERE key='resource_profile_v1'", `{"profile":"eco","revision":42}`)
	if _, err := Backup(ctx, f.data, f.archive); !errors.Is(err, ErrDatabase) {
		t.Fatalf("invalid profile ZIP: %v", err)
	}
	assertEncryptedMissing(t, f.archive)
	enc := filepath.Join(f.root, "bad.vodenc")
	if _, err := BackupEncrypted(ctx, f.data, enc, syntheticBackupKey()); !errors.Is(err, ErrDatabase) {
		t.Fatalf("invalid profile encrypted: %v", err)
	}
	assertEncryptedMissing(t, enc)
	// A historical canonical three-field profile remains valid in an archive.
	mustExec(t, f.db, "UPDATE settings SET value=? WHERE key='resource_profile_v1'", legacyPortableProfile)
	m, err := Backup(ctx, f.data, f.archive)
	if err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(f.root, "restored-legacy")
	if _, err := Restore(ctx, f.archive, dest); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dest, "studio.sqlite")
	if _, err := verifyDB(ctx, path, true, m.Redactions); err != nil {
		t.Fatal("legacy profile verification", err)
	}
	db, err := openDB(ctx, path, false)
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, "UPDATE settings SET value=? WHERE key='resource_profile_v1'", " "+legacyPortableProfile)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := verifyDB(ctx, path, true, m.Redactions); !errors.Is(err, ErrDatabase) {
		t.Fatalf("noncanonical restored profile accepted: %v", err)
	}
}
