package main

import (
	"bytes"
	"encoding/hex"
	"os"
	"testing"

	"github.com/rs/zerolog"

	"github.com/radch-ai/ava/gateway"
)

func TestLoadConfig(t *testing.T) {
	master := bytes.Repeat([]byte{0x42}, 32)
	t.Setenv("AVA_ADDR", "127.0.0.1:9999")
	t.Setenv("AVA_DB", "/tmp/some-ava.db")
	t.Setenv("AVA_SECRETS_MASTER_KEY", hex.EncodeToString(master))
	t.Setenv("AVA_UI_TOKEN", "ui-token-xyz")
	cfg := loadConfig(zerolog.Nop())

	if cfg.Addr != "127.0.0.1:9999" {
		t.Errorf("addr = %q, want 127.0.0.1:9999", cfg.Addr)
	}
	if cfg.DBPath != "/tmp/some-ava.db" {
		t.Errorf("db path = %q, want /tmp/some-ava.db", cfg.DBPath)
	}
	if !bytes.Equal(cfg.MasterKey, master) {
		t.Errorf("master key = %x, want %x", cfg.MasterKey, master)
	}
	if cfg.Token != "ui-token-xyz" {
		t.Errorf("ui token = %q, want ui-token-xyz", cfg.Token)
	}
}

// The catalog switch is one boolean: unset or empty keeps the models.dev
// catalog on, "true" turns it off, and a value that is not a bool takes
// the fatal path — a typo in an off switch must not leave the catalog on.
func TestModelCatalogDisabled(t *testing.T) {
	master := bytes.Repeat([]byte{0x42}, 32)
	t.Setenv("AVA_DB", "/tmp/some-ava.db")
	t.Setenv("AVA_SECRETS_MASTER_KEY", hex.EncodeToString(master))
	t.Setenv("AVA_UI_TOKEN", "ui-token-xyz")

	cases := []struct {
		name  string
		set   bool
		value string
		want  bool
	}{
		{name: "unset keeps the catalog on", set: false, want: false},
		{name: "empty keeps the catalog on", set: true, value: "", want: false},
		{name: "true disables the catalog", set: true, value: "true", want: true},
		{name: "false keeps the catalog on", set: true, value: "false", want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// t.Setenv restores after the subtest; unsetting needs its
			// own restore so the cases cannot leak into each other.
			if prior, ok := os.LookupEnv("AVA_MODEL_CATALOG_DISABLE"); ok {
				t.Cleanup(func() { _ = os.Setenv("AVA_MODEL_CATALOG_DISABLE", prior) })
			}
			if tc.set {
				t.Setenv("AVA_MODEL_CATALOG_DISABLE", tc.value)
			} else if err := os.Unsetenv("AVA_MODEL_CATALOG_DISABLE"); err != nil {
				t.Fatalf("unset: %v", err)
			}
			if got := loadConfig(zerolog.Nop()).ModelCatalogDisabled; got != tc.want {
				t.Errorf("ModelCatalogDisabled = %v, want %v", got, tc.want)
			}
		})
	}

	// "yes" is not a bool: the malformed-value fatal path answers.
	t.Setenv("AVA_MODEL_CATALOG_DISABLE", "yes")
	prev := zerolog.FatalExitFunc
	fatal := false
	zerolog.FatalExitFunc = func() { fatal = true }
	t.Cleanup(func() { zerolog.FatalExitFunc = prev })
	_ = loadConfig(zerolog.New(&bytes.Buffer{}))
	if !fatal {
		t.Error("AVA_MODEL_CATALOG_DISABLE=yes did not take the malformed-value fatal path")
	}
}

// The registry override is a plain GetEnv binding with its trailing
// slash trimmed: unset or empty takes the official registry, a value
// points the catalog service elsewhere.
func TestRegistryURL(t *testing.T) {
	master := bytes.Repeat([]byte{0x42}, 32)
	t.Setenv("AVA_DB", "/tmp/some-ava.db")
	t.Setenv("AVA_SECRETS_MASTER_KEY", hex.EncodeToString(master))
	t.Setenv("AVA_UI_TOKEN", "ui-token-xyz")

	if got := loadConfig(zerolog.Nop()).RegistryURL; got != "" {
		t.Errorf("RegistryURL = %q, want empty when unset", got)
	}
	t.Setenv("AVA_MCP_REGISTRY_URL", "http://127.0.0.1:3519")
	if got := loadConfig(zerolog.Nop()).RegistryURL; got != "http://127.0.0.1:3519" {
		t.Errorf("RegistryURL = %q, want the override", got)
	}

	t.Setenv("AVA_MCP_REGISTRY_URL", "http://127.0.0.1:3519/")
	if got := loadConfig(zerolog.Nop()).RegistryURL; got != "http://127.0.0.1:3519" {
		t.Errorf("RegistryURL = %q, want the override without its trailing slash", got)
	}
}

// AVA_SUBAGENT_CONCURRENCY binds the per-agent cap on live subagent
// tasks: unset takes the gateway default, a positive value overrides
// it, and a non-positive value takes the shared positive-limit fatal
// path.
func TestLoadConfigReadsSubagentConcurrency(t *testing.T) {
	master := bytes.Repeat([]byte{0x42}, 32)
	t.Setenv("AVA_DB", "/tmp/some-ava.db")
	t.Setenv("AVA_SECRETS_MASTER_KEY", hex.EncodeToString(master))
	t.Setenv("AVA_UI_TOKEN", "ui-token-xyz")
	if prior, ok := os.LookupEnv("AVA_SUBAGENT_CONCURRENCY"); ok {
		t.Cleanup(func() { _ = os.Setenv("AVA_SUBAGENT_CONCURRENCY", prior) })
	}
	if err := os.Unsetenv("AVA_SUBAGENT_CONCURRENCY"); err != nil {
		t.Fatalf("unset: %v", err)
	}
	if got := loadConfig(zerolog.Nop()).SubagentConcurrency; got != gateway.DefaultSubagentConcurrency {
		t.Errorf("default SubagentConcurrency = %d, want %d", got, gateway.DefaultSubagentConcurrency)
	}
	t.Setenv("AVA_SUBAGENT_CONCURRENCY", "3")
	if got := loadConfig(zerolog.Nop()).SubagentConcurrency; got != 3 {
		t.Errorf("SubagentConcurrency = %d, want 3", got)
	}

	// "0" is not a positive limit: loadPositiveEnvInt's fatal path answers.
	t.Setenv("AVA_SUBAGENT_CONCURRENCY", "0")
	prev := zerolog.FatalExitFunc
	fatal := false
	zerolog.FatalExitFunc = func() { fatal = true }
	t.Cleanup(func() { zerolog.FatalExitFunc = prev })
	_ = loadConfig(zerolog.New(&bytes.Buffer{}))
	if !fatal {
		t.Error("AVA_SUBAGENT_CONCURRENCY=0 did not take the positive-limit fatal path")
	}
}
