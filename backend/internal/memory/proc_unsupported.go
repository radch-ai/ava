//go:build !linux

package memory

import (
	"os"
	"os/exec"
	"time"
)

// Platforms other than Linux do not run the local Hindsight runtime:
// ava cannot prove a stop there, so every ownership helper fails
// rather than guessing.

func localRuntimeSupported() bool { return false }

func setProcessGroup(*exec.Cmd) {}

func lockFile(*os.File) error { return errLocalUnsupported }

func unlockFile(*os.File) {}

func terminateProcess(*exec.Cmd) {}

func killGroup(*exec.Cmd) error { return errLocalUnsupported }

func terminateGroup(*exec.Cmd) error { return errLocalUnsupported }

func procStartTime(int) (string, bool) { return "", false }

func launchVerificationSupported() bool { return false }

func bootIdentity() string { return "" }

func pidHasLaunchMarker(int, string) bool { return false }

func launchMarkerPids(string) ([]int, error) {
	return nil, errLocalUnsupported
}

func termLeftovers([]int) {}

func killLeftovers([]int) {}

func waitPidsGone([]int, string, time.Duration) bool { return false }

func postmasterAlive(string) (int, bool, error) { return 0, false, errLocalUnsupported }
