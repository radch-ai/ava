//go:build linux

package memory

import (
	"bytes"
	"fmt"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// launchVerificationSupported reports whether this platform can prove
// leftover ownership from process environments.
func launchVerificationSupported() bool { return true }

// bootIdentity returns this kernel boot's random id: PIDs from a
// previous boot are meaningless, so a record naming another boot is
// stale rather than an orphan.
func bootIdentity() string {
	b, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// procEnviron returns one process's environment. Reading another
// user's environ fails; ava's own children share its uid.
func procEnviron(pid int) (map[string]string, bool) {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/environ", pid))
	if err != nil {
		return nil, false
	}
	env := make(map[string]string)
	for _, kv := range bytes.Split(b, []byte{0}) {
		if i := bytes.IndexByte(kv, '='); i > 0 {
			env[string(kv[:i])] = string(kv[i+1:])
		}
	}
	return env, true
}

// pidHasLaunchMarker reports whether the pid's environment carries
// exactly this launch's marker.
func pidHasLaunchMarker(pid int, launchID string) bool {
	if launchID == "" {
		// An empty id matches every process whose environment lacks
		// the marker: never treat that as ownership.
		return false
	}
	env, ok := procEnviron(pid)
	if !ok {
		return false
	}
	return env["AVA_MEMORY_LAUNCH_ID"] == launchID
}

// pidAlive reports whether the pid names a runnable process: present
// in /proc and not a zombie awaiting reap. A zombie holds no listener
// and no database — it is not a leftover.
func pidAlive(pid int) bool {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return false
	}
	closer := strings.LastIndexByte(string(data), ')')
	if closer < 0 {
		return false
	}
	fields := strings.Fields(string(data)[closer+1:])
	return len(fields) > 0 && fields[0] != "Z"
}

// launchMarkerPids lists live processes carrying one launch marker —
// the leader and every descendant that inherited the environment.
func launchMarkerPids(launchID string) ([]int, error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil, fmt.Errorf("scan /proc: %w", err)
	}
	var pids []int
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid <= 0 {
			continue
		}
		if pidAlive(pid) && pidHasLaunchMarker(pid, launchID) {
			pids = append(pids, pid)
		}
	}
	return pids, nil
}

func termLeftovers(pids []int) {
	for _, pid := range pids {
		_ = syscall.Kill(pid, syscall.SIGTERM)
	}
}

func killLeftovers(pids []int) {
	for _, pid := range pids {
		_ = syscall.Kill(pid, syscall.SIGKILL)
	}
}

// waitPidsGone reports whether every listed process that still carries
// this launch's marker exited. A pid reused by an unrelated process no
// longer counts as ours.
func waitPidsGone(pids []int, launchID string, deadline time.Duration) bool {
	end := time.Now().Add(deadline)
	for {
		live := false
		for _, pid := range pids {
			if pidAlive(pid) && pidHasLaunchMarker(pid, launchID) {
				live = true
				break
			}
		}
		if !live || time.Now().After(end) {
			return !live
		}
		time.Sleep(100 * time.Millisecond)
	}
}
