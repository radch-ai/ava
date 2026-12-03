//go:build ava_webui

package web

import (
	"embed"
	"io/fs"
)

// dist holds the client build produced by `just build ava` (vite's build/
// directory). The all: prefix is required because go:embed skips names
// beginning with `_`, and SvelteKit emits _app/.
//
//go:embed all:build
var dist embed.FS

// packed exposes the embedded build to the handler. fs.Sub only rejects an
// invalid name, and "build" is fixed, so its error is unreachable.
func packed() (fs.FS, bool) {
	sub, _ := fs.Sub(dist, "build")
	return sub, true
}
