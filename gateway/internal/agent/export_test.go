package agent

// Test-only observation surfaces: manager-owned queue state — the wire does
// not project connection or waiting-work counts, so the UI derives them from
// the queue snapshot — and the compaction projection helpers the agent_test
// suite pins as plain units. Nothing here adds a production surface.

import (
	"github.com/coder/websocket"

	"github.com/cloudwego/eino/schema"

	"github.com/radch-ai/ava/gateway/wstypes"
)

// ConnCount reports one agent's subscribed connections.
func ConnCount(m *UserAgentManager, agentID string) int {
	return m.state(agentID).conns.Count()
}

// Worker returns the agent's live worker or nil; workers are optional
// surfaces over the durable queue state.
func Worker(m *UserAgentManager, agentID string) *UserAgent {
	s, ok := m.peek(agentID)
	if !ok {
		return nil
	}
	s.workerMu.Lock()
	defer s.workerMu.Unlock()
	return s.worker
}

// LaneStatus snapshots the agent onto the wire even without a worker —
// a queue can hold pending work while idle.
func LaneStatus(m *UserAgentManager, agentID string) wstypes.LaneStatus {
	s, ok := m.peek(agentID)
	if !ok {
		return wstypes.LaneStatus{}
	}
	s.workerMu.Lock()
	w := s.worker
	s.workerMu.Unlock()
	return w.LaneStatus()
}

// QueueLen reports one agent's wait-list entries: queued and paused
// entries, excluding the preparing entry.
func QueueLen(m *UserAgentManager, agentID string) int {
	s := m.state(agentID)
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, it := range s.pending {
		if it.status != statusPreparing {
			n++
		}
	}
	return n
}

// Subscribe attaches a connection to one agent's feed without replay —
// the test harness's attach route. Production paths synchronize through
// HandOff, whose single registration carries the ready frame.
func Subscribe(m *UserAgentManager, agentID, connID string, conn *websocket.Conn) {
	m.state(agentID).conns.Add(connID, conn)
}

// ReduceForSummary exposes the summarization reduction so the
// agent_test suite can pin its projection rules as a plain unit.
func ReduceForSummary(msgs []*schema.AgenticMessage) []*schema.AgenticMessage {
	return reduceForSummary(msgs)
}

// OmittedToolNote exposes the neutral omission marker for the same
// unit pins.
func OmittedToolNote(size int) string {
	return omittedToolNote(size)
}

// Wire fixtures for the external tests: the loopback provider that serves
// recorded SSE bodies to the production bridges, its frame builders, and
// the unique mount prefix every fixture registers under.
var (
	FixturePrefix                = sseFixturePrefix
	SSEServer                    = sseServer
	OpenAITextStream             = openaiTextStream
	OpenAICreatedFrame           = openaiCreatedFrame
	OpenAIMessageFrames          = openaiMessageFrames
	OpenAICompletedFrame         = openaiCompletedFrame
	ClaudeMessageStartFrame      = claudeMessageStartFrame
	ClaudeTextStream             = claudeTextStream
	ClaudeThinkingBlockFrames    = claudeThinkingBlockFrames
	ClaudeRedactedThinkingFrames = claudeRedactedThinkingFrames
	ClaudeToolUseBlockFrames     = claudeToolUseBlockFrames
	ClaudeStopFrames             = claudeStopFrames
	ClaudeStream                 = claudeStream
)

type (
	// SSEProvider is what SSEServer starts: URL, FailNext, Requests.
	SSEProvider = sseProvider
	// WireRequest is one recorded generation request.
	WireRequest = wireRequest
)
