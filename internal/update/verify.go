// Package update verifies an explicitly trusted, signed offline package.
// It does not fetch, execute, install or publish anything.
package update

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

const CurrentVersion = "0.3.2"
const maxPackage = 2 << 30

var ErrInvalid = errors.New("invalid update manifest or unsafe file")
var ErrSignature = errors.New("update signature is not trusted")
var ErrIntegrity = errors.New("update package integrity mismatch")
var ErrVersion = errors.New("update must have a strictly newer version")

type Manifest struct {
	Schema  int    `json:"schema"`
	Version string `json:"version"`
	OS      string `json:"os"`
	Arch    string `json:"arch"`
	File    string `json:"file"`
	Bytes   int64  `json:"bytes"`
	SHA256  string `json:"sha256"`
}

var versionRE = regexp.MustCompile(`^(0|[1-9][0-9]{0,5})\.(0|[1-9][0-9]{0,5})\.(0|[1-9][0-9]{0,5})$`)

func version(s string) ([3]int, bool) {
	var v [3]int
	if !versionRE.MatchString(s) {
		return v, false
	}
	for i, p := range strings.Split(s, ".") {
		v[i], _ = strconv.Atoi(p)
	}
	return v, true
}
func newer(candidate, current string) bool {
	a, ok := version(candidate)
	b, ok2 := version(current)
	if !ok || !ok2 {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return a[i] > b[i]
		}
	}
	return false
}
func protectedPath(p string) bool {
	for _, s := range strings.Split(strings.ReplaceAll(p, "\\", "/"), "/") {
		trimmed := strings.TrimRight(s, " .")
		if strings.EqualFold(trimmed, ".legacy-local") || s != "" && s != "." && s != ".." && s != trimmed {
			return true
		}
	}
	return false
}
func openLocal(path string) (*os.File, error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || protectedPath(path) ||
		strings.ContainsAny(path, "\x00\r\n?#") || strings.Contains(strings.TrimPrefix(path, filepath.VolumeName(path)), ":") || !localVolume(path) {
		return nil, ErrInvalid
	}
	// Check each ancestor from the root down, without resolving a link
	// into a protected directory or a remote filesystem.
	var ancestors []string
	for p := filepath.Dir(path); ; p = filepath.Dir(p) {
		ancestors = append(ancestors, p)
		if filepath.Dir(p) == p {
			break
		}
	}
	for i := len(ancestors) - 1; i >= 0; i-- {
		st, err := os.Lstat(ancestors[i])
		if err != nil || !st.IsDir() || st.Mode()&os.ModeSymlink != 0 {
			return nil, ErrInvalid
		}
	}
	st, e := os.Lstat(path)
	if e != nil || !st.Mode().IsRegular() {
		return nil, ErrInvalid
	}
	f, e := os.Open(path)
	if e != nil {
		return nil, ErrInvalid
	}
	fs, e := f.Stat()
	if e != nil || !fs.Mode().IsRegular() || !os.SameFile(st, fs) {
		f.Close()
		return nil, ErrInvalid
	}
	if e = checkLocalHandle(f, path); e != nil {
		f.Close()
		return nil, ErrInvalid
	}
	return f, nil
}
func small(path string, n int64) ([]byte, error) {
	f, e := openLocal(path)
	if e != nil {
		return nil, e
	}
	defer f.Close()
	b, e := io.ReadAll(io.LimitReader(f, n+1))
	if e != nil || int64(len(b)) > n {
		return nil, ErrInvalid
	}
	return b, nil
}

// A signature authenticates bytes; it cannot resolve ambiguous field
// semantics across JSON consumers. Require each exact schema field once.
func decodeManifest(raw []byte) (Manifest, error) {
	var m Manifest
	if !utf8.Valid(raw) {
		return m, ErrInvalid
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	start, err := d.Token()
	if err != nil || start != json.Delim('{') {
		return m, ErrInvalid
	}
	seen := map[string]bool{}
	for d.More() {
		token, err := d.Token()
		name, ok := token.(string)
		if err != nil || !ok || seen[name] {
			return m, ErrInvalid
		}
		switch name {
		case "schema", "version", "os", "arch", "file", "bytes", "sha256":
		default:
			return m, ErrInvalid
		}
		seen[name] = true
		var value json.RawMessage
		if err := d.Decode(&value); err != nil || bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
			return m, ErrInvalid
		}
	}
	end, err := d.Token()
	if err != nil || end != json.Delim('}') || len(seen) != 7 || d.Decode(new(any)) != io.EOF {
		return m, ErrInvalid
	}
	if err = json.Unmarshal(raw, &m); err != nil {
		return Manifest{}, ErrInvalid
	}
	return m, nil
}
func Verify(ctx context.Context, manifestFile, signatureFile, keyFile, packageFile, current, goos, goarch string) (Manifest, error) {
	var m Manifest
	if ctx == nil {
		return m, ErrInvalid
	}
	if e := ctx.Err(); e != nil {
		return m, e
	}
	raw, e := small(manifestFile, 16<<10)
	if e != nil {
		return m, e
	}
	sig, e := small(signatureFile, ed25519.SignatureSize)
	if e != nil || len(sig) != ed25519.SignatureSize {
		return m, ErrInvalid
	}
	key, e := small(keyFile, ed25519.PublicKeySize)
	if e != nil || len(key) != ed25519.PublicKeySize {
		return m, ErrInvalid
	}
	m, e = verifyManifestBytes(raw, sig, key, filepath.Base(packageFile), current, goos, goarch)
	if e != nil {
		return Manifest{}, e
	}
	if e = verifyPackage(ctx, packageFile, m, nil); e != nil {
		return Manifest{}, e
	}
	return m, nil
}

// Both offline planning and stage readback use this exact signed policy.
func verifyManifestBytes(raw, sig, key []byte, packageName, current, goos, goarch string) (Manifest, error) {
	var m Manifest
	if len(raw) > 16<<10 || len(sig) != ed25519.SignatureSize || len(key) != ed25519.PublicKeySize {
		return m, ErrInvalid
	}
	if !ed25519.Verify(ed25519.PublicKey(key), raw, sig) {
		return m, ErrSignature
	}
	m, e := decodeManifest(raw)
	if e != nil {
		return Manifest{}, e
	}
	if !newer(m.Version, current) {
		return Manifest{}, ErrVersion
	}
	if m.Schema != 1 || m.OS != goos || m.Arch != goarch || goarch != "amd64" || m.Bytes < 1 || m.Bytes > maxPackage || m.File != packageName {
		return Manifest{}, ErrInvalid
	}
	prefix := "vod-automation-studio-" + m.Version + "-" + goos + "-" + goarch
	if goos == "windows" {
		if m.File != prefix+"-setup.exe" && m.File != prefix+".zip" {
			return Manifest{}, ErrInvalid
		}
	} else if goos == "linux" {
		if m.File != prefix+".tar.gz" {
			return Manifest{}, ErrInvalid
		}
	} else {
		return Manifest{}, ErrInvalid
	}
	digest, e := hex.DecodeString(m.SHA256)
	if e != nil || len(digest) != sha256.Size || m.SHA256 != strings.ToLower(m.SHA256) {
		return Manifest{}, ErrInvalid
	}
	return m, nil
}

// A writer receives only the bytes hashed from this same opened handle.
// A failed verification leaves any caller-owned partial uncommitted.
func verifyPackage(ctx context.Context, packageFile string, m Manifest, dst io.Writer) error {
	if ctx == nil {
		return ErrInvalid
	}
	digest, e := hex.DecodeString(m.SHA256)
	if e != nil || len(digest) != sha256.Size || m.Bytes < 1 || m.Bytes > maxPackage {
		return ErrInvalid
	}
	if e = ctx.Err(); e != nil {
		return e
	}
	f, e := openLocal(packageFile)
	if e != nil {
		return e
	}
	defer f.Close()
	st, e := f.Stat()
	if e != nil || st.Size() != m.Bytes {
		return ErrIntegrity
	}
	hash := sha256.New()
	buf := make([]byte, 64<<10)
	var n int64
	for {
		if e = ctx.Err(); e != nil {
			return e
		}
		read, er := f.Read(buf)
		if read > 0 {
			n += int64(read)
			if n > m.Bytes {
				return ErrIntegrity
			}
			hash.Write(buf[:read])
			if dst != nil {
				written, err := dst.Write(buf[:read])
				if err != nil {
					return err
				}
				if written != read {
					return io.ErrShortWrite
				}
			}
		}
		if er == io.EOF {
			break
		}
		if er != nil {
			return ErrIntegrity
		}
	}
	if n != m.Bytes || !bytes.Equal(hash.Sum(nil), digest) {
		return ErrIntegrity
	}
	// Verification only authenticates the bytes read from this handle.
	// Recheck local identity before reporting success, not just at open.
	after, e := f.Stat()
	if e != nil || after.Size() != st.Size() || !after.ModTime().Equal(st.ModTime()) || checkLocalHandle(f, packageFile) != nil {
		return ErrIntegrity
	}
	byPath, e := os.Lstat(packageFile)
	if e != nil || !byPath.Mode().IsRegular() || !os.SameFile(after, byPath) {
		return ErrIntegrity
	}
	if e = ctx.Err(); e != nil {
		return e
	}
	return nil
}
