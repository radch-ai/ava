package catalog

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fakeRegistry serves exact-name lookups from a name->response map and
// counts requests so tests can assert the refresh never skipped the
// network for manifest validation failures.
type fakeRefreshRegistry struct {
	t        *testing.T
	resps    map[string]string // canonical name -> full response body
	statuses map[string]int    // canonical name -> HTTP status (default 200)
	hits     int
	paths    []string
}

func newFakeRefreshRegistry(t *testing.T) *fakeRefreshRegistry {
	return &fakeRefreshRegistry{t: t, resps: map[string]string{}, statuses: map[string]int{}}
}

func (f *fakeRefreshRegistry) start() *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.hits++
		f.paths = append(f.paths, r.URL.EscapedPath())
		name, ok := nameFromPath(r.URL.EscapedPath())
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		body, ok := f.resps[name]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		status := f.statuses[name]
		if status == 0 {
			status = http.StatusOK
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
}

// nameFromPath reverses /v0.1/servers/<escaped name>/versions/latest.
func nameFromPath(escaped string) (string, bool) {
	if !strings.HasPrefix(escaped, "/v0.1/servers/") || !strings.HasSuffix(escaped, "/versions/latest") {
		return "", false
	}
	seg := strings.TrimSuffix(strings.TrimPrefix(escaped, "/v0.1/servers/"), "/versions/latest")
	if seg == "" {
		return "", false
	}
	name, err := url.PathUnescape(seg)
	if err != nil {
		return "", false
	}
	return name, true
}

// entryBody renders the published envelope: server facts plus the
// official lifecycle block.
func entryBody(name, title, status string, iconSrcs ...string) string {
	icons := make([]string, 0, len(iconSrcs))
	for _, src := range iconSrcs {
		icons = append(icons, fmt.Sprintf(`{"src": %q}`, src))
	}
	iconsJSON := "[]"
	if len(icons) > 0 {
		iconsJSON = "[" + strings.Join(icons, ",") + "]"
	}
	return fmt.Sprintf(`{
		"server": {
			"name": %q,
			"title": %q,
			"description": "Docs for %s",
			"websiteUrl": "https://%s.example.com",
			"repository": {"url": "https://github.com/%s"},
			"packages": [{"transport": {"type": "stdio"}}],
			"icons": %s
		},
		"_meta": {"io.modelcontextprotocol.registry/official": {"status": %q}}
	}`, name, title, name, name, name, iconsJSON, status)
}

func writeManifest(t *testing.T, names ...string) string {
	t.Helper()
	data, err := json.Marshal(names)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "featured.json")
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func runRefresh(t *testing.T, baseURL, manifest, output string) error {
	t.Helper()
	return Refresh(context.Background(), RefreshOptions{
		BaseURL:      baseURL,
		ManifestPath: manifest,
		OutputPath:   output,
	})
}

func TestParseManifestRejectsMalformed(t *testing.T) {
	for name, raw := range map[string]string{
		"non-array":        `{"names": []}`,
		"garbage":          `not json`,
		"empty name":       `["io.github.a/x", ""]`,
		"padded name":      `[" io.github.a/x"]`,
		"trailing space":   `["io.github.a/x "]`,
		"internal space":   `["io.github.a /x"]`,
		"duplicate name":   `["io.github.a/x", "io.github.a/x"]`,
		"non-string entry": `["io.github.a/x", 5]`,
	} {
		if _, err := ParseManifest([]byte(raw)); err == nil {
			t.Errorf("%s: ParseManifest(%q) = nil error, want rejection", name, raw)
		}
	}
	names, err := ParseManifest([]byte(`["io.github.a/x","io.github.b/y"]`))
	if err != nil || len(names) != 2 || names[0] != "io.github.a/x" {
		t.Fatalf("ParseManifest valid = %v, %v", names, err)
	}
}

func TestRefreshPreservesManifestOrderAndIsDeterministic(t *testing.T) {
	fake := newFakeRefreshRegistry(t)
	fake.resps["io.github.a/one"] = entryBody("io.github.a/one", "One", "active", "https://a.example/icon.png")
	fake.resps["io.github.b/two"] = entryBody("io.github.b/two", "Two", "active")
	fake.resps["com.three/mcp"] = entryBody("com.three/mcp", "Three", "active", "http://insecure.example/icon.png")
	srv := fake.start()
	defer srv.Close()

	manifest := writeManifest(t, "io.github.b/two", "com.three/mcp", "io.github.a/one")
	dir := t.TempDir()
	first := filepath.Join(dir, "featured.snapshot.json")
	second := filepath.Join(dir, "again.json")

	if err := runRefresh(t, srv.URL, manifest, first); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	if err := runRefresh(t, srv.URL, manifest, second); err != nil {
		t.Fatalf("second refresh: %v", err)
	}

	a, err := os.ReadFile(first)
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(second)
	if err != nil {
		t.Fatal(err)
	}
	if string(a) != string(b) {
		t.Fatalf("refresh output not deterministic:\n%s\n---\n%s", a, b)
	}
	if a[len(a)-1] != '\n' {
		t.Fatalf("snapshot must end with a newline")
	}

	var entries []catalogServerJSON
	if err := json.Unmarshal(a, &entries); err != nil {
		t.Fatalf("snapshot JSON: %v", err)
	}
	if len(entries) != 3 {
		t.Fatalf("entries = %d, want 3", len(entries))
	}
	if entries[0].Name != "io.github.b/two" || entries[1].Name != "com.three/mcp" || entries[2].Name != "io.github.a/one" {
		t.Fatalf("order = %v, %v, %v — want manifest order", entries[0].Name, entries[1].Name, entries[2].Name)
	}
	if entries[0].Title != "Two" {
		t.Fatalf("entry 0 = %+v", entries[0])
	}
	if entries[2].IconURL != "https://a.example/icon.png" {
		t.Fatalf("https icon = %q, want kept", entries[2].IconURL)
	}
	if entries[1].IconURL != "" {
		t.Fatalf("non-https icon = %q, want dropped", entries[1].IconURL)
	}
}

// Refresh follows redirects only within the original scheme and
// host, and only a handful of hops: a same-host scheme downgrade and
// a same-host redirect loop both fail the refresh before any output
// is written.
func TestRefreshRejectsSchemeDowngradeAndRedirectLoops(t *testing.T) {
	for _, tc := range []struct {
		name    string
		handler http.HandlerFunc
	}{
		{
			name: "scheme downgrade",
			handler: func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, "https://"+r.Host+r.URL.RequestURI(), http.StatusFound)
			},
		},
		{
			name: "redirect loop",
			handler: func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, r.URL.RequestURI(), http.StatusFound)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(tc.handler)
			defer srv.Close()
			manifest := writeManifest(t, "io.github.a/x")
			out := filepath.Join(t.TempDir(), "featured.snapshot.json")
			if err := runRefresh(t, srv.URL, manifest, out); err == nil {
				t.Fatalf("%s: redirect not rejected", tc.name)
			}
			if _, err := os.Stat(out); !os.IsNotExist(err) {
				t.Fatalf("%s: output must not exist after redirect failure", tc.name)
			}
		})
	}
}

// catalogServerJSON mirrors the card fields the snapshot asserts on.
type catalogServerJSON struct {
	Name        string `json:"name"`
	Title       string `json:"title"`
	Description string `json:"description"`
	IconURL     string `json:"iconUrl"`
}

func TestRefreshLateFailureLeavesSnapshotUnchanged(t *testing.T) {
	fake := newFakeRefreshRegistry(t)
	fake.resps["io.github.a/one"] = entryBody("io.github.a/one", "One", "active")
	fake.resps["io.github.b/two"] = entryBody("io.github.b/two", "Two", "active")
	// three resolves 404 — the last entry, after two successes.
	srv := fake.start()
	defer srv.Close()

	dir := t.TempDir()
	manifest := writeManifest(t, "io.github.a/one", "io.github.b/two", "io.github.c/gone")
	output := filepath.Join(dir, "featured.snapshot.json")
	if err := os.WriteFile(output, []byte("previous-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := runRefresh(t, srv.URL, manifest, output); err == nil {
		t.Fatal("refresh with a missing entry = nil error, want failure naming the entry")
	} else if !strings.Contains(err.Error(), "io.github.c/gone") {
		t.Fatalf("error %q does not name the offending entry", err)
	}
	got, err := os.ReadFile(output)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "previous-bytes" {
		t.Fatalf("output = %q, want previous bytes untouched", got)
	}
	leftovers, _ := filepath.Glob(filepath.Join(dir, ".featured.snapshot*"))
	if len(leftovers) != 0 {
		t.Fatalf("temp files left behind: %v", leftovers)
	}
}

func TestRefreshRejectsNameMismatch(t *testing.T) {
	fake := newFakeRefreshRegistry(t)
	// The response for the requested name carries a different identity.
	fake.resps["io.github.a/one"] = entryBody("io.github.a/other", "One", "active")
	srv := fake.start()
	defer srv.Close()

	manifest := writeManifest(t, "io.github.a/one")
	if err := runRefresh(t, srv.URL, manifest, filepath.Join(t.TempDir(), "out.json")); err == nil {
		t.Fatal("identity mismatch = nil error, want failure")
	}
}

func TestRefreshRejectsInactiveLifecycle(t *testing.T) {
	fake := newFakeRefreshRegistry(t)
	fake.resps["io.github.a/one"] = entryBody("io.github.a/one", "One", "deprecated")
	srv := fake.start()
	defer srv.Close()

	manifest := writeManifest(t, "io.github.a/one")
	err := runRefresh(t, srv.URL, manifest, filepath.Join(t.TempDir(), "out.json"))
	if err == nil || !strings.Contains(err.Error(), "deprecated") {
		t.Fatalf("inactive entry err = %v, want lifecycle in error", err)
	}
}

func TestRefreshMalformedManifestNeverHitsRegistry(t *testing.T) {
	fake := newFakeRefreshRegistry(t)
	srv := fake.start()
	defer srv.Close()

	dir := t.TempDir()
	manifest := filepath.Join(dir, "featured.json")
	if err := os.WriteFile(manifest, []byte(`["io.github.a/x","io.github.a/x"]`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := runRefresh(t, srv.URL, manifest, filepath.Join(dir, "out.json")); err == nil {
		t.Fatal("duplicate manifest = nil error")
	}
	if fake.hits != 0 {
		t.Fatalf("registry hits = %d, want 0 for an invalid manifest", fake.hits)
	}
}

func TestRefreshEncodesNameAsSingleSegment(t *testing.T) {
	fake := newFakeRefreshRegistry(t)
	fake.resps["io.github.a/one"] = entryBody("io.github.a/one", "One", "active")
	srv := fake.start()
	defer srv.Close()

	manifest := writeManifest(t, "io.github.a/one")
	if err := runRefresh(t, srv.URL, manifest, filepath.Join(t.TempDir(), "out.json")); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	if len(fake.paths) == 0 || !strings.Contains(fake.paths[0], "%2F") {
		t.Fatalf("request path %v, want the name encoded as one segment", fake.paths)
	}
}

func TestParseSnapshotRejectsInvalidArtifacts(t *testing.T) {
	for name, raw := range map[string]string{
		"non-array":      `{"servers": []}`,
		"empty name":     `[{"name":""}]`,
		"dupe identity":  `[{"name":"a/x"},{"name":"a/x"}]`,
		"bad icon":       `[{"name":"a/x","iconUrl":"http://x.example/i.png"}]`,
		"oversized text": `[{"name":"a/x","description":"` + strings.Repeat("d", maxDetailDescription+1) + `"}]`,
	} {
		if _, err := ParseSnapshot([]byte(raw)); err == nil {
			t.Errorf("%s: ParseSnapshot = nil error, want rejection", name)
		}
	}
	entries, err := ParseSnapshot([]byte(`[{"name":"a/x","title":"A","iconUrl":"https://x.example/i.png"}]`))
	if err != nil || len(entries) != 1 || entries[0].Name != "a/x" || entries[0].IconURL != "https://x.example/i.png" {
		t.Fatalf("ParseSnapshot valid = %+v, %v", entries, err)
	}
}
