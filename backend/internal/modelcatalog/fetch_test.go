package modelcatalog

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/backend/internal/modelcatalog/modelcatalogtest"
)

// apiFixture is models.dev's v2 whole catalog shape reduced to what the
// map build reads: provider id → its models → each endpoint's base_url.
// z.ai's glm-5.3-flash states three endpoints; zai-coding-plan claims
// one of the same URLs with an uppercase host, which normalizes onto it.
const apiFixture = `{"zai":{"id":"zai","models":{"glm-5.3-flash":{"type":"chat","limit":{"context":1000000,"output":131072},
  "api":{"chat-completions":{"base_url":"https://api.z.ai/api/paas/v4"},"messages":{"base_url":"https://api.z.ai/api/anthropic/v1"},
  "responses":{"base_url":"https://api.z.ai/api/v1"}}}}},
  "zai-coding-plan":{"id":"zai-coding-plan","models":{"glm-5.3-flash":{"type":"chat","limit":{"context":1000000,"output":131072},
  "api":{"chat-completions":{"base_url":"https://API.Z.AI/api/v1"}}}}}}`

// apiFor builds a v2 api.json whose one provider id claims base for its
// single chat model m.
func apiFor(base string, ids ...string) string {
	var b strings.Builder
	b.WriteString("{")
	for i, id := range ids {
		if i > 0 {
			b.WriteString(",")
		}
		fmt.Fprintf(&b, `%q:{"id":%q,"models":{"m":{"type":"chat","api":{"chat-completions":{"base_url":%q}}}}}`, id, id, base)
	}
	b.WriteString("}")
	return b.String()
}

func docWithContext(id string, context, output int) string {
	return fmt.Sprintf(`{"id":%q,"models":{"m":{"type":"chat","limit":{"context":%d,"output":%d}}}}`, id, context, output)
}

func TestBuildURLMapReducesEveryEndpointURL(t *testing.T) {
	server := modelcatalogtest.NewServer(t, modelcatalogtest.Fixture{API: apiFixture})
	m, err := buildURLMap(t.Context(), server.Client())
	if err != nil {
		t.Fatalf("buildURLMap: %v", err)
	}
	if len(m.URLs) != 3 {
		t.Fatalf("urls = %v, want exactly 3 keys", m.URLs)
	}
	if got := m.URLs["https://api.z.ai/api/v1"]; !slices.Equal(got, []string{"zai", "zai-coding-plan"}) {
		t.Errorf("claimants(https://api.z.ai/api/v1) = %v, want [zai zai-coding-plan]", got)
	}
	for key := range m.URLs {
		if strings.ToLower(key) != key {
			t.Errorf("map key %q is not lowercased", key)
		}
	}
}

func TestRefreshFetchesMapAndIndex(t *testing.T) {
	const base = "https://provider.example/v1"
	server := modelcatalogtest.NewServer(t, modelcatalogtest.Fixture{API: apiFor(base, "a")})
	// Fresh directory: the store creates it, so its mode is the store's.
	dir := filepath.Join(t.TempDir(), "model-catalog")
	store := NewStore(dir, server.Client(), zerolog.Nop())
	if err := store.Refresh(t.Context()); err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	if server.APIHits() != 1 || server.IndexHits() != 1 {
		t.Errorf("hits = (api %d, index %d), want (1, 1)", server.APIHits(), server.IndexHits())
	}
	for name, want := range map[string]fs.FileMode{
		".":          0o700,
		"urls.json":  cacheFileMode,
		"index.json": cacheFileMode,
	} {
		info, err := os.Stat(filepath.Join(dir, name))
		if err != nil {
			t.Fatalf("stat %s: %v", name, err)
		}
		if got := info.Mode().Perm(); got != want {
			t.Errorf("%s mode = %o, want %o", name, got, want)
		}
	}

	if err := store.Refresh(t.Context()); err != nil {
		t.Fatalf("second Refresh: %v", err)
	}
	if server.APIHits() != 2 || server.IndexHits() != 2 {
		t.Errorf("hits after second Refresh = (api %d, index %d), want (2, 2): every pass refetches both",
			server.APIHits(), server.IndexHits())
	}
	if got := store.Claimants(base); !slices.Equal(got, []string{"a"}) {
		t.Errorf("Claimants = %v, want [a]", got)
	}
}

func TestEnsureFetchesMissingAndChangedDocuments(t *testing.T) {
	const base = "https://provider.example/v1"
	server := modelcatalogtest.NewServer(t, modelcatalogtest.Fixture{
		API:  apiFor(base, "a"),
		Docs: map[string]string{"a": docWithContext("a", 1000, 100)},
	})
	dir := t.TempDir()
	store := NewStore(dir, server.Client(), zerolog.Nop())
	if err := store.Refresh(t.Context()); err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	if err := store.Ensure(t.Context(), base); err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	if server.DocHits("a") != 1 {
		t.Fatalf("DocHits after first Ensure = %d, want 1", server.DocHits("a"))
	}
	if got, ok := store.For(base, apitypes.ProviderProtocolOpenAIResponses).Limits("m"); !ok || got != (Limits{Context: 1000, Output: 100}) {
		t.Errorf("Limits(m) = (%+v, %v), want ({1000 100}, true)", got, ok)
	}
	if info, err := os.Stat(filepath.Join(dir, "a.json")); err != nil {
		t.Fatalf("stat a.json: %v", err)
	} else if got := info.Mode().Perm(); got != cacheFileMode {
		t.Errorf("a.json mode = %o, want %o", got, cacheFileMode)
	}

	// An unchanged hash skips the document download.
	if err := store.Refresh(t.Context()); err != nil {
		t.Fatalf("second Refresh: %v", err)
	}
	if err := store.Ensure(t.Context(), base); err != nil {
		t.Fatalf("unchanged Ensure: %v", err)
	}
	if server.DocHits("a") != 1 {
		t.Errorf("DocHits after unchanged Ensure = %d, want 1", server.DocHits("a"))
	}

	// The document changes upstream: the refreshed index carries a new
	// hash and that one document downloads again.
	server.SetDoc("a", docWithContext("a", 2000, 100))
	if err := store.Refresh(t.Context()); err != nil {
		t.Fatalf("third Refresh: %v", err)
	}
	if err := store.Ensure(t.Context(), base); err != nil {
		t.Fatalf("changed Ensure: %v", err)
	}
	if server.DocHits("a") != 2 {
		t.Errorf("DocHits after hash change = %d, want 2", server.DocHits("a"))
	}
	if got, ok := store.For(base, apitypes.ProviderProtocolOpenAIResponses).Limits("m"); !ok || got.Context != 2000 {
		t.Errorf("Limits(m) = (%+v, %v), want context 2000 after the refetch", got, ok)
	}
}

func TestFetchMissingDownloadsOnlyUnstoredDocuments(t *testing.T) {
	const base = "https://provider.example/v1"
	server := modelcatalogtest.NewServer(t, modelcatalogtest.Fixture{
		API:  apiFor(base, "a"),
		Docs: map[string]string{"a": docWithContext("a", 1000, 100)},
	})
	dir := t.TempDir()
	store := NewStore(dir, server.Client(), zerolog.Nop())
	if err := store.Refresh(t.Context()); err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	if err := store.Ensure(t.Context(), base); err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	// Upstream changes: a stored document answers as is, whatever the
	// index says.
	server.SetDoc("a", docWithContext("a", 2000, 100))
	if err := store.FetchMissing(t.Context(), base); err != nil {
		t.Fatalf("FetchMissing with a stored document: %v", err)
	}
	if server.DocHits("a") != 1 {
		t.Errorf("DocHits(a) after FetchMissing = %d, want 1 (the stored document is kept)", server.DocHits("a"))
	}
	if got, ok := store.For(base, apitypes.ProviderProtocolOpenAIResponses).Limits("m"); !ok || got.Context != 1000 {
		t.Errorf("Limits(m) = (%+v, %v), want the stored context 1000", got, ok)
	}
	// A later process finds the document gone: only that one downloads.
	if err := os.Remove(filepath.Join(dir, "a.json")); err != nil {
		t.Fatal(err)
	}
	store = NewStore(dir, server.Client(), zerolog.Nop())
	if err := store.FetchMissing(t.Context(), base); err != nil {
		t.Fatalf("FetchMissing with a missing document: %v", err)
	}
	if server.DocHits("a") != 2 {
		t.Errorf("DocHits(a) = %d, want 2 (the missing document downloads)", server.DocHits("a"))
	}
	if got, ok := store.For(base, apitypes.ProviderProtocolOpenAIResponses).Limits("m"); !ok || got.Context != 2000 {
		t.Errorf("Limits(m) = (%+v, %v), want context 2000 from the downloaded document", got, ok)
	}
}

// No index at all — the first fetch fails and none is stored — leaves
// every claimant to download: nothing is known current.
func TestRefreshWithoutIndexDownloadsEveryClaimant(t *testing.T) {
	const base = "https://provider.example/v1"
	server := modelcatalogtest.NewServer(t, modelcatalogtest.Fixture{
		API:         apiFor(base, "a", "b"),
		Docs:        map[string]string{"a": docWithContext("a", 1000, 100), "b": docWithContext("b", 2000, 100)},
		IndexStatus: http.StatusInternalServerError,
	})
	store := NewStore(t.TempDir(), server.Client(), zerolog.Nop())
	if err := store.Refresh(t.Context()); err != nil {
		t.Fatalf("Refresh with no index = %v, want nil", err)
	}
	if err := store.Ensure(t.Context(), base); err != nil {
		t.Fatalf("Ensure with no index = %v", err)
	}
	if server.DocHits("a") != 1 || server.DocHits("b") != 1 {
		t.Errorf("doc hits = (a %d, b %d), want (1, 1)", server.DocHits("a"), server.DocHits("b"))
	}
}

func TestRefreshKeepsStoredMapWhenDownloadFails(t *testing.T) {
	const base = "https://provider.example/v1"
	dir := t.TempDir()
	healthy := modelcatalogtest.NewServer(t, modelcatalogtest.Fixture{
		API:  apiFor(base, "a"),
		Docs: map[string]string{"a": docWithContext("a", 1000, 100)},
	})
	seed := NewStore(dir, healthy.Client(), zerolog.Nop())
	if err := seed.Refresh(t.Context()); err != nil {
		t.Fatalf("first Refresh: %v", err)
	}
	if err := seed.Ensure(t.Context(), base); err != nil {
		t.Fatalf("first Ensure: %v", err)
	}
	sick := modelcatalogtest.NewServer(t, modelcatalogtest.Fixture{
		APIStatus: http.StatusInternalServerError,
		Docs:      map[string]string{"a": docWithContext("a", 1000, 100)},
	})
	store := NewStore(dir, sick.Client(), zerolog.Nop())

	if err := store.Refresh(t.Context()); err != nil {
		t.Fatalf("Refresh with a failing map = %v, want nil (the stored map is kept)", err)
	}
	if err := store.Ensure(t.Context(), base); err != nil {
		t.Fatalf("Ensure with a kept map = %v, want nil", err)
	}
	if sick.IndexHits() != 1 || sick.DocHits("a") != 0 {
		t.Errorf("hits = (index %d, doc a %d), want (1, 0)", sick.IndexHits(), sick.DocHits("a"))
	}
	if got, ok := store.For(base, apitypes.ProviderProtocolOpenAIResponses).Limits("m"); !ok || got != (Limits{Context: 1000, Output: 100}) {
		t.Errorf("Limits(m) = (%+v, %v), want ({1000 100}, true) from the stored document", got, ok)
	}
}

// A later process meets a failing index: the stored index is kept, the
// stored document still answers, and nothing is downloaded again.
func TestRefreshKeepsStoredIndexWhenFetchFails(t *testing.T) {
	const base = "https://provider.example/v1"
	dir := t.TempDir()
	healthy := modelcatalogtest.NewServer(t, modelcatalogtest.Fixture{
		API:  apiFor(base, "a"),
		Docs: map[string]string{"a": docWithContext("a", 1000, 100)},
	})
	seed := NewStore(dir, healthy.Client(), zerolog.Nop())
	if err := seed.Refresh(t.Context()); err != nil {
		t.Fatalf("first Refresh: %v", err)
	}
	if err := seed.Ensure(t.Context(), base); err != nil {
		t.Fatalf("first Ensure: %v", err)
	}
	sick := modelcatalogtest.NewServer(t, modelcatalogtest.Fixture{
		API:         apiFor(base, "a"),
		Docs:        map[string]string{"a": docWithContext("a", 1000, 100)},
		IndexStatus: http.StatusInternalServerError,
	})
	store := NewStore(dir, sick.Client(), zerolog.Nop())

	if err := store.Refresh(t.Context()); err != nil {
		t.Fatalf("Refresh with a failing index = %v, want nil (the stored index is kept)", err)
	}
	if err := store.Ensure(t.Context(), base); err != nil {
		t.Fatalf("Ensure with a kept index = %v, want nil", err)
	}
	if sick.IndexHits() != 1 || sick.DocHits("a") != 0 {
		t.Errorf("hits = (index %d, doc a %d), want (1, 0)", sick.IndexHits(), sick.DocHits("a"))
	}
	if got, ok := store.For(base, apitypes.ProviderProtocolOpenAIResponses).Limits("m"); !ok || got != (Limits{Context: 1000, Output: 100}) {
		t.Errorf("Limits(m) = (%+v, %v), want ({1000 100}, true) from the stored document", got, ok)
	}
}

// A changed document that fails to download leaves the stored one in
// place: the old limits keep answering.
func TestEnsureKeepsStoredDocumentWhenRefetchFails(t *testing.T) {
	const base = "https://provider.example/v1"
	dir := t.TempDir()
	healthy := modelcatalogtest.NewServer(t, modelcatalogtest.Fixture{
		API:  apiFor(base, "a"),
		Docs: map[string]string{"a": docWithContext("a", 1000, 100)},
	})
	seed := NewStore(dir, healthy.Client(), zerolog.Nop())
	if err := seed.Refresh(t.Context()); err != nil {
		t.Fatalf("first Refresh: %v", err)
	}
	if err := seed.Ensure(t.Context(), base); err != nil {
		t.Fatalf("first Ensure: %v", err)
	}
	// Upstream changed the document, but serving it fails.
	sick := modelcatalogtest.NewServer(t, modelcatalogtest.Fixture{
		API:       apiFor(base, "a"),
		Docs:      map[string]string{"a": docWithContext("a", 2000, 100)},
		DocStatus: map[string]int{"a": http.StatusInternalServerError},
	})
	store := NewStore(dir, sick.Client(), zerolog.Nop())
	if err := store.Refresh(t.Context()); err != nil {
		t.Fatalf("second Refresh: %v", err)
	}

	if err := store.Ensure(t.Context(), base); err == nil {
		t.Fatal("Ensure with a failing document = nil, want an error")
	}
	if got, ok := store.For(base, apitypes.ProviderProtocolOpenAIResponses).Limits("m"); !ok || got != (Limits{Context: 1000, Output: 100}) {
		t.Errorf("Limits(m) = (%+v, %v), want the stored ({1000 100}, true)", got, ok)
	}
}

func TestRefreshFailsWhenNoMapCanBeBuilt(t *testing.T) {
	server := modelcatalogtest.NewServer(t, modelcatalogtest.Fixture{APIStatus: http.StatusInternalServerError})
	dir := t.TempDir()
	store := NewStore(dir, server.Client(), zerolog.Nop())

	if err := store.Refresh(t.Context()); err == nil {
		t.Fatal("Refresh with no map and a failing download = nil, want an error")
	}
	if _, err := os.Stat(filepath.Join(dir, "urls.json")); !os.IsNotExist(err) {
		t.Errorf("urls.json after a failed first map fetch: %v, want not-exist", err)
	}
}

func TestEnsureSkipsUnsafeProviderIDs(t *testing.T) {
	const base = "https://provider.example/v1"
	server := modelcatalogtest.NewServer(t, modelcatalogtest.Fixture{API: apiFor(base, "../x", "urls", "index")})
	dir := t.TempDir()
	store := NewStore(dir, server.Client(), zerolog.Nop())

	if err := store.Refresh(t.Context()); err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	if err := store.Ensure(t.Context(), base); err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	for _, id := range []string{"../x", "urls", "index"} {
		if server.DocHits(id) != 0 {
			t.Errorf("DocHits(%s) = %d, want 0 (never fetched)", id, server.DocHits(id))
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read dir: %v", err)
	}
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	slices.Sort(names)
	if !slices.Equal(names, []string{"index.json", "urls.json"}) {
		t.Errorf("dir entries = %v, want [index.json urls.json]", names)
	}

	// Remove honors the same rule: the control files survive.
	store.Remove("urls", "index")
	for _, name := range []string{"urls.json", "index.json"} {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Errorf("%s after Remove of its provider id: %v, want present", name, err)
		}
	}
}

func TestEnsureUnknownBaseURLFetchesNoDocument(t *testing.T) {
	server := modelcatalogtest.NewServer(t, modelcatalogtest.Fixture{
		API:  apiFor("https://known.example/v1", "a"),
		Docs: map[string]string{"a": docWithContext("a", 1000, 100)},
	})
	store := NewStore(t.TempDir(), server.Client(), zerolog.Nop())
	if err := store.Refresh(t.Context()); err != nil {
		t.Fatalf("Refresh: %v", err)
	}

	if err := store.Ensure(t.Context(), "https://nowhere.example"); err != nil {
		t.Fatalf("Ensure(unknown URL) = %v, want nil", err)
	}
	if server.APIHits() != 1 {
		t.Errorf("APIHits = %d, want 1", server.APIHits())
	}
	if server.DocHits("a") != 0 {
		t.Errorf("DocHits(a) = %d, want 0", server.DocHits("a"))
	}
}

// The catalog source is models.dev and nothing else, pinned as a literal
// rather than through the store's own constant: whatever client the store
// is given, Refresh requests the fixed endpoints — an unreachable catalog
// on the map download ends the pass, so that URL alone is asked.
func TestRefreshFetchesModelsDev(t *testing.T) {
	var reqs []string
	client := &http.Client{Transport: modelcatalogtest.RoundTripFunc(func(r *http.Request) (*http.Response, error) {
		reqs = append(reqs, r.URL.String())
		return nil, errors.New("catalog unreachable")
	})}
	store := NewStore(t.TempDir(), client, zerolog.Nop())

	if err := store.Refresh(t.Context()); err == nil {
		t.Fatal("Refresh with an unreachable catalog = nil, want an error")
	}
	if want := []string{"https://models.dev/experimental/v2.0/api.json"}; !slices.Equal(reqs, want) {
		t.Errorf("requests = %v, want %v", reqs, want)
	}
}

// A cancelled fetch is a stopped pass, not a failure: the map, the index
// and a document request it aborts log nothing. A deadline is a failure
// and still logs.
func TestCancelledFetchLogsNothing(t *testing.T) {
	const base = "https://provider.example/v1"
	server := modelcatalogtest.NewServer(t, modelcatalogtest.Fixture{
		API:  apiFor(base, "a"),
		Docs: map[string]string{"a": docWithContext("a", 1000, 100)},
	})
	dir := t.TempDir()
	seed := NewStore(dir, server.Client(), zerolog.Nop())
	if err := seed.Refresh(t.Context()); err != nil {
		t.Fatalf("seed Refresh: %v", err)
	}
	healthy := server.Client()
	var logs bytes.Buffer

	// The stop lands while the map request is in flight: the stored map
	// and index are kept.
	mapCtx, stopMap := context.WithCancel(t.Context())
	defer stopMap()
	store := NewStore(dir, &http.Client{Transport: modelcatalogtest.RoundTripFunc(func(r *http.Request) (*http.Response, error) {
		stopMap()
		return nil, r.Context().Err()
	})}, zerolog.New(&logs))
	if err := store.Refresh(mapCtx); err != nil {
		t.Errorf("Refresh stopped = %v, want nil (the stored map and index are kept)", err)
	}

	// The stop lands while the document request is in flight.
	docCtx, stopDoc := context.WithCancel(t.Context())
	defer stopDoc()
	store = NewStore(dir, &http.Client{Transport: modelcatalogtest.RoundTripFunc(func(r *http.Request) (*http.Response, error) {
		if strings.Contains(r.URL.Path, "/providers/") {
			stopDoc()
			return nil, r.Context().Err()
		}
		return healthy.Transport.RoundTrip(r)
	})}, zerolog.New(&logs))
	if err := store.Ensure(docCtx, base); !errors.Is(err, context.Canceled) {
		t.Errorf("Ensure stopped = %v, want context.Canceled", err)
	}
	if logs.Len() != 0 {
		t.Errorf("a stopped pass must log nothing, got:\n%s", logs.String())
	}

	// A deadline is a failure: the same requests that run out of time log.
	deadline, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	store = NewStore(dir, modelcatalogtest.HangingClient(), zerolog.New(&logs))
	if err := store.Ensure(deadline, base); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Ensure past the deadline = %v, want context.DeadlineExceeded", err)
	}
	if err := store.Refresh(deadline); err != nil {
		t.Errorf("Refresh past the deadline = %v, want nil (the stored map is kept)", err)
	}
	for _, want := range []string{"model catalog document fetch failed", "model catalog map refresh failed", "model catalog index refresh failed"} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("a fetch past its deadline must log %q, got:\n%s", want, logs.String())
		}
	}
}

// The request context is get's only deadline: a client without Timeout
// still cannot outlive the budget.
func TestGetHonorsContextDeadline(t *testing.T) {
	client := modelcatalogtest.HangingClient()

	start := time.Now()
	_, err := get(t.Context(), client, apiEndpoint, 50*time.Millisecond)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("get against a hanging transport = %v, want context.DeadlineExceeded", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("get took %s, want the 50ms budget", elapsed)
	}
}

func TestGetCapsBodySize(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.CopyN(w, zeroReader{}, catalogMaxBytes+1)
	}))
	t.Cleanup(srv.Close)

	_, err := get(t.Context(), srv.Client(), srv.URL, 10*time.Second)
	if err == nil || !strings.Contains(err.Error(), "exceeds the size cap") {
		t.Fatalf("get oversize body = %v, want an exceeds-the-size-cap error", err)
	}
}

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = 'x'
	}
	return len(p), nil
}
