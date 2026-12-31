package agent_test

// Run persona pins: the worker fetches the agent's config each run
// and leads the model call with the built system prompt, and a failed
// fetch fails open — the run continues, persona-less.

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/cloudwego/eino/schema"
	"github.com/stretchr/testify/require"

	"github.com/radch-ai/ava/backend"
	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/gateway/internal/agent"
	"github.com/radch-ai/ava/gateway/internal/modeldouble"
)

// fixedConfig serves one config to every lane.
func fixedConfig(cfg *apitypes.AgentConfig) agent.AgentConfigSource {
	return func(ctx context.Context, agentID string) (*apitypes.AgentConfig, error) {
		return cfg, nil
	}
}

func TestRunLeadsModelCallWithPersona(t *testing.T) {
	cfg := &apitypes.AgentConfig{
		AgentEditableFields: apitypes.AgentEditableFields{
			Soul:                  &apitypes.SoulConfig{Personality: "You are warm.", Identity: "A research companion."},
			OperatingInstructions: textPtr("house rules"),
			UserContext:           textPtr("Lives in Lyon."),
			ToolsContext:          textPtr("Prefer search."),
		},
	}
	d := stackLLM(t, modeldouble.Say("hello from the model"))
	b := newStackBackend(t)
	entry := registerLLM(t, b, d, apitypes.ProviderProtocolOpenAIResponses, "sk-openai")
	mgr := llmManager(t, b, d, &agent.UserAgentManagerOptions{GetAgentConfig: fixedConfig(cfg)})

	c, sc := wsPair(t)
	_, err := admitItem(t, mgr, "agent-persona", "conn-1", sc, "hi", &entry, "")
	require.NoError(t, err)
	_, p := readUntilMessage(t, c)
	require.Equal(t, "hello from the model", p.Content)

	// The generation call only: registration's listing probe is
	// control-plane traffic, not a recorded model call.
	calls := d.Calls()
	require.NotEmpty(t, calls)
	require.NotEmpty(t, calls[0].Input)
	require.Equal(t, schema.AgenticRoleTypeSystem, calls[0].Input[0].Role)
	require.Equal(t, agent.BuildSystemPrompt(cfg), modelInputText(calls[0].Input[0]))
	require.GreaterOrEqual(t, len(calls[0].Input), 2)
	require.Equal(t, schema.AgenticRoleTypeUser, calls[0].Input[1].Role)
}

func TestRunConfigFetchFailureStillAnswers(t *testing.T) {
	d := stackLLM(t, modeldouble.Say("still answering"))
	b := newStackBackend(t)
	entry := registerLLM(t, b, d, apitypes.ProviderProtocolOpenAIResponses, "sk-openai")
	mgr := llmManager(t, b, d, &agent.UserAgentManagerOptions{
		GetAgentConfig: func(ctx context.Context, agentID string) (*apitypes.AgentConfig, error) {
			return nil, errors.New("db down")
		},
	})

	c, sc := wsPair(t)
	_, err := admitItem(t, mgr, "agent-persona-less", "conn-1", sc, "hi", &entry, "")
	require.NoError(t, err)

	_, p := readUntilMessage(t, c)
	require.Equal(t, "still answering", p.Content)

	// Persona-less but never rule-less: the system message is the
	// notices section alone, exactly what an empty agent config builds.
	calls := d.Calls()
	require.NotEmpty(t, calls)
	require.GreaterOrEqual(t, len(calls[0].Input), 2)
	require.Equal(t, schema.AgenticRoleTypeSystem, calls[0].Input[0].Role)
	require.Equal(t, agent.BuildSystemPrompt(nil), modelInputText(calls[0].Input[0]))
	require.Equal(t, schema.AgenticRoleTypeUser, calls[0].Input[1].Role)
}

// The Anthropic twin of the persona pin: the same config over a
// Messages-protocol stack — the persona rides one leading system
// message, and the messages start at the user turn.
func TestRunLeadsModelCallWithPersonaAnthropic(t *testing.T) {
	cfg := &apitypes.AgentConfig{
		AgentEditableFields: apitypes.AgentEditableFields{
			Soul:                  &apitypes.SoulConfig{Personality: "You are warm.", Identity: "A research companion."},
			OperatingInstructions: textPtr("house rules"),
			UserContext:           textPtr("Lives in Lyon."),
			ToolsContext:          textPtr("Prefer search."),
		},
	}
	d := anthropicLLM(t, modeldouble.Say("anthropic answer"))
	b := newStackBackend(t)
	entry := registerLLM(t, b, d, apitypes.ProviderProtocolAnthropic, "sk-anthropic")
	mgr := llmManager(t, b, d, &agent.UserAgentManagerOptions{GetAgentConfig: fixedConfig(cfg)})

	c, sc := wsPair(t)

	_, err := admitItem(t, mgr, "agent-persona-claude", "conn-1", sc, "hi", &entry, "")
	require.NoError(t, err)

	_, p := readUntilMessage(t, c)
	require.Equal(t, "anthropic answer", p.Content)

	calls := d.Calls()
	require.NotEmpty(t, calls)
	require.NotEmpty(t, calls[0].Input)
	require.Equal(t, schema.AgenticRoleTypeSystem, calls[0].Input[0].Role)
	require.Equal(t, agent.BuildSystemPrompt(cfg), modelInputText(calls[0].Input[0]))
	require.GreaterOrEqual(t, len(calls[0].Input), 2)
	require.Equal(t, schema.AgenticRoleTypeUser, calls[0].Input[1].Role)
	systems := 0
	for _, m := range calls[0].Input {
		if m.Role == schema.AgenticRoleTypeSystem {
			systems++
		}
	}
	require.Equal(t, 1, systems, "the persona rides one leading system message")
}

// The MCP section joins the instruction the pre-run measurement reads;
// the run carries it once without appending it again.
func TestRunCarriesMcpServersSectionOnce(t *testing.T) {
	cfg := &apitypes.AgentConfig{
		AgentEditableFields: apitypes.AgentEditableFields{
			Soul: &apitypes.SoulConfig{Personality: "You are warm."},
		},
	}
	servers := []backend.RunServer{{
		ID: "gh", Name: "GitHub MCP", Prefix: "GitHub_MCP", Instructions: "Use issues.",
	}}
	d := stackLLM(t, modeldouble.Say("hi"))
	b := newStackBackend(t)
	entry := registerLLM(t, b, d, apitypes.ProviderProtocolOpenAIResponses, "sk-test")
	mgr := llmManager(t, b, d, &agent.UserAgentManagerOptions{
		GetAgentConfig: fixedConfig(cfg),
		Tools: func(context.Context, string, string, bool) (backend.RunTools, error) {
			return backend.RunTools{Servers: servers}, nil
		},
	})

	c, sc := wsPair(t)
	submitStackEntry(t, mgr, "agent-mcp-once", "conn-1", sc, "hi", &entry)
	_, p := readUntilMessage(t, c)
	require.Equal(t, "hi", p.Content)

	calls := d.Calls()
	require.NotEmpty(t, calls)
	require.NotEmpty(t, calls[0].Input)
	content := callSystemText(calls[0])
	want := agent.BuildSystemPrompt(cfg) + "\n\n" + agent.McpServersSection(servers)
	require.Equal(t, want, content)
	require.Equal(t, 1, strings.Count(content, "## Attached MCP Servers"))
}
