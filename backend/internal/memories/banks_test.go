package memories

// Bank identity: minted once per agent (and once for the shared user
// bank), namespaced so two installations on one Hindsight server never
// collide, and ensured upstream with its mission exactly once per
// process and destination.

import (
	"context"
	"database/sql"
	"strings"
	"testing"

	"github.com/radch-ai/ava/backend/internal/memory"
	"github.com/radch-ai/ava/backend/internal/testdb"
)

func banksForTest(t *testing.T) (*Banks, *sql.DB) {
	t.Helper()
	sqlDB := testdb.Open(t, true)
	return NewBanks(sqlDB), sqlDB
}

func TestEnsureAgentBankMintsOnceAndNamespaces(t *testing.T) {
	b, sqlDB := banksForTest(t)
	seedAgentRowFor(t, sqlDB, "writer")
	ctx := context.Background()

	first, err := b.EnsureAgentBank(ctx, "writer")
	if err != nil {
		t.Fatalf("ensure: %v", err)
	}
	second, err := b.EnsureAgentBank(ctx, "writer")
	if err != nil {
		t.Fatalf("ensure again: %v", err)
	}
	if first != second {
		t.Fatalf("bank id changed between calls: %q vs %q", first, second)
	}
	if strings.HasPrefix(first, "_") {
		t.Errorf("bank id %q starts with the reserved underscore", first)
	}
	if strings.ContainsAny(first, "/\n") || len(first) > 192 {
		t.Errorf("bank id %q is not a valid Hindsight id", first)
	}
}

func TestEnsureUserBankIsSharedAcrossAgents(t *testing.T) {
	b, sqlDB := banksForTest(t)
	seedAgentRowFor(t, sqlDB, "a")
	seedAgentRowFor(t, sqlDB, "b")
	ctx := context.Background()

	userBank, err := b.EnsureUserBank(ctx)
	if err != nil {
		t.Fatalf("user bank: %v", err)
	}
	if again, _ := b.EnsureUserBank(ctx); again != userBank {
		t.Fatalf("user bank changed: %q vs %q", userBank, again)
	}

	bankA, _ := b.EnsureAgentBank(ctx, "a")
	bankB, _ := b.EnsureAgentBank(ctx, "b")
	if userBank == bankA || userBank == bankB || bankA == bankB {
		t.Fatalf("banks collide: user=%q a=%q b=%q", userBank, bankA, bankB)
	}
}

func TestAgentBankIsSanitizedAndDistinctAfterRecreate(t *testing.T) {
	b, sqlDB := banksForTest(t)
	ctx := context.Background()

	seedAgentRowFor(t, sqlDB, "recreated")
	first, err := b.EnsureAgentBank(ctx, "recreated")
	if err != nil {
		t.Fatalf("ensure: %v", err)
	}
	if _, err := sqlDB.Exec(`DELETE FROM agents WHERE id = 'recreated'`); err != nil {
		t.Fatalf("delete agent: %v", err)
	}
	seedAgentRowFor(t, sqlDB, "recreated")
	second, err := b.EnsureAgentBank(ctx, "recreated")
	if err != nil {
		t.Fatalf("ensure after recreate: %v", err)
	}
	if first == second {
		t.Fatalf("recreated agent inherited bank %q", first)
	}
}

func TestEnsureRemoteUsesMissionOncePerDestination(t *testing.T) {
	fake := newFakeHindsight(t)
	b, sqlDB := banksForTest(t)
	seedAgentRowFor(t, sqlDB, "a")
	ctx := context.Background()

	bank, err := b.EnsureAgentBank(ctx, "a")
	if err != nil {
		t.Fatalf("ensure bank: %v", err)
	}
	client := memory.NewHindsightClient(fake.url(), "")
	if err := b.EnsureRemote(ctx, client, fake.url(), bank, SharedUserRetainMission); err != nil {
		t.Fatalf("ensure remote: %v", err)
	}
	if err := b.EnsureRemote(ctx, client, fake.url(), bank, SharedUserRetainMission); err != nil {
		t.Fatalf("ensure remote again: %v", err)
	}

	created := fake.createdBanks()
	if got := created[bank]; got != SharedUserRetainMission {
		t.Fatalf("mission = %q, want the approved shared mission", got)
	}
	if n := fake.bankCreatesCount()[bank]; n != 1 {
		t.Fatalf("creates at the first destination = %d, want 1 (a repeat ensure must not call again)", n)
	}

	other := newFakeHindsight(t)
	otherClient := memory.NewHindsightClient(other.url(), "")
	if err := b.EnsureRemote(ctx, otherClient, other.url(), bank, SharedUserRetainMission); err != nil {
		t.Fatalf("ensure remote at the second destination: %v", err)
	}
	if err := b.EnsureRemote(ctx, otherClient, other.url(), bank, SharedUserRetainMission); err != nil {
		t.Fatalf("ensure remote at the second destination again: %v", err)
	}
	if n := other.bankCreatesCount()[bank]; n != 1 {
		t.Fatalf("creates at the second destination = %d, want 1", n)
	}
}

// A long agent id must not eat the random suffix: the suffix is the
// recreate guarantee, and the id must stay within Hindsight's 192-byte
// limit.
func TestAgentBankIDKeepsSuffixForLongIDs(t *testing.T) {
	namespace := "0123456789abcdef"
	long := strings.Repeat("a", 200)
	first := NewAgentBankID(namespace, long)
	second := NewAgentBankID(namespace, long)
	if len(first) > 192 {
		t.Fatalf("bank id = %d bytes, want ≤ 192", len(first))
	}
	if first == second {
		t.Fatal("long agent ids lost their random suffix")
	}
	if !strings.HasPrefix(first, namespace+"-") {
		t.Fatalf("bank id %q lost its namespace", first)
	}
	other := strings.Repeat("a", 199) + "b"
	if NewAgentBankID(namespace, other) == first {
		t.Fatal("long ids sharing a prefix collided")
	}
}
