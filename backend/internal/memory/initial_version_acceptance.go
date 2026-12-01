//go:build memoryacceptance

package memory

import "embed"

// acceptanceInitialInstallVersion is the older Hindsight release the
// opt-in memoryacceptance build installs first, so the acceptance
// journey's upgrade stage exercises a genuine 1.2.3 → 1.3.0
// transition through the real updater. It is deliberately absent from
// supportedVersions: the updater's target stays the newest approved
// release, and this fixture never becomes a production offering or a
// public install-version selector.
const acceptanceInitialInstallVersion = "1.2.3"

// initialInstallVersion is the acceptance build's first-install target.
func initialInstallVersion() string {
	return acceptanceInitialInstallVersion
}

// Both releases' locks: the fixture for the first install, the current
// one for the upgrade stage.
//
//go:embed lock/requirements-1.2.3.txt lock/requirements-1.3.0.txt
var lockFS embed.FS
