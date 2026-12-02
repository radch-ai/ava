package vault_test

// Transaction-aware writes: an entry sealed through a caller's open
// transaction commits or vanishes with that transaction, so a row and
// its sealed blob can never disagree after a rollback.

import (
	"context"
	"errors"
	"testing"

	"github.com/radch-ai/ava/backend/internal/db"
	"github.com/radch-ai/ava/backend/internal/testdb"
	"github.com/radch-ai/ava/backend/internal/vault"
)

func TestPutThroughCommitsWithTransaction(t *testing.T) {
	ctx := context.Background()
	sqlDB := testdb.Open(t, false)
	store := newStore(t, sqlDB, keyBytes(0xB2))

	tx, err := sqlDB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := store.PutThrough(ctx, db.New(tx), vault.NameRuntime,
		"mcp-oauth/s1", "mcp-oauth", []byte("grant-1"), nil); err != nil {
		t.Fatalf("put through: %v", err)
	}
	if _, _, err := store.Get(ctx, vault.NameRuntime, "mcp-oauth/s1"); !errors.Is(err, vault.ErrNotFound) {
		t.Fatalf("uncommitted entry is visible: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit: %v", err)
	}
	got, _, err := store.Get(ctx, vault.NameRuntime, "mcp-oauth/s1")
	if err != nil || string(got) != "grant-1" {
		t.Fatalf("committed entry = %q, %v; want grant-1", got, err)
	}
}

// GetThrough reads the caller's own uncommitted write while the same
// address stays invisible outside the transaction.
func TestGetThroughReadsUncommittedWrite(t *testing.T) {
	ctx := context.Background()
	sqlDB := testdb.Open(t, false)
	store := newStore(t, sqlDB, keyBytes(0xB4))
	if err := store.Put(ctx, vault.NameRuntime, "mcp-oauth/s1", "mcp-oauth", []byte("grant-1"), nil); err != nil {
		t.Fatalf("seed grant: %v", err)
	}

	tx, err := sqlDB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := store.ReplaceThrough(ctx, db.New(tx), vault.NameRuntime,
		"mcp-oauth/s1", []byte("grant-2"), nil); err != nil {
		t.Fatalf("replace through: %v", err)
	}
	got, _, err := store.GetThrough(ctx, db.New(tx), vault.NameRuntime, "mcp-oauth/s1")
	if err != nil || string(got) != "grant-2" {
		t.Fatalf("GetThrough = %q, %v; want the uncommitted grant", got, err)
	}
	if outside, _, err := store.Get(ctx, vault.NameRuntime, "mcp-oauth/s1"); err != nil || string(outside) != "grant-1" {
		t.Fatalf("outside read = %q, %v; want the committed grant", outside, err)
	}
}

func TestReplaceThroughRollbackKeepsPreviousGrant(t *testing.T) {
	ctx := context.Background()
	sqlDB := testdb.Open(t, false)
	store := newStore(t, sqlDB, keyBytes(0xB3))
	if err := store.Put(ctx, vault.NameRuntime, "mcp-oauth/s1", "mcp-oauth", []byte("grant-1"), nil); err != nil {
		t.Fatalf("seed grant: %v", err)
	}

	tx, err := sqlDB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	if err := store.ReplaceThrough(ctx, db.New(tx), vault.NameRuntime,
		"mcp-oauth/s1", []byte("grant-2"), nil); err != nil {
		t.Fatalf("replace through: %v", err)
	}
	// Replace through a transaction stays replace-only: a missing
	// address is ErrNotFound, never a silent create.
	if err := store.ReplaceThrough(ctx, db.New(tx), vault.NameRuntime,
		"mcp-oauth/missing", []byte("grant-x"), nil); !errors.Is(err, vault.ErrNotFound) {
		t.Fatalf("replace of a missing entry = %v, want ErrNotFound", err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatalf("rollback: %v", err)
	}
	got, _, err := store.Get(ctx, vault.NameRuntime, "mcp-oauth/s1")
	if err != nil || string(got) != "grant-1" {
		t.Fatalf("entry after rollback = %q, %v; want the previous grant", got, err)
	}
	if _, _, err := store.Get(ctx, vault.NameRuntime, "mcp-oauth/missing"); !errors.Is(err, vault.ErrNotFound) {
		t.Fatalf("rolled-back replace created an entry: %v", err)
	}
}

func TestDeleteThroughRollbackKeepsEntry(t *testing.T) {
	ctx := context.Background()
	sqlDB := testdb.Open(t, false)
	store := newStore(t, sqlDB, keyBytes(0xB4))
	if err := store.Put(ctx, vault.NameRuntime, "mcp-oauth/s1", "mcp-oauth", []byte("grant-1"), nil); err != nil {
		t.Fatalf("seed grant: %v", err)
	}

	tx, err := sqlDB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	if err := store.DeleteThrough(ctx, db.New(tx), vault.NameRuntime, "mcp-oauth/s1"); err != nil {
		t.Fatalf("delete through: %v", err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatalf("rollback: %v", err)
	}
	got, _, err := store.Get(ctx, vault.NameRuntime, "mcp-oauth/s1")
	if err != nil || string(got) != "grant-1" {
		t.Fatalf("entry after rollback = %q, %v; want grant-1", got, err)
	}
}
