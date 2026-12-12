package adminauth

// OfflinePathGuard pins a pre-existing auth root, data directory, database
// and Core lock. It performs no creation or database migration. The caller
// must acquire the ordinary Core instance lock after opening the guard and
// before inspecting the database, then recheck the guard while holding it.
// On unsupported hosts this API must fail before touching the filesystem.
type OfflinePathGuard interface {
	Check() error
	Close() error
}

func OpenOfflinePaths(c StoreConfig) (OfflinePathGuard, error) {
	if err := ValidateStoreConfig(c); err != nil {
		return nil, err
	}
	return openOfflinePaths(c)
}
