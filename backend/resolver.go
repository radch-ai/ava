package backend

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/backend/internal/api/providers"
	mem "github.com/radch-ai/ava/backend/internal/memory"
	"github.com/radch-ai/ava/backend/internal/vault"
)

// ResolvedModel is a model selection resolved to a callable endpoint:
// the provider's base URL, its unsealed API key, the model id, the
// protocol the bridge follows, and the model's resolved limits. The
// context window is the capacity budget every window-aware decision
// measures against; MaxOutputTokens is the Anthropic request cap (0
// lets construction apply the fallback) and stays 0 for OpenAI, whose
// Responses call leaves max_output_tokens unset. ProviderID names the
// row the pair resolved through. In-process only — the key never
// crosses a wire.
type ResolvedModel struct {
	ProviderID          string
	BaseURL             string
	APIKey              string
	Model               string
	ProviderProtocol    apitypes.ProviderProtocol
	ContextWindowTokens int
	MaxOutputTokens     int
}

// ResolveModel maps a model selection to its endpoint — the call the
// gateway makes each run. A nil entry follows the global default
// (the default_model row); none set fails closed. The pair is
// trusted as given: stored model lists are custom ids only — fetched
// system models are never stored — so membership is not checked.
//
// The context window is resolved, never assumed: a declared entry,
// then the provider's stored models.dev document, then the endpoint's
// own live listing — the only tier that costs a fetch, taken last so
// local answers win. Nothing known answers zero rather than guessing,
// because prompt runs consume no window; the compact lane names the
// failure. The Anthropic output cap comes from the document or the same
// listing fetch; OpenAI keeps it zero.
func (s *RunService) ResolveModel(ctx context.Context, entry *apitypes.ModelEntry) (ResolvedModel, error) {
	if entry == nil {
		def, err := s.queries.GetDefaultModel(ctx)
		if err != nil {
			// No row set is a configuration state, not a failure to
			// read one — it reaches users verbatim, and the memory
			// save path answers it as an actionable refusal.
			if errors.Is(err, sql.ErrNoRows) {
				return ResolvedModel{}, mem.StateError("no default model set — pick a model in the composer")
			}
			return ResolvedModel{}, fmt.Errorf("read default model: %w", err)
		}
		entry = &apitypes.ModelEntry{ProviderID: def.ProviderID, ID: def.Model}
	}
	row, err := s.queries.GetProvider(ctx, entry.ProviderID)
	if err != nil {
		return ResolvedModel{}, fmt.Errorf("read provider %s: %w", entry.ProviderID, err)
	}
	key, _, err := s.vaultStore.Get(ctx, vault.NameRuntime, providers.ProviderEntryName(entry.ProviderID))
	if err != nil && !errors.Is(err, vault.ErrNotFound) {
		return ResolvedModel{}, fmt.Errorf("read key for provider %s: %w", entry.ProviderID, err)
	}
	// No vault entry means the connection is keyless: the bridges pass
	// the empty key and their SDK defaults apply. Other vault errors
	// stay failures.
	declared, err := providers.DecodeModels(row.Models)
	if err != nil {
		return ResolvedModel{}, fmt.Errorf("decode models for provider %s: %w", entry.ProviderID, err)
	}
	protocol := apitypes.ProviderProtocol(row.Protocol)
	docs := s.catalog.For(row.BaseUrl, protocol)
	window, _ := providers.ResolveWindow(declared, docs, entry.ID)
	var output int
	if protocol == apitypes.ProviderProtocolAnthropic {
		output = providers.ResolveOutputWindow(nil, docs, entry.ID)
	}
	if window <= 0 || (protocol == apitypes.ProviderProtocolAnthropic && output <= 0) {
		// Last tier: the endpoint's own listing, fetched live and
		// cached briefly. One fetch supplies both limits. A failed or
		// windowless fetch is a miss — the compact lane names the
		// model, prompt runs continue on zero. A provider with no
		// stored document schedules the background refresh.
		if !docs.Found() {
			s.refreshCatalog()
		}
		windows, outputs := providers.ListingLimits(ctx, row.BaseUrl, string(key), protocol)
		if window <= 0 {
			// Last context tier: the listing must name this exact id.
			window = windows[entry.ID]
		}
		if protocol == apitypes.ProviderProtocolAnthropic && output <= 0 {
			// The listing tier only: the document was already read
			// above, so the fetch supplies the missing cap alone.
			output = providers.ResolveOutputWindow(outputs, nil, entry.ID)
		}
	}
	return ResolvedModel{
		ProviderID:          entry.ProviderID,
		BaseURL:             row.BaseUrl,
		APIKey:              string(key),
		Model:               entry.ID,
		ProviderProtocol:    protocol,
		ContextWindowTokens: window,
		MaxOutputTokens:     output,
	}, nil
}
