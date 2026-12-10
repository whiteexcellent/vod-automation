//go:build !windows

package oauth

import "errors"

// NewDPAPIBytesStore is deliberately unavailable outside Windows. There is no
// fallback that writes secrets as plaintext.
func NewDPAPIBytesStore(string) (BytesStore, error) {
	return nil, errors.New("oauth: Windows DPAPI protected store unavailable on this platform")
}
