package agent

import (
	"context"
	"testing"

	"github.com/cloudwego/eino/schema"

	"github.com/radch-ai/ava/backend"
	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/gateway/internal/modeldouble"
)

func subagentConfigForTest() *apitypes.SubagentConfigWithIdentity {
	return &apitypes.SubagentConfigWithIdentity{}
}

// The compaction summary builds its bridge through the lane's factory,
// and a nil factory is createModel.
func TestSummarizeUsesFactory(t *testing.T) {
	d := modeldouble.New(modeldouble.Say("summary"))
	cfg := backend.ResolvedModel{
		BaseURL:             "http://double",
		Model:               "m",
		ProviderProtocol:    apitypes.ProviderProtocolOpenAIResponses,
		ContextWindowTokens: 100_000,
	}
	out, err := summarize(context.Background(), d.Factory(), cfg, []*schema.AgenticMessage{schema.UserAgenticMessage("t")}, nil)
	if err != nil || out != "summary" {
		t.Fatalf("summarize = %q, %v; want the double's answer", out, err)
	}
	if d.CallCount() != 1 || d.Calls()[0].Mode != modeldouble.ModeGenerate {
		t.Fatalf("calls = %+v, want one Generate-mode call", d.Calls())
	}
	nilCfg := backend.ResolvedModel{ContextWindowTokens: 100_000}
	if _, err := summarize(context.Background(), nil, nilCfg, nil, nil); err == nil || err.Error() != "base URL cannot be empty" {
		t.Fatalf("nil factory err = %v, want createModel's", err)
	}
}

// A child's bridge comes from the same factory the lane runs through.
func TestBuildSubagentSetupUsesFactory(t *testing.T) {
	d := modeldouble.New(modeldouble.Say("child"))
	cfg := backend.ResolvedModel{BaseURL: "http://double", Model: "m", ProviderProtocol: apitypes.ProviderProtocolOpenAIResponses}
	source := func(context.Context, string, *apitypes.ModelEntry) (backend.SubagentRuntime, error) {
		return backend.SubagentRuntime{Model: cfg, Config: subagentConfigForTest()}, nil
	}
	setup, err := buildSubagentSetup(context.Background(), d.Factory(), source, "sub-1", "Sub", nil)
	if err != nil {
		t.Fatalf("buildSubagentSetup: %v", err)
	}
	msg, err := setup.bridge.Generate(context.Background(), nil)
	if err != nil {
		t.Fatalf("child bridge Generate: %v", err)
	}
	if got := assistantText(msg); got != "child" {
		t.Fatalf("child bridge answered %q, want the double's script", got)
	}
	if d.CallCount() != 1 || d.Calls()[0].Model.BaseURL != "http://double" {
		t.Fatalf("calls = %+v, want one call carrying the child's resolved endpoint", d.Calls())
	}
}
