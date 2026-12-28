package backend_test

import (
	"context"
	"testing"

	"github.com/radch-ai/ava/backend/apitypes"
)

// TestLatestPromptModelUsesStartOrderAndResolvedDefault: the newest
// started prompt wins even when admission order differs, and a prompt
// started on default routing records the concrete selection so a later
// host run does not fall back to a changed or removed default.
func TestLatestPromptModelUsesStartOrderAndResolvedDefault(t *testing.T) {
	runs, sqlDB := journalService(t)
	ctx := context.Background()
	const agent = "research"

	mA := &apitypes.ModelEntry{ID: "model-a", ProviderID: "prov-a"}
	mB := &apitypes.ModelEntry{ID: "model-b", ProviderID: "prov-b"}
	if _, err := runs.AcceptItem(ctx, agent, "item-a", "first", "prompt", mA); err != nil {
		t.Fatalf("accept item-a: %v", err)
	}
	if _, err := runs.AcceptItem(ctx, agent, "item-b", "second", "prompt", mB); err != nil {
		t.Fatalf("accept item-b: %v", err)
	}
	// Start B first, then A: A has the newer started_ms despite the
	// earlier accepted_ms.
	if _, _, err := runs.StartItem(ctx, agent, "item-b", nil, mB); err != nil {
		t.Fatalf("start item-b: %v", err)
	}
	if _, _, err := runs.StartItem(ctx, agent, "item-a", nil, mA); err != nil {
		t.Fatalf("start item-a: %v", err)
	}
	got, err := runs.LatestPromptModel(ctx, agent)
	if err != nil {
		t.Fatalf("latest prompt model: %v", err)
	}
	if got == nil || got.ID != mA.ID || got.ProviderID != mA.ProviderID {
		t.Fatalf("latest prompt model = %+v, want %+v", got, mA)
	}

	if _, err := sqlDB.Exec(
		`INSERT INTO providers (id, name, base_url, protocol, models)
		 VALUES ('prov-default', 'Default', 'http://127.0.0.1:1', 'openai-responses', '[]')`); err != nil {
		t.Fatalf("insert default provider: %v", err)
	}
	if _, err := sqlDB.Exec(
		`INSERT INTO default_model (id, model, provider_id) VALUES (1, 'default-model', 'prov-default')`); err != nil {
		t.Fatalf("insert default model: %v", err)
	}
	if _, err := runs.AcceptItem(ctx, agent, "item-c", "third", "prompt", nil); err != nil {
		t.Fatalf("accept item-c: %v", err)
	}
	if _, _, err := runs.StartItem(ctx, agent, "item-c", nil, nil); err != nil {
		t.Fatalf("start item-c: %v", err)
	}
	got, err = runs.LatestPromptModel(ctx, agent)
	if err != nil {
		t.Fatalf("latest prompt model after default start: %v", err)
	}
	if got == nil || got.ID != "default-model" || got.ProviderID != "prov-default" {
		t.Fatalf("default-routed prompt model = %+v, want default-model/prov-default", got)
	}
}
