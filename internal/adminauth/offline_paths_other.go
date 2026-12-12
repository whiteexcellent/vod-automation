//go:build !linux && !windows

package adminauth

import "fmt"

func openOfflinePaths(StoreConfig) (OfflinePathGuard, error) {
	return nil, fmt.Errorf("%w: offline native installation-path verification is not accepted on this platform", ErrStoreUnsupported)
}
