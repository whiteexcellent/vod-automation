package update

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestVerify(t *testing.T) {
	if runtime.GOOS != "windows" && runtime.GOOS != "linux" {
		t.Skip("target")
	}
	dir := t.TempDir()
	pub, priv, e := ed25519.GenerateKey(rand.Reader)
	if e != nil {
		t.Fatal(e)
	}
	version := "0.4.0"
	name := "vod-automation-studio-" + version + "-" + runtime.GOOS + "-amd64"
	if runtime.GOOS == "windows" {
		name += "-setup.exe"
	} else {
		name += ".tar.gz"
	}
	p := filepath.Join(dir, name)
	data := []byte("synthetic package")
	sum := sha256.Sum256(data)
	m := Manifest{Schema: 1, Version: version, OS: runtime.GOOS, Arch: "amd64", File: name, Bytes: int64(len(data)), SHA256: hex.EncodeToString(sum[:])}
	manifest := filepath.Join(dir, "manifest.json")
	sig := filepath.Join(dir, "manifest.sig")
	key := filepath.Join(dir, "key.pub")
	raw, _ := json.Marshal(m)
	for path, b := range map[string][]byte{p: data, manifest: raw, sig: ed25519.Sign(priv, raw), key: pub} {
		if e = os.WriteFile(path, b, 0600); e != nil {
			t.Fatal(e)
		}
	}
	verify := func(current string) error {
		_, e := Verify(context.Background(), manifest, sig, key, p, current, runtime.GOOS, "amd64")
		return e
	}
	if e = verify(CurrentVersion); e != nil {
		t.Fatal(e)
	}
	if e = verify(version); !errors.Is(e, ErrVersion) {
		t.Fatalf("same version %v", e)
	}
	if e = verify("0.4.1"); !errors.Is(e, ErrVersion) {
		t.Fatalf("downgrade %v", e)
	}
	if e = os.WriteFile(p, []byte("different package"), 0600); e != nil {
		t.Fatal(e)
	}
	if e = verify(CurrentVersion); !errors.Is(e, ErrIntegrity) {
		t.Fatalf("tamper %v", e)
	}
	if e = os.WriteFile(manifest, append(raw, ' '), 0600); e != nil {
		t.Fatal(e)
	}
	if e = verify(CurrentVersion); !errors.Is(e, ErrSignature) {
		t.Fatalf("signature %v", e)
	}
}

type signedFixture struct {
	dir, manifest, signature, key, pkg string
	raw, data                          []byte
	priv                               ed25519.PrivateKey
	doc                                Manifest
}

func makeSignedFixture(t *testing.T) signedFixture {
	t.Helper()
	if runtime.GOOS != "windows" && runtime.GOOS != "linux" {
		t.Skip("local verifier supports Windows and Linux")
	}
	dir := t.TempDir()
	data := []byte("synthetic unsigned executable bytes; never executed")
	digest := sha256.Sum256(data)
	name := "vod-automation-studio-0.4.0-windows-amd64-setup.exe"
	if runtime.GOOS == "linux" {
		name = "vod-automation-studio-0.4.0-linux-amd64.tar.gz"
	}
	priv := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{0x42}, ed25519.SeedSize))
	doc := Manifest{Schema: 1, Version: "0.4.0", OS: runtime.GOOS, Arch: "amd64", File: name, Bytes: int64(len(data)), SHA256: hex.EncodeToString(digest[:])}
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	f := signedFixture{dir: dir, manifest: filepath.Join(dir, "manifest.json"), signature: filepath.Join(dir, "manifest.sig"), key: filepath.Join(dir, "trusted.pub"), pkg: filepath.Join(dir, name), raw: raw, data: data, priv: priv, doc: doc}
	writeFixture(t, f.pkg, data)
	writeFixture(t, f.key, priv.Public().(ed25519.PublicKey))
	f.sign(t, raw)
	return f
}

func writeFixture(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
}
func (f signedFixture) sign(t *testing.T, raw []byte) {
	t.Helper()
	writeFixture(t, f.manifest, raw)
	writeFixture(t, f.signature, ed25519.Sign(f.priv, raw))
}
func (f signedFixture) verify(ctx context.Context) (Manifest, error) {
	return Verify(ctx, f.manifest, f.signature, f.key, f.pkg, CurrentVersion, runtime.GOOS, "amd64")
}

func TestSignedManifestStrictSchema(t *testing.T) {
	f := makeSignedFixture(t)
	// Formatting/order are not a trust problem: signature covers exact bytes.
	pretty, err := json.MarshalIndent(f.doc, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	f.sign(t, pretty)
	if got, err := f.verify(context.Background()); err != nil || got != f.doc {
		t.Fatalf("formatted manifest: %v %+v", err, got)
	}
	for _, tc := range []struct {
		name string
		raw  []byte
	}{
		{"duplicate-field", append([]byte("{\"schema\":1,"), f.raw[1:]...)},
		{"conflicting-version", append([]byte("{\"version\":\"9.9.9\","), f.raw[1:]...)},
		{"escaped-duplicate", append([]byte("{\"\\u0073chema\":1,"), f.raw[1:]...)},
		{"case-alias", bytes.Replace(f.raw, []byte("\"schema\""), []byte("\"Schema\""), 1)},
		{"unknown", append([]byte("{\"extra\":true,"), f.raw[1:]...)},
		{"missing", bytes.Replace(f.raw, []byte("\"schema\":1,"), nil, 1)},
		{"null", bytes.Replace(f.raw, []byte("\"schema\":1"), []byte("\"schema\":null"), 1)},
		{"invalid-utf8", append([]byte{0xff}, f.raw...)},
		{"wrong-type", bytes.Replace(f.raw, []byte("\"schema\":1"), []byte("\"schema\":\"1\""), 1)},
		{"trailing", append(append([]byte{}, f.raw...), []byte(" {}")...)},
		{"array", []byte("[]")},
		{"oversized-manifest", append(append([]byte{}, f.raw...), bytes.Repeat([]byte(" "), 16<<10)...)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f.sign(t, tc.raw)
			got, err := f.verify(context.Background())
			if !errors.Is(err, ErrInvalid) || got != (Manifest{}) {
				t.Fatalf("accepted signed malformed manifest: %v %+v", err, got)
			}
		})
	}
}

func TestSignedManifestPolicy(t *testing.T) {
	f := makeSignedFixture(t)
	for _, tc := range []struct {
		name   string
		change func(*Manifest)
		want   error
	}{
		{"schema", func(m *Manifest) { m.Schema = 2 }, ErrInvalid},
		{"os", func(m *Manifest) { m.OS = "other" }, ErrInvalid},
		{"arch", func(m *Manifest) { m.Arch = "arm64" }, ErrInvalid},
		{"equal", func(m *Manifest) { m.Version = CurrentVersion }, ErrVersion},
		{"older", func(m *Manifest) { m.Version = "0.2.9" }, ErrVersion},
		{"prerelease", func(m *Manifest) { m.Version = "0.4.0-dev" }, ErrVersion},
		{"leading-zero", func(m *Manifest) { m.Version = "0.04.0" }, ErrVersion},
		{"traversal", func(m *Manifest) { m.File = "../" + m.File }, ErrInvalid},
		{"wrong-file", func(m *Manifest) { m.File = "other.exe" }, ErrInvalid},
		{"empty-size", func(m *Manifest) { m.Bytes = 0 }, ErrInvalid},
		{"negative-size", func(m *Manifest) { m.Bytes = -1 }, ErrInvalid},
		{"oversized-package", func(m *Manifest) { m.Bytes = maxPackage + 1 }, ErrInvalid},
		{"size-mismatch", func(m *Manifest) { m.Bytes++ }, ErrIntegrity},
		{"upper-digest", func(m *Manifest) { m.SHA256 = strings.ToUpper(m.SHA256) }, ErrInvalid},
		{"bad-digest", func(m *Manifest) { m.SHA256 = strings.Repeat("x", 64) }, ErrInvalid},
		{"hash-mismatch", func(m *Manifest) { m.SHA256 = strings.Repeat("0", 64) }, ErrIntegrity},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := f.doc
			tc.change(&m)
			raw, err := json.Marshal(m)
			if err != nil {
				t.Fatal(err)
			}
			f.sign(t, raw)
			got, err := f.verify(context.Background())
			if !errors.Is(err, tc.want) || got != (Manifest{}) {
				t.Fatalf("policy: want %v, got %v %+v", tc.want, err, got)
			}
		})
	}
}

func TestTrustedKeyAndExactPackageBytes(t *testing.T) {
	f := makeSignedFixture(t)
	ctx := context.Background()
	other := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{0x43}, ed25519.SeedSize))
	writeFixture(t, f.key, other.Public().(ed25519.PublicKey))
	if _, err := f.verify(ctx); !errors.Is(err, ErrSignature) {
		t.Fatalf("wrong trusted key: %v", err)
	}
	writeFixture(t, f.key, append(append([]byte{}, f.priv.Public().(ed25519.PublicKey)...), 0))
	if _, err := f.verify(ctx); !errors.Is(err, ErrInvalid) {
		t.Fatalf("oversized key: %v", err)
	}
	writeFixture(t, f.key, f.priv.Public().(ed25519.PublicKey))
	writeFixture(t, f.signature, make([]byte, ed25519.SignatureSize-1))
	if _, err := f.verify(ctx); !errors.Is(err, ErrInvalid) {
		t.Fatalf("short signature: %v", err)
	}
	writeFixture(t, f.signature, make([]byte, ed25519.SignatureSize+1))
	if _, err := f.verify(ctx); !errors.Is(err, ErrInvalid) {
		t.Fatalf("long signature: %v", err)
	}
	f.sign(t, f.raw)
	mutated := append([]byte{}, f.data...)
	mutated[len(mutated)-1] ^= 1
	writeFixture(t, f.pkg, mutated)
	if _, err := f.verify(ctx); !errors.Is(err, ErrIntegrity) {
		t.Fatalf("same-length corruption: %v", err)
	}
	writeFixture(t, f.pkg, f.data)
	before, err := os.Stat(f.pkg)
	if err != nil {
		t.Fatal(err)
	}
	got, err := f.verify(ctx)
	if err != nil || got != f.doc {
		t.Fatalf("valid package: %v", err)
	}
	after, err := os.Stat(f.pkg)
	if err != nil || !os.SameFile(before, after) || !after.ModTime().Equal(before.ModTime()) {
		t.Fatalf("verifier changed package: %v", err)
	}
	contents, err := os.ReadFile(f.pkg)
	if err != nil || !bytes.Equal(contents, f.data) {
		t.Fatalf("package changed: %v", err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := f.verify(canceled); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled verification: %v", err)
	}
	if _, err := f.verify(nil); !errors.Is(err, ErrInvalid) {
		t.Fatalf("nil context: %v", err)
	}
}

func TestUnsafeInputPaths(t *testing.T) {
	f := makeSignedFixture(t)
	ctx := context.Background()
	for _, p := range []string{"manifest.json", f.dir, f.manifest + ":stream",
		f.dir + string(filepath.Separator) + ".." + string(filepath.Separator) + filepath.Base(f.dir) + string(filepath.Separator) + "manifest.json",
		f.manifest + ".", f.manifest + " ",
	} {
		t.Run(p[len(p)-min(len(p), 20):], func(t *testing.T) {
			bad := f
			bad.manifest = p
			if _, err := bad.verify(ctx); !errors.Is(err, ErrInvalid) {
				t.Fatalf("unsafe manifest path accepted: %v", err)
			}
		})
	}
	t.Run("hardlink", func(t *testing.T) {
		p := filepath.Join(f.dir, "manifest-alias.json")
		if err := os.Link(f.manifest, p); err != nil {
			t.Skipf("hardlink unavailable: %v", err)
		}
		defer os.Remove(p)
		bad := f
		bad.manifest = p
		if _, err := bad.verify(ctx); !errors.Is(err, ErrInvalid) {
			t.Fatalf("hardlink accepted: %v", err)
		}
	})
	t.Run("file-symlink", func(t *testing.T) {
		p := filepath.Join(f.dir, "manifest-link.json")
		if err := os.Symlink(f.manifest, p); err != nil {
			t.Skipf("symlink unavailable: %v", err)
		}
		bad := f
		bad.manifest = p
		if _, err := bad.verify(ctx); !errors.Is(err, ErrInvalid) {
			t.Fatalf("file symlink accepted: %v", err)
		}
	})
	t.Run("ancestor-link", func(t *testing.T) {
		real := filepath.Join(f.dir, "real")
		if err := os.Mkdir(real, 0700); err != nil {
			t.Fatal(err)
		}
		writeFixture(t, filepath.Join(real, "manifest.json"), f.raw)
		alias := filepath.Join(f.dir, "alias")
		err := os.Symlink(real, alias)
		if err != nil && runtime.GOOS == "windows" {
			_, err = exec.Command("cmd.exe", "/d", "/c", "mklink", "/J", alias, real).CombinedOutput()
		}
		if err != nil {
			t.Skipf("directory link unavailable: %v", err)
		}
		bad := f
		bad.manifest = filepath.Join(alias, "manifest.json")
		if _, err := bad.verify(ctx); !errors.Is(err, ErrInvalid) {
			t.Fatalf("ancestor link accepted: %v", err)
		}
	})
}
