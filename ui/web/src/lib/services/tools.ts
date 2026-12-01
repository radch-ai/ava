/**
 * Tool catalog service — the /api/tools endpoints behind the MCP &
 * Tools settings page.
 */

import type { ToggleToolRequest, Tool } from '#lib/types/tool'
import { api } from './api'

/** One catalog row: the built-in plugin page's read. */
export async function getTool(id: string): Promise<Tool> {
	return api.get(`tools/${id}`).json<Tool>()
}

/** Flip one tool's global switch; answers the saved record. */
export async function toggleTool(
	id: string,
	body: ToggleToolRequest
): Promise<Tool> {
	return api.patch(`tools/${id}`, { json: body }).json<Tool>()
}
