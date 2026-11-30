package apitypes

// Team membership wire types: a subagent's Used by list and an agent's
// subagent list. A pair's absence reads as disabled; disabling stores
// an explicit false rather than deleting the row.

// AgentWithMembership is one agent identity plus whether it uses the
// subagent being read.
type AgentWithMembership struct {
	AgentIdentity
	Enabled bool `json:"enabled"`
}

// SubagentWithMembership is one subagent identity plus whether the
// agent being read uses it.
type SubagentWithMembership struct {
	SubagentIdentity
	Enabled bool `json:"enabled"`
}

// GetSubagentAgentsResponse is GET /api/subagent/{id}/agents' body:
// every agent identity, the system superagent included.
type GetSubagentAgentsResponse struct {
	Agents []AgentWithMembership `json:"agents"`
}

// GetAgentSubagentsResponse is GET /api/agent/{id}/subagents' body:
// every subagent configuration, disabled rows included.
type GetAgentSubagentsResponse struct {
	Subagents []SubagentWithMembership `json:"subagents"`
}

// SetAgentSubagentEnabledRequest is PATCH
// /api/agent/{id}/subagents/{subagentId}'s body. The pointer keeps an
// omitted field distinct from an explicit false.
type SetAgentSubagentEnabledRequest struct {
	Enabled *bool `json:"enabled"`
}

// AgentSubagentMembership is the PATCH's 200 body: the confirmed pair.
type AgentSubagentMembership struct {
	AgentID    string `json:"agentId"`
	SubagentID string `json:"subagentId"`
	Enabled    bool   `json:"enabled"`
}
