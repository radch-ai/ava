package main

import (
	"bytes"
	"encoding/hex"
	"testing"

	"github.com/rs/zerolog"
)

// The one OAuth setting is the optional client-metadata mapping;
// the provider callback itself has no configuration.
func TestLoadConfigOAuth(t *testing.T) {
	master := bytes.Repeat([]byte{0x42}, 32)
	t.Setenv("AVA_DB", "/tmp/some-ava.db")
	t.Setenv("AVA_SECRETS_MASTER_KEY", hex.EncodeToString(master))
	t.Setenv("AVA_UI_TOKEN", "ui-token-xyz")

	t.Run("unset mapping keeps ordinary operation", func(t *testing.T) {
		cfg := loadConfig(zerolog.Nop())
		if len(cfg.OAuth.ClientMetadataURLs) != 0 {
			t.Fatalf("unset metadata mapping bound %+v", cfg.OAuth.ClientMetadataURLs)
		}
		if err := cfg.OAuth.Validate(); err != nil {
			t.Fatalf("default OAuth configuration rejected: %v", err)
		}
	})

	t.Run("mapping binds from the environment", func(t *testing.T) {
		t.Setenv("AVA_MCP_OAUTH_CLIENT_METADATA_URLS",
			`{"https://as.example.com":"https://ava.example.com/client.json"}`)
		cfg := loadConfig(zerolog.Nop())
		if got := cfg.OAuth.ClientMetadataURLs["https://as.example.com"]; got != "https://ava.example.com/client.json" {
			t.Fatalf("metadata mapping = %q", got)
		}
		if err := cfg.OAuth.Validate(); err != nil {
			t.Fatalf("bound OAuth configuration rejected: %v", err)
		}
	})
}

// A malformed mapping fails the parse instead of silently disabling the
// mechanism; the caller turns the error into a boot failure.
func TestParseOAuthConfig(t *testing.T) {
	for name, tc := range map[string]struct {
		raw     string
		wantErr bool
	}{
		"unset":                {raw: ""},
		"valid mapping":        {raw: `{"https://as.example.com":"https://ava.example.com/client.json"}`},
		"malformed json":       {raw: `{"https://as.example.com":`, wantErr: true},
		"issuer over http":     {raw: `{"http://as.example.com":"https://ava.example.com/client.json"}`, wantErr: true},
		"document over http":   {raw: `{"https://as.example.com":"http://ava.example.com/client.json"}`, wantErr: true},
		"issuer with a query":  {raw: `{"https://as.example.com?x=1":"https://ava.example.com/client.json"}`, wantErr: true},
		"issuer with fragment": {raw: `{"https://as.example.com#f":"https://ava.example.com/client.json"}`, wantErr: true},
		"not an object":        {raw: `["https://as.example.com"]`, wantErr: true},
	} {
		t.Run(name, func(t *testing.T) {
			cfg, err := parseOAuthConfig(tc.raw)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("parseOAuthConfig(%q) accepted", tc.raw)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseOAuthConfig(%q) = %v", tc.raw, err)
			}
			if cfg.ClientMetadataURLs == nil {
				t.Fatal("the empty mapping must be non-nil")
			}
		})
	}
}
