package gateway

// The wiring pin: managerOptions must forward every Config seam. A
// dropped seam detaches a capability the binary bound at boot with no
// compile error — the agent-level suites inject their seams below this
// point, so nothing else catches it.

import (
	"context"
	"reflect"
	"testing"

	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
	"github.com/rs/zerolog"

	"github.com/radch-ai/ava/backend"
	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/gateway/internal/agent"
)

func TestManagerOptionsForwardsEverySeam(t *testing.T) {
	var (
		resolve = func(context.Context, *apitypes.ModelEntry) (backend.ResolvedModel, error) {
			return backend.ResolvedModel{}, nil
		}
		cfgSrc = func(context.Context, string) (*apitypes.AgentConfig, error) { return nil, nil }
		tools  = func(context.Context, string, string, bool) (backend.RunTools, error) {
			return backend.RunTools{}, nil
		}
		threadID  = func(context.Context, string) (string, error) { return "", nil }
		thread    = func(context.Context, string, string) (backend.AgentThread, error) { return backend.AgentThread{}, nil }
		subagents = func(context.Context, string) ([]backend.SubagentRef, error) { return nil, nil }
		runtime   = func(context.Context, string, *apitypes.ModelEntry) (backend.SubagentRuntime, error) {
			return backend.SubagentRuntime{}, nil
		}
		tasks   agent.TaskStore        = &backend.RunService{}
		journal agent.LifecycleJournal = &backend.RunService{}
		memory  agent.MemorySeam       = &backend.RunService{}
	)
	cfg := &Config{
		ResolveModel:        resolve,
		Journal:             journal,
		GetAgentConfig:      cfgSrc,
		Tools:               tools,
		ActiveThreadID:      threadID,
		GetAgentThread:      thread,
		Memory:              memory,
		Subagents:           subagents,
		SubagentRuntime:     runtime,
		Tasks:               tasks,
		SubagentConcurrency: 5,
	}
	factory := agent.ModelFactory(func(context.Context, backend.ResolvedModel) (model.BaseModel[*schema.AgenticMessage], error) {
		return nil, nil
	})
	opts := managerOptions(cfg, factory)
	funcs := []struct {
		name string
		want any
		got  any
	}{
		{"ResolveModel", cfg.ResolveModel, opts.ResolveModel},
		{"ModelFactory", factory, opts.ModelFactory},
		{"GetAgentConfig", cfg.GetAgentConfig, opts.GetAgentConfig},
		{"Tools", cfg.Tools, opts.Tools},
		{"ActiveThreadID", cfg.ActiveThreadID, opts.ActiveThreadID},
		{"GetAgentThread", cfg.GetAgentThread, opts.GetAgentThread},
		{"Subagents", cfg.Subagents, opts.Subagents},
		{"SubagentRuntime", cfg.SubagentRuntime, opts.SubagentRuntime},
	}
	for _, f := range funcs {
		if reflect.ValueOf(f.want).Pointer() != reflect.ValueOf(f.got).Pointer() {
			t.Errorf("%s was not forwarded to the manager options", f.name)
		}
	}
	if opts.Journal != cfg.Journal {
		t.Error("Journal was not forwarded to the manager options")
	}
	if opts.Memory != cfg.Memory {
		t.Error("Memory was not forwarded to the manager options")
	}
	if opts.Tasks != cfg.Tasks {
		t.Error("Tasks was not forwarded to the manager options")
	}
	if opts.SubagentConcurrency != cfg.SubagentConcurrency {
		t.Errorf("SubagentConcurrency = %d, want %d forwarded from the config", opts.SubagentConcurrency, cfg.SubagentConcurrency)
	}

	// And New consumes the same literal: a gateway built from this
	// config wires the seam through, not just the struct.
	if _, err := New(cfg, zerolog.Nop()); err != nil {
		t.Fatalf("New: %v", err)
	}
}
