package catalog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/backend/internal/api"
)

// maxRefreshBody bounds one exact-name lookup response: generous for a
// single server definition, small enough to keep a hostile or broken
// upstream from streaming the refresh to death.
const maxRefreshBody = 2 << 20 // 2 MiB

// ManifestEntry is one curated Featured reference: the registry identity
// plus the sign-in capability ava records for it. The authored values are
// copied into the snapshot; refresh never probes them.
//
// Title names the card when the registry publishes none. A published
// title always wins, so a Title on an entry the registry titles has no
// effect.
type ManifestEntry struct {
	Name           string
	OAuthSupported bool
	Title          string
}

// ParseManifest decodes the curated reference list: an ordered JSON
// array of {name, oauthSupported[, title]} objects. It rejects anything the
// runtime could not resolve exactly — empty or padded identities,
// duplicates, a missing capability, an unusable title — before any
// network traffic.
func ParseManifest(data []byte) ([]ManifestEntry, error) {
	var raw []struct {
		Name           string `json:"name"`
		OAuthSupported *bool  `json:"oauthSupported"`
		Title          string `json:"title"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("manifest must be a JSON array of {name, oauthSupported[, title]} objects: %w", err)
	}
	seen := make(map[string]struct{}, len(raw))
	entries := make([]ManifestEntry, 0, len(raw))
	for _, entry := range raw {
		if entry.Name == "" {
			return nil, fmt.Errorf("manifest contains an empty name")
		}
		if strings.TrimSpace(entry.Name) != entry.Name || strings.ContainsFunc(entry.Name, unicode.IsSpace) {
			return nil, fmt.Errorf("manifest name %q has stray whitespace", entry.Name)
		}
		if entry.OAuthSupported == nil {
			return nil, fmt.Errorf("manifest entry %q must set oauthSupported explicitly", entry.Name)
		}
		title := ""
		if entry.Title != "" {
			normalized, problem := api.CheckServerName(entry.Title)
			if problem != "" {
				return nil, fmt.Errorf("manifest entry %q has an unusable title: %s", entry.Name, problem)
			}
			if len(normalized) > maxTemplateString {
				return nil, fmt.Errorf("manifest entry %q has an unusable title: Title is limited to %d bytes", entry.Name, maxTemplateString)
			}
			title = normalized
		}
		if _, dup := seen[entry.Name]; dup {
			return nil, fmt.Errorf("manifest contains duplicate name %q", entry.Name)
		}
		seen[entry.Name] = struct{}{}
		entries = append(entries, ManifestEntry{
			Name:           entry.Name,
			OAuthSupported: *entry.OAuthSupported,
			Title:          title,
		})
	}
	return entries, nil
}

// ParseSnapshot decodes and validates the committed display snapshot.
// The generator only ever writes valid artifacts, so a file that fails
// here was hand-edited or corrupted: fail startup instead of serving it.
func ParseSnapshot(data []byte) ([]apitypes.CatalogServer, error) {
	var entries []apitypes.CatalogServer
	if err := json.Unmarshal(data, &entries); err != nil {
		return nil, fmt.Errorf("snapshot must be a JSON array of servers: %w", err)
	}
	seen := make(map[string]struct{}, len(entries))
	for _, entry := range entries {
		if entry.Name == "" {
			return nil, fmt.Errorf("snapshot entry has an empty name")
		}
		if _, dup := seen[entry.Name]; dup {
			return nil, fmt.Errorf("snapshot contains duplicate name %q", entry.Name)
		}
		seen[entry.Name] = struct{}{}
		if entry.OAuthSupported == nil {
			return nil, fmt.Errorf("snapshot entry %q missing oauthSupported", entry.Name)
		}
		if bad := unsafeStoredURL(entry.IconURL); bad != "" {
			return nil, fmt.Errorf("snapshot entry %q has unsafe iconUrl %q", entry.Name, bad)
		}
		if len(entry.Title) > maxTemplateString || len(entry.Description) > maxDetailDescription {
			return nil, fmt.Errorf("snapshot entry %q carries oversized text", entry.Name)
		}
	}
	return entries, nil
}

// unsafeStoredURL reports a stored icon URL that must never reach the
// wire: icons require absolute https, mirroring iconURL upstream of the
// generator. Card rows carry no other URL.
func unsafeStoredURL(raw string) string {
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.Scheme != "https" {
		return raw
	}
	return ""
}

// RefreshOptions names the pieces of one maintenance run. BaseURL is
// the registry root (DefaultBaseURL in production, an httptest server
// in tests); the paths are the curated manifest and the generated
// snapshot.
type RefreshOptions struct {
	BaseURL      string
	ManifestPath string
	OutputPath   string
}

// Refresh resolves every manifest reference through the registry's
// exact-name endpoint and atomically replaces the snapshot. It is a
// repository-maintenance operation — the shipped binary never runs it.
// Any failure (bad manifest, missing/inactive/mismatched entry, network
// error) returns before a single byte of the output changes.
func Refresh(ctx context.Context, opts RefreshOptions) error {
	manifestData, err := os.ReadFile(opts.ManifestPath)
	if err != nil {
		return fmt.Errorf("read manifest: %w", err)
	}
	refs, err := ParseManifest(manifestData)
	if err != nil {
		return fmt.Errorf("parse manifest %s: %w", opts.ManifestPath, err)
	}

	client := &http.Client{
		Timeout: 10 * time.Second,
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
	}

	entries := make([]apitypes.CatalogServer, 0, len(refs))
	for _, ref := range refs {
		entry, err := resolveLatest(ctx, client, opts.BaseURL, ref.Name)
		if err != nil {
			return fmt.Errorf("refresh %q: %w", ref.Name, err)
		}
		card := cardView(normalizeEntry(entry))
		// The published title wins; the curated one only fills a blank.
		if strings.TrimSpace(card.Title) == "" {
			card.Title = ref.Title
		}
		supported := ref.OAuthSupported
		card.OAuthSupported = &supported
		entries = append(entries, card)
	}

	// Validate the complete result, then serialize deterministically:
	// manifest order, two-space indent, trailing newline, no timestamps.
	data := mustMarshalSnapshot(entries)
	if _, err := ParseSnapshot(data); err != nil {
		return fmt.Errorf("generated snapshot invalid: %w", err)
	}
	return writeAtomic(opts.OutputPath, data)
}

// mustMarshalSnapshot renders entries deterministically. The entries
// came through the registry normalizer, so marshal cannot fail; a
// failure here is a programming error and fails loudly.
func mustMarshalSnapshot(entries []apitypes.CatalogServer) []byte {
	data, err := json.MarshalIndent(entries, "", "  ")
	if err != nil {
		panic(fmt.Sprintf("marshal snapshot: %v", err))
	}
	return append(data, '\n')
}

// ErrNotExist marks the registry's authoritative "no such server"
// answer, so callers can separate a miss from transport failures.
// Exported so the MCP create flow can map a vanished catalog entry to a
// client error instead of a gateway failure.
var ErrNotExist = errors.New("registry server not found")

// resolveLatest performs the exact-name lookup. The full name —
// slashes included — is encoded as one path segment; the registry 404s
// raw slashes. The response must name the requested server and carry an
// active official lifecycle status.
func resolveLatest(ctx context.Context, client *http.Client, baseURL, name string) (registryEntry, error) {
	lookup := baseURL + "/v0.1/servers/" + url.PathEscape(name) + "/versions/latest"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, lookup, nil)
	if err != nil {
		return registryEntry{}, err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return registryEntry{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusNotFound {
		return registryEntry{}, fmt.Errorf("lookup %q: %w", name, ErrNotExist)
	}
	if resp.StatusCode != http.StatusOK {
		return registryEntry{}, fmt.Errorf("registry returned %s", resp.Status)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxRefreshBody+1))
	if err != nil {
		return registryEntry{}, err
	}
	if len(body) > maxRefreshBody {
		return registryEntry{}, fmt.Errorf("response exceeds %d bytes", maxRefreshBody)
	}
	var entry registryEntry
	if err := json.Unmarshal(body, &entry); err != nil {
		return registryEntry{}, fmt.Errorf("decode response: %w", err)
	}
	if entry.Server.Name != name {
		return registryEntry{}, fmt.Errorf("registry answered with %q", entry.Server.Name)
	}
	if status := entry.Meta.Official.Status; status != "active" {
		return registryEntry{}, fmt.Errorf("lifecycle status %q", status)
	}
	return entry, nil
}

// writeAtomic stages data in a sibling temp file and renames it over
// path, so a failed run cannot leave a half-written snapshot.
func writeAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".*")
	if err != nil {
		return fmt.Errorf("stage snapshot: %w", err)
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return fmt.Errorf("stage snapshot: %w", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("stage snapshot: %w", err)
	}
	if err := os.Chmod(tmpName, 0o644); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("stage snapshot: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("replace snapshot: %w", err)
	}
	return nil
}
