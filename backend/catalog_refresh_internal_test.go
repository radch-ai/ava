package backend

// The catalog refresh loop over the real store: a pass at start, then
// one every interval, each refreshing the map and index and the stored
// rows' documents by hash; stop ends it and is safe to repeat.

import (
	"bytes"
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/backend/internal/db"
	"github.com/radch-ai/ava/backend/internal/modelcatalog"
	"github.com/radch-ai/ava/backend/internal/modelcatalog/modelcatalogtest"
	"github.com/radch-ai/ava/backend/internal/testdb"
)

func TestCatalogRefreshLoopPassesUntilStopped(t *testing.T) {
	const base = "https://provider.example/v1"
	server := modelcatalogtest.NewServer(t, modelcatalogtest.Fixture{
		API:  `{"a":{"id":"a","models":{"m":{"type":"chat","api":{"chat-completions":{"base_url":"` + base + `"}}}}}}`,
		Docs: map[string]string{"a": `{"id":"a","models":{"m":{"type":"chat","limit":{"context":1000}}}}`},
	})
	store := modelcatalog.NewStore(t.TempDir(), server.Client(), zerolog.Nop())
	sqlDB := testdb.Open(t, true)
	if err := db.New(sqlDB).CreateProvider(t.Context(), db.CreateProviderParams{
		ID: "prov", Name: "prov", BaseUrl: base, Protocol: "openai-responses", Models: "[]",
	}); err != nil {
		t.Fatalf("seed provider: %v", err)
	}
	svc := &RunService{queries: db.New(sqlDB), logger: zerolog.Nop(), catalog: store}

	stop := svc.startCatalogRefresh(20 * time.Millisecond)
	t.Cleanup(stop)
	waitForHits(t, server, 3)
	stop()
	// stop returned after the loop exited: no pass starts or writes after it.
	time.Sleep(100 * time.Millisecond)
	api, index := server.APIHits(), server.IndexHits()
	time.Sleep(100 * time.Millisecond)
	if server.APIHits() != api || server.IndexHits() != index {
		t.Errorf("hits after stop = (api %d, index %d), want unchanged (%d, %d)",
			server.APIHits(), server.IndexHits(), api, index)
	}
	// A pass cancelled between the map and the index leaves one api hit
	// without its index hit; otherwise each pass hits both once.
	if index != api && index != api-1 {
		t.Errorf("hits after stop = (api %d, index %d), want one index per pass or one fewer for a cancelled pass", api, index)
	}
	if server.DocHits("a") != 1 {
		t.Errorf("DocHits(a) = %d, want 1: an unchanged document downloads once", server.DocHits("a"))
	}
	if got, ok := store.For(base, apitypes.ProviderProtocolOpenAIResponses).Limits("m"); !ok || got.Context != 1000 {
		t.Errorf("Limits(m) = (%+v, %v), want context 1000 from the pass's document", got, ok)
	}
}

// waitForHits polls until at least n passes hit the map endpoint.
func waitForHits(t *testing.T, server *modelcatalogtest.Server, n int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if server.APIHits() >= n {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("catalog passes did not reach %d within 5s (api hits %d)", n, server.APIHits())
}

// A stopped pass is not a failure: a cancellation logs nothing, from
// the map to the last row's document. A pass out of time still logs.
func TestStoppedCatalogRefreshLogsNothing(t *testing.T) {
	const base = "https://provider.example/v1"
	server := modelcatalogtest.NewServer(t, modelcatalogtest.Fixture{
		API:  `{"a":{"id":"a","models":{"m":{"type":"chat","api":{"chat-completions":{"base_url":"` + base + `"}}}}}}`,
		Docs: map[string]string{"a": `{"id":"a","models":{"m":{"type":"chat","limit":{"context":1000}}}}`},
	})
	healthy := server.Client()
	sqlDB := testdb.Open(t, true)
	if err := db.New(sqlDB).CreateProvider(t.Context(), db.CreateProviderParams{
		ID: "prov", Name: "prov", BaseUrl: base, Protocol: "openai-responses", Models: "[]",
	}); err != nil {
		t.Fatalf("seed provider: %v", err)
	}
	var logs bytes.Buffer
	svc := &RunService{queries: db.New(sqlDB), logger: zerolog.New(&logs)}

	// Stopped before the pass with no stored map: the map fetch and the
	// pass answer the cancellation.
	dir := t.TempDir()
	stopped, cancel := context.WithCancel(t.Context())
	cancel()
	svc.catalog = modelcatalog.NewStore(dir, healthy, zerolog.New(&logs))
	svc.refreshCatalog(stopped)

	// Stopped before the pass with a stored map: the index fetch and the
	// row list answer the cancellation.
	modelcatalogtest.SeedURLMap(t, dir, map[string][]string{base: {"a"}})
	svc.refreshCatalog(stopped)

	// Stopped while the row's document request is in flight.
	docCtx, stopDoc := context.WithCancel(t.Context())
	defer stopDoc()
	svc.catalog = modelcatalog.NewStore(dir, &http.Client{Transport: modelcatalogtest.RoundTripFunc(func(r *http.Request) (*http.Response, error) {
		if strings.Contains(r.URL.Path, "/providers/") {
			stopDoc()
			return nil, r.Context().Err()
		}
		return healthy.Transport.RoundTrip(r)
	})}, zerolog.New(&logs))
	svc.refreshCatalog(docCtx)
	if logs.Len() != 0 {
		t.Errorf("a stopped pass must log nothing, got:\n%s", logs.String())
	}

	// Out of time is a failure: the map fetch and the pass both log.
	outOfTime, cancelTime := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancelTime()
	svc.catalog = modelcatalog.NewStore(t.TempDir(), modelcatalogtest.HangingClient(), zerolog.New(&logs))
	svc.refreshCatalog(outOfTime)
	for _, want := range []string{"model catalog map refresh failed", "model catalog refresh failed"} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("a pass out of time must log %q, got:\n%s", want, logs.String())
		}
	}
}
