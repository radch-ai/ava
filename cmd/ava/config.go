package main

import (
	"os"
	"strings"

	"github.com/rs/zerolog"

	"github.com/radch-ai/ava/backend"
	"github.com/radch-ai/ava/utils"
)

// config holds the server-level values the binary itself consumes.
type config struct {
	Addr       string
	DBPath     string
	MasterKey  []byte
	Token      string
	ToolLimits backend.ToolLimits
	// ModelCatalogURL is the models.dev snapshot the context-window
	// catalog refreshes from; empty disables refresh.
	ModelCatalogURL string
	// RegistryURL overrides the MCP Registry the catalog service
	// resolves against; empty takes the official registry.
	RegistryURL string
}

// loadConfig binds env vars onto the config — all env reading lives here.
//
// AVA_DB: SQLite file, required; ":memory:" runs the database
// in-process (dev only — `just run-dev`/`just run-preview` default to it).
//
// AVA_SECRETS_MASTER_KEY: secret-vault master key, required — see
// .env.example for format and the restart-stability requirement.
//
// AVA_UI_TOKEN: the UI access token exchanged at login for a session
// cookie, required.
// The AVA_MCP_CONCURRENCY_PER_SERVER and AVA_TOOL_CONCURRENCY_GLOBAL
// bindings are the invocation capacity budget: operator-set limits that
// neither a model nor a server can raise.
//
// AVA_MODEL_CATALOG_URL: the models.dev snapshot the context-window
// catalog refreshes from. Unset takes the upstream default; set but
// empty disables refresh, leaving the embedded snapshot — the switch
// has to be expressible, so this read bypasses GetEnv's
// empty-as-unset rule.
//
// AVA_MCP_REGISTRY_URL: the MCP Registry the plugins catalog resolves
// listing, detail and install lookups against. Unset (or empty) takes
// the official registry. A trailing slash is trimmed — the service
// concatenates the path.
func loadConfig(logger zerolog.Logger) config {
	return config{
		Addr:            utils.GetEnv("AVA_ADDR", ":8080"),
		DBPath:          utils.GetEnvRequired("AVA_DB", logger),
		MasterKey:       masterKeyFromEnv(logger, "AVA_SECRETS_MASTER_KEY"),
		Token:           utils.GetEnvRequired("AVA_UI_TOKEN", logger),
		ToolLimits:      loadToolLimits(logger),
		RegistryURL:     strings.TrimSuffix(utils.GetEnv("AVA_MCP_REGISTRY_URL", ""), "/"),
		ModelCatalogURL: modelCatalogURL(),
	}
}

// defaultModelCatalogURL is the vendored snapshot's upstream.
const defaultModelCatalogURL = "https://models.dev/api.json"

// modelCatalogURL answers the catalog source: unset takes the upstream
// default, set-but-empty disables refresh.
func modelCatalogURL() string {
	if raw, ok := os.LookupEnv("AVA_MODEL_CATALOG_URL"); ok {
		return raw
	}
	return defaultModelCatalogURL
}

// loadToolLimits binds the capacity budget, fatally answering a malformed
// value: a silently defaulted limit would weaken a policy bound.
func loadToolLimits(logger zerolog.Logger) backend.ToolLimits {
	defaults := backend.DefaultToolLimits()
	return backend.ToolLimits{
		ConcurrencyPerServer: loadPositiveEnvInt(logger, "AVA_MCP_CONCURRENCY_PER_SERVER", defaults.ConcurrencyPerServer),
		ConcurrencyGlobal:    loadPositiveEnvInt(logger, "AVA_TOOL_CONCURRENCY_GLOBAL", defaults.ConcurrencyGlobal),
	}
}

// loadPositiveEnvInt binds one operator-set numeric bound, fatally
// answering a malformed or non-positive value: a silently defaulted
// limit would weaken a policy bound.
func loadPositiveEnvInt(logger zerolog.Logger, key string, fallback int) int {
	v, err := utils.GetEnvInt(key, fallback)
	if err != nil {
		logger.Fatal().Err(err).Str("env_var", key).Msg("invalid integer environment variable")
	}
	if v <= 0 {
		logger.Fatal().Str("env_var", key).Int("value", v).
			Msg("limit must be positive")
	}
	return v
}

// masterKeyFromEnv reads one master-key env var and parses it.
func masterKeyFromEnv(logger zerolog.Logger, envVar string) []byte {
	key, err := backend.MasterKeyFromHex(utils.GetEnvRequired(envVar, logger))
	if err != nil {
		logger.Fatal().Err(err).Str("env_var", envVar).
			Msg("generate with openssl rand -hex 32")
	}
	return key
}
