//go:build linux

package memory

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// waitGroupGone blocks until no live process remains in cmd's process
// group. A dying embedded PostgreSQL must be fully gone before its
// state directory is snapshotted or reused; a deadline expiry is a
// failure, never a silent success.
func waitGroupGone(cmd *exec.Cmd, deadline time.Duration) error {
	if cmd == nil || cmd.Process == nil {
		return nil
	}
	pgid := cmd.Process.Pid
	end := time.Now().Add(deadline)
	for {
		entries, err := os.ReadDir("/proc")
		if err != nil {
			return fmt.Errorf("scan /proc: %w", err)
		}
		member := false
		for _, entry := range entries {
			pid, err := strconv.Atoi(entry.Name())
			if err != nil || pid <= 0 {
				continue
			}
			data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
			if err != nil {
				continue
			}
			// comm can contain spaces and parentheses; the pgid is the
			// third field after the closing paren of comm.
			closer := strings.LastIndexByte(string(data), ')')
			if closer < 0 {
				continue
			}
			fields := strings.Fields(string(data)[closer+1:])
			if len(fields) < 3 {
				continue
			}
			if g, err := strconv.Atoi(fields[2]); err == nil && g == pgid {
				member = true
				break
			}
		}
		if !member {
			return nil
		}
		if time.Now().After(end) {
			return errors.New("the runtime process group still has live members")
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// procStartTime reads a PID's start time (the /proc stat starttime
// field). It identifies the process behind the number: a recycled PID
// reports a different value and must never be swept as ours.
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
