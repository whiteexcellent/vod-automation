//go:build !linux

package adminauth

import "fmt"

// The public Windows verifier backend is deliberately unsupported. Do not
// acquire a Core lock or create any state before native path acceptance.
func openOfflinePaths(StoreConfig) (OfflinePathGuard, error) {
	return nil, fmt.Errorf("%w: offline native installation-path verification is not accepted on this platform", ErrStoreUnsupported)
}
