/**
 * Tool Types
 *
 * The wire contract lives in Go and is generated into
 * #lib/types/gen/apitypes.gen (gitignored) via `just typegen` —
 * regenerate, never edit.
 *
 * Tools are installed globally (MCP & Tools): `enabled` is the global
 * switch. An agent inherits every enabled tool unless it holds an explicit
 * opt-out (`locallyDisabled`) for that catalog id.
 */

export type {
	AgentMcpPreference,
	AgentTool,
	GetAgentToolsResponse,
	ToggleAgentMcpRequest,
	ToggleAgentToolRequest,
	ToggleToolRequest,
	Tool
} from '#lib/types/gen/apitypes.gen'

import type {
	GetAgentToolsResponse,
	ToggleAgentMcpRequest,
	ToggleAgentToolRequest
} from '#lib/types/gen/apitypes.gen'

/**
 * The tool-management operations one settings owner exposes: the same
 * three calls for an agent or a subagent, with the owner passed
 * explicitly. The panel renders identical behavior for both; only these
 * transport functions differ.
 */
export interface ToolOwnerOperations {
	getTools(ownerId: string): Promise<GetAgentToolsResponse>
	toggleTool(
		ownerId: string,
		toolId: string,
		body: ToggleAgentToolRequest
	): Promise<GetAgentToolsResponse>
	toggleMcp(
		ownerId: string,
		serverId: string,
		body: ToggleAgentMcpRequest
	): Promise<GetAgentToolsResponse>
}
