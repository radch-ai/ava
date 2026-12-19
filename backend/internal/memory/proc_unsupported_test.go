//go:build !linux

package memory

import (
	"os"
	"os/exec"
	"testing"
)

func TestUnsupportedStubsFail(t *testing.T) {
	if localRuntimeSupported() {
		t.Fatal("localRuntimeSupported() = true off Linux")
	}
	f, err := os.CreateTemp(t.TempDir(), "lock")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	if err := lockFile(f); err == nil {
		t.Fatal("lockFile succeeded off Linux")
	}
	if _, err := launchMarkerPids("launch"); err == nil {
		t.Fatal("launchMarkerPids succeeded off Linux")
	}
	if err := killGroup(exec.Command("true")); err == nil {
		t.Fatal("killGroup succeeded off Linux")
	}
	if waitPidsGone([]int{1}, "launch", 0) {
		t.Fatal("waitPidsGone reported the process gone off Linux")
	}
}
