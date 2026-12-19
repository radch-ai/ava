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

	"github.com/radch-ai/ava/backend/internal/api"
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
	type ref struct {
		Name           string `json:"name"`
		OAuthSupported bool   `json:"oauthSupported"`
	}
	refs := make([]ref, 0, len(names))
	for _, name := range names {
		refs = append(refs, ref{Name: name})
	}
	data, err := json.Marshal(refs)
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
		"legacy string":    `["io.github.a/x"]`,
		"empty name":       `[{"name": "", "oauthSupported": false}]`,
		"padded name":      `[{"name": " io.github.a/x", "oauthSupported": false}]`,
		"trailing space":   `[{"name": "io.github.a/x ", "oauthSupported": false}]`,
		"internal space":   `[{"name": "io.github.a /x", "oauthSupported": false}]`,
		"duplicate name":   `[{"name": "io.github.a/x", "oauthSupported": true}, {"name": "io.github.a/x", "oauthSupported": false}]`,
		"missing support":  `[{"name": "io.github.a/x"}]`,
		"null support":     `[{"name": "io.github.a/x", "oauthSupported": null}]`,
		"non-bool support": `[{"name": "io.github.a/x", "oauthSupported": "yes"}]`,
		"blank title":      `[{"name": "io.github.a/x", "oauthSupported": false, "title": "   "}]`,
		"symbol title":     `[{"name": "io.github.a/x", "oauthSupported": false, "title": "!!!"}]`,
		"overlong title":   `[{"name": "io.github.a/x", "oauthSupported": false, "title": "` + strings.Repeat("x", api.MaxNameRunes+1) + `"}]`,
		"long bytes title": `[{"name": "io.github.a/x", "oauthSupported": false, "title": "A` + strings.Repeat("漢", 86) + `"}]`,
		"control in title": `[{"name": "io.github.a/x", "oauthSupported": false, "title": "a\u0000b"}]`,
	} {
		if _, err := ParseManifest([]byte(raw)); err == nil {
			t.Errorf("%s: ParseManifest(%q) = nil error, want rejection", name, raw)
		}
	}
	refs, err := ParseManifest([]byte(`[
		{"name": "io.github.a/x", "oauthSupported": true},
		{"name": "io.github.b/y", "oauthSupported": false}
	]`))
	if err != nil || len(refs) != 2 || refs[0].Name != "io.github.a/x" || !refs[0].OAuthSupported || refs[1].OAuthSupported {
		t.Fatalf("ParseManifest valid = %v, %v", refs, err)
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
	if entries[0].OAuthSupported == nil || *entries[0].OAuthSupported {
		t.Fatalf("manifest default support = %v, want explicit false", entries[0].OAuthSupported)
	}
	if entries[2].IconURL != "https://a.example/icon.png" {
		t.Fatalf("https icon = %q, want kept", entries[2].IconURL)
	}
	if entries[1].IconURL != "" {
		t.Fatalf("non-https icon = %q, want dropped", entries[1].IconURL)
	}
}

// The authored capability is copied, never inferred: refresh performs no
// OAuth probe, and an explicit false must survive the generated artifact.
func TestRefreshCarriesAuthoredOAuthSupport(t *testing.T) {
	fake := newFakeRefreshRegistry(t)
	fake.resps["io.github.a/one"] = entryBody("io.github.a/one", "One", "active")
	fake.resps["io.github.b/two"] = entryBody("io.github.b/two", "Two", "active")
	srv := fake.start()
	defer srv.Close()

	dir := t.TempDir()
	manifest := filepath.Join(dir, "featured.json")
	authored := `[
		{"name":"io.github.a/one","oauthSupported":true},
		{"name":"io.github.b/two","oauthSupported":false}
	]`
	if err := os.WriteFile(manifest, []byte(authored), 0o644); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, "featured.snapshot.json")
	if err := runRefresh(t, srv.URL, manifest, out); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	var entries []catalogServerJSON
	if err := json.Unmarshal(data, &entries); err != nil {
		t.Fatalf("snapshot JSON: %v", err)
	}
	if len(entries) != 2 {
		t.Fatalf("entries = %d, want 2", len(entries))
	}
	if entries[0].OAuthSupported == nil || !*entries[0].OAuthSupported {
		t.Fatalf("authored true lost: %v", entries[0].OAuthSupported)
	}
	if entries[1].OAuthSupported == nil || *entries[1].OAuthSupported {
		t.Fatalf("authored false lost: %v", entries[1].OAuthSupported)
	}
	if _, err := ParseSnapshot(data); err != nil {
		t.Fatalf("generated snapshot rejected: %v", err)
	}
}

// A manifest title is stored trimmed and NFC; empty and absent are both none.
func TestParseManifestTitle(t *testing.T) {
	refs, err := ParseManifest([]byte(`[
		{"name": "io.github.a/x", "oauthSupported": true, "title": "  Curated  "},
		{"name": "io.github.b/y", "oauthSupported": false, "title": "Cafe\u0301"},
		{"name": "io.github.c/z", "oauthSupported": false, "title": ""},
		{"name": "io.github.d/w", "oauthSupported": false}
	]`))
	if err != nil {
		t.Fatal(err)
	}
	if refs[0].Title != "Curated" {
		t.Fatalf("title = %q, want it trimmed", refs[0].Title)
	}
	if refs[1].Title != "Café" {
		t.Fatalf("title = %q, want NFC", refs[1].Title)
	}
	if refs[2].Title != "" || refs[3].Title != "" {
		t.Fatalf("empty and absent titles = %q, %q, want none", refs[2].Title, refs[3].Title)
	}
}

// An unusable title fails the manifest before any registry traffic.
func TestRefreshInvalidTitleNeverHitsRegistry(t *testing.T) {
	fake := newFakeRefreshRegistry(t)
	srv := fake.start()
	defer srv.Close()

	dir := t.TempDir()
	manifest := filepath.Join(dir, "featured.json")
	unusable := `[{"name":"io.github.a/x","oauthSupported":false,"title":"!!!"}]`
	if err := os.WriteFile(manifest, []byte(unusable), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := runRefresh(t, srv.URL, manifest, filepath.Join(dir, "out.json")); err == nil {
		t.Fatal("unusable title = nil error, want rejection")
	}
	if fake.hits != 0 {
		t.Fatalf("registry hits = %d, want 0 for an invalid manifest", fake.hits)
	}
}

// A curated title fills a missing published title, whitespace counts as
// missing, a published title wins even when a curated one exists, and
// whitespace alone is stored as none.
func TestRefreshCuratedTitleFillsMissingPublishedTitle(t *testing.T) {
	fake := newFakeRefreshRegistry(t)
	fake.resps["io.github.a/untitled"] = entryBody("io.github.a/untitled", "", "active")
	fake.resps["io.github.b/padded"] = entryBody("io.github.b/padded", " \t ", "active")
	fake.resps["io.github.c/titled"] = entryBody("io.github.c/titled", "Published", "active")
	fake.resps["io.github.d/bare"] = entryBody("io.github.d/bare", "", "active")
	fake.resps["io.github.e/spaced"] = entryBody("io.github.e/spaced", " \t ", "active")
	srv := fake.start()
	defer srv.Close()

	dir := t.TempDir()
	manifest := filepath.Join(dir, "featured.json")
	authored := `[
		{"name":"io.github.a/untitled","oauthSupported":false,"title":"Curated"},
		{"name":"io.github.b/padded","oauthSupported":false,"title":"Curated Too"},
		{"name":"io.github.c/titled","oauthSupported":false,"title":"Ignored"},
		{"name":"io.github.d/bare","oauthSupported":false},
		{"name":"io.github.e/spaced","oauthSupported":false}
	]`
	if err := os.WriteFile(manifest, []byte(authored), 0o644); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, "featured.snapshot.json")
	if err := runRefresh(t, srv.URL, manifest, out); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	var entries []catalogServerJSON
	if err := json.Unmarshal(data, &entries); err != nil {
		t.Fatalf("snapshot JSON: %v", err)
	}
	want := []string{"Curated", "Curated Too", "Published", "", ""}
	if len(entries) != len(want) {
		t.Fatalf("entries = %d, want %d", len(entries), len(want))
	}
	for i, title := range want {
		if entries[i].Title != title {
			t.Errorf("%s title = %q, want %q", entries[i].Name, entries[i].Title, title)
		}
	}
	if _, err := ParseSnapshot(data); err != nil {
		t.Fatalf("generated snapshot rejected: %v", err)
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
	Name           string `json:"name"`
	Title          string `json:"title"`
	Description    string `json:"description"`
	IconURL        string `json:"iconUrl"`
	OAuthSupported *bool  `json:"oauthSupported"`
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
	dup := `[{"name":"io.github.a/x","oauthSupported":false},{"name":"io.github.a/x","oauthSupported":true}]`
	if err := os.WriteFile(manifest, []byte(dup), 0o644); err != nil {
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
		"non-array":       `{"servers": []}`,
		"empty name":      `[{"name":"","oauthSupported":false}]`,
		"dupe identity":   `[{"name":"a/x","oauthSupported":false},{"name":"a/x","oauthSupported":true}]`,
		"missing support": `[{"name":"a/x"}]`,
		"bad icon":        `[{"name":"a/x","oauthSupported":false,"iconUrl":"http://x.example/i.png"}]`,
		"oversized text":  `[{"name":"a/x","oauthSupported":false,"description":"` + strings.Repeat("d", maxDetailDescription+1) + `"}]`,
	} {
		if _, err := ParseSnapshot([]byte(raw)); err == nil {
			t.Errorf("%s: ParseSnapshot = nil error, want rejection", name)
		}
	}
	entries, err := ParseSnapshot([]byte(`[
		{"name":"a/x","title":"A","oauthSupported":true,"iconUrl":"https://x.example/i.png"},
		{"name":"b/y","oauthSupported":false}
	]`))
	if err != nil || len(entries) != 2 || entries[0].Name != "a/x" || entries[0].IconURL != "https://x.example/i.png" ||
		entries[0].OAuthSupported == nil || !*entries[0].OAuthSupported ||
		entries[1].OAuthSupported == nil || *entries[1].OAuthSupported {
		t.Fatalf("ParseSnapshot valid = %+v, %v", entries, err)
	}
}
