package modelcatalog

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/rs/zerolog"

	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/backend/internal/modelcatalog/modelcatalogtest"
)

// offlineClient answers a client no store may use: these tests read
// only what is on disk, so any request is a failure.
func offlineClient(t *testing.T) *http.Client {
	t.Helper()
	return &http.Client{Transport: modelcatalogtest.RoundTripFunc(func(r *http.Request) (*http.Response, error) {
		t.Errorf("unexpected catalog request %s", r.URL)
		return nil, errors.New("unexpected catalog request")
	})}
}

func writeDoc(t *testing.T, dir, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(body), cacheFileMode); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
}

func TestStoreLimitsUseFirstClaimantStatingAUsableValue(t *testing.T) {
	dir := t.TempDir()
	modelcatalogtest.SeedURLMap(t, dir, map[string][]string{"https://h/api": {"a", "b"}})
	writeDoc(t, dir, "a.json", `{"id":"a","models":{"shared":{"type":"chat","limit":{"context":0,"output":500}},"reverse":{"type":"chat","limit":{"context":3000}},"a-only":{"type":"chat","limit":{"context":2000}}}}`)
	writeDoc(t, dir, "b.json", `{"id":"b","models":{"shared":{"type":"chat","limit":{"context":1000,"output":700}},"reverse":{"type":"chat","limit":{"context":9000,"output":800}}}}`)
	store := NewStore(dir, offlineClient(t), zerolog.Nop())

	docs := store.For("https://h/api", apitypes.ProviderProtocolOpenAIResponses)
	if got := docs.Context("shared"); got != 1000 {
		t.Errorf("Context(shared) = %d, want 1000 from b: a's stated 0 is unusable", got)
	}
	if got := docs.Output("shared"); got != 500 {
		t.Errorf("Output(shared) = %d, want 500 from a, the first usable value", got)
	}
	if got := docs.Context("reverse"); got != 3000 {
		t.Errorf("Context(reverse) = %d, want 3000 from a, the first usable value", got)
	}
	if got := docs.Output("reverse"); got != 800 {
		t.Errorf("Output(reverse) = %d, want 800 from b: a states no output", got)
	}
	if got := docs.Context("a-only"); got != 2000 {
		t.Errorf("Context(a-only) = %d, want 2000 from a", got)
	}
	if got := docs.Context("nope"); got != 0 {
		t.Errorf("Context(nope) = %d, want 0", got)
	}
	if got := docs.Output("nope"); got != 0 {
		t.Errorf("Output(nope) = %d, want 0", got)
	}
}

func TestStoreChatModelsAreTheClaimantIntersection(t *testing.T) {
	dir := t.TempDir()
	modelcatalogtest.SeedURLMap(t, dir, map[string][]string{"https://h/api": {"a", "b"}})
	writeDoc(t, dir, "a.json", `{"id":"a","models":{"z-shared":{"type":"chat"},"a1":{"type":"chat"},"a-shared":{"type":"chat"},"img":{"type":"image"}}}`)
	writeDoc(t, dir, "b.json", `{"id":"b","models":{"z-shared":{"type":"chat"},"b1":{"type":"chat"},"a-shared":{"type":"chat"},"img":{"type":"image"}}}`)
	store := NewStore(dir, offlineClient(t), zerolog.Nop())

	ids := store.For("https://h/api", apitypes.ProviderProtocolOpenAIResponses).ChatModels()
	if !slices.Equal(ids, []string{"a-shared", "z-shared"}) {
		t.Errorf("ChatModels = %v, want [a-shared z-shared] sorted", ids)
	}
}

func TestStoreChatModelsAreEmptyWhenClaimantsDisagree(t *testing.T) {
	dir := t.TempDir()
	modelcatalogtest.SeedURLMap(t, dir, map[string][]string{"https://h/api": {"a", "b"}})
	writeDoc(t, dir, "a.json", `{"id":"a","models":{"a1":{"type":"chat"}}}`)
	writeDoc(t, dir, "b.json", `{"id":"b","models":{"b1":{"type":"chat"}}}`)
	store := NewStore(dir, offlineClient(t), zerolog.Nop())

	if ids := store.For("https://h/api", apitypes.ProviderProtocolOpenAIResponses).ChatModels(); len(ids) != 0 {
		t.Errorf("ChatModels = %v, want empty", ids)
	}
}

func TestStoreChatModelsDropModelsNotChatEverywhere(t *testing.T) {
	dir := t.TempDir()
	modelcatalogtest.SeedURLMap(t, dir, map[string][]string{"https://h/api": {"a", "b"}})
	writeDoc(t, dir, "a.json", `{"id":"a","models":{"shared":{"type":"chat"}}}`)
	writeDoc(t, dir, "b.json", `{"id":"b","models":{"shared":{"type":"image"}}}`)
	store := NewStore(dir, offlineClient(t), zerolog.Nop())

	if ids := store.For("https://h/api", apitypes.ProviderProtocolOpenAIResponses).ChatModels(); len(ids) != 0 {
		t.Errorf("ChatModels = %v, want empty: shared is chat in one document only", ids)
	}
}

func TestStoreChatModelsIntersectV1ClaimantsOnly(t *testing.T) {
	dir := t.TempDir()
	modelcatalogtest.SeedURLMap(t, dir, map[string][]string{"https://h/api": {"plain"}, "https://h/api/v1": {"v1a", "v1b"}})
	writeDoc(t, dir, "plain.json", `{"id":"plain","models":{"plain-only":{"type":"chat"}}}`)
	writeDoc(t, dir, "v1a.json", `{"id":"v1a","models":{"shared":{"type":"chat"}}}`)
	writeDoc(t, dir, "v1b.json", `{"id":"v1b","models":{"shared":{"type":"chat"},"v1b-only":{"type":"chat"}}}`)
	store := NewStore(dir, offlineClient(t), zerolog.Nop())

	ids := store.For("https://h/api", apitypes.ProviderProtocolAnthropic).ChatModels()
	if !slices.Equal(ids, []string{"shared"}) {
		t.Errorf("anthropic ChatModels = %v, want [shared] from the /v1 claimants", ids)
	}
}

func TestStoreChatModelsUseStoredDocumentsOnly(t *testing.T) {
	dir := t.TempDir()
	modelcatalogtest.SeedURLMap(t, dir, map[string][]string{"https://h/api": {"a", "b"}})
	writeDoc(t, dir, "a.json", `{"id":"a","models":{"a1":{"type":"chat"}}}`)
	store := NewStore(dir, offlineClient(t), zerolog.Nop())

	ids := store.For("https://h/api", apitypes.ProviderProtocolOpenAIResponses).ChatModels()
	if !slices.Equal(ids, []string{"a1"}) {
		t.Errorf("ChatModels = %v, want [a1]: b's document is not stored", ids)
	}
}

func TestStoreForAnthropicPrefersV1(t *testing.T) {
	dir := t.TempDir()
	modelcatalogtest.SeedURLMap(t, dir, map[string][]string{"https://h/api": {"plain"}, "https://h/api/v1": {"v1"}})
	writeDoc(t, dir, "plain.json", `{"id":"plain","models":{"m":{"type":"chat","limit":{"context":2000}},"plain-only":{"type":"chat","limit":{"context":3000}}}}`)
	writeDoc(t, dir, "v1.json", `{"id":"v1","models":{"m":{"type":"chat","limit":{"context":1000}}}}`)
	store := NewStore(dir, offlineClient(t), zerolog.Nop())

	if got := store.For("https://h/api", apitypes.ProviderProtocolAnthropic).Context("m"); got != 1000 {
		t.Errorf("anthropic Context(m) = %d, want 1000 from the /v1 claimant", got)
	}
	if got := store.For("https://h/api", apitypes.ProviderProtocolOpenAIResponses).Context("m"); got != 2000 {
		t.Errorf("openai Context(m) = %d, want 2000 from the plain claimant", got)
	}
	if got := store.For("https://h/api", apitypes.ProviderProtocolAnthropic).Context("plain-only"); got != 0 {
		t.Errorf("anthropic Context(plain-only) = %d, want 0: the plain claimant is the fallback, never merged", got)
	}
	if got := store.For("https://h/api", apitypes.ProviderProtocolOpenAIResponses).Context("plain-only"); got != 3000 {
		t.Errorf("openai Context(plain-only) = %d, want 3000 from the plain claimant", got)
	}
}

func TestStoreForOpenAIUsesConfiguredBaseOnly(t *testing.T) {
	dir := t.TempDir()
	modelcatalogtest.SeedURLMap(t, dir, map[string][]string{"https://h/api/v1": {"a"}})
	writeDoc(t, dir, "a.json", `{"id":"a","models":{"m":{"type":"chat","limit":{"context":1000}}}}`)
	store := NewStore(dir, offlineClient(t), zerolog.Nop())

	if docs := store.For("https://h/api", apitypes.ProviderProtocolAnthropic); !docs.Found() {
		t.Error("anthropic base without /v1 must reach the /v1 claimant")
	}
	if docs := store.For("https://h/api", apitypes.ProviderProtocolOpenAIResponses); docs.Found() {
		t.Error("openai reads the configured base only; /v1 is not appended")
	}
	if docs := store.For("https://h/api/v1", apitypes.ProviderProtocolOpenAIResponses); !docs.Found() {
		t.Error("openai base already includes /v1 and must match the /v1 claimant")
	}
	if docs := store.For("https://h/api/v1", apitypes.ProviderProtocolAnthropic); !docs.Found() {
		t.Error("a base already ending in /v1 must match the /v1 claimant")
	}
}

func TestNilStoreKnowsNothing(t *testing.T) {
	var s *Store
	if got := s.For("https://h/api", apitypes.ProviderProtocolOpenAIResponses).Context("m"); got != 0 {
		t.Errorf("nil store Context = %d, want 0", got)
	}
	if got := s.For("https://h/api", apitypes.ProviderProtocolOpenAIResponses).Output("m"); got != 0 {
		t.Errorf("nil store Output = %d, want 0", got)
	}
	if ids := s.For("https://h/api", apitypes.ProviderProtocolOpenAIResponses).ChatModels(); len(ids) != 0 {
		t.Errorf("nil store ChatModels = %v, want empty", ids)
	}
	if got := s.Claimants("https://h/api"); got != nil {
		t.Errorf("nil store Claimants = %v, want nil", got)
	}
	s.Remove("a") // must not panic
	if err := s.Refresh(t.Context()); err != nil {
		t.Errorf("nil store Refresh = %v, want nil", err)
	}
	if err := s.FetchMissing(t.Context(), "https://h/api"); err != nil {
		t.Errorf("nil store FetchMissing = %v, want nil", err)
	}
}

func TestStoreRemoveDeletesFiles(t *testing.T) {
	dir := t.TempDir()
	modelcatalogtest.SeedURLMap(t, dir, map[string][]string{"https://h/api": {"a", "b"}})
	writeDoc(t, dir, "a.json", `{"id":"a","models":{"a-only":{"type":"chat","limit":{"context":2000}}}}`)
	writeDoc(t, dir, "b.json", `{"id":"b","models":{"shared":{"type":"chat","limit":{"context":1000}}}}`)
	store := NewStore(dir, offlineClient(t), zerolog.Nop())
	store.For("https://h/api", apitypes.ProviderProtocolOpenAIResponses)

	store.Remove("a")
	if _, err := os.Stat(filepath.Join(dir, "a.json")); !os.IsNotExist(err) {
		t.Errorf("a.json after Remove: %v, want not-exist", err)
	}
	docs := store.For("https://h/api", apitypes.ProviderProtocolOpenAIResponses)
	if got := docs.Context("a-only"); got != 0 {
		t.Errorf("Context(a-only) after Remove = %d, want 0", got)
	}
	if got := docs.Context("shared"); got != 1000 {
		t.Errorf("Context(shared) after Remove = %d, want 1000 from b", got)
	}
}

// A claimant that fails upstream does not keep the others from being
// stored: the /v1 id comes first and is missing upstream, the plain id
// an OpenAI row reads still lands, and the failure is reported.
func TestEnsureAttemptsEveryClaimant(t *testing.T) {
	const base = "https://h/api"
	server := modelcatalogtest.NewServer(t, modelcatalogtest.Fixture{
		Docs: map[string]string{"plain": `{"id":"plain","models":{"m":{"type":"chat","limit":{"context":1000}}}}`},
	})
	dir := t.TempDir()
	modelcatalogtest.SeedURLMap(t, dir, map[string][]string{base: {"plain"}, base + "/v1": {"v1"}})
	store := NewStore(dir, server.Client(), zerolog.Nop())

	if err := store.Ensure(t.Context(), base); err == nil {
		t.Fatal("Ensure with one missing document = nil, want the /v1 fetch error")
	}
	if _, err := os.Stat(filepath.Join(dir, "plain.json")); err != nil {
		t.Errorf("plain.json after Ensure: %v, want stored", err)
	}
	if got := store.For(base, apitypes.ProviderProtocolOpenAIResponses).Context("m"); got != 1000 {
		t.Errorf("openai Context(m) = %d, want 1000 from the plain claimant", got)
	}
}

// A spent context ends the pass: with nothing stale the pass is a quiet
// success, with a stale document it answers the context error without
// logging a fetch failure or attempting the next claimant.
func TestEnsureSpentContextEndsThePass(t *testing.T) {
	const base = "https://provider.example/v1"
	server := modelcatalogtest.NewServer(t, modelcatalogtest.Fixture{
		API:  apiFor(base, "a", "b"),
		Docs: map[string]string{"a": docWithContext("a", 1000, 100), "b": docWithContext("b", 1000, 100)},
	})
	dir := t.TempDir()
	seed := NewStore(dir, server.Client(), zerolog.Nop())
	if err := seed.Refresh(t.Context()); err != nil {
		t.Fatalf("seed Refresh: %v", err)
	}
	if err := seed.Ensure(t.Context(), base); err != nil {
		t.Fatalf("seed Ensure: %v", err)
	}
	spent, cancel := context.WithCancel(t.Context())
	cancel()
	var logs bytes.Buffer

	store := NewStore(dir, server.Client(), zerolog.New(&logs))
	if err := store.Ensure(spent, base); err != nil {
		t.Errorf("Ensure with nothing stale = %v, want nil", err)
	}
	if err := os.Remove(filepath.Join(dir, "a.json")); err != nil {
		t.Fatal(err)
	}
	store = NewStore(dir, server.Client(), zerolog.New(&logs))
	if err := store.Ensure(spent, base); !errors.Is(err, context.Canceled) {
		t.Errorf("Ensure with a stale document = %v, want context.Canceled", err)
	}
	if server.DocHits("a") != 1 || server.DocHits("b") != 1 {
		t.Errorf("doc hits = (a %d, b %d), want (1, 1): a spent context fetches nothing", server.DocHits("a"), server.DocHits("b"))
	}
	if logs.Len() != 0 {
		t.Errorf("a spent context must end the pass without a failure log, got:\n%s", logs.String())
	}
}

func TestStoreClaimantsCoverBothForms(t *testing.T) {
	dir := t.TempDir()
	modelcatalogtest.SeedURLMap(t, dir, map[string][]string{"https://h/api": {"plain"}, "https://h/api/v1": {"v1"}})
	store := NewStore(dir, offlineClient(t), zerolog.Nop())

	if got := store.Claimants("https://h/api"); !slices.Equal(got, []string{"v1", "plain"}) {
		t.Errorf("Claimants = %v, want [v1 plain]: map-only callers get both forms", got)
	}
}

func TestStoreClaimantsNeedOnlyTheMap(t *testing.T) {
	dir := t.TempDir()
	modelcatalogtest.SeedURLMap(t, dir, map[string][]string{"https://h/api": {"a"}})
	store := NewStore(dir, offlineClient(t), zerolog.Nop())

	if got := store.Claimants("https://h/api"); !slices.Equal(got, []string{"a"}) {
		t.Errorf("Claimants = %v, want [a]", got)
	}
	if store.For("https://h/api", apitypes.ProviderProtocolOpenAIResponses).Found() {
		t.Error("For without stored documents = found, want not found")
	}
}
