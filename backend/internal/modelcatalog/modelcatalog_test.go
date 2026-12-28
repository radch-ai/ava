package modelcatalog

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/radch-ai/ava/backend/apitypes"
)

// snapshot serves models.dev's provider → models → limit.context shape:
// one sized model, one with a null context, one with no limit block.
const sampleSnapshot = `{
  "openrouter": {
    "api": "https://openrouter.ai/api/v1",
    "models": {
      "anthropic/claude-sonnet-4": {"limit": {"context": 200000, "output": 64000}},
      "lab/null-context": {"limit": {"context": null}},
      "lab/no-limit": {}
    }
  },
  "openai": {
    "api": "https://api.openai.com/v1",
    "models": {
      "openai/gpt-4o": {"limit": {"context": 128000}},
      "lab/output-only": {"limit": {"output": 4096}}
    }
  }
}`

// counter serves the snapshot (or a custom reply) and counts hits.
type counter struct {
	hits  atomic.Int64
	reply func(w http.ResponseWriter, r *http.Request)
}

func (c *counter) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	c.hits.Add(1)
	if c.reply != nil {
		c.reply(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(sampleSnapshot))
}

func TestLookupExactSuffixAndAmbiguity(t *testing.T) {
	c := NewFromMap(map[string]int{
		"vendor-a/shared-model":   1000,
		"vendor-b/shared-model":   2000, // same suffix, different window: dropped
		"vendor-c/sample-model":   4000,
		"vendor-d/sample-model":   4000, // same suffix, same window: kept
		"vendor-e/unique-model":   8000,
		"vendor-f/ambiguous-only": 9000,
		"vendor-g/ambiguous-only": 9001,
	})

	cases := []struct {
		id     string
		window int
		ok     bool
	}{
		{"vendor-a/shared-model", 1000, true},
		{"vendor-c/sample-model", 4000, true},
		{"vendor-e/unique-model", 8000, true},
		{"unique-model", 8000, true},
		{"sample-model", 4000, true},
		{"shared-model", 0, false},
		{"ambiguous-only", 0, false},
		{"nobody/knows-this", 0, false},
		{"", 0, false},
	}
	for _, tc := range cases {
		limits, ok := c.Lookup(tc.id)
		if limits.Context != tc.window || ok != tc.ok {
			t.Errorf("Lookup(%q) = (%+v, %t), want context %d / %t", tc.id, limits, ok, tc.window, tc.ok)
		}
		if ok && limits.Output != 0 {
			t.Errorf("Lookup(%q) output = %d, want 0 (NewFromMap carries no output)", tc.id, limits.Output)
		}
	}
}

func TestNilCatalogLookupMisses(t *testing.T) {
	var c *Catalog
	if limits, ok := c.Lookup("openai/gpt-4o"); ok || limits != (Limits{}) {
		t.Fatalf("nil Lookup = (%+v, %t), want (Limits{}, false)", limits, ok)
	}
}

func TestEmbeddedSnapshotParses(t *testing.T) {
	snap, err := decodeSnapshot(embeddedCatalog)
	if err != nil {
		t.Fatalf("decode embedded snapshot: %v", err)
	}
	flat := snap.Limits
	if len(flat) == 0 {
		t.Fatal("embedded snapshot carries no models")
	}
	if len(snap.Providers) == 0 {
		t.Fatal("embedded snapshot carries no providers")
	}
	if want := "https://api.z.ai/api/paas/v4"; snap.Providers["zai"].API != want {
		t.Fatalf("embedded providers[zai].api = %q, want %q", snap.Providers["zai"].API, want)
	}
	for id, limits := range flat {
		if limits.Context <= 0 && limits.Output <= 0 {
			t.Fatalf("embedded snapshot carries %q with no limit", id)
		}
		if limits.Context > apitypes.MaxModelContextWindow || limits.Output > apitypes.MaxModelContextWindow {
			t.Fatalf("embedded snapshot carries %q with an impossible limit %+v", id, limits)
		}
	}

	c, err := Load("", "", zerolog.Nop())
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if c == nil {
		t.Fatal("Load returned a nil catalog")
	}

	// Pin one canonical entry by content: the first anthropic/ id in the
	// snapshot with the window the file states. Re-vendoring may change
	// which model this is; the vendor prefix is the fixed anchor.
	var anchorID string
	var anchorWindow int
	for id, limits := range flat {
		if limits.Context <= 0 {
			continue
		}
		if strings.HasPrefix(id, "anthropic/") && (anchorID == "" || id < anchorID) {
			anchorID, anchorWindow = id, limits.Context
		}
	}
	if anchorID == "" {
		t.Fatal("embedded snapshot carries no anthropic/ model")
	}
	if got, ok := c.Lookup(anchorID); !ok || got.Context != anchorWindow {
		t.Fatalf("Lookup(%q) = (%+v, %t), want context %d", anchorID, got, ok, anchorWindow)
	}
}

func TestLoadFetchesPrunesAndPersists(t *testing.T) {
	srv := httptest.NewServer(&counter{})
	defer srv.Close()
	cachePath := filepath.Join(t.TempDir(), "catalog.json")

	c, err := Load(srv.URL, cachePath, zerolog.Nop())
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got, ok := c.Lookup("anthropic/claude-sonnet-4"); !ok || got != (Limits{Context: 200000, Output: 64000}) {
		t.Fatalf("fetched snapshot lookup = (%+v, %t), want both limits", got, ok)
	}
	if got, ok := c.Lookup("lab/output-only"); !ok || got != (Limits{Output: 4096}) {
		t.Fatalf("output-only lookup = (%+v, %t), want context missing and output 4096", got, ok)
	}
	if _, ok := c.Lookup("lab/null-context"); ok {
		t.Fatal("null context was kept")
	}
	if _, ok := c.Lookup("lab/no-limit"); ok {
		t.Fatal("model without a limit was kept")
	}

	body, err := os.ReadFile(cachePath)
	if err != nil {
		t.Fatalf("read cache: %v", err)
	}
	var persisted snapshot
	if err := json.Unmarshal(body, &persisted); err != nil {
		t.Fatalf("parse cache: %v", err)
	}
	if len(persisted.Limits) != 3 || persisted.Limits["openai/gpt-4o"] != (Limits{Context: 128000}) {
		t.Fatalf("cache = %v, want the three limited models", persisted.Limits)
	}
	if got := persisted.Limits["anthropic/claude-sonnet-4"]; got.Output != 64000 {
		t.Fatalf("cache output = %+v, want 64000 persisted beside the context", got)
	}
	if got := persisted.Providers["openai"]; got.API != "https://api.openai.com/v1" {
		t.Fatalf("cache providers[openai] = %+v, want the provider index persisted", got)
	}
	info, err := os.Stat(cachePath)
	if err != nil {
		t.Fatalf("stat cache: %v", err)
	}
	if perm := info.Mode().Perm(); perm != cacheFileMode {
		t.Fatalf("cache mode = %o, want %o", perm, cacheFileMode)
	}
}

func TestLoadEmptyURLNeverFetches(t *testing.T) {
	handler := &counter{}
	srv := httptest.NewServer(handler)
	defer srv.Close()
	cachePath := filepath.Join(t.TempDir(), "catalog.json")
	if err := os.WriteFile(cachePath, []byte(`{"cache-only/model": 1234}`), 0o644); err != nil {
		t.Fatalf("seed cache: %v", err)
	}

	c, err := Load("", cachePath, zerolog.Nop())
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := handler.hits.Load(); got != 0 {
		t.Fatalf("fetch hits = %d, want 0", got)
	}
	if _, ok := c.Lookup("cache-only/model"); ok {
		t.Fatal("cache was read with an empty url")
	}
	snap, err := decodeSnapshot(embeddedCatalog)
	if err != nil {
		t.Fatalf("decode embedded snapshot: %v", err)
	}
	flat := snap.Limits
	if len(flat) == 0 {
		t.Fatal("embedded snapshot carries no models")
	}
	for id, limits := range flat {
		if got, ok := c.Lookup(id); !ok || got != limits {
			t.Fatalf("embedded lookup(%q) = (%+v, %t), want %+v", id, got, ok, limits)
		}
		break
	}
}

func TestLoadFallsBackToCacheOnFetchFailure(t *testing.T) {
	srv := httptest.NewServer(&counter{reply: func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}})
	defer srv.Close()
	cachePath := filepath.Join(t.TempDir(), "catalog.json")
	if err := os.WriteFile(cachePath, []byte(`{"limits":{"cached/model":{"context":4321}},"providers":{}}`), 0o644); err != nil {
		t.Fatalf("seed cache: %v", err)
	}

	c, err := Load(srv.URL, cachePath, zerolog.Nop())
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got, ok := c.Lookup("cached/model"); !ok || got.Context != 4321 || got.Output != 0 {
		t.Fatalf("cache fallback lookup = (%+v, %t), want context 4321 with no output", got, ok)
	}
}

// A windowless cache file is a miss, not a catalog: the embedded
// snapshot stays in place when the boot fetch fails and the cache
// decodes to nothing usable.
func TestLoadCacheFallbackRejectsWindowlessCache(t *testing.T) {
	srv := httptest.NewServer(&counter{reply: func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}})
	defer srv.Close()
	cachePath := filepath.Join(t.TempDir(), "catalog.json")
	if err := os.WriteFile(cachePath, []byte(`{"limits":{"zero/a":{"context":0}},"providers":{}}`), 0o600); err != nil {
		t.Fatalf("seed cache: %v", err)
	}

	c, err := Load(srv.URL, cachePath, zerolog.Nop())
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	snap, err := decodeSnapshot(embeddedCatalog)
	if err != nil {
		t.Fatalf("decode embedded: %v", err)
	}
	for id, limits := range snap.Limits {
		if got, ok := c.Lookup(id); !ok || got != limits {
			t.Fatalf("embedded id %s lost to a windowless cache (ok=%t limits=%+v)", id, ok, got)
		}
		break
	}
}

func TestLoadRejectsWindowlessSnapshots(t *testing.T) {
	srv := httptest.NewServer(&counter{reply: func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"drift": {"models": {"x/y": {}}}}`))
	}})
	defer srv.Close()

	c, err := Load(srv.URL, "", zerolog.Nop())
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if _, ok := c.Lookup("x/y"); ok {
		t.Fatal("windowless snapshot replaced the catalog")
	}
	snap, err := decodeSnapshot(embeddedCatalog)
	if err != nil {
		t.Fatalf("decode embedded snapshot: %v", err)
	}
	for id, limits := range snap.Limits {
		if got, ok := c.Lookup(id); !ok || got != limits {
			t.Fatalf("embedded lookup(%q) = (%+v, %t), want %+v", id, got, ok, limits)
		}
		break
	}
}

func TestLookupMissSchedulesOneRefresh(t *testing.T) {
	handler := &counter{}
	srv := httptest.NewServer(handler)
	defer srv.Close()

	c, err := Load(srv.URL, "", zerolog.Nop())
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := handler.hits.Load(); got != 1 {
		t.Fatalf("load hits = %d, want 1", got)
	}

	// The boot fetch counts as this process's refresh: a miss right
	// after boot must not download again.
	if _, ok := c.Lookup("nobody/knows-this"); ok {
		t.Fatal("unknown id resolved")
	}
	time.Sleep(100 * time.Millisecond)
	if got := handler.hits.Load(); got != 1 {
		t.Fatalf("post-boot miss hits = %d, want 1 — boot fetch is the refresh", got)
	}

	// Once the interval has aged, a miss schedules exactly one refresh.
	c.mu.Lock()
	c.lastRefresh = time.Time{}
	c.mu.Unlock()
	if _, ok := c.Lookup("nobody/knows-this"); ok {
		t.Fatal("unknown id resolved")
	}
	waitFor(t, func() bool { return handler.hits.Load() == 2 })

	// And the refresh resets the interval: the next miss stays quiet.
	if _, ok := c.Lookup("nobody/knows-this"); ok {
		t.Fatal("unknown id resolved after refresh")
	}
	time.Sleep(100 * time.Millisecond)
	if got := handler.hits.Load(); got != 2 {
		t.Fatalf("refresh hits = %d, want 2 — a miss must not refetch within the interval", got)
	}
}

// Two providers declaring one model id with different windows resolve the
// tightest stated bound, deterministically — never Go's map order.
func TestLoadTakesSmallestOnCrossProviderCollision(t *testing.T) {
	body := `{
		"provider-a": {"models": {"shared/model": {"limit": {"context": 1000000}}}},
		"provider-b": {"models": {"shared/model": {"limit": {"context": 131072}}}}
	}`
	srv := httptest.NewServer(&counter{reply: func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(body))
	}})
	defer srv.Close()

	for i := 0; i < 5; i++ {
		c, err := Load(srv.URL, "", zerolog.Nop())
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if got, ok := c.Lookup("shared/model"); !ok || got.Context != 131072 {
			t.Fatalf("collision lookup = (%+v, %t), want context 131072", got, ok)
		}
	}
}

// A catalog body past the cap is refused, never buffered whole — even
// when it is well-formed and would otherwise parse.
func TestLoadRejectsOversizeBody(t *testing.T) {
	pad := strings.Repeat("a", catalogMaxBytes)
	body := `{"pad":"` + pad + `","p":{"models":{"x/y":{"limit":{"context":100}}}}}`
	srv := httptest.NewServer(&counter{reply: func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(body))
	}})
	defer srv.Close()

	c, err := Load(srv.URL, "", zerolog.Nop())
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if _, ok := c.Lookup("x/y"); ok {
		t.Fatal("oversize body became the catalog")
	}
	if snap, err := decodeSnapshot(embeddedCatalog); err != nil || len(snap.Limits) == 0 {
		t.Fatalf("embedded snapshot not served after oversize body: %v", err)
	}
}

// Values that cannot be a capacity never resolve.
func TestDecodeSnapshotDropsNonPositive(t *testing.T) {
	snap, err := decodeSnapshot([]byte(`{"limits":{"zero/model":{"context":0},"neg/model":{"context":-5},"big/model":{"context":99999999},"ok/model":{"context":100}},"providers":{}}`))
	if err != nil {
		t.Fatalf("decodeSnapshot: %v", err)
	}
	if len(snap.Limits) != 1 || snap.Limits["ok/model"] != (Limits{Context: 100}) {
		t.Fatalf("limits = %v, want only ok/model", snap.Limits)
	}
}

// One decoder reads the object limit shape: context and output are
// independent and each may be absent.
func TestDecodeSnapshotObjectShape(t *testing.T) {
	snap, err := decodeSnapshot([]byte(`{"limits":{
		"both/model": {"context": 1000, "output": 200},
		"output-only/model": {"context": null, "output": 32000},
		"junk/model": {"context": 0, "output": -1}
	},"providers":{}}`))
	if err != nil {
		t.Fatalf("decodeSnapshot: %v", err)
	}
	want := map[string]Limits{
		"both/model":        {Context: 1000, Output: 200},
		"output-only/model": {Output: 32000},
	}
	if len(snap.Limits) != len(want) {
		t.Fatalf("limits = %v, want %v", snap.Limits, want)
	}
	for id, limits := range want {
		if snap.Limits[id] != limits {
			t.Errorf("limits[%q] = %+v, want %+v", id, snap.Limits[id], limits)
		}
	}
}

// A cache carrying junk values serves only the real ones.
func TestLoadCacheFallbackDropsNonPositive(t *testing.T) {
	srv := httptest.NewServer(&counter{reply: func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}})
	defer srv.Close()
	cachePath := filepath.Join(t.TempDir(), "catalog.json")
	if err := os.WriteFile(cachePath,
		[]byte(`{"limits":{"zero/alpha":{"context":0},"ok/beta":{"context":500}},"providers":{}}`), 0o600); err != nil {
		t.Fatalf("seed cache: %v", err)
	}

	c, err := Load(srv.URL, cachePath, zerolog.Nop())
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if _, ok := c.Lookup("zero/alpha"); ok {
		t.Fatal("zero window resolved from cache")
	}
	if got, ok := c.Lookup("ok/beta"); !ok || got.Context != 500 {
		t.Fatalf("cache fallback lookup = (%+v, %t), want context 500", got, ok)
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("condition not met within 2s")
}

// Ambiguity is decided per field: ids that agree on the context window
// keep the suffix's context even when their output caps differ, and the
// other way around.
func TestLookupSuffixAmbiguityIsPerField(t *testing.T) {
	c := &Catalog{}
	c.set(snapshot{Limits: map[string]Limits{
		"vendor-a/shared-ctx": {Context: 128000, Output: 32000},
		"vendor-b/shared-ctx": {Context: 128000, Output: 64000},
		"vendor-c/shared-out": {Context: 100000, Output: 16000},
		"vendor-d/shared-out": {Context: 200000, Output: 16000},
	}})
	if limits, ok := c.Lookup("shared-ctx"); !ok || limits.Context != 128000 || limits.Output != 0 {
		t.Fatalf("Lookup(shared-ctx) = (%+v, %t), want context 128000 and no output", limits, ok)
	}
	if limits, ok := c.Lookup("shared-out"); !ok || limits.Context != 0 || limits.Output != 16000 {
		t.Fatalf("Lookup(shared-out) = (%+v, %t), want output 16000 and no context", limits, ok)
	}
	if limits, ok := c.Lookup("my-gateway/shared-ctx"); !ok || limits.Context != 128000 || limits.Output != 0 {
		t.Fatalf("Lookup(my-gateway/shared-ctx) = (%+v, %t), want context 128000 and no output", limits, ok)
	}
}

func TestPruneKeepsProviderIndex(t *testing.T) {
	body := `{
		"zai": {"api": "https://api.z.ai/api/paas/v4", "models": {
			"glm-5.4": {"limit": {"context": 1048576}},
			"glm-5.3": {"limit": {"context": 1048576}}
		}},
		"bare": {"api": "", "models": {"only/model": {"limit": {"context": 1000}}}}
	}`
	snap, err := prune([]byte(body))
	if err != nil {
		t.Fatalf("prune: %v", err)
	}
	zai, ok := snap.Providers["zai"]
	if !ok {
		t.Fatalf("providers = %+v, want zai indexed", snap.Providers)
	}
	if zai.API != "https://api.z.ai/api/paas/v4" || len(zai.Models) != 2 ||
		zai.Models[0] != "glm-5.3" || zai.Models[1] != "glm-5.4" {
		t.Fatalf("providers[zai] = %+v, want api and sorted models", zai)
	}
	if _, ok := snap.Providers["bare"]; ok {
		t.Fatal("a provider without an api was indexed")
	}
	if snap.Limits["only/model"].Context != 1000 {
		t.Fatalf("bare provider's model limits dropped: %+v", snap.Limits)
	}
}

func TestProviderMatchesByBaseURL(t *testing.T) {
	c := NewFromProviderIndex(map[string]Provider{
		"a": {API: "https://h/api/v4", Models: []string{"m1"}},
		"b": {API: "https://h/api", Models: []string{"m2", "m3"}},
	})
	cases := []struct {
		base    string
		wantAPI string
		ok      bool
	}{
		{"https://h/api/v4", "https://h/api/v4", true},
		{"https://h/api/v4/", "https://h/api/v4", true},
		{"https://H/api", "https://h/api", true},
		{"https://h/api/other", "https://h/api", true},
		{"https://user:pw@h/api/v4?x=1", "https://h/api/v4", true},
		{"https://h/other", "", false},
		{"", "", false},
		{"not a url", "", false},
		{"ftp://h/api", "", false},
	}
	for _, tc := range cases {
		got, ok := c.Provider(tc.base)
		if ok != tc.ok || got.API != tc.wantAPI {
			t.Errorf("Provider(%q) = (%+v, %t), want api %q / %t", tc.base, got, ok, tc.wantAPI, tc.ok)
		}
	}
	var nilCatalog *Catalog
	if _, ok := nilCatalog.Provider("https://h/api"); ok {
		t.Error("nil catalog matched a provider")
	}
	// Two providers on one api: the lower key wins, every time.
	tied := NewFromProviderIndex(map[string]Provider{
		"b": {API: "https://h/api/v4", Models: []string{"m4"}},
		"a": {API: "https://h/api/v4", Models: []string{"m1"}},
	})
	for i := range 50 {
		if got, ok := tied.Provider("https://h/api/v4"); !ok || got.Models[0] != "m1" {
			t.Fatalf("tie #%d: Provider = (%+v, %t), want a (m1)", i, got, ok)
		}
	}
	// Length still wins over key order.
	longer := NewFromProviderIndex(map[string]Provider{
		"a": {API: "https://h/api", Models: []string{"m2"}},
		"b": {API: "https://h/api/v4", Models: []string{"m1"}},
	})
	if got, ok := longer.Provider("https://h/api/v4"); !ok || got.Models[0] != "m1" {
		t.Fatalf("longer api lost to key order: (%+v, %t), want b (m1)", got, ok)
	}
}

func TestDecodeSnapshotRejectsFlatShape(t *testing.T) {
	if _, err := decodeSnapshot([]byte(`{"m":{"context":1000}}`)); err == nil {
		t.Fatal("decodeSnapshot accepted a flat map, want an error")
	}
	snap, err := decodeSnapshot([]byte(`{"limits":{"m":{"context":1000}},"providers":{}}`))
	if err != nil {
		t.Fatalf("decodeSnapshot: %v", err)
	}
	if snap.Limits["m"].Context != 1000 {
		t.Fatalf("limits[m] = %+v, want context 1000", snap.Limits["m"])
	}
}

func TestLoadRejectsFlatCacheFile(t *testing.T) {
	srv := httptest.NewServer(&counter{reply: func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}})
	defer srv.Close()
	cachePath := filepath.Join(t.TempDir(), "catalog.json")
	if err := os.WriteFile(cachePath, []byte(`{"m":{"context":1000}}`), 0o600); err != nil {
		t.Fatalf("seed cache: %v", err)
	}

	c, err := Load(srv.URL, cachePath, zerolog.Nop())
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if _, ok := c.Lookup("google/gemma-3"); !ok {
		t.Fatal("embedded snapshot not served after a flat-shape cache file")
	}
	if _, ok := c.Lookup("m"); ok {
		t.Fatal("flat-shape cache file was read")
	}
}
