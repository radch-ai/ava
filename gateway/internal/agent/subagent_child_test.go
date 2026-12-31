package agent

// In-package pins of the child entry's failure settlement: the status
// waiters receive is the one the saved row will hold (the terminal end
// write's failure is not announced as a failed outcome the row does not
// carry).

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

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

// endFailStore fails only the end write; every other task store call
// would panic through the nil embedded interface, proving the terminal
// failure path never writes a second report.
type endFailStore struct {
	TaskStore
	endErr error
}

func (s *endFailStore) EndSubagentTaskRun(context.Context, backend.SubagentTask, string, []backend.ThreadMessageDraft) error {
	return s.endErr
}

// okEndStore commits the end write without storage; the text-only child
// turn makes no other store call.
type okEndStore struct {
	TaskStore
}

func (okEndStore) EndSubagentTaskRun(context.Context, backend.SubagentTask, string, []backend.ThreadMessageDraft) error {
	return nil
}

// settlementJoinTasks records the unread invocation batches passed to
// the shared continuation starter while letting the test enqueue joins
// at the exact settlement boundary, after the last model hook.
type settlementJoinTasks struct {
	*joinStubTasks
	mu         sync.Mutex
	endHook    func()
	savedCalls [][]string
}

func (s *settlementJoinTasks) EndSubagentTaskRun(context.Context, backend.SubagentTask, string, []backend.ThreadMessageDraft) error {
	if s.endHook != nil {
		s.endHook()
	}
	return nil
}

func (s *settlementJoinTasks) StartNextSubagentTaskTurn(ctx context.Context, executionID string,
	parent backend.SubagentTaskParent, subagentID, request string, savedInvocations []string) (*backend.SubagentTask, error) {
	s.mu.Lock()
	s.savedCalls = append(s.savedCalls, append([]string(nil), savedInvocations...))
	s.mu.Unlock()
	return s.joinStubTasks.StartNextSubagentTaskTurn(ctx, executionID, parent, subagentID, request, savedInvocations)
}

func (s *settlementJoinTasks) savedInvocationCalls() [][]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([][]string, len(s.savedCalls))
	for i := range s.savedCalls {
		out[i] = append([]string(nil), s.savedCalls[i]...)
	}
	return out
}

func TestChildSettlementStartsOnlyUnreadJoinedRequests(t *testing.T) {
	run := func(t *testing.T, queued []joinedRequest) (*joinStubTasks, [][]string) {
		t.Helper()
		ctx := context.Background()
		d := modeldouble.New(modeldouble.Say("child answer"))
		modelCfg := backend.ResolvedModel{
			ProviderProtocol: apitypes.ProviderProtocolOpenAIResponses,
			BaseURL:          "http://double", APIKey: "sk-test", Model: "child-model",
		}
		bridge, err := d.Factory()(ctx, modelCfg)
		require.NoError(t, err)
		h := &recordingHooks{wake: time.Hour}
		reg := newTaskRegistry(4, h.hooks())
		child := newChild("a", "exec-1")
		require.NoError(t, reg.Add(child))
		tasks := &settlementJoinTasks{joinStubTasks: &joinStubTasks{}}
		var joined []bool
		tasks.endHook = func() {
			for _, j := range queued {
				joined = append(joined, reg.Join("exec-1", j))
			}
		}
		set := &subagentToolset{tasks: tasks, reg: reg, logger: zerolog.Nop(), cache: stubSetupCache()}
		set.bind(backend.SubagentTaskParent{AgentID: "a", ItemID: "item-1"}, nil)
		setup := &subagentSetup{
			runtime: backend.SubagentRuntime{Model: modelCfg},
			bridge:  bridge,
			scrub:   identityScrub, scrubArgs: identityScrub,
			hasSecret: func(string) bool { return false },
		}
		saved := schema.UserAgenticMessage("saved request")
		saved.Extra = map[string]any{backend.ExtraParentInvocation: "inv-seen"}
		runChild(ctx, set, child, setup, childInput{
			task:          backend.SubagentTask{ExecutionID: "exec-1", RunNo: 1},
			prior:         backend.AgentThread{Messages: []*schema.AgenticMessage{saved}},
			appendRequest: false,
		})
		for _, ok := range joined {
			require.True(t, ok, "the settlement-boundary join was accepted while the child was live")
		}
		require.NotNil(t, child.Result)
		require.Equal(t, "completed", child.Result.Status)
		calls := d.Calls()
		require.Len(t, calls, 1)
		require.Contains(t, doubleText(calls[0]), "saved request")
		return tasks.joinStubTasks, tasks.savedInvocationCalls()
	}

	t.Run("accounted join only", func(t *testing.T) {
		tasks, _ := run(t, []joinedRequest{
			{request: "saved request", invocationID: "inv-seen"},
		})
		require.Zero(t, tasks.startNextCount(), "a saved join already seen by the completed turn must not start another encounter")
	})

	t.Run("mixed unread joins", func(t *testing.T) {
		tasks, calls := run(t, []joinedRequest{
			{request: "saved request", invocationID: "inv-seen"},
			{request: "saved request", invocationID: "inv-new-1"},
			{request: "second request", invocationID: "inv-new-2"},
		})
		require.Equal(t, 1, tasks.startNextCount())
		require.Equal(t, [][]string{{"inv-new-1", "inv-new-2"}}, calls,
			"only genuinely unread invocation IDs start the follow-up, in order")
	})
}

// TestRuntimeChildResultCarriesSubagentIdentity: a runtime report-ready
// result fills the same SubagentID the boot check's saved results carry.
func TestRuntimeChildResultCarriesSubagentIdentity(t *testing.T) {
	ctx := context.Background()
	d := modeldouble.New(modeldouble.Say("child answer"))
	modelCfg := backend.ResolvedModel{
		ProviderProtocol: apitypes.ProviderProtocolOpenAIResponses,
		BaseURL:          "http://double", APIKey: "sk-test", Model: "child-model",
	}
	bridge, err := d.Factory()(ctx, modelCfg)
	require.NoError(t, err)
	h := &recordingHooks{wake: time.Hour}
	reg := newTaskRegistry(4, h.hooks())
	child := &liveChild{
		AgentID: "a", ExecutionID: "exec-1", RunNo: 1,
		SubagentID: "researcher", SubagentName: "Researcher",
		Done: make(chan struct{}), cancel: func() {},
	}
	require.NoError(t, reg.Add(child))

	set := &subagentToolset{reg: reg, tasks: okEndStore{}, logger: zerolog.Nop()}
	set.bind(backend.SubagentTaskParent{AgentID: "a", ItemID: "item-1"}, nil)
	setup := &subagentSetup{
		runtime: backend.SubagentRuntime{Model: modelCfg},
		bridge:  bridge,
		scrub:   func(s string) string { return s }, scrubArgs: func(s string) string { return s },
		hasSecret: func(string) bool { return false },
	}
	runChild(ctx, set, child, setup, childInput{
		task:    backend.SubagentTask{ExecutionID: "exec-1", RunNo: 1},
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
	d := modeldouble.New(modeldouble.Say("child answer"))
	modelCfg := backend.ResolvedModel{
		ProviderProtocol: apitypes.ProviderProtocolOpenAIResponses,
		BaseURL:          "http://double", APIKey: "sk-test", Model: "child-model",
	}
	bridge, err := d.Factory()(ctx, modelCfg)
	require.NoError(t, err)
	h := &recordingHooks{wake: time.Hour}
	reg := newTaskRegistry(4, h.hooks())
	cancel := func() {}
	child := &liveChild{
		AgentID: "a", ExecutionID: "exec-1", RunNo: 1,
		SubagentID: "researcher", SubagentName: "Researcher",
		Done: make(chan struct{}), cancel: cancel,
	}
	require.NoError(t, reg.Add(child))
	waiter := reg.BeginWait("a", "inv-wait", []string{"exec-1"})

	set := &subagentToolset{reg: reg, tasks: &endFailStore{endErr: errors.New("end write failed")}, logger: zerolog.Nop()}
	set.bind(backend.SubagentTaskParent{AgentID: "a", ItemID: "item-1"}, nil)
	setup := &subagentSetup{
		runtime: backend.SubagentRuntime{Model: modelCfg},
		bridge:  bridge,
		scrub:   func(s string) string { return s }, scrubArgs: func(s string) string { return s },
		hasSecret: func(string) bool { return false },
	}
	runChild(ctx, set, child, setup, childInput{
		task:    backend.SubagentTask{ExecutionID: "exec-1", RunNo: 1},
		request: "hello", appendRequest: true,
	})
	select {
	case rep := <-waiter.Results():
		require.Equal(t, "interrupted", rep.Status, "a failed end write never announces failed")
		require.Equal(t, "exec-1", rep.ExecutionID)
		require.NotEmpty(t, rep.Reason)
	case <-time.After(5 * time.Second):
		t.Fatal("the waiter never received the failed-end-write settlement")
	}
	reg.EndWait(waiter)
	running, pending := reg.TaskState("exec-1")
	require.False(t, running, "the child left the live set")
	require.False(t, pending, "no report was announced")
}
