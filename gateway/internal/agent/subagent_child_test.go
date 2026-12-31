package agent

// In-package pins of the child entry's settlement and inbox: the status
// waiters receive is the one the saved row will hold (the terminal end
// write's failure is not announced as a failed outcome the row does not
// carry), a settled run starts a follow-up only for pending inbox
// prompts, and the child inbox drains accepted prompts into the state
// in acceptance order.

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/schema"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"

	"github.com/radch-ai/ava/backend"
	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/gateway/internal/modeldouble"
)

// doubleText is a recorded call's input text, every message's visible
// blocks in order.
func doubleText(c modeldouble.Call) string {
	var out strings.Builder
	for _, m := range c.Input {
		if m == nil {
			continue
		}
		for _, b := range m.ContentBlocks {
			if b == nil {
				continue
			}
			switch {
			case b.UserInputText != nil:
				out.WriteString(b.UserInputText.Text)
			case b.AssistantGenText != nil:
				out.WriteString(b.AssistantGenText.Text)
			case b.Reasoning != nil:
				out.WriteString(b.Reasoning.Text)
			case b.FunctionToolResult != nil:
				for _, part := range b.FunctionToolResult.Content {
					if part != nil && part.Text != nil {
						out.WriteString(part.Text.Text)
					}
				}
			}
		}
	}
	return out.String()
}

// childStore is the TaskStore half the child settlement tests need: the
// end/stop writes, the pending prompt list, and the saved-invocation /
// thread reads the follow-up starter consults.
type childStore struct {
	TaskStore
	mu         sync.Mutex
	endErr     error
	endHook    func()
	prompts    []backend.SubagentTaskPrompt
	listErr    error
	listCalls  int
	startCalls int
	startErr   error
	existing   backend.SubagentTask
	existingOK bool
	threadErr  error
	nextTask   *backend.SubagentTask
	enqueueHit int
}

func (s *childStore) EndSubagentTaskRun(context.Context, backend.SubagentTask, string, []backend.ThreadMessageDraft) error {
	if s.endHook != nil {
		s.endHook()
	}
	return s.endErr
}

func (s *childStore) StopSubagentTaskRun(context.Context, backend.SubagentTask, string) error {
	return nil
}

func (s *childStore) DrainSubagentTaskPrompts(context.Context, backend.SubagentTask) ([]backend.SubagentTaskPrompt, error) {
	return nil, nil
}

func (s *childStore) ListSubagentTaskPrompts(context.Context, string, string, string) ([]backend.SubagentTaskPrompt, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.listCalls++
	if s.listErr != nil {
		return nil, s.listErr
	}
	return append([]backend.SubagentTaskPrompt(nil), s.prompts...), nil
}

func (s *childStore) SubagentTaskRunByParentInvocation(context.Context, string, string, string, string) (backend.SubagentTask, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.existing, s.existingOK, nil
}

func (s *childStore) GetSubagentTaskThread(context.Context, string, string, string) (backend.AgentThread, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.threadErr != nil {
		return backend.AgentThread{}, s.threadErr
	}
	return backend.AgentThread{}, nil
}

func (s *childStore) StartNextSubagentTaskTurn(context.Context, string, backend.SubagentTaskParent, string, string) (*backend.SubagentTask, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.startCalls++
	if s.startErr != nil {
		return nil, s.startErr
	}
	if s.nextTask != nil {
		next := *s.nextTask
		s.nextTask = nil
		return &next, nil
	}
	return nil, errors.New("start next turn declined")
}

func (s *childStore) EnqueueSubagentTaskPrompt(context.Context, string, backend.SubagentTaskParent, string, string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.enqueueHit++
	return nil
}

func (s *childStore) enqueueCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.enqueueHit
}

func (s *childStore) CheckSubagentTaskAccess(context.Context, string, string, string) error {
	return nil
}

func (s *childStore) GetSubagentTaskOwner(context.Context, string, string) (string, error) {
	return "researcher", nil
}

func (s *childStore) LookupSubagentTask(context.Context, string, string) (backend.SubagentTaskStatus, error) {
	return backend.SubagentTaskStatus{SubagentID: "researcher", Latest: backend.SubagentTaskLatest{Status: "running"}}, nil
}

func (s *childStore) promptListCalls() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.listCalls
}

func (s *childStore) startNextCalls() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.startCalls
}

func childSetup(t *testing.T, ctx context.Context) (*subagentSetup, *modeldouble.Model) {
	t.Helper()
	d := modeldouble.New(modeldouble.Say("child answer"))
	modelCfg := backend.ResolvedModel{
		ProviderProtocol: apitypes.ProviderProtocolOpenAIResponses,
		BaseURL:          "http://double", APIKey: "sk-test", Model: "child-model",
	}
	bridge, err := d.Factory()(ctx, modelCfg)
	require.NoError(t, err)
	return &subagentSetup{
		name:    "Researcher",
		runtime: backend.SubagentRuntime{Model: modelCfg},
		bridge:  bridge,
		scrub:   identityScrub, scrubArgs: identityScrub,
		hasSecret: func(string) bool { return false },
	}, d
}

func childToolset(reg *taskRegistry, tasks TaskStore) *subagentToolset {
	set := &subagentToolset{
		refs:   []backend.SubagentRef{{ID: "researcher", Name: "Researcher", Description: "Compares providers"}},
		tasks:  tasks,
		reg:    reg,
		logger: zerolog.Nop(),
		cache:  stubSetupCache(),
	}
	set.bind(backend.SubagentTaskParent{AgentID: "a", ItemID: "item-1"}, nil)
	return set
}

func TestStartChildQueuesStartedBeforeLaunch(t *testing.T) {
	ctx := context.Background()
	h := &recordingHooks{wake: time.Hour}
	reg := newTaskRegistry(4, h.hooks())
	setup, _ := childSetup(t, ctx)
	_, err := startChild(ctx, childToolset(reg, &childStore{}), setup, childInput{
		task: backend.SubagentTask{TaskID: "task-1", RunID: 2}, request: "go", appendRequest: true, queueStarted: true,
	})
	require.NoError(t, err)
	entries := reg.TakeInbox("a")
	require.NotEmpty(t, entries)
	require.Equal(t, backend.TaskEventStarted, entries[0].update.Event)
	require.Equal(t, "task-1", entries[0].update.TaskID)
	require.Equal(t, int64(2), entries[0].runID)
	require.False(t, entries[0].wake)
	reg.WaitChildren()
}

// A settled run starts a follow-up run only for prompts waiting in the
// durable inbox; a stopped run starts none, and a failed start notifies
// the parent once.
func TestChildSettlementStartsFollowUpOnlyForInboxPrompts(t *testing.T) {
	t.Run("unread inbox prompt starts a follow-up", func(t *testing.T) {
		ctx := context.Background()
		h := &recordingHooks{wake: time.Hour}
		reg := newTaskRegistry(4, h.hooks())
		child := newChildRun("a", "task-1", 1)
		require.NoError(t, reg.Add(child))
		tasks := &childStore{prompts: []backend.SubagentTaskPrompt{{
			TaskID: "task-1", Position: 1, Request: "follow up",
			ParentItemID: "item-1", ParentInvocationID: "inv-1",
		}}}
		setup, d := childSetup(t, ctx)
		runChild(ctx, childToolset(reg, tasks), child, setup, childInput{
			task: backend.SubagentTask{TaskID: "task-1", RunID: 1}, request: "hello", appendRequest: true,
		})
		require.NotNil(t, child.Result)
		require.Equal(t, "completed", child.Result.Status)
		calls := d.Calls()
		require.Len(t, calls, 1)
		require.Contains(t, doubleText(calls[0]), "hello")

		require.Equal(t, 1, tasks.promptListCalls(), "the settlement read the durable inbox")
		require.Equal(t, 1, tasks.startNextCalls(), "the unread prompt started a follow-up run")
		notices := 0
		var reason string
		for _, e := range reg.TakeInbox("a") {
			if e.notice != nil {
				notices++
				reason = e.notice.Reason
			}
		}
		require.Equal(t, 1, notices, "a failed follow-up start notifies the parent once")
		require.Contains(t, reason, "declined")
	})

	t.Run("stopped run starts no follow-up", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		h := &recordingHooks{wake: time.Hour}
		reg := newTaskRegistry(4, h.hooks())
		child := newChildRun("a", "task-2", 1)
		require.NoError(t, reg.Add(child))
		require.True(t, reg.Stop("a", "task-2", backend.ReasonStoppedByUser))
		tasks := &childStore{prompts: []backend.SubagentTaskPrompt{{
			TaskID: "task-2", Position: 1, Request: "follow up", ParentInvocationID: "inv-1",
		}}}
		setup, _ := childSetup(t, context.Background())
		runChild(ctx, childToolset(reg, tasks), child, setup, childInput{
			task: backend.SubagentTask{TaskID: "task-2", RunID: 1}, request: "hello", appendRequest: true,
		})
		require.Nil(t, child.Result, "a stopped run produces no outcome")
		require.Zero(t, tasks.promptListCalls(), "a stopped run never reads the inbox for a follow-up")
		require.Zero(t, tasks.startNextCalls())
	})
}

// The child inbox middleware drains the durable inbox before each model
// request: drained prompts append after the saved rows in acceptance
// order, and a failed drain returns a required-write error without
// touching the state.
func TestChildInboxDrainsAcceptedPrompts(t *testing.T) {
	saved := []*schema.AgenticMessage{
		schema.UserAgenticMessage("request"),
		{Role: schema.AgenticRoleTypeAssistant},
	}
	prompts := []backend.SubagentTaskPrompt{
		{TaskID: "task-1", Position: 1, Request: "also pricing"},
		{TaskID: "task-1", Position: 2, Request: "and latency"},
	}
	tasks := &drainQueueTasks{queue: [][]backend.SubagentTaskPrompt{prompts}}
	inbox := &childInbox{tasks: tasks, task: backend.SubagentTask{TaskID: "task-1", RunID: 2}}
	state := &adk.TypedChatModelAgentState[*schema.AgenticMessage]{
		Messages: append([]*schema.AgenticMessage(nil), saved...),
	}
	_, state, err := inbox.BeforeModelRewriteState(context.Background(), state, nil)
	require.NoError(t, err)
	require.Len(t, state.Messages, 4)
	require.Same(t, saved[0], state.Messages[0])
	require.Equal(t, "also pricing", registryUserText(state.Messages[2]), "drained prompts follow the saved rows in acceptance order")
	require.Equal(t, "and latency", registryUserText(state.Messages[3]))
	require.Equal(t, 1, tasks.calls)

	// A second call finds the inbox empty and appends nothing.
	_, state, err = inbox.BeforeModelRewriteState(context.Background(), state, nil)
	require.NoError(t, err)
	require.Len(t, state.Messages, 4)
	require.Equal(t, 2, tasks.calls)

	// A failed drain is a required-write error and leaves the state alone.
	failing := &drainQueueTasks{err: errors.New("store down")}
	inbox = &childInbox{tasks: failing, task: backend.SubagentTask{TaskID: "task-1", RunID: 2}}
	before := &adk.TypedChatModelAgentState[*schema.AgenticMessage]{
		Messages: append([]*schema.AgenticMessage(nil), saved...),
	}
	_, after, err := inbox.BeforeModelRewriteState(context.Background(), before, nil)
	var writeErr *requiredWriteError
	require.ErrorAs(t, err, &writeErr)
	require.Contains(t, err.Error(), "drain task inbox")
	require.Len(t, after.Messages, 2, "a failed drain leaves the state unchanged")
}

type drainQueueTasks struct {
	TaskStore
	calls int
	queue [][]backend.SubagentTaskPrompt
	err   error
}

func (s *drainQueueTasks) DrainSubagentTaskPrompts(context.Context, backend.SubagentTask) ([]backend.SubagentTaskPrompt, error) {
	s.calls++
	if s.err != nil {
		return nil, s.err
	}
	if len(s.queue) == 0 {
		return nil, nil
	}
	out := s.queue[0]
	s.queue = s.queue[1:]
	return out, nil
}

// TestRuntimeChildResultCarriesSubagentIdentity: a runtime report-ready
// result fills the same SubagentID the boot check's saved results carry.
func TestRuntimeChildResultCarriesSubagentIdentity(t *testing.T) {
	ctx := context.Background()
	h := &recordingHooks{wake: time.Hour}
	reg := newTaskRegistry(4, h.hooks())
	child := &liveChild{
		AgentID: "a", TaskID: "task-1", RunID: 1,
		SubagentID: "researcher", SubagentName: "Researcher",
		Done: make(chan struct{}), cancel: func() {},
	}
	require.NoError(t, reg.Add(child))
	setup, _ := childSetup(t, ctx)

	runChild(ctx, childToolset(reg, &childStore{}), child, setup, childInput{
		task:    backend.SubagentTask{TaskID: "task-1", RunID: 1},
		request: "hello", appendRequest: true,
	})
	reg.mu.Lock()
	res := child.Result
	reg.mu.Unlock()
	require.NotNil(t, res)
	require.Equal(t, "researcher", res.SubagentID, "runtime results carry the same subagent identity as boot results")
}

func TestTerminalEndWriteFailureSettlesInterrupted(t *testing.T) {
	ctx := context.Background()
	h := &recordingHooks{wake: time.Hour}
	reg := newTaskRegistry(4, h.hooks())
	child := &liveChild{
		AgentID: "a", TaskID: "task-1", RunID: 1,
		SubagentID: "researcher", SubagentName: "Researcher",
		Done: make(chan struct{}), cancel: func() {},
	}
	require.NoError(t, reg.Add(child))
	waiter := reg.BeginWait("a", "inv-wait", []string{"task-1"})
	tasks := &childStore{endErr: errors.New("end write failed")}
	setup, _ := childSetup(t, ctx)

	runChild(ctx, childToolset(reg, tasks), child, setup, childInput{
		task:    backend.SubagentTask{TaskID: "task-1", RunID: 1},
		request: "hello", appendRequest: true,
	})
	select {
	case out := <-waiter.Results():
		require.False(t, out.claimed, "a failed end write never announces an outcome")
		require.Equal(t, "interrupted", out.status.Status)
		require.Equal(t, "task-1", out.status.TaskID)
	case <-time.After(5 * time.Second):
		t.Fatal("the waiter never received the failed-end-write settlement")
	}
	reg.EndWait(waiter)
	running, pending := reg.TaskState("task-1")
	require.False(t, running, "the child left the live set")
	require.False(t, pending, "no outcome was announced")
}
