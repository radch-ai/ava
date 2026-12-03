package web

import (
	"errors"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
)

const (
	bodyIndex    = "<!doctype html><title>index</title>"
	bodyFallback = "<!doctype html><title>fallback</title>"
	bodyLogin    = "<!doctype html><title>login</title>"
	bodyDocs     = "<!doctype html><title>docs</title>"
	bodyScript   = "console.log(1)"
	bodyIcon     = "<svg/>"
	bodyHidden   = "hidden"
)

// fixture mirrors an adapter-static build: a prerendered homepage, the SPA
// fallback, a flat prerendered page, a directory-style page, hashed assets and
// the dot-files `all:build` would pack.
func fixture() fstest.MapFS {
	return fstest.MapFS{
		"index.html":            {Data: []byte(bodyIndex)},
		"200.html":              {Data: []byte(bodyFallback)},
		"login.html":            {Data: []byte(bodyLogin)},
		"docs/index.html":       {Data: []byte(bodyDocs)},
		"_app/immutable/app.js": {Data: []byte(bodyScript)},
		"favicon.svg":           {Data: []byte(bodyIcon)},
		".vite/manifest.json":   {Data: []byte(bodyHidden)},
		"docs/.DS_Store":        {Data: []byte(bodyHidden)},
	}
}

func newTestHandler(t *testing.T, fsys fs.FS) http.Handler {
	t.Helper()
	h, err := NewHandler(fsys)
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}
	return h
}

// do serves one request against h, carrying header values when given.
func do(h http.Handler, method, target string, header map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, nil)
	for k, v := range header {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestNewHandler(t *testing.T) {
	const (
		immutable = "public, max-age=31536000, immutable"
		noCache   = "no-cache"
		htmlType  = "text/html; charset=utf-8"
	)
	cases := []struct {
		name   string
		method string
		target string
		header map[string]string
		status int
		body   string
		cache  string
		ctype  string
		allow  string
	}{
		{name: "homepage serves index", method: http.MethodGet, target: "/", status: 200, body: bodyIndex, cache: noCache, ctype: htmlType},
		{name: "head homepage has no body", method: http.MethodHead, target: "/", status: 200, cache: noCache, ctype: htmlType},
		{name: "index.html is served as is", method: http.MethodGet, target: "/index.html", status: 200, body: bodyIndex, cache: noCache, ctype: htmlType},
		{name: "hashed asset is immutable", method: http.MethodGet, target: "/_app/immutable/app.js", status: 200, body: bodyScript, cache: immutable},
		{name: "other assets carry no cache header", method: http.MethodGet, target: "/favicon.svg", status: 200, body: bodyIcon},
		{name: "flat prerendered page wins", method: http.MethodGet, target: "/login", status: 200, body: bodyLogin, cache: noCache, ctype: htmlType},
		{name: "directory prerendered page wins", method: http.MethodGet, target: "/docs", status: 200, body: bodyDocs, cache: noCache, ctype: htmlType},
		{name: "directory index file is served", method: http.MethodGet, target: "/docs/index.html", status: 200, body: bodyDocs, cache: noCache, ctype: htmlType},
		{name: "bare directory falls back", method: http.MethodGet, target: "/_app", status: 200, body: bodyFallback, cache: noCache, ctype: htmlType},
		{name: "deep link falls back", method: http.MethodGet, target: "/agent/_superagent", status: 200, body: bodyFallback, cache: noCache, ctype: htmlType},
		{name: "head deep link has no body", method: http.MethodHead, target: "/agent/_superagent", status: 200, cache: noCache, ctype: htmlType},
		{name: "range on fallback", method: http.MethodGet, target: "/agent/x", header: map[string]string{"Range": "bytes=0-3"}, status: http.StatusPartialContent, body: "<!do", cache: noCache, ctype: htmlType},
		{name: "dots do not restrict fallback", method: http.MethodGet, target: "/plugins/catalog/a.b", header: map[string]string{"Accept": "application/json"}, status: 200, body: bodyFallback, cache: noCache, ctype: htmlType},
		{name: "missing asset falls back without immutable caching", method: http.MethodGet, target: "/_app/immutable/missing.js", status: 200, body: bodyFallback, cache: noCache, ctype: htmlType},
		{name: "missing icon falls back", method: http.MethodGet, target: "/favicon.ico", status: 200, body: bodyFallback, cache: noCache, ctype: htmlType},
		{name: "traversal stays inside the build", method: http.MethodGet, target: "/../etc/passwd", status: 200, body: bodyFallback, cache: noCache, ctype: htmlType},
		{name: "traversal to an existing page serves it", method: http.MethodGet, target: "/../login", status: 200, body: bodyLogin, cache: noCache, ctype: htmlType},
		{name: "dot-file falls back", method: http.MethodGet, target: "/.vite/manifest.json", status: 200, body: bodyFallback, cache: noCache, ctype: htmlType},
		{name: "nested dot-file falls back", method: http.MethodGet, target: "/docs/.DS_Store", status: 200, body: bodyFallback, cache: noCache, ctype: htmlType},
		{name: "post is rejected", method: http.MethodPost, target: "/", status: http.StatusMethodNotAllowed, body: "method not allowed\n", allow: "GET, HEAD"},
	}
	h := newTestHandler(t, fixture())
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := do(h, tc.method, tc.target, tc.header)
			if rec.Code != tc.status {
				t.Fatalf("status = %d, want %d (body %q)", rec.Code, tc.status, rec.Body.String())
			}
			if tc.body != "" && rec.Body.String() != tc.body {
				t.Errorf("body = %q, want %q", rec.Body.String(), tc.body)
			}
			if tc.body == "" && rec.Body.Len() != 0 {
				t.Errorf("body = %q, want empty", rec.Body.String())
			}
			if got := rec.Header().Get("Cache-Control"); got != tc.cache {
				t.Errorf("Cache-Control = %q, want %q", got, tc.cache)
			}
			if tc.ctype != "" {
				if got := rec.Header().Get("Content-Type"); got != tc.ctype {
					t.Errorf("Content-Type = %q, want %q", got, tc.ctype)
				}
			}
			if got := rec.Header().Get("Allow"); got != tc.allow {
				t.Errorf("Allow = %q, want %q", got, tc.allow)
			}
		})
	}
}

// A build with the fallback but no prerendered homepage still serves "/".
func TestNewHandlerWithoutIndex(t *testing.T) {
	fsys := fstest.MapFS{
		"200.html": {Data: []byte(bodyFallback)},
	}
	h := newTestHandler(t, fsys)
	rec := do(h, http.MethodGet, "/", nil)
	if rec.Code != 200 || rec.Body.String() != bodyFallback {
		t.Fatalf("GET / = %d %q, want 200 %q", rec.Code, rec.Body.String(), bodyFallback)
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-cache" {
		t.Errorf("Cache-Control = %q, want no-cache", got)
	}
}

// A trailing slash is not a route (SvelteKit's default trailingSlash:
// 'never'): the prerendered page references its assets relatively, so
// served at /login/ it would request /login/_app/... and render nothing.
func TestNewHandlerTrailingSlashRedirects(t *testing.T) {
	h := newTestHandler(t, fixture())
	for _, tc := range []struct{ target, location string }{
		{"/login/", "/login"},
		{"/docs/", "/docs"},
		{"/agent/x/?q=1", "/agent/x?q=1"},
		{"//evil.com/", "/evil.com"},
	} {
		rec := do(h, http.MethodGet, tc.target, nil)
		if rec.Code != http.StatusPermanentRedirect || rec.Header().Get("Location") != tc.location {
			t.Errorf("GET %s = %d %q, want 308 %q", tc.target, rec.Code, rec.Header().Get("Location"), tc.location)
		}
	}
}

// A build without the fallback page is a broken build, reported at construction.
func TestNewHandlerRequiresFallback(t *testing.T) {
	if _, err := NewHandler(fstest.MapFS{}); err == nil {
		t.Fatal("NewHandler without 200.html = nil error")
	}
}

// failingFS answers chosen names with filesystem errors.
type failingFS struct{ fs.FS }

func (f failingFS) Open(name string) (fs.File, error) {
	switch name {
	case "boom.txt":
		return nil, errors.New("disk on fire")
	case "bad-utf8":
		// What the packed FS returns for an invalid name (/%ff): fs.Sub rejects it.
		return nil, fs.ErrInvalid
	}
	return f.FS.Open(name)
}

// A real filesystem error must not be masked by the SPA fallback.
func TestNewHandlerFilesystemError(t *testing.T) {
	h := newTestHandler(t, failingFS{fixture()})
	rec := do(h, http.MethodGet, "/boom.txt", nil)
	if rec.Code != 500 {
		t.Fatalf("status = %d, want 500 (body %q)", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), bodyFallback) {
		t.Errorf("body = %q, want no fallback", rec.Body.String())
	}
}

// A name the filesystem rejects — an invalid-UTF-8 URL such as /%ff arrives
// decoded in URL.Path — is an unmatched route, not a server error. MapFS
// accepts any name, so this exercises the fs.ErrInvalid branch the packed FS
// takes (fs.Sub, io/fs/sub.go); embed.FS itself answers ErrNotExist.
func TestNewHandlerInvalidNameFallsBack(t *testing.T) {
	h := newTestHandler(t, failingFS{fixture()})
	rec := do(h, http.MethodGet, "/bad-utf8", nil)
	if rec.Code != 200 || rec.Body.String() != bodyFallback {
		t.Fatalf("GET /bad-utf8 = %d %q, want 200 %q", rec.Code, rec.Body.String(), bodyFallback)
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-cache" {
		t.Errorf("Cache-Control = %q, want no-cache", got)
	}
}
