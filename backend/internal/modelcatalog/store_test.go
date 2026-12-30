package modelcatalog

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/radch-ai/ava/backend/apitypes"
)

// writeURLMapFile seeds <dir>/urls.json directly: the store reads the map
// from disk without any network.
func writeURLMapFile(t *testing.T, dir string, urls map[string][]string) {
	t.Helper()
	body, err := json.Marshal(urlMap{FetchedAt: time.Now().UTC(), URLs: urls})
	if err != nil {
		t.Fatalf("marshal urls: %v", err)
	}
	writeDoc(t, dir, "urls.json", string(body))
}

func writeDoc(t *testing.T, dir, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(body), cacheFileMode); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
}

func TestStoreLimitsUseFirstClaimantStatingTheModel(t *testing.T) {
	dir := t.TempDir()
	writeURLMapFile(t, dir, map[string][]string{"https://h/api": {"a", "b"}})
	writeDoc(t, dir, "a.json", `{"id":"a","models":{"a-only":{"type":"chat","limit":{"context":2000}}}}`)
	writeDoc(t, dir, "b.json", `{"id":"b","models":{"shared":{"type":"chat","limit":{"context":1000}}}}`)
	store := NewStore("https://catalog.example", dir, zerolog.Nop())

	docs := store.For("https://h/api", apitypes.ProviderProtocolOpenAIResponses)
	if got, ok := docs.Limits("shared"); !ok || got != (Limits{Context: 1000}) {
		t.Errorf("Limits(shared) = (%+v, %v), want ({Context:1000}, true) from b", got, ok)
	}
	if got, ok := docs.Limits("a-only"); !ok || got != (Limits{Context: 2000}) {
		t.Errorf("Limits(a-only) = (%+v, %v), want ({Context:2000}, true) from a", got, ok)
	}
	if _, ok := docs.Limits("nope"); ok {
		t.Error("Limits(nope) = ok, want false")
	}
}

func TestStoreChatModelsUseLargestClaimant(t *testing.T) {
	dir := t.TempDir()
	writeURLMapFile(t, dir, map[string][]string{"https://h/api": {"a", "b"}})
	writeDoc(t, dir, "a.json", `{"id":"a","models":{"a1":{"type":"chat"}}}`)
	writeDoc(t, dir, "b.json", `{"id":"b","models":{"b2":{"type":"chat"},"b1":{"type":"chat"},"img":{"type":"image"}}}`)
	store := NewStore("https://catalog.example", dir, zerolog.Nop())

	ids, ok := store.For("https://h/api", apitypes.ProviderProtocolOpenAIResponses).ChatModels()
	if !ok || !slices.Equal(ids, []string{"b1", "b2"}) {
		t.Errorf("ChatModels = (%v, %v), want ([b1 b2], true) from b", ids, ok)
	}
}

func TestStoreForAnthropicRetriesWithV1(t *testing.T) {
	dir := t.TempDir()
	writeURLMapFile(t, dir, map[string][]string{"https://h/api/v1": {"a"}})
	writeDoc(t, dir, "a.json", `{"id":"a","models":{"m":{"type":"chat","limit":{"context":1000}}}}`)
	store := NewStore("https://catalog.example", dir, zerolog.Nop())

	if docs := store.For("https://h/api", apitypes.ProviderProtocolAnthropic); !docs.Found() {
		t.Error("anthropic base without /v1 must retry with /v1")
	}
	if docs := store.For("https://h/api", apitypes.ProviderProtocolOpenAIResponses); docs.Found() {
		t.Error("openai must never gain the /v1 retry")
	}
}

func TestNilStoreKnowsNothing(t *testing.T) {
	var s *Store
	if _, ok := s.For("https://h/api", apitypes.ProviderProtocolOpenAIResponses).Limits("m"); ok {
		t.Error("nil store Limits = ok, want false")
	}
	if _, ok := s.For("https://h/api", apitypes.ProviderProtocolOpenAIResponses).ChatModels(); ok {
		t.Error("nil store ChatModels = ok, want false")
	}
	if got := s.Claimants("https://h/api"); got != nil {
		t.Errorf("nil store Claimants = %v, want nil", got)
	}
	s.Remove("a") // must not panic
}

func TestStoreRemoveDeletesFiles(t *testing.T) {
	dir := t.TempDir()
	writeURLMapFile(t, dir, map[string][]string{"https://h/api": {"a", "b"}})
	writeDoc(t, dir, "a.json", `{"id":"a","models":{"a-only":{"type":"chat","limit":{"context":2000}}}}`)
	writeDoc(t, dir, "b.json", `{"id":"b","models":{"shared":{"type":"chat","limit":{"context":1000}}}}`)
	store := NewStore("https://catalog.example", dir, zerolog.Nop())
	store.For("https://h/api", apitypes.ProviderProtocolOpenAIResponses)

	store.Remove("a")
	if _, err := os.Stat(filepath.Join(dir, "a.json")); !os.IsNotExist(err) {
		t.Errorf("a.json after Remove: %v, want not-exist", err)
	}
	docs := store.For("https://h/api", apitypes.ProviderProtocolOpenAIResponses)
	if _, ok := docs.Limits("a-only"); ok {
		t.Error("removed document still answers")
	}
	if got, ok := docs.Limits("shared"); !ok || got.Context != 1000 {
		t.Errorf("Limits(shared) after Remove = (%+v, %v), want 1000 from b", got, ok)
	}
}

func TestStoreClaimantsNeedOnlyTheMap(t *testing.T) {
	dir := t.TempDir()
	writeURLMapFile(t, dir, map[string][]string{"https://h/api": {"a"}})
	store := NewStore("https://catalog.example", dir, zerolog.Nop())

	if got := store.Claimants("https://h/api"); !slices.Equal(got, []string{"a"}) {
		t.Errorf("Claimants = %v, want [a]", got)
	}
	if store.For("https://h/api", apitypes.ProviderProtocolOpenAIResponses).Found() {
		t.Error("For without stored documents = found, want not found")
	}
}
