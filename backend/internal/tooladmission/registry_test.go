package tooladmission

// Cancellation-registry tests: an agent and a subagent may share a
// textual id, but owner-local withdrawal must only reach its own
// registered calls.

import (
	"context"
	"testing"
)

func TestCancelRegistrySeparatesOwnerNamespaces(t *testing.T) {
	registry := NewCancelRegistry()

	agentCtx, cancelAgent := context.WithCancel(context.Background())
	defer cancelAgent()
	subagentCtx, cancelSubagent := context.WithCancel(context.Background())
	defer cancelSubagent()

	registry.Register(agentOwnerKey("research"), "gh", "gh:search", cancelAgent)
	registry.Register(subagentOwnerKey("research"), "gh", "gh:search", cancelSubagent)

	if got := registry.CancelAgentTool("research", "gh", "gh:search"); got != 1 {
		t.Fatalf("agent cancel = %d, want 1", got)
	}
	if agentCtx.Err() == nil {
		t.Fatal("agent call not cancelled")
	}
	if subagentCtx.Err() != nil {
		t.Fatal("agent withdrawal cancelled the subagent's call")
	}

	if got := registry.CancelSubagentTool("research", "gh", "gh:search"); got != 1 {
		t.Fatalf("subagent cancel = %d, want 1", got)
	}
	if subagentCtx.Err() == nil {
		t.Fatal("subagent call not cancelled")
	}
}

func TestCancelRegistrySubagentServerScope(t *testing.T) {
	registry := NewCancelRegistry()
	agentCtx, cancelAgent := context.WithCancel(context.Background())
	defer cancelAgent()
	subagentCtx, cancelSubagent := context.WithCancel(context.Background())
	defer cancelSubagent()

	registry.Register(agentOwnerKey("research"), "gh", "gh:search", cancelAgent)
	registry.Register(subagentOwnerKey("research"), "gh", "gh:search", cancelSubagent)

	if got := registry.CancelSubagentServer("research", "gh"); got != 1 {
		t.Fatalf("subagent server cancel = %d, want 1", got)
	}
	if subagentCtx.Err() == nil {
		t.Fatal("subagent server withdrawal left its call live")
	}
	if agentCtx.Err() != nil {
		t.Fatal("subagent server withdrawal cancelled the agent's call")
	}
}

// Global withdrawal still reaches both namespaces; unregister removes
// only its own handle.
func TestCancelRegistryGlobalAndUnregister(t *testing.T) {
	registry := NewCancelRegistry()
	agentCtx, cancelAgent := context.WithCancel(context.Background())
	defer cancelAgent()
	subagentCtx, cancelSubagent := context.WithCancel(context.Background())
	defer cancelSubagent()
	unregister := registry.Register(agentOwnerKey("research"), "", "ddg", cancelAgent)
	registry.Register(subagentOwnerKey("research"), "", "ddg", cancelSubagent)

	unregister()
	unregister() // double defer is safe

	if got := registry.CancelTool("", "ddg"); got != 1 {
		t.Fatalf("global cancel = %d, want the subagent's only", got)
	}
	if agentCtx.Err() != nil {
		t.Fatal("unregistered call was cancelled")
	}
	if subagentCtx.Err() == nil {
		t.Fatal("global withdrawal missed the subagent's call")
	}
}

// A global withdrawal is owner-agnostic: the same catalog tool (or
// server) registered under both owner namespaces is cancelled together.
func TestCancelRegistryGlobalReachesBothOwners(t *testing.T) {
	registry := NewCancelRegistry()
	newPair := func(serverID, toolID string) (agent, subagent context.Context) {
		t.Helper()
		agent, cancelAgent := context.WithCancel(context.Background())
		t.Cleanup(cancelAgent)
		subagent, cancelSubagent := context.WithCancel(context.Background())
		t.Cleanup(cancelSubagent)
		registry.Register(agentOwnerKey("research"), serverID, toolID, cancelAgent)
		registry.Register(subagentOwnerKey("research"), serverID, toolID, cancelSubagent)
		return agent, subagent
	}

	agentCtx, subagentCtx := newPair("gh", "gh:search")
	if got := registry.CancelTool("gh", "gh:search"); got != 2 {
		t.Fatalf("global tool cancel = %d, want both owners' calls", got)
	}
	if agentCtx.Err() == nil || subagentCtx.Err() == nil {
		t.Fatalf("global tool cancel left a call live: agent %v subagent %v", agentCtx.Err(), subagentCtx.Err())
	}

	agentCtx, subagentCtx = newPair("notes", "notes:fetch")
	if got := registry.CancelServer("notes"); got != 2 {
		t.Fatalf("global server cancel = %d, want both owners' calls", got)
	}
	if agentCtx.Err() == nil || subagentCtx.Err() == nil {
		t.Fatalf("global server cancel left a call live: agent %v subagent %v", agentCtx.Err(), subagentCtx.Err())
	}
}

// A cancel function may unregister its own call: cancellation runs
// outside the registry lock, so the reentrant lock cannot deadlock.
func TestCancelRegistryReentrantUnregister(t *testing.T) {
	registry := NewCancelRegistry()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var unregister func()
	unregister = registry.Register(subagentOwnerKey("research"), "gh", "gh:search", func() {
		cancel()
		unregister()
	})

	if got := registry.CancelSubagentTool("research", "gh", "gh:search"); got != 1 {
		t.Fatalf("cancel = %d, want 1", got)
	}
	if ctx.Err() == nil {
		t.Fatal("call not cancelled")
	}
	if registry.Len() != 0 {
		t.Fatalf("registered calls after the reentrant unregister = %d, want 0", registry.Len())
	}
}
