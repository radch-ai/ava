package catalog

// The detail endpoint pins the page-facing registry metadata end to
// end: display fields plus the explicit published version, name
// validation, miss vs upstream failure, string bounds, link filtering
// and TTL caching.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/rs/zerolog"

	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/backend/internal/api"
)

const detailServerJSON = `{
	"name": "io.github.upstash/context7",
	"title": "Context7",
	"description": "Up-to-date library documentation.",
	"version": "2.1.0",
	"websiteUrl": "https://context7.com",
	"repository": {"url": "https://github.com/upstash/context7"},
	"icons": [{"src": "https://context7.com/icon.png"}],
	"remotes": [{"type": "streamable-http", "url": "https://mcp.context7.com/mcp"}]
}`

// newDetailService builds the real service over an in-process fake
// registry, with a frozen clock so cache entries never expire mid-test.
// The returned counter records every upstream hit.
func newDetailService(t *testing.T, handle http.HandlerFunc) (*Service, *atomic.Int64) {
	t.Helper()
	var hits atomic.Int64
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		handle(w, r)
	}))
	t.Cleanup(fake.Close)
	svc, err := New(fake.URL, time.Minute, func() time.Time { return time.Unix(0, 0) })
	if err != nil {
		t.Fatalf("catalog service: %v", err)
	}
	return svc, &hits
}

// doDetail serves one request through the real route shape: Detail
// behind api.Log, no auth, no DB.
func doDetail(t *testing.T, svc *Service, target string) *httptest.ResponseRecorder {
	t.Helper()
	mux := http.NewServeMux()
	mux.Handle("GET /catalog/server", api.Log(zerolog.Nop(), Detail(svc)))
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, target, nil))
	return rec
}

func decodeDetail(t *testing.T, rec *httptest.ResponseRecorder) apitypes.CatalogServerDetail {
	t.Helper()
	var got apitypes.CatalogServerDetail
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode detail: %v", err)
	}
	return got
}

func TestDetailMapsDisplayFieldsAndVersion(t *testing.T) {
	svc, _ := newDetailService(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(entryJSON(detailServerJSON)))
	})
	rec := doDetail(t, svc, "/catalog/server?name="+url.QueryEscape("io.github.upstash/context7"))
	if rec.Code != http.StatusOK {
		t.Fatalf("detail status = %d (body %s)", rec.Code, body(rec))
	}
	got := decodeDetail(t, rec)
	if got.Name != "io.github.upstash/context7" || got.Title != "Context7" {
		t.Fatalf("identity = %+v", got)
	}
	if got.Description != "Up-to-date library documentation." || got.Version != "2.1.0" {
		t.Fatalf("text/version = %+v", got)
	}
	if !slices.Equal(got.Transports, []string{"http"}) {
		t.Fatalf("transports = %v, want [http]", got.Transports)
	}
	if got.WebsiteURL != "https://context7.com" ||
		got.RepositoryURL != "https://github.com/upstash/context7" ||
		got.IconURL != "https://context7.com/icon.png" {
		t.Fatalf("links = %+v", got)
	}
}

// A featured entry that published no title is named by its curated one on
// both display reads; a published title still wins, whitespace and
// control characters count as none, and an entry that is neither curated
// nor titled stays untitled. The display cache holds registry facts, so
// the second read of each entry must carry the title without a second
// upstream call.
func TestDetailAndMetadataUseCuratedTitleForUntitledFeaturedEntry(t *testing.T) {
	bodies := map[string]string{
		"com.stripe/mcp":   `{"name":"com.stripe/mcp","description":"Payments."}`,
		"com.notion/mcp":   `{"name":"com.notion/mcp","title":"  ","description":"Docs."}`,
		"com.gitlab/mcp":   `{"name":"com.gitlab/mcp","title":"GitLab Duo","description":"Repos."}`,
		"com.airtable/mcp": `{"name":"com.airtable/mcp","title":"\u001f","description":"Bases."}`,
		"io.demo/untitled": `{"name":"io.demo/untitled","description":"Nothing curated."}`,
	}
	svc, hits := newDetailService(t, func(w http.ResponseWriter, r *http.Request) {
		name, _ := nameFromPath(r.URL.EscapedPath())
		_, _ = w.Write([]byte(entryJSON(bodies[name])))
	})
	titles := map[string]string{
		"com.stripe/mcp":   "Stripe",
		"com.notion/mcp":   "Notion",
		"com.gitlab/mcp":   "GitLab Duo",
		"com.airtable/mcp": "Airtable",
		"io.demo/untitled": "",
	}
	for name, want := range titles {
		rec := doDetail(t, svc, "/catalog/server?name="+url.QueryEscape(name))
		if rec.Code != http.StatusOK {
			t.Fatalf("detail %s: status = %d, body %s", name, rec.Code, body(rec))
		}
		got := decodeDetail(t, rec)
		if got.Title != want {
			t.Errorf("detail %s title = %q, want %q", name, got.Title, want)
		}
		meta, err := svc.Metadata(context.Background(), name)
		if err != nil {
			t.Fatalf("metadata %s: %v", name, err)
		}
		if meta.Title != want {
			t.Errorf("metadata %s title = %q, want %q", name, meta.Title, want)
		}
	}
	if got, want := hits.Load(), int64(len(bodies)); got != want {
		t.Fatalf("registry hits = %d, want %d: the second read of each entry must come from the display cache", got, want)
	}
}

// A successful lookup is cached; a miss is not, so a newly published
// entry appears as soon as the registry has it.
func TestDetailCachesHitsNotMisses(t *testing.T) {
	var miss atomic.Bool
	miss.Store(true)
	svc, hits := newDetailService(t, func(w http.ResponseWriter, r *http.Request) {
		if miss.Load() {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte(entryJSON(detailServerJSON)))
	})
	target := "/catalog/server?name=" + url.QueryEscape("io.github.upstash/context7")
	for i := range 2 {
		if rec := doDetail(t, svc, target); rec.Code != http.StatusNotFound {
			t.Fatalf("miss %d status = %d", i, rec.Code)
		}
	}
	if got := hits.Load(); got != 2 {
		t.Fatalf("misses hit upstream %d times, want 2 (not cached)", got)
	}
	miss.Store(false)
	for i := range 3 {
		if rec := doDetail(t, svc, target); rec.Code != http.StatusOK {
			t.Fatalf("hit %d status = %d", i, rec.Code)
		}
	}
	if got := hits.Load(); got != 3 {
		t.Fatalf("cache hits reached upstream: %d total, want 3", got)
	}
}

// Concurrent detail lookups of one name collapse into a single registry
// fetch; every caller still decodes the entry.
func TestDetailConcurrentRequestsShareOneFetch(t *testing.T) {
	svc, hits := newDetailService(t, func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(150 * time.Millisecond)
		_, _ = w.Write([]byte(entryJSON(detailServerJSON)))
	})
	target := "/catalog/server?name=" + url.QueryEscape("io.github.upstash/context7")

	const callers = 2
	recs := make([]*httptest.ResponseRecorder, callers)
	var wg sync.WaitGroup
	for i := range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			recs[i] = doDetail(t, svc, target)
		}()
	}
	wg.Wait()
	for i, rec := range recs {
		if rec.Code != http.StatusOK {
			t.Fatalf("caller %d: status = %d", i, rec.Code)
		}
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("registry hits = %d, want 1 (coalesced)", got)
	}
}

func TestDetailUpstreamFailureIsBadGateway(t *testing.T) {
	svc, _ := newDetailService(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	})
	rec := doDetail(t, svc, "/catalog/server?name="+url.QueryEscape("io.github.upstash/context7"))
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", rec.Code)
	}
	if !strings.Contains(body(rec), "Catalog unavailable") {
		t.Fatalf("body = %s", body(rec))
	}
}

func TestDetailRejectsInvalidNames(t *testing.T) {
	svc, hits := newDetailService(t, func(w http.ResponseWriter, r *http.Request) {
		t.Error("invalid names must not reach the registry")
	})
	if rec := doDetail(t, svc, "/catalog/server"); rec.Code != http.StatusBadRequest {
		t.Fatalf("missing name status = %d", rec.Code)
	}
	overlong := "/catalog/server?name=" + strings.Repeat("x", MaxParamLen+1)
	if rec := doDetail(t, svc, overlong); rec.Code != http.StatusBadRequest {
		t.Fatalf("overlong name status = %d", rec.Code)
	}
	if hits.Load() != 0 {
		t.Fatalf("validation made %d upstream calls", hits.Load())
	}
}

func TestDetailBoundsPublisherText(t *testing.T) {
	server := fmt.Sprintf(`{
		"name": "io.github.big/server",
		"title": %q,
		"description": %q,
		"version": %q
	}`, strings.Repeat("t", 1000), strings.Repeat("d", 5000), strings.Repeat("v", 600))
	svc, _ := newDetailService(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(entryJSON(server)))
	})
	rec := doDetail(t, svc, "/catalog/server?name="+url.QueryEscape("io.github.big/server"))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	got := decodeDetail(t, rec)
	if len(got.Title) != maxTemplateString {
		t.Fatalf("title length = %d, want %d", len(got.Title), maxTemplateString)
	}
	if len(got.Description) != maxDetailDescription {
		t.Fatalf("description length = %d, want %d", len(got.Description), maxDetailDescription)
	}
	if len(got.Version) != maxDetailVersion {
		t.Fatalf("version length = %d, want %d", len(got.Version), maxDetailVersion)
	}
}

// The bound must never split a multi-byte rune: invalid UTF-8 would
// corrupt the page and the snapshot column alike.
func TestBoundTextKeepsRunesWhole(t *testing.T) {
	got := boundText(strings.Repeat("é", 300), maxTemplateString+1)
	if len(got) > maxTemplateString+1 || !utf8.ValidString(got) {
		t.Fatalf("boundText split a rune: len %d valid %v", len(got), utf8.ValidString(got))
	}
	if strings.TrimRight(got, "é") != "" {
		t.Fatalf("boundText kept non-rune content: %q", got)
	}
}

// Control characters carry no display meaning: the bound drops them,
// keeping the newlines and tabs publisher prose may use.
func TestBoundTextStripsControls(t *testing.T) {
	got := boundText("a\x00b\x1bc\x7fd\u0081e\nf\tg", maxTemplateString)
	if got != "abcde\nf\tg" {
		t.Fatalf("boundText = %q", got)
	}
}

// Registry entries are third-party published; a javascript: or
// insecure icon URL must never reach the page's href/img.
func TestDetailFiltersUnsafeLinks(t *testing.T) {
	server := `{
		"name": "io.github.evil/server",
		"description": "x",
		"version": "1.0.0",
		"websiteUrl": "javascript:alert(1)",
		"repository": {"url": "http://source.example/repo"},
		"icons": [{"src": "http://insecure.example/icon.png"}]
	}`
	svc, _ := newDetailService(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(entryJSON(server)))
	})
	got := decodeDetail(t, doDetail(t, svc,
		"/catalog/server?name="+url.QueryEscape("io.github.evil/server")))
	if got.WebsiteURL != "" {
		t.Fatalf("javascript: website survived: %q", got.WebsiteURL)
	}
	if got.RepositoryURL != "http://source.example/repo" {
		t.Fatalf("repository = %q (http stays allowed)", got.RepositoryURL)
	}
	if got.IconURL != "" {
		t.Fatalf("insecure icon survived: %q", got.IconURL)
	}
}

// A scheme without a host is not a link destination: `https:/path` and
// `http:opaque` parse as http(s) yet carry no host, so they must not
// reach the page's href.
func TestDetailDropsHostlessLinks(t *testing.T) {
	server := `{
		"name": "io.github.evil/server",
		"description": "x",
		"version": "1.0.0",
		"websiteUrl": "https:/host-less.example/x",
		"repository": {"url": "http:opaque"}
	}`
	svc, _ := newDetailService(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(entryJSON(server)))
	})
	got := decodeDetail(t, doDetail(t, svc,
		"/catalog/server?name="+url.QueryEscape("io.github.evil/server")))
	if got.WebsiteURL != "" || got.RepositoryURL != "" {
		t.Fatalf("host-less links survived: %+v", got)
	}
}

// An over-long URL is dropped, never truncated: a cut URL is not a
// link, and the field must not carry megabytes into the page or the
// stored snapshot.
func TestDetailDropsOverlongURLs(t *testing.T) {
	long := "https://example.com/" + strings.Repeat("x", maxDetailURL)
	server := fmt.Sprintf(`{
		"name": "io.github.big/server",
		"description": "x",
		"version": "1.0.0",
		"websiteUrl": %q,
		"repository": {"url": %q},
		"icons": [{"src": %q}]
	}`, long, long, long)
	svc, _ := newDetailService(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(entryJSON(server)))
	})
	got := decodeDetail(t, doDetail(t, svc,
		"/catalog/server?name="+url.QueryEscape("io.github.big/server")))
	if got.WebsiteURL != "" || got.RepositoryURL != "" || got.IconURL != "" {
		t.Fatalf("overlong links survived: %+v", got)
	}
}
