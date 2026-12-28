package agent

// The in-memory task registry: one live turn per execution id, the
// per-agent cap, report routing (waiters, inbox, idle wake), stop, join,
// and the wait hand-over bookkeeping. The registry is the only source of
// liveness; nothing here touches the database except the manager hook
// wiring test at the end.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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
	"github.com/radch-ai/ava/backend/sqlstore"
)

type submitCall struct{ agentID, itemID, label string }

// recordingHooks records every hook call the registry makes; each hook
// is called without the registry lock held.
type recordingHooks struct {
	mu        sync.Mutex
	wake      time.Duration
	submits   []submitCall
	submitErr error
}

func (h *recordingHooks) hooks() RegistryHooks {
	return RegistryHooks{
		Wake: h.wake,
		Submit: func(agentID, itemID, label string) error {
			h.mu.Lock()
			defer h.mu.Unlock()
			h.submits = append(h.submits, submitCall{agentID: agentID, itemID: itemID, label: label})
			return h.submitErr
		},
	}
}

func (h *recordingHooks) submitCalls() []submitCall {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]submitCall(nil), h.submits...)
}

func (h *recordingHooks) submitCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.submits)
}

func (h *recordingHooks) setSubmitErr(err error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.submitErr = err
}

// newChild builds one running liveChild with its own cancelable context.
func newChild(agentID, executionID string) *liveChild {
	_, cancel := context.WithCancel(context.Background())
	return &liveChild{
		AgentID: agentID, ExecutionID: executionID, RunNo: 1,
		SubagentID: "researcher", SubagentName: "Researcher",
		Prompt: "compare providers", Model: "child-model",
		cancel: cancel, Done: make(chan struct{}),
	}
}

func doneResult(executionID, body string) backend.SubagentTaskResult {
	return backend.SubagentTaskResult{
		ExecutionID: executionID, RunNo: 1, Subagent: "Researcher",
		Status: "completed", Body: body,
	}
}

func TestRegistryCapCountsLiveChildrenPerAgent(t *testing.T) {
	h := &recordingHooks{wake: time.Hour}
	reg := newTaskRegistry(2, h.hooks())
	require.NoError(t, reg.Add(newChild("a", "exec-1")))
	require.NoError(t, reg.Add(newChild("a", "exec-2")))
	require.True(t, reg.AtCap("a", ""))
	err := reg.Add(newChild("a", "exec-3"))
	var capErr errTaskCap
	require.ErrorAs(t, err, &capErr)
	require.Equal(t, 2, capErr.cap)
	require.False(t, reg.AtCap("b", ""))
	require.NoError(t, reg.Add(newChild("b", "exec-4")))

	// A delivered report frees a slot.
	child := reg.Lookup("exec-1")
	reg.ReportReady(child, doneResult("exec-1", "done"))
	reg.Delivered(child)
	require.False(t, reg.AtCap("a", ""))
	require.NoError(t, reg.Add(newChild("a", "exec-3")))
}

// A task's own undelivered report does not count against its next turn:
// at the cap the continuation still starts, while a new task is refused.
func TestRegistryNextTurnStartsAtCapWithOwnPendingReport(t *testing.T) {
	h := &recordingHooks{wake: time.Hour}
	reg := newTaskRegistry(1, h.hooks())
	child := newChild("a", "exec-1")
	require.NoError(t, reg.Add(child))
	reg.ReportReady(child, doneResult("exec-1", "done"))

	require.True(t, reg.AtCap("a", ""), "a new task counts the pending report")
	require.False(t, reg.AtCap("a", "exec-1"), "the task's own pending report is not held against its next turn")
	require.NoError(t, reg.Add(newChild("a", "exec-1")), "the next turn of the task starts at the cap")
	err := reg.Add(newChild("a", "exec-2"))
	var capErr errTaskCap
	require.ErrorAs(t, err, &capErr)
}

func TestRegistryReportReadyRoutesByState(t *testing.T) {
	t.Run("waiter takes the report", func(t *testing.T) {
		h := &recordingHooks{wake: time.Hour}
		reg := newTaskRegistry(4, h.hooks())
		child := newChild("a", "exec-1")
		require.NoError(t, reg.Add(child))

		w := reg.BeginWait("a", "inv-1", []string{"exec-1"})
		reg.ReportReady(child, doneResult("exec-1", "report"))
		select {
		case got := <-w.Results():
			require.Equal(t, "completed", got.Status)
			require.Equal(t, "report", got.Response)
		case <-time.After(time.Second):
			t.Fatal("no result on the waiter channel")
		}
		children, _ := reg.TakeInbox("a")
		require.Empty(t, children)
		require.Empty(t, h.submitCalls())
	})

	t.Run("active run keeps it for the next model call", func(t *testing.T) {
		h := &recordingHooks{wake: 20 * time.Millisecond}
		reg := newTaskRegistry(4, h.hooks())
		child := newChild("a", "exec-1")
		require.NoError(t, reg.Add(child))

		reg.RunPreparing("a", "item-1")
		reg.ReportReady(child, doneResult("exec-1", "report"))
		time.Sleep(60 * time.Millisecond)
		require.Empty(t, h.submitCalls())
		got, _ := reg.TakeInbox("a")
		require.Len(t, got, 1)
		require.Equal(t, "exec-1", got[0].ExecutionID)
	})

	t.Run("idle window joins reports into one host item", func(t *testing.T) {
		h := &recordingHooks{wake: 100 * time.Millisecond}
		reg := newTaskRegistry(4, h.hooks())
		first := newChild("a", "exec-1")
		second := newChild("a", "exec-2")
		second.SubagentName = "Librarian"
		require.NoError(t, reg.Add(first))
		require.NoError(t, reg.Add(second))

		reg.ReportReady(first, doneResult("exec-1", "one"))
		reg.ReportReady(second, doneResult("exec-2", "two"))

		require.Eventually(t, func() bool { return h.submitCount() == 1 }, 2*time.Second, 5*time.Millisecond)
		submits := h.submitCalls()
		require.Equal(t, "a", submits[0].agentID)
		require.Equal(t, "subagent results: Researcher, Librarian", submits[0].label)
		children, _ := reg.TakeHostItem(submits[0].itemID)
		require.Len(t, children, 2)
		require.Equal(t, "exec-1", children[0].ExecutionID)
		require.Equal(t, "exec-2", children[1].ExecutionID)
	})
}

func TestRegistryNoticeRidesInboxAndHostItem(t *testing.T) {
	h := &recordingHooks{wake: 20 * time.Millisecond}
	reg := newTaskRegistry(4, h.hooks())
	notice := backend.HostNotice{ExecutionID: "exec-1", Subagent: "Researcher", Reason: "could not start"}

	reg.RunPreparing("a", "item-1")
	reg.EnqueueNotice("a", notice)
	time.Sleep(60 * time.Millisecond)
	require.Empty(t, h.submitCalls(), "an active run keeps notices for its next model call")

	children, notices := reg.TakeInbox("a")
	require.Empty(t, children)
	require.Equal(t, []backend.HostNotice{notice}, notices)
	emptyChildren, emptyNotices := reg.TakeInbox("a")
	require.Empty(t, emptyChildren)
	require.Empty(t, emptyNotices)

	reg.RestoreInbox("a", children, notices)
	reg.RunEnded("a", "item-1")
	require.Eventually(t, func() bool { return h.submitCount() == 1 }, 2*time.Second, 5*time.Millisecond)
	submits := h.submitCalls()
	require.Equal(t, "a", submits[0].agentID)
	require.Equal(t, "subagent task notice: Researcher", submits[0].label)
	hostChildren, hostNotices := reg.TakeHostItem(submits[0].itemID)
	require.Empty(t, hostChildren)
	require.Equal(t, []backend.HostNotice{notice}, hostNotices)
}

func TestRegistryNoticeRestoresOnFailedHostItemWrite(t *testing.T) {
	h := &recordingHooks{wake: 20 * time.Millisecond, submitErr: errors.New("draining")}
	reg := newTaskRegistry(4, h.hooks())
	notice := backend.HostNotice{ExecutionID: "exec-1", Subagent: "Researcher", Reason: "could not start"}

	reg.EnqueueNotice("a", notice)
	require.Eventually(t, func() bool { return h.submitCount() == 1 }, 2*time.Second, 5*time.Millisecond)
	first := h.submitCalls()[0]
	h.setSubmitErr(nil)
	require.Eventually(t, func() bool { return h.submitCount() == 2 }, 2*time.Second, 5*time.Millisecond)
	submits := h.submitCalls()
	require.Equal(t, "subagent task notice: Researcher", submits[1].label)
	firstChildren, firstNotices := reg.TakeHostItem(first.itemID)
	require.Empty(t, firstChildren)
	require.Empty(t, firstNotices)
	children, notices := reg.TakeHostItem(submits[1].itemID)
	require.Empty(t, children)
	require.Equal(t, []backend.HostNotice{notice}, notices, "the failed write restores one notice, never duplicates")
	againChildren, againNotices := reg.TakeHostItem(submits[1].itemID)
	require.Empty(t, againChildren)
	require.Empty(t, againNotices)
}

func TestRegistryWakeSkipsWhileARunIsActive(t *testing.T) {
	h := &recordingHooks{wake: 40 * time.Millisecond}
	reg := newTaskRegistry(4, h.hooks())
	child := newChild("a", "exec-1")
	require.NoError(t, reg.Add(child))

	reg.ReportReady(child, doneResult("exec-1", "report"))
	reg.RunPreparing("a", "item-1")
	time.Sleep(120 * time.Millisecond)
	require.Empty(t, h.submitCalls())
	children, _ := reg.TakeInbox("a")
	require.Len(t, children, 1)
}

func TestRegistryWakeSubmitFailureRestoresReports(t *testing.T) {
	h := &recordingHooks{wake: 300 * time.Millisecond, submitErr: errors.New("draining")}
	reg := newTaskRegistry(4, h.hooks())
	child := newChild("a", "exec-1")
	require.NoError(t, reg.Add(child))

	reg.ReportReady(child, doneResult("exec-1", "report"))
	require.Eventually(t, func() bool { return h.submitCount() == 1 }, 2*time.Second, 5*time.Millisecond)

	// The failed submit returned the report to the inbox: nothing lost.
	restored, _ := reg.TakeInbox("a")
	require.Len(t, restored, 1)
	require.Equal(t, "exec-1", restored[0].ExecutionID)

	h.setSubmitErr(nil)
	reg.RestoreInbox("a", restored, nil)
	require.Eventually(t, func() bool { return h.submitCount() == 2 }, 2*time.Second, 5*time.Millisecond)
	submits := h.submitCalls()
	children, _ := reg.TakeHostItem(submits[1].itemID)
	require.Len(t, children, 1)
}

func TestRegistryChildFinishingAsRunEndsDeliversOnce(t *testing.T) {
	h := &recordingHooks{wake: 20 * time.Millisecond}
	reg := newTaskRegistry(4, h.hooks())
	child := newChild("a", "exec-1")
	require.NoError(t, reg.Add(child))

	reg.RunPreparing("a", "item-1")
	reg.ReportReady(child, doneResult("exec-1", "report"))
	reg.RunEnded("a", "item-1")

	require.Eventually(t, func() bool { return h.submitCount() == 1 }, time.Second, 5*time.Millisecond)
	children, _ := reg.TakeInbox("a")
	require.Empty(t, children)
	time.Sleep(80 * time.Millisecond)
	require.Equal(t, 1, h.submitCount())
}

func TestRegistryStopCancelsWithReason(t *testing.T) {
	h := &recordingHooks{wake: time.Hour}
	reg := newTaskRegistry(4, h.hooks())
	ctx, cancel := context.WithCancel(context.Background())
	child := newChild("a", "exec-1")
	child.cancel = cancel
	require.NoError(t, reg.Add(child))

	require.False(t, reg.Stop("b", "exec-1", taskStoppedByUser))
	require.NoError(t, ctx.Err()) // the foreign stop cancelled nothing
	require.True(t, reg.Stop("a", "exec-1", taskStoppedByModel))
	require.Error(t, ctx.Err())
	require.Equal(t, taskStoppedByModel, child.stopReason)

	// A report-ready child is not stopped.
	ready := newChild("a", "exec-2")
	require.NoError(t, reg.Add(ready))
	reg.ReportReady(ready, doneResult("exec-2", "report"))
	require.False(t, reg.Stop("a", "exec-2", taskStoppedByUser))
}

func TestRegistryJoinAppendsToChildInbox(t *testing.T) {
	h := &recordingHooks{wake: time.Hour}
	reg := newTaskRegistry(4, h.hooks())
	child := newChild("a", "exec-1")
	require.NoError(t, reg.Add(child))

	require.True(t, reg.Join("exec-1", joinedRequest{request: "also pricing", invocationID: "inv-1", itemID: "item-1", name: "Researcher"}))
	require.Equal(t, []joinedRequest{{request: "also pricing", invocationID: "inv-1", itemID: "item-1", name: "Researcher"}}, reg.TakeJoined(child))
	require.Empty(t, reg.TakeJoined(child))
	require.False(t, reg.Join("missing", joinedRequest{request: "x", invocationID: "inv-2"}))
}

func TestRegistryAwaitedTasksExposeWaitHandOverForOutcomeWrite(t *testing.T) {
	h := &recordingHooks{wake: time.Hour}
	reg := newTaskRegistry(4, h.hooks())
	child := newChild("a", "exec-1")
	require.NoError(t, reg.Add(child))

	w := reg.BeginWait("a", "inv-1", []string{"exec-1"})
	reg.ReportReady(child, doneResult("exec-1", "report"))
	<-w.Results()
	reg.EndWait(w)

	require.Equal(t, []backend.SubagentTask{{ExecutionID: "exec-1", RunNo: 1}}, reg.AwaitedTasks("inv-1"))
	reg.OutcomeCommitted("a", "inv-1")
	require.Empty(t, reg.AwaitedTasks("inv-1"))
	running, pending := reg.TaskState("exec-1")
	require.False(t, running)
	require.False(t, pending)
	children, _ := reg.TakeInbox("a")
	require.Empty(t, children)
}

func TestRegistryAbandonWaitReturnsCollectedToInbox(t *testing.T) {
	h := &recordingHooks{wake: time.Hour}
	reg := newTaskRegistry(4, h.hooks())
	child := newChild("a", "exec-1")
	require.NoError(t, reg.Add(child))

	w := reg.BeginWait("a", "inv-1", []string{"exec-1"})
	reg.ReportReady(child, doneResult("exec-1", "report"))
	<-w.Results()
	reg.AbandonWait("a", "inv-1")

	children, _ := reg.TakeInbox("a")
	require.Len(t, children, 1)
	reg.OutcomeCommitted("a", "inv-1")
	require.Empty(t, reg.AwaitedTasks("inv-1"))
}

func TestRegistryRunEndedRestoresUncommittedWaitHandOver(t *testing.T) {
	h := &recordingHooks{wake: time.Hour}
	reg := newTaskRegistry(4, h.hooks())
	child := newChild("a", "exec-1")
	require.NoError(t, reg.Add(child))

	reg.RunPreparing("a", "item-1")
	w := reg.BeginWait("a", "inv-1", []string{"exec-1"})
	reg.ReportReady(child, doneResult("exec-1", "report"))
	<-w.Results()
	reg.EndWait(w)
	reg.RunEnded("a", "item-1")

	children, _ := reg.TakeInbox("a")
	require.Len(t, children, 1)
}

func TestRegistryTaskLiveness(t *testing.T) {
	h := &recordingHooks{wake: time.Hour}
	reg := newTaskRegistry(4, h.hooks())
	child := newChild("a", "exec-1")
	require.NoError(t, reg.Add(child))

	running, pending := reg.TaskState("exec-1")
	require.True(t, running)
	require.False(t, pending)
	require.NotNil(t, reg.Lookup("exec-1"))
	require.Equal(t, []backend.LiveTask{
		{ExecutionID: "exec-1", Subagent: "Researcher", SubagentID: "researcher", Running: true},
	}, reg.LiveTasks("a"))

	reg.ReportReady(child, doneResult("exec-1", "done"))
	running, pending = reg.TaskState("exec-1")
	require.False(t, running)
	require.True(t, pending)
	require.Nil(t, reg.Lookup("exec-1"))
	require.Equal(t, []backend.LiveTask{
		{ExecutionID: "exec-1", Subagent: "Researcher", SubagentID: "researcher", Running: false},
	}, reg.LiveTasks("a"))

	// A new running turn on the same execution id keeps the earlier
	// undelivered report listed beside it.
	next := newChild("a", "exec-1")
	require.NoError(t, reg.Add(next))
	require.Equal(t, []backend.LiveTask{
		{ExecutionID: "exec-1", Subagent: "Researcher", SubagentID: "researcher", Running: true},
		{ExecutionID: "exec-1", Subagent: "Researcher", SubagentID: "researcher", Running: false},
	}, reg.LiveTasks("a"))

	running, pending = reg.TaskState("missing")
	require.False(t, running)
	require.False(t, pending)
	require.Empty(t, reg.LiveTasks("b"))
}

func TestManagerRegistryWiresHooks(t *testing.T) {
	sqlDB, err := sqlstore.OpenSQLite(":memory:")
	require.NoError(t, err)
	t.Cleanup(func() { _ = sqlDB.Close() })
	_, _, runs, err := backend.New(sqlDB, zerolog.Nop(), bytes.Repeat([]byte{0x42}, 32),
		backend.DefaultToolLimits(), "", nil, backend.OAuthConfig{}, "")
	require.NoError(t, err)

	tx, err := sqlDB.Begin()
	require.NoError(t, err)
	_, err = tx.Exec(`INSERT INTO agents (id, name, icon, soul_personality, soul_identity,
		operating_instructions, tools_context, active_thread_id)
		VALUES ('research', 'Research', 'globe', '', '', '', '', 'research-t1')`)
	require.NoError(t, err)
	_, err = tx.Exec(`INSERT INTO threads (id, agent_id) VALUES ('research-t1', 'research')`)
	require.NoError(t, err)
	require.NoError(t, tx.Commit())
	_, err = sqlDB.Exec(`INSERT INTO subagents (id, name, icon, calling_agent_description,
		soul_personality, soul_identity, operating_instructions, tools_context)
		VALUES ('librarian', 'Librarian', 'globe', 'Finds sources', 'patient', 'shelves', 'cite', 'card')`)
	require.NoError(t, err)
	_, err = sqlDB.Exec(`INSERT INTO agent_subagent_memberships (agent_id, subagent_id, enabled)
		VALUES ('research', 'librarian', 1)`)
	require.NoError(t, err)

	mgr := NewUserAgentManager(zerolog.Nop(), &UserAgentManagerOptions{Journal: runs, Tasks: runs})
	require.NotNil(t, mgr.registry)
	require.Equal(t, DefaultSubagentConcurrency, mgr.registry.cap)

	// hooks.Submit accepts a host item through the manager's admission.
	require.NoError(t, mgr.registry.hooks.Submit("research", "host-item-1", "subagent results: Librarian"))
	var kind string
	require.NoError(t, sqlDB.QueryRow(`SELECT kind FROM queue_items WHERE id = 'host-item-1'`).Scan(&kind))
	require.Equal(t, backend.ItemKindHost, kind)

}

func TestChildInboxAppendsJoinedRequests(t *testing.T) {
	h := &recordingHooks{wake: time.Hour}
	reg := newTaskRegistry(4, h.hooks())
	child := newChild("a", "exec-1")
	require.NoError(t, reg.Add(child))
	require.True(t, reg.Join("exec-1", joinedRequest{request: "b", invocationID: "inv-1"}))

	inbox := &childInbox{reg: reg, child: child}
	state := &adk.TypedChatModelAgentState[*schema.AgenticMessage]{}
	ctx, state, err := inbox.BeforeModelRewriteState(context.Background(), state, nil)
	require.NoError(t, err)
	require.NotNil(t, ctx)
	require.Len(t, state.Messages, 1)
	var text string
	for _, block := range state.Messages[0].ContentBlocks {
		if block != nil && block.UserInputText != nil {
			text += block.UserInputText.Text
		}
	}
	require.Equal(t, "b", text)

	_, state, err = inbox.BeforeModelRewriteState(context.Background(), state, nil)
	require.NoError(t, err)
	require.Len(t, state.Messages, 1, "a second call adds nothing")
}

func TestChildInboxMovesSavedJoinToTailWithoutDuplicate(t *testing.T) {
	h := &recordingHooks{wake: time.Hour}
	reg := newTaskRegistry(4, h.hooks())
	child := newChild("a", "exec-1")
	require.NoError(t, reg.Add(child))
	require.True(t, reg.Join("exec-1", joinedRequest{request: "joined request", invocationID: "inv-1"}))

	prior := schema.UserAgenticMessage("prior")
	saved := schema.UserAgenticMessage("joined request")
	saved.Extra = map[string]any{backend.ExtraParentInvocation: "inv-1"}
	state := &adk.TypedChatModelAgentState[*schema.AgenticMessage]{
		Messages: []*schema.AgenticMessage{prior, saved},
	}
	inbox := &childInbox{reg: reg, child: child}
	_, state, err := inbox.BeforeModelRewriteState(context.Background(), state, nil)
	require.NoError(t, err)
	require.Len(t, state.Messages, 2)
	require.Equal(t, "prior", registryUserText(state.Messages[0]))
	require.Equal(t, "joined request", registryUserText(state.Messages[1]))
	require.Equal(t, "inv-1", state.Messages[1].Extra[backend.ExtraParentInvocation])
}

// The saved join is already in the prior visible to the first model
// call: a later attach must not bind or append it again even after
// compaction replaced the raw row with its summary.
func TestChildInboxDoesNotRebindSavedJoinAfterCompaction(t *testing.T) {
	h := &recordingHooks{wake: time.Hour}
	reg := newTaskRegistry(4, h.hooks())
	child := newChild("a", "exec-1")
	require.NoError(t, reg.Add(child))
	prior := schema.UserAgenticMessage("prior")
	saved := schema.UserAgenticMessage("joined request")
	saved.Extra = map[string]any{backend.ExtraParentInvocation: "inv-1"}
	current := schema.UserAgenticMessage("current prompt")
	state := &adk.TypedChatModelAgentState[*schema.AgenticMessage]{
		Messages: []*schema.AgenticMessage{prior, saved, current},
	}
	host := &recordingCompactionHost{}
	compactor := &midLoopCompactor{
		host:               host,
		logger:             zerolog.Nop(),
		cfg:                backend.ResolvedModel{ContextWindowTokens: 10},
		olderMessages:      []*schema.AgenticMessage{prior, saved},
		olderPrefixCount:   2,
		olderIsSummaryOnly: false,
		checkAtBoundary:    true,
	}
	tasks := &attachCountTasks{}
	inbox := &childInbox{reg: reg, child: child, tasks: tasks, compactor: compactor}
	_, state, err := inbox.BeforeModelRewriteState(context.Background(), state, nil)
	require.NoError(t, err)

	_, state, err = compactor.BeforeModelRewriteState(context.Background(), state, nil)
	require.NoError(t, err)
	require.Equal(t, 1, host.summaries)
	require.Len(t, host.selected, 1)
	selectedSaved := 0
	for _, msg := range host.selected[0] {
		if msg == saved {
			selectedSaved++
		}
	}
	require.Equal(t, 1, selectedSaved, "rotation selected the saved join row")
	require.Len(t, state.Messages, 2, "summary plus the current prompt")

	require.True(t, reg.Join("exec-1", joinedRequest{
		request: "joined request", invocationID: "inv-1",
	}))
	_, state, err = inbox.BeforeModelRewriteState(context.Background(), state, nil)
	require.NoError(t, err)
	require.Zero(t, tasks.calls, "rotation must not make an accounted request bind again")
	require.Len(t, state.Messages, 2, "summary plus the current prompt, not a new join")
	require.Same(t, current, state.Messages[1])
}

type attachCountTasks struct {
	TaskStore
	calls int
}

func (s *attachCountTasks) AttachSavedJoinedRequest(context.Context, backend.SubagentTask,
	backend.SubagentTaskParent, string) error {
	s.calls++
	return nil
}

func TestChildInboxSkipsSavedJoinAlreadyVisibleAfterFirstHook(t *testing.T) {
	h := &recordingHooks{wake: time.Hour}
	reg := newTaskRegistry(4, h.hooks())
	child := newChild("a", "exec-1")
	require.NoError(t, reg.Add(child))
	prior := schema.UserAgenticMessage("prior")
	saved := schema.UserAgenticMessage("joined request")
	saved.Extra = map[string]any{backend.ExtraParentInvocation: "inv-1"}
	current := schema.UserAgenticMessage("current prompt")
	state := &adk.TypedChatModelAgentState[*schema.AgenticMessage]{
		Messages: []*schema.AgenticMessage{prior, saved, current},
	}
	host := &recordingCompactionHost{}
	compactor := &midLoopCompactor{
		host:               host,
		logger:             zerolog.Nop(),
		cfg:                backend.ResolvedModel{ContextWindowTokens: 10},
		olderMessages:      []*schema.AgenticMessage{prior, saved},
		olderPrefixCount:   2,
		olderIsSummaryOnly: false,
		checkAtBoundary:    true,
	}
	tasks := &attachCountTasks{}
	inbox := &childInbox{reg: reg, child: child, tasks: tasks, compactor: compactor}
	// The first model call's hook runs before the attach arrives: the
	// saved row in the prior is already visible to that call.
	_, state, err := inbox.BeforeModelRewriteState(context.Background(), state, nil)
	require.NoError(t, err)
	require.True(t, reg.Join("exec-1", joinedRequest{
		request: "joined request", invocationID: "inv-1",
	}))
	// The attach lands after the first call; the second hook must not
	// reorder or move the row, and the compactor boundary stays intact.
	_, state, err = inbox.BeforeModelRewriteState(context.Background(), state, nil)
	require.NoError(t, err)
	require.Zero(t, tasks.calls, "an already-visible saved join must not move its durable row")
	require.Len(t, state.Messages, 3)
	require.Same(t, saved, state.Messages[1],
		"the already-visible saved join stays in place instead of being fed again")

	_, state, err = compactor.BeforeModelRewriteState(context.Background(), state, nil)
	require.NoError(t, err)
	require.Equal(t, 1, host.summaries)
	require.Len(t, host.selected, 1)
	selfSaved := 0
	for _, msg := range host.selected[0] {
		if msg != nil && msg.Role == schema.AgenticRoleTypeUser {
			if id, ok := msg.Extra[backend.ExtraParentInvocation].(string); ok && id == "inv-1" {
				selfSaved++
			}
		}
	}
	require.Equal(t, 1, selfSaved, "rotation summarizes the unchanged saved request once")
	require.Len(t, state.Messages, 2, "summary plus the current prompt")
	require.Same(t, current, state.Messages[1])
}

type failAttachTasks struct {
	TaskStore
	failOn string
	err    error
	onFail func()
}

func (s *failAttachTasks) AttachSavedJoinedRequest(_ context.Context, _ backend.SubagentTask,
	parent backend.SubagentTaskParent, _ string) error {
	if parent.InvocationID == s.failOn {
		if s.onFail != nil {
			s.onFail()
		}
		return s.err
	}
	return nil
}

func TestChildInboxRestoresJoinedRequestsOnAttachFailure(t *testing.T) {
	h := &recordingHooks{wake: time.Hour}
	reg := newTaskRegistry(4, h.hooks())
	child := newChild("a", "exec-1")
	require.NoError(t, reg.Add(child))
	require.True(t, reg.Join("exec-1", joinedRequest{request: "already", invocationID: "inv-0"}))
	tasks := &failAttachTasks{failOn: "inv-2", err: errors.New("store down")}
	inbox := &childInbox{reg: reg, child: child, tasks: tasks}
	state := &adk.TypedChatModelAgentState[*schema.AgenticMessage]{}
	_, state, err := inbox.BeforeModelRewriteState(context.Background(), state, nil)
	require.NoError(t, err)
	require.Len(t, state.Messages, 1)
	preHook := append([]*schema.AgenticMessage(nil), state.Messages...)
	require.Equal(t, "already", registryUserText(preHook[0]))

	require.True(t, reg.Join("exec-1", joinedRequest{request: "already", invocationID: "inv-0"}))
	for _, j := range []joinedRequest{
		{request: "first", invocationID: "inv-1"},
		{request: "second", invocationID: "inv-2"},
		{request: "third", invocationID: "inv-3"},
	} {
		require.True(t, reg.Join("exec-1", j))
	}
	enqueued := false
	tasks.onFail = func() {
		enqueued = reg.Join("exec-1", joinedRequest{request: "fourth", invocationID: "inv-4"})
	}
	_, state, err = inbox.BeforeModelRewriteState(context.Background(), state, nil)
	require.Error(t, err)
	var writeErr *requiredWriteError
	require.ErrorAs(t, err, &writeErr)
	require.Contains(t, err.Error(), "bind joined request")
	require.True(t, enqueued)
	require.Len(t, state.Messages, len(preHook), "a failed bind leaves the pre-hook state unchanged")
	for i := range preHook {
		require.Same(t, preHook[i], state.Messages[i])
	}

	restored := reg.TakeJoined(child)
	ids := make([]string, len(restored))
	texts := make([]string, len(restored))
	for i, joined := range restored {
		ids[i] = joined.invocationID
		texts[i] = joined.request
	}
	require.Equal(t, []string{"inv-1", "inv-2", "inv-3", "inv-4"}, ids,
		"the entire unread batch is restored ahead of a concurrent join")
	require.Equal(t, []string{"first", "second", "third", "fourth"}, texts)
}

func registryUserText(msg *schema.AgenticMessage) string {
	var out strings.Builder
	for _, block := range msg.ContentBlocks {
		if block != nil && block.UserInputText != nil {
			out.WriteString(block.UserInputText.Text)
		}
	}
	return out.String()
}

// A stopped child releases a wait watching it with the stop's status and
// reason instead of holding the lane to the cap.
func TestRegistrySettledReleasesWaiter(t *testing.T) {
	h := &recordingHooks{wake: time.Hour}
	reg := newTaskRegistry(4, h.hooks())
	child := newChild("a", "exec-1")
	require.NoError(t, reg.Add(child))

	w := reg.BeginWait("a", "inv-1", []string{"exec-1"})
	reg.Settled(child, "stopped", taskStoppedByUser)
	select {
	case got := <-w.Results():
		require.Equal(t, "exec-1", got.ExecutionID)
		require.Equal(t, "stopped", got.Status)
		require.Equal(t, taskStoppedByUser, got.Reason)
		require.Empty(t, got.Response)
	case <-time.After(time.Second):
		t.Fatal("no result on the waiter channel")
	}
	reg.EndWait(w)
	reg.OutcomeCommitted("a", "inv-1")
	require.Empty(t, reg.AwaitedTasks("inv-1"), "a stopped turn has nothing to hand over")
	running, pending := reg.TaskState("exec-1")
	require.False(t, running)
	require.False(t, pending)
	children, _ := reg.TakeInbox("a")
	require.Empty(t, children)
}

// Two wait calls in one model turn each receive their own watched
// task's report and hand-over slot.
func TestRegistryParallelWaitsReceiveTheirOwnReports(t *testing.T) {
	h := &recordingHooks{wake: time.Hour}
	reg := newTaskRegistry(4, h.hooks())
	first := newChild("a", "exec-1")
	second := newChild("a", "exec-2")
	require.NoError(t, reg.Add(first))
	require.NoError(t, reg.Add(second))

	w1 := reg.BeginWait("a", "inv-1", []string{"exec-1"})
	w2 := reg.BeginWait("a", "inv-2", []string{"exec-2"})
	reg.ReportReady(second, doneResult("exec-2", "two"))
	reg.ReportReady(first, doneResult("exec-1", "one"))
	require.Equal(t, "one", (<-w1.Results()).Response)
	require.Equal(t, "two", (<-w2.Results()).Response)
	reg.EndWait(w1)
	reg.EndWait(w2)
	require.Equal(t, []backend.SubagentTask{{ExecutionID: "exec-1", RunNo: 1}}, reg.AwaitedTasks("inv-1"))
	require.Equal(t, []backend.SubagentTask{{ExecutionID: "exec-2", RunNo: 1}}, reg.AwaitedTasks("inv-2"))
	reg.OutcomeCommitted("a", "inv-1")
	reg.OutcomeCommitted("a", "inv-2")
	require.Empty(t, reg.AwaitedTasks("inv-1"))
	require.Empty(t, reg.AwaitedTasks("inv-2"))
	for _, id := range []string{"exec-1", "exec-2"} {
		running, pending := reg.TaskState(id)
		require.False(t, running)
		require.False(t, pending)
	}
}

// Two waits naming the same task: one takes the report and hands it
// over, the other is told the status without the report — never twice.
func TestRegistrySecondWaiterOnSameTaskGetsStatusOnly(t *testing.T) {
	h := &recordingHooks{wake: time.Hour}
	reg := newTaskRegistry(4, h.hooks())
	child := newChild("a", "exec-1")
	require.NoError(t, reg.Add(child))

	w1 := reg.BeginWait("a", "inv-1", []string{"exec-1"})
	w2 := reg.BeginWait("a", "inv-2", []string{"exec-1"})
	reg.ReportReady(child, doneResult("exec-1", "report"))

	got := []taskReport{(<-w1.Results()), (<-w2.Results())}
	reports := 0
	for _, rep := range got {
		require.Equal(t, "completed", rep.Status)
		if rep.Response == "report" {
			reports++
		}
	}
	require.Equal(t, 1, reports, "exactly one consumer takes the report body")
	winner, other := "inv-2", "inv-1"
	if got[0].Response == "report" {
		winner, other = "inv-1", "inv-2"
	}
	reg.EndWait(w1)
	reg.EndWait(w2)
	require.Equal(t, []backend.SubagentTask{{ExecutionID: "exec-1", RunNo: 1}}, reg.AwaitedTasks(winner))
	require.Empty(t, reg.AwaitedTasks(other))
	reg.OutcomeCommitted("a", "inv-1")
	reg.OutcomeCommitted("a", "inv-2")
	require.Empty(t, reg.AwaitedTasks("inv-1"))
	require.Empty(t, reg.AwaitedTasks("inv-2"))
}

// The idle wake gives up after a bounded number of failed deliveries;
// the reports stay in the inbox for the next run's hook, and a later
// run's activity re-arms one fresh window.
func TestRegistryWakeStopsAfterRepeatedFailures(t *testing.T) {
	h := &recordingHooks{wake: 10 * time.Millisecond, submitErr: errors.New("broken")}
	reg := newTaskRegistry(4, h.hooks())
	child := newChild("a", "exec-1")
	require.NoError(t, reg.Add(child))

	reg.ReportReady(child, doneResult("exec-1", "report"))
	require.Eventually(t, func() bool { return h.submitCount() == maxWakeAttempts }, 2*time.Second, 5*time.Millisecond)
	time.Sleep(80 * time.Millisecond)
	require.Equal(t, maxWakeAttempts, h.submitCount(), "the wake must stop retrying")

	h.mu.Lock()
	h.submitErr = nil
	h.mu.Unlock()
	reg.RunPreparing("a", "item-1")
	reg.RunStarted("a")
	reg.RunEnded("a", "item-1")
	require.Eventually(t, func() bool { return h.submitCount() == maxWakeAttempts+1 }, 2*time.Second, 5*time.Millisecond)
	submits := h.submitCalls()
	children, _ := reg.TakeHostItem(submits[len(submits)-1].itemID)
	require.Len(t, children, 1)
}

// The bound also covers a host item that was accepted and then failed
// downstream: the reports come back to the inbox and the item is
// retired, so the counter accumulates across cycles instead of resetting
// on each successful submit.
func TestRegistryWakeBoundCoversFailedHostRuns(t *testing.T) {
	h := &recordingHooks{wake: 5 * time.Millisecond}
	reg := newTaskRegistry(4, h.hooks())
	child := newChild("a", "exec-1")
	require.NoError(t, reg.Add(child))
	reg.ReportReady(child, doneResult("exec-1", "report"))

	for i := range maxWakeAttempts {
		var itemID string
		require.Eventually(t, func() bool {
			submits := h.submitCalls()
			if len(submits) <= i {
				return false
			}
			itemID = submits[i].itemID
			return true
		}, 2*time.Second, 2*time.Millisecond, "wake cycle %d", i+1)
		children, _ := reg.TakeHostItem(itemID)
		require.Len(t, children, 1)
		reg.RestoreInbox("a", children, nil)
	}
	time.Sleep(60 * time.Millisecond)
	require.Equal(t, maxWakeAttempts, h.submitCount(), "the wake stops past its bound")
	remaining, _ := reg.TakeInbox("a")
	require.Len(t, remaining, 1, "the report stays in the inbox for the next run's hook")
}

// A stop that reached the child before its report was announced wins:
// the report is refused, nothing is published, and the caller settles
// the turn stopped.
func TestRegistryReportReadyRefusesConcurrentlyStoppedChild(t *testing.T) {
	h := &recordingHooks{wake: time.Hour}
	reg := newTaskRegistry(4, h.hooks())
	child := newChild("a", "exec-1")
	require.NoError(t, reg.Add(child))
	w := reg.BeginWait("a", "inv-1", []string{"exec-1"})
	require.True(t, reg.Stop("a", "exec-1", taskStoppedByUser))

	require.False(t, reg.ReportReady(child, doneResult("exec-1", "done")), "the stop wins over the report")
	require.Empty(t, w.Results(), "no report was announced")
	running, pending := reg.TaskState("exec-1")
	require.True(t, running)
	require.False(t, pending)

	reg.Settled(child, "stopped", taskStoppedByUser)
	got := <-w.Results()
	require.Equal(t, "stopped", got.Status)
	require.Equal(t, taskStoppedByUser, got.Reason)
	children, _ := reg.TakeInbox("a")
	require.Empty(t, children)
}

// ReadyResult answers the waiting report of a turn that ended but was
// not handed over yet; a running or delivered task has none.
func TestRegistryReadyResultAnswersReportPendingTask(t *testing.T) {
	h := &recordingHooks{wake: time.Hour}
	reg := newTaskRegistry(4, h.hooks())
	child := newChild("a", "exec-1")
	require.NoError(t, reg.Add(child))
	_, ok := reg.ReadyResult("exec-1")
	require.False(t, ok)

	reg.ReportReady(child, doneResult("exec-1", "done"))
	res, ok := reg.ReadyResult("exec-1")
	require.True(t, ok)
	require.Equal(t, "completed", res.Status)
	require.Equal(t, "done", res.Body)
	require.False(t, reg.Stop("a", "exec-1", taskStoppedByUser), "a report-ready turn is not stoppable")

	reg.Delivered(child)
	_, ok = reg.ReadyResult("exec-1")
	require.False(t, ok)
}

// The compactor's pending-inbox measure counts the reports the hook will
// append at the next model call, and nothing before they are ready.
func TestRegistryPendingReportTokens(t *testing.T) {
	h := &recordingHooks{wake: time.Hour}
	reg := newTaskRegistry(4, h.hooks())
	child := newChild("a", "exec-1")
	require.NoError(t, reg.Add(child))

	require.Zero(t, reg.PendingReportTokens("a"))
	reg.ReportReady(child, doneResult("exec-1", "report body"))
	want := estimateWireTokens("", nil, []*schema.AgenticMessage{backend.SubagentResultMessage(doneResult("exec-1", "report body"))})
	require.Positive(t, want)
	require.Equal(t, want, reg.PendingReportTokens("a"))
	require.Zero(t, reg.PendingReportTokens("b"), "another agent's inbox is not counted")
	children, _ := reg.TakeInbox("a")
	require.Equal(t, "report body", children[0].Result.Body)
	require.Zero(t, reg.PendingReportTokens("a"), "a drained inbox appends nothing")
}

// A wait names the tasks running when it starts: a task started after
// its registration is never on its channel, so it is not named in the
// wait's result; that task reports through the inbox as usual.
func TestRegistryWaitNamesOnlyTasksRunningAtStart(t *testing.T) {
	h := &recordingHooks{wake: time.Hour}
	reg := newTaskRegistry(4, h.hooks())
	first := newChild("a", "exec-1")
	require.NoError(t, reg.Add(first))

	// The wait call snapshots Running() when it starts.
	var ids []string
	for _, child := range reg.Running("a") {
		ids = append(ids, child.ExecutionID)
	}
	require.Equal(t, []string{"exec-1"}, ids)
	w := reg.BeginWait("a", "inv-1", ids)

	// A task started after the wait began reports to the inbox, not the wait.
	later := newChild("a", "exec-2")
	require.NoError(t, reg.Add(later))
	reg.ReportReady(later, doneResult("exec-2", "later report"))
	select {
	case got := <-w.Results():
		t.Fatalf("a task started after the wait began reached the wait: %+v", got)
	case <-time.After(50 * time.Millisecond):
	}
	laterReports, _ := reg.TakeInbox("a")
	require.Len(t, laterReports, 1, "the later task reports through the inbox")

	reg.ReportReady(first, doneResult("exec-1", "first report"))
	select {
	case got := <-w.Results():
		require.Equal(t, "exec-1", got.ExecutionID)
		require.Equal(t, "first report", got.Response)
	case <-time.After(time.Second):
		t.Fatal("the watched task's report never reached the wait")
	}
	reg.EndWait(w)
	require.Equal(t, []backend.SubagentTask{{ExecutionID: "exec-1", RunNo: 1}}, reg.AwaitedTasks("inv-1"))
	reg.OutcomeCommitted("a", "inv-1")
	require.Empty(t, reg.AwaitedTasks("inv-1"))
}

// lookupStubTasks is a TaskStore whose only used method is the lookup,
// with an observer hook so a test can land a settlement or a report at a
// known point inside a wait call.
type lookupStubTasks struct {
	TaskStore
	onLookup  func(executionID string)
	onOwner   func(executionID string)
	byID      map[string]string
	lookupErr error
}

func (s lookupStubTasks) LookupSubagentTask(_ context.Context, executionID, _ string) (backend.SubagentTaskStatus, error) {
	if s.onLookup != nil {
		s.onLookup(executionID)
	}
	if s.lookupErr != nil {
		return backend.SubagentTaskStatus{}, s.lookupErr
	}
	subagentID := "researcher"
	if s.byID != nil {
		subagentID = s.byID[executionID]
	}
	return backend.SubagentTaskStatus{SubagentID: subagentID, Latest: backend.SubagentTaskLatest{Status: "running"}}, nil
}

func (s lookupStubTasks) GetSubagentTaskOwner(_ context.Context, executionID, _ string) (string, error) {
	if s.onOwner != nil {
		s.onOwner(executionID)
	}
	if s.lookupErr != nil {
		return "", s.lookupErr
	}
	subagentID := "researcher"
	if s.byID != nil {
		subagentID = s.byID[executionID]
	}
	return subagentID, nil
}

func (s lookupStubTasks) CheckSubagentTaskAccess(_ context.Context, _, _, _ string) error {
	return s.lookupErr
}

// A second wait that finds a report-ready task after another waiter
// already claimed its report must return the ended status without the
// report; the still-running row is not a terminal answer.
func TestWaitSecondConsumerReturnsFinishedStatusWhileReportOwned(t *testing.T) {
	h := &recordingHooks{wake: time.Hour}
	reg := newTaskRegistry(4, h.hooks())
	child := newChild("a", "exec-1")
	require.NoError(t, reg.Add(child))
	reg.ReportReady(child, doneResult("exec-1", "report"))
	claimed, ok := reg.TakeReport("a", "inv-1", "exec-1")
	require.True(t, ok, "the first waiter owns the report")
	require.NotNil(t, claimed.Result)

	set := &subagentToolset{
		refs:  []backend.SubagentRef{{ID: "researcher", Name: "Researcher"}},
		tasks: lookupStubTasks{}, reg: reg,
	}
	set.bind(backend.SubagentTaskParent{AgentID: "a", ItemID: "item-1"}, nil)
	ctx := backend.WithToolInvocationID(context.Background(), "inv-2")
	out, err := (&waitTool{set: set}).InvokableRun(ctx, `{"execution_ids":["exec-1"]}`)
	require.NoError(t, err)

	var reps []taskReport
	require.NoError(t, json.Unmarshal([]byte(out), &reps))
	require.Equal(t, []taskReport{{
		Subagent: "Researcher", ExecutionID: "exec-1", Status: "completed",
	}}, reps, "the losing waiter gets the status without the report")
	reg.OutcomeCommitted("a", "inv-1")
}

// A delivery between a task's status read and its registry state read
// must not turn a finished report into a stale running status.
func TestWaitRechecksStatusAfterDeliveryDuringStatusRead(t *testing.T) {
	h := &recordingHooks{wake: time.Hour}
	reg := newTaskRegistry(4, h.hooks())
	child := newChild("a", "exec-1")
	require.NoError(t, reg.Add(child))
	require.True(t, reg.ReportReady(child, doneResult("exec-1", "report")))
	tasks := lookupStubTasks{onLookup: func(string) {
		reg.Delivered(child)
	}}
	set := &subagentToolset{
		refs:  []backend.SubagentRef{{ID: "researcher", Name: "Researcher"}},
		tasks: tasks, reg: reg,
	}
	set.bind(backend.SubagentTaskParent{AgentID: "a", ItemID: "item-1"}, nil)
	ctx := backend.WithToolInvocationID(context.Background(), "inv-2")
	out, err := (&waitTool{set: set}).InvokableRun(ctx, `{"execution_ids":["exec-1"]}`)
	require.NoError(t, err)

	var reps []taskReport
	require.NoError(t, json.Unmarshal([]byte(out), &reps))
	require.Equal(t, []taskReport{{
		Subagent: "Researcher", ExecutionID: "exec-1", Status: "completed", Response: "report",
	}}, reps, "wait must not return the pre-delivery running status")
}

func TestReportReadyConcurrentWaitersKeepFailureReason(t *testing.T) {
	h := &recordingHooks{wake: time.Hour}
	reg := newTaskRegistry(4, h.hooks())
	child := newChild("a", "exec-1")
	require.NoError(t, reg.Add(child))
	w1 := reg.BeginWait("a", "inv-1", []string{"exec-1"})
	w2 := reg.BeginWait("a", "inv-2", []string{"exec-1"})
	require.True(t, reg.ReportReady(child, backend.SubagentTaskResult{
		ParentAgentID: "a", ExecutionID: "exec-1", RunNo: 1, Subagent: "Researcher",
		Status: "failed", Body: "provider unavailable",
	}))
	reports := []taskReport{<-w1.Results(), <-w2.Results()}
	require.Len(t, reports, 2)
	for _, rep := range reports {
		require.Equal(t, "failed", rep.Status)
		require.Equal(t, "provider unavailable", rep.Reason)
	}
}

// savedJoinLiveTasks reproduces a saved join row while a later live turn
// starts in the gap before startOrJoin reacquires the execution lock.
type savedJoinLiveTasks struct {
	TaskStore
	reg         *taskRegistry
	first       *liveChild
	second      *liveChild
	accessErr   error
	attachTask  backend.SubagentTask
	attachState backend.SubagentTaskParent
	attachID    string
	attached    bool
}

func (s *savedJoinLiveTasks) GetSubagentTaskOwner(context.Context, string, string) (string, error) {
	return "researcher", nil
}

func (s *savedJoinLiveTasks) CheckSubagentTaskAccess(context.Context, string, string, string) error {
	return s.accessErr
}

func (s *savedJoinLiveTasks) JoinSubagentTaskRun(context.Context, backend.SubagentTask, backend.SubagentTaskParent, string, string) error {
	go func() {
		unlock := s.reg.LockExecution("exec-1")
		s.reg.Settled(s.first, "stopped", "stopping")
		_ = s.reg.Add(s.second)
		unlock()
	}()
	return nil
}

func (s *savedJoinLiveTasks) AttachSavedJoinedRequest(_ context.Context, task backend.SubagentTask,
	parent backend.SubagentTaskParent, subagentID string) error {
	s.attachTask = task
	s.attachState = parent
	s.attachID = subagentID
	s.attached = true
	return nil
}

func TestSavedJoinFastPathDefersAttachToChildInbox(t *testing.T) {
	h := &recordingHooks{wake: time.Hour}
	reg := newTaskRegistry(4, h.hooks())
	first := newChild("a", "exec-1")
	require.NoError(t, reg.Add(first))
	require.True(t, reg.Stop("a", "exec-1", "stopping"))
	second := newChild("a", "exec-1")
	second.RunNo = 2
	tasks := &savedJoinLiveTasks{reg: reg, first: first, second: second}
	set := &subagentToolset{
		refs:   []backend.SubagentRef{{ID: "researcher", Name: "Researcher", Description: "Compares providers"}},
		tasks:  tasks,
		reg:    reg,
		logger: zerolog.Nop(),
	}
	set.bind(backend.SubagentTaskParent{AgentID: "a", ItemID: "item-1"}, nil)
	ctx := backend.WithToolInvocationID(context.Background(), "inv-A")
	out, err := (&taskTool{set: set}).InvokableRun(ctx, `{"execution_id":"exec-1","request":"after"}`)
	require.NoError(t, err)
	var env taskEnvelope
	require.NoError(t, json.Unmarshal([]byte(out), &env))
	require.Equal(t, "joined", env.Turn)
	require.False(t, tasks.attached,
		"the saved row stays where replay put it until the child inbox reads the join")
	joined := reg.TakeJoined(second)
	require.Len(t, joined, 1)
	require.Equal(t, "after", joined[0].request)
	require.Equal(t, "inv-A", joined[0].invocationID)
	require.True(t, reg.Join("exec-1", joined[0]))

	// When the row is not already visible to the child, consuming the
	// join attaches it once before the model sees the request.
	inbox := &childInbox{
		reg: reg, child: second, tasks: tasks,
		task: backend.SubagentTask{ExecutionID: "exec-1", RunNo: second.RunNo},
	}
	state := &adk.TypedChatModelAgentState[*schema.AgenticMessage]{}
	_, state, err = inbox.BeforeModelRewriteState(context.Background(), state, nil)
	require.NoError(t, err)
	require.True(t, tasks.attached)
	require.Equal(t, second.RunNo, tasks.attachTask.RunNo)
	require.Equal(t, "inv-A", tasks.attachState.InvocationID)
	require.Equal(t, "researcher", tasks.attachID)
	require.Len(t, state.Messages, 1)
}

// savedJoinReplayTasks models a saved join whose row was committed on
// run 1 and already replayed by a later run 2; the joining call reaches
// admission only after that later run has settled.
type savedJoinReplayTasks struct {
	*joinStubTasks
	onJoin func()
}

func (s *savedJoinReplayTasks) JoinSubagentTaskRun(context.Context, backend.SubagentTask,
	backend.SubagentTaskParent, string, string) error {
	if s.onJoin != nil {
		hook := s.onJoin
		s.onJoin = nil
		hook()
	}
	return nil
}

func TestSavedJoinAlreadyReplayedBySettledSuccessorDoesNotStartAnotherTurn(t *testing.T) {
	h := &recordingHooks{wake: time.Hour}
	reg := newTaskRegistry(4, h.hooks())
	first := newChild("a", "exec-1")
	require.NoError(t, reg.Add(first))
	require.True(t, reg.Stop("a", "exec-1", "stopping"))
	tasks := &savedJoinReplayTasks{joinStubTasks: &joinStubTasks{latest: 2}}
	tasks.onJoin = func() {
		reg.Settled(first, "stopped", "stopping")
	}
	set := &subagentToolset{
		refs:   []backend.SubagentRef{{ID: "researcher", Name: "Researcher", Description: "Compares providers"}},
		tasks:  tasks,
		reg:    reg,
		logger: zerolog.Nop(),
		cache:  stubSetupCache(),
	}
	set.bind(backend.SubagentTaskParent{AgentID: "a", ItemID: "item-1"}, nil)
	ctx := backend.WithToolInvocationID(context.Background(), "inv-join")
	out, err := (&taskTool{set: set}).InvokableRun(ctx, `{"execution_id":"exec-1","request":"after"}`)
	require.NoError(t, err)
	var env taskEnvelope
	require.NoError(t, json.Unmarshal([]byte(out), &env))
	require.Equal(t, "joined", env.Turn)
	require.Equal(t, "running", env.Status)
	require.Zero(t, tasks.startNextCount(), "a successor already replayed the saved join; no third turn starts")
	require.Equal(t, 1, tasks.latestCallCount())
	require.Zero(t, tasks.threadLoadCount(), "the saved row needs no history load for another start")
}

func TestTaskContinuationChecksAccessBeforeNameMismatch(t *testing.T) {
	for _, tc := range []struct {
		name      string
		accessErr error
		args      string
		want      string
	}{
		{
			name:      "unavailable with mismatched name",
			accessErr: backend.ErrSubagentUnavailable,
			args:      `{"execution_id":"exec-1","subagent":"Reviewer","request":"after"}`,
			want:      `task: execution "exec-1" not found for this agent`,
		},
		{
			name:      "unknown task with mismatched name",
			accessErr: backend.ErrUnknownTask,
			args:      `{"execution_id":"exec-1","subagent":"Reviewer","request":"after"}`,
			want:      `task: execution "exec-1" not found for this agent`,
		},
		{
			name: "live access allowed keeps mismatch",
			args: `{"execution_id":"exec-1","subagent":"Reviewer","request":"after"}`,
			want: `task: execution "exec-1" belongs to "Researcher", not "Reviewer"`,
		},
		{
			name: "unknown name keeps snapshot error",
			args: `{"execution_id":"exec-1","subagent":"Ghost","request":"after"}`,
			want: `task: unknown subagent "Ghost"`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := &recordingHooks{wake: time.Hour}
			reg := newTaskRegistry(4, h.hooks())
			child := newChild("a", "exec-1")
			require.NoError(t, reg.Add(child))
			tasks := &joinStubTasks{accessErr: tc.accessErr}
			set := &subagentToolset{
				refs: []backend.SubagentRef{
					{ID: "researcher", Name: "Researcher", Description: "Compares providers"},
					{ID: "reviewer", Name: "Reviewer", Description: "Reviews changes"},
				},
				tasks: tasks, reg: reg, logger: zerolog.Nop(),
			}
			set.bind(backend.SubagentTaskParent{AgentID: "a", ItemID: "item-1"}, nil)
			ctx := backend.WithToolInvocationID(context.Background(), "inv-1")
			_, err := (&taskTool{set: set}).InvokableRun(ctx, tc.args)
			require.EqualError(t, err, tc.want)
			require.Zero(t, tasks.startNextCount())
			require.Empty(t, reg.TakeJoined(child))
		})
	}
}

func TestSavedJoinWithDisabledSuccessorIsNotFound(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{name: "unavailable", err: backend.ErrSubagentUnavailable},
		{name: "unknown", err: backend.ErrUnknownTask},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := &recordingHooks{wake: time.Hour}
			reg := newTaskRegistry(4, h.hooks())
			first := newChild("a", "exec-1")
			require.NoError(t, reg.Add(first))
			require.True(t, reg.Stop("a", "exec-1", "stopping"))
			second := newChild("a", "exec-1")
			second.RunNo = 2
			tasks := &savedJoinLiveTasks{reg: reg, first: first, second: second, accessErr: tc.err}
			set := &subagentToolset{
				refs:   []backend.SubagentRef{{ID: "researcher", Name: "Researcher", Description: "Compares providers"}},
				tasks:  tasks,
				reg:    reg,
				logger: zerolog.Nop(),
			}
			set.bind(backend.SubagentTaskParent{AgentID: "a", ItemID: "item-1"}, nil)
			ctx := backend.WithToolInvocationID(context.Background(), "inv-A")
			out, err := (&taskTool{set: set}).InvokableRun(ctx, `{"execution_id":"exec-1","request":"after"}`)
			require.Empty(t, out)
			require.EqualError(t, err, `task: execution "exec-1" not found for this agent`)
			require.Empty(t, reg.TakeJoined(second))
			require.False(t, tasks.attached)
		})
	}
}

// The wait, stop and task tools reject JSON null and other non-object
// arguments before treating them as omitted fields.
func TestTaskToolsRejectNonObjectJSON(t *testing.T) {
	set := &subagentToolset{
		refs:   []backend.SubagentRef{{ID: "researcher", Name: "Researcher"}},
		tasks:  lookupStubTasks{},
		reg:    newTaskRegistry(4, (&recordingHooks{wake: time.Hour}).hooks()),
		logger: zerolog.Nop(),
	}
	set.bind(backend.SubagentTaskParent{AgentID: "a", ItemID: "item-1"}, nil)
	ctx := backend.WithToolInvocationID(context.Background(), "inv-1")
	for _, args := range []string{`null`, `[]`, `"x"`} {
		if _, err := (&waitTool{set: set}).InvokableRun(ctx, args); err == nil ||
			!strings.HasPrefix(err.Error(), "wait: arguments must be a JSON object:") {
			t.Fatalf("wait %s err = %v, want JSON object refusal", args, err)
		}
		if _, err := (&stopTool{set: set}).InvokableRun(ctx, args); err == nil ||
			!strings.HasPrefix(err.Error(), "stop: arguments must be a JSON object:") {
			t.Fatalf("stop %s err = %v, want JSON object refusal", args, err)
		}
		if _, err := (&taskTool{set: set}).InvokableRun(ctx, args); err == nil ||
			!strings.HasPrefix(err.Error(), "task: arguments must be a JSON object:") {
			t.Fatalf("task %s err = %v, want JSON object refusal", args, err)
		}
	}
}

// Store failures during lookup must not be reported as an unknown task:
// the model sees the cause so it can distinguish a missing id from a
// failed read.
func TestTaskToolsPreserveStoreLookupErrors(t *testing.T) {
	storeErr := errors.New("database is locked")
	set := &subagentToolset{
		refs:   []backend.SubagentRef{{ID: "researcher", Name: "Researcher"}},
		tasks:  lookupStubTasks{lookupErr: storeErr},
		reg:    newTaskRegistry(4, (&recordingHooks{wake: time.Hour}).hooks()),
		logger: zerolog.Nop(),
	}
	set.bind(backend.SubagentTaskParent{AgentID: "a", ItemID: "item-1"}, nil)
	ctx := backend.WithToolInvocationID(context.Background(), "inv-1")
	for name, invoke := range map[string]func() error{
		"wait": func() error {
			_, err := (&waitTool{set: set}).InvokableRun(ctx, `{"execution_ids":["exec-1"]}`)
			return err
		},
		"stop": func() error {
			_, err := (&stopTool{set: set}).InvokableRun(ctx, `{"execution_ids":["exec-1"]}`)
			return err
		},
		"task": func() error {
			_, err := (&taskTool{set: set}).InvokableRun(ctx, `{"execution_id":"exec-1","request":"go"}`)
			return err
		},
	} {
		err := invoke()
		require.ErrorIs(t, err, storeErr, "%s lookup error must be preserved", name)
		require.NotContains(t, err.Error(), "not found", "%s lookup error was mislabelled", name)
	}
}

func TestTaskToolsRejectOversizedExecutionIDs(t *testing.T) {
	set := &subagentToolset{
		refs:   []backend.SubagentRef{{ID: "researcher", Name: "Researcher"}},
		tasks:  lookupStubTasks{},
		reg:    newTaskRegistry(4, (&recordingHooks{wake: time.Hour}).hooks()),
		logger: zerolog.Nop(),
	}
	set.bind(backend.SubagentTaskParent{AgentID: "a", ItemID: "item-1"}, nil)
	ctx := backend.WithToolInvocationID(context.Background(), "inv-1")

	many := make([]string, maxExecutionIDs+1)
	for i := range many {
		many[i] = fmt.Sprintf("exec-%d", i)
	}
	manyJSON, err := json.Marshal(map[string]any{"execution_ids": many})
	require.NoError(t, err)
	for name, invoke := range map[string]func() (string, error){
		"wait": func() (string, error) { return (&waitTool{set: set}).InvokableRun(ctx, string(manyJSON)) },
		"stop": func() (string, error) { return (&stopTool{set: set}).InvokableRun(ctx, string(manyJSON)) },
	} {
		_, err := invoke()
		require.ErrorContains(t, err, name+": execution_ids accepts at most 64 ids")
	}

	long := strings.Repeat("x", maxExecutionIDBytes+1)
	for name, invoke := range map[string]func() (string, error){
		"wait": func() (string, error) {
			return (&waitTool{set: set}).InvokableRun(ctx, fmt.Sprintf(`{"execution_ids":[%q]}`, long))
		},
		"stop": func() (string, error) {
			return (&stopTool{set: set}).InvokableRun(ctx, fmt.Sprintf(`{"execution_ids":[%q]}`, long))
		},
		"task": func() (string, error) {
			return (&taskTool{set: set}).InvokableRun(ctx, fmt.Sprintf(`{"execution_id":%q,"request":"x"}`, long))
		},
	} {
		_, err := invoke()
		require.ErrorContains(t, err, name+": execution_id exceeds 256 bytes")
	}
}

type deliveredDuringLookupTasks struct {
	TaskStore
	reg     *taskRegistry
	child   *liveChild
	lookups int
}

func (s *deliveredDuringLookupTasks) GetSubagentTaskOwner(context.Context, string, string) (string, error) {
	return "researcher", nil
}

func (s *deliveredDuringLookupTasks) LookupSubagentTask(context.Context, string, string) (backend.SubagentTaskStatus, error) {
	s.lookups++
	// Another consumer delivers the pending report while a preliminary
	// status read was in flight; the snapshot still said running.
	s.reg.Delivered(s.child)
	return backend.SubagentTaskStatus{
		SubagentID: "researcher",
		Latest:     backend.SubagentTaskLatest{Status: "running"},
	}, nil
}

func TestStopAnswersPendingReportWithoutPreliminaryStatusRead(t *testing.T) {
	h := &recordingHooks{wake: time.Hour}
	reg := newTaskRegistry(4, h.hooks())
	child := newChild("a", "exec-1")
	require.NoError(t, reg.Add(child))
	require.True(t, reg.ReportReady(child, doneResult("exec-1", "done")))
	tasks := &deliveredDuringLookupTasks{reg: reg, child: child}
	set := &subagentToolset{
		refs:   []backend.SubagentRef{{ID: "researcher", Name: "Researcher"}},
		tasks:  tasks,
		reg:    reg,
		logger: zerolog.Nop(),
	}
	set.bind(backend.SubagentTaskParent{AgentID: "a", ItemID: "item-1"}, nil)

	out, err := (&stopTool{set: set}).InvokableRun(context.Background(),
		`{"execution_ids":["exec-1"]}`)
	require.NoError(t, err)
	require.Zero(t, tasks.lookups, "the ready report is classified without a preliminary status read")
	require.JSONEq(t, `[{"subagent":"Researcher","execution_id":"exec-1","status":"completed"}]`, out)
}

// A no-id wait filters out a still-running task whose subagent is no
// longer enabled for the calling agent instead of failing the whole call.
func TestWaitWithoutIDsSkipsDisabledRunningTask(t *testing.T) {
	h := &recordingHooks{wake: time.Hour}
	reg := newTaskRegistry(4, h.hooks())
	disabled := newChild("a", "exec-disabled")
	disabled.SubagentID = "disabled"
	enabled := newChild("a", "exec-enabled")
	enabled.SubagentID = "researcher"
	require.NoError(t, reg.Add(disabled))
	require.NoError(t, reg.Add(enabled))

	set := &subagentToolset{
		refs: []backend.SubagentRef{{ID: "researcher", Name: "Researcher"}},
		tasks: lookupStubTasks{byID: map[string]string{
			"exec-disabled": "disabled",
			"exec-enabled":  "researcher",
		}},
		reg: reg,
	}
	set.bind(backend.SubagentTaskParent{AgentID: "a", ItemID: "item-1"}, nil)
	ctx := backend.WithToolInvocationID(context.Background(), "inv-wait")
	out, err := (&waitTool{set: set, cap: 10 * time.Millisecond}).InvokableRun(ctx, `{}`)
	require.NoError(t, err)

	var reps []taskReport
	require.NoError(t, json.Unmarshal([]byte(out), &reps))
	require.Equal(t, []taskReport{{
		Subagent: "Researcher", ExecutionID: "exec-enabled", Status: "running",
	}}, reps, "only enabled running tasks are named by a no-id wait")
}

// A report claimed by the waiter just before the wait returns stays in
// the wait result: EndWait stops further claims and the envelope already
// queued on the waiter's channel is drained in, not discarded.
func TestWaitDrainsReportClaimedBeforeEnd(t *testing.T) {
	h := &recordingHooks{wake: time.Hour}
	reg := newTaskRegistry(4, h.hooks())
	childA := newChild("a", "exec-a")
	childB := newChild("a", "exec-b")
	require.NoError(t, reg.Add(childA))
	require.NoError(t, reg.Add(childB))

	owners, lookups := 0, 0
	tasks := lookupStubTasks{
		onOwner: func(executionID string) {
			owners++
			if owners == 2 && executionID == "exec-b" {
				// Before BeginWait: A settles without a report.
				reg.Settled(childA, "stopped", taskStoppedByUser)
			}
		},
		onLookup: func(executionID string) {
			lookups++
			if lookups == 1 && executionID == "exec-a" {
				// After BeginWait, on the re-check: B's report claims
				// this waiter's channel instead of the inbox.
				require.True(t, reg.ReportReady(childB, doneResult("exec-b", "report b")))
			}
		},
	}
	set := &subagentToolset{
		refs:  []backend.SubagentRef{{ID: "researcher", Name: "Researcher"}},
		tasks: tasks, reg: reg,
	}
	set.bind(backend.SubagentTaskParent{AgentID: "a", ItemID: "item-1"}, nil)
	ctx := backend.WithToolInvocationID(context.Background(), "inv-1")
	out, err := (&waitTool{set: set}).InvokableRun(ctx, `{"execution_ids":["exec-a","exec-b"]}`)
	require.NoError(t, err)

	var reps []taskReport
	require.NoError(t, json.Unmarshal([]byte(out), &reps))
	require.Equal(t, []taskReport{
		{Subagent: "Researcher", ExecutionID: "exec-a", Status: "running"},
		{Subagent: "Researcher", ExecutionID: "exec-b", Status: "completed", Response: "report b"},
	}, reps, "the report claimed before EndWait is in the wait result")

	require.Equal(t, []backend.SubagentTask{{ExecutionID: "exec-b", RunNo: 1}}, reg.AwaitedTasks("inv-1"))
	reg.OutcomeCommitted("a", "inv-1")
	require.Empty(t, reg.AwaitedTasks("inv-1"))
}

// codedStartError is a transient SQLite start failure carrying a raw
// result code, the class the follow-up starter retries.
type codedStartError struct{ code int }

func (e codedStartError) Error() string { return "sqlite transient start failure" }
func (e codedStartError) Code() int     { return e.code }

// joinStubTasks is a TaskStore whose useful methods are the thread
// load, the saved-invocation/latest-run lookups, and a counted next-turn
// start that declines before any turn runs.
type joinStubTasks struct {
	TaskStore
	starts    chan struct{}
	joinErr   error
	accessErr error

	mu          sync.Mutex
	latest      int64
	latestErr   error
	latestCalls int
	existing    backend.SubagentTask
	existingOK  bool
	existingErr error
	threadErrs  []error
	threadHook  func()
	threadCalls int
	nextCalls   int
	stopCalls   int
	nextTask    *backend.SubagentTask
	afterStart  func()
}

func (s *joinStubTasks) JoinSubagentTaskRun(context.Context, backend.SubagentTask, backend.SubagentTaskParent, string, string) error {
	return s.joinErr
}

func (s *joinStubTasks) AttachSavedJoinedRequest(context.Context, backend.SubagentTask, backend.SubagentTaskParent, string) error {
	return s.joinErr
}

func (s *joinStubTasks) LookupSubagentTask(context.Context, string, string) (backend.SubagentTaskStatus, error) {
	return backend.SubagentTaskStatus{SubagentID: "researcher"}, nil
}

func (s *joinStubTasks) GetSubagentTaskOwner(context.Context, string, string) (string, error) {
	return "researcher", nil
}

func (s *joinStubTasks) CheckSubagentTaskAccess(context.Context, string, string, string) error {
	return s.accessErr
}

func (s *joinStubTasks) SubagentTaskRunByParentInvocation(context.Context, string, string, string, string) (backend.SubagentTask, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.existing, s.existingOK, s.existingErr
}

func (s *joinStubTasks) LatestSubagentTaskRunNo(context.Context, string, string, string) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.latestCalls++
	if s.latestErr != nil {
		return 0, s.latestErr
	}
	if s.latest == 0 {
		return 1, nil
	}
	return s.latest, nil
}

func (s *joinStubTasks) GetSubagentTaskThread(context.Context, string, string, string) (backend.AgentThread, error) {
	s.mu.Lock()
	s.threadCalls++
	hook := s.threadHook
	var err error
	if len(s.threadErrs) > 0 {
		err = s.threadErrs[0]
		s.threadErrs = s.threadErrs[1:]
	}
	s.mu.Unlock()
	if hook != nil {
		hook()
	}
	if err != nil {
		return backend.AgentThread{}, err
	}
	return backend.AgentThread{}, nil
}

func (s *joinStubTasks) StartNextSubagentTaskTurn(context.Context, string, backend.SubagentTaskParent, string, string, []string) (*backend.SubagentTask, error) {
	s.mu.Lock()
	s.nextCalls++
	var next *backend.SubagentTask
	if s.nextTask != nil {
		copied := *s.nextTask
		next = &copied
	}
	afterStart := s.afterStart
	s.mu.Unlock()
	select {
	case s.starts <- struct{}{}:
	default:
	}
	if afterStart != nil {
		afterStart()
	}
	if next != nil {
		return next, nil
	}
	return nil, errors.New("start next turn declined")
}

func (s *joinStubTasks) ContinueSubagentTask(context.Context, string, backend.SubagentTaskParent, string, string) (*backend.SubagentTask, error) {
	return nil, errors.New("continue declined")
}

func (s *joinStubTasks) StopSubagentTaskRun(context.Context, backend.SubagentTask, string) error {
	s.mu.Lock()
	s.stopCalls++
	s.mu.Unlock()
	return nil
}

func (s *joinStubTasks) threadLoadCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.threadCalls
}

func (s *joinStubTasks) startNextCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.nextCalls
}

func (s *joinStubTasks) stopCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stopCalls
}

func (s *joinStubTasks) latestCallCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.latestCalls
}

func identityScrub(s string) string { return s }

func stubSetupRuntime() backend.SubagentRuntime {
	return backend.SubagentRuntime{
		Config: &apitypes.SubagentConfigWithIdentity{
			SubagentIdentity: apitypes.SubagentIdentity{ID: "researcher", Name: "Researcher"},
		},
		Model: backend.ResolvedModel{
			ProviderProtocol: apitypes.ProviderProtocolOpenAIResponses,
			BaseURL:          "http://127.0.0.1:1", Model: "child-model",
		},
	}
}

func stubSetupCache() *setupCache {
	return newSetupCache(func(context.Context, string, *apitypes.ModelEntry) (backend.SubagentRuntime, error) {
		return stubSetupRuntime(), nil
	}, nil)
}

func addUnreadJoined(t *testing.T, reg *taskRegistry, join joinedRequest) *liveChild {
	t.Helper()
	old := newChild("a", "exec-1")
	require.NoError(t, reg.Add(old))
	require.True(t, reg.Join("exec-1", join))
	require.True(t, reg.ReportReady(old, doneResult("exec-1", "first")))
	return old
}

func takeNotices(reg *taskRegistry, agentID string) []backend.HostNotice {
	_, notices := reg.TakeInbox(agentID)
	return notices
}

func TestStartJoinedTurnRetriesTransientStartupFailure(t *testing.T) {
	h := &recordingHooks{wake: time.Hour}
	reg := newTaskRegistry(4, h.hooks())
	setup := &subagentSetup{name: "Researcher", scrub: identityScrub}
	old := addUnreadJoined(t, reg, joinedRequest{request: "also pricing", invocationID: "inv-1"})
	tasks := &joinStubTasks{threadErrs: []error{codedStartError{code: 5}, backend.ErrSubagentUnavailable}}
	set := &subagentToolset{tasks: tasks, reg: reg, logger: zerolog.Nop(), cache: stubSetupCache()}
	set.bind(backend.SubagentTaskParent{AgentID: "a", ItemID: "item-1"}, nil)

	startJoinedTurn(context.Background(), set, old, setup, nil)

	require.Equal(t, 2, tasks.threadLoadCount(), "the transient failure is retried once before the definitive failure")
	require.Zero(t, tasks.startNextCount())
	notices := takeNotices(reg, "a")
	require.Len(t, notices, 1)
	require.Equal(t, "exec-1", notices[0].ExecutionID)
	require.Contains(t, notices[0].Reason, backend.ErrSubagentUnavailable.Error())
	require.Contains(t, userText(backend.HostNoticeMessage(notices[0])), "Continue task exec-1")
	require.Empty(t, reg.TakeJoined(old))
}

func TestStartJoinedTurnDefinitiveFailuresNotifyOnce(t *testing.T) {
	start := func(t *testing.T, reg *taskRegistry, setup *subagentSetup, join joinedRequest, tasks *joinStubTasks) *liveChild {
		t.Helper()
		old := addUnreadJoined(t, reg, join)
		set := &subagentToolset{tasks: tasks, reg: reg, logger: zerolog.Nop(), cache: stubSetupCache()}
		set.bind(backend.SubagentTaskParent{AgentID: "a", ItemID: "item-1"}, nil)
		startJoinedTurn(context.Background(), set, old, setup, nil)
		return old
	}

	t.Run("at cap", func(t *testing.T) {
		reg := newTaskRegistry(2, (&recordingHooks{wake: time.Hour}).hooks())
		setup := &subagentSetup{name: "Researcher", scrub: identityScrub}
		old := newChild("a", "exec-1")
		require.NoError(t, reg.Add(old))
		require.True(t, reg.Join("exec-1", joinedRequest{request: "also pricing", invocationID: "inv-1"}))
		otherReport := newChild("a", "exec-2")
		require.NoError(t, reg.Add(otherReport))
		require.True(t, reg.ReportReady(otherReport, doneResult("exec-2", "first")))
		otherLive := newChild("a", "exec-2")
		require.NoError(t, reg.Add(otherLive))
		require.True(t, reg.ReportReady(old, doneResult("exec-1", "first")))
		require.True(t, reg.AtCap("a", "exec-1"))

		tasks := &joinStubTasks{}
		set := &subagentToolset{tasks: tasks, reg: reg, logger: zerolog.Nop(), cache: stubSetupCache()}
		set.bind(backend.SubagentTaskParent{AgentID: "a", ItemID: "item-1"}, nil)
		startJoinedTurn(context.Background(), set, old, setup, nil)

		require.Zero(t, tasks.startNextCount())
		require.Zero(t, tasks.threadLoadCount())
		notices := takeNotices(reg, "a")
		require.Len(t, notices, 1)
		require.Contains(t, notices[0].Reason, "already running")
	})

	t.Run("deleted task", func(t *testing.T) {
		reg := newTaskRegistry(4, (&recordingHooks{wake: time.Hour}).hooks())
		setup := &subagentSetup{name: "Researcher", scrub: identityScrub}
		tasks := &joinStubTasks{latestErr: backend.ErrUnknownTask}
		old := start(t, reg, setup, joinedRequest{request: "also pricing", invocationID: "inv-1"}, tasks)

		require.Equal(t, 1, tasks.latestCallCount())
		require.Zero(t, tasks.threadLoadCount())
		require.Zero(t, tasks.startNextCount())
		notices := takeNotices(reg, "a")
		require.Len(t, notices, 1)
		require.Contains(t, notices[0].Reason, "not found")
		require.Empty(t, reg.TakeJoined(old))
	})

	t.Run("disabled subagent", func(t *testing.T) {
		reg := newTaskRegistry(4, (&recordingHooks{wake: time.Hour}).hooks())
		setup := &subagentSetup{name: "Researcher", scrub: identityScrub}
		tasks := &joinStubTasks{threadErrs: []error{backend.ErrSubagentUnavailable}}
		old := start(t, reg, setup, joinedRequest{request: "also pricing", invocationID: "inv-1"}, tasks)

		require.Equal(t, 1, tasks.threadLoadCount())
		require.Zero(t, tasks.startNextCount())
		notices := takeNotices(reg, "a")
		require.Len(t, notices, 1)
		require.Contains(t, notices[0].Reason, backend.ErrSubagentUnavailable.Error())
		require.Empty(t, reg.TakeJoined(old))
	})

	t.Run("missing runtime source", func(t *testing.T) {
		reg := newTaskRegistry(4, (&recordingHooks{wake: time.Hour}).hooks())
		setup := &subagentSetup{name: "Researcher", scrub: identityScrub}
		tasks := &joinStubTasks{}
		old := addUnreadJoined(t, reg, joinedRequest{request: "also pricing", invocationID: "inv-1"})
		set := &subagentToolset{tasks: tasks, reg: reg, logger: zerolog.Nop()}
		set.bind(backend.SubagentTaskParent{AgentID: "a", ItemID: "item-1"}, nil)
		startJoinedTurn(context.Background(), set, old, setup, nil)

		require.Equal(t, 1, tasks.threadLoadCount(), "history is read before setup resolution")
		require.Zero(t, tasks.startNextCount())
		notices := takeNotices(reg, "a")
		require.Len(t, notices, 1)
		require.Contains(t, notices[0].Reason, "runtime source")
		require.Empty(t, reg.TakeJoined(old))
	})

	t.Run("post-commit start failure", func(t *testing.T) {
		reg := newTaskRegistry(4, (&recordingHooks{wake: time.Hour}).hooks())
		setup := &subagentSetup{name: "Researcher", scrub: identityScrub}
		tasks := &joinStubTasks{nextTask: &backend.SubagentTask{ExecutionID: "exec-1", RunNo: 2}}
		tasks.afterStart = func() {
			require.NoError(t, reg.Add(newChild("a", "exec-1")))
		}
		old := start(t, reg, setup, joinedRequest{request: "also pricing", invocationID: "inv-1"}, tasks)

		require.Equal(t, 1, tasks.startNextCount(), "a committed start is never attempted again")
		require.Equal(t, 2, tasks.threadLoadCount(), "thread loaded before start and again after durable row movement")
		require.Equal(t, 1, tasks.stopCount(), "startChild retires the run it could not register")
		notices := takeNotices(reg, "a")
		require.Len(t, notices, 1)
		require.Contains(t, notices[0].Reason, "already live")
		require.Empty(t, reg.TakeJoined(old))
	})
}

func TestStartJoinedTurnSkipsWhenAnotherContinuationRan(t *testing.T) {
	h := &recordingHooks{wake: time.Hour}
	reg := newTaskRegistry(4, h.hooks())
	setup := &subagentSetup{name: "Researcher", scrub: identityScrub}
	old := addUnreadJoined(t, reg, joinedRequest{request: "also pricing", invocationID: "inv-1"})
	tasks := &joinStubTasks{latest: 2}
	set := &subagentToolset{tasks: tasks, reg: reg, logger: zerolog.Nop(), cache: stubSetupCache()}
	set.bind(backend.SubagentTaskParent{AgentID: "a", ItemID: "item-1"}, nil)

	startJoinedTurn(context.Background(), set, old, setup, nil)

	require.Zero(t, tasks.startNextCount())
	require.Zero(t, tasks.threadLoadCount())
	require.Equal(t, 1, tasks.latestCallCount())
	require.Empty(t, reg.TakeJoined(old))
	require.Empty(t, takeNotices(reg, "a"))
}

func TestStartJoinedTurnChecksSavedInvocationBeforeCommittingAgain(t *testing.T) {
	h := &recordingHooks{wake: time.Hour}
	reg := newTaskRegistry(4, h.hooks())
	setup := &subagentSetup{name: "Researcher", scrub: identityScrub}
	old := addUnreadJoined(t, reg, joinedRequest{request: "also pricing", invocationID: "inv-1"})
	tasks := &joinStubTasks{
		existing:   backend.SubagentTask{ExecutionID: "exec-1", RunNo: 2},
		existingOK: true,
		threadErrs: []error{backend.ErrSubagentUnavailable},
	}
	set := &subagentToolset{tasks: tasks, reg: reg, logger: zerolog.Nop(), cache: stubSetupCache()}
	set.bind(backend.SubagentTaskParent{AgentID: "a", ItemID: "item-1"}, nil)

	startJoinedTurn(context.Background(), set, old, setup, nil)

	require.Zero(t, tasks.startNextCount(), "the saved invocation's existing run is launched, never inserted again")
	require.Equal(t, 1, tasks.threadLoadCount())
	require.Equal(t, 1, tasks.latestCallCount())
	require.Equal(t, 1, tasks.stopCount(), "a launch that fails before Add retires the committed run")
	notices := takeNotices(reg, "a")
	require.Len(t, notices, 1)
	require.Contains(t, notices[0].Reason, backend.ErrSubagentUnavailable.Error())
	require.Empty(t, reg.TakeJoined(old))
}

func TestStartJoinedTurnLaunchesExistingRunWhenAtCap(t *testing.T) {
	h := &recordingHooks{wake: time.Hour}
	reg := newTaskRegistry(2, h.hooks())
	setup := &subagentSetup{name: "Researcher", scrub: identityScrub}
	old := newChild("a", "exec-1")
	require.NoError(t, reg.Add(old))
	require.True(t, reg.Join("exec-1", joinedRequest{request: "also pricing", invocationID: "inv-1"}))
	otherReport := newChild("a", "exec-2")
	require.NoError(t, reg.Add(otherReport))
	require.True(t, reg.ReportReady(otherReport, doneResult("exec-2", "first")))
	otherLive := newChild("a", "exec-2")
	require.NoError(t, reg.Add(otherLive))
	require.True(t, reg.ReportReady(old, doneResult("exec-1", "first")))
	require.True(t, reg.AtCap("a", "exec-1"))

	tasks := &joinStubTasks{
		existing:   backend.SubagentTask{ExecutionID: "exec-1", RunNo: 2},
		existingOK: true,
		latest:     2,
	}
	set := &subagentToolset{tasks: tasks, reg: reg, logger: zerolog.Nop(), cache: stubSetupCache()}
	set.bind(backend.SubagentTaskParent{AgentID: "a", ItemID: "item-1"}, nil)

	startJoinedTurn(context.Background(), set, old, setup, nil)

	require.Zero(t, tasks.startNextCount(), "the committed run is launched directly, never re-committed")
	require.Equal(t, 1, tasks.threadLoadCount(), "the committed run is launched despite the cap")
	require.Equal(t, 1, tasks.stopCount(), "Add refusing at cap retires the committed run")
	notices := takeNotices(reg, "a")
	require.Len(t, notices, 1)
	require.Contains(t, notices[0].Reason, "already running")
	require.Empty(t, reg.TakeJoined(old))
}

// A stale unlaunched run from an ambiguous commit must not be launched
// after another continuation committed and ran a newer run during the
// retry window; the stale row is retired instead.
func TestStartJoinedTurnSkipsStaleRunWhenAnotherContinuationRan(t *testing.T) {
	h := &recordingHooks{wake: time.Hour}
	reg := newTaskRegistry(4, h.hooks())
	setup := &subagentSetup{name: "Researcher", scrub: identityScrub}
	old := addUnreadJoined(t, reg, joinedRequest{request: "also pricing", invocationID: "inv-1"})
	tasks := &joinStubTasks{
		existing:   backend.SubagentTask{ExecutionID: "exec-1", RunNo: 2},
		existingOK: true,
		latest:     3,
		threadErrs: []error{backend.ErrSubagentUnavailable},
	}
	set := &subagentToolset{tasks: tasks, reg: reg, logger: zerolog.Nop(), cache: stubSetupCache()}
	set.bind(backend.SubagentTaskParent{AgentID: "a", ItemID: "item-1"}, nil)

	startJoinedTurn(context.Background(), set, old, setup, nil)

	require.Zero(t, tasks.startNextCount())
	require.Zero(t, tasks.threadLoadCount(), "the stale run is not launched")
	require.Equal(t, 1, tasks.stopCount(), "the stale unlaunched run is retired")
	require.Empty(t, takeNotices(reg, "a"))
	require.Empty(t, reg.TakeJoined(old))
}

// A live turn started by a concurrent continuation already loaded a
// thread carrying the saved joined rows: the detached next-turn start
// does not commit a second run for the execution id.
func TestStartJoinedTurnSkipsWhenLiveTurnExists(t *testing.T) {
	h := &recordingHooks{wake: time.Hour}
	reg := newTaskRegistry(4, h.hooks())
	old := newChild("a", "exec-1")
	require.NoError(t, reg.Add(old))
	require.True(t, reg.Join("exec-1", joinedRequest{request: "also pricing", invocationID: "inv-1"}))
	require.True(t, reg.ReportReady(old, doneResult("exec-1", "first")))
	live := newChild("a", "exec-1")
	require.NoError(t, reg.Add(live), "run 2 starts while run 1's report is pending")

	tasks := &joinStubTasks{starts: make(chan struct{}, 1)}
	set := &subagentToolset{tasks: tasks, reg: reg, logger: zerolog.Nop()}
	set.bind(backend.SubagentTaskParent{AgentID: "a", ItemID: "item-1"}, nil)
	startJoinedTurn(context.Background(), set, old, &subagentSetup{scrub: identityScrub}, nil)
	require.Empty(t, tasks.starts, "no second run is committed while a live turn exists")
	require.Empty(t, reg.TakeJoined(old), "the taken requests ride the live turn's replay")
	require.Empty(t, takeNotices(reg, "a"), "a live turn that already carries the rows needs no notice")
}

// The task tool and the detached next-turn start share one lock per
// execution id: no parent run and no turn end decide two turns for one
// execution id at once, and another execution id is never blocked
// behind it.
func TestTaskAndJoinedTurnShareTheExecutionTurnLock(t *testing.T) {
	h := &recordingHooks{wake: time.Hour}
	reg := newTaskRegistry(4, h.hooks())
	child := newChild("a", "exec-1")
	require.NoError(t, reg.Add(child))
	require.True(t, reg.Join("exec-1", joinedRequest{request: "also pricing", invocationID: "inv-1"}))
	require.True(t, reg.ReportReady(child, doneResult("exec-1", "first")))

	tasks := &joinStubTasks{starts: make(chan struct{}, 1)}
	set := &subagentToolset{
		refs:   []backend.SubagentRef{{ID: "researcher", Name: "Researcher", Description: "Compares providers"}},
		reg:    reg,
		tasks:  tasks,
		logger: zerolog.Nop(),
		cache: newSetupCache(func(context.Context, string, *apitypes.ModelEntry) (backend.SubagentRuntime, error) {
			return backend.SubagentRuntime{
				Config: &apitypes.SubagentConfigWithIdentity{
					SubagentIdentity: apitypes.SubagentIdentity{ID: "researcher", Name: "Researcher"},
				},
				Model: backend.ResolvedModel{
					ProviderProtocol: apitypes.ProviderProtocolOpenAIResponses,
					BaseURL:          "http://127.0.0.1:1", Model: "child-model",
				},
			}, nil
		}, nil),
	}
	set.bind(backend.SubagentTaskParent{AgentID: "a", ItemID: "item-1"}, nil)

	unlock := reg.LockExecution("exec-1")
	defer func() {
		// Unlock if an assertion fails before the explicit release.
		if unlock != nil {
			unlock()
		}
	}()
	joinedDone := make(chan struct{})
	go func() {
		defer close(joinedDone)
		startJoinedTurn(context.Background(), set, child, &subagentSetup{scrub: func(s string) string { return s }}, nil)
	}()
	taskDone := make(chan struct{})
	go func() {
		defer close(taskDone)
		_, _ = (&taskTool{set: set}).InvokableRun(context.Background(),
			`{"execution_id":"exec-1","request":"x"}`)
	}()
	select {
	case <-joinedDone:
		t.Fatal("the detached next turn ran without the execution turn lock")
	case <-taskDone:
		t.Fatal("the task tool ran without the execution turn lock")
	case <-time.After(50 * time.Millisecond):
	}
	// Another execution id's lock is independent: only the same
	// execution id waits behind the held one.
	other := make(chan func(), 1)
	go func() { other <- reg.LockExecution("exec-2") }()
	select {
	case unlockOther := <-other:
		unlockOther()
	case <-time.After(time.Second):
		t.Fatal("a held execution turn lock blocked another execution id")
	}
	unlock()
	unlock = nil
	select {
	case <-joinedDone:
	case <-time.After(2 * time.Second):
		t.Fatal("the detached next turn never proceeded after the lock released")
	}
	select {
	case <-taskDone:
	case <-time.After(2 * time.Second):
		t.Fatal("the task tool never proceeded after the lock released")
	}
	require.Len(t, tasks.starts, 1)
}

// TestStartJoinedTurnLeavesRowsForLaterWhenAtCap: when other live
// entries hold the agent at its cap, the detached next turn for an
// unread joined request commits nothing — a run committed here would
// only be refused by Add and marked stopped with the internal cap error;
// the request's durable row waits for a later continuation.
func TestStartJoinedTurnLeavesRowsForLaterWhenAtCap(t *testing.T) {
	h := &recordingHooks{wake: time.Hour}
	reg := newTaskRegistry(2, h.hooks())
	old := newChild("a", "exec-1")
	require.NoError(t, reg.Add(old))
	require.True(t, reg.Join("exec-1", joinedRequest{
		request: "also pricing", invocationID: "inv-1",
	}))
	otherReport := newChild("a", "exec-2")
	require.NoError(t, reg.Add(otherReport))
	require.True(t, reg.ReportReady(otherReport, doneResult("exec-2", "first")))
	otherLive := newChild("a", "exec-2")
	require.NoError(t, reg.Add(otherLive))
	require.True(t, reg.ReportReady(old, doneResult("exec-1", "first")))
	require.True(t, reg.AtCap("a", "exec-1"), "the other task's entries hold the agent at its cap")

	tasks := &joinStubTasks{starts: make(chan struct{}, 1)}
	set := &subagentToolset{tasks: tasks, reg: reg, logger: zerolog.Nop(), cache: stubSetupCache()}
	set.bind(backend.SubagentTaskParent{AgentID: "a", ItemID: "item-1"}, nil)
	startJoinedTurn(context.Background(), set, old, &subagentSetup{scrub: identityScrub}, nil)
	require.Empty(t, tasks.starts, "no run is committed for the unread joined request while at cap")
	notices := takeNotices(reg, "a")
	require.Len(t, notices, 1, "the parent is told the saved request could not start")
	require.Contains(t, notices[0].Reason, "already running")
	require.Empty(t, reg.TakeJoined(old), "the drained requests are not re-queued")
}

// Two callers contending for the same execution id serialize without
// leaving the per-execution lock entry behind once both release it.
func TestExecutionTurnLockReleasesItsMapEntry(t *testing.T) {
	h := &recordingHooks{wake: time.Hour}
	reg := newTaskRegistry(4, h.hooks())
	unlock := reg.LockExecution("exec-1")
	unlock()
	reg.turnLocksMu.Lock()
	defer reg.turnLocksMu.Unlock()
	require.Empty(t, reg.turnLocks)
}

// The manager's registry logs through the manager's logger instead of
// staying at the silent default, so idle-wake submit failures are
// observable.
func TestManagerRegistryUsesTheManagerLogger(t *testing.T) {
	logger := zerolog.New(io.Discard).Level(zerolog.DebugLevel)
	mgr := NewUserAgentManager(logger, nil)
	require.Equal(t, zerolog.DebugLevel, mgr.registry.logger.GetLevel())
}

// TestDeliverBootCarriesSubagentIdentityForNoIDList: a report the boot
// check hands over keeps its recorded subagent id on the live entry, so
// the no-id read lists it under the turn's enabled subagent boundary.
func TestDeliverBootCarriesSubagentIdentityForNoIDList(t *testing.T) {
	h := &recordingHooks{wake: time.Hour}
	reg := newTaskRegistry(4, h.hooks())
	require.NoError(t, reg.DeliverBoot("a", []backend.SubagentTaskResult{{
		ParentAgentID: "a", ExecutionID: "exec-boot", RunNo: 1,
		SubagentID: "researcher", Subagent: "Researcher", Status: "completed", Body: "saved report",
	}}))
	require.Equal(t, []backend.LiveTask{
		{ExecutionID: "exec-boot", Subagent: "Researcher", SubagentID: "researcher", Running: false},
	}, reg.LiveTasks("a"))

	read := backend.NewReadExecutionTool(nil, reg, "a", []string{"researcher"})
	out, err := read.InvokableRun(context.Background(), `{}`)
	require.NoError(t, err)
	require.JSONEq(t, `{"tasks":[{"execution_id":"exec-boot","subagent":"Researcher","running":false}]}`, out,
		"a boot-pending report is listed by its enabled subagent")
}

// TestTaskJoinStoreFailureIsReturnedNotTreatedAsSettled: only a run
// that is no longer running makes the join fall through to the next
// turn; any other save failure is returned as the join error and starts
// nothing.
func TestTaskJoinStoreFailureIsReturnedNotTreatedAsSettled(t *testing.T) {
	h := &recordingHooks{wake: time.Hour}
	reg := newTaskRegistry(4, h.hooks())
	child := newChild("a", "exec-1")
	require.NoError(t, reg.Add(child))

	tasks := &joinStubTasks{starts: make(chan struct{}, 1), joinErr: errors.New("store down")}
	set := &subagentToolset{
		refs:   []backend.SubagentRef{{ID: "researcher", Name: "Researcher", Description: "Compares providers"}},
		reg:    reg,
		tasks:  tasks,
		logger: zerolog.Nop(),
		cache: newSetupCache(func(context.Context, string, *apitypes.ModelEntry) (backend.SubagentRuntime, error) {
			return backend.SubagentRuntime{
				Config: &apitypes.SubagentConfigWithIdentity{
					SubagentIdentity: apitypes.SubagentIdentity{ID: "researcher", Name: "Researcher"},
				},
				Model: backend.ResolvedModel{
					ProviderProtocol: apitypes.ProviderProtocolOpenAIResponses,
					BaseURL:          "http://127.0.0.1:1", Model: "child-model",
				},
			}, nil
		}, nil),
	}
	set.bind(backend.SubagentTaskParent{AgentID: "a", ItemID: "item-1"}, nil)
	_, err := (&taskTool{set: set}).InvokableRun(context.Background(), `{"execution_id":"exec-1","request":"x"}`)
	require.EqualError(t, err, "task: join subagent task: store down")
	require.Empty(t, tasks.starts, "no next turn or continuation starts after a join store failure")
	require.Empty(t, reg.TakeJoined(child), "the failed join adds nothing to the child inbox")
}

func TestStartJoinedTurnChecksAccessBeforeSetup(t *testing.T) {
	h := &recordingHooks{wake: time.Hour}
	reg := newTaskRegistry(4, h.hooks())
	old := addUnreadJoined(t, reg, joinedRequest{request: "also pricing", invocationID: "inv-1"})
	tasks := &joinStubTasks{accessErr: backend.ErrSubagentUnavailable}
	setupCalls := 0
	cache := newSetupCache(func(context.Context, string, *apitypes.ModelEntry) (backend.SubagentRuntime, error) {
		setupCalls++
		return backend.SubagentRuntime{
			Config: &apitypes.SubagentConfigWithIdentity{
				SubagentIdentity: apitypes.SubagentIdentity{ID: "researcher", Name: "Researcher"},
			},
			Model: backend.ResolvedModel{
				ProviderProtocol: apitypes.ProviderProtocolOpenAIResponses,
				BaseURL:          "http://127.0.0.1:1", Model: "child-model",
			},
		}, nil
	}, nil)
	set := &subagentToolset{tasks: tasks, reg: reg, logger: zerolog.Nop(), cache: cache}
	set.bind(backend.SubagentTaskParent{AgentID: "a", ItemID: "item-1"}, nil)
	startJoinedTurn(context.Background(), set, old, &subagentSetup{name: "Researcher", scrub: identityScrub}, nil)
	require.Zero(t, setupCalls, "disabled membership is checked before runtime setup resolution")
	require.Zero(t, tasks.startNextCount())
	notices := takeNotices(reg, "a")
	require.Len(t, notices, 1)
	require.Contains(t, notices[0].Reason, backend.ErrSubagentUnavailable.Error())
}

func TestStartJoinedTurnLoadsHistoryBeforeSetupResolution(t *testing.T) {
	h := &recordingHooks{wake: time.Hour}
	reg := newTaskRegistry(4, h.hooks())
	old := addUnreadJoined(t, reg, joinedRequest{request: "also pricing", invocationID: "inv-1"})
	tasks := &joinStubTasks{threadErrs: []error{errors.New("history refused")}}
	setupCalls := 0
	cache := newSetupCache(func(context.Context, string, *apitypes.ModelEntry) (backend.SubagentRuntime, error) {
		setupCalls++
		return backend.SubagentRuntime{}, nil
	}, nil)
	set := &subagentToolset{tasks: tasks, reg: reg, logger: zerolog.Nop(), cache: cache}
	set.bind(backend.SubagentTaskParent{AgentID: "a", ItemID: "item-1"}, nil)

	startJoinedTurn(context.Background(), set, old, &subagentSetup{name: "Researcher", scrub: identityScrub}, nil)

	require.Equal(t, 1, tasks.threadLoadCount(), "the history load is attempted first")
	require.Zero(t, setupCalls, "a history refusal resolves no runtime setup")
	require.Zero(t, tasks.startNextCount())
	notices := takeNotices(reg, "a")
	require.Len(t, notices, 1)
	require.Contains(t, notices[0].Reason, "history refused")
}

type historyRefusingTasks struct {
	TaskStore
	threadErr   error
	threadCalls int
}

func (s *historyRefusingTasks) GetSubagentTaskOwner(context.Context, string, string) (string, error) {
	return "researcher", nil
}

func (s *historyRefusingTasks) CheckSubagentTaskAccess(context.Context, string, string, string) error {
	return nil
}

func (s *historyRefusingTasks) SubagentTaskRunByParentInvocation(context.Context, string, string, string, string) (backend.SubagentTask, bool, error) {
	return backend.SubagentTask{}, false, nil
}

func (s *historyRefusingTasks) LatestSubagentTaskRunNo(context.Context, string, string, string) (int64, error) {
	return 0, nil
}

func (s *historyRefusingTasks) GetSubagentTaskThread(context.Context, string, string, string) (backend.AgentThread, error) {
	s.threadCalls++
	return backend.AgentThread{}, s.threadErr
}

type otherStartTasks struct {
	TaskStore
	err error
}

func (s *otherStartTasks) StartSubagentTask(context.Context, string, backend.SubagentTaskParent, string, string) (*backend.SubagentTask, error) {
	return nil, s.err
}

func TestStartJoinedTurnSetupDoesNotBlockUnrelatedStart(t *testing.T) {
	errOtherStart := errors.New("other start refused")
	for _, tc := range []struct {
		name      string
		found     bool
		checkDone func(t *testing.T, tasks *joinStubTasks)
	}{
		{
			name: "uncommitted continuation",
			checkDone: func(t *testing.T, tasks *joinStubTasks) {
				require.Equal(t, 1, tasks.startNextCount())
			},
		},
		{
			name:  "found committed run",
			found: true,
			checkDone: func(t *testing.T, tasks *joinStubTasks) {
				require.Equal(t, 1, tasks.stopCount(), "Add refusing the committed run at cap retires it")
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := &recordingHooks{wake: time.Hour}
			regCap := 4
			if tc.found {
				regCap = 2
			}
			reg := newTaskRegistry(regCap, h.hooks())
			var (
				old   *liveChild
				tasks *joinStubTasks
			)
			if tc.found {
				old = newChild("a", "exec-1")
				require.NoError(t, reg.Add(old))
				require.True(t, reg.Join("exec-1", joinedRequest{request: "also pricing", invocationID: "inv-1"}))
				otherReport := newChild("a", "exec-2")
				require.NoError(t, reg.Add(otherReport))
				require.True(t, reg.ReportReady(otherReport, doneResult("exec-2", "first")))
				otherLive := newChild("a", "exec-2")
				require.NoError(t, reg.Add(otherLive))
				require.True(t, reg.ReportReady(old, doneResult("exec-1", "first")))
				require.True(t, reg.AtCap("a", "exec-1"))
				tasks = &joinStubTasks{
					existing:   backend.SubagentTask{ExecutionID: "exec-1", RunNo: 2},
					existingOK: true,
					latest:     2,
				}
			} else {
				old = addUnreadJoined(t, reg, joinedRequest{request: "also pricing", invocationID: "inv-1"})
				tasks = &joinStubTasks{starts: make(chan struct{}, 1)}
			}

			setupEntered := make(chan struct{})
			releaseSetup := make(chan struct{})
			var enterOnce, releaseOnce sync.Once
			release := func() { releaseOnce.Do(func() { close(releaseSetup) }) }
			base := stubSetupCache()
			cache := newSetupCache(func(ctx context.Context, id string, inherited *apitypes.ModelEntry) (backend.SubagentRuntime, error) {
				enterOnce.Do(func() { close(setupEntered) })
				<-releaseSetup
				return base.source(ctx, id, inherited)
			}, nil)
			set := &subagentToolset{tasks: tasks, reg: reg, logger: zerolog.Nop(), cache: cache}
			set.bind(backend.SubagentTaskParent{AgentID: "a", ItemID: "item-1"}, nil)

			aDone := make(chan struct{})
			go func() {
				defer close(aDone)
				startJoinedTurn(context.Background(), set, old, &subagentSetup{name: "Researcher", scrub: identityScrub}, nil)
			}()

			bFinished := make(chan struct{})
			var bErr error
			bStarted := false
			defer func() {
				release()
				select {
				case <-aDone:
				case <-time.After(5 * time.Second):
					t.Errorf("gated continuation did not finish after setup release")
				}
				if bStarted {
					select {
					case <-bFinished:
					case <-time.After(5 * time.Second):
						t.Errorf("unrelated start goroutine did not finish")
					}
				}
			}()

			select {
			case <-setupEntered:
			case <-time.After(5 * time.Second):
				t.Fatal("continuation setup was never reached")
			}
			require.Equal(t, 1, tasks.threadLoadCount(), "history loads before setup resolution")

			bTasks := &otherStartTasks{err: errOtherStart}
			bSet := &subagentToolset{
				refs:   []backend.SubagentRef{{ID: "researcher", Name: "Researcher", Description: "Compares providers"}},
				tasks:  bTasks,
				reg:    reg,
				logger: zerolog.Nop(),
				cache:  stubSetupCache(),
			}
			bSet.bind(backend.SubagentTaskParent{AgentID: "b", ItemID: "item-b"}, nil)
			bStarted = true
			go func() {
				defer close(bFinished)
				_, bErr = (&taskTool{set: bSet}).InvokableRun(context.Background(),
					`{"subagent":"Researcher","request":"other"}`)
			}()
			select {
			case <-bFinished:
				require.ErrorIs(t, bErr, errOtherStart)
			case <-time.After(5 * time.Second):
				t.Fatal("an unrelated agent's start blocked on the gated continuation setup")
			}

			release()
			select {
			case <-aDone:
			case <-time.After(5 * time.Second):
				t.Fatal("gated continuation did not finish after setup release")
			}
			tc.checkDone(t, tasks)
		})
	}
}

func TestContinuationRechecksCapAfterSetup(t *testing.T) {
	h := &recordingHooks{wake: time.Hour}
	reg := newTaskRegistry(1, h.hooks())
	tasks := &joinStubTasks{starts: make(chan struct{}, 1)}
	setupEntered := make(chan struct{})
	releaseSetup := make(chan struct{})
	var enterOnce, releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseSetup) }) }
	resolveSetup := func(context.Context) (*subagentSetup, error) {
		enterOnce.Do(func() { close(setupEntered) })
		<-releaseSetup
		return &subagentSetup{name: "Researcher", scrub: identityScrub}, nil
	}
	set := &subagentToolset{tasks: tasks, reg: reg, logger: zerolog.Nop()}

	unlock := reg.LockExecution("exec-1")
	defer unlock()
	done := make(chan struct{})
	var (
		child     *liveChild
		committed bool
		err       error
	)
	go func() {
		defer close(done)
		child, committed, err = set.startNextTaskTurn(context.Background(), continuationStart{
			executionID:   "exec-1",
			parent:        backend.SubagentTaskParent{AgentID: "a", ItemID: "item-1", InvocationID: "inv-1"},
			subagentID:    "researcher",
			resolveSetup:  resolveSetup,
			request:       "more",
			appendRequest: false,
		})
	}()
	defer func() {
		release()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Errorf("continuation starter did not finish after setup release")
		}
	}()

	select {
	case <-setupEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("continuation setup was never reached")
	}
	require.Equal(t, 1, tasks.threadLoadCount(), "history loads before setup resolution")
	require.NoError(t, reg.Add(newChild("a", "exec-2")))
	release()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("continuation starter did not finish after setup release")
	}
	var capErr errTaskCap
	require.ErrorAs(t, err, &capErr)
	require.Nil(t, child)
	require.False(t, committed)
	require.Zero(t, tasks.startNextCount(), "the cap is rechecked before committing the turn")
}

func TestTaskContinuationLoadsHistoryBeforeSetupResolution(t *testing.T) {
	for _, tc := range []struct {
		name      string
		threadErr error
		want      string
		exact     bool
	}{
		{name: "history refused", threadErr: errors.New("history refused"), want: "history refused"},
		{name: "deleted task", threadErr: backend.ErrUnknownTask, want: `task: execution "exec-1" not found for this agent`, exact: true},
		{name: "disabled subagent", threadErr: backend.ErrSubagentUnavailable, want: `task: execution "exec-1" not found for this agent`, exact: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := &recordingHooks{wake: time.Hour}
			reg := newTaskRegistry(4, h.hooks())
			tasks := &historyRefusingTasks{threadErr: tc.threadErr}
			setupCalls := 0
			cache := newSetupCache(func(context.Context, string, *apitypes.ModelEntry) (backend.SubagentRuntime, error) {
				setupCalls++
				return backend.SubagentRuntime{}, nil
			}, nil)
			set := &subagentToolset{
				refs:   []backend.SubagentRef{{ID: "researcher", Name: "Researcher"}},
				tasks:  tasks,
				reg:    reg,
				logger: zerolog.Nop(),
				cache:  cache,
			}
			set.bind(backend.SubagentTaskParent{AgentID: "a", ItemID: "item-1"}, nil)
			ctx := backend.WithToolInvocationID(context.Background(), "inv-1")
			_, err := (&taskTool{set: set}).InvokableRun(ctx, `{"execution_id":"exec-1","request":"more"}`)
			require.Error(t, err)
			if tc.exact {
				require.EqualError(t, err, tc.want)
			} else {
				require.Contains(t, err.Error(), tc.want)
			}
			require.Equal(t, 1, tasks.threadCalls, "the history load is attempted first")
			require.Zero(t, setupCalls, "a history refusal resolves no runtime setup")
		})
	}
}

func TestBeginDrainStopsWakeRearm(t *testing.T) {
	h := &recordingHooks{wake: time.Hour}
	reg := newTaskRegistry(4, h.hooks())
	child := newChild("a", "exec-1")
	require.NoError(t, reg.Add(child))
	reg.BeginDrain()
	reg.EnqueueNotice("a", backend.HostNotice{ExecutionID: "exec-1", Subagent: "Researcher", Reason: "saved"})
	reg.RestoreInbox("a", []*liveChild{child}, nil)

	reg.mu.Lock()
	timers := len(reg.timers)
	inbox := len(reg.inbox["a"])
	notices := len(reg.notices["a"])
	reg.mu.Unlock()
	require.Zero(t, timers, "draining registry does not rearm idle wake")
	require.Equal(t, 1, inbox)
	require.Equal(t, 1, notices)

	reg.wakeFired("a")
	require.Zero(t, h.submitCount(), "a wake firing after drain starts submits nothing")
}

func TestStartJoinedTurnDoesNotCommitRunDuringDrain(t *testing.T) {
	h := &recordingHooks{wake: time.Hour}
	reg := newTaskRegistry(4, h.hooks())
	old := addUnreadJoined(t, reg, joinedRequest{request: "also pricing", invocationID: "inv-1"})
	reg.BeginDrain()
	tasks := &joinStubTasks{nextTask: &backend.SubagentTask{ExecutionID: "exec-1", RunNo: 2}}
	set := &subagentToolset{tasks: tasks, reg: reg, logger: zerolog.Nop(), cache: stubSetupCache()}
	set.bind(backend.SubagentTaskParent{AgentID: "a", ItemID: "item-1"}, nil)
	startJoinedTurn(context.Background(), set, old, &subagentSetup{name: "Researcher", scrub: identityScrub}, nil)
	require.Zero(t, tasks.startNextCount(), "no next run commits after drain begins")
	notices := takeNotices(reg, "a")
	require.Len(t, notices, 1)
	require.Contains(t, notices[0].Reason, "gateway shutting down")
}

func TestStartNewRejectsDuringDrain(t *testing.T) {
	reg := newTaskRegistry(4, (&recordingHooks{wake: time.Hour}).hooks())
	reg.BeginDrain()
	set := &subagentToolset{
		refs:   []backend.SubagentRef{{ID: "researcher", Name: "Researcher", Description: "Compares providers"}},
		tasks:  &fakeTaskStore{ownerSubagent: "researcher"},
		reg:    reg,
		logger: zerolog.Nop(),
		cache:  stubSetupCache(),
	}
	set.bind(backend.SubagentTaskParent{AgentID: "a", ItemID: "item-1"}, nil)
	_, err := (&taskTool{set: set}).InvokableRun(context.Background(), `{"subagent":"Researcher","request":"go"}`)
	require.EqualError(t, err, "task: gateway shutting down")
}
