package agent

import (
	"context"
	"errors"

	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/compose"
	"github.com/cloudwego/eino/schema"
)

// maxTurnsPerRun bounds one run's model calls. Eino's default is 20
// and it has no unlimited setting (zero falls back to 20), so the bound is
// raised here instead of removed: it is the runaway guard, not a limit on
// useful work.
const maxTurnsPerRun = 100

// buildEinoAgent wraps the provider bridge in the typed agent runtime —
// the one builder both entrypoints use: the user lane and the child
// entry (subagent_child.go). The instruction carries the agent's persona
// as the system prompt; an empty one runs the submitted content alone.
// Non-empty tools arm the ReAct loop; an empty list rides the plain
// answer path. A call to a tool the run does not offer goes to
// unknownTool instead of failing the run. Handlers ride the native
// model/tool lifecycle — the run recorder's assistant-group capture
// runs before tool dispatch.
func buildEinoAgent(ctx context.Context, agentID, instruction string, bridge model.BaseModel[*schema.AgenticMessage], tools []tool.BaseTool, unknownTool func(ctx context.Context, name, input string) (string, error), handlers []adk.TypedChatModelAgentMiddleware[*schema.AgenticMessage]) (*adk.TypedChatModelAgent[*schema.AgenticMessage], error) {
	if agentID == "" {
		return nil, errors.New("agentID cannot be empty")
	}
	if bridge == nil {
		return nil, errors.New("model bridge cannot be nil")
	}
	if tools == nil {
		tools = []tool.BaseTool{}
	}
	return adk.NewTypedChatModelAgent(ctx, &adk.TypedChatModelAgentConfig[*schema.AgenticMessage]{
		Name:          agentID,
		Instruction:   instruction,
		MaxIterations: maxTurnsPerRun,
		Model:         bridge,
		Handlers:      handlers,
		ToolsConfig: adk.ToolsConfig{
			ToolsNodeConfig: compose.ToolsNodeConfig{
				Tools:               tools,
				UnknownToolsHandler: unknownTool,
			},
		},
	})
}

// buildEinoRunner creates a run's runner with streaming on: the answer
// arrives as an agentic message stream — the lane relays it chunk by
// chunk, the child entry materializes it at settlement.
func buildEinoRunner(ctx context.Context, agent *adk.TypedChatModelAgent[*schema.AgenticMessage]) (*adk.TypedRunner[*schema.AgenticMessage], error) {
	if agent == nil {
		return nil, errors.New("agent cannot be nil")
	}
	return adk.NewTypedRunner(adk.TypedRunnerConfig[*schema.AgenticMessage]{
		Agent:           agent,
		EnableStreaming: true,
	}), nil
}
