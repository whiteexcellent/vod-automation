package backupkey

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
)

const linuxMaxCipher = 32 << 10

// Do not embed bytes.Buffer: its promoted ReadFrom bypasses Write limits.
type limitedCredsOutput struct {
	buf   bytes.Buffer
	limit int
}

func (b *limitedCredsOutput) Write(p []byte) (int, error) {
	if len(p) > b.limit-b.buf.Len() {
		return 0, ErrUnavailable
	}
	return b.buf.Write(p)
}

// CRED_AES256_GCM_BY_HOST_SCOPED (systemd creds-util.h). The header check
// restricts format; native authenticated decryption establishes integrity.
func hostScopedCiphertext(cipher []byte) bool {
	if len(cipher) == 0 || len(cipher) > linuxMaxCipher {
		return false
	}
	decoded, err := base64.StdEncoding.Strict().DecodeString(string(cipher))
	defer clear(decoded)
	return err == nil && len(decoded) > 16 && hex.EncodeToString(decoded[:16]) == "55b9ed1d38594d43a8319d2ebb332ac6"
}
