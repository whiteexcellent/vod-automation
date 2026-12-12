package remote

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
)

func makeDirectoryLink(t *testing.T, link, target string) {
	t.Helper()
	if err := os.Symlink(target, link); err == nil {
		return
	} else if runtime.GOOS == "windows" {
		output, junctionErr := exec.Command("cmd.exe", "/c", "mklink", "/J", link, target).CombinedOutput()
		if junctionErr == nil {
			return
		}
		t.Skipf("directory symlink/junction is unavailable: symlink=%v junction=%v (%s)", err, junctionErr, output)
	} else {
		t.Skipf("directory symlinks are unavailable: %v", err)
	}
}

func TestOpenDirectoryRootRejectsPathReplacement(t *testing.T) {
	t.Run("replacement directory", func(t *testing.T) {
		base := t.TempDir()
		path := filepath.Join(base, "root")
		replacement := filepath.Join(base, "replacement")
		moved := filepath.Join(base, "original")
		if err := os.Mkdir(path, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(replacement, 0700); err != nil {
			t.Fatal(err)
		}
		snapshot, err := os.OpenRoot(path)
		if err != nil {
			t.Fatal(err)
		}
		observed, err := snapshot.Stat(".")
		if closeErr := snapshot.Close(); err == nil {
			err = closeErr
		}
		if err != nil {
			t.Fatal(err)
		}
		if err = os.Rename(path, moved); err != nil {
			t.Fatal(err)
		}
		if err = os.Rename(replacement, path); err != nil {
			t.Fatal(err)
		}
		root, err := openDirectoryRootFromInfo(path, observed)
		if root != nil {
			_ = root.Close()
			t.Fatal("opened a different directory after the path changed")
		}
		if !errors.Is(err, ErrConflict) {
			t.Fatalf("replacement error = %v, want ErrConflict", err)
		}
	})

	t.Run("replacement symlink", func(t *testing.T) {
		base := t.TempDir()
		path := filepath.Join(base, "root")
		target := filepath.Join(base, "target")
		moved := filepath.Join(base, "original")
		if err := os.Mkdir(path, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(target, 0700); err != nil {
			t.Fatal(err)
		}
		snapshot, err := os.OpenRoot(path)
		if err != nil {
			t.Fatal(err)
		}
		observed, err := snapshot.Stat(".")
		if closeErr := snapshot.Close(); err == nil {
			err = closeErr
		}
		if err != nil {
			t.Fatal(err)
		}
		if err = os.Rename(path, moved); err != nil {
			t.Fatal(err)
		}
		makeDirectoryLink(t, path, target)
		root, err := openDirectoryRootFromInfo(path, observed)
		if root != nil {
			_ = root.Close()
			t.Fatal("opened a symlink target after the path changed")
		}
		if err == nil {
			t.Fatal("accepted a replacement symlink")
		}
	})

	t.Run("static symlink", func(t *testing.T) {
		base := t.TempDir()
		path := filepath.Join(base, "root")
		target := filepath.Join(base, "target")
		if err := os.Mkdir(target, 0700); err != nil {
			t.Fatal(err)
		}
		makeDirectoryLink(t, path, target)
		root, err := openDirectoryRoot(path)
		if root != nil {
			_ = root.Close()
			t.Fatal("opened a symlinked storage root")
		}
		if err == nil {
			t.Fatal("accepted a static symlink")
		}
	})
}

func TestResumableConcurrentDuplicateAppendIsIdempotent(t *testing.T) {
	ctx := context.Background()
	s, r, _, _ := resumableFixture(t, 4<<20)
	c, _ := resumableTLS(t, s, r, nil)
	cred, lease := resumableClaim(t, s, r, c, "concurrent-duplicate", true)
	data := bytes.Repeat([]byte("concurrent-chunk"), 4096)
	manifest := beginRequest(lease, data)
	if _, err := c.BeginResumableArtifact(ctx, cred.Bearer, manifest); err != nil {
		t.Fatal(err)
	}
	request := resumableAppendFixture(lease, 0, data)
	type outcome struct {
		status ResumableArtifactStatus
		err    error
	}
	results := make(chan outcome, 2)
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			status, err := c.AppendResumableArtifact(ctx, cred.Bearer, request)
			results <- outcome{status: status, err: err}
		}()
	}
	wg.Wait()
	close(results)
	var first ResumableArtifactStatus
	for result := range results {
		if result.err != nil {
			t.Fatalf("concurrent append: %v", result.err)
		}
		if first.JobID == "" {
			first = result.status
		} else if result.status != first {
			t.Fatalf("duplicate acknowledgements differ: %+v vs %+v", first, result.status)
		}
	}
	if first.Received != int64(len(data)) || first.PrefixProof != nextPrefixProof(emptyPrefixProof, 0, int64(len(data)), digest(data)) {
		t.Fatalf("unexpected durable progress: %+v", first)
	}
	var receipts int
	if err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM resumable_artifact_receipts WHERE job_id=?", lease.JobID).Scan(&receipts); err != nil || receipts != 1 {
		t.Fatalf("receipt count = %d, err = %v; want one", receipts, err)
	}
}
