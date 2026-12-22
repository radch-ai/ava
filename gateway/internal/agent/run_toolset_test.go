package agent

// The parent turn's tool set: the shared task entries are registered
// from metadata alone, ride beside the agent's tools under one budget,
// never shadow an advertised tool, and resolve nothing until first use.

import (
	"context"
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

func (s *fakeTaskStore) GetSubagentTaskOwner(_ context.Context, executionID, _ string) (string, error) {
	if s.ownerSubagent == "" {
		return "", errors.New(`subagent task "` + executionID + `": subagent task not found`)
	}
	return s.ownerSubagent, nil
}

func (s *fakeTaskStore) InspectSubagentTask(context.Context, string, string, string,
	backend.SubagentTaskWindow) (*backend.SubagentTaskInspection, error) {
	return &backend.SubagentTaskInspection{}, nil
}

func (s *fakeTaskStore) StartSubagentTask(_ context.Context, executionID string, _ backend.SubagentTaskParent,
	_, _ string) (*backend.SubagentTask, error) {
	return &backend.SubagentTask{ExecutionID: executionID, RunNo: 1}, nil
}

func (s *fakeTaskStore) ContinueSubagentTask(_ context.Context, executionID string, _ backend.SubagentTaskParent,
	_, _ string) (*backend.SubagentTask, error) {
	return &backend.SubagentTask{ExecutionID: executionID, RunNo: 2}, nil
}

func (s *fakeTaskStore) StartNextSubagentTaskTurn(_ context.Context, executionID string, _ backend.SubagentTaskParent,
	_, _ string, _ []string) (*backend.SubagentTask, error) {
	return &backend.SubagentTask{ExecutionID: executionID, RunNo: 2}, nil
}

func (s *fakeTaskStore) JoinSubagentTaskRun(context.Context, backend.SubagentTask, backend.SubagentTaskParent, string, string) error {
	return nil
}

func (s *fakeTaskStore) AttachSavedJoinedRequest(context.Context, backend.SubagentTask, backend.SubagentTaskParent, string) error {
	return nil
}

func (s *fakeTaskStore) LookupSubagentTask(_ context.Context, executionID, _ string) (backend.SubagentTaskStatus, error) {
	if s.ownerSubagent == "" {
		return backend.SubagentTaskStatus{}, errors.New(`subagent task "` + executionID + `": subagent task not found`)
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

func (s *fakeTaskStore) LatestSubagentTaskRunNo(context.Context, string, string, string) (int64, error) {
	return 0, nil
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

const (
	taskToolName = "task"
	readToolName = "read_subagent_execution"
)

// findImpl finds one advertised entry in a resolved set.
func findImpl(t *testing.T, tools backend.RunTools, name string) tool.InvokableTool {
	t.Helper()
	for i, info := range tools.Infos {
		if info.Name == name {
			return tools.Impls[i]
		}
	}
	t.Fatalf("no %s entry in %v", name, infoNames(tools))
	return nil
}

// An entry is registered from its id, name, and description alone: it
// is advertised like any tool, and nothing of the subagent resolves.
func TestResolveRunToolsetRegistersEntriesWithoutResolving(t *testing.T) {
	l := newToolsetLane(t, []backend.SubagentRef{researcherRef})

	tools, set, err := l.lane.resolveRunToolset(context.Background(), "agent-1", "user", false)
	require.NoError(t, err)
	require.Equal(t, taskToolName+",wait,stop,"+readToolName, strings.Join(infoNames(tools), ","))
	require.Contains(t, tools.Infos[0].Desc, "- Researcher: Compares providers\n")
	require.NotNil(t, set)
	require.Zero(t, l.resolved.Load(), "runtime resolved at registration")
}

// The entries ride beside the agent's own tools, after them.
func TestResolveRunToolsetKeepsBaseTools(t *testing.T) {
	l := newToolsetLane(t, []backend.SubagentRef{researcherRef}, namedTool{name: "lookup"})

	tools, _, err := l.lane.resolveRunToolset(context.Background(), "agent-1", "user", false)
	require.NoError(t, err)
	require.Equal(t, "lookup,task,wait,stop,"+readToolName, strings.Join(infoNames(tools), ","))
	require.Len(t, tools.Impls, 5, "one impl per info")
}

// A shared entry whose name an advertised tool already carries is a
// visible setup failure: it must never shadow the tool.
func TestResolveRunToolsetRejectsToolNameCollision(t *testing.T) {
	for _, name := range []string{taskToolName, "wait", "stop", readToolName} {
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

// The task definition is pinned: the exact prose, the team list, and the
// enum of display names; the shared read entry carries its pinned text.
func TestTaskDefinitionReadsAsSpecified(t *testing.T) {
	refs := []backend.SubagentRef{
		{ID: "researcher", Name: "Researcher", Description: "Compares providers"},
		{ID: "librarian", Name: "Librarian", Description: "Finds sources"},
	}
	l := newToolsetLane(t, refs)
	tools, _, err := l.lane.resolveRunToolset(context.Background(), "agent-1", "user", false)
	require.NoError(t, err)

	var taskEntry, readEntry *schema.ToolInfo
	for _, info := range tools.Infos {
		switch info.Name {
		case taskToolName:
			taskEntry = info
		case readToolName:
			readEntry = info
		}
	}
	require.NotNil(t, taskEntry)
	require.NotNil(t, readEntry)

	want := "Run a subagent of this agent's team as a background task, or continue an earlier task.\n\n" +
		"Available subagents:\n" +
		"- Researcher: Compares providers\n" +
		"- Librarian: Finds sources\n\n" +
		"The call returns at once with status \"running\" and an execution_id; the report arrives later in the conversation. " +
		"Call wait when you cannot continue without it, and read_subagent_execution to check a task without waiting. " +
		"To continue a task, pass its execution_id with a new request; never re-send its history. " +
		"If the task is still running, the request joins that turn before its next model call, and that turn's report answers both."
	require.Equal(t, want, taskEntry.Desc)
	require.Equal(t, want, taskDescriptionHead+
		"- Researcher: Compares providers\n- Librarian: Finds sources\n\n"+taskDescriptionTail)
	require.Equal(t, backend.ReadExecutionDescription, readEntry.Desc)

	sc, err := taskEntry.ToJSONSchema()
	require.NoError(t, err)
	require.Equal(t, []string{"request"}, sc.Required)
	require.Equal(t, 3, sc.Properties.Len(), "subagent, request and execution_id")
	subagentProp, ok := sc.Properties.Get("subagent")
	require.True(t, ok)
	require.Equal(t, []any{"Researcher", "Librarian"}, subagentProp.Enum)
	execProp, ok := sc.Properties.Get("execution_id")
	require.True(t, ok)
	require.Equal(t, string(schema.String), string(execProp.Type))
}

// The shared inspection entry is advertised exactly once beside the
// task entry, never one per subagent.
func TestResolveRunToolsetRegistersSharedReadToolOnce(t *testing.T) {
	l := newToolsetLane(t, []backend.SubagentRef{
		researcherRef,
		{ID: "writer", Name: "Writer", Description: "Drafts prose"},
	})
	tools, _, err := l.lane.resolveRunToolset(context.Background(), "agent-1", "user", false)
	require.NoError(t, err)
	seen := 0
	for _, name := range infoNames(tools) {
		if name == readToolName {
			seen++
		}
	}
	require.Equal(t, 1, seen, "advertised %v", infoNames(tools))
	require.Len(t, tools.Impls, len(tools.Infos), "one impl per info")
}

// A task whose subagent is not in this turn's enabled set is refused with
// the same text as an unknown task; every failure is a returned error
// whose text starts with the tool name.
func TestReadExecutionToolRejectsSubagentOutsideEnabledSet(t *testing.T) {
	l := newToolsetLane(t, []backend.SubagentRef{researcherRef}, namedTool{name: "lookup"})
	l.lane.tasks = &fakeTaskStore{ownerSubagent: "other"}
	tools, _, err := l.lane.resolveRunToolset(context.Background(), "agent-1", "user", false)
	require.NoError(t, err)
	_, err = findImpl(t, tools, readToolName).InvokableRun(context.Background(), `{"execution_id":"exec-1"}`)
	require.Error(t, err)
	require.Contains(t, err.Error(), "not found")

	unknown := backend.NewReadExecutionTool(&fakeTaskStore{}, offlineLiveness{}, "agent-1", []string{researcherRef.ID})
	_, unknownErr := unknown.InvokableRun(context.Background(), `{"execution_id":"exec-1"}`)
	require.Error(t, unknownErr)
	require.Equal(t, err.Error(), unknownErr.Error(), "disabled and unknown must be one outcome")
}

// An enabled subagent's task is readable through the shared entry.
func TestReadExecutionToolReadsEnabledSubagentTask(t *testing.T) {
	l := newToolsetLane(t, []backend.SubagentRef{researcherRef}, namedTool{name: "lookup"})
	l.lane.tasks = &fakeTaskStore{ownerSubagent: researcherRef.ID}
	tools, _, err := l.lane.resolveRunToolset(context.Background(), "agent-1", "user", false)
	require.NoError(t, err)
	out, err := findImpl(t, tools, readToolName).InvokableRun(context.Background(), `{"execution_id":"exec-1"}`)
	require.NoError(t, err)
	require.Contains(t, out, `"entries"`)
	require.Contains(t, out, `"latest"`)
	require.Contains(t, out, `"running":false`)
}

// Disabling membership between turns removes the entries: the next
// parent turn resolves the same lane with the subagent gone.
func TestReadExecutionToolAfterSubagentDisabled(t *testing.T) {
	ctx := context.Background()
	l := newToolsetLane(t, []backend.SubagentRef{researcherRef}, namedTool{name: "lookup"})
	before, _, err := l.lane.resolveRunToolset(ctx, "agent-1", "user", false)
	require.NoError(t, err)
	require.Contains(t, infoNames(before), readToolName)
	require.Contains(t, infoNames(before), taskToolName)

	l.lane.subagents = func(context.Context, string) ([]backend.SubagentRef, error) { return nil, nil }
	after, set, err := l.lane.resolveRunToolset(ctx, "agent-1", "user", false)
	require.NoError(t, err)
	require.Nil(t, set)
	require.NotContains(t, infoNames(after), readToolName)
	require.NotContains(t, infoNames(after), taskToolName)
}

// offlineLiveness answers "no live tasks" for the read tool past its
// enabled-set check: this test's task store is a fake too.
type offlineLiveness struct{}

func (offlineLiveness) LiveTasks(string) []backend.LiveTask { return nil }
func (offlineLiveness) TaskState(string) (bool, bool)       { return false, false }
