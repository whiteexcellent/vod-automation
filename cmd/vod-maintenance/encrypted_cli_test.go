package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/backup"
	"github.com/whiteexcellent/vod-automation/internal/jobs"
)

// Deliberately deterministic, printable fixture; never a production key.
const fixtureCLIKey = "synthetic-key-not-for-prod-00000"

func encryptedCLIFixture(t *testing.T) (root, data, mediaName string, media []byte) {
	t.Helper()
	ctx := context.Background()
	root = t.TempDir()
	data = filepath.Join(root, "data")
	if err := os.MkdirAll(filepath.Join(data, "media"), 0700); err != nil {
		t.Fatal(err)
	}
	store, err := jobs.Open(ctx, filepath.Join(data, "studio.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	if err = store.Close(); err != nil {
		t.Fatal(err)
	}
	id := strings.Repeat("a", 32)
	mediaName = id + ".mp4"
	media = []byte("synthetic local media; no provider")
	if err = os.WriteFile(filepath.Join(data, "media", mediaName), media, 0600); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", filepath.ToSlash(filepath.Join(data, "studio.sqlite")))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	sum := sha256.Sum256(media)
	if _, err = db.Exec("INSERT INTO assets VALUES(?,?,?,?,?,?)", id, "fixture.mp4", mediaName, len(media), hex.EncodeToString(sum[:]), 123); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec("INSERT INTO jobs(id,kind,idem_key,payload,state,created_ms,updated_ms) VALUES(?,?,?,?,?,?,?)",
		strings.Repeat("b", 32), "youtube_upload", "synthetic-old-job", "{}", "queued", 123, 123); err != nil {
		t.Fatal(err)
	}
	return
}

func encryptedCLIPipe(t *testing.T, key []byte) *os.File {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close() })
	if _, err = w.Write(key); err != nil {
		w.Close()
		t.Fatal(err)
	}
	if err = w.Close(); err != nil {
		t.Fatal(err)
	}
	return r
}

func encryptedCLIInvoke(t *testing.T, args []string, key []byte) (backup.Manifest, error) {
	t.Helper()
	var out bytes.Buffer
	in := encryptedCLIPipe(t, key)
	defer in.Close()
	err := runEncrypted(context.Background(), args[0], args[1:], in, &out)
	if bytes.Contains(out.Bytes(), []byte(fixtureCLIKey)) ||
		(err != nil && strings.Contains(err.Error(), fixtureCLIKey)) {
		t.Fatal("key leaked in command output or error")
	}
	if err != nil {
		if out.Len() != 0 {
			t.Fatal("failed encrypted operation emitted a report or diagnostic")
		}
		return backup.Manifest{}, err
	}
	var m backup.Manifest
	if err = json.Unmarshal(out.Bytes(), &m); err != nil {
		t.Fatal("invalid success manifest", err)
	}
	return m, nil
}

func encryptedCLIMissing(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unexpected destination publication: %v", err)
	}
}

func TestCLIEncryptedFullRoundTrip(t *testing.T) {
	if len(fixtureCLIKey) != 32 {
		t.Fatal("bad synthetic fixture length")
	}
	root, data, name, media := encryptedCLIFixture(t)
	archive := filepath.Join(root, "backup.vodenc")
	dest := filepath.Join(root, "restored")
	key := []byte(fixtureCLIKey)
	m, err := encryptedCLIInvoke(t, []string{"backup-encrypted", "--data-dir", data, "--archive", archive, "--key-stdin"}, key)
	if err != nil || m.Version != 1 || len(m.Files) != 2 {
		t.Fatalf("encrypted backup failed: %v", err)
	}
	raw, err := os.ReadFile(archive)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(raw, []byte("VODENC01")) || bytes.Contains(raw, key) || bytes.Contains(raw, media) {
		t.Fatal("incorrect format or plaintext exposed")
	}
	for _, args := range [][]string{
		{"verify-encrypted", "--archive", archive, "--key-stdin"},
		{"restore-encrypted", "--archive", archive, "--data-dir", dest, "--key-stdin"},
	} {
		got, err := encryptedCLIInvoke(t, args, key)
		if err != nil || !reflect.DeepEqual(m, got) {
			t.Fatalf("encrypted %s: %v", args[0], err)
		}
	}
	gotMedia, err := os.ReadFile(filepath.Join(dest, "media", name))
	if err != nil || !bytes.Equal(gotMedia, media) {
		t.Fatalf("restored media mismatch: %v", err)
	}
	store, err := jobs.Open(context.Background(), filepath.Join(dest, "studio.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if _, err = store.Claim(context.Background(), time.Minute); !errors.Is(err, jobs.ErrNotFound) {
		t.Fatalf("restored jobs claimable: %v", err)
	}
	db, err := sql.Open("sqlite", filepath.ToSlash(filepath.Join(dest, "studio.sqlite")))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var paused, state string
	if err = db.QueryRow("SELECT value FROM settings WHERE key='paused'").Scan(&paused); err != nil || paused != "1" {
		t.Fatalf("restored queue not paused: %v", err)
	}
	if err = db.QueryRow("SELECT state FROM jobs WHERE id=?", strings.Repeat("b", 32)).Scan(&state); err != nil || state != "needs_review" {
		t.Fatalf("restored job not in review: %v", err)
	}
}

func TestCLIEncryptedCatalogAndExternalMedia(t *testing.T) {
	root, data, name, media := encryptedCLIFixture(t)
	volume := filepath.Join(root, "separate-media")
	if err := os.Rename(filepath.Join(data, "media"), volume); err != nil {
		t.Fatal(err)
	}
	archive := filepath.Join(root, "catalog.vodenc")
	key := []byte(fixtureCLIKey)
	m, err := encryptedCLIInvoke(t, []string{"backup-encrypted", "--metadata-only", "--archive", archive, "--data-dir", data, "--key-stdin"}, key)
	if err != nil || m.Version != 2 || len(m.Files) != 1 || len(m.ExternalMedia) != 1 {
		t.Fatalf("encrypted catalog: %v", err)
	}
	got, err := encryptedCLIInvoke(t, []string{"verify-encrypted", "--archive", archive, "--key-stdin"}, key)
	if err != nil || !reflect.DeepEqual(m, got) {
		t.Fatalf("verify catalog: %v", err)
	}
	dest := filepath.Join(root, "hydrated")
	got, err = encryptedCLIInvoke(t, []string{"restore-encrypted", "--archive", archive, "--data-dir", dest, "--media-from", volume, "--key-stdin"}, key)
	if err != nil || !reflect.DeepEqual(m, got) {
		t.Fatalf("hydrate catalog: %v", err)
	}
	b, err := os.ReadFile(filepath.Join(dest, "media", name))
	if err != nil || !bytes.Equal(b, media) {
		t.Fatalf("hydrate media: %v", err)
	}
}

func TestCLIEncryptedRejectsWrongKeyTamperAndOverwrite(t *testing.T) {
	root, data, _, _ := encryptedCLIFixture(t)
	archive := filepath.Join(root, "backup.vodenc")
	dest := filepath.Join(root, "restore")
	key := []byte(fixtureCLIKey)
	makeArgs := []string{"backup-encrypted", "--archive", archive, "--data-dir", data, "--key-stdin"}
	verifyArgs := []string{"verify-encrypted", "--archive", archive, "--key-stdin"}
	restoreArgs := []string{"restore-encrypted", "--archive", archive, "--data-dir", dest, "--key-stdin"}
	if _, err := encryptedCLIInvoke(t, makeArgs, key); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(archive)
	if err != nil {
		t.Fatal(err)
	}
	wrong := bytes.Clone(key)
	wrong[0] ^= 1
	if _, err = encryptedCLIInvoke(t, verifyArgs, wrong); !errors.Is(err, backup.ErrAuthentication) {
		t.Fatalf("wrong key verify: %v", err)
	}
	if _, err = encryptedCLIInvoke(t, restoreArgs, wrong); !errors.Is(err, backup.ErrAuthentication) {
		t.Fatalf("wrong key restore: %v", err)
	}
	encryptedCLIMissing(t, dest)
	if _, err = encryptedCLIInvoke(t, makeArgs, key); !errors.Is(err, backup.ErrExists) {
		t.Fatalf("backup overwrite accepted: %v", err)
	}
	b, err := os.ReadFile(archive)
	if err != nil || !bytes.Equal(b, raw) {
		t.Fatal("existing backup changed")
	}
	tampered := filepath.Join(root, "tampered.vodenc")
	b = bytes.Clone(raw)
	b[len(b)-1] ^= 1
	if err = os.WriteFile(tampered, b, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = encryptedCLIInvoke(t, []string{"restore-encrypted", "--archive", tampered, "--data-dir", dest, "--key-stdin"}, key); !errors.Is(err, backup.ErrAuthentication) {
		t.Fatalf("tampered restore: %v", err)
	}
	encryptedCLIMissing(t, dest)
	if _, err = encryptedCLIInvoke(t, restoreArgs, key); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(dest, "keep.txt")
	if err = os.WriteFile(marker, []byte("existing user fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = encryptedCLIInvoke(t, restoreArgs, key); !errors.Is(err, backup.ErrExists) {
		t.Fatalf("restore overwrite accepted: %v", err)
	}
	b, err = os.ReadFile(marker)
	if err != nil || string(b) != "existing user fixture" {
		t.Fatal("existing restore destination changed")
	}
	plain := filepath.Join(root, "legacy.zip")
	if _, err = backup.Backup(context.Background(), data, plain); err != nil {
		t.Fatal(err)
	}
	if _, err = encryptedCLIInvoke(t, []string{"verify-encrypted", "--archive", plain, "--key-stdin"}, key); !errors.Is(err, backup.ErrArchive) {
		t.Fatalf("plaintext fallback: %v", err)
	}
	if _, err = backup.Verify(context.Background(), archive); err == nil {
		t.Fatal("legacy verify accepted encrypted archive")
	}
}

type failReadCLIKey struct {
	reads int
}

func (r *failReadCLIKey) Read(p []byte) (int, error) {
	r.reads++
	return 0, errors.New(fixtureCLIKey)
}

func TestCLIEncryptedRejectsMalformedArgumentsBeforeReadingKey(t *testing.T) {
	archive := filepath.Join(t.TempDir(), "backup.vodenc")
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"missing opt in", []string{"verify-encrypted", "--archive", archive}},
		{"false opt in", []string{"verify-encrypted", "--archive", archive, "--key-stdin=false"}},
		{"key argument", []string{"verify-encrypted", "--archive", archive, "--key=" + fixtureCLIKey}},
		{"invalid boolean", []string{"verify-encrypted", "--archive", archive, "--key-stdin=" + fixtureCLIKey}},
		{"unknown flag", []string{"verify-encrypted", "--archive", archive, "--" + fixtureCLIKey}},
		{"positional key", []string{"verify-encrypted", "--archive", archive, "--key-stdin", fixtureCLIKey}},
		{"relative archive", []string{"verify-encrypted", "--archive", "relative.vodenc", "--key-stdin"}},
		{"restore missing data", []string{"restore-encrypted", "--archive", archive, "--key-stdin"}},
		{"verify metadata flag", []string{"verify-encrypted", "--archive", archive, "--key-stdin", "--metadata-only"}},
		{"duplicate archive", []string{"verify-encrypted", "--archive", archive, "-archive=" + archive, "--key-stdin"}},
		{"duplicate opt in", []string{"verify-encrypted", "--archive", archive, "--key-stdin", "--key-stdin=true"}},
		{"duplicate data", []string{"restore-encrypted", "--archive", archive, "--data-dir", archive, "--data-dir=" + archive, "--key-stdin"}},
		{"duplicate media", []string{"restore-encrypted", "--archive", archive, "--data-dir", archive, "--media-from", archive, "--media-from=" + archive, "--key-stdin"}},
		{"duplicate metadata", []string{"backup-encrypted", "--archive", archive, "--data-dir", archive, "--metadata-only", "--metadata-only=false", "--key-stdin"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := &failReadCLIKey{}
			var out bytes.Buffer
			err := runEncrypted(context.Background(), tc.args[0], tc.args[1:], in, &out)
			if !errors.Is(err, errEncryptedArgs) || in.reads != 0 || out.Len() != 0 ||
				strings.Contains(err.Error(), fixtureCLIKey) {
				t.Fatal("malformed command read key, leaked input, or succeeded")
			}
		})
	}
	in := &failReadCLIKey{}
	var out bytes.Buffer
	if err := runEncrypted(context.Background(), "verify-encrypted", []string{"--help"}, in, &out); err != nil ||
		in.reads != 0 || !strings.Contains(out.String(), "--key-stdin") {
		t.Fatal("help unexpectedly consumed stdin or omitted contract")
	}
}

func TestCLIEncryptedKeyInputBoundAndNoLeak(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	archive := filepath.Join(root, "never-created.vodenc")
	args := []string{"backup-encrypted", "--archive", archive, "--data-dir", root, "--key-stdin"}
	for _, tc := range []struct {
		name  string
		input io.Reader
	}{
		{"missing", nil},
		{"empty", bytes.NewReader(nil)},
		{"short", strings.NewReader(fixtureCLIKey[:31])},
		{"extra newline", strings.NewReader(fixtureCLIKey + "\n")},
		{"hex not raw", strings.NewReader(hex.EncodeToString([]byte(fixtureCLIKey)))},
		{"reader error", &failReadCLIKey{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			err := runEncrypted(ctx, args[0], args[1:], tc.input, &out)
			if !errors.Is(err, errKeyStdin) || out.Len() != 0 || strings.Contains(err.Error(), fixtureCLIKey) {
				t.Fatal("bad input accepted or leaked")
			}
			encryptedCLIMissing(t, archive)
		})
	}
	long := bytes.NewReader(bytes.Repeat([]byte("x"), 4096))
	var key [32]byte
	if err := readKeyBytes(ctx, long, &key); !errors.Is(err, errKeyStdin) || long.Len() != 4096-33 || key != ([32]byte{}) {
		t.Fatal("key input was not bounded or invalid bytes were copied")
	}
	if err := readCLIKey(ctx, strings.NewReader(fixtureCLIKey), &key); !errors.Is(err, errKeyStdin) || key != ([32]byte{}) {
		t.Fatal("non-pipe input accepted")
	}
	// Raw bytes, including NUL, LF and CR, must survive the OS pipe
	// unchanged. The key is binary; a text parser would corrupt it.
	var binaryKey [32]byte
	for i := range binaryKey {
		binaryKey[i] = byte(i)
	}
	pipe := encryptedCLIPipe(t, binaryKey[:])
	if err := readCLIKey(ctx, pipe, &key); err != nil || key != binaryKey {
		t.Fatal("binary key was rejected or transformed")
	}
	pipe.Close()
	clear(key[:])
	// The production handle policy rejects direct regular-file redirection;
	// no key file permission/identity contract is implied.
	filePath := filepath.Join(root, "synthetic-input")
	if err := os.WriteFile(filePath, []byte(fixtureCLIKey), 0600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(filePath)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err = readCLIKey(ctx, f, &key); !errors.Is(err, errKeyStdin) || key != ([32]byte{}) {
		t.Fatal("regular-file stdin accepted")
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	in := &failReadCLIKey{}
	if err = runEncrypted(canceled, args[0], args[1:], in, io.Discard); !errors.Is(err, context.Canceled) || in.reads != 0 {
		t.Fatalf("canceled command read input: %v", err)
	}
	encryptedCLIMissing(t, archive)
}

func TestCLIEncryptedHeldOpenPipeCancellation(t *testing.T) {
	for _, tc := range []struct {
		name  string
		input []byte
	}{
		{"empty", nil},
		{"partial", []byte(fixtureCLIKey[:12])},
		{"exact_without_eof", []byte(fixtureCLIKey)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, data, _, _ := encryptedCLIFixture(t)
			archive := filepath.Join(root, "must-not-exist.vodenc")
			r, w, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			defer w.Close()
			if len(tc.input) != 0 {
				if _, err := w.Write(tc.input); err != nil {
					t.Fatal(err)
				}
			}
			ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
			defer cancel()
			var out bytes.Buffer
			done := make(chan error, 1)
			go func() {
				done <- runEncrypted(ctx, "backup-encrypted", []string{"--archive", archive, "--data-dir", data, "--key-stdin"}, r, &out)
			}()
			select {
			case err := <-done:
				if !errors.Is(err, context.DeadlineExceeded) || out.Len() != 0 {
					t.Fatalf("expected cancellation without output: %v", err)
				}
			case <-time.After(3 * time.Second):
				w.Close() // release a broken implementation before failing the test
				<-done
				t.Fatal("read remained blocked after context deadline")
			}
			encryptedCLIMissing(t, archive)
			// The input belongs to the caller: cancellation cannot close it.
			if _, err := r.Stat(); err != nil {
				t.Fatal("input handle closed", err)
			}
		})
	}
}

func TestCLIEncryptedPipeRejectsMalformedBinaryBeforeEffect(t *testing.T) {
	root, data, _, _ := encryptedCLIFixture(t)
	archive := filepath.Join(root, "must-not-exist.vodenc")
	for _, key := range [][]byte{nil, []byte(fixtureCLIKey[:31]), []byte(fixtureCLIKey + "\n")} {
		_, err := encryptedCLIInvoke(t, []string{"backup-encrypted", "--archive", archive, "--data-dir", data, "--key-stdin"}, key)
		if !errors.Is(err, errKeyStdin) {
			t.Fatalf("malformed binary pipe accepted: %v", err)
		}
		encryptedCLIMissing(t, archive)
	}
}

// The child gets an inherited OS stdin handle, as the real executable does.
// In particular, Windows cannot assume this handle supports Go deadlines.
func TestCLIEncryptedInheritedPipe(t *testing.T) {
	const childMode = "VOD_TEST_INHERITED_KEY_PIPE"
	if mode := os.Getenv(childMode); mode != "" {
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer cancel()
		var key [32]byte
		defer clear(key[:])
		err := readCLIKey(ctx, os.Stdin, &key)
		switch mode {
		case "closed":
			if err != nil || string(key[:]) != fixtureCLIKey {
				t.Fatalf("inherited pipe with EOF failed: %v", err)
			}
		case "held":
			if !errors.Is(err, context.DeadlineExceeded) || key != ([32]byte{}) {
				t.Fatalf("inherited held-open pipe accepted or failed to cancel: %v", err)
			}
		default:
			t.Fatal("invalid test child mode")
		}
		return
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"closed", "held"} {
		t.Run(mode, func(t *testing.T) {
			r, w, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			defer w.Close()
			if _, err = w.Write([]byte(fixtureCLIKey)); err != nil {
				t.Fatal(err)
			}
			if mode == "closed" {
				if err = w.Close(); err != nil {
					t.Fatal(err)
				}
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, exe, "-test.run=^TestCLIEncryptedInheritedPipe$")
			cmd.Env = append(os.Environ(), childMode+"="+mode)
			cmd.Stdin = r
			out, err := cmd.CombinedOutput()
			if bytes.Contains(out, []byte(fixtureCLIKey)) {
				t.Fatal("child leaked key")
			}
			if err != nil {
				t.Fatalf("inherited pipe child: %v (%s)", err, out)
			}
		})
	}
}
