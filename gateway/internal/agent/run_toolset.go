package agent

// The parent run's tool set: the agent's resolved tools plus the one
// task entry when at least one subagent is enabled. Registration reads
// ids, names, and descriptions only; a subagent's full setup resolves
// on its first use (subagent_child.go). The entry rides the same
// capture wrapper and the same context accounting as every other tool,
// and the whole set dies with the run.

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"
	"github.com/rs/zerolog"

	"github.com/radch-ai/ava/backend"
	"github.com/radch-ai/ava/backend/apitypes"
)

// subagentToolset is one parent run's task entries with the per-run
// setup cache they resolve through. The task sink's parent link and the
// inherited model selection are bound once the run's item and model are
// known, before the model runs.
type subagentToolset struct {
	refs   []backend.SubagentRef
	cache  *setupCache
	tasks  TaskStore
	reg    *taskRegistry
	logger zerolog.Logger

	mu        sync.Mutex
	parent    backend.SubagentTaskParent
	inherited *apitypes.ModelEntry
	bound     bool
}

// bind records the parent run's identity and model selection: every
// task this run starts links to them, and a subagent with no model
// override inherits the selection.
func (t *subagentToolset) bind(parent backend.SubagentTaskParent, inherited *apitypes.ModelEntry) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.parent, t.inherited, t.bound = parent, inherited, true
}

func (t *subagentToolset) boundParent() (backend.SubagentTaskParent, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.bound {
		return backend.SubagentTaskParent{}, errors.New("the parent run has not bound its subagent entries")
	}
	return t.parent, nil
}

func (t *subagentToolset) inheritedLocked() *apitypes.ModelEntry {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.inherited
}

// byName finds the enabled subagent its display name identifies.
func (t *subagentToolset) byName(name string) (backend.SubagentRef, bool) {
	for _, ref := range t.refs {
		if ref.Name == name {
			return ref, true
		}
	}
	return backend.SubagentRef{}, false
}

// byID finds the enabled subagent by its immutable id.
func (t *subagentToolset) byID(id string) (backend.SubagentRef, bool) {
	for _, ref := range t.refs {
		if ref.ID == id {
			return ref, true
		}
	}
	return backend.SubagentRef{}, false
}

// resolveRunToolset assembles the run's tool set: the agent's resolved
// tools plus the shared task entries when at least one subagent is
// enabled. A new entry whose name collides with an advertised tool is
// a visible setup failure — it must never shadow another tool. With no
// subagent seam or no enabled subagent the set is the agent's own,
// unchanged.
func (a *UserAgent) resolveRunToolset(ctx context.Context, agentID, trigger string, memoryEnabled bool) (backend.RunTools, *subagentToolset, error) {
	var base backend.RunTools
	if a.tools != nil {
		resolved, err := a.tools(ctx, agentID, trigger, memoryEnabled)
		if err != nil {
			return base, nil, err
		}
		base = resolved
	}
	if a.subagents == nil {
		return base, nil, nil
	}
	refs, err := a.subagents(ctx, agentID)
	if err != nil {
		return base, nil, err
	}
	if len(refs) == 0 {
		return base, nil, nil
	}
	if a.subagentRuntime == nil || a.tasks == nil || a.registry == nil {
		return base, nil, errors.New("subagents are enabled but the lane has no subagent runtime, task store or registry")
	}
	set := &subagentToolset{
		refs: refs, cache: newSetupCache(a.subagentRuntime, a.modelFactory), tasks: a.tasks, reg: a.registry,
		logger: a.logger,
	}
	impls := make([]tool.InvokableTool, 0, len(base.Impls)+1)
	infos := make([]*schema.ToolInfo, 0, len(base.Infos)+1)
	impls = append(impls, base.Impls...)
	infos = append(infos, base.Infos...)
	names := make(map[string]struct{}, len(base.Infos))
	for _, info := range base.Infos {
		names[info.Name] = struct{}{}
	}
	// One task entry is advertised for the whole team — the subagent is
	// an argument, not a tool name — and only when at least one subagent
	// is enabled.
	entry := &taskTool{set: set, info: taskInfo(refs), waitCap: a.waitCap}
	info, err := entry.Info(ctx)
	if err != nil {
		return base, nil, err
	}
	if _, dup := names[info.Name]; dup {
		return base, nil, fmt.Errorf("tool %q collides with an advertised tool name", info.Name)
	}
	impls = append(impls, entry)
	infos = append(infos, info)
	return backend.RunTools{Impls: impls, Infos: infos, Scrubber: base.Scrubber, Servers: base.Servers}, set, nil
}

// enabledSubagentIDs names the subagents enabled for this run: the
// scope the task read action lists and admits by id.
func (t *subagentToolset) enabledSubagentIDs() []string {
	ids := make([]string, 0, len(t.refs))
	for _, ref := range t.refs {
		ids = append(ids, ref.ID)
	}
	return ids
}
