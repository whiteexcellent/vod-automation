package backup

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func syntheticBackupKey() []byte {
	// Deterministic fixture only. Never use these bytes in production.
	sum := sha256.Sum256([]byte("synthetic encrypted backup test"))
	return sum[:]
}

func envelopeFixture(t *testing.T, payload, key []byte) []byte {
	t.Helper()
	var out bytes.Buffer
	got, err := sealEnvelope(context.Background(), &out, bytes.NewReader(payload), int64(len(payload)), key)
	if err != nil || got != sha256.Sum256(payload) {
		t.Fatalf("seal: %v", err)
	}
	if int64(out.Len()) != envelopeSize(int64(len(payload))) {
		t.Fatalf("envelope length: %d", out.Len())
	}
	return out.Bytes()
}

func TestEncryptedEnvelopeRecordsAndTamper(t *testing.T) {
	ctx := context.Background()
	key := syntheticBackupKey()
	payload := bytes.Repeat([]byte{0x31}, 2*envelopeChunk+33)
	copy(payload[envelopeChunk:], bytes.Repeat([]byte{0x72}, envelopeChunk))
	copy(payload[2*envelopeChunk:], []byte("terminal partial chunk"))
	raw := envelopeFixture(t, payload, key)
	other := envelopeFixture(t, payload, key)
	if bytes.Equal(raw[8:40], other[8:40]) || bytes.Equal(raw, other) {
		t.Fatal("independent encryption reused salt or ciphertext")
	}
	var recovered bytes.Buffer
	sum, err := openEnvelope(ctx, &recovered, bytes.NewReader(raw), int64(len(raw)), key)
	if err != nil || sum != sha256.Sum256(payload) || !bytes.Equal(payload, recovered.Bytes()) {
		t.Fatalf("multi-chunk round trip: %v", err)
	}
	if bytes.Contains(raw, []byte("terminal partial chunk")) {
		t.Fatal("plaintext found in envelope")
	}
	// Authenticate the terminal record with the right key but a wrong digest.
	// A valid AEAD tag alone must not satisfy the exact ZIP hash contract.
	header := raw[:envelopeHeader]
	aead, err := envelopeCipher(key, header)
	if err != nil {
		t.Fatal(err)
	}
	nonce, aad := envelopeRecord(header, uint64(envelopeRecords(int64(len(payload)))))
	wrongDigest := bytes.Clone(raw)
	copy(wrongDigest[len(raw)-sha256.Size-envelopeTag:], aead.Seal(nil, nonce[:], make([]byte, sha256.Size), aad[:]))
	chunkSpan := envelopeChunk + envelopeTag
	flip := func(offset int) []byte {
		c := bytes.Clone(raw)
		c[offset] ^= 1
		return c
	}
	reorder := bytes.Clone(raw)
	copy(reorder[envelopeHeader:], raw[envelopeHeader+chunkSpan:envelopeHeader+2*chunkSpan])
	copy(reorder[envelopeHeader+chunkSpan:], raw[envelopeHeader:envelopeHeader+chunkSpan])
	splice := bytes.Clone(raw)
	copy(splice[envelopeHeader:envelopeHeader+chunkSpan], other[envelopeHeader:envelopeHeader+chunkSpan])
	oversized := bytes.Clone(raw)
	binary.BigEndian.PutUint64(oversized[40:48], ^uint64(0))
	for _, tc := range []struct {
		name string
		data []byte
	}{
		{"magic", flip(0)}, {"salt", flip(8)}, {"size", flip(47)},
		{"first chunk", flip(envelopeHeader + 9)}, {"second tag", flip(envelopeHeader + 2*chunkSpan - 1)},
		{"terminal tag", flip(len(raw) - 1)}, {"valid tag wrong digest", wrongDigest},
		{"reordered records", reorder}, {"other archive record", splice},
		{"short header", raw[:10]}, {"missing terminal", raw[:len(raw)-48]},
		{"truncated terminal", raw[:len(raw)-1]}, {"appended byte", append(bytes.Clone(raw), 0)},
		{"oversized declared length", oversized},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := openEnvelope(ctx, io.Discard, bytes.NewReader(tc.data), int64(len(tc.data)), key); err == nil {
				t.Fatal("invalid envelope accepted")
			}
		})
	}
	t.Run("wrong key no plaintext", func(t *testing.T) {
		wrongKey := bytes.Clone(key)
		wrongKey[0] ^= 1
		var out bytes.Buffer
		_, err := openEnvelope(ctx, &out, bytes.NewReader(raw), int64(len(raw)), wrongKey)
		if !errors.Is(err, ErrAuthentication) || out.Len() != 0 {
			t.Fatalf("wrong key: %v, output %d", err, out.Len())
		}
	})
	t.Run("length mismatch even if stated physical length unchanged", func(t *testing.T) {
		_, err := openEnvelope(ctx, io.Discard, bytes.NewReader(append(bytes.Clone(raw), 0)), int64(len(raw)), key)
		if !errors.Is(err, ErrAuthentication) {
			t.Fatalf("appended data: %v", err)
		}
	})
}

type envelopeCancelWriter struct {
	cancel context.CancelFunc
	writes int
	at     int
}

func (w *envelopeCancelWriter) Write(p []byte) (int, error) {
	w.writes++
	if w.writes == w.at {
		w.cancel()
	}
	return len(p), nil
}

func TestEncryptedEnvelopeCancellationAndBounds(t *testing.T) {
	key := syntheticBackupKey()
	payload := bytes.Repeat([]byte("synthetic"), envelopeChunk/4)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	writer := &envelopeCancelWriter{cancel: cancel, at: 2}
	if _, err := sealEnvelope(ctx, writer, bytes.NewReader(payload), int64(len(payload)), key); !errors.Is(err, context.Canceled) {
		t.Fatalf("seal cancellation: %v", err)
	}
	raw := envelopeFixture(t, payload, key)
	ctx, cancelRead := context.WithCancel(context.Background())
	defer cancelRead()
	writer = &envelopeCancelWriter{cancel: cancelRead, at: 1}
	if _, err := openEnvelope(ctx, writer, bytes.NewReader(raw), int64(len(raw)), key); !errors.Is(err, context.Canceled) {
		t.Fatalf("open cancellation: %v", err)
	}
	ctx = context.Background()
	for _, size := range []int64{-1, 21, envelopeMaxZIP + 1} {
		if _, err := sealEnvelope(ctx, io.Discard, bytes.NewReader(nil), size, key); !errors.Is(err, ErrLimit) {
			t.Fatalf("invalid size %d: %v", size, err)
		}
	}
	if _, err := sealEnvelope(ctx, io.Discard, bytes.NewReader(payload), int64(len(payload))+1, key); !errors.Is(err, ErrAuthentication) {
		t.Fatalf("short source: %v", err)
	}
	if _, err := sealEnvelope(ctx, io.Discard, bytes.NewReader(payload), int64(len(payload))-1, key); !errors.Is(err, ErrAuthentication) {
		t.Fatalf("long source: %v", err)
	}
	if _, err := sealEnvelope(ctx, io.Discard, bytes.NewReader(payload), int64(len(payload)), key[:31]); !errors.Is(err, ErrBackupKey) {
		t.Fatalf("wrong key length: %v", err)
	}
}

func assertEncryptedMissing(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unexpected publication %s: %v", filepath.Base(path), err)
	}
}

func TestEncryptedBackupFullRestore(t *testing.T) {
	ctx := context.Background()
	key := syntheticBackupKey()
	f := makeFixture(t)
	archive := filepath.Join(f.root, "backup.vodenc")
	if _, err := BackupEncrypted(ctx, f.data, archive, nil); !errors.Is(err, ErrBackupKey) {
		t.Fatalf("missing key: %v", err)
	}
	assertEncryptedMissing(t, archive)
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := BackupEncrypted(canceled, f.data, archive, key); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled backup: %v", err)
	}
	assertEncryptedMissing(t, archive)

	// Retry with fresh state after cancellation. A stale partial file is never
	// treated as a resumable envelope or a completed archive.
	stale := filepath.Join(f.root, ".vod-encrypted-backup-stale.part")
	mustWrite(t, stale, []byte("synthetic interrupted ciphertext"))
	m, err := BackupEncrypted(ctx, f.data, archive, key)
	if err != nil {
		t.Fatal(err)
	}
	raw := mustRead(t, archive)
	if len(raw) < envelopeHeader || string(raw[:8]) != envelopeMagic || bytes.Contains(raw, []byte(secret)) ||
		bytes.Contains(raw, []byte("Preserve this chat text")) || bytes.Contains(raw, f.media[:32]) {
		t.Fatal("encrypted output exposes fixture plaintext or has incorrect magic")
	}
	if !bytes.Equal(mustRead(t, stale), []byte("synthetic interrupted ciphertext")) {
		t.Fatal("retry modified unrelated partial output")
	}
	got, err := VerifyEncrypted(ctx, archive, key)
	if err != nil || !reflect.DeepEqual(got, m) {
		t.Fatalf("verified manifest: %v", err)
	}
	if _, err := Verify(ctx, archive); err == nil {
		t.Fatal("legacy verify accepted encrypted archive")
	}
	if _, err := BackupEncrypted(ctx, f.data, archive, key); !errors.Is(err, ErrExists) || !bytes.Equal(raw, mustRead(t, archive)) {
		t.Fatalf("backup overwrite: %v", err)
	}
	dest := filepath.Join(f.root, "restored")
	wrong := bytes.Clone(key)
	wrong[0] ^= 1
	if _, err := RestoreEncrypted(ctx, archive, dest, wrong); !errors.Is(err, ErrAuthentication) {
		t.Fatalf("wrong key restore: %v", err)
	}
	assertEncryptedMissing(t, dest)
	tampered := bytes.Clone(raw)
	tampered[len(tampered)-1] ^= 1
	bad := filepath.Join(f.root, "tampered.vodenc")
	mustWrite(t, bad, tampered)
	if _, err := RestoreEncrypted(ctx, bad, dest, key); !errors.Is(err, ErrAuthentication) {
		t.Fatalf("tampered restore: %v", err)
	}
	assertEncryptedMissing(t, dest)
	if _, err := RestoreEncrypted(canceled, archive, dest, key); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled restore: %v", err)
	}
	assertEncryptedMissing(t, dest)
	got, err = RestoreEncrypted(ctx, archive, dest, key)
	if err != nil || !reflect.DeepEqual(got, m) {
		t.Fatalf("restore manifest: %v", err)
	}
	for _, e := range m.Files {
		b := mustRead(t, filepath.Join(dest, filepath.FromSlash(e.Path)))
		sum := sha256.Sum256(b)
		if int64(len(b)) != e.Bytes || hex.EncodeToString(sum[:]) != e.SHA256 || bytes.Contains(b, []byte(secret)) {
			t.Fatalf("restored hash or redaction: %s", e.Path)
		}
	}
	if !bytes.Equal(f.media, mustRead(t, filepath.Join(dest, "media", assetFile))) {
		t.Fatal("restored media mismatch")
	}
	db, err := openDB(ctx, filepath.Join(dest, "studio.sqlite"), true)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var paused string
	var accounts, active int
	if err = db.QueryRow("SELECT value FROM settings WHERE key='paused'").Scan(&paused); err != nil || paused != "1" {
		t.Fatalf("restore not paused: %v", err)
	}
	if err = db.QueryRow("SELECT COUNT(*) FROM youtube_accounts").Scan(&accounts); err != nil || accounts != 0 {
		t.Fatalf("restored accounts: %v, %d", err, accounts)
	}
	if err = db.QueryRow("SELECT COUNT(*) FROM jobs WHERE state IN ('queued','running','waiting_space')").Scan(&active); err != nil || active != 0 {
		t.Fatalf("unsafe active restored jobs: %v, %d", err, active)
	}
	if _, err := RestoreEncrypted(ctx, archive, dest, key); !errors.Is(err, ErrExists) {
		t.Fatalf("restore overwrite: %v", err)
	}

	// Even a fully authenticated envelope is not a valid backup unless its
	// inner ZIP passes the legacy integrity and sanitized schema checks.
	invalid := filepath.Join(f.root, "invalid-inner.vodenc")
	mustWrite(t, invalid, envelopeFixture(t, bytes.Repeat([]byte("invalid zip"), 12), key))
	if _, err := VerifyEncrypted(ctx, invalid, key); err == nil {
		t.Fatal("authenticated invalid ZIP accepted")
	}
	invalidDest := filepath.Join(f.root, "invalid-restore")
	if _, err := RestoreEncrypted(ctx, invalid, invalidDest, key); err == nil {
		t.Fatal("authenticated invalid ZIP restored")
	}
	assertEncryptedMissing(t, invalidDest)

	// The encrypted API does not silently accept old unencrypted backups.
	var zipBytes bytes.Buffer
	if _, err := readEnvelopeFile(ctx, archive, &zipBytes, key); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, f.archive, zipBytes.Bytes())
	if old, err := Verify(ctx, f.archive); err != nil || !reflect.DeepEqual(old, m) {
		t.Fatalf("legacy verification compatibility: %v", err)
	}
	if _, err := VerifyEncrypted(ctx, f.archive, key); !errors.Is(err, ErrArchive) {
		t.Fatalf("unexpected plaintext fallback: %v", err)
	}
}

func TestEncryptedBackupCatalogHydration(t *testing.T) {
	ctx := context.Background()
	key := syntheticBackupKey()
	f := makeFixture(t)
	volume := filepath.Join(f.root, "offline-media")
	if err := os.Rename(filepath.Join(f.data, "media"), volume); err != nil {
		t.Fatal(err)
	}
	archive := filepath.Join(f.root, "catalog.vodenc")
	m, err := BackupCatalogEncrypted(ctx, f.data, archive, key)
	if err != nil || m.Policy != catalogPolicy || len(m.ExternalMedia) != 1 {
		t.Fatalf("encrypted catalog: %v", err)
	}
	got, err := VerifyEncrypted(ctx, archive, key)
	if err != nil || !reflect.DeepEqual(got, m) {
		t.Fatalf("catalog verify: %v", err)
	}
	offline := filepath.Join(f.root, "offline-restore")
	if _, err := RestoreEncrypted(ctx, archive, offline, key); err != nil {
		t.Fatal(err)
	}
	files, err := os.ReadDir(filepath.Join(offline, "media"))
	if err != nil || len(files) != 0 {
		t.Fatalf("offline restore media: %v", err)
	}
	dest := filepath.Join(f.root, "hydrated")
	if _, err := RestoreEncryptedWithMedia(ctx, archive, dest, volume, key); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(f.media, mustRead(t, filepath.Join(dest, "media", assetFile))) {
		t.Fatal("hydrated media changed")
	}
	mustWrite(t, filepath.Join(volume, assetFile), bytes.Repeat([]byte{0x23}, len(f.media)))
	bad := filepath.Join(f.root, "wrong-media")
	if _, err := RestoreEncryptedWithMedia(ctx, archive, bad, volume, key); !errors.Is(err, ErrIntegrity) {
		t.Fatalf("wrong external media: %v", err)
	}
	assertEncryptedMissing(t, bad)
}
