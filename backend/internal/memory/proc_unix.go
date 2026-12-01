//go:build unix

package memory

import (
	"os"
	"os/exec"
	"syscall"
)

// setProcessGroup puts the runtime in its own group so teardown reaches
// its Python children and the embedded PostgreSQL it started.
func setProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

// lockFile takes a non-blocking exclusive advisory lock: the second
// process gets an error instead of a second runtime over the same data.
func lockFile(f *os.File) error {
	return syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
}

func unlockFile(f *os.File) {
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
}

// terminateProcess asks the leader to drain. Children (the embedded
// PostgreSQL) are stopped by Hindsight's own shutdown handler first; a
// leader that ignores SIGTERM is killed as a group after the grace.
func terminateProcess(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	_ = syscall.Kill(cmd.Process.Pid, syscall.SIGTERM)
}

func killGroup(cmd *exec.Cmd) error {
	if cmd == nil || cmd.Process == nil {
		return nil
	}
	return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
}
