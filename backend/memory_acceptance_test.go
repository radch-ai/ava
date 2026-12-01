//go:build memoryacceptance

package backend_test

// Private vault audit for the opt-in memory acceptance journey. It
// opens the run's real database (AVA_DB) under the run's real master
// key (AVA_SECRETS_MASTER_KEY) and audits the credential state the
// journey was expected to leave behind:
//
//   - AVA_ACCEPTANCE_EXPECT_KEY empty: no external memory-key vault
//     entry exists (the keyless/missing-required-key checkpoints).
//   - AVA_ACCEPTANCE_EXPECT_KEY set: exactly the intended entry
//     exists, its envelope is not plaintext, and the real vault
//     unseals it to that secret.
//   - AVA_ACCEPTANCE_PROVIDER_KEY (optional): a distinct provider
//     entry unseals to that secret.
//
// The audit reads state only: no servers, no production endpoints, no
// writes. Failures name entries, columns, and roles — never secret
// values, which are compared with constant-time compares and never
// interpolated.
//
// The orchestrator runs it between journey stages and supplies all
// configuration through the environment; nothing is discovered.

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"errors"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/radch-ai/ava/backend"
	"github.com/radch-ai/ava/backend/internal/memory"
	"github.com/radch-ai/ava/backend/internal/vault"
	"github.com/radch-ai/ava/backend/sqlstore"
)

// Vault entry kinds the audit reasons about; they mirror the kind
// strings the provider and memory writers seal with (unexported there,
// stable schema here).
const (
	auditKindProvider = "provider"
	auditKindAPIKey   = "api_key"
)

func TestMemoryAcceptanceVault(t *testing.T) {
	dbPath, ok := os.LookupEnv("AVA_DB")
	if !ok || dbPath == "" {
		t.Fatal("AVA_DB is not set; the acceptance orchestrator must supply the run's private database")
	}
	if fi, err := os.Stat(dbPath); err != nil || fi.IsDir() {
		t.Fatalf("AVA_DB %q is not an existing database file", dbPath)
	}
	masterHex, ok := os.LookupEnv("AVA_SECRETS_MASTER_KEY")
	if !ok || masterHex == "" {
		t.Fatal("AVA_SECRETS_MASTER_KEY is not set; the acceptance orchestrator must supply the run's master key")
	}
	master, err := backend.MasterKeyFromHex(masterHex)
	if err != nil {
		t.Fatalf("parse AVA_SECRETS_MASTER_KEY: %v", err)
	}

	expectKey := os.Getenv("AVA_ACCEPTANCE_EXPECT_KEY")
	providerKey := os.Getenv("AVA_ACCEPTANCE_PROVIDER_KEY")
	if expectKey != "" && providerKey != "" &&
		subtle.ConstantTimeCompare([]byte(expectKey), []byte(providerKey)) == 1 {
		t.Fatal("AVA_ACCEPTANCE_EXPECT_KEY and AVA_ACCEPTANCE_PROVIDER_KEY must be distinct fixture secrets")
	}

	sqlDB, err := sqlstore.OpenSQLite(dbPath)
	if err != nil {
		t.Fatalf("open acceptance database: %v", err)
	}
	defer func() { _ = sqlDB.Close() }()

	aead, err := vault.NewMasterAEAD(master)
	if err != nil {
		t.Fatalf("master AEAD: %v", err)
	}
	// Unwraps the stored keyset under the run's master key: a wrong
	// master key fails here, so every unseal below is the real vault.
	store, err := vault.NewStore(sqlDB, aead)
	if err != nil {
		t.Fatalf("open vault: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// The external memory key's stored state.
	plaintext, _, err := store.Get(ctx, vault.NameRuntime, memory.APIKeyEntry)
	if expectKey == "" {
		if !errors.Is(err, vault.ErrNotFound) {
			t.Errorf("expected no stored external memory key, found one or read failure: %v", err)
		}
	} else {
		if err != nil {
			t.Fatalf("unseal external memory key entry: %v", err)
		}
		if subtle.ConstantTimeCompare(plaintext, []byte(expectKey)) != 1 {
			t.Error("unsealed external memory key does not equal AVA_ACCEPTANCE_EXPECT_KEY")
		}
	}

	// Raw rows: the envelope and meta columns must never carry a
	// fixture secret in plaintext, and the memory entry must be sealed
	// under the api_key kind when it exists.
	type entry struct {
		vault, name, kind, envelope, meta string
	}
	var entries []entry
	rows, err := sqlDB.QueryContext(ctx,
		`SELECT vault, name, kind, envelope, meta FROM vault_entries`)
	if err != nil {
		t.Fatalf("read vault entries: %v", err)
	}
	for rows.Next() {
		var e entry
		if err := rows.Scan(&e.vault, &e.name, &e.kind, &e.envelope, &e.meta); err != nil {
			t.Fatalf("scan vault entry: %v", err)
		}
		entries = append(entries, e)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate vault entries: %v", err)
	}

	secrets := []struct{ label, value string }{}
	if expectKey != "" {
		secrets = append(secrets, struct{ label, value string }{"external memory key", expectKey})
	}
	if providerKey != "" {
		secrets = append(secrets, struct{ label, value string }{"provider key", providerKey})
	}
	for _, e := range entries {
		for _, secret := range secrets {
			for col, val := range map[string]string{"envelope": e.envelope, "meta": e.meta} {
				if val != "" && strings.Contains(val, secret.value) {
					t.Errorf("vault entry %s/%s column %s carries the %s in plaintext",
						e.vault, e.name, col, secret.label)
				}
			}
		}
		if e.vault == vault.NameRuntime && e.name == memory.APIKeyEntry && e.kind != auditKindAPIKey {
			t.Errorf("external memory key entry has kind %q, want %q", e.kind, auditKindAPIKey)
		}
	}

	// Unseal every entry: each fixture secret may live only at its
	// intended address, so no stray copy survives elsewhere (including
	// a copied external secret doubling as some other credential).
	memoryMatches, providerMatches := 0, 0
	for _, e := range entries {
		pt, _, err := store.Get(ctx, e.vault, e.name)
		if err != nil {
			t.Errorf("vault entry %s/%s does not unseal under the run's master key: %v", e.vault, e.name, err)
			continue
		}
		atMemoryEntry := e.vault == vault.NameRuntime && e.name == memory.APIKeyEntry
		atProviderEntry := e.vault == vault.NameRuntime && e.kind == auditKindProvider
		if expectKey != "" && subtle.ConstantTimeCompare(pt, []byte(expectKey)) == 1 {
			if !atMemoryEntry {
				t.Errorf("the external memory key is stored at %s/%s (kind %q); only runtime/%s may hold it",
					e.vault, e.name, e.kind, memory.APIKeyEntry)
			}
			memoryMatches++
		}
		if providerKey != "" && subtle.ConstantTimeCompare(pt, []byte(providerKey)) == 1 {
			if !atProviderEntry {
				t.Errorf("the provider key is stored at %s/%s (kind %q); only runtime provider entries may hold it",
					e.vault, e.name, e.kind)
			}
			providerMatches++
		}
	}
	if expectKey != "" && memoryMatches != 1 {
		t.Errorf("found %d vault copies of the external memory key, want exactly 1", memoryMatches)
	}
	if providerKey != "" && providerMatches == 0 {
		t.Error("no provider vault entry unseals to AVA_ACCEPTANCE_PROVIDER_KEY")
	}

	// The settings row carries no credential: no fixture secret in any
	// text column, and the saved base URL carries no userinfo.
	var mode, baseURL, runtimePath string
	var model, provider sql.NullString
	err = sqlDB.QueryRowContext(ctx,
		`SELECT mode, base_url, runtime_path, model, provider_id FROM memory_config WHERE id = 1`).
		Scan(&mode, &baseURL, &runtimePath, &model, &provider)
	if err != nil {
		t.Fatalf("read memory settings: %v", err)
	}
	for col, val := range map[string]string{
		"mode":         mode,
		"base_url":     baseURL,
		"runtime_path": runtimePath,
		"model":        model.String,
		"provider_id":  provider.String,
	} {
		for _, secret := range secrets {
			if val != "" && strings.Contains(val, secret.value) {
				t.Errorf("memory settings column %s carries the %s in plaintext", col, secret.label)
			}
		}
	}
	if baseURL != "" {
		if u, err := url.Parse(baseURL); err != nil || u.User != nil {
			t.Error("memory settings base_url carries credential userinfo")
		}
	}
}
