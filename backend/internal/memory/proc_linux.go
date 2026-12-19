//go:build linux

package memory

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
)

// localRuntimeSupported reports whether this platform can run the
// local Hindsight runtime under ava's stop proof.
func localRuntimeSupported() bool { return true }

// setProcessGroup puts the runtime in its own group so teardown reaches
// the API's children. Embedded PostgreSQL is outside the group (pg_ctl
// starts it through setsid) and is settled by its launch marker.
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

// terminateGroup asks every process in cmd's group to drain. The
// installer's uv and python children share the group, so a cancelled
// install stops with its leader.
func terminateGroup(cmd *exec.Cmd) error {
	if cmd == nil || cmd.Process == nil {
		return nil
	}
	err := syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
	if errors.Is(err, syscall.ESRCH) {
		return os.ErrProcessDone
	}
	return err
}

// procStartTime reads a PID's start time in clock ticks (the /proc stat
// starttime field). It identifies the process behind the number: a
// recycled PID reports a different value and must never be swept as
// ours. procStartSeconds converts it to whole Unix seconds.
func procStartTime(pid int) (string, bool) {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return "", false
	}
	closer := strings.LastIndexByte(string(data), ')')
	if closer < 0 {
		return "", false
	}
	fields := strings.Fields(string(data)[closer+1:])
	// fields: state ppid pgrp session tty tpgid flags minflt ... —
	// starttime is field 22 of stat, i.e. index 19 after comm.
	if len(fields) < 20 {
		return "", false
	}
	return fields[19], true
}
