package backend

import (
	"bytes"
	"context"
	"testing"

	"github.com/rs/zerolog"

	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/backend/internal/db"
	"github.com/radch-ai/ava/backend/internal/testdb"
)

// TestJournalRetentionKeepsLatestPromptModel: a long-lived child may
// report after the rest of the parent's queue bookkeeping is pruned, so
// the newest started prompt row remains durable for host model lookup.
func TestJournalRetentionKeepsLatestPromptModel(t *testing.T) {
	oldEvery, oldRetain := journalPruneEvery, journalRetainPerAgent
	journalPruneEvery, journalRetainPerAgent = 1, 2
	t.Cleanup(func() { journalPruneEvery, journalRetainPerAgent = oldEvery, oldRetain })

	sqlDB := testdb.Open(t, true)
	_, _, runs, err := New(sqlDB, zerolog.Nop(), bytes.Repeat([]byte{0x42}, 32), DefaultToolLimits(), "", nil, OAuthConfig{}, "")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	testdb.SeedAgent(t, sqlDB, db.CreateAgentParams{
		ID: "research", Name: "Research", Icon: "globe",
		SoulPersonality: "curious", SoulIdentity: "verifies claims",
		OperatingInstructions: "cite everything", ToolsContext: "",
	})
	ctx := context.Background()
	m := &apitypes.ModelEntry{ID: "model-a", ProviderID: "prov-a"}
	if _, err := runs.AcceptItem(ctx, "research", "prompt-latest", "go", "prompt", m); err != nil {
		t.Fatalf("accept prompt-latest: %v", err)
	}
	if _, _, err := runs.StartItem(ctx, "research", "prompt-latest", nil, m); err != nil {
		t.Fatalf("start prompt-latest: %v", err)
	}
	if _, err := runs.FinishItem(ctx, "research", "prompt-latest", apitypes.ItemCompleted, "", nil); err != nil {
		t.Fatalf("finish prompt-latest: %v", err)
	}
	// Append enough terminal work to retire the latest prompt's own
	// events without starting a newer prompt.
	for i := range 4 {
		id := "retired-" + string(rune('a'+i))
		if _, err := runs.AcceptItem(ctx, "research", id, "old", "new_thread", nil); err != nil {
			t.Fatalf("accept %s: %v", id, err)
		}
		if _, _, err := runs.StartItem(ctx, "research", id, nil, nil); err != nil {
			t.Fatalf("start %s: %v", id, err)
		}
		if _, err := runs.FinishItem(ctx, "research", id, apitypes.ItemCompleted, "", nil); err != nil {
			t.Fatalf("finish %s: %v", id, err)
		}
	}
	if err := runs.pruneJournalLocked(ctx, "research"); err != nil {
		t.Fatalf("prune journal: %v", err)
	}
	var kept int
	if err := sqlDB.QueryRow(
		`SELECT COUNT(*) FROM queue_items WHERE agent_id = 'research' AND id = 'prompt-latest'`,
	).Scan(&kept); err != nil {
		t.Fatalf("count retained prompt: %v", err)
	}
	if kept != 1 {
		t.Fatalf("retained latest prompt rows = %d, want 1", kept)
	}
	got, err := runs.LatestPromptModel(ctx, "research")
	if err != nil {
		t.Fatalf("latest prompt model: %v", err)
	}
	if got == nil || got.ID != m.ID || got.ProviderID != m.ProviderID {
		t.Fatalf("latest prompt model after pruning = %+v, want %+v", got, m)
	}
}
