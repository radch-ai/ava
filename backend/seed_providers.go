package backend

// Dev provider seeding: the AVA_DEV_* providers are seeded on every start
// through the API the settings form uses, so the dev runtime and tests
// share one code path.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"

	"github.com/rs/zerolog"

	"github.com/radch-ai/ava/backend/apitypes"
)

// keylessAPIKey is the AVA_DEV_*_API_KEY value for a provider with no key.
const keylessAPIKey = "xxx"

// SeedDevProviders seeds the AVA_DEV_* providers through api in process. It
// requires all four variables before calling api; a key of xxx means no key.
// A row with the seed's name is patched, otherwise created. Both use the
// provider API's own probe and key storage; a patch always sends apiKey so an
// empty key removes a stored key. The live model listing must be non-empty,
// and any non-2xx answer is an error naming the provider.
func SeedDevProviders(ctx context.Context, api http.Handler, logger zerolog.Logger) error {
	providers := [...]struct {
		name, urlVar, keyVar string
		protocol             apitypes.ProviderProtocol
		baseURL, key         string
	}{
		{
			name:     "Dev (OpenAI)",
			urlVar:   "AVA_DEV_OPENAI_BASE_URL",
			keyVar:   "AVA_DEV_OPENAI_API_KEY",
			protocol: apitypes.ProviderProtocolOpenAIResponses,
		},
		{
			name:     "Dev (Anthropic)",
			urlVar:   "AVA_DEV_ANTHROPIC_BASE_URL",
			keyVar:   "AVA_DEV_ANTHROPIC_API_KEY",
			protocol: apitypes.ProviderProtocolAnthropic,
		},
	}
	var missing []string
	for i := range providers {
		p := &providers[i]
		p.baseURL = os.Getenv(p.urlVar)
		p.key = os.Getenv(p.keyVar)
		if p.baseURL == "" {
			missing = append(missing, p.urlVar)
		}
		if p.key == "" {
			missing = append(missing, p.keyVar)
		}
	}
	if len(missing) != 0 {
		return fmt.Errorf("missing required environment variables: %s", strings.Join(missing, ", "))
	}

	var listed apitypes.GetProvidersResponse
	if err := seedCall(ctx, api, http.MethodGet, "/providers", nil, &listed); err != nil {
		return fmt.Errorf("list providers: %w", err)
	}
	for i := range providers {
		p := &providers[i]
		baseURL, key := p.baseURL, p.key
		if key == keylessAPIKey {
			key = ""
		}
		protocol := string(p.protocol)

		var id string
		for _, row := range listed.Providers {
			if row.Name == p.name {
				id = row.ID
				break
			}
		}
		if id != "" {
			patch := apitypes.UpdateProviderRequest{BaseURL: &baseURL, Protocol: &protocol, APIKey: &key}
			if err := seedCall(ctx, api, http.MethodPatch, "/providers/"+id, patch, nil); err != nil {
				return fmt.Errorf("seed provider %q: %w", p.name, err)
			}
		} else {
			var created apitypes.CreateProviderResponse
			if err := seedCall(ctx, api, http.MethodPost, "/providers",
				apitypes.CreateProviderRequest{Name: p.name, BaseURL: baseURL, Protocol: protocol, APIKey: key},
				&created); err != nil {
				return fmt.Errorf("seed provider %q: %w", p.name, err)
			}
			id = created.ID
		}

		// The probe alone accepts an empty listing.
		var models apitypes.ProviderModelsResponse
		if err := seedCall(ctx, api, http.MethodGet, "/providers/"+id+"/models", nil, &models); err != nil {
			return fmt.Errorf("seed provider %q: %w", p.name, err)
		}
		if len(models.SystemModels) == 0 {
			return fmt.Errorf("seed provider %q: %s lists no models", p.name, baseURL)
		}
		logger.Info().
			Str("provider", p.name).
			Str("base_url", baseURL).
			Int("models", len(models.SystemModels)).
			Msg("dev provider seeded")
	}
	return nil
}

// seedRecorder captures one in-process answer for the seeder.
type seedRecorder struct {
	header http.Header
	code   int
	body   bytes.Buffer
}

func (r *seedRecorder) Header() http.Header { return r.header }

func (r *seedRecorder) Write(p []byte) (int, error) {
	if r.code == 0 {
		r.code = http.StatusOK
	}
	return r.body.Write(p)
}

func (r *seedRecorder) WriteHeader(code int) { r.code = code }

// seedCall sends one JSON request through api in process and decodes a
// 2xx body into out. body and out may each be nil.
func seedCall(ctx context.Context, api http.Handler, method, path string, body, out any) error {
	var buf bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			return err
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, path, &buf)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	rec := &seedRecorder{header: http.Header{}}
	api.ServeHTTP(rec, req)
	if rec.code < 200 || rec.code > 299 {
		return fmt.Errorf("%s %s: %d %s", method, path, rec.code, strings.TrimSpace(rec.body.String()))
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(rec.body.Bytes(), out)
}
