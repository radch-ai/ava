package livetest

// The live Go suite: real runs against the AVA_DEV_* providers, driven
// over the gateway WebSocket the way the binary serves them. The
// package is untagged — `go test ./gateway/internal/livetest` runs it
// whenever the four AVA_DEV_* variables are set and skips cleanly when
// none is.
// The over-window check compiles only under the liveoverflow tag:
// `go test -tags liveoverflow ./gateway/internal/livetest/`.

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/rs/zerolog"

	"github.com/radch-ai/ava/backend"
	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/backend/sqlstore"
)

// live is the suite's one booted backend; TestMain sets it before any
// test runs.
var live *liveStack

// masterKey mirrors the gateway tests' key shape for backend.New.
var masterKey = []byte("0123456789abcdef0123456789abcdef")

// liveProvider is one seeded provider row and the model its runs select.
type liveProvider struct {
	ID       string
	Model    string
	Protocol apitypes.ProviderProtocol
}

// liveStack is the suite's booted backend: the store the tests read
// committed rows from, the control-plane API agents are created
// through, and the run service the gateway's seams bind.
type liveStack struct {
	sqlDB     *sql.DB
	api       http.Handler
	runs      *backend.RunService
	providers map[apitypes.ProviderProtocol]liveProvider
}

// devVars are the four variables the seeded providers require, in the
// order a report names them.
func devVars() [4]string {
	return [4]string{
		"AVA_DEV_OPENAI_BASE_URL", "AVA_DEV_OPENAI_API_KEY",
		"AVA_DEV_ANTHROPIC_BASE_URL", "AVA_DEV_ANTHROPIC_API_KEY",
	}
}

func TestMain(m *testing.M) {
	// Ambient SDK credentials never reach a run — key or auth token:
	// only the seeded vault keys do. A keyless Anthropic seed leaves the
	// SDK's environment autoload on, so ANTHROPIC_AUTH_TOKEN counts too.
	_ = os.Unsetenv("OPENAI_API_KEY")
	_ = os.Unsetenv("ANTHROPIC_API_KEY")
	_ = os.Unsetenv("ANTHROPIC_AUTH_TOKEN")
	vars := devVars()
	var missing []string
	for _, name := range vars {
		if os.Getenv(name) == "" {
			missing = append(missing, name)
		}
	}
	switch {
	case len(missing) == len(vars):
		fmt.Println("livetest: skipping — no AVA_DEV_* provider variables are set (see .env.example)")
		os.Exit(0)
	case len(missing) > 0:
		fmt.Fprintf(os.Stderr, "livetest: AVA_DEV_* partially set; missing %s\n", strings.Join(missing, ", "))
		os.Exit(1)
	}
	logger := zerolog.New(os.Stderr).Level(zerolog.InfoLevel)
	var err error
	if live, err = bootstrap(logger); err != nil {
		fmt.Fprintf(os.Stderr, "livetest: bootstrap: %v\n", err)
		os.Exit(1)
	}
	os.Exit(m.Run())
}

// bootstrap opens an in-memory store, builds the real backend over it,
// seeds the two dev providers once, and records each row's id with the
// model its runs select: AVA_DEV_OPENAI_MODEL / AVA_DEV_ANTHROPIC_MODEL
// when set, else the first model the provider lists.
func bootstrap(logger zerolog.Logger) (stack *liveStack, err error) {
	sqlDB, err := sqlstore.OpenSQLite(":memory:")
	if err != nil {
		return nil, fmt.Errorf("open store: %w", err)
	}
	defer func() {
		if err != nil {
			_ = sqlDB.Close()
		}
	}()
	api, _, runs, err := backend.New(sqlDB, logger, masterKey, backend.DefaultToolLimits(), "", nil, backend.OAuthConfig{}, "")
	if err != nil {
		return nil, fmt.Errorf("build backend: %w", err)
	}
	if err = backend.SeedDevProviders(context.Background(), api, logger); err != nil {
		return nil, fmt.Errorf("seed providers: %w", err)
	}
	var listed apitypes.GetProvidersResponse
	if err = callAPI(api, http.MethodGet, "/providers", nil, &listed); err != nil {
		return nil, fmt.Errorf("list providers: %w", err)
	}
	stack = &liveStack{
		sqlDB:     sqlDB,
		api:       api,
		runs:      runs,
		providers: map[apitypes.ProviderProtocol]liveProvider{},
	}
	for _, seed := range []struct {
		name, modelVar string
		protocol       apitypes.ProviderProtocol
	}{
		{"Dev (OpenAI)", "AVA_DEV_OPENAI_MODEL", apitypes.ProviderProtocolOpenAIResponses},
		{"Dev (Anthropic)", "AVA_DEV_ANTHROPIC_MODEL", apitypes.ProviderProtocolAnthropic},
	} {
		var row *apitypes.Provider
		for i := range listed.Providers {
			if listed.Providers[i].Name == seed.name {
				row = &listed.Providers[i]
			}
		}
		if row == nil {
			return nil, fmt.Errorf("provider %q missing after seeding", seed.name)
		}
		var models apitypes.ProviderModelsResponse
		if err = callAPI(api, http.MethodGet, "/providers/"+row.ID+"/models", nil, &models); err != nil {
			return nil, fmt.Errorf("list models for %q: %w", seed.name, err)
		}
		model := os.Getenv(seed.modelVar)
		switch {
		case model != "" && !slices.Contains(models.SystemModels, model):
			return nil, fmt.Errorf("%s=%q is not among the models %q lists; unset it to take the first listed model",
				seed.modelVar, model, seed.name)
		case model == "" && len(models.SystemModels) == 0:
			return nil, fmt.Errorf("provider %q lists no models", seed.name)
		case model == "":
			model = models.SystemModels[0]
		}
		stack.providers[seed.protocol] = liveProvider{ID: row.ID, Model: model, Protocol: seed.protocol}
	}
	return stack, nil
}

// callAPI sends one JSON request through the backend API in process
// and decodes its 2xx body into out; body and out may each be nil.
func callAPI(api http.Handler, method, path string, body, out any) error {
	var buf bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			return err
		}
	}
	req, err := http.NewRequestWithContext(context.Background(), method, path, &buf)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	api.ServeHTTP(rec, req)
	if rec.Code < 200 || rec.Code > 299 {
		return fmt.Errorf("%s %s: %d %s", method, path, rec.Code, strings.TrimSpace(rec.Body.String()))
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(rec.Body.Bytes(), out)
}
