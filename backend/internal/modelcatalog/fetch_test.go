package modelcatalog

import (
	"context"
	"encoding/json"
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

// ageIndex rewrites <dir>/index.json's fetchedAt into the past, so the
// next store (a later process) refreshes the index instead of reusing
// it.
func ageIndex(t *testing.T, dir string, age time.Duration) {
	t.Helper()
	path := filepath.Join(dir, "index.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read index.json: %v", err)
	}
	var idx indexCache
	if err := json.Unmarshal(raw, &idx); err != nil {
		t.Fatalf("parse index.json: %v", err)
	}
	idx.FetchedAt = time.Now().Add(-age)
	body, err := json.Marshal(idx)
	if err != nil {
		t.Fatalf("marshal index.json: %v", err)
	}
	if err := os.WriteFile(path, body, cacheFileMode); err != nil {
		t.Fatalf("write index.json: %v", err)
	}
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

func TestEnsureFetchesMapIndexAndDocumentsOnce(t *testing.T) {
	const base = "https://provider.example/v1"
	server := modelcatalogtest.NewServer(t, modelcatalogtest.Fixture{
		API:  apiFor(base, "a"),
		Docs: map[string]string{"a": docWithContext("a", 1000, 100)},
	})
	// Fresh directory: the store creates it, so its mode is the store's.
	dir := filepath.Join(t.TempDir(), "model-catalog")
	store := NewStore(dir, server.Client(), zerolog.Nop())
	if err := store.Ensure(t.Context(), base); err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	if server.APIHits() != 1 || server.IndexHits() != 1 || server.DocHits("a") != 1 {
		t.Errorf("hits = (api %d, index %d, doc a %d), want (1, 1, 1)",
			server.APIHits(), server.IndexHits(), server.DocHits("a"))
	}
	if got, ok := store.For(base, apitypes.ProviderProtocolOpenAIResponses).Limits("m"); !ok || got != (Limits{Context: 1000, Output: 100}) {
		t.Errorf("Limits(m) = (%+v, %v), want ({1000 100}, true)", got, ok)
	}
	for name, want := range map[string]fs.FileMode{
		".":          0o700,
		"urls.json":  cacheFileMode,
		"index.json": cacheFileMode,
		"a.json":     cacheFileMode,
	} {
		info, err := os.Stat(filepath.Join(dir, name))
		if err != nil {
			t.Fatalf("stat %s: %v", name, err)
		}
		if got := info.Mode().Perm(); got != want {
			t.Errorf("%s mode = %o, want %o", name, got, want)
		}
	}

	if err := store.Ensure(t.Context(), base); err != nil {
		t.Fatalf("second Ensure: %v", err)
	}
	if server.APIHits() != 1 || server.IndexHits() != 1 || server.DocHits("a") != 1 {
		t.Errorf("hits after second Ensure = (api %d, index %d, doc a %d), want unchanged (1, 1, 1)",
			server.APIHits(), server.IndexHits(), server.DocHits("a"))
	}
}

func TestEnsureRefetchesDocumentOnHashChange(t *testing.T) {
	const base = "https://provider.example/v1"
	server := modelcatalogtest.NewServer(t, modelcatalogtest.Fixture{
		API:  apiFor(base, "a"),
		Docs: map[string]string{"a": docWithContext("a", 1000, 100)},
	})
	dir := t.TempDir()
	if err := NewStore(dir, server.Client(), zerolog.Nop()).Ensure(t.Context(), base); err != nil {
		t.Fatalf("first Ensure: %v", err)
	}
	if server.DocHits("a") != 1 {
		t.Fatalf("DocHits after first Ensure = %d, want 1", server.DocHits("a"))
	}

	// A day later the stale index refreshes; an unchanged hash skips
	// the document download.
	ageIndex(t, dir, 48*time.Hour)
	store := NewStore(dir, server.Client(), zerolog.Nop())
	if err := store.Ensure(t.Context(), base); err != nil {
		t.Fatalf("unchanged Ensure: %v", err)
	}
	if server.IndexHits() != 2 || server.DocHits("a") != 1 {
		t.Errorf("hits after unchanged index refresh = (index %d, doc a %d), want (2, 1)",
			server.IndexHits(), server.DocHits("a"))
	}

	// The document changes upstream: the refreshed index carries a new
	// hash and that one document downloads again.
	server.SetDoc("a", docWithContext("a", 2000, 100))
	ageIndex(t, dir, 48*time.Hour)
	store = NewStore(dir, server.Client(), zerolog.Nop())
	if err := store.Ensure(t.Context(), base); err != nil {
		t.Fatalf("changed Ensure: %v", err)
	}
	if server.IndexHits() != 3 || server.DocHits("a") != 2 {
		t.Errorf("hits after hash change = (index %d, doc a %d), want (3, 2)",
			server.IndexHits(), server.DocHits("a"))
	}
	if got, ok := store.For(base, apitypes.ProviderProtocolOpenAIResponses).Limits("m"); !ok || got.Context != 2000 {
		t.Errorf("Limits(m) = (%+v, %v), want context 2000 after the refetch", got, ok)
	}
}

func TestEnsureKeepsStaleMapWhenDownloadFails(t *testing.T) {
	const base = "https://provider.example/v1"
	server := modelcatalogtest.NewServer(t, modelcatalogtest.Fixture{
		APIStatus: http.StatusInternalServerError,
		Docs:      map[string]string{"a": docWithContext("a", 1000, 100)},
	})
	dir := t.TempDir()
	stale := time.Now().Add(-48 * time.Hour).UTC().Truncate(time.Second)
	seedURLMap(t, dir, stale, map[string][]string{base: {"a"}})
	store := NewStore(dir, server.Client(), zerolog.Nop())

	if err := store.Ensure(t.Context(), base); err != nil {
		t.Fatalf("Ensure with a stale map = %v, want nil (the stale map is kept)", err)
	}
	if server.DocHits("a") != 1 {
		t.Errorf("DocHits(a) = %d, want 1 (the kept map still resolves the document)", server.DocHits("a"))
	}
	var onDisk urlMap
	raw, err := os.ReadFile(filepath.Join(dir, "urls.json"))
	if err != nil {
		t.Fatalf("read urls.json: %v", err)
	}
	if err := json.Unmarshal(raw, &onDisk); err != nil {
		t.Fatalf("parse urls.json: %v", err)
	}
	if !onDisk.FetchedAt.Equal(stale) {
		t.Errorf("urls.json fetchedAt = %v, want the seeded stale %v unchanged", onDisk.FetchedAt, stale)
	}
}

// A later process meets a failing index: the stale index is kept, the
// stored document still answers, and nothing is downloaded again.
func TestEnsureKeepsStaleIndexWhenFetchFails(t *testing.T) {
	const base = "https://provider.example/v1"
	dir := t.TempDir()
	healthy := modelcatalogtest.NewServer(t, modelcatalogtest.Fixture{
		API:  apiFor(base, "a"),
		Docs: map[string]string{"a": docWithContext("a", 1000, 100)},
	})
	if err := NewStore(dir, healthy.Client(), zerolog.Nop()).Ensure(t.Context(), base); err != nil {
		t.Fatalf("first Ensure: %v", err)
	}
	ageIndex(t, dir, 48*time.Hour)
	sick := modelcatalogtest.NewServer(t, modelcatalogtest.Fixture{
		API:         apiFor(base, "a"),
		Docs:        map[string]string{"a": docWithContext("a", 1000, 100)},
		IndexStatus: http.StatusInternalServerError,
	})
	store := NewStore(dir, sick.Client(), zerolog.Nop())

	if err := store.Ensure(t.Context(), base); err != nil {
		t.Fatalf("Ensure with a failing index = %v, want nil (the stale index is kept)", err)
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
	if err := NewStore(dir, healthy.Client(), zerolog.Nop()).Ensure(t.Context(), base); err != nil {
		t.Fatalf("first Ensure: %v", err)
	}
	ageIndex(t, dir, 48*time.Hour)
	// Upstream changed the document, but serving it fails.
	sick := modelcatalogtest.NewServer(t, modelcatalogtest.Fixture{
		API:       apiFor(base, "a"),
		Docs:      map[string]string{"a": docWithContext("a", 2000, 100)},
		DocStatus: map[string]int{"a": http.StatusInternalServerError},
	})
	store := NewStore(dir, sick.Client(), zerolog.Nop())

	if err := store.Ensure(t.Context(), base); err == nil {
		t.Fatal("Ensure with a failing document = nil, want an error")
	}
	if got, ok := store.For(base, apitypes.ProviderProtocolOpenAIResponses).Limits("m"); !ok || got != (Limits{Context: 1000, Output: 100}) {
		t.Errorf("Limits(m) = (%+v, %v), want the stored ({1000 100}, true)", got, ok)
	}
}

func TestEnsureWithoutMapFailsWhenDownloadFails(t *testing.T) {
	server := modelcatalogtest.NewServer(t, modelcatalogtest.Fixture{APIStatus: http.StatusInternalServerError})
	dir := t.TempDir()
	store := NewStore(dir, server.Client(), zerolog.Nop())

	if err := store.Ensure(t.Context(), "https://provider.example/v1"); err == nil {
		t.Fatal("Ensure with no map and a failing download = nil, want an error")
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
// is given, Ensure requests the fixed endpoints — an unreachable catalog
// on the map download ends the pass, so that URL alone is asked.
func TestEnsureFetchesModelsDev(t *testing.T) {
	var reqs []string
	client := &http.Client{Transport: modelcatalogtest.RoundTripFunc(func(r *http.Request) (*http.Response, error) {
		reqs = append(reqs, r.URL.String())
		return nil, errors.New("catalog unreachable")
	})}
	store := NewStore(t.TempDir(), client, zerolog.Nop())

	if err := store.Ensure(t.Context(), "https://provider.example/v1"); err == nil {
		t.Fatal("Ensure with an unreachable catalog = nil, want an error")
	}
	if want := []string{"https://models.dev/experimental/v2.0/api.json"}; !slices.Equal(reqs, want) {
		t.Errorf("requests = %v, want %v", reqs, want)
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

func TestDueStampsOncePerInterval(t *testing.T) {
	store := NewStore(t.TempDir(), offlineClient(t), zerolog.Nop())
	if !store.Due() {
		t.Fatal("first Due = false, want true")
	}
	if store.Due() {
		t.Fatal("second Due = true, want false")
	}
	store.mu.Lock()
	store.lastAttempt = time.Now().Add(-refreshInterval)
	store.mu.Unlock()
	if !store.Due() {
		t.Error("Due after refreshInterval = false, want true")
	}
}

// seedURLMap writes urls.json with an explicit fetchedAt, simulating a
// map stored by an earlier process.
func seedURLMap(t *testing.T, dir string, fetchedAt time.Time, urls map[string][]string) {
	t.Helper()
	body, err := json.Marshal(urlMap{FetchedAt: fetchedAt, URLs: urls})
	if err != nil {
		t.Fatalf("marshal urls.json: %v", err)
	}
	writeDoc(t, dir, "urls.json", string(body))
}
