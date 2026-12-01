//go:build !unix

package memory

import (
	"os"
	"os/exec"
)

// Process groups do not exist here; the direct child is signalled.

func setProcessGroup(*exec.Cmd) {}

// lockFile/unlockFile are no-ops on platforms without flock: teardown
// still bounds the direct child.
func lockFile(*os.File) error { return nil }

func unlockFile(*os.File) {}

func terminateProcess(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	_ = cmd.Process.Kill()
}

func killGroup(cmd *exec.Cmd) error {
	terminateProcess(cmd)
	return nil
}
