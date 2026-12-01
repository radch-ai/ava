//go:build !linux

package memory

import (
	"errors"
	"time"
)

// Platforms without /proc cannot verify leftover runtime processes.
// Recovery there is an actionable refusal, never a guessed cleanup.

func launchVerificationSupported() bool { return false }

func bootIdentity() string { return "" }

func pidHasLaunchMarker(int, string) bool { return false }

func launchMarkerPids(string) ([]int, error) {
	return nil, errors.New("this platform cannot scan process environments")
}

func termLeftovers([]int) {}

func killLeftovers([]int) {}

func waitPidsGone([]int, string, time.Duration) bool { return true }
