//go:build !memoryacceptance

package memory

import "embed"

// initialInstallVersion is the release a first local installation
// provisions. Production installs the newest approved release, so a
// fresh install and the updater land on one target; the acceptance
// build is the only variant that installs an older fixture release.
func initialInstallVersion() string {
	return latestSupportedVersion()
}

// Production binaries embed only the current release's wheel lock —
// keep the file name in sync with PinnedHindsightVersion. The
// acceptance build embeds the older fixture release's lock too.
//
//go:embed lock/requirements-1.3.0.txt
var lockFS embed.FS
