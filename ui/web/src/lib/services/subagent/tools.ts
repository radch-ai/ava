import type {
	GetAgentToolsResponse,
	ToggleAgentMcpRequest,
	ToggleAgentToolRequest
} from '#lib/types/tool'
import { api } from '../api'

/** The subagent's own tool view — the whole catalog, each row with its
 * global switch and this subagent's preference. Only the Tools panel
 * calls this; it refetches per open so global changes show. */
export async function getSubagentTools(
	subagentId: string
): Promise<GetAgentToolsResponse> {
	return api.get(`subagent/${subagentId}/tools`).json<GetAgentToolsResponse>()
}

/** Flip one tool's subagent preference; answers the full saved listing,
 * the same shape as getSubagentTools. */
export async function toggleSubagentTool(
	subagentId: string,
	toolId: string,
	body: ToggleAgentToolRequest
): Promise<GetAgentToolsResponse> {
	return api
		.patch(`subagent/${subagentId}/tools/${toolId}`, { json: body })
		.json<GetAgentToolsResponse>()
}

/** Flip the subagent's parent gate over one MCP server; the gate decides
 * whether it uses that server's globally enabled tools and never touches
 * a per-tool choice. */
export async function toggleSubagentMcp(
	subagentId: string,
	serverId: string,
	body: ToggleAgentMcpRequest
): Promise<GetAgentToolsResponse> {
	return api
		.patch(`subagent/${subagentId}/mcp/${serverId}`, { json: body })
		.json<GetAgentToolsResponse>()
}
