// Package providers serves the provider catalog: stored connections
// with their custom model ids, plus the fetched system lists. Rows
// are user-created; keys are sealed in the runtime vault and never
// echo back (responses carry hasKey); provider ids are server-minted
// uuids.
package providers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"

	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/backend/internal/db"
	"github.com/radch-ai/ava/backend/internal/modelcatalog"
	"github.com/radch-ai/ava/backend/internal/vault"
)

// isValidBaseURL: an absolute http(s) URL with no userinfo, query,
// fragment, or dot segments — the operator picks the service address,
// never an embedded credential or an operation parameter, and the
// stored value is echoed back by the settings API.
func isValidBaseURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return false
	}
	if u.Opaque != "" || u.User != nil || u.RawQuery != "" || u.ForceQuery ||
		u.Fragment != "" || u.RawFragment != "" {
		return false
	}
	for _, segment := range strings.Split(u.Path, "/") {
		if segment == "." || segment == ".." {
			return false
		}
	}
	return true
}

// buildProvider renders one provider response from its stored row;
// hasKey is runtime-vault entry existence.
func buildProvider(ctx context.Context, queries *db.Queries, vaultStore *vault.Store, id string) (apitypes.Provider, error) {
	row, err := queries.GetProvider(ctx, id)
	if err != nil {
		return apitypes.Provider{}, fmt.Errorf("read provider: %w", err)
	}
	custom, err := DecodeModels(row.Models)
	if err != nil {
		return apitypes.Provider{}, fmt.Errorf("decode models for provider %q: %w", id, err)
	}
	hasKey, err := vaultStore.Has(ctx, vault.NameRuntime, ProviderEntryName(id))
	if err != nil {
		return apitypes.Provider{}, fmt.Errorf("read key state for provider %q: %w", id, err)
	}
	return apitypes.Provider{
		ID:       row.ID,
		Name:     row.Name,
		BaseURL:  row.BaseUrl,
		Protocol: apitypes.ProviderProtocol(row.Protocol),
		HasKey:   hasKey,
		Models:   custom,
	}, nil
}

// parseProviderProtocol maps a request spelling to the stored
// protocol: absent means openai, anything else must name a const.
// false means the request is invalid.
func parseProviderProtocol(raw string) (apitypes.ProviderProtocol, bool) {
	switch apitypes.ProviderProtocol(strings.TrimSpace(raw)) {
	case "":
		return apitypes.ProviderProtocolOpenAI, true
	case apitypes.ProviderProtocolOpenAI:
		return apitypes.ProviderProtocolOpenAI, true
	case apitypes.ProviderProtocolAnthropic:
		return apitypes.ProviderProtocolAnthropic, true
	}
	return "", false
}

// ProviderEntryName is the runtime-vault name of a provider's key
// entry; kindProvider is its kind.
func ProviderEntryName(id string) string { return "provider:" + id }

const kindProvider = "provider"

// providerKey reads the provider's stored key. A missing entry is the
// keyless state ("" with no error); any other vault failure — an
// unreadable row, a tampered envelope — is a real error and must fail
// the caller closed, exactly like the resolver's read.
func providerKey(ctx context.Context, vaultStore *vault.Store, id string) (string, error) {
	plaintext, _, err := vaultStore.Get(ctx, vault.NameRuntime, ProviderEntryName(id))
	if errors.Is(err, vault.ErrNotFound) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read key for provider %q: %w", id, err)
	}
	return string(plaintext), nil
}

// DecodeModels parses the providers.models JSON array column: the
// operator's declared entries. Exported for package backend's
// resolver, which reads the column directly.
func DecodeModels(s string) ([]apitypes.ProviderModel, error) {
	if s == "" {
		return []apitypes.ProviderModel{}, nil
	}
	var models []apitypes.ProviderModel
	if err := json.Unmarshal([]byte(s), &models); err != nil {
		return nil, err
	}
	if models == nil {
		models = []apitypes.ProviderModel{}
	}
	return models, nil
}

// encodeModels writes the declared entries back to the column shape,
// canonically sorted by id (a slice marshal cannot fail).
func encodeModels(models []apitypes.ProviderModel) string {
	sorted := append([]apitypes.ProviderModel(nil), models...)
	slices.SortFunc(sorted, func(a, b apitypes.ProviderModel) int {
		return strings.Compare(a.ID, b.ID)
	})
	b, _ := json.Marshal(sorted)
	return string(b)
}

// Window sources, in resolution order: the operator's declaration
// outranks the catalog. "" means nothing knows.
const (
	WindowSourceDeclared = "declared"
	WindowSourceCatalog  = "catalog"
)

// ResolveWindow answers a model's context window and the tier that
// supplied it: the model entry's declared window, then the catalog.
// A zero window means nothing knows — callers decide whether that is a
// failure or a report. Errors never teach a limit: a number quoted in a
// rejection is not a capacity.
func ResolveWindow(declared []apitypes.ProviderModel, catalog *modelcatalog.Catalog, id string) (int, string) {
	for _, model := range declared {
		if model.ID == id && model.ContextWindow > 0 {
			return model.ContextWindow, WindowSourceDeclared
		}
	}
	if limits, ok := catalog.Lookup(id); ok && limits.Context > 0 {
		return limits.Context, WindowSourceCatalog
	}
	return 0, ""
}

// ResolveOutputWindow answers a model's output cap from the metadata
// sources: the catalog's positive limit.output, then the provider
// listing's max_tokens. A zero answer means nothing reported one; the
// gateway applies its construction fallback. A custom declared entry
// never sets this — output has no operator override.
func ResolveOutputWindow(outputs map[string]int, catalog *modelcatalog.Catalog, id string) int {
	if catalog != nil {
		if limits, ok := catalog.Lookup(id); ok && limits.Output > 0 {
			return limits.Output
		}
	}
	if output := outputs[id]; output > 0 && output <= apitypes.MaxModelContextWindow {
		return output
	}
	return 0
}
