package agent

// The in-memory task registry: one live run per task id, the per-agent
// cap, lifecycle update routing (waiters, inbox, idle wake), stop, the
// follow-up starter, and the wait hand-over bookkeeping. The registry is
// the only source of liveness; nothing here touches the database except
// the manager hook wiring test.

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

type signalCall struct {
	agentID string
	started bool
	view    SubagentTaskView
}

// recordingHooks records every hook call the registry makes; each hook
// is called without the registry lock held.
type recordingHooks struct {
	mu        sync.Mutex
	wake      time.Duration
	submits   []submitCall
	signals   []signalCall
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
		Signal: func(agentID string, started bool, view SubagentTaskView) {
			h.mu.Lock()
			defer h.mu.Unlock()
			h.signals = append(h.signals, signalCall{agentID: agentID, started: started, view: view})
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

func (h *recordingHooks) signalCalls() []signalCall {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]signalCall(nil), h.signals...)
}

func (h *recordingHooks) resetSignals() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.signals = nil
}

// newChild builds one running liveChild with its own cancelable context.
func newChild(agentID, taskID string) *liveChild {
	return newChildRun(agentID, taskID, 1)
}

func newChildRun(agentID, taskID string, runID int64) *liveChild {
	_, cancel := context.WithCancel(context.Background())
	return &liveChild{
		AgentID: agentID, TaskID: taskID, RunID: runID,
		SubagentID: "researcher", SubagentName: "Researcher",
		Prompt: "compare providers", Model: "child-model",
		cancel: cancel, Done: make(chan struct{}),
	}
}

func doneResult(taskID, body string) backend.SubagentTaskResult {
	return doneResultRun(taskID, 1, body)
}

func doneResultRun(taskID string, runID int64, body string) backend.SubagentTaskResult {
	return backend.SubagentTaskResult{
		TaskID: taskID, RunID: runID, Subagent: "Researcher",
		Status: backend.TaskStatusCompleted, Body: body,
	}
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

func registryUserText(msg *schema.AgenticMessage) string {
	var out strings.Builder
	for _, block := range msg.ContentBlocks {
		if block != nil && block.UserInputText != nil {
			out.WriteString(block.UserInputText.Text)
		}
	}
	return out.String()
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

	// A delivered outcome frees a slot.
	child := reg.Lookup("exec-1")
	reg.ReportReady(child, doneResult("exec-1", "done"))
	reg.Delivered(child)
	require.False(t, reg.AtCap("a", ""))
	require.NoError(t, reg.Add(newChild("a", "exec-3")))
}

// A task's own undelivered outcome does not count against its next run:
// at the cap the follow-up still starts, while a new task is refused.
func TestRegistryNextTurnStartsAtCapWithOwnPendingReport(t *testing.T) {
	h := &recordingHooks{wake: time.Hour}
	reg := newTaskRegistry(1, h.hooks())
	child := newChild("a", "exec-1")
	require.NoError(t, reg.Add(child))
	reg.ReportReady(child, doneResult("exec-1", "done"))

	require.True(t, reg.AtCap("a", ""), "a new task counts the pending outcome")
	require.False(t, reg.AtCap("a", "exec-1"), "the task's own pending outcome is not held against its next run")
	require.NoError(t, reg.Add(newChild("a", "exec-1")), "the next run of the task starts at the cap")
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
			require.True(t, got.claimed)
			require.Equal(t, backend.TaskEventFinished, got.update.Event)
			require.Equal(t, "exec-1", got.update.TaskID)
			payload, ok := got.update.Payload.(backend.TaskFinishedPayload)
			require.True(t, ok)
			require.Equal(t, "completed", payload.Status)
			require.Equal(t, "report", payload.Report)
		case <-time.After(time.Second):
			t.Fatal("no result on the waiter channel")
		}
		require.Empty(t, reg.TakeInbox("a"))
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
		got := reg.TakeInbox("a")
		require.Len(t, got, 1)
		require.Equal(t, backend.TaskEventFinished, got[0].update.Event)
		require.Equal(t, "exec-1", got[0].update.TaskID)
	})

	t.Run("idle window joins updates into one host item", func(t *testing.T) {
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
		entries := reg.TakeHostItem(submits[0].itemID)
		require.Len(t, entries, 2)
		require.Equal(t, "exec-1", entries[0].update.TaskID)
		require.Equal(t, "exec-2", entries[1].update.TaskID)
	})
}

func TestRegistryNoticeRidesInboxAndHostItem(t *testing.T) {
	h := &recordingHooks{wake: 20 * time.Millisecond}
	reg := newTaskRegistry(4, h.hooks())
	notice := backend.HostNotice{TaskID: "exec-1", Subagent: "Researcher", Reason: "could not start"}

	reg.RunPreparing("a", "item-1")
	reg.EnqueueNotice("a", notice)
	time.Sleep(60 * time.Millisecond)
	require.Empty(t, h.submitCalls(), "an active run keeps notices for its next model call")

	entries := reg.TakeInbox("a")
	require.Len(t, entries, 1)
	require.NotNil(t, entries[0].notice)
	require.Equal(t, notice, *entries[0].notice)
	require.Empty(t, reg.TakeInbox("a"))

	reg.RestoreInbox("a", entries)
	reg.RunEnded("a", "item-1")
	require.Eventually(t, func() bool { return h.submitCount() == 1 }, 2*time.Second, 5*time.Millisecond)
	submits := h.submitCalls()
	require.Equal(t, "a", submits[0].agentID)
	require.Equal(t, "subagent task notice: Researcher", submits[0].label)
	hostEntries := reg.TakeHostItem(submits[0].itemID)
	require.Len(t, hostEntries, 1)
	require.Equal(t, notice, *hostEntries[0].notice)
}

func TestRegistryNoticeRestoresOnFailedHostItemWrite(t *testing.T) {
	h := &recordingHooks{wake: 20 * time.Millisecond, submitErr: errors.New("draining")}
	reg := newTaskRegistry(4, h.hooks())
	notice := backend.HostNotice{TaskID: "exec-1", Subagent: "Researcher", Reason: "could not start"}

	reg.EnqueueNotice("a", notice)
	require.Eventually(t, func() bool { return h.submitCount() == 1 }, 2*time.Second, 5*time.Millisecond)
	first := h.submitCalls()[0]
	h.setSubmitErr(nil)
	require.Eventually(t, func() bool { return h.submitCount() == 2 }, 2*time.Second, 5*time.Millisecond)
	submits := h.submitCalls()
	require.Equal(t, "subagent task notice: Researcher", submits[1].label)
	require.Empty(t, reg.TakeHostItem(first.itemID))
	entries := reg.TakeHostItem(submits[1].itemID)
	require.Len(t, entries, 1)
	require.Equal(t, notice, *entries[0].notice, "the failed write restores one notice, never duplicates")
	require.Empty(t, reg.TakeHostItem(submits[1].itemID))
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
	entries := reg.TakeInbox("a")
	require.Len(t, entries, 1)
}

func TestRegistryWakeSubmitFailureRestoresUpdates(t *testing.T) {
	h := &recordingHooks{wake: 300 * time.Millisecond, submitErr: errors.New("draining")}
	reg := newTaskRegistry(4, h.hooks())
	child := newChild("a", "exec-1")
	require.NoError(t, reg.Add(child))

	reg.ReportReady(child, doneResult("exec-1", "report"))
	require.Eventually(t, func() bool { return h.submitCount() == 1 }, 2*time.Second, 5*time.Millisecond)

	// The failed submit returned the update to the inbox: nothing lost.
	restored := reg.TakeInbox("a")
	require.Len(t, restored, 1)
	require.Equal(t, "exec-1", restored[0].update.TaskID)

	h.setSubmitErr(nil)
	reg.RestoreInbox("a", restored)
	require.Eventually(t, func() bool { return h.submitCount() == 2 }, 2*time.Second, 5*time.Millisecond)
	submits := h.submitCalls()
	entries := reg.TakeHostItem(submits[1].itemID)
	require.Len(t, entries, 1)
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
	require.Empty(t, reg.TakeInbox("a"))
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

	require.False(t, reg.Stop("b", "exec-1", backend.ReasonStoppedByUser))
	require.NoError(t, ctx.Err()) // the foreign stop cancelled nothing
	require.True(t, reg.Stop("a", "exec-1", backend.ReasonStoppedByModel))
	require.Error(t, ctx.Err())
	reason, ok := reg.StopReason(child)
	require.True(t, ok)
	require.Equal(t, backend.ReasonStoppedByModel, reason)

	// A report-ready child is not stopped.
	ready := newChild("a", "exec-2")
	require.NoError(t, reg.Add(ready))
	reg.ReportReady(ready, doneResult("exec-2", "report"))
	require.False(t, reg.Stop("a", "exec-2", backend.ReasonStoppedByUser))
}

// The lifecycle emission queues a run's finished outcome behind its own
// queued started: an active waiter gets the status only and the update
// remains in the inbox.
func TestReportReadyLeavesOutcomeBehindQueuedStarted(t *testing.T) {
	h := &recordingHooks{wake: time.Hour}
	reg := newTaskRegistry(4, h.hooks())
	child := newChildRun("a", "exec-1", 2)
	require.NoError(t, reg.Add(child))
	reg.emitTaskUpdate(backend.StartedUpdate("exec-1"), child, false)
	w := reg.BeginWait("a", "inv-1", []string{"exec-1"})
	require.True(t, reg.ReportReady(child, doneResultRun("exec-1", 2, "done")))
	select {
	case out := <-w.Results():
		require.False(t, out.claimed)
		require.Equal(t, backend.TaskStatus{TaskID: "exec-1", Status: backend.TaskStatusCompleted}, out.status)
	case <-time.After(time.Second):
		t.Fatal("waiter received no outcome")
	}
	require.Empty(t, reg.AwaitedTasks("inv-1"))
	entries := reg.TakeInbox("a")
	require.Len(t, entries, 2)
	require.Equal(t, backend.TaskEventStarted, entries[0].update.Event)
	require.Equal(t, backend.TaskEventFinished, entries[1].update.Event)
	reg.EndWait(w)
}

// An outcome held in a wait's hand-over slot is still queued until the
// wait outcome commits, so a continuation must not overtake it.
func TestHasQueuedUpdatesIncludesAwaitedUntilCommitted(t *testing.T) {
	h := &recordingHooks{wake: time.Hour}
	reg := newTaskRegistry(4, h.hooks())
	child := newChild("a", "exec-1")
	require.NoError(t, reg.Add(child))
	w := reg.BeginWait("a", "inv-1", []string{"exec-1"})
	require.True(t, reg.ReportReady(child, doneResult("exec-1", "done")))
	<-w.Results()
	require.True(t, reg.HasQueuedUpdates("a", "exec-1"))
	reg.OutcomeCommitted("a", "inv-1")
	require.False(t, reg.HasQueuedUpdates("a", "exec-1"))
	reg.EndWait(w)
}

// Parallel continue and wait: the wait claims an earlier finished
// outcome into its hand-over slot, and continue still returns accepted
// with its new started queued rather than overtaking that outcome.
func TestParallelContinueAndWaitKeepsEarlierFinishedFirst(t *testing.T) {
	ctx := context.Background()
	h := &recordingHooks{wake: time.Hour}
	reg := newTaskRegistry(4, h.hooks())
	_, d := childSetup(t, ctx)
	tasks := &childStore{
		prompts: []backend.SubagentTaskPrompt{{
			TaskID: "exec-1", Position: 1, Request: "next", ParentItemID: "item-1", ParentInvocationID: "inv-continue",
		}},
		nextTask: &backend.SubagentTask{TaskID: "exec-1", RunID: 2},
	}
	set := childToolset(reg, tasks)
	set.cache = newSetupCache(func(context.Context, string, *apitypes.ModelEntry) (backend.SubagentRuntime, error) {
		return stubSetupRuntime(), nil
	}, d.Factory())
	tool := &taskTool{set: set, waitCap: time.Second}
	child := newChildRun("a", "exec-1", 1)
	require.NoError(t, reg.Add(child))
	require.True(t, reg.ReportReady(child, doneResultRun("exec-1", 1, "first")))

	_, err := tool.InvokableRun(backend.WithToolInvocationID(ctx, "inv-wait"),
		`{"action":"wait","kind":"subagent","task_ids":["exec-1"]}`)
	require.NoError(t, err)
	require.True(t, reg.HasQueuedUpdates("a", "exec-1"), "wait claimed the earlier finished outcome")

	out, err := tool.InvokableRun(backend.WithToolInvocationID(ctx, "inv-continue"),
		`{"action":"continue","kind":"subagent","task_id":"exec-1","payload":{"prompt":"next"}}`)
	require.NoError(t, err)
	var status backend.TaskStatus
	require.NoError(t, json.Unmarshal([]byte(out), &status))
	require.Equal(t, backend.TaskStatus{TaskID: "exec-1", Status: backend.TaskStatusAccepted}, status)
	require.Equal(t, 1, tasks.enqueueCount())
	entries := reg.TakeInbox("a")
	require.NotEmpty(t, entries)
	require.Equal(t, backend.TaskEventStarted, entries[0].update.Event)
	require.Equal(t, "exec-1", entries[0].update.TaskID)
	require.Equal(t, int64(2), entries[0].runID)
	reg.OutcomeCommitted("a", "inv-wait")
	reg.WaitChildren()
}

// A second stop never overwrites the reason the first recorded: the
// user's stop stays "stopped by user" even if a model stop lands before
// settlement.
func TestRegistryStopKeepsFirstReason(t *testing.T) {
	h := &recordingHooks{wake: time.Hour}
	reg := newTaskRegistry(4, h.hooks())
	child := newChild("a", "exec-1")
	require.NoError(t, reg.Add(child))
	require.True(t, reg.Stop("a", "exec-1", backend.ReasonStoppedByUser))
	require.False(t, reg.Stop("a", "exec-1", backend.ReasonStoppedByModel), "the later stop did not record a reason")
	reason, _ := reg.StopReason(child)
	require.Equal(t, backend.ReasonStoppedByUser, reason)
}

func TestSettledSignalsCurrentLiveFollowUpView(t *testing.T) {
	h := &recordingHooks{wake: time.Hour}
	reg := newTaskRegistry(4, h.hooks())
	old := newChild("a", "exec-1")
	require.NoError(t, reg.Add(old))
	require.True(t, reg.Stop("a", "exec-1", backend.ReasonStoppedByModel))
	oldResult := doneResult("exec-1", "old")
	reg.mu.Lock()
	old.Result = &oldResult
	reg.mu.Unlock()
	next := newChildRun("a", "exec-1", 2)
	next.Prompt = "follow up"
	require.NoError(t, reg.Add(next))
	h.resetSignals()

	reg.Settled(old, backend.TaskStatusStopped)
	signals := h.signalCalls()
	require.Len(t, signals, 1)
	require.True(t, signals[0].started, "a live follow-up keeps the pill live")
	require.Equal(t, "exec-1", signals[0].view.TaskID)
	require.Equal(t, "follow up", signals[0].view.Prompt, "the live follow-up's view is signalled, not the ended old run")
}

func TestModelStopOnUserStoppingTaskReturnsStatusOnly(t *testing.T) {
	h := &recordingHooks{wake: time.Hour}
	reg := newTaskRegistry(4, h.hooks())
	child := newChild("a", "exec-1")
	require.NoError(t, reg.Add(child))
	require.True(t, reg.Stop("a", "exec-1", backend.ReasonStoppedByUser))
	close(child.Done)
	set := &subagentToolset{
		refs:  []backend.SubagentRef{{ID: "researcher", Name: "Researcher"}},
		tasks: lookupStubTasks{status: backend.TaskStatusStopped}, reg: reg,
	}
	set.bind(backend.SubagentTaskParent{AgentID: "a", ItemID: "item-1"}, nil)
	out, err := (&taskTool{set: set}).InvokableRun(
		backend.WithToolInvocationID(context.Background(), "inv-1"),
		`{"action":"stop","kind":"subagent","task_ids":["exec-1"]}`)
	require.NoError(t, err)
	require.JSONEq(t, `[{"task_id":"exec-1","status":"stopped"}]`, out)
	require.Empty(t, reg.TakeInbox("a"), "a repeated model stop emits no duplicate stopped notice")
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

	require.Equal(t, []backend.SubagentTask{{TaskID: "exec-1", RunID: 1}}, reg.AwaitedTasks("inv-1"))
	reg.OutcomeCommitted("a", "inv-1")
	require.Empty(t, reg.AwaitedTasks("inv-1"))
	running, pending := reg.TaskState("exec-1")
	require.False(t, running)
	require.False(t, pending)
	require.Empty(t, reg.TakeInbox("a"))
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

	entries := reg.TakeInbox("a")
	require.Len(t, entries, 1)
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

	entries := reg.TakeInbox("a")
	require.Len(t, entries, 1)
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
		{TaskID: "exec-1", Subagent: "Researcher", SubagentID: "researcher", Running: true},
	}, reg.LiveTasks("a"))

	reg.ReportReady(child, doneResult("exec-1", "done"))
	running, pending = reg.TaskState("exec-1")
	require.False(t, running)
	require.True(t, pending)
	require.Nil(t, reg.Lookup("exec-1"))
	require.Equal(t, []backend.LiveTask{
		{TaskID: "exec-1", Subagent: "Researcher", SubagentID: "researcher", Running: false},
	}, reg.LiveTasks("a"))

	// A new running run on the same task id keeps the earlier
	// undelivered outcome listed beside it.
	next := newChild("a", "exec-1")
	require.NoError(t, reg.Add(next))
	require.Equal(t, []backend.LiveTask{
		{TaskID: "exec-1", Subagent: "Researcher", SubagentID: "researcher", Running: true},
		{TaskID: "exec-1", Subagent: "Researcher", SubagentID: "researcher", Running: false},
	}, reg.LiveTasks("a"))

	running, pending = reg.TaskState("missing")
	require.False(t, running)
	require.False(t, pending)
	require.Empty(t, reg.LiveTasks("b"))
}

// The lifecycle emission is one FIFO queue: a finished update, then the
// next run's started, then that run's finished arrive in that order, and
// the signal reflects whether any run of the task is still live.
func TestEmitTaskUpdateQueuesInOrderAndSignals(t *testing.T) {
	h := &recordingHooks{wake: time.Hour}
	reg := newTaskRegistry(4, h.hooks())
	first := newChildRun("a", "task-7", 41)
	second := newChildRun("a", "task-7", 57)
	require.NoError(t, reg.Add(first))
	firstResult := doneResultRun("task-7", 41, "first")
	first.Result = &firstResult
	require.NoError(t, reg.Add(second))

	reg.emitTaskUpdate(backend.FinishedUpdate(*first.Result), first, true)
	reg.emitTaskUpdate(backend.StartedUpdate("task-7"), second, false)
	secondResult := doneResultRun("task-7", 57, "second")
	second.Result = &secondResult
	reg.emitTaskUpdate(backend.FinishedUpdate(*second.Result), second, true)

	entries := reg.TakeInbox("a")
	require.Len(t, entries, 3)
	require.Equal(t, []string{"finished", "started", "finished"},
		[]string{entries[0].update.Event, entries[1].update.Event, entries[2].update.Event})
	require.Equal(t, []int64{41, 57, 57}, []int64{entries[0].runID, entries[1].runID, entries[2].runID})
	require.NotNil(t, entries[0].child)
	require.Nil(t, entries[1].child, "only a finished update carries its hand-over run")
	require.NotNil(t, entries[2].child)
	require.True(t, entries[0].wake)
	require.False(t, entries[1].wake)
	require.True(t, entries[2].wake)

	signals := h.signalCalls()
	require.Len(t, signals, 3)
	require.Equal(t, []bool{true, true, false}, []bool{signals[0].started, signals[1].started, signals[2].started})
	require.Equal(t, "task-7", signals[0].view.TaskID)
}

// TestTakeReportTakesOldestOutcomeDespiteLiveFollowUp: wait takes the
// oldest pending outcome for the task in run-id order even while a
// newer run is live or ready, and never skips it for a newer one.
func TestTakeReportTakesOldestOutcomeDespiteLiveFollowUp(t *testing.T) {
	h := &recordingHooks{wake: time.Hour}
	reg := newTaskRegistry(4, h.hooks())
	old := newChildRun("a", "task-7", 41)
	require.NoError(t, reg.Add(old))
	require.True(t, reg.ReportReady(old, doneResultRun("task-7", 41, "old")))

	// A follow-up run goes live while the old outcome is still pending.
	next := newChildRun("a", "task-7", 57)
	require.NoError(t, reg.Add(next))

	got, ok := reg.TakeReport("a", "inv-1", "task-7")
	require.True(t, ok)
	require.Equal(t, int64(41), got.RunID, "the oldest pending outcome is taken even while the follow-up is live")
	reg.AbandonWait("a", "inv-1")

	// Both outcomes pending: the oldest wins again.
	require.True(t, reg.ReportReady(next, doneResultRun("task-7", 57, "new")))
	got, ok = reg.TakeReport("a", "inv-2", "task-7")
	require.True(t, ok)
	require.Equal(t, int64(41), got.RunID, "the second pending outcome never overtakes the first")
	got, ok = reg.TakeReport("a", "inv-2", "task-7")
	require.True(t, ok)
	require.Equal(t, int64(57), got.RunID)
}

// TestTakeReportRefusesWhileSameRunStartedIsQueued: an outcome whose
// run's started update is still queued is left in place for the inbox.
func TestTakeReportRefusesWhileSameRunStartedIsQueued(t *testing.T) {
	h := &recordingHooks{wake: time.Hour}
	reg := newTaskRegistry(4, h.hooks())
	child := newChildRun("a", "task-7", 41)
	require.NoError(t, reg.Add(child))
	reg.emitTaskUpdate(backend.StartedUpdate("task-7"), child, false)
	require.True(t, reg.ReportReady(child, doneResultRun("task-7", 41, "done")))

	_, ok := reg.TakeReport("a", "inv-1", "task-7")
	require.False(t, ok, "the outcome must not overtake its queued started")
	entries := reg.TakeInbox("a")
	require.Len(t, entries, 2, "started stays ahead of finished in the inbox")
	require.Equal(t, backend.TaskEventStarted, entries[0].update.Event)
	require.Equal(t, backend.TaskEventFinished, entries[1].update.Event)
	reg.inbox["a"] = entries[1:] // the started was delivered; the outcome waits
	got, ok := reg.TakeReport("a", "inv-2", "task-7")
	require.True(t, ok, "once the started is delivered the outcome can be claimed")
	require.Equal(t, int64(41), got.RunID)
}

// TestReportReadyWithLiveFollowUpSignalsStarted: an older run's outcome
// never signals the task ended while a follow-up run is live.
func TestReportReadyWithLiveFollowUpSignalsStarted(t *testing.T) {
	h := &recordingHooks{wake: time.Hour}
	reg := newTaskRegistry(4, h.hooks())
	old := newChildRun("a", "task-7", 41)
	require.NoError(t, reg.Add(old))
	// The older run's outcome is recorded but not announced yet; Add
	// accepts the follow-up run because the older entry is no longer a
	// running run.
	oldResult := doneResultRun("task-7", 41, "first")
	reg.mu.Lock()
	old.Result = &oldResult
	reg.mu.Unlock()
	next := newChildRun("a", "task-7", 57)
	require.NoError(t, reg.Add(next))
	h.resetSignals()

	require.True(t, reg.ReportReady(old, doneResultRun("task-7", 41, "first")))
	signals := h.signalCalls()
	require.Len(t, signals, 1)
	require.True(t, signals[0].started, "the older outcome must not remove the pill entry of the live follow-up run")
	require.Equal(t, "task-7", signals[0].view.TaskID)
}

// A start or stop update queued with wakeIfIdle false never opens the
// idle wake on its own; a wake-eligible finished update does.
func TestWakeRequiresWakeIfIdleEntry(t *testing.T) {
	h := &recordingHooks{wake: 20 * time.Millisecond}
	reg := newTaskRegistry(4, h.hooks())
	child := newChildRun("a", "task-7", 41)
	require.NoError(t, reg.Add(child))

	reg.emitTaskUpdate(backend.StartedUpdate("task-7"), child, false)
	reg.emitTaskUpdate(backend.StoppedUpdate("task-7", backend.ReasonStoppedByUser), child, false)
	time.Sleep(80 * time.Millisecond)
	require.Empty(t, h.submitCalls(), "started/stopped updates never open an idle wake")

	reg.emitTaskUpdate(backend.FinishedUpdate(doneResultRun("task-7", 41, "done")), child, true)
	require.Eventually(t, func() bool { return h.submitCount() == 1 }, 2*time.Second, 5*time.Millisecond)
}

// An explicit new thread drops queued stops and keeps every other
// entry, including notices.
func TestDropStopNoticesDropsOnlyStops(t *testing.T) {
	h := &recordingHooks{wake: time.Hour}
	reg := newTaskRegistry(4, h.hooks())
	child := newChildRun("a", "task-7", 41)
	require.NoError(t, reg.Add(child))
	reg.emitTaskUpdate(backend.StartedUpdate("task-7"), child, false)
	reg.emitTaskUpdate(backend.StoppedUpdate("task-8", backend.ReasonStoppedByUser), child, false)
	reg.EnqueueNotice("a", backend.HostNotice{TaskID: "task-9", Subagent: "Researcher", Reason: "saved"})

	reg.DropStopNotices("a")
	entries := reg.TakeInbox("a")
	require.Len(t, entries, 2)
	require.Equal(t, backend.TaskEventStarted, entries[0].update.Event)
	require.NotNil(t, entries[1].notice)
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

// A stopped child releases a wait watching it with a status-only answer
// and queues a stopped update for the user stop, never a report.
func TestRegistrySettledReleasesWaiter(t *testing.T) {
	h := &recordingHooks{wake: time.Hour}
	reg := newTaskRegistry(4, h.hooks())
	child := newChild("a", "exec-1")
	require.NoError(t, reg.Add(child))
	require.True(t, reg.Stop("a", "exec-1", backend.ReasonStoppedByUser))

	w := reg.BeginWait("a", "inv-1", []string{"exec-1"})
	reg.Settled(child, backend.TaskStatusStopped)
	select {
	case got := <-w.Results():
		require.False(t, got.claimed)
		require.Equal(t, backend.TaskStatus{TaskID: "exec-1", Status: "stopped"}, got.status)
	case <-time.After(time.Second):
		t.Fatal("no result on the waiter channel")
	}
	reg.EndWait(w)
	reg.OutcomeCommitted("a", "inv-1")
	require.Empty(t, reg.AwaitedTasks("inv-1"), "a stopped run has nothing to hand over")
	running, pending := reg.TaskState("exec-1")
	require.False(t, running)
	require.False(t, pending)
	entries := reg.TakeInbox("a")
	require.Len(t, entries, 1, "the user stop queues one stopped update")
	require.Equal(t, backend.TaskEventStopped, entries[0].update.Event)
	require.False(t, entries[0].wake)
	payload, ok := entries[0].update.Payload.(backend.TaskStoppedPayload)
	require.True(t, ok)
	require.Equal(t, backend.ReasonStoppedByUser, payload.Reason)
}

// A model stop answers its own call and queues no inbox notice.
func TestRegistryModelStopQueuesNoNotice(t *testing.T) {
	h := &recordingHooks{wake: time.Hour}
	reg := newTaskRegistry(4, h.hooks())
	child := newChild("a", "exec-1")
	require.NoError(t, reg.Add(child))
	require.True(t, reg.Stop("a", "exec-1", backend.ReasonStoppedByModel))
	reg.Settled(child, backend.TaskStatusStopped)
	require.Empty(t, reg.TakeInbox("a"))
}

// Two wait calls in one model turn each receive their own watched
// task's outcome and hand-over slot.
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
	out1 := <-w1.Results()
	out2 := <-w2.Results()
	require.True(t, out1.claimed)
	require.Equal(t, "one", out1.update.Payload.(backend.TaskFinishedPayload).Report)
	require.True(t, out2.claimed)
	require.Equal(t, "two", out2.update.Payload.(backend.TaskFinishedPayload).Report)
	reg.EndWait(w1)
	reg.EndWait(w2)
	require.Equal(t, []backend.SubagentTask{{TaskID: "exec-1", RunID: 1}}, reg.AwaitedTasks("inv-1"))
	require.Equal(t, []backend.SubagentTask{{TaskID: "exec-2", RunID: 1}}, reg.AwaitedTasks("inv-2"))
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

// Two waits naming the same task: one takes the finished update and
// hands it over, the other is told the status without the report —
// never twice.
func TestRegistrySecondWaiterOnSameTaskGetsStatusOnly(t *testing.T) {
	h := &recordingHooks{wake: time.Hour}
	reg := newTaskRegistry(4, h.hooks())
	child := newChild("a", "exec-1")
	require.NoError(t, reg.Add(child))

	w1 := reg.BeginWait("a", "inv-1", []string{"exec-1"})
	w2 := reg.BeginWait("a", "inv-2", []string{"exec-1"})
	reg.ReportReady(child, doneResult("exec-1", "report"))

	got := []waitOutcome{<-w1.Results(), <-w2.Results()}
	claimedUpdates := 0
	for _, out := range got {
		if out.claimed {
			claimedUpdates++
			require.Equal(t, "report", out.update.Payload.(backend.TaskFinishedPayload).Report)
		} else {
			require.Equal(t, backend.TaskStatus{TaskID: "exec-1", Status: "completed"}, out.status)
		}
	}
	require.Equal(t, 1, claimedUpdates, "exactly one consumer takes the report body")
	winner, other := "inv-2", "inv-1"
	if got[0].claimed {
		winner, other = "inv-1", "inv-2"
	}
	reg.EndWait(w1)
	reg.EndWait(w2)
	require.Equal(t, []backend.SubagentTask{{TaskID: "exec-1", RunID: 1}}, reg.AwaitedTasks(winner))
	require.Empty(t, reg.AwaitedTasks(other))
	reg.OutcomeCommitted("a", "inv-1")
	reg.OutcomeCommitted("a", "inv-2")
	require.Empty(t, reg.AwaitedTasks("inv-1"))
	require.Empty(t, reg.AwaitedTasks("inv-2"))
}

// The idle wake gives up after a bounded number of failed deliveries;
// the updates stay in the inbox for the next run's hook, and a later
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
	entries := reg.TakeHostItem(submits[len(submits)-1].itemID)
	require.Len(t, entries, 1)
}

// The bound also covers a host item that was accepted and then failed
// downstream: the entries come back to the inbox and the item is
// retired, so the counter accumulates across cycles instead of
// resetting on each successful submit.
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
		entries := reg.TakeHostItem(itemID)
		require.Len(t, entries, 1)
		reg.RestoreInbox("a", entries)
	}
	time.Sleep(60 * time.Millisecond)
	require.Equal(t, maxWakeAttempts, h.submitCount(), "the wake stops past its bound")
	remaining := reg.TakeInbox("a")
	require.Len(t, remaining, 1, "the update stays in the inbox for the next run's hook")
}

// A stop that reached the child before its outcome was announced wins:
// the outcome is refused, nothing is published, and the caller settles
// the run stopped.
func TestRegistryReportReadyRefusesConcurrentlyStoppedChild(t *testing.T) {
	h := &recordingHooks{wake: time.Hour}
	reg := newTaskRegistry(4, h.hooks())
	child := newChild("a", "exec-1")
	require.NoError(t, reg.Add(child))
	w := reg.BeginWait("a", "inv-1", []string{"exec-1"})
	require.True(t, reg.Stop("a", "exec-1", backend.ReasonStoppedByUser))

	require.False(t, reg.ReportReady(child, doneResult("exec-1", "done")), "the stop wins over the outcome")
	require.Empty(t, w.Results(), "no outcome was announced")
	running, pending := reg.TaskState("exec-1")
	require.True(t, running)
	require.False(t, pending)

	reg.Settled(child, backend.TaskStatusStopped)
	got := <-w.Results()
	require.False(t, got.claimed)
	require.Equal(t, "stopped", got.status.Status)
}

// ReadyResult answers the waiting outcome of a run that ended but was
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
	require.False(t, reg.Stop("a", "exec-1", backend.ReasonStoppedByUser), "a report-ready run is not stoppable")

	reg.Delivered(child)
	_, ok = reg.ReadyResult("exec-1")
	require.False(t, ok)
}

// The compactor's pending-inbox measure counts the updates the hook
// will append at the next model call, and nothing before they are
// ready.
func TestRegistryPendingReportTokens(t *testing.T) {
	h := &recordingHooks{wake: time.Hour}
	reg := newTaskRegistry(4, h.hooks())
	child := newChild("a", "exec-1")
	require.NoError(t, reg.Add(child))

	require.Zero(t, reg.PendingReportTokens("a"))
	reg.ReportReady(child, doneResult("exec-1", "report body"))
	want := estimateWireTokens("", nil, []*schema.AgenticMessage{backend.FinishedUpdate(doneResult("exec-1", "report body")).Message()})
	require.Positive(t, want)
	require.Equal(t, want, reg.PendingReportTokens("a"))
	require.Zero(t, reg.PendingReportTokens("b"), "another agent's inbox is not counted")
	entries := reg.TakeInbox("a")
	require.Equal(t, "report body", entries[0].child.Result.Body)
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

	var ids []string
	for _, child := range reg.Running("a") {
		ids = append(ids, child.TaskID)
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
	laterEntries := reg.TakeInbox("a")
	require.Len(t, laterEntries, 1, "the later task reports through the inbox")

	reg.ReportReady(first, doneResult("exec-1", "first report"))
	select {
	case got := <-w.Results():
		require.True(t, got.claimed)
		require.Equal(t, "exec-1", got.update.TaskID)
		require.Equal(t, "first report", got.update.Payload.(backend.TaskFinishedPayload).Report)
	case <-time.After(time.Second):
		t.Fatal("the watched task's report never reached the wait")
	}
	reg.EndWait(w)
	require.Equal(t, []backend.SubagentTask{{TaskID: "exec-1", RunID: 1}}, reg.AwaitedTasks("inv-1"))
	reg.OutcomeCommitted("a", "inv-1")
	require.Empty(t, reg.AwaitedTasks("inv-1"))
}

// lookupStubTasks is a TaskStore whose only used methods are the
// owner/lookup reads, with an observer hook so a test can land a
// settlement or a report at a known point inside a wait call.
type lookupStubTasks struct {
	TaskStore
	onLookup  func(taskID string)
	onOwner   func(taskID string)
	byID      map[string]string
	lookupErr error
	status    string
}

func (s lookupStubTasks) LookupSubagentTask(_ context.Context, taskID, _ string) (backend.SubagentTaskStatus, error) {
	if s.onLookup != nil {
		s.onLookup(taskID)
	}
	if s.lookupErr != nil {
		return backend.SubagentTaskStatus{}, s.lookupErr
	}
	subagentID := "researcher"
	if s.byID != nil {
		subagentID = s.byID[taskID]
	}
	status := s.status
	if status == "" {
		status = "running"
	}
	return backend.SubagentTaskStatus{SubagentID: subagentID, Latest: backend.SubagentTaskLatest{Status: status}}, nil
}

func (s lookupStubTasks) GetSubagentTaskOwner(_ context.Context, taskID, _ string) (string, error) {
	if s.onOwner != nil {
		s.onOwner(taskID)
	}
	if s.lookupErr != nil {
		return "", s.lookupErr
	}
	subagentID := "researcher"
	if s.byID != nil {
		subagentID = s.byID[taskID]
	}
	return subagentID, nil
}

func (s lookupStubTasks) CheckSubagentTaskAccess(_ context.Context, _, _, _ string) error {
	return s.lookupErr
}

// A second wait that finds a report-ready task after another waiter
// already claimed its outcome returns the ended status without the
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
	out, err := (&taskTool{set: set, waitCap: time.Second}).InvokableRun(ctx,
		`{"action":"wait","kind":"subagent","task_ids":["exec-1"]}`)
	require.NoError(t, err)
	require.JSONEq(t, `[{"task_id":"exec-1","status":"completed"}]`, out,
		"the losing waiter gets the status without the report")
	reg.OutcomeCommitted("a", "inv-1")
}

// A report claimed by the waiter before it returns is part of the wait
// result: an already queued channel outcome is drained in, not lost.
func TestWaitRechecksAndClaimsReportReadyTask(t *testing.T) {
	h := &recordingHooks{wake: time.Hour}
	reg := newTaskRegistry(4, h.hooks())
	child := newChild("a", "exec-1")
	require.NoError(t, reg.Add(child))
	require.True(t, reg.ReportReady(child, doneResult("exec-1", "report")))
	set := &subagentToolset{
		refs:  []backend.SubagentRef{{ID: "researcher", Name: "Researcher"}},
		tasks: lookupStubTasks{}, reg: reg,
	}
	set.bind(backend.SubagentTaskParent{AgentID: "a", ItemID: "item-1"}, nil)
	ctx := backend.WithToolInvocationID(context.Background(), "inv-2")
	out, err := (&taskTool{set: set, waitCap: time.Second}).InvokableRun(ctx,
		`{"action":"wait","kind":"subagent","task_ids":["exec-1"]}`)
	require.NoError(t, err)
	var updates []backend.TaskUpdate
	require.NoError(t, json.Unmarshal([]byte(out), &updates))
	require.Len(t, updates, 1)
	require.Equal(t, backend.TaskEventFinished, updates[0].Event)
	require.Equal(t, "report", updates[0].Payload.(map[string]any)["report"])
}

func TestReportReadyConcurrentWaitersKeepStatusOnLoser(t *testing.T) {
	h := &recordingHooks{wake: time.Hour}
	reg := newTaskRegistry(4, h.hooks())
	child := newChild("a", "exec-1")
	require.NoError(t, reg.Add(child))
	w1 := reg.BeginWait("a", "inv-1", []string{"exec-1"})
	w2 := reg.BeginWait("a", "inv-2", []string{"exec-1"})
	require.True(t, reg.ReportReady(child, backend.SubagentTaskResult{
		ParentAgentID: "a", TaskID: "exec-1", RunID: 1, Subagent: "Researcher",
		Status: backend.TaskStatusFailed, Body: "provider unavailable",
	}))
	outs := []waitOutcome{<-w1.Results(), <-w2.Results()}
	require.Len(t, outs, 2)
	claimed := 0
	for _, out := range outs {
		if out.claimed {
			claimed++
			payload := out.update.Payload.(backend.TaskFinishedPayload)
			require.Equal(t, "failed", payload.Status)
			require.Equal(t, "provider unavailable", payload.Reason)
		} else {
			require.Equal(t, backend.TaskStatus{TaskID: "exec-1", Status: "failed"}, out.status)
		}
	}
	require.Equal(t, 1, claimed)
}

// The wait and stop actions reject JSON null and other non-object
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
	tool := &taskTool{set: set}
	for _, args := range []string{`null`, `[]`, `"x"`} {
		if _, err := tool.InvokableRun(ctx, args); err == nil ||
			!strings.HasPrefix(err.Error(), "task: arguments must be a JSON object") {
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
	tool := &taskTool{set: set}
	for name, args := range map[string]string{
		"wait":     `{"action":"wait","kind":"subagent","task_ids":["exec-1"]}`,
		"stop":     `{"action":"stop","kind":"subagent","task_ids":["exec-1"]}`,
		"read":     `{"action":"read","kind":"subagent","task_id":"exec-1"}`,
		"continue": `{"action":"continue","kind":"subagent","task_id":"exec-1","payload":{"prompt":"go"}}`,
	} {
		_, err := tool.InvokableRun(ctx, args)
		require.ErrorIs(t, err, storeErr, "%s lookup error must be preserved", name)
		require.NotContains(t, err.Error(), "not found", "%s lookup error was mislabelled", name)
	}
}

func TestTaskToolsRejectOversizedTaskIDs(t *testing.T) {
	set := &subagentToolset{
		refs:   []backend.SubagentRef{{ID: "researcher", Name: "Researcher"}},
		tasks:  lookupStubTasks{},
		reg:    newTaskRegistry(4, (&recordingHooks{wake: time.Hour}).hooks()),
		logger: zerolog.Nop(),
	}
	set.bind(backend.SubagentTaskParent{AgentID: "a", ItemID: "item-1"}, nil)
	ctx := backend.WithToolInvocationID(context.Background(), "inv-1")
	tool := &taskTool{set: set}

	many := make([]string, maxTaskIDs+1)
	for i := range many {
		many[i] = fmt.Sprintf("task-%d", i)
	}
	manyIDs, err := json.Marshal(many)
	require.NoError(t, err)
	for _, action := range []string{"wait", "stop"} {
		_, err := tool.InvokableRun(ctx, fmt.Sprintf(`{"action":%q,"kind":"subagent","task_ids":%s}`, action, manyIDs))
		require.ErrorContains(t, err, "task_ids accepts at most 64 ids")
	}

	long := strings.Repeat("x", maxTaskIDBytes+1)
	for name, args := range map[string]string{
		"wait":     fmt.Sprintf(`{"action":"wait","kind":"subagent","task_ids":[%q]}`, long),
		"stop":     fmt.Sprintf(`{"action":"stop","kind":"subagent","task_ids":[%q]}`, long),
		"read":     fmt.Sprintf(`{"action":"read","kind":"subagent","task_id":%q}`, long),
		"continue": fmt.Sprintf(`{"action":"continue","kind":"subagent","task_id":%q,"payload":{"prompt":"x"}}`, long),
	} {
		_, err := tool.InvokableRun(ctx, args)
		require.ErrorContains(t, err, "task: task_id exceeds 256 bytes", name)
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
	// Another consumer delivers the pending outcome while a preliminary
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

	out, err := (&taskTool{set: set}).InvokableRun(context.Background(),
		`{"action":"stop","kind":"subagent","task_ids":["exec-1"]}`)
	require.NoError(t, err)
	require.Zero(t, tasks.lookups, "the ready outcome is classified without a preliminary status read")
	require.JSONEq(t, `[{"task_id":"exec-1","status":"completed"}]`, out)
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
	out, err := (&taskTool{set: set, waitCap: 10 * time.Millisecond}).InvokableRun(ctx,
		`{"action":"wait","kind":"subagent"}`)
	require.NoError(t, err)
	require.JSONEq(t, `[{"task_id":"exec-enabled","status":"running"}]`, out,
		"only enabled running tasks are named by a no-id wait")
}

// A report claimed by the waiter just before the wait returns stays in
// the wait result: EndWait stops further claims and the outcome already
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
		onOwner: func(taskID string) {
			owners++
			if owners == 2 && taskID == "exec-b" {
				// Before BeginWait: A settles without an outcome.
				require.True(t, reg.Stop("a", "exec-a", backend.ReasonStoppedByModel))
				reg.Settled(childA, backend.TaskStatusStopped)
			}
		},
		onLookup: func(taskID string) {
			lookups++
			if lookups == 1 && taskID == "exec-a" {
				// After BeginWait, on the re-check: B's outcome claims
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
	out, err := (&taskTool{set: set, waitCap: time.Second}).InvokableRun(ctx,
		`{"action":"wait","kind":"subagent","task_ids":["exec-a","exec-b"]}`)
	require.NoError(t, err)

	var got []map[string]any
	require.NoError(t, json.Unmarshal([]byte(out), &got))
	require.Len(t, got, 2)
	require.Equal(t, "running", got[0]["status"], "A is still running at the cap")
	require.Equal(t, "exec-a", got[0]["task_id"])
	require.Equal(t, "finished", got[1]["event"], "B's outcome claimed before EndWait is in the wait result")
	require.Equal(t, "report b", got[1]["payload"].(map[string]any)["report"])

	require.Equal(t, []backend.SubagentTask{{TaskID: "exec-b", RunID: 1}}, reg.AwaitedTasks("inv-1"))
	reg.OutcomeCommitted("a", "inv-1")
	require.Empty(t, reg.AwaitedTasks("inv-1"))
}

// codedStartError is a transient SQLite start failure carrying a raw
// result code, the class the follow-up starter retries.
type codedStartError struct{ code int }

func (e codedStartError) Error() string { return "sqlite transient start failure" }
func (e codedStartError) Code() int     { return e.code }

func TestStartFollowUpQueuesStartedBeforeChildLaunch(t *testing.T) {
	ctx := context.Background()
	h := &recordingHooks{wake: time.Hour}
	reg := newTaskRegistry(4, h.hooks())
	_, d := childSetup(t, ctx)
	tasks := &childStore{
		prompts: []backend.SubagentTaskPrompt{{
			TaskID: "task-1", Position: 1, Request: "follow up", ParentItemID: "item-1", ParentInvocationID: "inv-1",
		}},
		nextTask: &backend.SubagentTask{TaskID: "task-1", RunID: 2},
	}
	set := childToolset(reg, tasks)
	set.cache = newSetupCache(func(context.Context, string, *apitypes.ModelEntry) (backend.SubagentRuntime, error) {
		return stubSetupRuntime(), nil
	}, d.Factory())

	child, started, queuedStart, err := startFollowUpTurn(ctx, set, "task-1", "researcher", true)
	require.NoError(t, err)
	require.NotNil(t, child)
	require.True(t, started)
	require.True(t, queuedStart)
	entries := reg.TakeInbox("a")
	require.NotEmpty(t, entries)
	require.Equal(t, backend.TaskEventStarted, entries[0].update.Event)
	require.Equal(t, "task-1", entries[0].update.TaskID)
	require.Equal(t, int64(2), entries[0].runID)
	require.False(t, entries[0].wake)
	reg.WaitChildren()
}

// followUpStubTasks is a TaskStore for the follow-up starter: the
// pending-prompt list, the saved-invocation lookup, the thread load,
// and a counted next-run start that declines before any run runs.
type followUpStubTasks struct {
	TaskStore
	starts    chan struct{}
	accessErr error
	prompts   []backend.SubagentTaskPrompt
	listErr   error

	mu           sync.Mutex
	listCalls    int
	existing     backend.SubagentTask
	existingOK   bool
	existingErr  error
	threadErrs   []error
	threadHook   func()
	threadCalls  int
	nextCalls    int
	stopCalls    int
	enqueueCalls int
	nextTask     *backend.SubagentTask
	afterStart   func()
}

func (s *followUpStubTasks) ListSubagentTaskPrompts(context.Context, string, string, string) ([]backend.SubagentTaskPrompt, error) {
	s.mu.Lock()
	s.listCalls++
	err := s.listErr
	unset := s.prompts == nil
	prompts := append([]backend.SubagentTaskPrompt(nil), s.prompts...)
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if unset {
		prompts = []backend.SubagentTaskPrompt{{
			TaskID: "exec-1", Position: 1, Request: "also pricing",
			ParentItemID: "item-1", ParentInvocationID: "inv-1",
		}}
	}
	return prompts, nil
}

func (s *followUpStubTasks) LookupSubagentTask(context.Context, string, string) (backend.SubagentTaskStatus, error) {
	return backend.SubagentTaskStatus{SubagentID: "researcher"}, nil
}

func (s *followUpStubTasks) GetSubagentTaskOwner(context.Context, string, string) (string, error) {
	return "researcher", nil
}

func (s *followUpStubTasks) CheckSubagentTaskAccess(context.Context, string, string, string) error {
	return s.accessErr
}

func (s *followUpStubTasks) EnqueueSubagentTaskPrompt(context.Context, string, backend.SubagentTaskParent, string, string) error {
	s.mu.Lock()
	s.enqueueCalls++
	s.mu.Unlock()
	return nil
}

func (s *followUpStubTasks) enqueueCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.enqueueCalls
}

func (s *followUpStubTasks) SubagentTaskRunByParentInvocation(context.Context, string, string, string, string) (backend.SubagentTask, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.existing, s.existingOK, s.existingErr
}

func (s *followUpStubTasks) GetSubagentTaskThread(context.Context, string, string, string) (backend.AgentThread, error) {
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

func (s *followUpStubTasks) StartNextSubagentTaskTurn(context.Context, string,
	backend.SubagentTaskParent, string, string) (*backend.SubagentTask, error) {
	s.mu.Lock()
	s.nextCalls++
	var next *backend.SubagentTask
	if s.nextTask != nil {
		copied := *s.nextTask
		next = &copied
	}
	afterStart := s.afterStart
	s.mu.Unlock()
	if s.starts != nil {
		select {
		case s.starts <- struct{}{}:
		default:
		}
	}
	if afterStart != nil {
		afterStart()
	}
	if next != nil {
		return next, nil
	}
	return nil, errors.New("start next turn declined")
}

func (s *followUpStubTasks) StopSubagentTaskRun(context.Context, backend.SubagentTask, string) error {
	s.mu.Lock()
	s.stopCalls++
	s.mu.Unlock()
	return nil
}

func (s *followUpStubTasks) listCallCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.listCalls
}

func (s *followUpStubTasks) threadLoadCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.threadCalls
}

func (s *followUpStubTasks) startNextCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.nextCalls
}

func (s *followUpStubTasks) stopCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stopCalls
}

func takeInboxNotices(reg *taskRegistry, agentID string) []backend.HostNotice {
	var out []backend.HostNotice
	for _, e := range reg.TakeInbox(agentID) {
		if e.notice != nil {
			out = append(out, *e.notice)
		}
	}
	return out
}

func TestStartFollowUpRetriesTransientStartupFailure(t *testing.T) {
	h := &recordingHooks{wake: time.Hour}
	reg := newTaskRegistry(4, h.hooks())
	tasks := &followUpStubTasks{threadErrs: []error{codedStartError{code: 5}, backend.ErrSubagentUnavailable}}
	set := &subagentToolset{tasks: tasks, reg: reg, logger: zerolog.Nop(), cache: stubSetupCache()}
	set.refs = []backend.SubagentRef{{ID: "researcher", Name: "Researcher"}}
	set.bind(backend.SubagentTaskParent{AgentID: "a", ItemID: "item-1"}, nil)

	child, started, _, err := startFollowUpTurn(context.Background(), set, "exec-1", "researcher", false)
	require.ErrorIs(t, err, backend.ErrSubagentUnavailable)
	require.False(t, started)
	require.Nil(t, child)
	require.Equal(t, 2, tasks.threadLoadCount(), "the transient failure is retried once before the definitive failure")
	require.Zero(t, tasks.startNextCount())
	notices := takeInboxNotices(reg, "a")
	require.Len(t, notices, 1)
	require.Equal(t, "exec-1", notices[0].TaskID)
	require.Contains(t, notices[0].Reason, backend.ErrSubagentUnavailable.Error())
	require.Contains(t, userText(backend.HostNoticeMessage(notices[0])), "Continue task exec-1")
}

func TestStartFollowUpDefinitiveFailuresNotifyOnce(t *testing.T) {
	start := func(t *testing.T, reg *taskRegistry, tasks *followUpStubTasks) (*liveChild, bool, error) {
		t.Helper()
		set := &subagentToolset{tasks: tasks, reg: reg, logger: zerolog.Nop(), cache: stubSetupCache()}
		set.refs = []backend.SubagentRef{{ID: "researcher", Name: "Researcher"}}
		set.bind(backend.SubagentTaskParent{AgentID: "a", ItemID: "item-1"}, nil)
		child, started, _, err := startFollowUpTurn(context.Background(), set, "exec-1", "researcher", false)
		return child, started, err
	}

	t.Run("at cap", func(t *testing.T) {
		reg := newTaskRegistry(2, (&recordingHooks{wake: time.Hour}).hooks())
		otherReport := newChild("a", "exec-2")
		require.NoError(t, reg.Add(otherReport))
		require.True(t, reg.ReportReady(otherReport, doneResult("exec-2", "first")))
		otherLive := newChild("a", "exec-2")
		require.NoError(t, reg.Add(otherLive))
		require.True(t, reg.AtCap("a", "exec-1"))
		tasks := &followUpStubTasks{}

		_, started, err := start(t, reg, tasks)
		var capErr errTaskCap
		require.ErrorAs(t, err, &capErr)
		require.False(t, started)
		require.Zero(t, tasks.startNextCount())
		require.Zero(t, tasks.threadLoadCount())
		notices := takeInboxNotices(reg, "a")
		require.Len(t, notices, 1)
		require.Contains(t, notices[0].Reason, "already running")
	})

	t.Run("deleted task", func(t *testing.T) {
		reg := newTaskRegistry(4, (&recordingHooks{wake: time.Hour}).hooks())
		tasks := &followUpStubTasks{listErr: backend.ErrUnknownTask}

		_, _, err := start(t, reg, tasks)
		require.ErrorIs(t, err, backend.ErrUnknownTask)
		require.Equal(t, 1, tasks.listCallCount())
		require.Zero(t, tasks.threadLoadCount())
		require.Zero(t, tasks.startNextCount())
		notices := takeInboxNotices(reg, "a")
		require.Len(t, notices, 1)
		require.Contains(t, notices[0].Reason, "not found")
	})

	t.Run("disabled subagent", func(t *testing.T) {
		reg := newTaskRegistry(4, (&recordingHooks{wake: time.Hour}).hooks())
		tasks := &followUpStubTasks{threadErrs: []error{backend.ErrSubagentUnavailable}}

		_, _, err := start(t, reg, tasks)
		require.ErrorIs(t, err, backend.ErrSubagentUnavailable)
		require.Equal(t, 1, tasks.threadLoadCount())
		require.Zero(t, tasks.startNextCount())
		notices := takeInboxNotices(reg, "a")
		require.Len(t, notices, 1)
		require.Contains(t, notices[0].Reason, backend.ErrSubagentUnavailable.Error())
	})

	t.Run("missing runtime source", func(t *testing.T) {
		reg := newTaskRegistry(4, (&recordingHooks{wake: time.Hour}).hooks())
		tasks := &followUpStubTasks{}
		set := &subagentToolset{tasks: tasks, reg: reg, logger: zerolog.Nop()}
		set.refs = []backend.SubagentRef{{ID: "researcher", Name: "Researcher"}}
		set.bind(backend.SubagentTaskParent{AgentID: "a", ItemID: "item-1"}, nil)

		_, _, _, err := startFollowUpTurn(context.Background(), set, "exec-1", "researcher", false)
		require.Error(t, err)
		require.Equal(t, 1, tasks.threadLoadCount(), "history is read before setup resolution")
		require.Zero(t, tasks.startNextCount())
		notices := takeInboxNotices(reg, "a")
		require.Len(t, notices, 1)
		require.Contains(t, notices[0].Reason, "runtime source")
	})

	t.Run("post-commit start failure", func(t *testing.T) {
		reg := newTaskRegistry(4, (&recordingHooks{wake: time.Hour}).hooks())
		tasks := &followUpStubTasks{nextTask: &backend.SubagentTask{TaskID: "exec-1", RunID: 2}}
		tasks.afterStart = func() {
			require.NoError(t, reg.Add(newChild("a", "exec-1")))
		}

		_, started, err := start(t, reg, tasks)
		require.Error(t, err)
		require.True(t, started)
		require.Equal(t, 1, tasks.startNextCount(), "a committed start is never attempted again")
		require.Equal(t, 1, tasks.threadLoadCount(), "history loaded once before the start")
		require.Equal(t, 1, tasks.stopCount(), "startChild retires the run it could not register")
		notices := takeInboxNotices(reg, "a")
		require.Len(t, notices, 1)
		require.Contains(t, notices[0].Reason, "already live")
	})

	t.Run("existing saved run", func(t *testing.T) {
		reg := newTaskRegistry(4, (&recordingHooks{wake: time.Hour}).hooks())
		tasks := &followUpStubTasks{
			existing:   backend.SubagentTask{TaskID: "exec-1", RunID: 2},
			existingOK: true,
			threadErrs: []error{backend.ErrSubagentUnavailable},
		}

		_, _, err := start(t, reg, tasks)
		require.ErrorIs(t, err, backend.ErrSubagentUnavailable)
		require.Zero(t, tasks.startNextCount(), "the saved invocation's existing run is launched, never inserted again")
		require.Equal(t, 1, tasks.threadLoadCount())
		require.Equal(t, 1, tasks.stopCount(), "a launch that fails before Add retires the committed run")
		notices := takeInboxNotices(reg, "a")
		require.Len(t, notices, 1)
		require.Contains(t, notices[0].Reason, backend.ErrSubagentUnavailable.Error())
	})
}

// A pending prompt behind a live, non-stopping run is read by that run:
// no follow-up starts and no notice is queued.
func TestStartFollowUpLeavesPromptForLiveRun(t *testing.T) {
	h := &recordingHooks{wake: time.Hour}
	reg := newTaskRegistry(4, h.hooks())
	live := newChild("a", "exec-1")
	require.NoError(t, reg.Add(live))
	tasks := &followUpStubTasks{}
	set := &subagentToolset{tasks: tasks, reg: reg, logger: zerolog.Nop(), cache: stubSetupCache()}
	set.refs = []backend.SubagentRef{{ID: "researcher", Name: "Researcher"}}
	set.bind(backend.SubagentTaskParent{AgentID: "a", ItemID: "item-1"}, nil)

	child, started, _, err := startFollowUpTurn(context.Background(), set, "exec-1", "researcher", false)
	require.NoError(t, err)
	require.False(t, started)
	require.Nil(t, child)
	require.Zero(t, tasks.listCallCount(), "the live run drains the prompt itself")
	require.Zero(t, tasks.startNextCount())
	require.Empty(t, takeInboxNotices(reg, "a"))
}

// A stopping run is waited out, then the pending prompt starts a
// follow-up run.
func TestStartFollowUpWaitsOutStoppingRun(t *testing.T) {
	h := &recordingHooks{wake: time.Hour}
	reg := newTaskRegistry(4, h.hooks())
	stopping := newChild("a", "exec-1")
	require.NoError(t, reg.Add(stopping))
	require.True(t, reg.Stop("a", "exec-1", backend.ReasonStoppedByModel))
	go func() {
		time.Sleep(5 * time.Millisecond)
		reg.Settled(stopping, backend.TaskStatusStopped)
	}()
	tasks := &followUpStubTasks{}
	set := &subagentToolset{tasks: tasks, reg: reg, logger: zerolog.Nop(), cache: stubSetupCache()}
	set.refs = []backend.SubagentRef{{ID: "researcher", Name: "Researcher"}}
	set.bind(backend.SubagentTaskParent{AgentID: "a", ItemID: "item-1"}, nil)

	_, started, _, err := startFollowUpTurn(context.Background(), set, "exec-1", "researcher", false)
	require.ErrorContains(t, err, "declined", "the stub declines the start after committing nothing")
	require.False(t, started)
	require.Equal(t, 1, tasks.listCallCount(), "the prompt list is read after the stopping run settles")
	require.Equal(t, 1, tasks.startNextCount())
	notices := takeInboxNotices(reg, "a")
	require.Len(t, notices, 1)
	require.Contains(t, notices[0].Reason, "declined")
}

func TestStartFollowUpNoPendingPrompts(t *testing.T) {
	h := &recordingHooks{wake: time.Hour}
	reg := newTaskRegistry(4, h.hooks())
	tasks := &followUpStubTasks{prompts: []backend.SubagentTaskPrompt{}}
	set := &subagentToolset{tasks: tasks, reg: reg, logger: zerolog.Nop(), cache: stubSetupCache()}
	set.refs = []backend.SubagentRef{{ID: "researcher", Name: "Researcher"}}
	set.bind(backend.SubagentTaskParent{AgentID: "a", ItemID: "item-1"}, nil)

	child, started, _, err := startFollowUpTurn(context.Background(), set, "exec-1", "researcher", false)
	require.NoError(t, err)
	require.False(t, started)
	require.Nil(t, child)
	require.Zero(t, tasks.startNextCount())
	require.Zero(t, tasks.threadLoadCount())
	require.Empty(t, takeInboxNotices(reg, "a"))
}

// A lookup that finds a run before the launch-time recheck returns
// not-running at the recheck must not load history, resolve setup,
// launch, retire, or drain anything.
func TestLaunchExistingTurnRejectsNonRunningRun(t *testing.T) {
	h := &recordingHooks{wake: time.Hour}
	reg := newTaskRegistry(4, h.hooks())
	tasks := &staleExistingTasks{}
	set := &subagentToolset{tasks: tasks, reg: reg, logger: zerolog.Nop(), cache: stubSetupCache()}
	set.refs = []backend.SubagentRef{{ID: "researcher", Name: "Researcher"}}
	set.bind(backend.SubagentTaskParent{AgentID: "a", ItemID: "item-1"}, nil)

	child, started, _, err := startFollowUpTurn(context.Background(), set, "exec-1", "researcher", false)
	require.ErrorIs(t, err, backend.ErrTaskRunNotRunning)
	require.False(t, started)
	require.Nil(t, child)
	require.Equal(t, 2, tasks.lookupCount(), "the start lookup then the launch-time recheck both ran")
	require.Zero(t, tasks.threadLoadCount())
	require.Zero(t, tasks.startNextCount())
	require.Zero(t, tasks.stopCount())
	require.Nil(t, reg.Lookup("exec-1"))
}

type staleExistingTasks struct {
	followUpStubTasks
	mu      sync.Mutex
	lookups int
}

func (s *staleExistingTasks) SubagentTaskRunByParentInvocation(context.Context, string, string, string, string) (backend.SubagentTask, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lookups++
	if s.lookups == 1 {
		return backend.SubagentTask{TaskID: "exec-1", RunID: 2}, true, nil
	}
	return backend.SubagentTask{}, false, nil
}

func (s *staleExistingTasks) lookupCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lookups
}

func TestContinueAtCapRefusesBeforeEnqueue(t *testing.T) {
	h := &recordingHooks{wake: time.Hour}
	reg := newTaskRegistry(1, h.hooks())
	other := newChild("a", "exec-2")
	require.NoError(t, reg.Add(other))
	tasks := &followUpStubTasks{}
	setupCalls := 0
	cache := newSetupCache(func(context.Context, string, *apitypes.ModelEntry) (backend.SubagentRuntime, error) {
		setupCalls++
		return stubSetupRuntime(), nil
	}, nil)
	set := &subagentToolset{refs: []backend.SubagentRef{{ID: "researcher", Name: "Researcher"}},
		tasks: tasks, reg: reg, logger: zerolog.Nop(), cache: cache}
	set.bind(backend.SubagentTaskParent{AgentID: "a", ItemID: "item-1"}, nil)
	_, err := (&taskTool{set: set}).InvokableRun(backend.WithToolInvocationID(context.Background(), "inv-1"),
		`{"action":"continue","kind":"subagent","task_id":"exec-1","payload":{"prompt":"go"}}`)
	var capErr errTaskCap
	require.ErrorAs(t, err, &capErr)
	require.Zero(t, tasks.enqueueCount(), "a refused continuation enqueues no prompt")
	require.Zero(t, setupCalls, "a refused continuation resolves no setup")
	require.Empty(t, takeInboxNotices(reg, "a"), "a refused continuation queues no notice")
}

func TestContinuePostEnqueueStartFailureReturnsAccepted(t *testing.T) {
	h := &recordingHooks{wake: time.Hour}
	reg := newTaskRegistry(4, h.hooks())
	tasks := &followUpStubTasks{}
	set := &subagentToolset{refs: []backend.SubagentRef{{ID: "researcher", Name: "Researcher"}},
		tasks: tasks, reg: reg, logger: zerolog.Nop(), cache: stubSetupCache()}
	set.bind(backend.SubagentTaskParent{AgentID: "a", ItemID: "item-1"}, nil)
	out, err := (&taskTool{set: set}).InvokableRun(backend.WithToolInvocationID(context.Background(), "inv-1"),
		`{"action":"continue","kind":"subagent","task_id":"exec-1","payload":{"prompt":"go"}}`)
	require.NoError(t, err)
	var status backend.TaskStatus
	require.NoError(t, json.Unmarshal([]byte(out), &status))
	require.Equal(t, backend.TaskStatus{TaskID: "exec-1", Status: backend.TaskStatusAccepted}, status)
	require.Equal(t, 1, tasks.enqueueCount())
	notices := takeInboxNotices(reg, "a")
	require.Len(t, notices, 1)
	require.Contains(t, notices[0].Reason, "declined")
}

// TestStartFollowUpLeavesPromptAtCap: when other live entries hold the
// agent at its cap, no run is committed; the prompt waits in the inbox
// for a later continuation and the parent is told once.
func TestStartFollowUpLeavesPromptAtCap(t *testing.T) {
	h := &recordingHooks{wake: time.Hour}
	reg := newTaskRegistry(2, h.hooks())
	otherReport := newChild("a", "exec-2")
	require.NoError(t, reg.Add(otherReport))
	require.True(t, reg.ReportReady(otherReport, doneResult("exec-2", "first")))
	otherLive := newChild("a", "exec-2")
	require.NoError(t, reg.Add(otherLive))
	require.True(t, reg.AtCap("a", "exec-1"), "the other task's entries hold the agent at its cap")

	tasks := &followUpStubTasks{starts: make(chan struct{}, 1)}
	set := &subagentToolset{tasks: tasks, reg: reg, logger: zerolog.Nop(), cache: stubSetupCache()}
	set.refs = []backend.SubagentRef{{ID: "researcher", Name: "Researcher"}}
	set.bind(backend.SubagentTaskParent{AgentID: "a", ItemID: "item-1"}, nil)
	_, started, _, err := startFollowUpTurn(context.Background(), set, "exec-1", "researcher", false)
	var capErr errTaskCap
	require.ErrorAs(t, err, &capErr)
	require.False(t, started)
	require.Zero(t, tasks.startNextCount(), "no run is committed while at cap")
	notices := takeInboxNotices(reg, "a")
	require.Len(t, notices, 1, "the parent is told the saved prompt could not start")
	require.Contains(t, notices[0].Reason, "already running")
}

func TestStartFollowUpChecksAccessBeforeSetup(t *testing.T) {
	h := &recordingHooks{wake: time.Hour}
	reg := newTaskRegistry(4, h.hooks())
	tasks := &followUpStubTasks{accessErr: backend.ErrSubagentUnavailable}
	setupCalls := 0
	cache := newSetupCache(func(context.Context, string, *apitypes.ModelEntry) (backend.SubagentRuntime, error) {
		setupCalls++
		return stubSetupRuntime(), nil
	}, nil)
	set := &subagentToolset{tasks: tasks, reg: reg, logger: zerolog.Nop(), cache: cache}
	set.refs = []backend.SubagentRef{{ID: "researcher", Name: "Researcher"}}
	set.bind(backend.SubagentTaskParent{AgentID: "a", ItemID: "item-1"}, nil)

	_, _, _, err := startFollowUpTurn(context.Background(), set, "exec-1", "researcher", false)
	require.ErrorIs(t, err, backend.ErrSubagentUnavailable)
	require.Zero(t, setupCalls, "disabled membership is checked before runtime setup resolution")
	require.Zero(t, tasks.startNextCount())
	notices := takeInboxNotices(reg, "a")
	require.Len(t, notices, 1)
	require.Contains(t, notices[0].Reason, backend.ErrSubagentUnavailable.Error())
}

func TestStartFollowUpLoadsHistoryBeforeSetupResolution(t *testing.T) {
	h := &recordingHooks{wake: time.Hour}
	reg := newTaskRegistry(4, h.hooks())
	tasks := &followUpStubTasks{threadErrs: []error{errors.New("history refused")}}
	setupCalls := 0
	cache := newSetupCache(func(context.Context, string, *apitypes.ModelEntry) (backend.SubagentRuntime, error) {
		setupCalls++
		return backend.SubagentRuntime{}, nil
	}, nil)
	set := &subagentToolset{tasks: tasks, reg: reg, logger: zerolog.Nop(), cache: cache}
	set.refs = []backend.SubagentRef{{ID: "researcher", Name: "Researcher"}}
	set.bind(backend.SubagentTaskParent{AgentID: "a", ItemID: "item-1"}, nil)

	_, _, _, err := startFollowUpTurn(context.Background(), set, "exec-1", "researcher", false)
	require.ErrorContains(t, err, "history refused")
	require.Equal(t, 1, tasks.threadLoadCount(), "the history load is attempted first")
	require.Zero(t, setupCalls, "a history refusal resolves no runtime setup")
	require.Zero(t, tasks.startNextCount())
	notices := takeInboxNotices(reg, "a")
	require.Len(t, notices, 1)
	require.Contains(t, notices[0].Reason, "history refused")
}

// The continuation starter rechecks the cap after history and setup
// resolution, before committing the next run.
func TestContinuationRechecksCapAfterSetup(t *testing.T) {
	h := &recordingHooks{wake: time.Hour}
	reg := newTaskRegistry(1, h.hooks())
	tasks := &followUpStubTasks{starts: make(chan struct{}, 1)}
	setupEntered := make(chan struct{})
	releaseSetup := make(chan struct{})
	var enterOnce, releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseSetup) }) }
	resolveSetup := func(context.Context) (*subagentSetup, error) {
		enterOnce.Do(func() { close(setupEntered) })
		<-releaseSetup
		return &subagentSetup{name: "Researcher"}, nil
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
			parent:       backend.SubagentTaskParent{AgentID: "a", ItemID: "item-1", InvocationID: "inv-1"},
			taskID:       "exec-1",
			subagentID:   "researcher",
			resolveSetup: resolveSetup,
			request:      "more",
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
	require.Zero(t, tasks.startNextCount(), "the cap is rechecked before committing the run")
}

// The follow-up starter and the task tool share one lock per task id:
// a contended start waits for it, and another task id never waits
// behind it.
func TestTaskAndFollowUpShareTheTaskTurnLock(t *testing.T) {
	h := &recordingHooks{wake: time.Hour}
	reg := newTaskRegistry(4, h.hooks())
	tasks := &followUpStubTasks{starts: make(chan struct{}, 1)}
	set := &subagentToolset{tasks: tasks, reg: reg, logger: zerolog.Nop(), cache: stubSetupCache()}
	set.refs = []backend.SubagentRef{{ID: "researcher", Name: "Researcher"}}
	set.bind(backend.SubagentTaskParent{AgentID: "a", ItemID: "item-1"}, nil)

	unlock := reg.LockExecution("exec-1")
	defer func() {
		if unlock != nil {
			unlock()
		}
	}()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _, _, _ = startFollowUpTurn(context.Background(), set, "exec-1", "researcher", false)
	}()
	select {
	case <-done:
		t.Fatal("the follow-up starter ran without the task turn lock")
	case <-time.After(50 * time.Millisecond):
	}
	// Another task id's lock is independent.
	other := make(chan func(), 1)
	go func() { other <- reg.LockExecution("exec-2") }()
	select {
	case unlockOther := <-other:
		unlockOther()
	case <-time.After(time.Second):
		t.Fatal("a held task turn lock blocked another task id")
	}
	unlock()
	unlock = nil
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("the follow-up starter never proceeded after the lock released")
	}
	require.Equal(t, 1, tasks.listCallCount())
}

// Two callers contending for the same task id serialize without leaving
// the per-task lock entry behind once both release it.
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

// TestDeliverBootCarriesSubagentIdentityForNoIDList: an outcome the
// boot check hands over keeps its recorded subagent id on the live
// entry, so the no-id read lists it under the turn's enabled subagent
// boundary.
func TestDeliverBootEntriesCarryFinishedUpdateAndWake(t *testing.T) {
	h := &recordingHooks{wake: time.Hour}
	reg := newTaskRegistry(4, h.hooks())
	require.NoError(t, reg.DeliverBoot("a", []backend.SubagentTaskResult{
		{ParentAgentID: "a", TaskID: "exec-boot-1", RunID: 1, SubagentID: "researcher", Subagent: "Researcher", Status: backend.TaskStatusCompleted, Body: "one"},
		{ParentAgentID: "a", TaskID: "exec-boot-2", RunID: 2, SubagentID: "researcher", Subagent: "Researcher", Status: backend.TaskStatusFailed, Body: "two"},
	}))
	reg.mu.Lock()
	defer reg.mu.Unlock()
	require.Len(t, reg.hostItems, 1)
	for _, entries := range reg.hostItems {
		require.Len(t, entries, 2)
		for _, e := range entries {
			require.True(t, e.wake)
			require.Equal(t, backend.TaskEventFinished, e.update.Event)
			require.NotNil(t, e.child)
		}
	}
}

// boot outcomes are delivered once with identity; an outcome the boot
// check hands over keeps its recorded subagent id on the live entry.
func TestDeliverBootCarriesSubagentIdentityForNoIDList(t *testing.T) {
	h := &recordingHooks{wake: time.Hour}
	reg := newTaskRegistry(4, h.hooks())
	require.NoError(t, reg.DeliverBoot("a", []backend.SubagentTaskResult{{
		ParentAgentID: "a", TaskID: "exec-boot", RunID: 1,
		SubagentID: "researcher", Subagent: "Researcher", Status: "completed", Body: "saved report",
	}}))
	require.Equal(t, []backend.LiveTask{
		{TaskID: "exec-boot", Subagent: "Researcher", SubagentID: "researcher", Running: false},
	}, reg.LiveTasks("a"))

	out, err := backend.ReadSubagentTask(context.Background(), nil, reg, "a", []string{"researcher"}, "", backend.SubagentTaskWindow{})
	require.NoError(t, err)
	encoded, err := json.Marshal(out)
	require.NoError(t, err)
	require.JSONEq(t, `{"tasks":[{"task_id":"exec-boot","subagent":"Researcher","running":false}]}`, string(encoded),
		"a boot-pending outcome is listed by its enabled subagent")
}

func TestBeginDrainStopsWakeRearm(t *testing.T) {
	h := &recordingHooks{wake: time.Hour}
	reg := newTaskRegistry(4, h.hooks())
	child := newChild("a", "exec-1")
	require.NoError(t, reg.Add(child))
	reg.BeginDrain()
	reg.EnqueueNotice("a", backend.HostNotice{TaskID: "exec-1", Subagent: "Researcher", Reason: "saved"})
	reg.RestoreInbox("a", []inboxEntry{{notice: &backend.HostNotice{TaskID: "exec-1"}}})

	reg.mu.Lock()
	timers := len(reg.timers)
	inbox := len(reg.inbox["a"])
	reg.mu.Unlock()
	require.Zero(t, timers, "draining registry does not rearm idle wake")
	require.Equal(t, 2, inbox)

	reg.wakeFired("a")
	require.Zero(t, h.submitCount(), "a wake firing after drain starts submits nothing")
}

func TestStartFollowUpDoesNotCommitRunDuringDrain(t *testing.T) {
	h := &recordingHooks{wake: time.Hour}
	reg := newTaskRegistry(4, h.hooks())
	reg.BeginDrain()
	tasks := &followUpStubTasks{nextTask: &backend.SubagentTask{TaskID: "exec-1", RunID: 2}}
	set := &subagentToolset{tasks: tasks, reg: reg, logger: zerolog.Nop(), cache: stubSetupCache()}
	set.refs = []backend.SubagentRef{{ID: "researcher", Name: "Researcher"}}
	set.bind(backend.SubagentTaskParent{AgentID: "a", ItemID: "item-1"}, nil)
	_, started, _, err := startFollowUpTurn(context.Background(), set, "exec-1", "researcher", false)
	require.ErrorIs(t, err, errRegistryDraining)
	require.False(t, started)
	require.Zero(t, tasks.startNextCount(), "no next run commits after drain begins")
	notices := takeInboxNotices(reg, "a")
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
	_, err := (&taskTool{set: set}).InvokableRun(context.Background(),
		`{"action":"run","kind":"subagent","payload":{"subagentname":"Researcher","prompt":"go"}}`)
	require.EqualError(t, err, "task: gateway shutting down")
}

// TestFinishChildDrainsPrompts: the child inbox middleware drains the
// durable inbox into the thread in one transaction through the store.
func TestChildInboxDrainsPrompts(t *testing.T) {
	drained := []backend.SubagentTaskPrompt{{TaskID: "exec-1", Position: 1, Request: "follow up"}}
	tasks := &drainStubTasks{prompts: drained}
	inbox := &childInbox{tasks: tasks, task: backend.SubagentTask{TaskID: "exec-1", RunID: 2}}
	state := &adk.TypedChatModelAgentState[*schema.AgenticMessage]{
		Messages: []*schema.AgenticMessage{schema.UserAgenticMessage("prior")},
	}
	_, state, err := inbox.BeforeModelRewriteState(context.Background(), state, nil)
	require.NoError(t, err)
	require.Len(t, state.Messages, 2)
	require.Equal(t, "follow up", registryUserText(state.Messages[1]))
}

type drainStubTasks struct {
	TaskStore
	prompts []backend.SubagentTaskPrompt
}

func (s *drainStubTasks) DrainSubagentTaskPrompts(context.Context, backend.SubagentTask) ([]backend.SubagentTaskPrompt, error) {
	return s.prompts, nil
}
