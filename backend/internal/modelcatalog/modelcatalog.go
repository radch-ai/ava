// Package modelcatalog answers a model's context window and output cap
// from the vendored models.dev snapshot, refreshed from the network when
// one is configured. It is the middle tier of limit resolution: a model
// the operator did not declare may still be known here; the endpoint's
// own listing is the last tier.
package modelcatalog

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog"

	"github.com/radch-ai/ava/backend/apitypes"
)

const (
	// fetchTimeout bounds one catalog GET: the snapshot is several MB.
	fetchTimeout = 10 * time.Second
	// catalogMaxBytes caps one catalog body (download or cache file):
	// the snapshot is a few MB, so anything larger is an attack or
	// corruption, not a catalog.
	catalogMaxBytes = 32 << 20
	// refreshInterval spaces background refreshes: a miss is rare, and
	// providers publish models at model-release pace.
	refreshInterval = 24 * time.Hour
	// cacheFileMode keeps the snapshot private to this process.
	cacheFileMode = 0o600
)

//go:embed catalog.json
var embeddedCatalog []byte

// Limits are the two token limits a model entry can state: the input
// context window and the output cap. Zero means the entry did not
// report that limit — the values are independent, and a missing one
// never borrows the other.
type Limits struct {
	Context int `json:"context,omitempty"`
	Output  int `json:"output,omitempty"`
}

// Provider is one models.dev provider as the catalog keeps it: the API
// base URL its models are served under and the model ids it lists.
type Provider struct {
	API    string   `json:"api"`
	Models []string `json:"models"`
}

// snapshot is the shape the embedded catalog, a fetched one and the
// cache file share: model id → limits, plus provider → api and ids.
type snapshot struct {
	Limits    map[string]Limits   `json:"limits"`
	Providers map[string]Provider `json:"providers"`
}

// Catalog is a model id → limits map plus a suffix index for bare ids
// and a provider index for base URLs. A nil catalog is usable: it knows
// nothing.
type Catalog struct {
	mu          sync.Mutex
	exact       map[string]Limits
	suffix      map[string]Limits
	providers   map[string]Provider
	url         string
	cachePath   string
	logger      zerolog.Logger
	lastRefresh time.Time
}

// Load builds the catalog from the embedded snapshot. A non-empty url
// fetches a fresh one; success replaces the snapshot and persists it to
// cachePath (empty skips persistence), failure logs and prefers a
// readable cache over the embedded copy. An empty url never fetches.
func Load(url, cachePath string, logger zerolog.Logger) (*Catalog, error) {
	snap, err := decodeSnapshot(embeddedCatalog)
	if err != nil {
		return nil, fmt.Errorf("parse embedded model catalog: %w", err)
	}
	c := &Catalog{url: url, cachePath: cachePath, logger: logger}
	c.set(snap)
	if url == "" {
		return c, nil
	}

	fetched, err := fetch(url)
	if err != nil {
		logger.Warn().Err(err).Str("url", redactURL(url)).
			Msg("model catalog fetch failed — using the last known snapshot")
		// The attempt counts as this process's refresh: a lookup that
		// misses right after boot must not download a second time. A
		// readable cache with at least one limit outranks the embedded
		// snapshot; an empty one is a miss — the fetch path's own
		// invariant, so drift cannot discard a good snapshot. The next
		// successful fetch replaces both.
		c.stampRefresh()
		if cached, cacheErr := readCache(cachePath); cacheErr == nil && len(cached.Limits) > 0 {
			c.set(cached)
		}
		return c, nil
	}
	c.set(fetched)
	c.stampRefresh()
	if err := writeCache(cachePath, fetched); err != nil {
		logger.Warn().Err(err).Str("path", cachePath).
			Msg("model catalog cache write failed")
	}
	return c, nil
}

// NewFromMap builds a catalog from a literal id → context-window map —
// tests, no I/O. Entries carry a context window only.
func NewFromMap(m map[string]int) *Catalog {
	exact := make(map[string]Limits, len(m))
	for id, window := range m {
		exact[id] = Limits{Context: window}
	}
	c := &Catalog{}
	c.set(snapshot{Limits: exact})
	return c
}

// NewFromProviderIndex builds a catalog carrying only a provider index —
// tests, no I/O. It knows no model limits.
func NewFromProviderIndex(providers map[string]Provider) *Catalog {
	c := &Catalog{}
	c.set(snapshot{Limits: map[string]Limits{}, Providers: providers})
	return c
}

// Lookup resolves a model id's limits: an exact hit first, then the
// id's last segment (vendor-prefixed ids differ per provider). A miss
// schedules one background refresh when a url is configured; this call
// never waits on the network.
func (c *Catalog) Lookup(id string) (Limits, bool) {
	if c == nil || id == "" {
		return Limits{}, false
	}
	c.mu.Lock()
	limits, ok := c.exact[id]
	if !ok {
		limits, ok = c.suffix[suffixOf(id)]
	}
	refresh := false
	if !ok && c.url != "" && time.Since(c.lastRefresh) >= refreshInterval {
		c.lastRefresh = time.Now()
		refresh = true
	}
	c.mu.Unlock()
	if ok {
		return limits, true
	}
	if refresh {
		go c.refresh()
	}
	return Limits{}, false
}

func (c *Catalog) set(snap snapshot) {
	suffix := buildSuffix(snap.Limits)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.exact = snap.Limits
	c.suffix = suffix
	c.providers = snap.Providers
}

// Provider answers the catalog provider whose api base URL is the given
// base URL or a path prefix of it; the longest api wins, the lowest
// provider key among equals. A nil catalog matches nothing.
func (c *Catalog) Provider(baseURL string) (Provider, bool) {
	if c == nil {
		return Provider{}, false
	}
	base, ok := normalizeAPIBase(baseURL)
	if !ok {
		return Provider{}, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	var best Provider
	bestAPI := ""
	bestName := ""
	found := false
	for name, p := range c.providers {
		api, ok := normalizeAPIBase(p.API)
		if !ok || (base != api && !strings.HasPrefix(base, api+"/")) {
			continue
		}
		if !found || len(api) > len(bestAPI) || (len(api) == len(bestAPI) && name < bestName) {
			best, bestAPI, bestName, found = p, api, name, true
		}
	}
	return best, found
}

// normalizeAPIBase reduces a base URL to scheme://host/path for matching:
// userinfo, query and fragment dropped, host lowercased, trailing slash
// removed. Anything that is not an http(s) URL with a host is rejected.
func normalizeAPIBase(raw string) (string, bool) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", false
	}
	u.Scheme = strings.ToLower(u.Scheme)
	u.Host = strings.ToLower(u.Host)
	u.User = nil
	u.RawQuery = ""
	u.Fragment = ""
	u.Path = strings.TrimSuffix(u.Path, "/")
	return u.String(), true
}

// stampRefresh records a fetch attempt as this process's last refresh.
func (c *Catalog) stampRefresh() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.lastRefresh = time.Now()
}

// redactURL strips userinfo from a configured catalog URL before it
// reaches a log line.
func redactURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	return u.Redacted()
}

// refresh re-fetches the snapshot once, off the lookup path.
func (c *Catalog) refresh() {
	ctx, cancel := context.WithTimeout(context.Background(), fetchTimeout)
	defer cancel()
	fetched, err := fetchContext(ctx, c.url)
	if err != nil {
		c.logger.Warn().Err(err).Str("url", redactURL(c.url)).Msg("model catalog refresh failed")
		return
	}
	c.set(fetched)
	if err := writeCache(c.cachePath, fetched); err != nil {
		c.logger.Warn().Err(err).Str("path", c.cachePath).
			Msg("model catalog cache write failed")
	}
}

// suffixOf is the segment after the last slash — the id vendors
// decorate first.
func suffixOf(id string) string {
	if i := strings.LastIndex(id, "/"); i >= 0 {
		return id[i+1:]
	}
	return id
}

// buildSuffix indexes bare ids. Ambiguity is decided per field: a suffix
// whose ids agree on the context window keeps it even when their output
// caps differ, and vice versa; a field two ids disagree on is dropped
// (no match beats a wrong one).
func buildSuffix(exact map[string]Limits) map[string]Limits {
	context := make(map[string]int, len(exact))
	output := make(map[string]int, len(exact))
	for id, limits := range exact {
		key := suffixOf(id)
		context[key] = mergeSuffixField(context[key], limits.Context)
		output[key] = mergeSuffixField(output[key], limits.Output)
	}
	suffix := make(map[string]Limits, len(exact))
	for key, ctx := range context {
		out := output[key]
		limits := Limits{}
		if ctx > 0 {
			limits.Context = ctx
		}
		if out > 0 {
			limits.Output = out
		}
		if limits.Context > 0 || limits.Output > 0 {
			suffix[key] = limits
		}
	}
	return suffix
}

// mergeSuffixField folds one limit across the ids sharing a suffix: 0 is
// "not reported" and never conflicts, equal positive values agree, and
// two different positive values mark the field ambiguous (-1).
func mergeSuffixField(prev, next int) int {
	if prev < 0 || next <= 0 {
		return prev
	}
	if prev == 0 || prev == next {
		return next
	}
	return -1
}

// decodeSnapshot parses the snapshot shape: limits (model id → object
// limit form) plus the optional providers map. A body without a limits
// section — a pre-provider flat catalog — is refused, so an old cache
// file is a miss rather than a silently empty catalog. Values that
// cannot be a limit (non-positive, or past the exported ceiling) are
// dropped so no consumer ever sees them as a hit.
func decodeSnapshot(body []byte) (snapshot, error) {
	var sections map[string]json.RawMessage
	if err := json.Unmarshal(body, &sections); err != nil {
		return snapshot{}, err
	}
	rawLimits, ok := sections["limits"]
	if !ok {
		return snapshot{}, errors.New("snapshot has no limits section")
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(rawLimits, &raw); err != nil {
		return snapshot{}, err
	}
	snap := snapshot{Limits: make(map[string]Limits, len(raw)), Providers: map[string]Provider{}}
	for id, value := range raw {
		limits, ok := decodeLimits(value)
		if !ok {
			continue
		}
		snap.Limits[id] = limits
	}
	if rawProviders, ok := sections["providers"]; ok {
		if err := json.Unmarshal(rawProviders, &snap.Providers); err != nil {
			return snapshot{}, fmt.Errorf("decode providers: %w", err)
		}
	}
	return snap, nil
}

// decodeLimits reads one entry: the object limit shape.
func decodeLimits(raw json.RawMessage) (Limits, bool) {
	var object struct {
		Context *int `json:"context"`
		Output  *int `json:"output"`
	}
	if err := json.Unmarshal(raw, &object); err != nil {
		return Limits{}, false
	}
	limits := Limits{
		Context: validLimit(object.Context),
		Output:  validLimit(object.Output),
	}
	return limits, limits != Limits{}
}

// validLimit maps one stated number to a usable limit; absent, zero, or
// absurd values mean "not reported".
func validLimit(value *int) int {
	if value == nil || *value <= 0 || *value > apitypes.MaxModelContextWindow {
		return 0
	}
	return *value
}

// modelsDevProvider is models.dev's per-provider shape, pruned to the
// limit fields resolution reads.
type modelsDevProvider struct {
	API    string `json:"api"`
	Models map[string]struct {
		Limit struct {
			Context *int `json:"context"`
			Output  *int `json:"output"`
		} `json:"limit"`
	} `json:"models"`
}

// prune flattens models.dev's provider → models → limit tree and keeps
// a provider index for base-URL matching. Each limit is validated
// independently, and a model id two providers disagree about keeps the
// smallest per field — the tightest stated bound governs, matching the
// listing rule. A provider is indexed when it states an api and at
// least one model. A snapshot with no limits at all is schema drift,
// not an empty catalog — refusing it keeps a good snapshot in place.
func prune(body []byte) (snapshot, error) {
	var providers map[string]modelsDevProvider
	if err := json.Unmarshal(body, &providers); err != nil {
		return snapshot{}, fmt.Errorf("parse catalog: %w", err)
	}
	flat := make(map[string]Limits, len(providers)*8)
	index := make(map[string]Provider, len(providers))
	for name, provider := range providers {
		ids := make([]string, 0, len(provider.Models))
		for id, model := range provider.Models {
			ids = append(ids, id)
			context := validLimit(model.Limit.Context)
			output := validLimit(model.Limit.Output)
			if context == 0 && output == 0 {
				continue
			}
			prev := flat[id]
			if context > 0 && (prev.Context == 0 || context < prev.Context) {
				prev.Context = context
			}
			if output > 0 && (prev.Output == 0 || output < prev.Output) {
				prev.Output = output
			}
			flat[id] = prev
		}
		if provider.API != "" && len(ids) > 0 {
			sort.Strings(ids)
			index[name] = Provider{API: provider.API, Models: ids}
		}
	}
	if len(flat) == 0 {
		return snapshot{}, errors.New("catalog snapshot carried no model limits")
	}
	return snapshot{Limits: flat, Providers: index}, nil
}

func fetch(url string) (snapshot, error) {
	ctx, cancel := context.WithTimeout(context.Background(), fetchTimeout)
	defer cancel()
	return fetchContext(ctx, url)
}

func fetchContext(ctx context.Context, url string) (snapshot, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return snapshot{}, err
	}
	resp, err := (&http.Client{Timeout: fetchTimeout}).Do(req)
	if err != nil {
		return snapshot{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return snapshot{}, fmt.Errorf("catalog endpoint returned HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, catalogMaxBytes+1))
	if err != nil {
		return snapshot{}, err
	}
	if len(body) > catalogMaxBytes {
		return snapshot{}, errors.New("catalog body exceeds the size cap")
	}
	return prune(body)
}

// readCache parses the persisted snapshot; no path is a miss. The
// cache directory is operator-owned, so a symlink here is the
// operator's own file; the read is capped like the download.
func readCache(path string) (snapshot, error) {
	if path == "" {
		return snapshot{}, errors.New("no cache path")
	}
	file, err := os.Open(path)
	if err != nil {
		return snapshot{}, err
	}
	defer func() { _ = file.Close() }()
	body, err := io.ReadAll(io.LimitReader(file, catalogMaxBytes+1))
	if err != nil {
		return snapshot{}, err
	}
	if len(body) > catalogMaxBytes {
		return snapshot{}, errors.New("catalog cache exceeds the size cap")
	}
	return decodeSnapshot(body)
}

// writeCache persists the snapshot atomically: a reader never sees a
// half-written file, and an empty path skips persistence.
func writeCache(path string, snap snapshot) error {
	if path == "" {
		return nil
	}
	body, err := json.Marshal(snap)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".tmp*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if _, err := tmp.Write(body); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmp.Name(), cacheFileMode); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
