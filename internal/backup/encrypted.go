package backup

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"path/filepath"
)

var (
	ErrBackupKey      = errors.New("encrypted backup requires a 32-byte random key")
	ErrAuthentication = errors.New("encrypted backup authentication failed")
)

const (
	envelopeMagic  = "VODENC01"
	envelopeHeader = 48 // magic (8), salt (32), plaintext size (8)
	envelopeChunk  = 1 << 20
	envelopeTag    = 16
	envelopeMaxZIP = maxTotalBytes + maxManifestBytes + 64*1024*1024
	envelopeInfo   = "vod-automation/backup-envelope/v1"
)

// BackupEncrypted creates a verified, sanitized full archive and publishes
// only its encrypted envelope. The key must be 32 bytes of caller-managed
// high-entropy key material, not a password. Private scratch ZIP and database
// copies may survive a process crash; see docs/BACKUP-SCHEDULE.md.
func BackupEncrypted(ctx context.Context, dataDir, archivePath string, key []byte) (Manifest, error) {
	return backupEncrypted(ctx, dataDir, archivePath, key, true)
}

// BackupCatalogEncrypted is the encrypted form of BackupCatalog.
func BackupCatalogEncrypted(ctx context.Context, dataDir, archivePath string, key []byte) (Manifest, error) {
	return backupEncrypted(ctx, dataDir, archivePath, key, false)
}

func checkEncryptedArgs(ctx context.Context, key []byte) error {
	if ctx == nil {
		return ErrPath
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(key) != 32 {
		return ErrBackupKey
	}
	return nil
}

func backupEncrypted(ctx context.Context, dataDir, archivePath string, key []byte, includeMedia bool) (Manifest, error) {
	return backupEncryptedWithSchedule(ctx, dataDir, archivePath, key, includeMedia, nil)
}

func backupEncryptedWithSchedule(ctx context.Context, dataDir, archivePath string, key []byte, includeMedia bool, schedule *scheduledBackup) (Manifest, error) {
	var zero Manifest
	if err := checkEncryptedArgs(ctx, key); err != nil {
		return zero, err
	}
	var ownedKey [32]byte
	copy(ownedKey[:], key)
	defer clear(ownedKey[:])
	data, err := existingPath(dataDir, true)
	if err != nil {
		return zero, err
	}
	dest, err := absentPath(archivePath)
	if err != nil {
		return zero, err
	}
	if inside(data, dest) {
		return zero, ErrPath
	}
	var identity *snapshotIdentity
	if schedule != nil {
		if !schedule.valid(dataDir, archivePath, includeMedia) || !samePath(data, dataDir) || !samePath(dest, archivePath) || filepath.Base(dest) != filepath.Base(archivePath) {
			return zero, ErrPath
		}
		if schedule.sourceLock == nil {
			lock, e := acquireBackupLock(data)
			if e != nil {
				return zero, e
			}
			defer lock.Close() // scheduled source fence extends through final publication
		}
		identity = &snapshotIdentity{expected: schedule.occurrence.DataID}
	}
	stage, err := privateTemp()
	if err != nil {
		return zero, err
	}
	defer os.RemoveAll(stage)
	if inside(data, stage) {
		return zero, ErrPath
	}
	plain := filepath.Join(stage, "sanitized.zip")
	var m Manifest
	if schedule == nil {
		m, err = backup(ctx, data, plain, includeMedia)
	} else {
		m, err = backupLocked(ctx, data, plain, includeMedia, identity)
	}
	if err != nil {
		return zero, encryptedContextError(ctx, err)
	}
	src, err := openRegular(plain)
	if err != nil {
		return zero, err
	}
	defer src.Close()
	st, err := src.Stat()
	if err != nil {
		return zero, err
	}
	tmp, err := os.CreateTemp(filepath.Dir(dest), ".vod-encrypted-backup-*.part")
	if err != nil {
		return zero, err
	}
	tmpInfo, err := tmp.Stat()
	if err != nil {
		tmp.Close()
		return zero, err
	}
	defer cleanupOwnedPath(tmp.Name(), tmpInfo, false)
	defer tmp.Close()
	sum, err := sealEnvelope(ctx, tmp, src, st.Size(), ownedKey[:])
	if err != nil {
		return zero, err
	}
	if identity != nil && sum != identity.verifiedZIP {
		return zero, ErrIntegrity
	}
	if err = tmp.Sync(); err != nil {
		return zero, err
	}
	if err = tmp.Close(); err != nil {
		return zero, err
	}
	// Re-read the completed ciphertext before publishing. No verification
	// shortcut: every chunk and the terminal digest must authenticate.
	var checked [sha256.Size]byte
	var proofInfo os.FileInfo
	if schedule == nil {
		checked, err = readEnvelopeFile(ctx, tmp.Name(), io.Discard, ownedKey[:])
	} else {
		var receipt scheduledReceipt
		checked, receipt, proofInfo, err = readScheduledProof(ctx, tmp.Name(), io.Discard, ownedKey[:], schedule.occurrence, identity.observed, m)
		if err == nil && checked == sum {
			// The durable receipt is a hard gate. A failure (even an
			// ambiguous commit) cannot publish the ciphertext.
			err = schedule.prepare(ctx, receipt)
			if err == nil {
				schedule.receipt = receipt
			}
		}
	}
	if err != nil {
		return zero, err
	}
	if checked != sum {
		return zero, ErrIntegrity
	}
	if schedule != nil {
		// The receipt callback may take time. Recheck the exact staged bytes
		// after its durable commit, before allowing the final name to exist.
		if err = checkPreparedCiphertext(ctx, tmp.Name(), schedule.receipt, proofInfo); err != nil {
			return zero, err
		}
	}
	if err = ctx.Err(); err != nil {
		return zero, err
	}
	if schedule == nil {
		err = publishNoReplace(tmp.Name(), dest)
	} else {
		err = publishScheduledNoReplace(tmp.Name(), dest)
	}
	if err != nil {
		if schedule == nil {
			if _, e := os.Lstat(dest); e == nil {
				return zero, ErrExists
			}
		}
		return zero, err
	}
	if schedule != nil {
		// Recheck final bytes (no extra plaintext scratch) before acknowledging
		// verified completion. Any uncertainty preserves the prepared receipt.
		if err = checkPreparedCiphertext(ctx, dest, schedule.receipt, proofInfo); err != nil {
			return zero, err
		}
	}
	return m, nil
}

// VerifyEncrypted authenticates the complete envelope and verifies the inner
// ZIP manifest, SQLite catalog and every media hash. It never tries legacy ZIP
// decoding when the encrypted format is absent or authentication fails.
func VerifyEncrypted(ctx context.Context, archivePath string, key []byte) (Manifest, error) {
	return withEncryptedZIP(ctx, archivePath, key, func(path string) (Manifest, error) {
		return Verify(ctx, path)
	})
}

// RestoreEncrypted restores into an explicitly chosen, absent directory.
func RestoreEncrypted(ctx context.Context, archivePath, dataDir string, key []byte) (Manifest, error) {
	return RestoreEncryptedWithMedia(ctx, archivePath, dataDir, "", key)
}

// RestoreEncryptedWithMedia optionally hydrates a catalog-only archive from
// a separate verified media directory. The full envelope authenticates before
// any restore publication. Existing restore safety and pause policy apply.
func RestoreEncryptedWithMedia(ctx context.Context, archivePath, dataDir, mediaDir string, key []byte) (Manifest, error) {
	if err := checkEncryptedArgs(ctx, key); err != nil {
		return Manifest{}, err
	}
	dest, err := absentPath(dataDir)
	if err != nil {
		return Manifest{}, err
	}
	return withEncryptedZIP(ctx, archivePath, key, func(path string) (Manifest, error) {
		return RestoreWithMedia(ctx, path, dest, mediaDir)
	})
}

func encryptedContextError(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

func withEncryptedZIP(ctx context.Context, archivePath string, key []byte, use func(string) (Manifest, error)) (Manifest, error) {
	var zero Manifest
	if err := checkEncryptedArgs(ctx, key); err != nil {
		return zero, err
	}
	var ownedKey [32]byte
	copy(ownedKey[:], key)
	defer clear(ownedKey[:])
	archive, err := existingPath(archivePath, false)
	if err != nil {
		return zero, err
	}
	stage, err := privateTemp()
	if err != nil {
		return zero, err
	}
	defer os.RemoveAll(stage)
	plain := filepath.Join(stage, "sanitized.zip")
	f, err := os.OpenFile(plain, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return zero, err
	}
	defer f.Close()
	if _, err = readEnvelopeFile(ctx, archive, f, ownedKey[:]); err != nil {
		return zero, err
	}
	if err = f.Close(); err != nil {
		return zero, err
	}
	if err = ctx.Err(); err != nil {
		return zero, err
	}
	m, err := use(plain)
	if err != nil {
		return zero, encryptedContextError(ctx, err)
	}
	return m, nil
}

func envelopeRecords(size int64) int64 {
	return (size + envelopeChunk - 1) / envelopeChunk
}

func envelopeSize(size int64) int64 {
	return envelopeHeader + size + envelopeRecords(size)*envelopeTag + sha256.Size + envelopeTag
}

func validEnvelopeZIPSize(size int64) bool {
	return size >= 22 && size <= envelopeMaxZIP
}

func envelopeCipher(key []byte, header []byte) (cipher.AEAD, error) {
	if len(key) != 32 {
		return nil, ErrBackupKey
	}
	derived, err := hkdf.Key(sha256.New, key, header[8:40], envelopeInfo, 32)
	if err != nil {
		return nil, err
	}
	defer clear(derived)
	block, err := aes.NewCipher(derived)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

func envelopeRecord(header []byte, index uint64) ([12]byte, [envelopeHeader + 8]byte) {
	var nonce [12]byte
	var aad [envelopeHeader + 8]byte
	binary.BigEndian.PutUint64(nonce[4:], index)
	copy(aad[:], header)
	binary.BigEndian.PutUint64(aad[envelopeHeader:], index)
	return nonce, aad
}

func writeEnvelopeBytes(w io.Writer, data []byte) error {
	n, err := w.Write(data)
	if err != nil {
		return err
	}
	if n != len(data) {
		return io.ErrShortWrite
	}
	return nil
}

func readEnvelopeBytes(ctx context.Context, r io.Reader, data []byte) error {
	_, err := io.ReadFull(contextReader{ctx, r}, data)
	if err == io.EOF || err == io.ErrUnexpectedEOF {
		return ErrAuthentication
	}
	return err
}

// Require physical EOF in addition to length accounting (detect appended data
// and a source that changes size while being read).
func envelopeEOF(ctx context.Context, r io.Reader) error {
	var extra [1]byte
	n, err := io.ReadFull(contextReader{ctx, r}, extra[:])
	if n == 0 && err == io.EOF {
		return nil
	}
	if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
		return err
	}
	return ErrAuthentication
}

// Only called with a verified private ZIP, never arbitrary user input. A new
// random salt creates a different derived key on every attempt, even retries.
func sealEnvelope(ctx context.Context, dst io.Writer, src io.Reader, size int64, key []byte) ([sha256.Size]byte, error) {
	var sum [sha256.Size]byte
	if err := checkEncryptedArgs(ctx, key); err != nil {
		return sum, err
	}
	if !validEnvelopeZIPSize(size) {
		return sum, ErrLimit
	}
	var header [envelopeHeader]byte
	copy(header[:], envelopeMagic)
	if _, err := rand.Read(header[8:40]); err != nil {
		return sum, err
	}
	binary.BigEndian.PutUint64(header[40:], uint64(size))
	aead, err := envelopeCipher(key, header[:])
	if err != nil {
		return sum, err
	}
	if err = writeEnvelopeBytes(dst, header[:]); err != nil {
		return sum, err
	}
	hash := sha256.New()
	buf := make([]byte, envelopeChunk+envelopeTag)
	defer clear(buf)
	var index uint64
	for remaining := size; remaining > 0; index++ {
		n := int(min(remaining, envelopeChunk))
		if err = readEnvelopeBytes(ctx, src, buf[:n]); err != nil {
			return sum, err
		}
		_, _ = hash.Write(buf[:n])
		nonce, aad := envelopeRecord(header[:], index)
		sealed := aead.Seal(buf[:0], nonce[:], buf[:n], aad[:])
		if err = ctx.Err(); err != nil {
			return sum, err
		}
		if err = writeEnvelopeBytes(dst, sealed); err != nil {
			return sum, err
		}
		remaining -= int64(n)
	}
	if err = envelopeEOF(ctx, src); err != nil {
		return sum, err
	}
	copy(sum[:], hash.Sum(nil))
	nonce, aad := envelopeRecord(header[:], index)
	if err = ctx.Err(); err != nil {
		return sum, err
	}
	if err = writeEnvelopeBytes(dst, aead.Seal(buf[:0], nonce[:], sum[:], aad[:])); err != nil {
		return sum, err
	}
	return sum, ctx.Err()
}

func readEnvelopeFile(ctx context.Context, path string, dst io.Writer, key []byte) ([sha256.Size]byte, error) {
	var zero [sha256.Size]byte
	f, err := openRegular(path)
	if err != nil {
		return zero, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return zero, err
	}
	return openEnvelope(ctx, dst, f, st.Size(), key)
}

// dst must be private scratch or io.Discard. Partial authenticated records can
// be written before a later record fails; callers never publish or parse them.
func openEnvelope(ctx context.Context, dst io.Writer, src io.Reader, physicalSize int64, key []byte) ([sha256.Size]byte, error) {
	var zero [sha256.Size]byte
	if err := checkEncryptedArgs(ctx, key); err != nil {
		return zero, err
	}
	if physicalSize < envelopeSize(22) || physicalSize > envelopeSize(envelopeMaxZIP) {
		return zero, ErrLimit
	}
	var header [envelopeHeader]byte
	if err := readEnvelopeBytes(ctx, src, header[:]); err != nil {
		return zero, err
	}
	if string(header[:8]) != envelopeMagic {
		return zero, ErrArchive
	}
	encodedSize := binary.BigEndian.Uint64(header[40:])
	if encodedSize > uint64(envelopeMaxZIP) || !validEnvelopeZIPSize(int64(encodedSize)) {
		return zero, ErrLimit
	}
	size := int64(encodedSize)
	if physicalSize != envelopeSize(size) {
		return zero, ErrAuthentication
	}
	aead, err := envelopeCipher(key, header[:])
	if err != nil {
		return zero, err
	}
	hash := sha256.New()
	buf := make([]byte, envelopeChunk+envelopeTag)
	defer clear(buf)
	var index uint64
	for remaining := size; remaining > 0; index++ {
		n := int(min(remaining, envelopeChunk))
		if err = readEnvelopeBytes(ctx, src, buf[:n+envelopeTag]); err != nil {
			return zero, err
		}
		nonce, aad := envelopeRecord(header[:], index)
		plain, e := aead.Open(buf[:0], nonce[:], buf[:n+envelopeTag], aad[:])
		if e != nil {
			return zero, ErrAuthentication
		}
		_, _ = hash.Write(plain)
		if err = ctx.Err(); err != nil {
			return zero, err
		}
		if err = writeEnvelopeBytes(dst, plain); err != nil {
			return zero, err
		}
		remaining -= int64(n)
	}
	if err = readEnvelopeBytes(ctx, src, buf[:sha256.Size+envelopeTag]); err != nil {
		return zero, err
	}
	nonce, aad := envelopeRecord(header[:], index)
	expected, err := aead.Open(buf[:0], nonce[:], buf[:sha256.Size+envelopeTag], aad[:])
	if err != nil {
		return zero, ErrAuthentication
	}
	var sum [sha256.Size]byte
	copy(sum[:], hash.Sum(nil))
	if subtle.ConstantTimeCompare(expected, sum[:]) != 1 {
		return zero, ErrAuthentication
	}
	if err = envelopeEOF(ctx, src); err != nil {
		return zero, err
	}
	if err = ctx.Err(); err != nil {
		return zero, err
	}
	return sum, nil
}
