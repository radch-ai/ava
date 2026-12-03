//go:build !ava_webui

package web

import "io/fs"

// packed reports that this binary carries no client build; `just build ava`
// compiles with the ava_webui tag.
func packed() (fs.FS, bool) {
	return nil, false
}
