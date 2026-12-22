package backend

// The parent run's subagent surface: what a parent advertises —
// metadata only, read once per run — and what one child run is built
// from, resolved lazily on first use. Nothing here reads or combines a
// caller's settings with the subagent's: the boundary between them is
// the assigned request and the returned report.

import (
	"context"
	"errors"
	"fmt"

	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/backend/internal/subagentconfig"
)

// ErrUnknownSubagent names a subagent configuration no row records.
var ErrUnknownSubagent = errors.New("subagent not found")

// SubagentRef is one subagent as a parent run advertises it: its
// immutable id, display name, and the caller-facing routing text.
// Metadata only — the instruction body, model, and tools are not read
// here.
type SubagentRef struct {
	ID          string
	Name        string
	Description string
}

// SubagentRuntime is everything a child run is built from, resolved
// once per subagent per parent run: the editable prompt fields, the
// effective model, and the admitted tool set. Identity (id and display
// name) comes from the run's advertisement set (SubagentRef).
type SubagentRuntime struct {
	Config *apitypes.SubagentConfigWithIdentity
	Model  ResolvedModel
	Tools  RunTools
}

// EnabledSubagents lists the subagents an agent may call, in creation
// order: the parent run's advertisement set.
func (s *RunService) EnabledSubagents(ctx context.Context, agentID string) ([]SubagentRef, error) {
	rows, err := s.queries.ListEnabledAgentSubagents(ctx, agentID)
	if err != nil {
		return nil, fmt.Errorf("list enabled subagents for %q: %w", agentID, err)
	}
	refs := make([]SubagentRef, len(rows))
	for i, row := range rows {
		refs[i] = SubagentRef{ID: row.ID, Name: row.Name, Description: row.CallingAgentDescription}
	}
	return refs, nil
}

// SubagentRuntime resolves a subagent's run inputs. inherited is the
// invoking agent's model selection for this run, used when the
// subagent stores no override; nil with no override is an error —
// inheritance never falls back to the app-wide default behind the
// caller's back. An explicit override that cannot resolve fails the
// same way, never silently inheriting instead.
func (s *RunService) SubagentRuntime(ctx context.Context, subagentID string, inherited *apitypes.ModelEntry) (SubagentRuntime, error) {
	bundle, found, err := subagentconfig.Load(ctx, s.queries, subagentID)
	if err != nil {
		return SubagentRuntime{}, fmt.Errorf("subagent %q: %w", subagentID, err)
	}
	if !found {
		return SubagentRuntime{}, fmt.Errorf("subagent %q: %w", subagentID, ErrUnknownSubagent)
	}
	entry := inherited
	if bundle.Model != nil {
		entry = bundle.Model
	}
	if entry == nil {
		return SubagentRuntime{}, fmt.Errorf("subagent %q: no model override and no invoking model to inherit", subagentID)
	}
	model, err := s.ResolveModel(ctx, entry)
	if err != nil {
		return SubagentRuntime{}, fmt.Errorf("subagent %q: %w", subagentID, err)
	}
	tools, err := s.SubagentTools(ctx, subagentID)
	if err != nil {
		return SubagentRuntime{}, err
	}
	return SubagentRuntime{
		Config: &bundle,
		Model:  model,
		Tools:  tools,
	}, nil
}
