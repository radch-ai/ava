package agent

import (
	"context"
	"errors"

	openaicmp "github.com/cloudwego/eino-ext/components/model/openai"
	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/compose"
	"github.com/cloudwego/eino/schema"

	"github.com/radch-ai/ava/backend"
)

// createChatModel connects an OpenAI-compatible chat model to the
// endpoint a run was resolved to.
func createChatModel(ctx context.Context, cfg backend.ResolvedModel) (model.ToolCallingChatModel, error) {
	if cfg.BaseURL == "" {
		return nil, errors.New("base URL cannot be empty")
	}
	if cfg.APIKey == "" {
		return nil, errors.New("API key cannot be empty")
	}
	if cfg.Model == "" {
		return nil, errors.New("model cannot be empty")
	}
	return openaicmp.NewChatModel(ctx, &openaicmp.ChatModelConfig{
		BaseURL: cfg.BaseURL,
		APIKey:  cfg.APIKey,
		Model:   cfg.Model,
	})
}

// maxTurnsPerRun bounds one run's model calls. Eino's default is 20
// and it has no unlimited setting (zero falls back to 20), so the bound is
// raised here instead of removed: it is the runaway guard, not a limit on
// useful work.
const maxTurnsPerRun = 100

// buildEinoAgent wraps a chat model in the agent runtime. The
// instruction carries the agent's persona as the system prompt; an
// empty one runs the submitted content alone. Non-empty tools arm
// the ReAct loop; an empty list rides the plain answer path. Handlers
// ride the native model/tool lifecycle — the run recorder's
// assistant-group capture runs before tool dispatch.
func buildEinoAgent(ctx context.Context, agentID, instruction string, chatModel model.ToolCallingChatModel, tools []tool.BaseTool, handlers []adk.TypedChatModelAgentMiddleware[*schema.Message]) (*adk.ChatModelAgent, error) {
	if agentID == "" {
		return nil, errors.New("agentID cannot be empty")
	}
	if chatModel == nil {
		return nil, errors.New("chatModel cannot be nil")
	}
	if tools == nil {
		tools = []tool.BaseTool{}
	}
	return adk.NewChatModelAgent(ctx, &adk.ChatModelAgentConfig{
		Name:          agentID,
		Instruction:   instruction,
		MaxIterations: maxTurnsPerRun,
		Model:         chatModel,
		Handlers:      handlers,
		ToolsConfig: adk.ToolsConfig{
			ToolsNodeConfig: compose.ToolsNodeConfig{
				Tools: tools,
			},
		},
	})
}

// buildEinoRunner creates a run's runner with streaming on: the
// answer arrives as a message stream the lane relays chunk by chunk.
func buildEinoRunner(ctx context.Context, agent *adk.ChatModelAgent) (*adk.Runner, error) {
	if agent == nil {
		return nil, errors.New("agent cannot be nil")
	}
	return adk.NewRunner(ctx, adk.RunnerConfig{
		Agent:           agent,
		EnableStreaming: true,
	}), nil
}
