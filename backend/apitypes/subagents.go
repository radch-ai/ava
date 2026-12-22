package apitypes

import "github.com/radch-ai/ava/backend/internal/db"

// Subagent identity and configuration wire types. Subagents are
// reusable, non-conversational worker configurations: no threads,
// heartbeat, cron jobs, or user context — those stay on agents.

// SubagentIdentity is the id plus display fields; list entries and
// detail bodies both carry it.
type SubagentIdentity struct {
	// ID is the subagent id used in URLs and API paths; user subagents
	// carry a UUID.
	ID   string `json:"id"`
	Name string `json:"name"`
	// Icon is an icon name; the UI narrows it to its AgentIconName
	// union — the wire carries any string.
	Icon string `json:"icon"`
}

// SubagentEditableFields is every field the config endpoints carry
// for editing: display identity (name, icon) plus the prompt texts.
// Pointers mark what a PATCH carries — absent fields keep their
// stored value. The model override is presence-decoded from the raw
// body (absent vs explicit null); the rest of this type is the PATCH
// body. Agent-only fields (userContext, heartbeat) are never carried
// here.
type SubagentEditableFields struct {
	Name *string `json:"name,omitempty"`
	Icon *string `json:"icon,omitempty"`
	// CallingAgentDescription is the caller-facing routing text: what
	// the subagent does and when an agent should invoke it. Required.
	CallingAgentDescription *string     `json:"callingAgentDescription,omitempty"`
	Soul                    *SoulConfig `json:"soul,omitempty"`
	OperatingInstructions   *string     `json:"operatingInstructions,omitempty"`
	ToolsContext            *string     `json:"toolsContext,omitempty"`
	// Model is the optional explicit override; nil means inherit the
	// invoking agent's model. It carries no omitempty: a response always
	// states the stored selection, including null.
	Model *ModelEntry `json:"model"`
}

// SubagentConfig is the editable fields at the depth AgentConfig gives
// them: embedding AgentEditableFields two levels deep keeps the
// identity's name/icon dominant in the detail body (a sibling
// SubagentEditableFields would make encoding/json drop both).
type SubagentConfig struct {
	SubagentEditableFields
}

// SubagentConfigWithIdentity is the GET/PATCH /api/subagent/{id}/config
// body: identity plus the editable fields at one level. Name/icon ride
// on the identity and stay nil in the embedded fields.
type SubagentConfigWithIdentity struct {
	SubagentIdentity
	SubagentConfig
}

// CreateSubagentRequest is POST /api/subagent's body: identity and
// config fields at one level; only the column fields persist — extras
// are ignored.
type CreateSubagentRequest struct {
	Name                    string      `json:"name"`
	Icon                    string      `json:"icon"`
	CallingAgentDescription string      `json:"callingAgentDescription"`
	Soul                    SoulConfig  `json:"soul"`
	OperatingInstructions   string      `json:"operatingInstructions"`
	ToolsContext            string      `json:"toolsContext"`
	Model                   *ModelEntry `json:"model"`
}

// CreateSubagentResponse is POST /api/subagent's 201 body: just the
// id — the UI navigates from it alone.
type CreateSubagentResponse struct {
	ID string `json:"id"`
}

// GetSubagentsResponse is GET /api/subagents' body. Subagents carries
// the sqlc rows directly: GetSubagentsRow matches SubagentIdentity
// field-for-field, but Go can't convert between the named slice
// types — the match is pinned by TestGetSubagentsRowMatchesIdentity.
type GetSubagentsResponse struct {
	Subagents []db.GetSubagentsRow `json:"subagents" tstype:"SubagentIdentity[]"`
}
