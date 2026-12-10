package agent_test

// Run persona pins: the worker fetches the agent's config each run
// and leads the model call with the built system prompt, and a failed
// fetch fails open — the run continues, persona-less.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/radch-ai/ava/backend"
	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/gateway/internal/agent"
	"github.com/radch-ai/ava/utils/testprovider"
	"github.com/radch-ai/ava/utils/testprovider/testprovidertest"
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
	sess := testprovidertest.Session(t, testprovider.TextStream("resp", "final_answer", "hello from the model"))
	b := newStackBackend(t)
	entry := registerProvider(t, b, sess, apitypes.ProviderProtocolOpenAI, "sk-openai")
	mgr := stackManager(t, b, &agent.UserAgentManagerOptions{GetAgentConfig: fixedConfig(cfg)})

	c, sc := wsPair(t)
	_, err := admitItem(t, mgr, "agent-persona", "conn-1", sc, "hi", &entry, "")
	require.NoError(t, err)
	_, p := readUntilMessage(t, c)
	require.Equal(t, "hello from the model", p.Content)

	// The generation request only: registration's listing probe is
	// recorded control-plane traffic, not a model call.
	posts := stackRequests(t, sess, http.MethodPost, "/responses")
	require.NotEmpty(t, posts)
	var req responsesRequest
	require.NoError(t, json.Unmarshal([]byte(posts[0].Body), &req))
	require.NotEmpty(t, req.Input)
	require.Equal(t, "system", req.Input[0].Role)
	require.Equal(t, agent.BuildSystemPrompt(cfg), contentText(t, req.Input[0].Content))
	require.GreaterOrEqual(t, len(req.Input), 2)
	require.Equal(t, "user", req.Input[1].Role)
}

func TestRunConfigFetchFailureStillAnswers(t *testing.T) {
	sess := testprovidertest.Session(t, testprovider.TextStream("resp", "final_answer", "still answering"))
	b := newStackBackend(t)
	entry := registerProvider(t, b, sess, apitypes.ProviderProtocolOpenAI, "sk-openai")
	mgr := stackManager(t, b, &agent.UserAgentManagerOptions{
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
	posts := stackRequests(t, sess, http.MethodPost, "/responses")
	require.NotEmpty(t, posts)
	var req responsesRequest
	require.NoError(t, json.Unmarshal([]byte(posts[0].Body), &req))
	require.GreaterOrEqual(t, len(req.Input), 2)
	require.Equal(t, "system", req.Input[0].Role)
	require.Equal(t, agent.BuildSystemPrompt(nil), contentText(t, req.Input[0].Content))
	require.Equal(t, "user", req.Input[1].Role)
}

// claudePersonaRequest is the Messages request shape the persona twin
// reads: the hoisted system blocks and each message's role.
type claudePersonaRequest struct {
	System []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"system"`
	Messages []struct {
		Role string `json:"role"`
	} `json:"messages"`
}

// The Anthropic twin of the persona pin: the same config over a
// Messages-protocol stack — the persona hoists to the top-level system
// field exactly once, and the messages start at the user turn with no
// in-band system copy.
func TestRunLeadsModelCallWithPersonaAnthropic(t *testing.T) {
	cfg := &apitypes.AgentConfig{
		AgentEditableFields: apitypes.AgentEditableFields{
			Soul:                  &apitypes.SoulConfig{Personality: "You are warm.", Identity: "A research companion."},
			OperatingInstructions: textPtr("house rules"),
			UserContext:           textPtr("Lives in Lyon."),
			ToolsContext:          textPtr("Prefer search."),
		},
	}
	sess := anthropicSession(t, testprovider.ClaudeTextStream("resp-a1", "anthropic answer"))
	b := newStackBackend(t)
	entry := registerProvider(t, b, sess, apitypes.ProviderProtocolAnthropic, "sk-anthropic")
	mgr := stackManager(t, b, &agent.UserAgentManagerOptions{GetAgentConfig: fixedConfig(cfg)})

	c, sc := wsPair(t)

	_, err := admitItem(t, mgr, "agent-persona-claude", "conn-1", sc, "hi", &entry, "")
	require.NoError(t, err)

	_, p := readUntilMessage(t, c)
	require.Equal(t, "anthropic answer", p.Content)

	posts := stackRequests(t, sess, http.MethodPost, "/v1/messages")
	require.NotEmpty(t, posts)
	var req claudePersonaRequest
	require.NoError(t, json.Unmarshal([]byte(posts[0].Body), &req))
	require.Len(t, req.System, 1, "the persona rides the top-level system exactly once")
	require.Equal(t, agent.BuildSystemPrompt(cfg), req.System[0].Text)
	require.NotEmpty(t, req.Messages)
	require.Equal(t, "user", req.Messages[0].Role)
	for _, m := range req.Messages {
		require.NotEqual(t, "system", m.Role, "no in-band system copy may ride the messages")
	}
}

// The fresh run path — no checker handoff — appends the MCP section to
// the persona after tools resolve: one persona, one section.
func TestRunAppendsMcpServersSection(t *testing.T) {
	cfg := &apitypes.AgentConfig{
		AgentEditableFields: apitypes.AgentEditableFields{
			Soul: &apitypes.SoulConfig{Personality: "You are warm."},
		},
	}
	servers := []backend.RunServer{{
		ID: "gh", Name: "GitHub MCP", Prefix: "GitHub_MCP", Instructions: "Use issues.",
	}}
	sess := testprovidertest.Session(t, testprovider.TextStream("resp", "final_answer", "hi"))
	b := newStackBackend(t)
	entry := registerProvider(t, b, sess, apitypes.ProviderProtocolOpenAI, "sk-test")
	mgr := stackManager(t, b, &agent.UserAgentManagerOptions{
		GetAgentConfig: fixedConfig(cfg),
		ResolveModel:   failFirstStackResolver(b.runs),
		Tools: func(context.Context, string) (backend.RunTools, error) {
			return backend.RunTools{Servers: servers}, nil
		},
	})

	c, sc := wsPair(t)
	submitStackEntry(t, mgr, "agent-mcpsection", "conn-1", sc, "hi", &entry)
	_, p := readUntilMessage(t, c)
	require.Equal(t, "hi", p.Content)

	reqs := stackRecorded(t, sess)
	require.NotEmpty(t, reqs)
	require.NotEmpty(t, reqs[0].Input)
	require.Equal(t, "system", reqs[0].Input[0].Role)
	want := agent.BuildSystemPrompt(cfg) + "\n\n" + agent.McpServersSection(servers)
	require.Equal(t, want, contentText(t, reqs[0].Input[0].Content))
}

// The checker's handoff already carries the section it measured; the
// run must not append it a second time.
func TestPrePromptHandoffCarriesTheSectionOnce(t *testing.T) {
	cfg := &apitypes.AgentConfig{
		AgentEditableFields: apitypes.AgentEditableFields{
			Soul: &apitypes.SoulConfig{Personality: "You are warm."},
		},
	}
	servers := []backend.RunServer{{
		ID: "gh", Name: "GitHub MCP", Prefix: "GitHub_MCP", Instructions: "Use issues.",
	}}
	sess := testprovidertest.Session(t, testprovider.TextStream("resp", "final_answer", "hi"))
	b := newStackBackend(t)
	entry := registerProvider(t, b, sess, apitypes.ProviderProtocolOpenAI, "sk-test")
	mgr := stackManager(t, b, &agent.UserAgentManagerOptions{
		GetAgentConfig: fixedConfig(cfg),
		Tools: func(context.Context, string) (backend.RunTools, error) {
			return backend.RunTools{Servers: servers}, nil
		},
	})

	c, sc := wsPair(t)
	submitStackEntry(t, mgr, "agent-mcp-once", "conn-1", sc, "hi", &entry)
	_, p := readUntilMessage(t, c)
	require.Equal(t, "hi", p.Content)

	reqs := stackRecorded(t, sess)
	require.NotEmpty(t, reqs)
	require.NotEmpty(t, reqs[0].Input)
	content := contentText(t, reqs[0].Input[0].Content)
	want := agent.BuildSystemPrompt(cfg) + "\n\n" + agent.McpServersSection(servers)
	require.Equal(t, want, content)
	require.Equal(t, 1, strings.Count(content, "## Attached MCP Servers"))
}
