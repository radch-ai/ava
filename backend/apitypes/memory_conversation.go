// Conversation-memory wire types shared by the backend's exported
// surface and the gateway. They are plain data; bank ids never cross
// this boundary, and the gateway cannot name a scope the backend did
// not approve.

package apitypes

// MemoryTurn is one recent conversation turn supplied as recall
// context. It is prompt input, not a durable record.
type MemoryTurn struct {
	Role string `json:"role"`
	Text string `json:"text"`
}

// MemoryBlock is the request-local memory block the gateway injects
// before the current input. Text already carries its framing;
// Unavailable names the banks whose lookup failed, so an outage stays
// distinguishable from an empty bank.
type MemoryBlock struct {
	Text        string   `json:"text"`
	Unavailable []string `json:"unavailable,omitempty"`
}
