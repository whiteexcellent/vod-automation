//go:build windows

package instance

import (
	"crypto/rand"
	"fmt"
	"testing"

	"golang.org/x/sys/windows"
)

func TestSetupGuardRejectsActiveSetupAndAllowsAfterRelease(t *testing.T) {
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		t.Fatal(err)
	}
	name := fmt.Sprintf(`Local\VODAutomationStudio.Setup.Test.%x`, nonce)
	if err := checkSetupInactive(name); err != nil {
		t.Fatal(err)
	}
	p, err := windows.UTF16PtrFromString(name)
	if err != nil {
		t.Fatal(err)
	}
	// An isolated test mutex does not interfere with any installed copy.
	h, err := windows.CreateMutex(nil, false, p)
	if err != nil {
		t.Fatal(err)
	}
	blocked := checkSetupInactive(name)
	if err := windows.CloseHandle(h); err != nil {
		t.Fatal(err)
	}
	if blocked == nil {
		t.Fatal("Core startup accepted a live setup guard")
	}
	if err := checkSetupInactive(name); err != nil {
		t.Fatalf("setup guard remained after closing last handle: %v", err)
	}
}
