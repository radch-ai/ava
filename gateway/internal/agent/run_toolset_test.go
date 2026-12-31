package agent

// The parent turn's tool set: the shared task entries are registered
// from metadata alone, ride beside the agent's tools under one budget,
// never shadow an advertised tool, and resolve nothing until first use.

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"

	"github.com/radch-ai/ava/backend"
	"github.com/radch-ai/ava/backend/apitypes"
)

// fakeTaskStore is an in-memory TaskStore: it accepts the host's id and
// every later write, and answers the inspection read from fixed fields.
type fakeTaskStore struct {
	ownerSubagent string
}

func (s *fakeTaskStore) GetSubagentTaskOwner(_ context.Context, taskID, _ string) (string, error) {
	if s.ownerSubagent == "" {
		return "", errors.New(`subagent task "` + taskID + `": subagent task not found`)
	}
	return s.ownerSubagent, nil
}

func (s *fakeTaskStore) InspectSubagentTask(_ context.Context, taskID, _, _ string,
	_ backend.SubagentTaskWindow) (*backend.SubagentTaskInspection, error) {
	return &backend.SubagentTaskInspection{TaskID: taskID}, nil
}

func (s *fakeTaskStore) StartSubagentTask(_ context.Context, taskID string, _ backend.SubagentTaskParent,
	_, _ string) (*backend.SubagentTask, error) {
	return &backend.SubagentTask{TaskID: taskID, RunID: 1}, nil
}

func (s *fakeTaskStore) StartNextSubagentTaskTurn(_ context.Context, taskID string, _ backend.SubagentTaskParent,
	_, _ string) (*backend.SubagentTask, error) {
	return &backend.SubagentTask{TaskID: taskID, RunID: 2}, nil
}

func (s *fakeTaskStore) EnqueueSubagentTaskPrompt(context.Context, string, backend.SubagentTaskParent, string, string) error {
	return nil
}

func (s *fakeTaskStore) ListSubagentTaskPrompts(context.Context, string, string, string) ([]backend.SubagentTaskPrompt, error) {
	return nil, nil
}

func (s *fakeTaskStore) DrainSubagentTaskPrompts(context.Context, backend.SubagentTask) ([]backend.SubagentTaskPrompt, error) {
	return nil, nil
}

func (s *fakeTaskStore) LookupSubagentTask(_ context.Context, taskID, _ string) (backend.SubagentTaskStatus, error) {
	if s.ownerSubagent == "" {
		return backend.SubagentTaskStatus{}, errors.New(`subagent task "` + taskID + `": subagent task not found`)
	}
	return backend.SubagentTaskStatus{
		SubagentID: s.ownerSubagent, Latest: backend.SubagentTaskLatest{Status: "running"},
	}, nil
}

func (s *fakeTaskStore) CheckSubagentTaskAccess(context.Context, string, string, string) error {
	if s.ownerSubagent == "" {
		return errors.New("subagent task not found")
	}
	return nil
}

func (s *fakeTaskStore) GetSubagentTaskThread(context.Context, string, string, string) (backend.AgentThread, error) {
	return backend.AgentThread{}, nil
}

func (s *fakeTaskStore) SubagentTaskRunByParentInvocation(context.Context, string, string, string, string) (backend.SubagentTask, bool, error) {
	return backend.SubagentTask{}, false, nil
}

func (s *fakeTaskStore) AppendSubagentTaskMessages(context.Context, backend.SubagentTask, []backend.ThreadMessageDraft) error {
	return nil
}

func (s *fakeTaskStore) RecordSubagentTaskToolStarted(context.Context, backend.SubagentTask, string, string, string, string) error {
	return nil
}

func (s *fakeTaskStore) RecordSubagentTaskToolFinished(context.Context, backend.SubagentTask, string, string, *string) error {
	return nil
}

func (s *fakeTaskStore) EndSubagentTaskRun(context.Context, backend.SubagentTask, string, []backend.ThreadMessageDraft) error {
	return nil
}

func (s *fakeTaskStore) StopSubagentTaskRun(context.Context, backend.SubagentTask, string) error {
	return nil
}

func (s *fakeTaskStore) PendingSubagentTaskResults(context.Context) ([]backend.SubagentTaskResult, error) {
	return nil, nil
}

func (s *fakeTaskStore) RotateSubagentTaskThread(context.Context, backend.SubagentTask, string, backend.MidRunRetainMode) error {
	return nil
}

// namedTool is an invokable that only advertises a name.
type namedTool struct{ name string }

func (n namedTool) Info(context.Context) (*schema.ToolInfo, error) {
	return &schema.ToolInfo{Name: n.name, Desc: "test tool"}, nil
}

func (n namedTool) InvokableRun(context.Context, string, ...tool.Option) (string, error) {
	return "ok", nil
}

// toolsetLane builds a lane with the given base tools and subagent
// advertisement, counting runtime resolutions.
type toolsetLane struct {
	lane     *UserAgent
	resolved atomic.Int32
}

func newToolsetLane(t *testing.T, refs []backend.SubagentRef, base ...tool.InvokableTool) *toolsetLane {
	t.Helper()
	l := &toolsetLane{}
	infos := make([]*schema.ToolInfo, 0, len(base))
	for _, impl := range base {
		info, err := impl.Info(context.Background())
		if err != nil {
			t.Fatalf("base tool info: %v", err)
		}
		infos = append(infos, info)
	}
	l.lane = &UserAgent{
		state:  newAgentState("agent-1", context.Background(), &sync.WaitGroup{}, zerolog.Nop()),
		logger: zerolog.Nop(),
		tools: func(context.Context, string, string, bool) (backend.RunTools, error) {
			return backend.RunTools{Impls: base, Infos: infos}, nil
		},
		subagents: func(context.Context, string) ([]backend.SubagentRef, error) { return refs, nil },
		subagentRuntime: func(context.Context, string, *apitypes.ModelEntry) (backend.SubagentRuntime, error) {
			l.resolved.Add(1)
			return backend.SubagentRuntime{}, nil
		},
		tasks:    &fakeTaskStore{},
		registry: newTaskRegistry(4, RegistryHooks{Wake: time.Hour}),
	}
	return l
}

func infoNames(tools backend.RunTools) []string {
	names := make([]string, 0, len(tools.Infos))
	for _, info := range tools.Infos {
		names = append(names, info.Name)
	}
	return names
}

var researcherRef = backend.SubagentRef{ID: "researcher", Name: "Researcher", Description: "Compares providers"}

const taskToolName = "task"

// An entry is registered from its id, name, and description alone: it
// is advertised like any tool, and nothing of the subagent resolves.
func TestResolveRunToolsetRegistersEntriesWithoutResolving(t *testing.T) {
	l := newToolsetLane(t, []backend.SubagentRef{researcherRef})

	tools, set, err := l.lane.resolveRunToolset(context.Background(), "agent-1", "user", false)
	require.NoError(t, err)
	require.Equal(t, taskToolName, strings.Join(infoNames(tools), ","))
	require.Contains(t, tools.Infos[0].Desc, "- Researcher: Compares providers\n")
	require.NotNil(t, set)
	require.Zero(t, l.resolved.Load(), "runtime resolved at registration")
}

// The entry rides beside the agent's own tools, after them.
func TestResolveRunToolsetKeepsBaseTools(t *testing.T) {
	l := newToolsetLane(t, []backend.SubagentRef{researcherRef}, namedTool{name: "lookup"})

	tools, _, err := l.lane.resolveRunToolset(context.Background(), "agent-1", "user", false)
	require.NoError(t, err)
	require.Equal(t, "lookup,task", strings.Join(infoNames(tools), ","))
	require.Len(t, tools.Impls, 2, "one impl per info")
}

// A shared entry whose name an advertised tool already carries is a
// visible setup failure: it must never shadow the tool.
func TestResolveRunToolsetRejectsToolNameCollision(t *testing.T) {
	for _, name := range []string{taskToolName} {
		l := newToolsetLane(t, []backend.SubagentRef{researcherRef}, namedTool{name: name})
		_, _, err := l.lane.resolveRunToolset(context.Background(), "agent-1", "user", false)
		require.Error(t, err)
		require.Contains(t, err.Error(), "collides")
	}
}

// Without the subagent seam — or without an enabled subagent — the set
// is the agent's own, unchanged.
func TestResolveRunToolsetWithoutSubagentsIsBaseOnly(t *testing.T) {
	l := newToolsetLane(t, nil, namedTool{name: "lookup"})
	tools, set, err := l.lane.resolveRunToolset(context.Background(), "agent-1", "user", false)
	require.NoError(t, err)
	require.Nil(t, set)
	require.Equal(t, "lookup", strings.Join(infoNames(tools), ","))

	l.lane.subagents = nil
	tools, set, err = l.lane.resolveRunToolset(context.Background(), "agent-1", "user", false)
	require.NoError(t, err)
	require.Nil(t, set)
	require.Equal(t, "lookup", strings.Join(infoNames(tools), ","))
}

// Enabled subagents without a runtime source, a task store or a registry
// fail the setup visibly: an entry that could not run must not be
// advertised.
func TestResolveRunToolsetNeedsRuntimeAndStore(t *testing.T) {
	for name, clear := range map[string]func(*UserAgent){
		"runtime":  func(a *UserAgent) { a.subagentRuntime = nil },
		"tasks":    func(a *UserAgent) { a.tasks = nil },
		"registry": func(a *UserAgent) { a.registry = nil },
	} {
		t.Run(name, func(t *testing.T) {
			l := newToolsetLane(t, []backend.SubagentRef{researcherRef})
			clear(l.lane)
			_, _, err := l.lane.resolveRunToolset(context.Background(), "agent-1", "user", false)
			require.Error(t, err)
			require.Contains(t, err.Error(), "no subagent runtime, task store or registry")
		})
	}
}

// A toolset refuses to run before the parent turn bound its parent link.
func TestSubagentToolsetNeedsBinding(t *testing.T) {
	l := newToolsetLane(t, []backend.SubagentRef{researcherRef})
	_, set, err := l.lane.resolveRunToolset(context.Background(), "agent-1", "user", false)
	require.NoError(t, err)
	_, err = set.boundParent()
	require.Error(t, err)
	inherited := &apitypes.ModelEntry{ID: "m", ProviderID: "p"}
	set.bind(backend.SubagentTaskParent{AgentID: "a", ItemID: "item-1"}, inherited)
	parent, err := set.boundParent()
	require.NoError(t, err)
	require.Equal(t, "item-1", parent.ItemID)
	require.Same(t, inherited, set.inheritedLocked())
}

// The task definition is pinned: the shared guidance, the subagent
// section listing the team, and the oneOf schema — one exact branch per
// supported (kind, action) pair, each closed to unknown fields.
func TestTaskDefinitionCarriesGuidanceAndOneOfSchema(t *testing.T) {
	refs := []backend.SubagentRef{
		{ID: "researcher", Name: "Researcher", Description: "Compares providers"},
		{ID: "librarian", Name: "Librarian", Description: "Finds sources"},
	}
	l := newToolsetLane(t, refs)
	tools, _, err := l.lane.resolveRunToolset(context.Background(), "agent-1", "user", false)
	require.NoError(t, err)
	require.Equal(t, []string{"task"}, infoNames(tools))

	info, err := tools.Impls[0].Info(context.Background())
	require.NoError(t, err)
	require.Equal(t, taskInfo(refs).Desc, info.Desc)
	require.Equal(t, taskDescriptionShared+taskDescriptionSubagentHead+
		"- Researcher: Compares providers\n- Librarian: Finds sources\n"+taskDescriptionSubagentTail, info.Desc)
	for _, want := range []string{"task_id", "wait", "Researcher", "Librarian", "subagent"} {
		require.Contains(t, info.Desc, want)
	}
	for _, banned := range []string{"execution_id", "read_subagent_execution", `"turn"`} {
		require.NotContains(t, info.Desc, banned)
	}

	js, err := info.ToJSONSchema()
	require.NoError(t, err)
	require.Len(t, js.OneOf, 5)
	wantProps := [][]string{
		{"action", "kind", "payload"},
		{"action", "kind", "task_id", "payload"},
		{"action", "kind", "task_id", "payload"},
		{"action", "kind", "task_ids", "payload"},
		{"action", "kind", "task_ids", "payload"},
	}
	wantRequired := [][]string{
		{"action", "kind", "payload"},
		{"action", "kind", "task_id", "payload"},
		{"action", "kind"},
		{"action", "kind"},
		{"action", "kind", "task_ids"},
	}
	for i, branch := range js.OneOf {
		var keys []string
		for pair := branch.Properties.Oldest(); pair != nil; pair = pair.Next() {
			keys = append(keys, pair.Key)
		}
		require.Equal(t, wantProps[i], keys, "branch %d properties", i)
		require.Equal(t, wantRequired[i], branch.Required, "branch %d required", i)
		raw, err := json.Marshal(branch)
		require.NoError(t, err)
		require.Contains(t, string(raw), `"additionalProperties":false`)
		payload, ok := branch.Properties.Get("payload")
		require.True(t, ok)
		rawPayload, err := json.Marshal(payload)
		require.NoError(t, err)
		require.Contains(t, string(rawPayload), `"additionalProperties":false`, "branch %d payload", i)
	}
}

// One task entry — with every action inside its schema — is the only
// detached-lifecycle tool.
func TestResolveRunToolsetRegistersOnlyTask(t *testing.T) {
	l := newToolsetLane(t, []backend.SubagentRef{
		researcherRef,
		{ID: "writer", Name: "Writer", Description: "Drafts prose"},
	})
	tools, _, err := l.lane.resolveRunToolset(context.Background(), "agent-1", "user", false)
	require.NoError(t, err)
	require.Len(t, tools.Impls, len(tools.Infos), "one impl per info")
	names := infoNames(tools)
	require.Contains(t, names, taskToolName)
	for _, gone := range []string{"wait", "stop", "read_subagent_execution"} {
		require.NotContains(t, names, gone)
	}
}

// Disabling membership between turns removes the entry: the next
// parent turn resolves the same lane with the subagent gone.
func TestResolveRunToolsetAfterSubagentDisabled(t *testing.T) {
	ctx := context.Background()
	l := newToolsetLane(t, []backend.SubagentRef{researcherRef}, namedTool{name: "lookup"})
	before, _, err := l.lane.resolveRunToolset(ctx, "agent-1", "user", false)
	require.NoError(t, err)
	require.Contains(t, infoNames(before), taskToolName)

	l.lane.subagents = func(context.Context, string) ([]backend.SubagentRef, error) { return nil, nil }
	after, set, err := l.lane.resolveRunToolset(ctx, "agent-1", "user", false)
	require.NoError(t, err)
	require.Nil(t, set)
	require.NotContains(t, infoNames(after), taskToolName)
}
