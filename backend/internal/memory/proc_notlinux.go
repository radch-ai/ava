//go:build !linux

package memory

import (
	"os/exec"
	"time"
)

// waitGroupGone has no /proc group view off Linux; the bounded
// direct-child wait in stopProcess is all this platform gets. This is
// the documented weaker guarantee, not an observed group-wide
// confirmation.
func waitGroupGone(*exec.Cmd, time.Duration) error { return nil }

// procStartTime cannot verify identity off Linux; callers proceed
// without the recycle check rather than refusing teardown.
func procStartTime(int) (string, bool) { return "", false }
