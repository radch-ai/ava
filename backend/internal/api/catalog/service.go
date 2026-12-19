package catalog

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/sync/singleflight"

	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/backend/internal/mcp"
	"github.com/radch-ai/ava/backend/internal/mcpauth"
)

const (
	DefaultBaseURL = "https://registry.modelcontextprotocol.io"
	DefaultTTL     = 5 * time.Minute
	DefaultLimit   = 20
	MaxLimit       = 100
	// MaxCachedPages caps the in-process page cache; the oldest
	// entry is evicted FIFO once it fills.
	MaxCachedPages = 64
	// discoveryBudget bounds one catalog capability probe: the detail
	// page keeps its fast path, and a slow endpoint answers "unknown".
	discoveryBudget = 5 * time.Second
)

// Service serves the curated featured snapshot locally and fetches
// registry pages on demand — the latter cached briefly, with
// concurrent identical fetches collapsed into one upstream call.
type Service struct {
	baseURL        string
	client         *http.Client
	ttl            time.Duration
	now            func() time.Time
	cache          *ttlCache
	sf             singleflight.Group
	featured       []apitypes.CatalogServer
	featuredByName map[string]apitypes.CatalogServer
	// probe resolves one endpoint's advertised OAuth support; nil means
	// inconclusive. Tests replace it with a stub.
	probe func(ctx context.Context, endpoint string) *bool
}

// New builds the catalog service. It also loads and validates the
// embedded featured snapshot: a malformed artifact is a build-time
// mistake and fails startup here rather than mid-request.
func New(baseURL string, ttl time.Duration, now func() time.Time) (*Service, error) {
	featured, err := loadFeatured()
	if err != nil {
		return nil, err
	}
	featuredByName := make(map[string]apitypes.CatalogServer, len(featured))
	for _, entry := range featured {
		featuredByName[entry.Name] = entry
	}
	svc := &Service{
		baseURL: baseURL,
		client: &http.Client{
			Timeout: 10 * time.Second,
			// Registry pages answer directly: a redirect that leaves the
			// original scheme or host — or loops — is an upstream failure,
			// not something the proxy follows. Same policy as the refresh
			// command's client.
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				first := via[0].URL
				if req.URL.Host != first.Host || req.URL.Scheme != first.Scheme {
					return fmt.Errorf("registry redirect to %s %s", req.URL.Scheme, req.URL.Host)
				}
				if len(via) >= 5 {
					return fmt.Errorf("registry redirect loop")
				}
				return nil
			},
		},
		ttl:            ttl,
		now:            now,
		cache:          newTTLCache(MaxCachedPages),
		featured:       featured,
		featuredByName: featuredByName,
	}
	// A capability probe is one bounded, uncached discovery pass over the
	// selected endpoint; an inconclusive result stays nil (omitted).
	svc.probe = func(ctx context.Context, endpoint string) *bool {
		ctx, cancel := context.WithTimeout(ctx, discoveryBudget)
		defer cancel()
		supported, err := mcpauth.Discover(ctx, endpoint, mcp.DiscoveryClient(endpoint))
		if err != nil {
			return nil
		}
		return supported
	}
	return svc, nil
}

// Fetch answers one registry page. Fresh cache hits return directly;
// concurrent fetches of the same key share one upstream call. A failed
// fetch is never cached.
func (s *Service) Fetch(ctx context.Context, search, cursor string, limit int) (apitypes.GetCatalogServersResponse, error) {
	// Percent-encoding the fields keeps the separator unambiguous: a
	// raw \x1f inside search or cursor cannot forge another tuple's
	// key and cross-serve its page.
	key := url.QueryEscape(search) + "\x1f" + url.QueryEscape(cursor) + "\x1f" + strconv.Itoa(limit)
	if cached, ok := s.cache.get(key, s.now()); ok {
		return cached.(apitypes.GetCatalogServersResponse), nil
	}
	v, err, _ := s.sf.Do(key, func() (any, error) {
		// Detached from the initiating request: one caller's
		// disconnect must not fail flight-mates. fetch() still
		// bounds the call with its own timeout.
		page, err := s.fetch(context.WithoutCancel(ctx), search, cursor, limit)
		if err != nil {
			return apitypes.GetCatalogServersResponse{}, err
		}
		s.cache.set(key, page, s.ttl, s.now())
		return page, nil
	})
	if err != nil {
		return apitypes.GetCatalogServersResponse{}, err
	}
	return v.(apitypes.GetCatalogServersResponse), nil
}

// fetch performs one upstream page fetch, normalizes the wire shape, and titles featured rows like their cards.
func (s *Service) fetch(ctx context.Context, search, cursor string, limit int) (apitypes.GetCatalogServersResponse, error) {
	query := url.Values{}
	query.Set("version", "latest")
	query.Set("limit", strconv.Itoa(limit))
	if search != "" {
		query.Set("search", search)
	}
	if cursor != "" {
		query.Set("cursor", cursor)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.baseURL+"/v0.1/servers?"+query.Encode(), nil)
	if err != nil {
		return apitypes.GetCatalogServersResponse{}, fmt.Errorf("build registry request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	resp, err := s.client.Do(req)
	if err != nil {
		return apitypes.GetCatalogServersResponse{}, fmt.Errorf("call registry: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return apitypes.GetCatalogServersResponse{}, fmt.Errorf("registry status %d", resp.StatusCode)
	}
	var page registryPage
	if err := json.NewDecoder(io.LimitReader(resp.Body, 2<<20)).Decode(&page); err != nil {
		return apitypes.GetCatalogServersResponse{}, fmt.Errorf("decode registry page: %w", err)
	}
	out := normalize(page)
	// A featured row that published no title is titled like its card.
	for i := range out.Servers {
		out.Servers[i].Title = s.displayTitle(out.Servers[i].Name, out.Servers[i].Title)
	}
	return out, nil
}

// registryPage and its children mirror the registry's raw JSON: the
// single adjustment point if the upstream contract drifts.
type registryPage struct {
	Servers  []registryEntry `json:"servers"`
	Metadata struct {
		NextCursor string `json:"nextCursor"`
	} `json:"metadata"`
}

type registryEntry struct {
	Server registryServer `json:"server"`
	Meta   registryMeta   `json:"_meta"`
}

// registryMeta carries the registry's own lifecycle verdict; the
// refresh requires "active" before an entry may join the snapshot.
type registryMeta struct {
	Official registryOfficial `json:"io.modelcontextprotocol.registry/official"`
}

type registryOfficial struct {
	Status string `json:"status"`
}

type registryServer struct {
	Name        string `json:"name"`
	Title       string `json:"title"`
	Description string `json:"description"`
	Version     string `json:"version"`
	WebsiteURL  string `json:"websiteUrl"`
	Repository  *struct {
		URL string `json:"url"`
	} `json:"repository"`
	Remotes []registryRemote `json:"remotes"`
	Icons   []struct {
		Src string `json:"src"`
	} `json:"icons"`
	Packages []registryPackage `json:"packages"`
}

type registryRemote struct {
	Type    string             `json:"type"`
	URL     string             `json:"url"`
	Headers []registryArgument `json:"headers"`
}

type registryPackage struct {
	RegistryType string `json:"registryType"`
	Identifier   string `json:"identifier"`
	RuntimeHint  string `json:"runtimeHint"`
	Transport    struct {
		Type string `json:"type"`
	} `json:"transport"`
	RuntimeArguments     []registryArgument `json:"runtimeArguments"`
	PackageArguments     []registryArgument `json:"packageArguments"`
	EnvironmentVariables []registryEnvVar   `json:"environmentVariables"`
}

type registryArgument struct {
	Type  string `json:"type"` // "named" | "positional"
	Name  string `json:"name"`
	Value string `json:"value"`
}

type registryEnvVar struct {
	Name     string `json:"name"`
	IsSecret bool   `json:"isSecret"`
}

// transportNames maps the registry's transport enums onto the wire's
// short names.
var transportNames = map[string]string{
	"streamable-http": "http",
	"stdio":           "stdio",
	"sse":             "sse",
}

// firstHTTPRemote picks the remote a client would actually install: the
// first streamable-http entry with a safe URL. Detail discovery and the
// install template read the same endpoint through this one rule.
func firstHTTPRemote(server registryServer) (registryRemote, bool) {
	for _, remote := range server.Remotes {
		if transportNames[remote.Type] != "http" {
			continue
		}
		if safeURL(remote.URL) == "" {
			continue
		}
		return remote, true
	}
	return registryRemote{}, false
}

func normalize(page registryPage) apitypes.GetCatalogServersResponse {
	out := apitypes.GetCatalogServersResponse{
		Servers:    make([]apitypes.CatalogServer, 0, len(page.Servers)),
		NextCursor: page.Metadata.NextCursor,
	}
	for _, entry := range page.Servers {
		out.Servers = append(out.Servers, cardView(normalizeEntry(entry)))
	}
	return out
}

// normalizedEntry is the complete display fact set extracted from one
// published server: the base every wire view trims or bounds from.
type normalizedEntry struct {
	Name          string
	Title         string
	Description   string
	Transports    []string
	RepositoryURL string
	WebsiteURL    string
	IconURL       string
}

// normalizeEntry maps one published server onto that shared base.
func normalizeEntry(entry registryEntry) normalizedEntry {
	server := entry.Server
	view := normalizedEntry{
		Name:        server.Name,
		Title:       server.Title,
		Description: server.Description,
		WebsiteURL:  safeURL(server.WebsiteURL),
		IconURL:     iconURL(server),
		Transports:  transportsOf(server),
	}
	if server.Repository != nil {
		view.RepositoryURL = safeURL(server.Repository.URL)
	}
	return view
}

// cardView is the listing and featured shape: exactly what a catalog
// card renders, nothing more.
func cardView(entry normalizedEntry) apitypes.CatalogServer {
	return apitypes.CatalogServer{
		Name:        entry.Name,
		Title:       boundText(entry.Title, maxTemplateString),
		Description: boundText(entry.Description, maxDetailDescription),
		IconURL:     entry.IconURL,
	}
}

// displayTitle returns the title one entry is named by: the publisher's
// when it published a non-blank one, else the curated title a featured
// snapshot card carries, else "". The published title is bounded like a
// card's, so blankness is decided on the same string every surface
// renders; one rule for every read that names an entry, so the card,
// the detail page and the install name agree.
func (s *Service) displayTitle(name, published string) string {
	published = boundText(published, maxTemplateString)
	if strings.TrimSpace(published) != "" {
		return published
	}
	if curated, ok := s.featuredByName[name]; ok && strings.TrimSpace(curated.Title) != "" {
		return curated.Title
	}
	return ""
}

// detailOf extends the card's bounded base with the remaining display
// facts and the explicit published server version.
func detailOf(entry registryEntry) apitypes.CatalogServerDetail {
	view := normalizeEntry(entry)
	card := cardView(view)
	return apitypes.CatalogServerDetail{
		Name:          card.Name,
		Title:         card.Title,
		Description:   card.Description,
		Transports:    view.Transports,
		RepositoryURL: view.RepositoryURL,
		WebsiteURL:    view.WebsiteURL,
		IconURL:       view.IconURL,
		Version:       boundText(entry.Server.Version, maxDetailVersion),
	}
}

// boundText cuts text at max, never splitting a UTF-8 rune, and drops
// C0/C1 control characters (newlines and tabs excepted): registry
// strings are publisher-controlled and reach logs, JSON and the page.
func boundText(text string, max int) string {
	if len(text) > max {
		text = text[:max]
		for len(text) > 0 && !utf8.ValidString(text) {
			text = text[:len(text)-1]
		}
	}
	return strings.Map(func(r rune) rune {
		if isControl(r) {
			return -1
		}
		return r
	}, text)
}

// isControl reports control characters that carry no display meaning.
func isControl(r rune) bool {
	if r == '\n' || r == '\t' {
		return false
	}
	return r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f)
}

// safeURL keeps absolute http(s) URLs with a host only: registry entries
// are third-party published, and anything else — javascript:, data:,
// schemeless, or a bare scheme such as `https:/path` — must never reach
// a clickable href.
func safeURL(raw string) string {
	if len(raw) > maxDetailURL {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return ""
	}
	return raw
}

// iconURL keeps the first registry icon whose src is an absolute
// https URL with a host — the icon schema mandates https, and unlike
// the link fields an icon is fetched, so a weaker scheme must not
// reach the card's img tag.
func iconURL(server registryServer) string {
	if len(server.Icons) == 0 {
		return ""
	}
	src := server.Icons[0].Src
	if len(src) > maxDetailURL {
		return ""
	}
	u, err := url.Parse(src)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return ""
	}
	return src
}

// transportsOf collects the entry's transports — remotes and packages
// both count — deduped in fixed order. Never nil: an entry without
// either still renders as a row.
func transportsOf(server registryServer) []string {
	present := make(map[string]bool)
	for _, remote := range server.Remotes {
		if t, ok := transportNames[remote.Type]; ok {
			present[t] = true
		}
	}
	for _, pkg := range server.Packages {
		if t, ok := transportNames[pkg.Transport.Type]; ok {
			present[t] = true
		}
	}
	out := make([]string, 0, 3)
	for _, t := range []string{"http", "stdio", "sse"} {
		if present[t] {
			out = append(out, t)
		}
	}
	return out
}
