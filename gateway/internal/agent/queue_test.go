package agent

// Queue pins: the manager-owned queue is the authority — FIFO
// order, one active item, one pending list that holds entries until
// their start is saved, entry pauses and the lane hold, send-now and
// edit by item id, bounded admission, and mutation-ordered snapshots.

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"

	"github.com/radch-ai/ava/backend"
	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/gateway/wstypes"
)

func newTestState() (*agentState, *[]wstypes.QueueStateEvent) {
	s := newAgentState("agent-queue", context.Background(), &sync.WaitGroup{}, zerolog.Nop())
	recorded := &[]wstypes.QueueStateEvent{}
	s.publish = func(ev wstypes.QueueStateEvent) {
		*recorded = append(*recorded, ev)
	}
	return s, recorded
}

// testStartItem lands a committed start on the state under the same
// publication section the worker uses; nil batch = no events to publish.
func testStartItem(s *agentState, userMsgID string) {
	_ = s.startItem(func() (*backend.ItemStart, *backend.JournalBatch, error) {
		return &backend.ItemStart{UserMessageID: userMsgID}, nil, nil
	})
}

// testPendingByID returns the live pending entry with the given id.
func testPendingByID(s *agentState, id string) *queuedItem {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, it := range s.pending {
		if it.id == id {
			return it
		}
	}
	return nil
}

func testSetHeld(s *agentState, held bool) {
	s.mu.Lock()
	s.held = held
	s.mu.Unlock()
}

func testSetHalted(s *agentState, halted bool) {
	s.mu.Lock()
	s.halted = halted
	s.mu.Unlock()
}

func TestQueueClaimsFIFOOneAtATime(t *testing.T) {
	s, _ := newTestState()

	a, err := testAdmit(s, "A", nil, wstypes.QueueItemKindPrompt)
	require.NoError(t, err)
	b, err := testAdmit(s, "B", nil, wstypes.QueueItemKindPrompt)
	require.NoError(t, err)
	c, err := testAdmit(s, "C", nil, wstypes.QueueItemKindPrompt)
	require.NoError(t, err)
	require.NotSame(t, a, b)
	require.NotEqual(t, a.id, c.id)

	claim := s.claim()
	require.NotNil(t, claim)
	require.Equal(t, "A", claim.item.content)
	require.Equal(t, a.id, claim.item.id)
	require.Equal(t, "preparing", testPendingByID(s, a.id).status)
	require.Nil(t, s.claim(), "one active item only")

	testStartItem(s, "user-row-1")
	require.Nil(t, testPendingByID(s, a.id), "the claimed item leaves the pending list at save")
	require.True(t, s.finish(outcomeSucceeded))

	claim = s.claim()
	require.NotNil(t, claim)
	require.Equal(t, "B", claim.item.content)
	testStartItem(s, "user-row-2")
	require.True(t, s.finish(outcomeSucceeded))

	claim = s.claim()
	require.NotNil(t, claim)
	require.Equal(t, "C", claim.item.content)
	testStartItem(s, "user-row-3")
	require.False(t, s.finish(outcomeSucceeded), "empty queue cannot run")
	require.Nil(t, s.claim())
}

func TestQueueClaimMarksPreparingAndOmitsItFromSnapshot(t *testing.T) {
	s, published := newTestState()
	a, err := testAdmit(s, "A", nil, wstypes.QueueItemKindPrompt)
	require.NoError(t, err)

	claim := s.claim()
	require.NotNil(t, claim)
	require.Equal(t, "preparing", testPendingByID(s, a.id).status)
	last := (*published)[len(*published)-1]
	require.Empty(t, last.Items, "preparing stays out of the queue list")

	require.True(t, s.finish(outcomeStopped))
	require.Equal(t, "queued", testPendingByID(s, a.id).status)
	last = (*published)[len(*published)-1]
	require.Len(t, last.Items, 1)
	require.Equal(t, a.id, last.Items[0].ID)
	require.Equal(t, "queued", last.Items[0].Status)

	again := s.claim()
	require.NotNil(t, again, "an interrupted preparing entry is claimable again")
	require.Equal(t, a.id, again.item.id)
	require.True(t, s.finish(outcomeStopped))
}

func TestQueueStartItemRemovesEntryAtSave(t *testing.T) {
	s, _ := newTestState()
	a, err := testAdmit(s, "A", nil, wstypes.QueueItemKindPrompt)
	require.NoError(t, err)
	require.NotNil(t, s.claim())

	testStartItem(s, "user-row-1")
	s.mu.Lock()
	require.Empty(t, s.pending)
	require.Equal(t, "user-row-1", s.userMsgID)
	s.mu.Unlock()
	require.Nil(t, testPendingByID(s, a.id))

	require.False(t, s.finish(outcomeStopped))
	require.Nil(t, s.claim())
}

func TestQueuePauseStampsSameModelQueuedOnly(t *testing.T) {
	s, _ := newTestState()
	m1 := &apitypes.ModelEntry{ID: "m1", ProviderID: "p"}
	m2 := &apitypes.ModelEntry{ID: "m2", ProviderID: "p"}
	a, err := testAdmit(s, "A", m1, wstypes.QueueItemKindPrompt)
	require.NoError(t, err)
	b, err := testAdmit(s, "B", m1, wstypes.QueueItemKindPrompt)
	require.NoError(t, err)
	c, err := testAdmit(s, "C", m2, wstypes.QueueItemKindPrompt)
	require.NoError(t, err)
	d, err := testAdmit(s, "D", nil, wstypes.QueueItemKindPrompt)
	require.NoError(t, err)

	require.NotNil(t, s.claim())
	require.True(t, s.finish(outcomeMessageFailed), "other models remain runnable")
	require.False(t, s.stateSnapshot().Held, "a failure never sets the stop hold")

	snapshot := s.stateSnapshot()
	require.Len(t, snapshot.Items, 4)
	byID := map[string]wstypes.QueueItem{}
	for _, it := range snapshot.Items {
		byID[it.ID] = it
	}
	require.Equal(t, "paused", byID[a.id].Status)
	require.Equal(t, "model failed", byID[a.id].PauseReason)
	require.Equal(t, "paused", byID[b.id].Status)
	require.Equal(t, "model failed", byID[b.id].PauseReason)
	require.Equal(t, "queued", byID[c.id].Status)
	require.Equal(t, "queued", byID[d.id].Status)

	resumed := s.claim()
	require.NotNil(t, resumed)
	require.Equal(t, c.id, resumed.item.id, "paused entries are skipped")
	require.True(t, s.finish(outcomeStopped))

	e, err := testAdmit(s, "E", m1, wstypes.QueueItemKindPrompt)
	require.NoError(t, err)
	require.Equal(t, "queued", testPendingByID(s, e.id).status,
		"an entry admitted after a failure is not stamped")

	// The failing item itself pauses only while it is still in the list;
	// after StartItem removed it, the failure stamps queued same-model
	// entries without re-adding anything.
	t.Run("started item stays removed", func(t *testing.T) {
		s, _ := newTestState()
		x, err := testAdmit(s, "X", m1, wstypes.QueueItemKindPrompt)
		require.NoError(t, err)
		y, err := testAdmit(s, "Y", m1, wstypes.QueueItemKindPrompt)
		require.NoError(t, err)
		require.NotNil(t, s.claim())
		testStartItem(s, "user-x")
		require.False(t, s.finish(outcomeMessageFailed))
		require.Nil(t, testPendingByID(s, x.id))
		require.Equal(t, "paused", testPendingByID(s, y.id).status)
		require.Equal(t, "model failed", testPendingByID(s, y.id).pauseReason)
	})
}

func TestQueueFailureBoundaryExcludesLaterAdmissions(t *testing.T) {
	m1 := &apitypes.ModelEntry{ID: "m1", ProviderID: "p"}

	t.Run("durable failure", func(t *testing.T) {
		s, _ := newTestState()
		a, err := testAdmit(s, "A", m1, wstypes.QueueItemKindPrompt)
		require.NoError(t, err)
		b, err := testAdmit(s, "B", m1, wstypes.QueueItemKindPrompt)
		require.NoError(t, err)
		require.NotNil(t, s.claim())
		testStartItem(s, "user-a")

		journal := newFakeJournal()
		_, err = journal.AcceptItem(context.Background(), s.agentID, a.id, "A", wstypes.QueueItemKindPrompt, m1)
		require.NoError(t, err)
		_, _, err = journal.StartItem(context.Background(), s.agentID, a.id, nil, nil)
		require.NoError(t, err)
		agent := &UserAgent{state: s, journal: journal, logger: zerolog.Nop()}
		require.True(t, agent.failRun(context.Background(), a.id, "model failed"))

		// Admitted after the failure committed but before finish runs:
		// this entry must not be stamped.
		c, err := testAdmit(s, "C", m1, wstypes.QueueItemKindPrompt)
		require.NoError(t, err)
		require.True(t, s.finish(outcomeMessageFailed))
		require.Equal(t, "paused", testPendingByID(s, b.id).status)
		require.Equal(t, "model failed", testPendingByID(s, b.id).pauseReason)
		require.Equal(t, "queued", testPendingByID(s, c.id).status)
		require.Empty(t, testPendingByID(s, c.id).pauseReason)
	})

	t.Run("pre-start failure", func(t *testing.T) {
		s, _ := newTestState()
		a, err := testAdmit(s, "A", m1, wstypes.QueueItemKindPrompt)
		require.NoError(t, err)
		b, err := testAdmit(s, "B", m1, wstypes.QueueItemKindPrompt)
		require.NoError(t, err)
		claim := s.claim()
		require.NotNil(t, claim)

		agent := &UserAgent{state: s, logger: zerolog.Nop()}
		outcome := agent.prepareFailureWithMessage(
			context.Background(), claim, a.id, "prepare prompt", "failed", errors.New("boom"),
		)
		require.Equal(t, outcomeMessageFailed, outcome)

		c, err := testAdmit(s, "C", m1, wstypes.QueueItemKindPrompt)
		require.NoError(t, err)
		require.True(t, s.finish(outcomeMessageFailed))
		require.Equal(t, "paused", testPendingByID(s, a.id).status)
		require.Equal(t, "paused", testPendingByID(s, b.id).status)
		require.Equal(t, "queued", testPendingByID(s, c.id).status)
	})

	t.Run("edit requeue after failure boundary", func(t *testing.T) {
		s, _ := newTestState()
		a, err := testAdmit(s, "A", m1, wstypes.QueueItemKindPrompt)
		require.NoError(t, err)
		b, err := testAdmit(s, "B", m1, wstypes.QueueItemKindPrompt)
		require.NoError(t, err)
		claim := s.claim()
		require.NotNil(t, claim)
		require.NoError(t, s.editBegin(b.id))

		agent := &UserAgent{state: s, logger: zerolog.Nop()}
		outcome := agent.prepareFailureWithMessage(
			context.Background(), claim, a.id, "prepare prompt", "failed", errors.New("boom"),
		)
		require.Equal(t, outcomeMessageFailed, outcome)
		require.NoError(t, s.editUpdate(b.id, "edited", wstypes.QueueItemKindPrompt, m1, nil))

		require.True(t, s.finish(outcomeMessageFailed), "the requeued edit remains runnable")
		require.Equal(t, "paused", testPendingByID(s, a.id).status)
		require.Equal(t, "queued", testPendingByID(s, b.id).status,
			"a requeue accepted after the failure boundary is not stamped")
		require.Equal(t, "edited", testPendingByID(s, b.id).content)
		require.Empty(t, testPendingByID(s, b.id).pauseReason)
	})
}

func TestQueueStopSetsHeldOnlyWithWaitingQueued(t *testing.T) {
	s, _ := newTestState()
	a, err := testAdmit(s, "A", nil, wstypes.QueueItemKindPrompt)
	require.NoError(t, err)
	b, err := testAdmit(s, "B", nil, wstypes.QueueItemKindPrompt)
	require.NoError(t, err)
	claim := s.claim()
	require.NotNil(t, claim)

	s.stopNow()
	snapshot := s.stateSnapshot()
	require.True(t, snapshot.Held)
	require.Len(t, snapshot.Items, 1, "the preparing item is hidden and B stays queued")
	require.Equal(t, b.id, snapshot.Items[0].ID)
	select {
	case <-claim.ctx.Done():
	default:
		t.Fatal("stop must interrupt the active run")
	}

	require.False(t, s.finish(outcomeStopped), "the hold gates the queue after the interrupt")
	require.Equal(t, "queued", testPendingByID(s, a.id).status)
	require.Equal(t, "queued", testPendingByID(s, b.id).status)
	require.Nil(t, s.claim())

	require.NoError(t, s.sendNow(b.id))
	snapshot = s.stateSnapshot()
	require.False(t, snapshot.Held)
	require.Equal(t, b.id, snapshot.Items[0].ID, "send-now moves the chosen entry to the front")
	require.Equal(t, a.id, snapshot.Items[1].ID)
	resumed := s.claim()
	require.NotNil(t, resumed)
	require.Equal(t, b.id, resumed.item.id)
	require.True(t, s.finish(outcomeStopped))

	t.Run("paused entries only never arm the hold", func(t *testing.T) {
		s, _ := newTestState()
		_, err := testAdmit(s, "P", nil, wstypes.QueueItemKindPrompt)
		require.NoError(t, err)
		q, err := testAdmit(s, "Q", nil, wstypes.QueueItemKindPrompt)
		require.NoError(t, err)
		require.NotNil(t, s.claim())
		require.False(t, s.finish(outcomeMessageFailed))
		require.Equal(t, "paused", testPendingByID(s, q.id).status)
		s.stopNow()
		require.False(t, s.stateSnapshot().Held)
	})

	t.Run("empty queue never arms the hold", func(t *testing.T) {
		s, _ := newTestState()
		s.stopNow()
		require.False(t, s.stateSnapshot().Held)
	})
}

// Claim publishes the working transition before the preparing-hidden
// queue snapshot, inside the same publication boundary HandOff takes
// for sync_ready. The lane status observed under that boundary must
// already report working.
func TestQueueClaimSetsWorkingBeforePublishingSnapshot(t *testing.T) {
	s, _ := newTestState()
	a := &UserAgent{state: s}
	_, err := testAdmit(s, "A", nil, wstypes.QueueItemKindPrompt)
	require.NoError(t, err)

	var published wstypes.QueueStateEvent
	var working bool
	s.publish = func(ev wstypes.QueueStateEvent) {
		published = ev
		working = a.LaneStatus().Working
	}

	claim := s.claimWith(func() { a.setWorking(true) })
	require.NotNil(t, claim)
	require.True(t, working, "HandOff must see working before the preparing snapshot publishes")
	require.Empty(t, published.Items)
	require.True(t, a.LaneStatus().Working)
}

func TestQueueStopReassertsHoldAfterConcurrentMutation(t *testing.T) {
	t.Run("admission clears hold while stop waits for publication", func(t *testing.T) {
		s, _ := newTestState()
		_, err := testAdmit(s, "A", nil, wstypes.QueueItemKindPrompt)
		require.NoError(t, err)
		claim := s.claim()
		require.NotNil(t, claim)

		entered := make(chan struct{})
		release := make(chan struct{})
		admitDone := make(chan error, 1)
		go func() {
			_, err := s.admit("B", "b", nil, wstypes.QueueItemKindPrompt,
				func(context.Context) (*backend.JournalBatch, error) {
					close(entered)
					<-release
					return nil, nil
				})
			admitDone <- err
		}()
		<-entered

		stopDone := make(chan struct{})
		go func() {
			defer close(stopDone)
			s.stopNow()
		}()
		<-claim.ctx.Done()
		close(release)
		require.NoError(t, <-admitDone)
		<-stopDone
		require.False(t, s.finish(outcomeStopped), "the admitted entry remains held")
		require.Nil(t, s.claim(), "Stop's hold must survive the in-flight admission")
	})

	t.Run("edit clears hold while stop waits for publication", func(t *testing.T) {
		s, _ := newTestState()
		_, err := testAdmit(s, "A", nil, wstypes.QueueItemKindPrompt)
		require.NoError(t, err)
		claim := s.claim()
		require.NotNil(t, claim)
		paused, err := testAdmit(s, "P", nil, wstypes.QueueItemKindPrompt)
		require.NoError(t, err)
		require.NoError(t, s.editBegin(paused.id))

		entered := make(chan struct{})
		release := make(chan struct{})
		editDone := make(chan error, 1)
		go func() {
			editDone <- s.editUpdate(paused.id, "edited", wstypes.QueueItemKindPrompt, nil,
				func(context.Context) error {
					close(entered)
					<-release
					return nil
				})
		}()
		<-entered

		stopDone := make(chan struct{})
		go func() {
			defer close(stopDone)
			s.stopNow()
		}()
		<-claim.ctx.Done()
		close(release)
		require.NoError(t, <-editDone)
		<-stopDone
		require.False(t, s.finish(outcomeStopped), "the edited entry remains held")
		require.Nil(t, s.claim(), "Stop's hold must survive the in-flight edit_update")
	})
}

// A mutation can clear the hold and a worker can finish the interrupted
// run and claim waiting work before Stop reaches its publication
// section. Stop must cancel that newly claimed context as well as set
// the hold so the claimed run cannot complete past the interrupt.
func TestQueueStopCancelsRunClaimedBeforeHoldPublication(t *testing.T) {
	s, _ := newTestState()
	_, err := testAdmit(s, "A", nil, wstypes.QueueItemKindPrompt)
	require.NoError(t, err)
	aClaim := s.claim()
	require.NotNil(t, aClaim)
	testStartItem(s, "user-a")
	p, err := testAdmit(s, "P", nil, wstypes.QueueItemKindPrompt)
	require.NoError(t, err)
	require.NoError(t, s.editBegin(p.id))

	// Hold the publication boundary so Stop's early interrupt lands
	// before its state recheck.
	s.pubMu.Lock()
	stopDone := make(chan struct{})
	go func() {
		defer close(stopDone)
		s.stopNow()
	}()
	select {
	case <-aClaim.ctx.Done():
	case <-time.After(time.Second):
		s.pubMu.Unlock()
		t.Fatal("stop must interrupt the active run before publication")
	}

	// Emulate edit_update clearing the hold, A finishing, and the worker
	// claiming P before Stop's publication section runs.
	s.mu.Lock()
	p.status = statusQueued
	p.pauseReason = ""
	s.held = false
	s.active = nil
	s.cancel = nil
	s.runWG.Done()
	p.status = statusPreparing
	pClaim := s.activateLocked(p)
	s.runWG.Add(1)
	s.mu.Unlock()
	s.pubMu.Unlock()

	select {
	case <-stopDone:
	case <-time.After(time.Second):
		t.Fatal("stop did not finish")
	}
	select {
	case <-pClaim.ctx.Done():
	default:
		t.Fatal("stop must cancel a run claimed before hold publication")
	}
	require.True(t, s.stateSnapshot().Held)
	require.False(t, s.finish(outcomeStopped))
	require.Equal(t, statusQueued, testPendingByID(s, p.id).status)
	require.Nil(t, s.claim())
}

// Waiting work can disappear after Stop provisionally arms the hold
// but before Stop's publication section runs. The provisional hold
// must not survive once no queued or preparing entry remains.
func TestQueueStopClearsProvisionalHoldWhenWaitingWorkDisappears(t *testing.T) {
	t.Run("failure stamps the last queued entry", func(t *testing.T) {
		s, _ := newTestState()
		_, err := testAdmit(s, "A", nil, wstypes.QueueItemKindPrompt)
		require.NoError(t, err)
		claim := s.claim()
		require.NotNil(t, claim)
		testStartItem(s, "user-a")
		b, err := testAdmit(s, "B", nil, wstypes.QueueItemKindPrompt)
		require.NoError(t, err)

		s.pubMu.Lock()
		stopDone := make(chan struct{})
		go func() {
			defer close(stopDone)
			s.stopNow()
		}()
		select {
		case <-claim.ctx.Done():
		case <-time.After(time.Second):
			s.pubMu.Unlock()
			t.Fatal("stop must interrupt the active run before publication")
		}

		// Emulate finish(outcomeMessageFailed) pausing B while Stop
		// waits for the publication boundary.
		s.mu.Lock()
		s.markPausedLocked(b, pauseReasonModelFailed)
		s.active = nil
		s.cancel = nil
		s.userMsgID = ""
		s.runWG.Done()
		s.mu.Unlock()
		s.pubMu.Unlock()

		select {
		case <-stopDone:
		case <-time.After(time.Second):
			t.Fatal("stop did not finish")
		}
		snapshot := s.stateSnapshot()
		require.False(t, snapshot.Held, "failure left no waiting work to hold")
		require.Len(t, snapshot.Items, 1)
		require.Equal(t, "paused", snapshot.Items[0].Status)
	})

	t.Run("start removes the only preparing entry", func(t *testing.T) {
		s, _ := newTestState()
		a, err := testAdmit(s, "A", nil, wstypes.QueueItemKindPrompt)
		require.NoError(t, err)
		claim := s.claim()
		require.NotNil(t, claim)

		s.pubMu.Lock()
		stopDone := make(chan struct{})
		go func() {
			defer close(stopDone)
			s.stopNow()
		}()
		select {
		case <-claim.ctx.Done():
		case <-time.After(time.Second):
			s.pubMu.Unlock()
			t.Fatal("stop must interrupt the preparing run before publication")
		}

		// Emulate startItem committing and removing A while Stop waits.
		s.mu.Lock()
		for i, it := range s.pending {
			if it.id == a.id {
				s.pending = append(s.pending[:i], s.pending[i+1:]...)
				break
			}
		}
		s.userMsgID = "user-a"
		s.mu.Unlock()
		s.pubMu.Unlock()

		select {
		case <-stopDone:
		case <-time.After(time.Second):
			t.Fatal("stop did not finish")
		}
		snapshot := s.stateSnapshot()
		require.False(t, snapshot.Held, "start left no waiting work to hold")
		require.Empty(t, snapshot.Items)
	})
}

// Draining before Stop reaches its publication section must not leave the
// provisional hold armed, while a hold that predated Stop stays intact.
func TestQueueStopLeavesNoProvisionalHoldOnDrain(t *testing.T) {
	t.Run("provisional arm is undone", func(t *testing.T) {
		s, _ := newTestState()
		_, err := testAdmit(s, "A", nil, wstypes.QueueItemKindPrompt)
		require.NoError(t, err)
		claim := s.claim()
		require.NotNil(t, claim)

		s.pubMu.Lock()
		stopDone := make(chan struct{})
		go func() {
			defer close(stopDone)
			s.stopNow()
		}()
		select {
		case <-claim.ctx.Done():
		case <-time.After(time.Second):
			s.pubMu.Unlock()
			t.Fatal("stop must interrupt the active run before publication")
		}
		require.True(t, s.stateSnapshot().Held)
		s.gateDrain()
		s.pubMu.Unlock()

		select {
		case <-stopDone:
		case <-time.After(time.Second):
			t.Fatal("stop did not finish")
		}
		require.False(t, s.stateSnapshot().Held, "a provisional hold must not survive drain")
		require.False(t, s.finish(outcomeStopped))
	})

	t.Run("pre-existing hold is preserved", func(t *testing.T) {
		s, _ := newTestState()
		_, err := testAdmit(s, "A", nil, wstypes.QueueItemKindPrompt)
		require.NoError(t, err)
		claim := s.claim()
		require.NotNil(t, claim)
		testSetHeld(s, true)

		s.pubMu.Lock()
		stopDone := make(chan struct{})
		go func() {
			defer close(stopDone)
			s.stopNow()
		}()
		select {
		case <-claim.ctx.Done():
		case <-time.After(time.Second):
			s.pubMu.Unlock()
			t.Fatal("stop must interrupt the active run before publication")
		}
		s.gateDrain()
		s.pubMu.Unlock()

		select {
		case <-stopDone:
		case <-time.After(time.Second):
			t.Fatal("stop did not finish")
		}
		require.True(t, s.stateSnapshot().Held, "a hold that predated Stop stays set")
		require.False(t, s.finish(outcomeStopped))
	})
}

// If another publication captured Stop's provisional hold before
// Drain gated the queue, clearing it during drain must publish the
// corrected state instead of leaving the last delivered snapshot held.
func TestQueueStopDrainRepublishesClearedProvisionalHold(t *testing.T) {
	s, published := newTestState()
	_, err := testAdmit(s, "A", nil, wstypes.QueueItemKindPrompt)
	require.NoError(t, err)
	claim := s.claim()
	require.NotNil(t, claim)

	s.pubMu.Lock()
	stopDone := make(chan struct{})
	go func() {
		defer close(stopDone)
		s.stopNow()
	}()
	select {
	case <-claim.ctx.Done():
	case <-time.After(time.Second):
		s.pubMu.Unlock()
		t.Fatal("stop must interrupt the active run before publication")
	}
	s.mu.Lock()
	provisional := s.snapshotLocked()
	s.mu.Unlock()
	require.True(t, provisional.Held)
	s.publish(provisional)
	s.gateDrain()
	s.pubMu.Unlock()

	select {
	case <-stopDone:
	case <-time.After(time.Second):
		t.Fatal("stop did not finish")
	}
	require.False(t, s.stateSnapshot().Held)
	require.False(t, (*published)[len(*published)-1].Held,
		"a drain that clears the provisional hold must republish the corrected snapshot")
}

// The held flag must already be visible when the active run's context
// is cancelled: a worker finishing or claiming in that gap must see the
// hold, not race ahead of it.
func TestQueueStopSetsHeldBeforeReleasingInterrupt(t *testing.T) {
	s, _ := newTestState()
	_, err := testAdmit(s, "A", nil, wstypes.QueueItemKindPrompt)
	require.NoError(t, err)
	claim := s.claim()
	require.NotNil(t, claim)

	// Hold pubMu so stopNow parks after releasing the interrupt.
	s.pubMu.Lock()
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.stopNow()
	}()
	select {
	case <-claim.ctx.Done():
	case <-time.After(time.Second):
		s.pubMu.Unlock()
		t.Fatal("stop must interrupt the active run")
	}
	require.True(t, s.stateSnapshot().Held,
		"the hold must be set before the interrupted run is released")
	s.pubMu.Unlock()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("stop did not publish the held snapshot")
	}
	require.False(t, s.finish(outcomeStopped),
		"the stopped preparing entry stays behind the hold")
	require.Nil(t, s.claim())
}

func TestQueueSendNowCancelsActiveRunBeforeWaitingOnPublicationLock(t *testing.T) {
	s, _ := newTestState()
	_, err := testAdmit(s, "A", nil, wstypes.QueueItemKindPrompt)
	require.NoError(t, err)
	b, err := testAdmit(s, "B", nil, wstypes.QueueItemKindPrompt)
	require.NoError(t, err)
	claim := s.claim()
	require.NotNil(t, claim)

	// Hold publication as a durable mutation does while it waits on the
	// active run's context: send-now must interrupt the run before it
	// blocks on pubMu, or neither side can progress.
	s.pubMu.Lock()
	done := make(chan error, 1)
	go func() {
		done <- s.sendNow(b.id)
	}()
	select {
	case <-claim.ctx.Done():
	case <-time.After(time.Second):
		s.pubMu.Unlock()
		require.NoError(t, <-done)
		t.Fatal("send-now must cancel the active run before waiting on pubMu")
	}
	s.pubMu.Unlock()
	require.NoError(t, <-done)
	require.True(t, s.finish(outcomeStopped))
	next := s.claim()
	require.NotNil(t, next)
	require.Equal(t, b.id, next.item.id)
}

func TestQueueSendNowSkipsPublishAndWakeAfterDrain(t *testing.T) {
	s, published := newTestState()
	_, err := testAdmit(s, "A", nil, wstypes.QueueItemKindPrompt)
	require.NoError(t, err)
	b, err := testAdmit(s, "B", nil, wstypes.QueueItemKindPrompt)
	require.NoError(t, err)
	claim := s.claim()
	require.NotNil(t, claim)
	wakes := 0
	s.ensureWorker = func() { wakes++ }
	before := len(*published)

	s.pubMu.Lock()
	done := make(chan error, 1)
	go func() {
		done <- s.sendNow(b.id)
	}()
	select {
	case <-claim.ctx.Done():
	case <-time.After(time.Second):
		s.pubMu.Unlock()
		t.Fatal("send-now must cancel the active run before waiting on pubMu")
	}
	// Drain gates the lane after send-now passed its early checks but
	// before it reaches the publication boundary.
	s.gateDrain()
	s.pubMu.Unlock()

	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(time.Second):
		t.Fatal("send-now did not finish after Drain")
	}
	require.Len(t, *published, before, "a draining send-now must not publish")
	require.Zero(t, wakes, "a draining send-now must not wake a worker")
}

func TestQueueSendNowMovesFrontAndRequeuesPreparing(t *testing.T) {
	s, _ := newTestState()
	a, err := testAdmit(s, "A", nil, wstypes.QueueItemKindPrompt)
	require.NoError(t, err)
	b, err := testAdmit(s, "B", nil, wstypes.QueueItemKindPrompt)
	require.NoError(t, err)
	c, err := testAdmit(s, "C", nil, wstypes.QueueItemKindPrompt)
	require.NoError(t, err)
	claimA := s.claim()
	require.NotNil(t, claimA)
	require.Equal(t, a.id, claimA.item.id)

	require.NoError(t, s.sendNow(c.id))
	snapshot := s.stateSnapshot()
	require.False(t, snapshot.Held)
	require.Len(t, snapshot.Items, 2)
	require.Equal(t, c.id, snapshot.Items[0].ID)
	require.Equal(t, b.id, snapshot.Items[1].ID)
	select {
	case <-claimA.ctx.Done():
	default:
		t.Fatal("send-now must interrupt a preparing run")
	}

	require.True(t, s.finish(outcomeStopped))
	snapshot = s.stateSnapshot()
	require.Len(t, snapshot.Items, 3)
	require.Equal(t, []string{c.id, a.id, b.id}, []string{
		snapshot.Items[0].ID, snapshot.Items[1].ID, snapshot.Items[2].ID,
	}, "the interrupted preparing entry returns queued behind the moved entry")
	for _, it := range snapshot.Items {
		require.Equal(t, "queued", it.Status)
	}

	next := s.claim()
	require.NotNil(t, next)
	require.Equal(t, c.id, next.item.id)
	testStartItem(s, "user-c")
	require.True(t, s.finish(outcomeSucceeded))

	next = s.claim()
	require.NotNil(t, next)
	require.Equal(t, a.id, next.item.id)
	testStartItem(s, "user-a")
	require.True(t, s.finish(outcomeSucceeded))

	next = s.claim()
	require.NotNil(t, next)
	require.Equal(t, b.id, next.item.id)
	testStartItem(s, "user-b")
	require.False(t, s.finish(outcomeSucceeded))
}

func TestQueueSendNowRejectionsChangeNothing(t *testing.T) {
	t.Run("unknown paused preparing drain halted", func(t *testing.T) {
		s, _ := newTestState()
		p, err := testAdmit(s, "P", nil, wstypes.QueueItemKindPrompt)
		require.NoError(t, err)
		q, err := testAdmit(s, "Q", nil, wstypes.QueueItemKindPrompt)
		require.NoError(t, err)
		require.NoError(t, s.editBegin(p.id))
		claimQ := s.claim()
		require.NotNil(t, claimQ, "Q claims while P is paused and prepares")
		testSetHeld(s, true)
		before := s.stateSnapshot()

		require.ErrorIs(t, s.sendNow("missing"), errItemNotFound)
		require.Equal(t, before, s.stateSnapshot())
		require.ErrorIs(t, s.sendNow(p.id), errItemNotQueued)
		require.Equal(t, before, s.stateSnapshot(), "a paused entry rejects send-now")
		require.True(t, s.stateSnapshot().Held, "a rejected send-now leaves the hold set")
		require.ErrorIs(t, s.sendNow(q.id), errItemNotQueued)
		require.Equal(t, before, s.stateSnapshot(), "a preparing entry rejects send-now")
		require.True(t, s.stateSnapshot().Held)

		s.beginDrain()
		before = s.stateSnapshot()
		require.ErrorIs(t, s.sendNow(q.id), errQueueDraining)
		require.Equal(t, before, s.stateSnapshot())
		select {
		case <-claimQ.ctx.Done():
			t.Fatal("a rejected send-now must not interrupt the active run")
		default:
		}
	})

	t.Run("halted", func(t *testing.T) {
		s, _ := newTestState()
		h, err := testAdmit(s, "H", nil, wstypes.QueueItemKindPrompt)
		require.NoError(t, err)
		testSetHeld(s, true)
		testSetHalted(s, true)
		before := s.stateSnapshot()
		require.ErrorIs(t, s.sendNow(h.id), errQueueHalted)
		require.Equal(t, before, s.stateSnapshot())
		require.True(t, s.stateSnapshot().Held)
	})
}

func TestQueueEditBeginAndUpdate(t *testing.T) {
	s, _ := newTestState()
	m1 := &apitypes.ModelEntry{ID: "m1", ProviderID: "p"}
	m2 := &apitypes.ModelEntry{ID: "m2", ProviderID: "p"}
	a, err := testAdmit(s, "A", m1, wstypes.QueueItemKindPrompt)
	require.NoError(t, err)

	called := 0
	require.ErrorIs(t, s.editUpdate(a.id, "changed", "prompt", nil,
		func(context.Context) error { called++; return nil }), errItemNotPaused)
	require.Zero(t, called, "a queued entry cannot be updated as an edit")

	require.NoError(t, s.editBegin(a.id))
	require.Equal(t, "paused", testPendingByID(s, a.id).status)
	require.Equal(t, "editing", testPendingByID(s, a.id).pauseReason)
	require.Nil(t, s.claim(), "a paused entry is not claimable")

	require.NoError(t, s.editBegin(a.id), "edit_begin on a paused entry is an accepted no-op")
	require.Equal(t, "editing", testPendingByID(s, a.id).pauseReason)

	testSetHeld(s, true)
	var updateCtx context.Context
	require.NoError(t, s.editUpdate(a.id, "/shake", wstypes.QueueItemKindShake, m2,
		func(ctx context.Context) error { called++; updateCtx = ctx; return nil }))
	require.Equal(t, 1, called)
	require.NotNil(t, updateCtx)
	require.Equal(t, "queued", testPendingByID(s, a.id).status)
	require.Empty(t, testPendingByID(s, a.id).pauseReason)
	require.Equal(t, "/shake", testPendingByID(s, a.id).content)
	require.Equal(t, wstypes.QueueItemKindShake, testPendingByID(s, a.id).kind)
	require.Equal(t, m2, testPendingByID(s, a.id).model)
	require.False(t, s.stateSnapshot().Held, "edit_update clears the hold")

	claim := s.claim()
	require.NotNil(t, claim)
	require.Equal(t, "/shake", claim.item.content)
	require.ErrorIs(t, s.editBegin(a.id), errItemPreparing)
	require.ErrorIs(t, s.editUpdate(a.id, "x", "prompt", nil, nil), errItemNotPaused)
	require.True(t, s.finish(outcomeStopped))

	require.ErrorIs(t, s.editBegin("missing"), errItemNotFound)
	require.ErrorIs(t, s.editUpdate("missing", "x", "prompt", nil, nil), errItemNotFound)

	t.Run("already paused keeps the failure reason", func(t *testing.T) {
		s, _ := newTestState()
		p, err := testAdmit(s, "P", m1, wstypes.QueueItemKindPrompt)
		require.NoError(t, err)
		q, err := testAdmit(s, "Q", m1, wstypes.QueueItemKindPrompt)
		require.NoError(t, err)
		require.NotNil(t, s.claim())
		require.False(t, s.finish(outcomeMessageFailed))
		require.Equal(t, "model failed", testPendingByID(s, q.id).pauseReason)
		require.NoError(t, s.editBegin(q.id))
		require.Equal(t, "model failed", testPendingByID(s, q.id).pauseReason,
			"edit_begin changes nothing on an already-paused entry")
		require.Equal(t, "paused", testPendingByID(s, p.id).status)
	})
}

func TestQueueAdmissionRejectsDuplicateAndClearsHeld(t *testing.T) {
	t.Run("duplicate id", func(t *testing.T) {
		s, published := newTestState()
		_, err := testAdmitID(s, "same-id", "A", nil, wstypes.QueueItemKindPrompt)
		require.NoError(t, err)
		before := s.stateSnapshot()
		beforePublished := len(*published)
		_, err = testAdmitID(s, "same-id", "B", nil, wstypes.QueueItemKindPrompt)
		require.ErrorIs(t, err, errDuplicateItem)
		require.Equal(t, before, s.stateSnapshot())
		require.Len(t, *published, beforePublished, "a rejected admission publishes nothing")
	})

	t.Run("admission clears a stop hold", func(t *testing.T) {
		s, _ := newTestState()
		_, err := testAdmit(s, "A", nil, wstypes.QueueItemKindPrompt)
		require.NoError(t, err)
		_, err = testAdmit(s, "B", nil, wstypes.QueueItemKindPrompt)
		require.NoError(t, err)
		require.NotNil(t, s.claim())
		s.stopNow()
		require.True(t, s.stateSnapshot().Held)
		require.False(t, s.finish(outcomeStopped))
		_, err = testAdmit(s, "C", nil, wstypes.QueueItemKindPrompt)
		require.NoError(t, err)
		require.False(t, s.stateSnapshot().Held, "an accepted prompt clears the hold")
	})

	t.Run("host admission keeps the stop hold and the host item runs under it", func(t *testing.T) {
		s, _ := newTestState()
		_, err := testAdmit(s, "A", nil, wstypes.QueueItemKindPrompt)
		require.NoError(t, err)
		_, err = testAdmit(s, "B", nil, wstypes.QueueItemKindPrompt)
		require.NoError(t, err)
		require.NotNil(t, s.claim())
		s.stopNow()
		require.True(t, s.stateSnapshot().Held)
		require.False(t, s.finish(outcomeStopped))

		host, err := testAdmit(s, "subagent results: Researcher", nil, wstypes.QueueItemKindHost)
		require.NoError(t, err)
		require.True(t, s.stateSnapshot().Held, "a host admission leaves the stop hold set")
		claimed := s.claim()
		require.NotNil(t, claimed, "a host item runs under the stop hold")
		require.Equal(t, host.id, claimed.item.id)
		require.NoError(t, s.startItem(func() (*backend.ItemStart, *backend.JournalBatch, error) {
			return &backend.ItemStart{}, nil, nil
		}))
		require.False(t, s.finish(outcomeSucceeded), "the held prompts still wait after the host run")
		require.Nil(t, s.claim())

		_, err = testAdmit(s, "C", nil, wstypes.QueueItemKindPrompt)
		require.NoError(t, err)
		require.False(t, s.stateSnapshot().Held, "an accepted prompt clears the hold")
	})

	t.Run("halted rejects", func(t *testing.T) {
		s, published := newTestState()
		_, err := testAdmit(s, "A", nil, wstypes.QueueItemKindPrompt)
		require.NoError(t, err)
		testSetHalted(s, true)
		before := s.stateSnapshot()
		beforePublished := len(*published)
		_, err = testAdmit(s, "B", nil, wstypes.QueueItemKindPrompt)
		require.ErrorIs(t, err, errQueueHalted)
		require.Equal(t, before, s.stateSnapshot())
		require.Len(t, *published, beforePublished)
	})

	t.Run("preparing entries do not consume capacity", func(t *testing.T) {
		s, _ := newTestState()
		for range queueCapacity {
			_, err := testAdmit(s, "msg", nil, wstypes.QueueItemKindPrompt)
			require.NoError(t, err)
		}
		require.NotNil(t, s.claim())
		_, err := testAdmit(s, "fits", nil, wstypes.QueueItemKindPrompt)
		require.NoError(t, err)
		_, err = testAdmit(s, "overflow", nil, wstypes.QueueItemKindPrompt)
		require.ErrorIs(t, err, errQueueFull)
	})

	t.Run("rejected frames keep held; accepted frames clear it", func(t *testing.T) {
		s, _ := newTestState()
		a, err := testAdmit(s, "A", nil, wstypes.QueueItemKindPrompt)
		require.NoError(t, err)
		b, err := testAdmit(s, "B", nil, wstypes.QueueItemKindPrompt)
		require.NoError(t, err)
		require.NotNil(t, s.claim()) // A preparing
		s.stopNow()
		require.True(t, s.stateSnapshot().Held)

		_, err = testAdmitID(s, a.id, "duplicate", nil, wstypes.QueueItemKindPrompt)
		require.ErrorIs(t, err, errDuplicateItem)
		require.True(t, s.stateSnapshot().Held)
		require.ErrorIs(t, s.sendNow("missing"), errItemNotFound)
		require.True(t, s.stateSnapshot().Held)
		require.ErrorIs(t, s.editUpdate(b.id, "x", "prompt", nil, nil), errItemNotPaused)
		require.True(t, s.stateSnapshot().Held)

		_, err = testAdmit(s, "C", nil, wstypes.QueueItemKindPrompt)
		require.NoError(t, err)
		require.False(t, s.stateSnapshot().Held, "accepted prompt clears held")

		testSetHeld(s, true)
		require.NoError(t, s.sendNow(b.id))
		require.False(t, s.stateSnapshot().Held, "accepted send_now clears held")

		editState, _ := newTestState()
		e, err := testAdmit(editState, "E", nil, wstypes.QueueItemKindPrompt)
		require.NoError(t, err)
		require.NoError(t, editState.editBegin(e.id))
		testSetHeld(editState, true)
		require.NoError(t, editState.editUpdate(e.id, "edited", "prompt", nil, nil))
		require.False(t, editState.stateSnapshot().Held, "accepted edit_update clears held")
	})
}

func TestQueueSnapshotShape(t *testing.T) {
	s, _ := newTestState()
	m1 := &apitypes.ModelEntry{ID: "m1", ProviderID: "p1"}
	m2 := &apitypes.ModelEntry{ID: "m2", ProviderID: "p2"}

	_, err := testAdmit(s, "queued default", nil, wstypes.QueueItemKindPrompt)
	require.NoError(t, err)
	b, err := testAdmit(s, "/compact", m1, wstypes.QueueItemKindCompact)
	require.NoError(t, err)
	_, err = testAdmit(s, "selected", m2, wstypes.QueueItemKindPrompt)
	require.NoError(t, err)
	require.NoError(t, s.editBegin(b.id))
	require.NotNil(t, s.claim(), "first queued entry prepares and is hidden")
	_, err = testAdmit(s, "later default", nil, wstypes.QueueItemKindPrompt)
	require.NoError(t, err)

	snapshot := s.stateSnapshot()
	raw, err := json.Marshal(snapshot)
	require.NoError(t, err)
	var decoded map[string]any
	require.NoError(t, json.Unmarshal(raw, &decoded))
	require.Contains(t, decoded, "items")
	require.Contains(t, decoded, "held")
	require.NotContains(t, decoded, "active")
	require.NotContains(t, decoded, "next")
	require.NotContains(t, decoded, "paused")

	items, ok := decoded["items"].([]any)
	require.True(t, ok)
	require.Len(t, items, 3, "the preparing entry is omitted")
	var paused, selected, defaulted map[string]any
	for _, rawItem := range items {
		item := rawItem.(map[string]any)
		content := item["content"].(string)
		switch content {
		case "/compact":
			paused = item
		case "selected":
			selected = item
		case "later default":
			defaulted = item
		}
	}
	require.NotNil(t, paused)
	require.Equal(t, "paused", paused["status"])
	require.Equal(t, "editing", paused["pause_reason"])
	model := paused["model"].(map[string]any)
	require.Equal(t, "m1", model["id"])
	require.Equal(t, "p1", model["provider_id"])

	require.NotNil(t, selected)
	require.Equal(t, "queued", selected["status"])
	require.NotContains(t, selected, "pause_reason")
	model = selected["model"].(map[string]any)
	require.Equal(t, "m2", model["id"])
	require.Equal(t, "p2", model["provider_id"])

	require.NotNil(t, defaulted)
	require.Equal(t, "queued", defaulted["status"])
	require.Contains(t, defaulted, "model")
	require.Nil(t, defaulted["model"], "default routing encodes as null")
}

func TestQueueFinishCancelsRunContext(t *testing.T) {
	s, _ := newTestState()
	_, err := testAdmit(s, "A", nil, wstypes.QueueItemKindPrompt)
	require.NoError(t, err)

	claim := s.claim()
	require.NotNil(t, claim)
	require.NoError(t, claim.ctx.Err())
	testStartItem(s, "user-a")

	require.False(t, s.finish(outcomeSucceeded))
	require.ErrorIs(t, claim.ctx.Err(), context.Canceled)
}

func TestQueueDrainGatesAdmissionAndClaims(t *testing.T) {
	s, _ := newTestState()

	_, err := testAdmit(s, "A", nil, wstypes.QueueItemKindPrompt)
	require.NoError(t, err)
	b, err := testAdmit(s, "B", nil, wstypes.QueueItemKindPrompt)
	require.NoError(t, err)

	s.beginDrain()
	_, err = testAdmit(s, "C", nil, wstypes.QueueItemKindPrompt)
	require.ErrorIs(t, err, errQueueDraining)
	require.ErrorIs(t, s.sendNow(b.id), errQueueDraining)
	require.ErrorIs(t, s.editBegin(b.id), errQueueDraining)
	require.ErrorIs(t, s.editUpdate(b.id, "x", "prompt", nil, nil), errQueueDraining)
	require.Nil(t, s.claim())
}

// blockingAcceptJournal parks one admission inside the publication
// boundary until its context is canceled or the test releases it.
type blockingAcceptJournal struct {
	LifecycleJournal
	entered chan struct{}
	release chan struct{}
}

func (j *blockingAcceptJournal) AcceptItem(ctx context.Context, _, _, _, _ string, _ *apitypes.ModelEntry) (*backend.JournalBatch, error) {
	close(j.entered)
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-j.release:
		return nil, errors.New("released")
	}
}

func TestManagerDrainBoundsPublicationWait(t *testing.T) {
	journal := &blockingAcceptJournal{
		LifecycleJournal: newFakeJournal(),
		entered:          make(chan struct{}),
		release:          make(chan struct{}),
	}
	m := NewUserAgentManager(zerolog.Nop(), &UserAgentManagerOptions{Journal: journal})
	defer close(journal.release)

	submitted := make(chan error, 1)
	go func() {
		submitted <- m.Submit("agent-drain-wait", "item-drain-wait", "hi", nil, wstypes.QueueItemKindPrompt)
	}()
	<-journal.entered

	drained := make(chan struct{})
	go func() {
		m.Drain(50 * time.Millisecond)
		close(drained)
	}()
	select {
	case <-drained:
	case <-time.After(time.Second):
		t.Fatal("Drain blocked past its timeout on an in-flight admission")
	}
	select {
	case err := <-submitted:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(time.Second):
		t.Fatal("Drain timeout did not cancel the in-flight admission context")
	}
}

func TestQueueEditUpdateCallbackObservesRootCancellation(t *testing.T) {
	root, cancel := context.WithCancel(context.Background())
	s := newAgentState("agent-edit-root", root, &sync.WaitGroup{}, zerolog.Nop())
	item, err := testAdmit(s, "A", nil, wstypes.QueueItemKindPrompt)
	require.NoError(t, err)
	require.NoError(t, s.editBegin(item.id))
	cancel()

	err = s.editUpdate(item.id, "edited", wstypes.QueueItemKindPrompt, nil, func(ctx context.Context) error {
		return ctx.Err()
	})
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, statusPaused, testPendingByID(s, item.id).status)
}

func TestQueueDrainWaitsForInFlightAdmission(t *testing.T) {
	s, _ := newTestState()
	entered := make(chan struct{})
	release := make(chan struct{})
	admitted := make(chan error, 1)
	go func() {
		_, err := s.admit("A", "a", nil, wstypes.QueueItemKindPrompt,
			func(context.Context) (*backend.JournalBatch, error) {
				close(entered)
				<-release
				return nil, nil
			})
		admitted <- err
	}()
	<-entered

	drained := make(chan struct{})
	go func() {
		s.beginDrain()
		close(drained)
	}()
	select {
	case <-drained:
		t.Fatal("drain passed an admission already inside the publication boundary")
	case <-time.After(20 * time.Millisecond):
	}
	close(release)
	require.NoError(t, <-admitted)
	select {
	case <-drained:
	case <-time.After(time.Second):
		t.Fatal("drain did not finish after the in-flight admission left the boundary")
	}

	_, err := s.admit("B", "b", nil, wstypes.QueueItemKindPrompt,
		func(context.Context) (*backend.JournalBatch, error) {
			t.Fatal("a drained queue must reject before durable acceptance")
			return nil, nil
		})
	require.ErrorIs(t, err, errQueueDraining)
}

func TestQueueRunContextDescendsFromRoot(t *testing.T) {
	root, rootCancel := context.WithCancel(context.Background())
	s := newAgentState("agent-root", root, &sync.WaitGroup{}, zerolog.Nop())

	_, err := testAdmit(s, "A", nil, wstypes.QueueItemKindPrompt)
	require.NoError(t, err)
	claim := s.claim()
	require.NotNil(t, claim)

	rootCancel()
	select {
	case <-claim.ctx.Done():
	default:
		t.Fatal("run context must descend from the manager's root")
	}
}

func TestQueueErrorsAreDistinct(t *testing.T) {
	distinct := []error{
		errQueueDraining, errQueueFull, errQueueHalted, errDuplicateItem,
		errItemNotFound, errItemNotQueued, errItemNotPaused, errItemPreparing,
	}
	for i, a := range distinct {
		for j, b := range distinct {
			if i != j {
				require.False(t, errors.Is(a, b))
			}
		}
	}
}

func TestManagerDrainGatesNewState(t *testing.T) {
	m := NewUserAgentManager(zerolog.Nop(), &UserAgentManagerOptions{Journal: newFakeJournal()})
	m.Drain(time.Second)

	err := m.Submit("agent-after-drain", "item-after-drain", "hi", nil, wstypes.QueueItemKindPrompt)
	require.ErrorIs(t, err, errQueueDraining)
	s := m.state("agent-after-drain")
	require.True(t, s.drainingNow(), "a state created after Drain is gated before return")
	s.mu.Lock()
	defer s.mu.Unlock()
	require.Empty(t, s.pending)
}

func TestRunPrefixCarriesPromptFields(t *testing.T) {
	s, _ := newTestState()
	item, err := testAdmit(s, "hi", nil, wstypes.QueueItemKindPrompt)
	require.NoError(t, err)
	require.NotNil(t, s.claim())
	a := &UserAgent{state: s}
	a.beginRun(item.id)
	prefix := a.prefixSnapshotLocked()
	require.NotNil(t, prefix)
	require.Equal(t, item.id, prefix.ItemID)
	require.Empty(t, prefix.UserMessageID, "before save the prompt fields are omitted")
	require.Empty(t, prefix.Content)

	testStartItem(s, "user-row-1")
	prefix = a.prefixSnapshotLocked()
	require.Equal(t, "user-row-1", prefix.UserMessageID)
	require.Equal(t, "hi", prefix.Content)

	a.noteMidLoopRotation()
	prefix = a.prefixSnapshotLocked()
	require.Empty(t, prefix.UserMessageID, "after rotation the prompt fields clear")
	require.Empty(t, prefix.Content)

	t.Run("command", func(t *testing.T) {
		s, _ := newTestState()
		cmd, err := testAdmit(s, "/new", nil, wstypes.QueueItemKindNewThread)
		require.NoError(t, err)
		require.NotNil(t, s.claim())
		a := &UserAgent{state: s}
		a.beginRun(cmd.id)
		testStartItem(s, "")
		prefix := a.prefixSnapshotLocked()
		require.NotNil(t, prefix)
		require.Empty(t, prefix.UserMessageID)
		require.Empty(t, prefix.Content)
	})
}
