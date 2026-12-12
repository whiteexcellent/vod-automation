//go:build !linux && !windows

package adminauth

func nativeStoreAvailability() error { return ErrStoreUnsupported }

func openVerifierBackend(StoreConfig) (verifierBackend, string, error) {
	return nil, "", nativeStoreAvailability()
}
