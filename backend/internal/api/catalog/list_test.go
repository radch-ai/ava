package catalog

// The list handler pins the proxy end to end against an in-process
// fake registry: query forwarding, mapping, limit validation, TTL
// caching, failure passthrough, and singleflight collapse. No DB.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/backend/internal/api"
)

// registryPageJSON exercises every mapping: a title+website remote, a
// repository-only package, and an entry carrying all three transports.
const registryPageJSON = `{
	"servers": [
		{
			"server": {
				"name": "io.github.upstash/context7",
				"title": "Context7",
				"description": "Up-to-date docs for libraries and frameworks.",
				"websiteUrl": "https://context7.com",
				"icons": [
					{"src": "https://context7.com/icon.png"},
					{"src": "https://context7.com/other.png"}
				],
				"remotes": [{"type": "streamable-http", "url": "https://mcp.context7.com/mcp"}],
				"packages": []
			}
		},
		{
			"server": {
				"name": "io.github/github/github-mcp-server",
				"description": "Repos, issues, and pull requests.",
				"repository": {"url": "https://github.com/github/github-mcp-server", "source": "github"},
				"remotes": [],
				"packages": [{"registryType": "npm", "transport": {"type": "stdio"}}]
			}
		},
		{
			"server": {
				"name": "io.demo/sse-both",
				"remotes": [{"type": "sse"}],
				"icons": [{"src": "http://insecure.example/icon.png"}],
				"packages": [{"transport": {"type": "stdio"}}, {"transport": {"type": "streamable-http"}}]
			}
		}
	],
	"metadata": {"nextCursor": "abc123"}
}`

// fakeRegistry is a stand-in registry: it counts hits, can fail with a
// chosen status, can stall to expose singleflight, and records the
// last query it served.
type fakeRegistry struct {
	srv    *httptest.Server
	hits   atomic.Int32
	status atomic.Int32
	delay  time.Duration
	// onHit, when set, runs at the top of every served request —
	// tests use it to observe the upstream call as it starts.
	onHit func()

	mu        sync.Mutex
	lastQuery url.Values
	paths     []string
}

func newFakeRegistry(t *testing.T, body string) *fakeRegistry {
	t.Helper()
	f := &fakeRegistry{}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.hits.Add(1)
		if f.onHit != nil {
			f.onHit()
		}
		f.mu.Lock()
		f.lastQuery = r.URL.Query()
		f.paths = append(f.paths, r.URL.EscapedPath())
		f.mu.Unlock()
		if status := int(f.status.Load()); status != 0 {
			w.WriteHeader(status)
			return
		}
		if f.delay != 0 {
			time.Sleep(f.delay)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeRegistry) query() url.Values {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.lastQuery
}

// URLsHit lists the escaped request URIs the registry served, in
// order — the install lookup's exact-name path encoding is visible
// only at that layer.
func (f *fakeRegistry) URLsHit() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.paths...)
}

// do serves one request through the real route shape: List behind
// api.Log, no auth, no DB.
func do(t *testing.T, svc *Service, target string) *httptest.ResponseRecorder {
	t.Helper()
	mux := http.NewServeMux()
	mux.Handle("GET /catalog/servers", api.Log(zerolog.Nop(), List(svc)))
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, target, nil))
	return rec
}

func body(rec *httptest.ResponseRecorder) string {
	return strings.TrimSpace(rec.Body.String())
}

func decode(t *testing.T, rec *httptest.ResponseRecorder) apitypes.GetCatalogServersResponse {
	t.Helper()
	var page apitypes.GetCatalogServersResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	return page
}

// The registry page maps onto the wire shape with deduped, fixed-order
// transports, and the client's search/cursor/limit reach the registry
// alongside version=latest.
func TestListMapsRegistryPageAndForwardsQuery(t *testing.T) {
	fake := newFakeRegistry(t, registryPageJSON)
	svc, err := New(fake.srv.URL, time.Hour, time.Now)
	if err != nil {
		t.Fatal(err)
	}

	rec := do(t, svc, "/catalog/servers?search=context&cursor=xy&limit=7")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body %s", rec.Code, body(rec))
	}
	page := decode(t, rec)
	if len(page.Servers) != 3 {
		t.Fatalf("servers = %d, want 3", len(page.Servers))
	}
	context7 := page.Servers[0]
	if context7.Name != "io.github.upstash/context7" || context7.Title != "Context7" ||
		context7.Description != "Up-to-date docs for libraries and frameworks." {
		t.Fatalf("context7 entry = %+v", context7)
	}
	if context7.IconURL != "https://context7.com/icon.png" {
		t.Fatalf("context7 iconUrl = %q, want the first icon's src", context7.IconURL)
	}
	github := page.Servers[1]
	if github.Name != "io.github/github/github-mcp-server" || github.Title != "" {
		t.Fatalf("github entry = %+v", github)
	}
	sseBoth := page.Servers[2]
	if sseBoth.Title != "" || sseBoth.Description != "" {
		t.Fatalf("sse-both entry = %+v", sseBoth)
	}
	if sseBoth.IconURL != "" {
		t.Fatalf("sse-both iconUrl = %q, want empty for a non-https icon", sseBoth.IconURL)
	}
	if page.NextCursor != "abc123" {
		t.Fatalf("nextCursor = %q, want %q", page.NextCursor, "abc123")
	}
	if q := fake.query(); q.Get("version") != "latest" || q.Get("search") != "context" ||
		q.Get("cursor") != "xy" || q.Get("limit") != "7" {
		t.Fatalf("registry query = %v", fake.query())
	}
}

// A registry row of a featured entry that published no title is titled
// like its card, whitespace and control characters count as none; a
// published title and a non-featured row are untouched.
// The page cache holds the resolved page, so the second read must agree
// without a second fetch.
func TestListFillsCuratedTitleForUntitledFeaturedRows(t *testing.T) {
	const untitledPageJSON = `{"servers":[
		{"server":{"name":"com.stripe/mcp","description":"Payments."}},
		{"server":{"name":"com.notion/mcp","title":"Notion MCP","description":"Docs."}},
		{"server":{"name":"io.github.appwrite/mcp","title":" ","description":"Builds."}},
		{"server":{"name":"com.gitlab/mcp","title":"\u0000","description":"Repos."}},
		{"server":{"name":"io.demo/spaced","title":"   ","description":"Spaced."}},
		{"server":{"name":"io.demo/untitled","description":"Nothing curated."}}
	],"metadata":{}}`
	fake := newFakeRegistry(t, untitledPageJSON)
	svc, err := New(fake.srv.URL, time.Hour, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"Stripe", "Notion MCP", "Appwrite", "GitLab", "", ""}
	for read := 1; read <= 2; read++ {
		rec := do(t, svc, "/catalog/servers")
		if rec.Code != http.StatusOK {
			t.Fatalf("read %d: status = %d, body %s", read, rec.Code, body(rec))
		}
		page := decode(t, rec)
		if len(page.Servers) != len(want) {
			t.Fatalf("read %d: servers = %d, want %d", read, len(page.Servers), len(want))
		}
		for i, title := range want {
			if page.Servers[i].Title != title {
				t.Errorf("read %d: %s title = %q, want %q", read, page.Servers[i].Name, page.Servers[i].Title, title)
			}
		}
	}
	if got := int(fake.hits.Load()); got != 1 {
		t.Fatalf("registry hits = %d, want 1: the second read must come from the page cache", got)
	}
}

// Limit defaults to 20 with no search or cursor; out-of-range or
// unparseable values are a 400 that never reaches the registry.
func TestListLimitValidationAndDefault(t *testing.T) {
	fake := newFakeRegistry(t, registryPageJSON)
	svc, err := New(fake.srv.URL, time.Hour, time.Now)
	if err != nil {
		t.Fatal(err)
	}

	rec := do(t, svc, "/catalog/servers")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body %s", rec.Code, body(rec))
	}
	if q := fake.query(); q.Get("limit") != "20" || q.Get("search") != "" || q.Get("cursor") != "" {
		t.Fatalf("default registry query = %v", fake.query())
	}
	hits := fake.hits.Load()

	for _, raw := range []string{"0", "101", "abc"} {
		rec := do(t, svc, "/catalog/servers?limit="+raw)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("limit=%s: status = %d, want 400", raw, rec.Code)
		}
		if !strings.Contains(body(rec), "Invalid limit") {
			t.Fatalf("limit=%s: body = %s", raw, body(rec))
		}
	}
	if got := fake.hits.Load(); got != hits {
		t.Fatalf("registry hits after invalid limits = %d, want %d", got, hits)
	}
}

// The registry rejects short searches with a 422; List mirrors that
// contract server-side instead of relaying an opaque upstream error,
// and bounds both pass-through params against oversized input.
func TestListValidatesSearchAndCursor(t *testing.T) {
	fake := newFakeRegistry(t, registryPageJSON)
	svc, err := New(fake.srv.URL, time.Hour, time.Now)
	if err != nil {
		t.Fatal(err)
	}

	do(t, svc, "/catalog/servers") // warm one successful hit
	hits := fake.hits.Load()

	for _, target := range []string{
		"/catalog/servers?search=ab",
		"/catalog/servers?search=%20%20ab%20%20",
		"/catalog/servers?search=" + strings.Repeat("a", 257),
		"/catalog/servers?cursor=" + strings.Repeat("c", 257),
	} {
		rec := do(t, svc, target)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s: status = %d, want 400", target, rec.Code)
		}
	}
	if got := fake.hits.Load(); got != hits {
		t.Fatalf("registry hits after invalid params = %d, want %d", got, hits)
	}
}

// A registry response that redirects off the original host is an
// upstream failure, not something the proxy follows.
func TestFetchRejectsCrossHostRedirect(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://127.0.0.1:1/evil", http.StatusFound)
	}))
	t.Cleanup(srv.Close)
	svc, err := New(srv.URL, time.Hour, time.Now)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := svc.Fetch(context.Background(), "", "", DefaultLimit); err == nil {
		t.Fatal("cross-host redirect: err = nil, want failure")
	}
}

// The runtime proxy follows redirects only within the original scheme
// and host, and only a handful of hops — the refresh command's policy.
// A same-host scheme change or a same-host loop is rejected by that
// policy, not left to a TLS handshake or the client timeout.
func TestFetchRejectsSchemeChangeAndRedirectLoops(t *testing.T) {
	for _, tc := range []struct {
		name    string
		handler http.HandlerFunc
	}{
		{
			name: "scheme change",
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
			t.Cleanup(srv.Close)
			svc, err := New(srv.URL, time.Hour, time.Now)
			if err != nil {
				t.Fatal(err)
			}
			_, err = svc.Fetch(context.Background(), "", "", DefaultLimit)
			if err == nil || !strings.Contains(err.Error(), "redirect") {
				t.Fatalf("%s: err = %v, want a redirect-policy rejection", tc.name, err)
			}
		})
	}
}

// The cache holds MaxCachedPages entries FIFO: the oldest fetched
// page is evicted once more than that accumulate, and refetching it
// goes upstream again.
func TestFetchEvictsAtCapacity(t *testing.T) {
	fake := newFakeRegistry(t, registryPageJSON)
	svc, err := New(fake.srv.URL, time.Hour, time.Now)
	if err != nil {
		t.Fatal(err)
	}

	_, _ = svc.Fetch(context.Background(), "", "first", DefaultLimit)
	for i := range MaxCachedPages {
		_, _ = svc.Fetch(context.Background(), "", fmt.Sprintf("c%d", i), DefaultLimit)
	}
	hits := fake.hits.Load()

	_, _ = svc.Fetch(context.Background(), "", "first", DefaultLimit)
	if got := fake.hits.Load(); got != hits+1 {
		t.Fatalf("hits after refetching evicted page = %d, want %d", got, hits+1)
	}
}

// Two identical requests inside the TTL share one upstream fetch.
func TestListCachesWithinTTL(t *testing.T) {
	fake := newFakeRegistry(t, registryPageJSON)
	svc, err := New(fake.srv.URL, time.Hour, time.Now)
	if err != nil {
		t.Fatal(err)
	}

	first := do(t, svc, "/catalog/servers")
	second := do(t, svc, "/catalog/servers")
	if first.Code != http.StatusOK || second.Code != http.StatusOK {
		t.Fatalf("statuses = %d, %d", first.Code, second.Code)
	}
	if body(first) != body(second) {
		t.Fatalf("cached body drifted: %s vs %s", body(first), body(second))
	}
	if fake.hits.Load() != 1 {
		t.Fatalf("registry hits = %d, want 1", fake.hits.Load())
	}
}

// Once the TTL passes, the same request refetches.
func TestListRefetchesAfterTTL(t *testing.T) {
	fake := newFakeRegistry(t, registryPageJSON)
	cur := time.Now()
	svc, err := New(fake.srv.URL, time.Minute, func() time.Time { return cur })
	if err != nil {
		t.Fatal(err)
	}

	if rec := do(t, svc, "/catalog/servers"); rec.Code != http.StatusOK {
		t.Fatalf("first status = %d, body %s", rec.Code, body(rec))
	}
	cur = cur.Add(2 * time.Minute)
	if rec := do(t, svc, "/catalog/servers"); rec.Code != http.StatusOK {
		t.Fatalf("second status = %d, body %s", rec.Code, body(rec))
	}
	if fake.hits.Load() != 2 {
		t.Fatalf("registry hits = %d, want 2", fake.hits.Load())
	}
}

// An upstream failure answers 502 with the UI error body and is not
// cached: the next request refetches and succeeds.
func TestListDoesNotCacheFailures(t *testing.T) {
	fake := newFakeRegistry(t, registryPageJSON)
	svc, err := New(fake.srv.URL, time.Hour, time.Now)
	if err != nil {
		t.Fatal(err)
	}

	fake.status.Store(http.StatusInternalServerError)
	rec := do(t, svc, "/catalog/servers")
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", rec.Code)
	}
	if body(rec) != `{"message":"Catalog unavailable"}` {
		t.Fatalf("error body = %s", body(rec))
	}

	fake.status.Store(0)
	if rec := do(t, svc, "/catalog/servers"); rec.Code != http.StatusOK {
		t.Fatalf("recovery status = %d, body %s", rec.Code, body(rec))
	}
	if fake.hits.Load() != 2 {
		t.Fatalf("registry hits = %d, want 2", fake.hits.Load())
	}
}

// A registry body that is not JSON answers 502.
func TestListBadRegistryBody(t *testing.T) {
	fake := newFakeRegistry(t, "not json")
	svc, err := New(fake.srv.URL, time.Hour, time.Now)
	if err != nil {
		t.Fatal(err)
	}

	rec := do(t, svc, "/catalog/servers")
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", rec.Code)
	}
}

// Concurrent identical requests collapse into one registry fetch and
// every caller still gets the page.
func TestListConcurrentRequestsShareOneFetch(t *testing.T) {
	fake := newFakeRegistry(t, registryPageJSON)
	fake.delay = 150 * time.Millisecond
	svc, err := New(fake.srv.URL, time.Hour, time.Now)
	if err != nil {
		t.Fatal(err)
	}

	const callers = 2
	recs := make([]*httptest.ResponseRecorder, callers)
	var wg sync.WaitGroup
	for i := range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			recs[i] = do(t, svc, "/catalog/servers")
		}()
	}
	wg.Wait()
	for i, rec := range recs {
		if rec.Code != http.StatusOK {
			t.Fatalf("caller %d: status = %d", i, rec.Code)
		}
	}
	if fake.hits.Load() != 1 {
		t.Fatalf("registry hits = %d, want 1", fake.hits.Load())
	}
}

// The listing carries exactly the card fields: registry URLs and
// transports never reach the grid's payload, whatever a publisher
// supplied — the destination-sanitizing guarantee itself is pinned on
// the detail read (TestDetailDropsUnsafeURLs and friends).
func TestListCarriesOnlyCardFields(t *testing.T) {
	fake := newFakeRegistry(t, `{
		"servers": [
			{
				"server": {
					"name": "io.demo/evil",
					"title": "Evil",
					"description": "Suspicious links.",
					"websiteUrl": "javascript:alert(1)",
					"repository": {"url": "ftp://example.com/repo"},
					"icons": [{"src": "https://evil.example/icon.png"}],
					"remotes": [{"type": "streamable-http"}]
				}
			},
			{
				"server": {
					"name": "io.demo/clean",
					"title": "Clean",
					"description": "Ordinary links.",
					"websiteUrl": "https://clean.example",
					"repository": {"url": "http://source.example/repo"},
					"remotes": []
				}
			}
		],
		"metadata": {}
	}`)
	svc, err := New(fake.srv.URL, time.Hour, time.Now)
	if err != nil {
		t.Fatal(err)
	}

	rec := do(t, svc, "/catalog/servers")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body %s", rec.Code, body(rec))
	}
	var raw struct {
		Servers []map[string]json.RawMessage `json:"servers"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatalf("decode raw body: %v", err)
	}
	if len(raw.Servers) != 2 {
		t.Fatalf("servers = %d, want 2", len(raw.Servers))
	}
	allowed := map[string]bool{"name": true, "title": true, "description": true, "iconUrl": true}
	for i, entry := range raw.Servers {
		for key := range entry {
			if !allowed[key] {
				t.Errorf("server %d carries non-card field %q", i, key)
			}
		}
	}
}

// Listing text is publisher-controlled and reaches every client: it is
// bounded and control-free on the list path, exactly as on the detail
// read, so a hostile entry cannot push megabytes into the grid.
func TestListBoundsPublisherText(t *testing.T) {
	page := fmt.Sprintf(`{
		"servers": [{
			"server": {
				"name": "io.demo/wall",
				"title": "Wa\u0007ll",
				"description": %q
			}
		}],
		"metadata": {}
	}`, strings.Repeat("d", maxDetailDescription*4))
	fake := newFakeRegistry(t, page)
	svc, err := New(fake.srv.URL, time.Hour, time.Now)
	if err != nil {
		t.Fatal(err)
	}

	var got apitypes.GetCatalogServersResponse
	if err := json.Unmarshal(do(t, svc, "/catalog/servers").Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Servers) != 1 {
		t.Fatalf("servers = %d, want 1", len(got.Servers))
	}
	entry := got.Servers[0]
	if entry.Title != "Wall" {
		t.Errorf("title = %q, want control characters stripped", entry.Title)
	}
	if len(entry.Description) != maxDetailDescription {
		t.Errorf("description = %d bytes, want %d", len(entry.Description), maxDetailDescription)
	}
}

// Cache keys are unforgeable: a %1F inside search or cursor cannot
// reproduce another tuple's key and cross-serve its cached page.
func TestFetchCacheKeysCannotBeForged(t *testing.T) {
	fake := newFakeRegistry(t, registryPageJSON)
	svc, err := New(fake.srv.URL, time.Hour, time.Now)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := svc.Fetch(context.Background(), "a\x1fb", "c", 20); err != nil {
		t.Fatalf("first fetch: %v", err)
	}
	if _, err := svc.Fetch(context.Background(), "a", "b\x1fc", 20); err != nil {
		t.Fatalf("second fetch: %v", err)
	}
	if got := fake.hits.Load(); got != 2 {
		t.Fatalf("registry hits = %d, want 2 (collision served the cache)", got)
	}
}

// The shared singleflight fetch is detached from the initiating
// request: one caller's cancellation mid-flight cannot fail a sibling
// waiting on the same key.
func TestFetchSurvivesInitiatorCancellation(t *testing.T) {
	fake := newFakeRegistry(t, registryPageJSON)
	fake.delay = 100 * time.Millisecond
	started := make(chan struct{}, 1)
	fake.onHit = func() { started <- struct{}{} }
	svc, err := New(fake.srv.URL, time.Hour, time.Now)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	initiator := make(chan error, 1)
	go func() {
		_, err := svc.Fetch(ctx, "k", "", 20)
		initiator <- err
	}()
	<-started
	cancel() // the initiator disconnects mid-flight

	page, err := svc.Fetch(context.Background(), "k", "", 20)
	if err != nil {
		t.Fatalf("sibling fetch: %v", err)
	}
	if len(page.Servers) != 3 {
		t.Fatalf("servers = %d, want 3", len(page.Servers))
	}
	if err := <-initiator; err != nil {
		t.Fatalf("initiator: %v", err)
	}
}
