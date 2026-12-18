package agent

// The pre-recall wait is bounded by the original queue time, not by
// when the prompt happens to ask. The wait itself is isolated from
// sockets and the database so the virtual clock reaches each boundary.

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/radch-ai/ava/backend"
	"github.com/radch-ai/ava/backend/apitypes"
)

type waitMemory struct {
	queuedAt func() (time.Time, error)
}

func (w *waitMemory) MemoryStatus(context.Context) (bool, bool) {
	return true, true
}

func (w *waitMemory) LatestPendingMemoryQueuedAt(context.Context, string) (time.Time, error) {
	return w.queuedAt()
}

func (w *waitMemory) RecallForTurn(context.Context, string, string, []apitypes.MemoryTurn) (apitypes.MemoryBlock, error) {
	return apitypes.MemoryBlock{}, nil
}

func (w *waitMemory) EnqueueRetention(context.Context, string, string, string, string) error {
	return nil
}

func TestFinishedThreadIDRequiresItemFinishedThread(t *testing.T) {
	if _, ok := finishedThreadID(nil); ok {
		t.Fatal("nil batch reported a thread id")
	}
	if _, ok := finishedThreadID(&backend.JournalBatch{Events: []apitypes.LifecycleEvent{
		{Kind: apitypes.LifecycleItemStarted, ThreadID: "t1"},
		{Kind: apitypes.LifecycleItemFinished},
	}}); ok {
		t.Fatal("batch without an item_finished thread id reported one")
	}
	id, ok := finishedThreadID(&backend.JournalBatch{Events: []apitypes.LifecycleEvent{
		{Kind: apitypes.LifecycleItemFinished, ThreadID: "t-final"},
	}})
	if !ok || id != "t-final" {
		t.Fatalf("finishedThreadID = (%q, %v), want (t-final, true)", id, ok)
	}
}

func waitElapsed(t *testing.T, mem *waitMemory, ctx context.Context) time.Duration {
	t.Helper()
	a := &UserAgent{state: &agentState{agentID: "agent-wait"}, memory: mem}
	start := time.Now()
	a.waitForPendingMemory(ctx)
	return time.Since(start)
}

func TestWaitForPendingMemoryQueueWindow(t *testing.T) {
	window := 2 * time.Second

	t.Run("expired at two seconds", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			start := time.Now()
			queued := start.Add(-window)
			got := waitElapsed(t, &waitMemory{queuedAt: func() (time.Time, error) {
				return queued, nil
			}}, context.Background())
			require.Equal(t, time.Duration(0), got)
		})
	})

	t.Run("expired long ago", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			start := time.Now()
			queued := start.Add(-3 * window)
			got := waitElapsed(t, &waitMemory{queuedAt: func() (time.Time, error) {
				return queued, nil
			}}, context.Background())
			require.Equal(t, time.Duration(0), got)
		})
	})

	t.Run("waits only for the remaining window", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			start := time.Now()
			queued := start.Add(-1975 * time.Millisecond)
			got := waitElapsed(t, &waitMemory{queuedAt: func() (time.Time, error) {
				return queued, nil
			}}, context.Background())
			require.Equal(t, 25*time.Millisecond, got)
		})
	})

	t.Run("second prompt does not restart the window", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			start := time.Now()
			queued := start.Add(-1975 * time.Millisecond)
			mem := &waitMemory{queuedAt: func() (time.Time, error) { return queued, nil }}
			first := waitElapsed(t, mem, context.Background())
			second := waitElapsed(t, mem, context.Background())
			require.Equal(t, 25*time.Millisecond, first)
			require.Equal(t, time.Duration(0), second)
		})
	})

	t.Run("newer head cannot extend the first deadline", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			start := time.Now()
			observations := 0
			mem := &waitMemory{queuedAt: func() (time.Time, error) {
				observations++
				if observations == 1 {
					return start.Add(-1900 * time.Millisecond), nil
				}
				return time.Now(), nil
			}}
			got := waitElapsed(t, mem, context.Background())
			require.Equal(t, 100*time.Millisecond, got)
		})
	})

	t.Run("older remaining head shortens the deadline", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			start := time.Now()
			observations := 0
			mem := &waitMemory{queuedAt: func() (time.Time, error) {
				observations++
				if observations == 1 {
					return start, nil
				}
				return start.Add(-1935 * time.Millisecond), nil
			}}
			got := waitElapsed(t, mem, context.Background())
			require.Equal(t, 65*time.Millisecond, got)
		})
	})

	t.Run("no work returns immediately", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			got := waitElapsed(t, &waitMemory{queuedAt: func() (time.Time, error) {
				return time.Time{}, nil
			}}, context.Background())
			require.Equal(t, time.Duration(0), got)
		})
	})

	t.Run("lookup error returns immediately", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			got := waitElapsed(t, &waitMemory{queuedAt: func() (time.Time, error) {
				return time.Time{}, errors.New("lookup failed")
			}}, context.Background())
			require.Equal(t, time.Duration(0), got)
		})
	})

	t.Run("cancelled turn returns immediately", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			start := time.Now()
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			got := waitElapsed(t, &waitMemory{queuedAt: func() (time.Time, error) {
				return start, nil
			}}, ctx)
			require.Equal(t, time.Duration(0), got)
		})
	})

	t.Run("work disappears at the first poll", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			start := time.Now()
			observations := 0
			mem := &waitMemory{queuedAt: func() (time.Time, error) {
				observations++
				if observations == 1 {
					return start, nil
				}
				return time.Time{}, nil
			}}
			got := waitElapsed(t, mem, context.Background())
			require.Equal(t, 50*time.Millisecond, got)
		})
	})
}
