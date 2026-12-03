// Package web serves the SvelteKit adapter-static build of the ava web client.
//
// The build is packed into the binary with the ava_webui build tag (embed.go);
// builds without the tag carry a nil stub and report ErrNotPacked. The handler
// answers browser navigations with the SPA fallback, so deep links work without
// a server-side route table.
package web

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"
)

// fallbackFile is the SPA shell; adapter-static emits it for fallback URLs.
const fallbackFile = "200.html"

// immutablePrefix holds the content-hashed assets: a name under it never
// changes between builds.
const immutablePrefix = "_app/immutable/"

// ErrNotPacked is returned by Packed when the binary was built without the
// ava_webui tag.
var ErrNotPacked = errors.New("web UI is not packed in this binary — rebuild with `just build ava`")

// Packed returns a handler serving the embedded client, or ErrNotPacked when
// this binary carries no build.
func Packed() (http.Handler, error) {
	fsys, ok := packed()
	if !ok {
		return nil, ErrNotPacked
	}
	return NewHandler(fsys)
}

// NewHandler returns a handler serving the adapter-static build rooted at
// fsys. It fails when the fallback page is missing or unreadable, so a broken
// build surfaces at startup instead of on the first deep link.
func NewHandler(fsys fs.FS) (http.Handler, error) {
	shell, err := fs.ReadFile(fsys, fallbackFile)
	if err != nil {
		return nil, fmt.Errorf("web: read %s: %w", fallbackFile, err)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}

		// SvelteKit's default trailingSlash: 'never' — /login/ is not a
		// route. Its prerendered pages reference assets relatively
		// (./_app/...), so login.html served at /login/ would request
		// /login/_app/... and receive the fallback for every script.
		if r.URL.Path != "/" && strings.HasSuffix(r.URL.Path, "/") {
			target := (&url.URL{Path: path.Clean("/" + r.URL.Path), RawQuery: r.URL.RawQuery}).String()
			http.Redirect(w, r, target, http.StatusPermanentRedirect)
			return
		}

		name, found, err := resolve(fsys, path.Clean("/"+r.URL.Path))
		if err != nil {
			// A filesystem error is not a missing route: never answer it
			// with the fallback.
			http.Error(w, "internal server error", http.StatusInternalServerError)
			return
		}
		if found {
			f, err := fsys.Open(name)
			if err != nil {
				http.Error(w, "internal server error", http.StatusInternalServerError)
				return
			}
			defer func() { _ = f.Close() }()
			fi, err := f.Stat()
			rs, ok := f.(io.ReadSeeker)
			if err != nil || !ok {
				http.Error(w, "internal server error", http.StatusInternalServerError)
				return
			}
			if cache := cacheControl(name); cache != "" {
				w.Header().Set("Cache-Control", cache)
			}
			// ServeContent takes the resolved name: ServeFileFS would
			// re-derive it from r.URL.Path, redirecting /index.html and
			// rejecting ../ segments this lookup already settled.
			http.ServeContent(w, r, name, fi.ModTime(), rs)
			return
		}

		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		// A zero modtime keeps ServeContent from emitting Last-Modified;
		// it still handles HEAD and ranges.
		http.ServeContent(w, r, fallbackFile, time.Time{}, bytes.NewReader(shell))
	}), nil
}

// resolve maps a cleaned, slash-rooted request path to a regular file in the
// build: the exact entry, then name+".html", then name+"/index.html". That
// covers hashed assets, adapter-static's flat prerendered pages (login.html)
// and directory-style pages (docs/index.html). found is false when no
// candidate exists or any path element starts with a dot; a name the
// filesystem rejects (an invalid-UTF-8 URL, e.g. /%ff) counts as not found;
// any other filesystem error aborts resolution.
func resolve(fsys fs.FS, urlPath string) (name string, found bool, err error) {
	name = strings.TrimPrefix(urlPath, "/")
	if strings.HasPrefix(name, ".") || strings.Contains(name, "/.") {
		// Dot-files ride along in `all:build` (a vite manifest,
		// .DS_Store) and are neither pages nor assets.
		return "", false, nil
	}
	// "/" is the homepage: index.html or the fallback, nothing else.
	candidates := []string{"index.html"}
	if name != "" {
		candidates = []string{name, name + ".html", name + "/index.html"}
	}
	for _, candidate := range candidates {
		fi, statErr := fs.Stat(fsys, candidate)
		switch {
		case statErr == nil && fi.Mode().IsRegular():
			return candidate, true, nil
		case statErr == nil:
			// A directory is not a page: try its index file next.
		case errors.Is(statErr, fs.ErrNotExist), errors.Is(statErr, fs.ErrInvalid):
			// Try the next candidate. An invalid name is a client side
			// mistake, not a server error: the SPA router answers it like
			// any other unmatched route.
		default:
			return "", false, statErr
		}
	}
	return "", false, nil
}

// cacheControl answers the Cache-Control header for a served file: hashed
// assets never change, entry points change with every build.
func cacheControl(name string) string {
	switch {
	case strings.HasPrefix(name, immutablePrefix):
		return "public, max-age=31536000, immutable"
	case strings.HasSuffix(name, ".html"):
		return "no-cache"
	default:
		return ""
	}
}
