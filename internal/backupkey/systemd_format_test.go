package backupkey

import (
	"encoding/base64"
	"encoding/hex"
	"errors"
	"io"
	"strings"
	"testing"
)

func TestSystemdCredentialFormatAndOutputLimit(t *testing.T) {
	header, err := hex.DecodeString("55b9ed1d38594d43a8319d2ebb332ac6")
	if err != nil {
		t.Fatal(err)
	}
	synthetic := append(append([]byte(nil), header...), 0, 1, 2)
	encoded := base64.StdEncoding.EncodeToString(synthetic)
	if !hostScopedCiphertext([]byte(encoded + "\n")) {
		t.Fatal("scoped header not recognized")
	}
	synthetic[0] ^= 1
	for _, invalid := range []string{"", "!", base64.StdEncoding.EncodeToString(header), base64.StdEncoding.EncodeToString(synthetic), strings.Repeat("A", linuxMaxCipher+1)} {
		if hostScopedCiphertext([]byte(invalid)) {
			t.Fatal("invalid or unscoped format recognized")
		}
	}
	out := &limitedCredsOutput{limit: 64}
	// Hide WriterTo so io.Copy would use an unsafe promoted ReadFrom.
	source := struct{ io.Reader }{strings.NewReader(strings.Repeat("x", 65))}
	if _, err := io.Copy(out, source); !errors.Is(err, ErrUnavailable) || out.buf.Len() > 64 {
		t.Fatal("native output limit bypass", err)
	}
}
