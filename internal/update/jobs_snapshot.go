package update

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"os"
	"path/filepath"
)

// CaptureJobsSnapshot uses SQLite's own consistent read of committed pages,
// including active WAL frames. The caller owns the live DB handle and private
// empty destination directory. Failed/partial snapshots are never adopted.
func CaptureJobsSnapshot(ctx context.Context, db *sql.DB, dir, dataID string, version int) (string, error) {
	if ctx == nil || db == nil || dataID == "" || version <= 0 {
		return "", ErrInvalid
	}
	root, err := safeDir(dir)
	if err != nil {
		return "", err
	}
	defer root.Close()
	entries, err := rootEntries(root, 0)
	if err != nil || len(entries) != 0 {
		return "", ErrReview
	}
	// Check provenance before copying anything, then verify again on the
	// resulting snapshot. A misbound live handle must not export another DB.
	var sourceID string
	var schema int
	if db.QueryRowContext(ctx, "SELECT value FROM settings WHERE key='data_id_v1'").Scan(&sourceID) != nil ||
		db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&schema) != nil || sourceID != dataID || schema != version {
		return "", sqliteProbeError(ctx)
	}
	var pages, size uint64
	if db.QueryRowContext(ctx, "PRAGMA page_count").Scan(&pages) != nil || db.QueryRowContext(ctx, "PRAGMA page_size").Scan(&size) != nil || size == 0 || pages > (math.MaxUint64-uint64(OfflineReserveBytes))/size {
		return "", ErrSpace
	}
	available, err := offlineFreeBytes(root)
	if err != nil || available < pages*size+uint64(OfflineReserveBytes) {
		return "", ErrSpace
	}
	const name = "original.sqlite"
	file, err := root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err != nil {
		return "", err
	}
	defer file.Close()
	if err = checkFile(root, name, file); err != nil {
		return "", err
	}
	path := filepath.Join(dir, name)
	if _, err = db.ExecContext(ctx, "VACUUM main INTO ?", filepath.ToSlash(path)); err != nil {
		return "", errors.Join(ErrReview, ctx.Err())
	}
	if err = checkFile(root, name, file); err != nil {
		return "", err
	}
	if err = verifySlotDB(ctx, path, dataID, version); err != nil {
		return "", err
	}
	if err = file.Sync(); err != nil {
		return "", err
	}
	if err = syncOfflineDir(root); err != nil {
		return "", err
	}
	return slotDigest(ctx, path)
}
