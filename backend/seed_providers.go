//go:build dev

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
	"strings"

	"github.com/rs/zerolog"

	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/utils"
)

// keylessAPIKey is the AVA_DEV_*_API_KEY value for a provider with no key.
const keylessAPIKey = "xxx"

// seedProviders seeds the AVA_DEV_* providers through api in process. All
// four variables are required, and base URLs are never defaulted. A row with
// the seed's name is patched, otherwise one is created; both go through the
// provider API's own probe and key storage. A keyless seed saves no key: a
// patch leaves apiKey out, a create sends it empty. The live model listing
// must be non-empty, and any non-2xx answer is an error naming the provider.
func seedProviders(ctx context.Context, api http.Handler, logger zerolog.Logger) error {
	var listed apitypes.GetProvidersResponse
	if err := seedCall(ctx, api, http.MethodGet, "/providers", nil, &listed); err != nil {
		return fmt.Errorf("list providers: %w", err)
	}
	for _, p := range []struct {
		name, urlVar, keyVar string
		protocol             apitypes.ProviderProtocol
	}{
		{"Dev (OpenAI)", "AVA_DEV_OPENAI_BASE_URL", "AVA_DEV_OPENAI_API_KEY", apitypes.ProviderProtocolOpenAI},
		{"Dev (Anthropic)", "AVA_DEV_ANTHROPIC_BASE_URL", "AVA_DEV_ANTHROPIC_API_KEY", apitypes.ProviderProtocolAnthropic},
	} {
		baseURL := utils.GetEnvRequired(p.urlVar, logger)
		key := utils.GetEnvRequired(p.keyVar, logger)
		keyless := key == keylessAPIKey
		protocol := string(p.protocol)

		var id string
		for _, row := range listed.Providers {
			if row.Name == p.name {
				id = row.ID
				break
			}
		}
		if id != "" {
			// A keyless seed leaves apiKey out, so a stored key is kept.
			patch := apitypes.UpdateProviderRequest{BaseURL: &baseURL, Protocol: &protocol}
			if !keyless {
				patch.APIKey = &key
			}
			if err := seedCall(ctx, api, http.MethodPatch, "/providers/"+id, patch, nil); err != nil {
				return fmt.Errorf("seed provider %q: %w", p.name, err)
			}
		} else {
			// Create carries the key as-is: "" is keyless.
			if keyless {
				key = ""
			}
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
