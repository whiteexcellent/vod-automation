//go:build windows || linux

package childproc

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestContainedChildHelper(t *testing.T) {
	mode := os.Getenv("VOD_CHILDPROC_FIXTURE_MODE")
	if mode == "" {
		t.Skip("isolated helper")
	}
	dir := os.Getenv("VOD_CHILDPROC_FIXTURE_DIR")
	if mode == "child" {
		if e := os.WriteFile(filepath.Join(dir, "child.pid"), []byte(strconv.Itoa(os.Getpid())), 0600); e != nil {
			t.Fatal(e)
		}
		time.Sleep(20 * time.Second)
		if e := os.WriteFile(filepath.Join(dir, "escaped"), []byte("unexpected"), 0600); e != nil {
			t.Fatal(e)
		}
		return
	}
	bin, e := os.Executable()
	if e != nil {
		t.Fatal(e)
	}
	cmd := exec.Command(bin, "-test.run=^TestContainedChildHelper$")
	cmd.Env = append(os.Environ(), "VOD_CHILDPROC_FIXTURE_MODE=child")
	if e = Run(cmd); e != nil {
		t.Fatal(e)
	}
}

func TestContainedChildDiesWithParent(t *testing.T) {
	dir := t.TempDir()
	bin, e := os.Executable()
	if e != nil {
		t.Fatal(e)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	parent := exec.CommandContext(ctx, bin, "-test.run=^TestContainedChildHelper$", "-test.v")
	parent.Env = append(os.Environ(), "VOD_CHILDPROC_FIXTURE_MODE=parent", "VOD_CHILDPROC_FIXTURE_DIR="+dir)
	log, e := os.Create(filepath.Join(dir, "parent.log"))
	if e != nil {
		t.Fatal(e)
	}
	defer log.Close()
	parent.Stdout = log
	parent.Stderr = log
	if e = parent.Start(); e != nil {
		t.Fatal(e)
	}
	done := make(chan error, 1)
	go func() { done <- parent.Wait() }()
	defer parent.Process.Kill()
	var pid int
	for {
		raw, e := os.ReadFile(filepath.Join(dir, "child.pid"))
		if e == nil {
			pid, e = strconv.Atoi(strings.TrimSpace(string(raw)))
			if e == nil && pid > 0 {
				break
			}
		}
		select {
		case e := <-done:
			b, _ := os.ReadFile(log.Name())
			t.Fatalf("helper exited early: %v %s", e, b)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(20 * time.Millisecond):
		}
	}
	wait, e := observeChildExit(pid)
	if e != nil {
		t.Fatal(e)
	}
	// Child pid is emitted before the parent may finish assigning the Windows
	// Job Object. Give the attach operation a bounded interval.
	time.Sleep(250 * time.Millisecond)
	if e = parent.Process.Kill(); e != nil {
		t.Fatal(e)
	}
	<-done
	if e = wait(); e != nil {
		t.Fatalf("child %d survived parent termination: %v", pid, e)
	}
	if _, e = os.Stat(filepath.Join(dir, "escaped")); !os.IsNotExist(e) {
		t.Fatal(fmt.Errorf("child escaped containment: %v", e))
	}
	t.Log("actual parent process killed; attached child terminated")
}
