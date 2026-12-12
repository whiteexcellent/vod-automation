package main

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/whiteexcellent/vod-automation/internal/adminauth"
	"github.com/whiteexcellent/vod-automation/internal/instance"
	_ "modernc.org/sqlite"
)

type adminNativeInstallation struct {
	cfg   adminauth.StoreConfig
	paths adminauth.OfflinePathGuard
	lock  *instance.Lock
}

func openAdminOfflineInstallation(ctx context.Context, cfg adminauth.StoreConfig) (adminOfflineInstallation, error) {
	if ctx == nil || ctx.Err() != nil {
		return nil, errAdminIdentity
	}
	p := &adminNativeInstallation{cfg: cfg}
	var err error
	p.paths, err = adminauth.OpenOfflinePaths(cfg)
	if err != nil {
		return nil, err
	}
	p.lock, err = instance.Acquire(cfg.DataDir)
	if err != nil {
		_ = p.Close()
		return nil, errAdminIdentity
	}
	if err = p.Check(ctx); err != nil {
		_ = p.Close()
		return nil, err
	}
	return p, nil
}

func (p *adminNativeInstallation) Check(ctx context.Context) error {
	if p == nil || p.paths == nil || p.lock == nil || ctx == nil || ctx.Err() != nil || p.paths.Check() != nil {
		return errAdminIdentity
	}
	if err := verifyExistingAdminDataID(ctx, p.cfg); err != nil {
		return err
	}
	if p.paths.Check() != nil {
		return errAdminIdentity
	}
	return nil
}

func (p *adminNativeInstallation) OpenStore(ctx context.Context) (adminEnrollStore, error) {
	if err := p.Check(ctx); err != nil {
		return nil, err
	}
	return adminauth.OpenStore(ctx, p.cfg)
}

func (p *adminNativeInstallation) Close() error {
	var err error
	if p.lock != nil {
		err = p.lock.Close()
		p.lock = nil
	}
	if p.paths != nil {
		err = errors.Join(err, p.paths.Close())
		p.paths = nil
	}
	if err != nil {
		return errAdminClose
	}
	return nil
}

// Caller must hold the Core instance lock and native path guard. This helper
// never invokes jobs.Open/DataID, migrations or mutable SQLite connections.
// Immutable access is valid only with absent sidecars and a quiescent DB.
func verifyExistingAdminDataID(ctx context.Context, cfg adminauth.StoreConfig) error {
	if ctx == nil || ctx.Err() != nil || adminauth.ValidateStoreConfig(cfg) != nil {
		return errAdminIdentity
	}
	path := filepath.Join(cfg.DataDir, "studio.sqlite")
	before, err := os.Lstat(path)
	if err != nil || !before.Mode().IsRegular() {
		return errAdminIdentity
	}
	check := func() bool {
		st, e := os.Lstat(path)
		if e != nil || !st.Mode().IsRegular() || !os.SameFile(before, st) || before.Size() != st.Size() || !before.ModTime().Equal(st.ModTime()) {
			return false
		}
		for _, suffix := range []string{"-wal", "-shm", "-journal"} {
			if _, e = os.Lstat(path + suffix); !errors.Is(e, os.ErrNotExist) {
				return false
			}
		}
		return true
	}
	if !check() {
		return errAdminIdentity
	}
	p := filepath.ToSlash(path)
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	u := url.URL{Scheme: "file", Path: p, RawQuery: "mode=ro&immutable=1"}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return errAdminIdentity
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	for _, q := range []string{"PRAGMA trusted_schema=OFF", "PRAGMA query_only=ON", "PRAGMA busy_timeout=1000", "PRAGMA cache_size=-4096"} {
		if _, err = db.ExecContext(ctx, q); err != nil {
			return errAdminIdentity
		}
	}
	var version, tables, rows, matches int
	if db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version) != nil || version != 5 {
		return errAdminIdentity
	}
	if db.QueryRowContext(ctx, "SELECT count(*) FROM pragma_table_list WHERE schema='main' AND name='settings' COLLATE BINARY AND type='table'").Scan(&tables) != nil || tables != 1 {
		return errAdminIdentity
	}
	if db.QueryRowContext(ctx, "SELECT count(*), count(CASE WHEN typeof(key)='text' AND key COLLATE BINARY='data_id_v1' AND typeof(value)='text' AND value COLLATE BINARY=? THEN 1 END) FROM main.settings WHERE key COLLATE NOCASE='data_id_v1'", cfg.DataID).Scan(&rows, &matches) != nil || rows != 1 || matches != 1 {
		return errAdminIdentity
	}
	if err = db.Close(); err != nil || ctx.Err() != nil || !check() {
		return errAdminIdentity
	}
	return nil
}
