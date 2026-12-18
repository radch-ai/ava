package memories

// Bank identity: <namespace>-<agentID> and <namespace>-user, namespaced
// so two installations on one Hindsight server never collide, and
// ensured upstream with its mission before every operation.

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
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

func TestBankIDsAreNamespacePlusAgentID(t *testing.T) {
	b, _ := banksForTest(t)
	ctx := context.Background()

	agentID, err := b.AgentBankID(ctx, "writer")
	if err != nil {
		t.Fatalf("agent bank id: %v", err)
	}
	userID, err := b.UserBankID(ctx)
	if err != nil {
		t.Fatalf("user bank id: %v", err)
	}
	namespace, err := b.namespace(ctx)
	if err != nil {
		t.Fatalf("namespace: %v", err)
	}
	if agentID != namespace+"-writer" {
		t.Fatalf("agent bank id = %q, want %q", agentID, namespace+"-writer")
	}
	if userID != namespace+"-user" {
		t.Fatalf("user bank id = %q, want %q", userID, namespace+"-user")
	}
	if again, _ := b.AgentBankID(ctx, "writer"); again != agentID {
		t.Fatalf("agent bank id changed: %q vs %q", again, agentID)
	}
	if other, _ := b.AgentBankID(ctx, "other"); other == agentID {
		t.Fatalf("distinct agents shared bank %q", agentID)
	}
	system, err := b.AgentBankID(ctx, "_superagent")
	if err != nil {
		t.Fatalf("system bank id: %v", err)
	}
	if system != namespace+"-_superagent" {
		t.Fatalf("system bank id = %q, want %q", system, namespace+"-_superagent")
	}
	if strings.HasPrefix(system, "_") {
		t.Errorf("bank id %q starts with the reserved underscore", system)
	}
}

func TestUserBankIsSharedAcrossAgents(t *testing.T) {
	b, _ := banksForTest(t)
	ctx := context.Background()
	userBank, err := b.UserBankID(ctx)
	if err != nil {
		t.Fatalf("user bank: %v", err)
	}
	if again, _ := b.UserBankID(ctx); again != userBank {
		t.Fatalf("user bank changed: %q vs %q", userBank, again)
	}
	bankA, _ := b.AgentBankID(ctx, "a")
	bankB, _ := b.AgentBankID(ctx, "b")
	if userBank == bankA || userBank == bankB || bankA == bankB {
		t.Fatalf("banks collide: user=%q a=%q b=%q", userBank, bankA, bankB)
	}
}

func TestEnsureRemoteCallsCreateOrUpdateBankEveryTime(t *testing.T) {
	fake := newFakeHindsight(t)
	b, _ := banksForTest(t)
	ctx := context.Background()
	bank := "ns-agent-bank"
	client := memory.NewHindsightClient(fake.url(), "")

	for i := 0; i < 2; i++ {
		if err := b.EnsureRemote(ctx, client, bank, PrivateAgentRetainMission); err != nil {
			t.Fatalf("ensure remote %d: %v", i, err)
		}
	}
	if got := fake.createdBanks()[bank]; got != PrivateAgentRetainMission {
		t.Fatalf("mission = %q, want the private mission", got)
	}
	if n := fake.bankCreatesCount()[bank]; n != 2 {
		t.Fatalf("bank creates = %d, want 2 (no process cache)", n)
	}
	for _, r := range fake.requestsLog() {
		if (r.Method != http.MethodPut && r.Method != http.MethodPost) ||
			r.Path != "/v1/default/banks/"+bank {
			continue
		}
		var body map[string]any
		if err := json.Unmarshal([]byte(r.Body), &body); err != nil {
			t.Fatalf("decode bank request: %v", err)
		}
		if _, ok := body["name"]; ok {
			t.Errorf("bank request carried deprecated name: %s", r.Body)
		}
		if body["retain_mission"] != PrivateAgentRetainMission {
			t.Errorf("retain_mission = %v, want the private mission", body["retain_mission"])
		}
	}
}

func TestEnsureRemoteFailsWhenCreateFails(t *testing.T) {
	fake := newFakeHindsight(t)
	b, _ := banksForTest(t)
	ctx := context.Background()
	bank := "ns-failing-bank"
	fake.mu.Lock()
	fake.bankCreateFail = map[string]int{bank: http.StatusServiceUnavailable}
	fake.mu.Unlock()
	client := memory.NewHindsightClient(fake.url(), "")
	if err := b.EnsureRemote(ctx, client, bank, SharedUserRetainMission); err == nil {
		t.Fatal("ensure succeeded despite a failing CreateOrUpdateBank, want an error")
	}
}
