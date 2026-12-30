package modelcatalog

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"
)

// urlMap is the persisted URL → provider-ids index: every endpoint
// base_url the v2 catalog states, mapped to the provider ids claiming
// it. FetchedAt is the fetch attempt the map was built from, so a stale
// map refreshes at most once a day.
type urlMap struct {
	FetchedAt time.Time           `json:"fetchedAt"`
	URLs      map[string][]string `json:"urls"`
}

// claimants answers the provider ids claiming one configured base URL:
// a key matches when the normalized base equals it or extends it by
// path segments; the longest key wins, the lower key on a length tie.
// The ids come back sorted ascending. nil means nothing matches.
func (m *urlMap) claimants(baseURL string) []string {
	if m == nil {
		return nil
	}
	base, ok := normalizeAPIBase(baseURL)
	if !ok {
		return nil
	}
	bestKey := ""
	var best []string
	bestLen := -1
	for key, ids := range m.URLs {
		k, ok := normalizeAPIBase(key)
		if !ok || (base != k && !strings.HasPrefix(base, k+"/")) {
			continue
		}
		if len(k) > bestLen || (len(k) == bestLen && key < bestKey) {
			bestLen, bestKey, best = len(k), key, ids
		}
	}
	if best == nil {
		return nil
	}
	out := append([]string(nil), best...)
	sort.Strings(out)
	return out
}

// buildURLMap downloads the v2 whole catalog and reduces it in memory to
// endpoint URL → provider ids claiming it: every models[*].api.*.base_url
// normalized, the body discarded. A URL that does not normalize is
// skipped; ids are sorted ascending.
func buildURLMap(ctx context.Context, baseURL string) (*urlMap, error) {
	body, err := get(ctx, baseURL+"/experimental/v2.0/api.json", mapFetchTimeout)
	if err != nil {
		return nil, err
	}
	var providers map[string]document
	if err := json.Unmarshal(body, &providers); err != nil {
		return nil, fmt.Errorf("parse catalog api: %w", err)
	}
	urls := map[string][]string{}
	for id, doc := range providers {
		for _, m := range doc.Models {
			for _, endpoint := range m.API {
				key, ok := normalizeAPIBase(endpoint.BaseURL)
				if !ok {
					continue
				}
				if !slices.Contains(urls[key], id) {
					urls[key] = append(urls[key], id)
				}
			}
		}
	}
	for key, ids := range urls {
		sort.Strings(ids)
		urls[key] = ids
	}
	return &urlMap{FetchedAt: time.Now().UTC(), URLs: urls}, nil
}
