package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/rs/zerolog"

	"github.com/radch-ai/ava/backend"
	"github.com/radch-ai/ava/gateway"
	"github.com/radch-ai/ava/utils"
)

// config holds the server-level values the binary itself consumes.
type config struct {
	Addr       string
	DBPath     string
	DataDir    string
	MasterKey  []byte
	Token      string
	ToolLimits backend.ToolLimits
	// ModelCatalogDisabled turns the models.dev model catalog off: no
	// provider document is fetched or read.
	ModelCatalogDisabled bool
	// RegistryURL overrides the MCP Registry the catalog service
	// resolves against; empty takes the official registry.
	RegistryURL string
	// OAuth is the sign-in configuration (the optional client
	// metadata mapping); the provider callback is chosen per attempt
	// from the page the user is on.
	OAuth backend.OAuthConfig
	// SubagentConcurrency caps live subagent tasks per agent.
	SubagentConcurrency int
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
//
// AVA_DATA_DIR: the writable data root for ava-owned runtime state
// (local Hindsight installations and receipts), defaulting to the XDG
// data directory's ava/ directory.
// The AVA_MCP_CONCURRENCY_PER_SERVER and AVA_TOOL_CONCURRENCY_GLOBAL
// bindings are the invocation capacity budget: operator-set limits that
// neither a model nor a server can raise.
//
// AVA_MODEL_CATALOG_DISABLE: turns the models.dev model catalog off.
// Unset (or empty) keeps it on; a value that is not a bool is fatal.
//
// AVA_MCP_REGISTRY_URL: the MCP Registry the plugins catalog resolves
// listing, detail and install lookups against. Unset (or empty) takes
// the official registry. A trailing slash is trimmed — the service
// concatenates the path.
func loadConfig(logger zerolog.Logger) config {
	return config{
		Addr:        utils.GetEnv("AVA_ADDR", ":8080"),
		DBPath:      utils.GetEnvRequired("AVA_DB", logger),
		DataDir:     dataDir(logger),
		MasterKey:   masterKeyFromEnv(logger, "AVA_SECRETS_MASTER_KEY"),
		Token:       utils.GetEnvRequired("AVA_UI_TOKEN", logger),
		ToolLimits:  loadToolLimits(logger),
		RegistryURL: strings.TrimSuffix(utils.GetEnv("AVA_MCP_REGISTRY_URL", ""), "/"),
		OAuth:       loadOAuthConfig(logger),
		// AVA_SUBAGENT_CONCURRENCY: most live subagent tasks one agent runs
		// at once; a call above it is refused. Positive, like the other
		// tool limits.
		SubagentConcurrency:  loadPositiveEnvInt(logger, "AVA_SUBAGENT_CONCURRENCY", gateway.DefaultSubagentConcurrency),
		ModelCatalogDisabled: modelCatalogDisabled(logger),
	}
}

// dataDir resolves AVA_DATA_DIR, defaulting to the XDG data root's ava
// directory. It is absolute so runtime paths and receipts do not move
// with the process working directory.
func dataDir(logger zerolog.Logger) string {
	raw := utils.GetEnv("AVA_DATA_DIR", "")
	if raw == "" {
		base := os.Getenv("XDG_DATA_HOME")
		if base == "" {
			home, err := os.UserHomeDir()
			if err != nil {
				logger.Fatal().Err(err).Msg("resolve home directory for AVA_DATA_DIR")
			}
			base = filepath.Join(home, ".local", "share")
		}
		raw = filepath.Join(base, "ava")
	}
	abs, err := filepath.Abs(raw)
	if err != nil {
		logger.Fatal().Err(err).Msg("resolve AVA_DATA_DIR")
	}
	return abs
}

// modelCatalogDisabled reads AVA_MODEL_CATALOG_DISABLE: unset or empty
// keeps the models.dev catalog on. A value that is not a bool is fatal,
// like the other strict bindings — a typo in an off switch must not
// silently leave the catalog on.
func modelCatalogDisabled(logger zerolog.Logger) bool {
	disabled, err := strconv.ParseBool(utils.GetEnv("AVA_MODEL_CATALOG_DISABLE", "false"))
	if err != nil {
		logger.Fatal().Err(err).Str("env_var", "AVA_MODEL_CATALOG_DISABLE").Msg("invalid boolean environment variable")
	}
	return disabled
}

// loadOAuthConfig binds the OAuth sign-in settings, fatally answering a
// malformed value. The provider callback is not configuration: it is
// chosen per attempt from the page the user is on.
//
// AVA_MCP_OAUTH_CLIENT_METADATA_URLS: optional JSON object mapping an
// exact authorization-server issuer to the HTTPS client-ID metadata
// document ava publishes for it.
func loadOAuthConfig(logger zerolog.Logger) backend.OAuthConfig {
	cfg, err := parseOAuthConfig(os.Getenv("AVA_MCP_OAUTH_CLIENT_METADATA_URLS"))
	if err != nil {
		logger.Fatal().Err(err).Msg("Invalid OAuth configuration")
	}
	return cfg
}

// parseOAuthConfig binds the OAuth settings from the raw environment
// value, answering the error instead of exiting so the parse is testable.
func parseOAuthConfig(raw string) (backend.OAuthConfig, error) {
	cfg := backend.OAuthConfig{ClientMetadataURLs: map[string]string{}}
	if raw != "" {
		if err := json.Unmarshal([]byte(raw), &cfg.ClientMetadataURLs); err != nil {
			return backend.OAuthConfig{}, fmt.Errorf("AVA_MCP_OAUTH_CLIENT_METADATA_URLS: %w", err)
		}
	}
	if err := cfg.Validate(); err != nil {
		return backend.OAuthConfig{}, err
	}
	return cfg, nil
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
